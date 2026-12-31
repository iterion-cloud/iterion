package auth

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
)

var (
	// ErrIdPTrustNotArmed refuses to widen a provider's trust before this
	// pod reads the apply record of the step that proves every pod of the
	// fleet judges it (ADR-191 §9).
	ErrIdPTrustNotArmed = errors.New("auth: trusting an identity provider's second factor awaits the migration step " + mfa.IdPTrustStep)
	// ErrFlagRefusedProvider refuses the trust of Google, GitHub or a
	// GitHub team gate, which always get the local factor (ADR-191 §6).
	ErrFlagRefusedProvider = errors.New("auth: this identity provider never satisfies the second factor")
	// ErrFlagNeedsDiscovery refuses a widening whose act observed no
	// discovery of the provider: the trust is bound to what it names.
	ErrFlagNeedsDiscovery = errors.New("auth: the identity provider's discovery document could not be read")
	// ErrFlagNeedsJWKS refuses to bind the flag to a provider whose
	// discovery names no key location.
	ErrFlagNeedsJWKS = errors.New("auth: the identity provider's discovery document names no jwks_uri")
	// ErrFlagNeedsHTTPS refuses to bind the flag to a provider one of whose
	// locations, or a redirect on the way to them, is not https.
	ErrFlagNeedsHTTPS = errors.New("auth: the identity provider is not reached over https end to end")
	// ErrProviderRebound refuses to reopen a class for a provider whose
	// trust record does not hold the binding the reopen names, or no longer
	// holds the provider's own: a trust PUT binds it first.
	ErrProviderRebound = errors.New("auth: the identity provider's trust record is not bound as the reopening says")
	// ErrInvalidIssuerFamily refuses a family no allow-list describes.
	ErrInvalidIssuerFamily = errors.New("auth: unknown issuer family")
	// errTrustFenceLeftVoid is a void an act's fence did not commit: a
	// defect of this binary, never a race.
	errTrustFenceLeftVoid = errors.New("auth: the act's fence left a void uncommitted")
)

// TrustBody is what a trust PUT asks of a provider's record: the flag
// idp_satisfies_mfa, required_amr and the declared issuer family, over the
// record's revision IfRevision (ADR-191 §6).
type TrustBody struct {
	Flag        bool
	RequiredAMR [][]string
	Family      mfa.Family
	IfRevision  int64
}

// over is the record b applies to: what the writer's binding decision makes
// of prev under live. A configuration this process cannot bind voids nothing
// (liveConfig) and never keeps a flag on either: a body that turns it off
// applies to prev as it stands.
func (b TrustBody) over(prev mfa.ProviderTrust, live mfa.Live, now time.Time) (mfa.ProviderTrust, mfa.BindingOutcome) {
	next, out := mfa.Normalize(prev, live, now)
	if out.Kind == mfa.OutcomeVoid && !live.Authoritative && !b.Flag {
		return prev, mfa.BindingOutcome{}
	}
	return next, out
}

// settled is b over left, what the writer's binding decision made of prev: a
// body that turns the flag off and repeats the settings it read asks nothing
// of them, and a void's clearing of them stays. A settings change is b's own.
func (b TrustBody) settled(prev, left mfa.ProviderTrust) TrustBody {
	if !b.Flag && prev.Stood() && mfa.SameRequiredAMR(b.RequiredAMR, prev.RequiredAMR) && b.Family == prev.Family {
		b.RequiredAMR, b.Family = left.RequiredAMR, left.Family
	}
	return b
}

// ApplyTo is r with the body's settings, dated at.
func (b TrustBody) ApplyTo(r mfa.ProviderTrust, at time.Time) mfa.ProviderTrust {
	switch stood := r.Stood(); {
	case b.Flag && !r.Enabled:
		r.LastEnabled = at
	case !b.Flag && stood:
		r.LastDisabled = at
	}
	r.Enabled, r.RequiredAMR, r.Family = b.Flag, b.RequiredAMR, b.Family
	return r
}

// cause names in the trust log what b changes of r, the flag before the
// settings beside it.
func (b TrustBody) cause(r mfa.ProviderTrust) mfa.TrustCause {
	switch {
	case b.Flag && !r.Enabled:
		return mfa.TrustCauseFlagOn
	case !b.Flag && r.Enabled:
		return mfa.TrustCauseFlagOff
	case !mfa.SameRequiredAMR(b.RequiredAMR, r.RequiredAMR):
		return mfa.TrustCauseRequiredAMR
	}
	return mfa.TrustCauseFamily
}

// trustEffect is what a trust PUT does to the accounts linked to the
// provider. It decides the proofs the act owes, never the act's identity:
// the binding of the act reads the request alone.
type trustEffect struct {
	// Stale: the record moved since the body's revision was read. The act
	// writes nothing, and only its committed twin answers it.
	Stale bool
	// Widens: a proof through the provider may count where none did. The
	// act counts untainted proofs only (ADR-191 §3).
	Widens bool
	// Takes: a flag that stood goes off, a source of protection with it.
	Takes bool
	// Binds: the flag stands after a widening, on the binding observed.
	Binds bool
}

