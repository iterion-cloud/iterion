package auth

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
)

// ProviderTrustState is what a provider's trust does for a proof made
// through it now.
type ProviderTrustState string

const (
	// ProviderTrustOff: no proof through the provider is a second factor.
	ProviderTrustOff ProviderTrustState = "off"
	// ProviderTrustOn: a proof that meets required_amr is one.
	ProviderTrustOn ProviderTrustState = "on"
	// ProviderTrustVoidPending: the flag is on, and nothing confirms the
	// configuration it stands on. No proof counts; the accounts linked to
	// the provider keep their protection.
	ProviderTrustVoidPending ProviderTrustState = "void_pending"
)

// ProviderTrustView is a provider's trust as its administrator reads it.
// Revision is what a trust PUT names in if_revision; Key, Issuer and Epoch
// are what a reopening of a signature class is bound to.
type ProviderTrustView struct {
	Key             mfa.ProviderKey    `json:"key"`
	IdPSatisfiesMFA bool               `json:"idp_satisfies_mfa"`
	RequiredAMR     [][]string         `json:"required_amr"`
	IssuerFamily    mfa.Family         `json:"issuer_family"`
	EffectiveFamily mfa.Family         `json:"effective_family"`
	State           ProviderTrustState `json:"state"`
	// Refused holds on a provider whose proofs never are a second factor.
	Refused bool `json:"refused"`
	// Armed holds once this server admits a change that lets a proof count.
	Armed       bool       `json:"armed"`
	Revision    int64      `json:"revision"`
	Epoch       int64      `json:"epoch"`
	Issuer      string     `json:"issuer"`
	JWKSURI     string     `json:"jwks_uri"`
	LastEnabled *time.Time `json:"last_enabled,omitempty"`
	LastVoided  *time.Time `json:"last_voided,omitempty"`
	Warnings    []string   `json:"warnings"`
}

// Warnings of a ProviderTrustView, beside mfa.RequiredAMRWarnings'.
const (
	// TrustWarnNotHTTPS: the flag stands on a plaintext path the operator
	// vouches for.
	TrustWarnNotHTTPS = "binding_not_https"
	// TrustWarnPlaintextInert: the flag stands on a plaintext path this
	// server no longer vouches for, so no proof counts.
	TrustWarnPlaintextInert = "plaintext_flag_inert"
	// TrustWarnVoided: the act first ended the flag that stood, its
	// provider's configuration having moved.
	TrustWarnVoided = "binding_voided"
	// TrustWarnRebound: the act first cleared settings made for another
	// configuration.
	TrustWarnRebound = "binding_rebound"
)

// GetProviderTrust reads key's trust and its live configuration. A
// provider without a record reads off.
func (s *Service) GetProviderTrust(ctx context.Context, key mfa.ProviderKey) (ProviderTrustView, error) {
	rec, live, err := s.readProviderTrust(ctx, key)
	if err != nil {
		return ProviderTrustView{}, err
	}
	return s.viewProviderTrust(key, rec, live)
}

func (s *Service) readProviderTrust(ctx context.Context, key mfa.ProviderKey) (mfa.ProviderTrust, mfa.Live, error) {
	trust, err := s.trustRecords()
	if err != nil {
		return mfa.ProviderTrust{}, mfa.Live{}, err
	}
	rec, err := trust.Get(ctx, key)
	if err != nil {
		return mfa.ProviderTrust{}, mfa.Live{}, fmt.Errorf("auth: read the trust record of %s: %w", key, err)
	}
	live, err := s.liveConfig(ctx, key)
	return rec, live, err
}

