package auth

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/mail"
)

// StrongProofMaxAge is the compiled age past which the account's latest
// strong proof raises stale_strong_proof.
const StrongProofMaxAge = 30 * 24 * time.Hour

// strongProofAssurance reports whether the assurance carries a held factor
// proof (non-primary, not risk-skipped).
func strongProofAssurance(a mfa.Assurance) bool {
	for _, p := range a.Proofs {
		if p.Method != mfa.KindPassword && p.Method != mfa.KindLink && p.Method != mfa.KindStandIn && !p.RiskSkipped {
			return true
		}
	}
	return false
}

// RememberDuration is the account's effective remember-device duration:
// the shortest non-nil value along the account's own scopes (platform, its
// orgs and its teams). Zero disables remembered devices.
func (s *Service) RememberDuration(ctx context.Context, userID string) (time.Duration, error) {
	if s.records == nil || userID == "" {
		return 0, nil
	}
	scopes := []mfa.Scope{mfa.AccountScope()}
	memberships, err := s.store.ListMembershipsByUser(ctx, userID)
	if err != nil {
		return 0, err
	}
	for _, m := range memberships {
		t, err := s.store.GetTeam(ctx, m.TeamID)
		if errors.Is(err, identity.ErrNotFound) {
			continue
		}
		if err != nil {
			return 0, err
		}
		scopes = append(scopes, mfa.ScopeForTeam(t.OrgID, m.TeamID))
	}
	orgs, err := s.store.ListOrgMembershipsByUser(ctx, userID)
	if err != nil {
		return 0, err
	}
	for _, o := range orgs {
		scopes = append(scopes, mfa.ScopeForOrg(o.OrgID))
	}
	var d time.Duration
	shortest := int64(-1)
	err = s.policyRead(ctx, func(tx context.Context) error {
		snap, err := s.records.store.PolicySnapshot(tx, nil, -1)
		if err != nil {
			return err
		}
		for _, scope := range scopes {
			eff := snap.Effective(scope)
			if eff.RememberSeconds != nil && *eff.RememberSeconds >= 0 && (shortest < 0 || *eff.RememberSeconds < shortest) {
				shortest = *eff.RememberSeconds
			}
		}
		if shortest > 0 {
			d = time.Duration(shortest) * time.Second
		}
		return nil
	})
	return d, err
}

// RememberDevice returns the device cookie token to present after a full
// sign-in that proved a held factor: the presented token when it still names
// a live remembered device (touched), else a fresh one stored under its
// keyed digest. known reports an existing device. Zero ttl disables it.
func (s *Service) RememberDevice(ctx context.Context, userID, presented, network, userAgent string, now time.Time) (token string, known bool, err error) {
	ttl, err := s.RememberDuration(ctx, userID)
	if err != nil || ttl <= 0 {
		return "", false, err
	}
	ds, err := s.deviceStore()
	if err != nil {
		return "", false, err
	}
	u, err := s.store.GetUser(ctx, userID)
	if err != nil {
		return "", false, err
	}
	if presented != "" {
		if kid, digest, derr := s.records.factors.DeviceDigest(presented); derr == nil {
			d, found, e := ds.DeviceByDigest(ctx, userID, kid, digest)
			if e != nil {
				if s.logger != nil {
					s.logger.Warn("auth: read remembered device: %v", e)
				}
				return "", false, e
			}
			if found {
				if deviceValid(d, u, now, ttl) {
					if now.Sub(d.LastSeen) >= time.Minute {
						if err := ds.TouchDevice(ctx, userID, d.ID, now.UTC(), network, userAgent); err != nil && s.logger != nil {
							s.logger.Warn("auth: touch remembered device %s: %v", d.ID, err)
						}
					}
					return presented, true, nil
				}
				if !deviceStructural(d, u, now) {
					if err := ds.DeleteDevice(ctx, userID, d.ID); err != nil && s.logger != nil {
						s.logger.Warn("auth: retire remembered device %s: %v", d.ID, err)
					}
				}
			}
		}
	}
	tok, err := NewDeviceToken()
	if err != nil {
		return "", false, err
	}
	if _, err = s.IssueRememberedDevice(ctx, userID, tok, network, userAgent, now, ttl); err != nil {
		return "", false, err
	}
	return tok, false, nil
}