// classifyTrustPut judges b against what the writer's own binding decision
// makes of prev under live: a flag whose binding moved reads off, so
// restating it is a widening, and a rebind cleared required_amr and the
// family. Any change of required_amr widens, a removal too: the sets are
// alternatives, and a shorter one asks for less.
func classifyTrustPut(prev mfa.ProviderTrust, live mfa.Live, b TrustBody) trustEffect {
	if prev.Revision != b.IfRevision {
		return trustEffect{Stale: true}
	}
	eff, _ := b.over(prev, live, time.Time{})
	b = b.settled(prev, eff)
	widens := !eff.Stood() && b.Flag || !mfa.SameRequiredAMR(eff.RequiredAMR, b.RequiredAMR) || eff.Family != b.Family
	return trustEffect{Widens: widens, Takes: prev.Stood() && !b.Flag, Binds: widens && b.Flag}
}

// TrustPut is one trust PUT: the record and the live configuration its
// handler read, and what it asks. Live carries the discovery the handler
// made, never fetched again by a retry; EndpointsHTTPS says whether it
// advertises https endpoints, and ObserveErr why there is none.
type TrustPut struct {
	Key            mfa.ProviderKey
	Prev           mfa.ProviderTrust
	Live           mfa.Live
	EndpointsHTTPS bool
	ObserveErr     error
	Body           TrustBody
}

func (p TrustPut) effect() trustEffect { return classifyTrustPut(p.Prev, p.Live, p.Body) }

// fence is that of the act that makes p; taking is its judgement when p
// takes the flag away.
func (p TrustPut) fence(taking *providerTaking) *actTrustFence {
	f := &actTrustFence{Key: p.Key, Revision: p.Body.IfRevision}
	if taking != nil {
		f.LinkSeq = taking.fence().LinkSeq
	}
	if p.Live.Full {
		live := p.Live
		f.Observed = &live
	}
	return f
}

// admitWidening refuses a widening this fleet or this provider cannot
// carry, under the configuration live.
func (s *Service) admitWidening(p TrustPut, live mfa.Live, eff trustEffect) error {
	if err := s.idpTrustGate(ErrIdPTrustNotArmed); err != nil {
		return err
	}
	switch {
	case !mfa.KnownFamily(p.Body.Family):
		return fmt.Errorf("%w: %q", ErrInvalidIssuerFamily, p.Body.Family)
	case mfa.FlagRefused(p.Key, live.Row, live.Binding):
		return ErrFlagRefusedProvider
	case errors.Is(p.ObserveErr, oidc.ErrRedirectDowngrade):
		// Vouched for or not: https was asked and plaintext answered.
		return fmt.Errorf("%w: %w", ErrFlagNeedsHTTPS, p.ObserveErr)
	case !live.Full || !live.Binding.JWKSObserved:
		if p.ObserveErr != nil {
			return fmt.Errorf("%w: %w", ErrFlagNeedsDiscovery, p.ObserveErr)
		}
		return ErrFlagNeedsDiscovery
	case eff.Binds && live.Binding.JWKS == "":
		return ErrFlagNeedsJWKS
	case eff.Binds && !s.plaintextAllowed(p.Key) && (!p.EndpointsHTTPS || !mfa.BindingHTTPS(live.Binding)):
		return ErrFlagNeedsHTTPS
	}
	return nil
}

// authorizeTrustPut sets on a, the step-up of a trust PUT, what its effect
// asks: untainted proofs, asked whether step-ups are armed or not, for a
// widening (ADR-191 §3).
func (s *Service) authorizeTrustPut(a *mfa.Action, p TrustPut) error {
	eff := p.effect()
	if !eff.Widens {
		return nil
	}
	a.Always, a.Untainted = true, true
	return s.admitWidening(p, p.Live, eff)
}

// TrustPutResult is what a trust PUT wrote, and the configuration Live its
// transaction judged it under. Voided reports a void its fence
// committed first, Rebound a record that did not stand moved to another
// binding, its settings cleared, before the body applied.
type TrustPutResult struct {
	Before, After   mfa.ProviderTrust
	Live            mfa.Live
	Voided, Rebound bool
}