func (s *Service) viewProviderTrust(key mfa.ProviderKey, rec mfa.ProviderTrust, live mfa.Live) (ProviderTrustView, error) {
	armed := true
	if err := s.idpTrustGate(ErrIdPTrustNotArmed); errors.Is(err, ErrIdPTrustNotArmed) {
		armed = false
	} else if err != nil {
		return ProviderTrustView{}, err
	}
	writers, err := s.writerEpoch()
	if err != nil {
		return ProviderTrustView{}, ErrMFAUnknown
	}
	issuer := rec.Binding.Issuer
	if issuer == "" {
		issuer = live.Binding.Issuer
	}
	v := ProviderTrustView{
		Key: key, IdPSatisfiesMFA: rec.Enabled, RequiredAMR: mfa.CanonicalRequiredAMR(rec.RequiredAMR), IssuerFamily: rec.Family,
		EffectiveFamily: mfa.FamilyOf(rec.Family, issuer), State: ProviderTrustOff, Refused: mfa.FlagRefused(key, live.Row, live.Binding),
		Armed: armed, Revision: rec.Revision, Epoch: rec.Epoch, Issuer: rec.Binding.Issuer, JWKSURI: rec.Binding.JWKS,
	}
	if v.RequiredAMR == nil {
		v.RequiredAMR = [][]string{}
	}
	if at := rec.LastEnabled; !at.IsZero() {
		v.LastEnabled = &at
	}
	if at := rec.LastVoided; !at.IsZero() {
		v.LastVoided = &at
	}
	switch rec.Assess(live, writers.known, s.records.Armed()).State {
	case mfa.TrustOn:
		v.State = ProviderTrustOn
	case mfa.TrustVoidPending:
		v.State = ProviderTrustVoidPending
	}
	v.Warnings = append([]string{}, mfa.RequiredAMRWarnings(v.EffectiveFamily, v.RequiredAMR)...)
	if rec.Enabled && !mfa.BindingHTTPS(rec.Binding) {
		if s.plaintextAllowed(key) {
			v.Warnings = append(v.Warnings, TrustWarnNotHTTPS)
		} else {
			v.Warnings = append(v.Warnings, TrustWarnPlaintextInert)
		}
	}
	return v, nil
}

// PrepareTrustPut reads what a trust PUT of body on key is judged on: the
// record, the live configuration and, through observe, a discovery made
// now. The PUT carries the three: a retry of its act never reads or
// discovers again, and its transaction refuses any of them that moved. A
// failed discovery is carried too, for it refuses a widening alone. A body
// over another revision than the record's discovers nothing: only the act
// it repeats answers it. observe is nil where the provider publishes no
// discovery.
func (s *Service) PrepareTrustPut(ctx context.Context, key mfa.ProviderKey, body TrustBody, observe func(context.Context) (oidc.Observation, error)) (TrustPut, error) {
	rec, live, err := s.readProviderTrust(ctx, key)
	if err != nil {
		return TrustPut{}, err
	}
	body.RequiredAMR = mfa.CanonicalRequiredAMR(body.RequiredAMR)
	p := TrustPut{Key: key, Prev: rec, Live: live, Body: body}
	if observe == nil || p.effect().Stale {
		return p, nil
	}
	o, err := observe(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return TrustPut{}, ctx.Err()
		}
		p.ObserveErr = err
		return p, nil
	}
	if !o.Binding.JWKSObserved {
		return TrustPut{}, errors.New("auth: the observation of a trust PUT names no observed JWKS location")
	}
	p.Live.Binding, p.Live.Full, p.EndpointsHTTPS = o.Binding, true, o.EndpointsHTTPS
	return p, nil
}

// ViewTrustPut is the provider's trust as its PUT left it, with what the
// PUT did beside its body.
func (s *Service) ViewTrustPut(res TrustPutResult) (ProviderTrustView, error) {
	v, err := s.viewProviderTrust(res.After.Key, res.After, res.Live)
	if err != nil {
		return ProviderTrustView{}, err
	}
	if res.Voided {
		v.Warnings = append(v.Warnings, TrustWarnVoided)
	}
	if res.Rebound {
		v.Warnings = append(v.Warnings, TrustWarnRebound)
	}
	return v, nil
}