// Signals is the built-in RiskEvaluator: it reads the remembered device,
// the account row, the clone-warning mark, the last strong proof and the
// transport class. A read failure returns every signal (fail closed) and
// the error; the caller treats it as a risk signal.
func (s *Service) Signals(ctx context.Context, in RiskInputs) (mfa.RiskSignals, error) {
	if in.AccountID == "" {
		return 0, nil
	}
	if in.Now.IsZero() {
		in.Now = s.now()
	}
	var out mfa.RiskSignals
	var u identity.User
	var err error
	if s.store != nil {
		u, err = s.store.GetUser(ctx, in.AccountID)
		if err != nil {
			return mfa.AllSignals(), err
		}
		if u.FailedLogins > 0 || u.LockedUntil != nil && u.LockedUntil.After(in.Now) {
			out |= mfa.SignalRecentFailures
		}
	}
	known := false
	if s.records != nil && in.DeviceToken != "" {
		devices, ok := s.records.store.(mfa.DeviceStore)
		if !ok {
			return mfa.AllSignals(), errors.New("auth: device store unavailable")
		}
		kid, digest, err := s.records.factors.DeviceDigest(in.DeviceToken)
		if err != nil {
			return mfa.AllSignals(), err
		}
		d, found, err := devices.DeviceByDigest(ctx, in.AccountID, kid, digest)
		if err != nil {
			return mfa.AllSignals(), err
		}
		// A credential change or standing raise (password change or reset,
		// sign-out everywhere, disable) retires the device: its versions no
		// longer match the live account row. The effective remember duration
		// bounds it too, so shortening the policy retires longer-lived records.
		ttl, ttlErr := s.RememberDuration(ctx, in.AccountID)
		if ttlErr != nil {
			return mfa.AllSignals(), ttlErr
		}
		valid := found && deviceValid(d, u, in.Now, ttl)
		if found && !deviceStructural(d, u, in.Now) {
			if err := devices.DeleteDevice(ctx, in.AccountID, d.ID); err != nil && s.logger != nil {
				s.logger.Warn("auth: retire stale remembered device %s: %v", d.ID, err)
			}
		}
		if valid {
			known = true
			if d.Network != "" && in.Network != "" && d.Network != in.Network {
				out |= mfa.SignalNewNetwork
			}
			if d.UserAgent != "" && in.UserAgent != "" && d.UserAgent != in.UserAgent {
				out |= mfa.SignalNewUserAgent
			}
		}
	}
	if !known {
		out |= mfa.SignalNewDevice
	}
	if s.records != nil {
		marks, ok := s.records.store.(mfa.RiskStore)
		if !ok {
			return mfa.AllSignals(), errors.New("auth: risk store unavailable")
		}
		at, raised, err := marks.CloneWarningAt(ctx, in.AccountID)
		if err != nil {
			return mfa.AllSignals(), err
		}
		if raised && !in.Now.After(at.Add(mfa.CloneWarningWindow)) {
			out |= mfa.SignalCloneWarning
		}
	}
	if s.sessions != nil {
		proofs, ok := s.sessions.(ProofStore)
		if !ok {
			return mfa.AllSignals(), errors.New("auth: proof store unavailable")
		}
		rows, err := proofs.ProofRecords(ctx, in.AccountID)
		if err != nil {
			return mfa.AllSignals(), err
		}
		var latest time.Time
		for _, r := range rows {
			if r.Assurance == nil {
				continue
			}
			for _, p := range r.Assurance.Proofs {
				strong := p.Method != mfa.KindPassword && p.Method != mfa.KindLink && p.Method != mfa.KindStandIn
				if strong && p.At.After(latest) {
					latest = p.At
				}
			}
		}
		if latest.IsZero() || in.Now.Sub(latest) > StrongProofMaxAge {
			out |= mfa.SignalStaleStrongProof
		}
	}
	if in.Transport != mfa.TransportPQ {
		out |= mfa.SignalClassicalTransport
	}
	return out, nil
}

func (s *Service) deviceStore() (mfa.DeviceStore, error) {
	if s.records == nil {
		return nil, errors.New("auth: records unavailable")
	}
	ds, ok := s.records.store.(mfa.DeviceStore)
	if !ok {
		return nil, errors.New("auth: device store unavailable")
	}
	return ds, nil
}

func (s *Service) riskStore() (mfa.RiskStore, error) {
	if s.records == nil {
		return nil, errors.New("auth: records unavailable")
	}
	rs, ok := s.records.store.(mfa.RiskStore)
	if !ok {
		return nil, errors.New("auth: risk store unavailable")
	}
	return rs, nil
}