// PutProviderTrust writes p in the act's transaction, over the record its
// fence admitted. The body is judged again there on what the transaction
// read: a binding that moved since admission can turn a repeated body into
// a widening, which this act's proofs were never asked for. An effect equal
// to the admitted one is one authorizeTrustPut let through.
func (s *Service) PutProviderTrust(tx context.Context, p TrustPut) (TrustPutResult, error) {
	at, ok := admittedTrustFrom(tx)
	if !ok || at.Pre.Exists() && at.Pre.Key != p.Key {
		return TrustPutResult{}, ErrNotDerivable
	}
	eff := classifyTrustPut(at.Pre, at.Live, p.Body)
	if eff.Stale || eff != p.effect() {
		return TrustPutResult{}, ErrProviderChanged
	}
	if eff.Widens {
		if err := s.admitWidening(p, at.Live, eff); err != nil {
			return TrustPutResult{}, err
		}
	}
	if at.Cur.Stood() && !p.Body.Flag && !sourcesTaken(tx, p.Key) {
		return TrustPutResult{}, errTakingUnjudged
	}
	trust, err := s.trustRecords()
	if err != nil {
		return TrustPutResult{}, err
	}
	now, err := s.sessions.Now(tx)
	if err != nil {
		return TrustPutResult{}, err
	}
	res := TrustPutResult{Before: at.Pre, Live: at.Live, Voided: at.voided()}
	cur := at.Cur
	if !cur.Exists() {
		if cur, err = trust.EnsureOff(tx, p.Key, now); err != nil {
			return TrustPutResult{}, err
		}
	}
	next, out := p.Body.over(cur, at.Live, now)
	switch out.Kind {
	case mfa.OutcomeVoid:
		return TrustPutResult{}, fmt.Errorf("%w: %s at revision %d, %s", errTrustFenceLeftVoid, p.Key, cur.Revision, out.Cause)
	case mfa.OutcomeRebind:
		// Its own write: an epoch opens with nothing standing (B6).
		if next, err = s.rebindTrust(tx, trust, cur, next, out, now); err != nil {
			return TrustPutResult{}, err
		}
		res.Rebound, cur = true, next
	}
	if eff == (trustEffect{}) {
		// The body asks for what stands already.
		res.After = cur
		return res, nil
	}
	body := p.Body.settled(at.Pre, next)
	res.After, err = trust.Put(tx, body.ApplyTo(next, now), cur.Revision, cur.LinkSeq, body.cause(next), now)
	if errors.Is(err, mfa.ErrTrustMoved) {
		return TrustPutResult{}, ErrProviderChanged
	}
	if err != nil {
		return TrustPutResult{}, fmt.Errorf("auth: write the trust record of %s: %w", p.Key, err)
	}
	return res, nil
}

func (s *Service) rebindTrust(tx context.Context, trust mfa.TrustStore, cur, next mfa.ProviderTrust, out mfa.BindingOutcome, now time.Time) (mfa.ProviderTrust, error) {
	audit := s.trustAuditor()
	if audit == nil {
		return mfa.ProviderTrust{}, errNoTrustAudit
	}
	after, err := trust.Put(tx, next, cur.Revision, cur.LinkSeq, mfa.TrustCauseRebind, now)
	if errors.Is(err, mfa.ErrTrustMoved) {
		return mfa.ProviderTrust{}, ErrProviderChanged
	}
	if err != nil {
		return mfa.ProviderTrust{}, fmt.Errorf("auth: rebind the trust record of %s: %w", cur.Key, err)
	}
	if err := audit(tx, cur.Key, TrustObservation{Outcome: out, Before: cur, After: after, ByWriter: true}); err != nil {
		return mfa.ProviderTrust{}, fmt.Errorf("auth: audit the trust write of %s: %w", cur.Key, err)
	}
	return after, nil
}

// kindPlatformProviderTrust is the act of a trust PUT on a deployment-level
// provider, whatever it changes (kindProviderTrust).
const kindPlatformProviderTrust = "platform_provider_trust"

// deploymentTrustAction is the platform step-up of a trust PUT on a
// deployment-level provider: no proof made through that provider counts.
// others says that it takes a source of protection from another account.
func (s *Service) deploymentTrustAction(p TrustPut, others bool) (mfa.Action, error) {
	a := mfa.Action{Operation: kindPlatformProviderTrust, Scope: mfa.PlatformScope(), Category: mfa.Platform, TakesOthers: others}
	_, slug, deployment, ok := p.Key.Parse()
	if !ok || !deployment {
		return a, ErrNotDerivable
	}
	a.Target = slug
	a.ExcludeProvider(p.Key)
	return a, s.authorizeTrustPut(&a, p)
}

// DeploymentTrustWrite runs write in the act of a trust PUT on a
// deployment-level provider, under the platform's authority. inputs is the
// request's own content, which a retry repeats; replayed reports an act
// already committed, write not run. The caller has checked that the server
// holds the provider's connector.
func (s *Service) DeploymentTrustWrite(ctx context.Context, actor Identity, p TrustPut, inputs []string, write func(Write) error) (replayed bool, err error) {
	return s.standingAct(ctx, actor, kindPlatformProviderTrust, inputs, nil, &p, write)
}