// IssueRememberedDevice stores a recognised device for the account under
// the keyed digest of token (the raw token lives only in the cookie). The
// caller issues it only after a full sign-in with a proven held factor.
func (s *Service) IssueRememberedDevice(ctx context.Context, userID, token, network, userAgent string, now time.Time, ttl time.Duration) (mfa.RememberedDevice, error) {
	ds, err := s.deviceStore()
	if err != nil {
		return mfa.RememberedDevice{}, err
	}
	if ttl <= 0 || token == "" {
		return mfa.RememberedDevice{}, errors.New("auth: invalid remember-device request")
	}
	kid, digest, err := s.records.factors.DeviceDigest(token)
	if err != nil {
		return mfa.RememberedDevice{}, err
	}
	u, err := s.store.GetUser(ctx, userID)
	if err != nil {
		return mfa.RememberedDevice{}, err
	}
	var raw [16]byte
	if _, err = rand.Read(raw[:]); err != nil {
		return mfa.RememberedDevice{}, err
	}
	d := mfa.RememberedDevice{
		ID: base64.RawURLEncoding.EncodeToString(raw[:]), UserID: userID, KeyID: kid, Digest: digest,
		CreatedAt: now.UTC(), LastSeen: now.UTC(), ExpiresAt: now.UTC().Add(ttl),
		Network: network, UserAgent: userAgent,
		CredentialVersion: u.CredentialVersion, StandingStamp: u.StandingStamp,
	}
	if err = ds.PutDevice(ctx, d); err != nil {
		return mfa.RememberedDevice{}, err
	}
	return d, nil
}

// NewDeviceToken draws a fresh cookie token.
func NewDeviceToken() (string, error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(raw[:]), nil
}

// deviceStructural reports whether the stored device is still bound to the
// live credential state (not expired, active account, same credential
// version and standing stamp). It ignores the effective remember duration so
// a browser stays recognised for the new-device notice when the duration is
// shortened or disabled.
func deviceStructural(d mfa.RememberedDevice, u identity.User, now time.Time) bool {
	return now.Before(d.ExpiresAt) && u.Status == identity.UserStatusActive &&
		d.CredentialVersion == u.CredentialVersion && d.StandingStamp == u.StandingStamp
}

// deviceValid reports whether the device is structurally live and still
// within the effective remember duration; only such a device clears the
// new-device signal and is reused.
func deviceValid(d mfa.RememberedDevice, u identity.User, now time.Time, ttl time.Duration) bool {
	return deviceStructural(d, u, now) && ttl > 0 && now.Before(d.CreatedAt.Add(ttl))
}

func (s *Service) validDevices(ctx context.Context, userID string) ([]mfa.RememberedDevice, error) {
	ds, err := s.deviceStore()
	if err != nil {
		return nil, err
	}
	u, err := s.store.GetUser(ctx, userID)
	if err != nil {
		return nil, err
	}
	ttl, err := s.RememberDuration(ctx, userID)
	if err != nil {
		return nil, err
	}
	rows, err := ds.DevicesByUser(ctx, userID)
	if err != nil {
		return nil, err
	}
	now := s.now().UTC()
	out := make([]mfa.RememberedDevice, 0, len(rows))
	for _, d := range rows {
		if deviceValid(d, u, now, ttl) {
			out = append(out, d)
			continue
		}
		if !deviceStructural(d, u, now) {
			if err := ds.DeleteDevice(ctx, userID, d.ID); err != nil && s.logger != nil {
				s.logger.Warn("auth: sweep stale remembered device %s: %v", d.ID, err)
			}
		}
	}
	return out, nil
}

// RememberedDevices lists the caller's live remembered devices as an
// ordinary account read; revoking them requires a fresh account-security
// proof.
func (s *Service) RememberedDevices(ctx context.Context, actor Identity) ([]mfa.RememberedDevice, error) {
	if _, _, err := s.StandingFor(ctx, actor, mfa.ReadOwnProfile); err != nil {
		return nil, err
	}
	return s.validDevices(ctx, actor.UserID)
}

// RevokeRememberedDevice deletes one of the caller's own devices under the
// account-security action.
func (s *Service) RevokeRememberedDevice(ctx context.Context, actor Identity, id string) error {
	if _, _, err := s.authorizeAction(ctx, actor, accountAction("revoke-remembered-device", actor.UserID)); err != nil {
		return err
	}
	ds, err := s.deviceStore()
	if err != nil {
		return err
	}
	return ds.DeleteDevice(ctx, actor.UserID, id)
}

// RevokeRememberedDevices deletes all of the caller's own devices under the
// account-security action.
func (s *Service) RevokeRememberedDevices(ctx context.Context, actor Identity) error {
	if _, _, err := s.authorizeAction(ctx, actor, accountAction("revoke-remembered-devices", actor.UserID)); err != nil {
		return err
	}
	ds, err := s.deviceStore()
	if err != nil {
		return err
	}
	return ds.DeleteDevices(ctx, actor.UserID)
}

// KnownDevice reports whether token names a stored device of the account
// that is still bound to the live credential state (for the new-device
// notice and throttled touch). Unlike a remembered device it stays
// recognised when the remember duration is disabled or shortened: the
// notice asks whether the browser is known, not whether it may skip a
// factor. A store or device-key failure is logged and reads as an unknown
// browser, so the notice errs toward alerting the account holder.
func (s *Service) KnownDevice(ctx context.Context, userID, token string, now time.Time) bool {
	if token == "" || s.records == nil || userID == "" {
		return false
	}
	ds, err := s.deviceStore()
	if err != nil {
		s.warnUnknownDevice(err)
		return false
	}
	// The digest is an HMAC of any non-empty token: it fails only on a
	// server-side key-ring fault, never on cookie content.
	kid, digest, err := s.records.factors.DeviceDigest(token)
	if err != nil {
		s.warnUnknownDevice(err)
		return false
	}
	d, found, err := ds.DeviceByDigest(ctx, userID, kid, digest)
	if err != nil {
		s.warnUnknownDevice(err)
		return false
	}
	if !found {
		return false
	}
	u, err := s.store.GetUser(ctx, userID)
	if err != nil {
		s.warnUnknownDevice(err)
		return false
	}
	return deviceStructural(d, u, now)
}

func (s *Service) warnUnknownDevice(err error) {
	if s.logger != nil {
		s.logger.Warn("auth: device recognition failed, treating the browser as new: %v", err)
	}
}

func (s *Service) RaiseCloneWarning(ctx context.Context, userID string, at time.Time) {
	rs, err := s.riskStore()
	if err != nil {
		if s.logger != nil {
			s.logger.Warn("auth: raise clone warning: %v", err)
		}
		return
	}
	if err := rs.RaiseCloneWarning(ctx, userID, at.UTC()); err != nil && s.logger != nil {
		s.logger.Warn("auth: raise clone warning for %s: %v", userID, err)
	}
}

func (s *Service) ClearCloneWarning(ctx context.Context, userID string) {
	rs, err := s.riskStore()
	if err != nil {
		if s.logger != nil {
			s.logger.Warn("auth: clear clone warning: %v", err)
		}
		return
	}
	if err := rs.ClearCloneWarning(ctx, userID); err != nil && s.logger != nil {
		s.logger.Warn("auth: clear clone warning for %s: %v", userID, err)
	}
}

// ClaimDeviceNotice reports whether a new-device mail may be sent for the
// account now (one notice per DeviceNoticeWindow).
func (s *Service) ClaimDeviceNotice(ctx context.Context, userID string, at time.Time) bool {
	rs, err := s.riskStore()
	if err != nil {
		if s.logger != nil {
			s.logger.Warn("auth: claim new-device notice: %v", err)
		}
		return false
	}
	ok, err := rs.ClaimDeviceNotice(ctx, userID, at.UTC(), at.UTC().Add(-mfa.DeviceNoticeWindow))
	if err != nil {
		if s.logger != nil {
			s.logger.Warn("auth: claim new-device notice for %s: %v", userID, err)
		}
		return false
	}
	return ok
}

// SendNewDeviceNotice mails the account about a sign-in from an
// unrecognised device when the mailer is enabled and the throttle allows.
func (s *Service) SendNewDeviceNotice(ctx context.Context, userID, client, network string, at time.Time) {
	if s.mailer == nil || !s.mailer.Enabled() || s.store == nil {
		return
	}
	u, err := s.store.GetUser(ctx, userID)
	if err != nil {
		if s.logger != nil {
			s.logger.Warn("mfa: new-device notice not sent: read account: %v", err)
		}
		return
	}
	if u.Email == "" || !s.ClaimDeviceNotice(ctx, userID, at) {
		return
	}
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if err := s.mailer.Send(sctx, mail.RenderNewDeviceSignIn(u.Email, mail.NewDeviceData{At: at.UTC(), Client: client, Network: network})); err != nil && s.logger != nil {
		s.logger.Warn("mfa: new-device notice not sent: %v", err)
	}
}
