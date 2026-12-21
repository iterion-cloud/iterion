package auth

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
)

func seconds(v int64) *int64 { return &v }

func putPolicySpec(t *testing.T, s *Service, actor Identity, scope mfa.Scope, spec mfa.PolicySpec) {
	t.Helper()
	view, err := s.GetMFAPolicy(t.Context(), actor, scope)
	if err != nil {
		t.Fatalf("read policy at %v: %v", scope, err)
	}
	if _, err := s.PutMFAPolicy(policyRequest(t, s, actor), actor, scope, mfa.PolicyChange{Revision: view.Revision, Policy: &spec}); err != nil {
		t.Fatalf("put policy at %v: %v", scope, err)
	}
}

func putRemember(t *testing.T, s *Service, actor Identity, scope mfa.Scope, seconds int64) {
	t.Helper()
	putPolicySpec(t, s, actor, scope, mfa.PolicySpec{RememberSeconds: &seconds})
}

func deviceRow(t *testing.T, s *Service, userID, token string) (mfa.RememberedDevice, bool) {
	t.Helper()
	ds, ok := s.records.store.(mfa.DeviceStore)
	if !ok {
		t.Fatal("store has no device records")
	}
	kid, digest, err := s.records.factors.DeviceDigest(token)
	if err != nil {
		t.Fatal(err)
	}
	d, found, err := ds.DeviceByDigest(t.Context(), userID, kid, digest)
	if err != nil {
		t.Fatal(err)
	}
	return d, found
}

// RememberDuration is the shortest non-nil duration across the account's
// own scopes: a tenant policy shortens what the platform allows, and a
// disabled platform value stays disabled.
func TestRememberDurationScopes(t *testing.T) {
	a, _, admin, u := memoryActPods(t)
	now := proofClock(t, a, a)
	ctx := t.Context()
	if d, err := a.RememberDuration(ctx, u.ID); err != nil || d != 0 {
		t.Fatalf("default remember duration = %v, %v; want disabled", d, err)
	}
	putRemember(t, a, admin, mfa.PlatformScope(), 3600)
	if d, err := a.RememberDuration(ctx, u.ID); err != nil || d != time.Hour {
		t.Fatalf("platform remember duration = %v, %v; want 1h", d, err)
	}
	if _, err := a.store.CreateOrg(ctx, identity.Org{ID: "o-rem", Name: "Rem", Slug: "rem"}); err != nil {
		t.Fatal(err)
	}
	if err := a.store.UpsertOrgMembership(ctx, identity.OrgMembership{UserID: u.ID, OrgID: "o-rem", Role: identity.OrgRoleMember, JoinedAt: *now}); err != nil {
		t.Fatal(err)
	}
	putRemember(t, a, admin, mfa.ScopeForOrg("o-rem"), 120)
	if d, err := a.RememberDuration(ctx, u.ID); err != nil || d != 120*time.Second {
		t.Fatalf("org remember duration = %v, %v; want 2m", d, err)
	}
	if _, err := a.store.CreateTeam(ctx, identity.Team{ID: "t-rem", OrgID: "o-rem", Name: "Rem", Slug: "rem-team"}); err != nil {
		t.Fatal(err)
	}
	if err := a.store.UpsertMembership(ctx, identity.Membership{UserID: u.ID, TeamID: "t-rem", Role: identity.RoleMember, JoinedAt: *now}); err != nil {
		t.Fatal(err)
	}
	putRemember(t, a, admin, mfa.ScopeForTeam("o-rem", "t-rem"), 30)
	if d, err := a.RememberDuration(ctx, u.ID); err != nil || d != 30*time.Second {
		t.Fatalf("team remember duration = %v, %v; want 30s", d, err)
	}
	// A standalone team (no parent org) can shorten the duration too.
	if _, err := a.store.CreateTeam(ctx, identity.Team{ID: "t-alone", Name: "Alone", Slug: "alone"}); err != nil {
		t.Fatal(err)
	}
	if err := a.store.UpsertMembership(ctx, identity.Membership{UserID: u.ID, TeamID: "t-alone", Role: identity.RoleMember, JoinedAt: *now}); err != nil {
		t.Fatal(err)
	}
	putRemember(t, a, admin, mfa.ScopeForTeam("", "t-alone"), 15)
	if d, err := a.RememberDuration(ctx, u.ID); err != nil || d != 15*time.Second {
		t.Fatalf("standalone team remember duration = %v, %v; want 15s", d, err)
	}
	// An explicit zero on one team disables remembering whichever order the
	// scopes are visited in; a later positive scope cannot override it.
	if _, err := a.store.CreateTeam(ctx, identity.Team{ID: "t-off", OrgID: "o-rem", Name: "Off", Slug: "off"}); err != nil {
		t.Fatal(err)
	}
	if err := a.store.UpsertMembership(ctx, identity.Membership{UserID: u.ID, TeamID: "t-off", Role: identity.RoleMember, JoinedAt: *now}); err != nil {
		t.Fatal(err)
	}
	putRemember(t, a, admin, mfa.ScopeForTeam("o-rem", "t-off"), 0)
	if d, err := a.RememberDuration(ctx, u.ID); err != nil || d != 0 {
		t.Fatalf("team-disabled remember duration = %v, %v; want disabled", d, err)
	}
}

// A remembered device is reused while it stands, its touch is throttled,
// and shortening the remember duration retires it on read and reuse.
func TestRememberDeviceLifecycle(t *testing.T) {
	a, _, admin, u := memoryActPods(t)
	now := proofClock(t, a, a)
	ctx := t.Context()
	// Disabled: nothing is remembered.
	if tok, _, err := a.RememberDevice(ctx, u.ID, "", "10.0.0.1", "ua-a", *now); err != nil || tok != "" {
		t.Fatalf("disabled remember issued %q, %v", tok, err)
	}
	putRemember(t, a, admin, mfa.PlatformScope(), 3600)
	tok, known, err := a.RememberDevice(ctx, u.ID, "", "10.0.0.1", "ua-a", *now)
	if err != nil || tok == "" || known {
		t.Fatalf("first issue: tok=%q known=%v err=%v", tok, known, err)
	}
	row, found := deviceRow(t, a, u.ID, tok)
	if !found || row.ID == "" || row.Digest == nil || len(row.Digest) == 0 {
		t.Fatalf("device row missing or digest empty: %+v", row)
	}
	// Reuse within a minute does not rewrite the touch fields.
	*now = now.Add(30 * time.Second)
	again, known, err := a.RememberDevice(ctx, u.ID, tok, "10.0.0.9", "ua-b", *now)
	if err != nil || again != tok || !known {
		t.Fatalf("reuse: tok=%q known=%v err=%v", again, known, err)
	}
	if d, _ := deviceRow(t, a, u.ID, tok); d.Network != "10.0.0.1" || d.UserAgent != "ua-a" {
		t.Fatalf("touch inside throttle window: %+v", d)
	}
	// Past the throttle the touch updates the client summary.
	*now = now.Add(time.Minute)
	if again, known, _ = a.RememberDevice(ctx, u.ID, tok, "10.0.0.9", "ua-b", *now); again != tok || !known {
		t.Fatal("reuse past the throttle window failed")
	}
	if d, _ := deviceRow(t, a, u.ID, tok); d.Network != "10.0.0.9" || d.UserAgent != "ua-b" {
		t.Fatalf("touch did not update: %+v", d)
	}
	// Shortening the effective duration stops remembering the device (the
	// new_device signal fires and the list is empty), while the structurally
	// live row stays so the browser is still recognised for the notice.
	putRemember(t, a, admin, mfa.PlatformScope(), 60)
	sig, err := a.Signals(ctx, RiskInputs{AccountID: u.ID, DeviceToken: tok, Network: "10.0.0.9", UserAgent: "ua-b", Transport: mfa.TransportPQ, Now: *now})
	if err != nil || sig&mfa.SignalNewDevice == 0 {
		t.Fatalf("shortened duration kept the device remembered: sig=%v err=%v", sig, err)
	}
	if _, found := deviceRow(t, a, u.ID, tok); !found {
		t.Fatal("recognised device row dropped on shortened duration")
	}
	if !a.KnownDevice(ctx, u.ID, tok, *now) {
		t.Fatal("browser no longer recognised after shortening")
	}
	if live, err := a.validDevices(ctx, u.ID); err != nil || len(live) != 0 {
		t.Fatalf("shortened duration still listed %d devices, %v", len(live), err)
	}
	// Reuse of the policy-expired token issues a fresh token instead.
	fresh, known, err := a.RememberDevice(ctx, u.ID, tok, "10.0.0.9", "ua-b", *now)
	if err != nil || fresh == "" || fresh == tok || known {
		t.Fatalf("reuse after shortening: fresh=%q known=%v err=%v", fresh, known, err)
	}
	if _, found := deviceRow(t, a, u.ID, tok); !found {
		t.Fatal("recognition row deleted by reuse")
	}
}

// Every risk signal the built-in evaluator owns is observable.
func TestBuiltInRiskSignals(t *testing.T) {
	a, _, admin, u := memoryActPods(t)
	now := proofClock(t, a, a)
	ctx := t.Context()
	putRemember(t, a, admin, mfa.PlatformScope(), 3600)
	// A first attempt from no device carries new_device and a classical
	// transport. With no strong proof on record the proof is stale.
	sig, err := a.Signals(ctx, RiskInputs{AccountID: u.ID, Transport: mfa.TransportClassical, Now: *now})
	if err != nil || sig&mfa.SignalNewDevice == 0 || sig&mfa.SignalClassicalTransport == 0 || sig&mfa.SignalStaleStrongProof == 0 {
		t.Fatalf("fresh baseline signals = %v, %v", sig.Rules(), err)
	}
	if unknown, err := a.Signals(ctx, RiskInputs{AccountID: u.ID, Transport: mfa.TransportUnknown, Now: *now}); err != nil || unknown&mfa.SignalClassicalTransport == 0 {
		t.Fatalf("unknown transport did not fail closed to classical: %v, %v", unknown.Rules(), err)
	}
	// Completing a held-factor enrollment records a strong proof: the stale
	// signal clears.
	session := signInForAct(t, a, u, challengeFixturePassword)
	completeEnrollment(t, a, session)
	fresh, err := a.Signals(ctx, RiskInputs{AccountID: u.ID, Transport: mfa.TransportPQ, Now: *now})
	if err != nil || fresh&mfa.SignalStaleStrongProof != 0 {
		t.Fatalf("stale after a strong proof = %v, %v", fresh.Rules(), err)
	}
	// A remembered device on the same client has no device signal; a
	// different network and user agent raise their own signals.
	tok, _, err := a.RememberDevice(ctx, u.ID, "", "10.0.0.1", "ua-a", *now)
	if err != nil {
		t.Fatal(err)
	}
	same, err := a.Signals(ctx, RiskInputs{AccountID: u.ID, DeviceToken: tok, Network: "10.0.0.1", UserAgent: "ua-a", Transport: mfa.TransportPQ, Now: *now})
	if err != nil || same&mfa.SignalNewDevice != 0 || same&mfa.SignalNewNetwork != 0 || same&mfa.SignalNewUserAgent != 0 || same&mfa.SignalClassicalTransport != 0 {
		t.Fatalf("known device signals = %v, %v", same.Rules(), err)
	}
	moved, err := a.Signals(ctx, RiskInputs{AccountID: u.ID, DeviceToken: tok, Network: "10.0.0.2", UserAgent: "ua-b", Transport: mfa.TransportPQ, Now: *now})
	if err != nil || moved&mfa.SignalNewNetwork == 0 || moved&mfa.SignalNewUserAgent == 0 || moved&mfa.SignalNewDevice != 0 {
		t.Fatalf("moved client signals = %v, %v", moved.Rules(), err)
	}
	// Recent failed sign-ins raise recent_failures.
	if _, err := a.store.RecordFailedLogin(ctx, u.ID, LockoutThreshold, now.Add(LockoutDuration)); err != nil {
		t.Fatal(err)
	}
	failed, err := a.Signals(ctx, RiskInputs{AccountID: u.ID, DeviceToken: tok, Network: "10.0.0.1", UserAgent: "ua-a", Transport: mfa.TransportPQ, Now: *now})
	if err != nil || failed&mfa.SignalRecentFailures == 0 {
		t.Fatalf("failed-login signal = %v, %v", failed.Rules(), err)
	}
	// A clone warning is reported within its window, cleared on demand, and
	// absent once its window has passed.
	a.RaiseCloneWarning(ctx, u.ID, *now)
	warned, err := a.Signals(ctx, RiskInputs{AccountID: u.ID, DeviceToken: tok, Network: "10.0.0.1", UserAgent: "ua-a", Transport: mfa.TransportPQ, Now: *now})
	if err != nil || warned&mfa.SignalCloneWarning == 0 {
		t.Fatalf("clone warning signal = %v, %v", warned.Rules(), err)
	}
	a.ClearCloneWarning(ctx, u.ID)
	cleared, err := a.Signals(ctx, RiskInputs{AccountID: u.ID, DeviceToken: tok, Network: "10.0.0.1", UserAgent: "ua-a", Transport: mfa.TransportPQ, Now: *now})
	if err != nil || cleared&mfa.SignalCloneWarning != 0 {
		t.Fatalf("cleared clone warning signal = %v, %v", cleared.Rules(), err)
	}
	a.RaiseCloneWarning(ctx, u.ID, *now)
	later := now.Add(mfa.CloneWarningWindow + time.Minute)
	windowed, err := a.Signals(ctx, RiskInputs{AccountID: u.ID, Transport: mfa.TransportPQ, Now: later})
	if err != nil || windowed&mfa.SignalCloneWarning != 0 || windowed&mfa.SignalStaleStrongProof != 0 {
		t.Fatalf("window-expired signals = %v, %v", windowed.Rules(), err)
	}
	// Once the recorded strong proof is older than StrongProofMaxAge the
	// stale signal returns.
	staleAt := now.Add(StrongProofMaxAge + time.Hour)
	stale, err := a.Signals(ctx, RiskInputs{AccountID: u.ID, Transport: mfa.TransportPQ, Now: staleAt})
	if err != nil || stale&mfa.SignalStaleStrongProof == 0 {
		t.Fatalf("old strong proof signal = %v, %v", stale.Rules(), err)
	}
}

// KnownDevice recognises a stored device independently of the remember
// duration, so the new-device notice does not depend on remembering.
func TestKnownDeviceAndNotice(t *testing.T) {
	a, _, admin, u := memoryActPods(t)
	now := proofClock(t, a, a)
	ctx := t.Context()
	putRemember(t, a, admin, mfa.PlatformScope(), 3600)
	tok, _, err := a.RememberDevice(ctx, u.ID, "", "10.0.0.1", "ua-a", *now)
	if err != nil {
		t.Fatal(err)
	}
	if !a.KnownDevice(ctx, u.ID, tok, *now) {
		t.Fatal("issued device not recognised")
	}
	// Disabling remember_seconds stops writing devices but still
	// recognises the stored one.
	putRemember(t, a, admin, mfa.PlatformScope(), 0)
	if d, err := a.RememberDuration(ctx, u.ID); err != nil || d != 0 {
		t.Fatalf("disabled duration = %v, %v", d, err)
	}
	if !a.KnownDevice(ctx, u.ID, tok, *now) {
		t.Fatal("stored device forgotten when remember was disabled")
	}
	if a.KnownDevice(ctx, u.ID, "not-a-device", *now) || a.KnownDevice(ctx, u.ID, "", *now) {
		t.Fatal("unknown token recognised")
	}
	if live, err := a.validDevices(ctx, u.ID); err != nil || len(live) != 0 {
		t.Fatalf("disabled remember duration still listed %d devices, %v", len(live), err)
	}
	// The structurally live row survives so the notice still recognises it.
	if _, found := deviceRow(t, a, u.ID, tok); !found || !a.KnownDevice(ctx, u.ID, tok, *now) {
		t.Fatal("disabled remember duration dropped browser recognition")
	}
	// The notice is throttled per account window, and mail is rendered.
	mailer := &captureMailer{}
	a.mailer = mailer
	a.SendNewDeviceNotice(ctx, u.ID, "ua-a", "10.0.0.0/24", *now)
	if _, ok := mailer.last(); !ok {
		t.Fatal("first new-device notice was not sent")
	}
	a.SendNewDeviceNotice(ctx, u.ID, "ua-b", "10.0.1.0/24", now.Add(time.Hour))
	if n := len(mailer.sent); n != 1 {
		t.Fatalf("notice sent %d times inside the window", n)
	}
	a.SendNewDeviceNotice(ctx, u.ID, "ua-c", "10.0.2.0/24", now.Add(mfa.DeviceNoticeWindow+time.Second))
	sent := mailer.sent
	if len(sent) != 2 || sent[1].Subject != "New sign-in to your iterion account" {
		t.Fatalf("notice after the window: %d messages", len(sent))
	}
	// A disabled mailer sends nothing.
	a.mailer = &disabledMailer{}
	a.SendNewDeviceNotice(ctx, u.ID, "ua-d", "10.0.3.0/24", now.Add(2*mfa.DeviceNoticeWindow+time.Second))
	if n := len(mailer.sent); n != 2 {
		t.Fatalf("disabled mailer sent %d messages", n)
	}
}

// Listing remembered devices is an ordinary read; revoking is an
// account-security action, refused for a risk-skipped session once
// step-ups are armed, and a forged actor identity cannot touch devices.
func TestRememberedDevicesAuthorization(t *testing.T) {
	a, b, admin, u := memoryActPods(t)
	now := proofClock(t, a, b)
	ctx := t.Context()
	// Platform policy: remember-device on, on_risk with no risk rule so a
	// primary-only opening skips the held factor.
	spec := mfa.PolicySpec{Mode: "on_risk", RememberSeconds: seconds(3600), RiskRules: []mfa.RiskRule{}}
	putPolicySpec(t, b, admin, mfa.PlatformScope(), spec)
	armProofs(*now, a, b)
	// Open and complete a first enrollment: the replacement session proved
	// the held factor.
	session := signInForAct(t, b, u, challengeFixturePassword)
	strong := completeEnrollment(t, b, session)
	ctx = WithRiskInputs(ctx, RiskInputs{Network: "10.0.0.1", UserAgent: "ua", Transport: mfa.TransportPQ, Now: *now})
	skippedResult, err := b.Login(ctx, u.Email, challengeFixturePassword, "ua", "10.0.0.1")
	if err != nil {
		t.Fatalf("on_risk skip login: %v", err)
	}
	skipped, err := b.signer.Verify(skippedResult.AccessToken)
	if err != nil {
		t.Fatal(err)
	}
	if skippedResult.StrongProof {
		t.Fatal("skipped opening reported a strong proof")
	}
	if tok, _, err := b.RememberDevice(ctx, u.ID, "", "10.0.0.1", "ua", *now); err != nil || tok == "" {
		t.Fatalf("issue device: %q %v", tok, err)
	}
	rows, err := b.RememberedDevices(ctx, strong)
	if err != nil || len(rows) != 1 {
		t.Fatalf("strong session list: %d rows, %v", len(rows), err)
	}
	if rows, err := b.RememberedDevices(ctx, skipped); err != nil || len(rows) != 1 {
		t.Fatalf("risk-skipped session could not list its own devices: %d rows, %v", len(rows), err)
	}
	if err := b.RevokeRememberedDevices(ctx, skipped); !errors.Is(err, ErrStepUp) {
		t.Fatalf("risk-skipped session revoked devices: %v", err)
	}
	if rows, _ = b.RememberedDevices(ctx, strong); len(rows) != 1 {
		t.Fatal("refused revoke removed a device")
	}
	if err = b.RevokeRememberedDevice(ctx, strong, "other-device-id"); err != nil {
		t.Fatalf("revoke own non-existent id: %v", err)
	}
	if rows, _ = b.RememberedDevices(ctx, strong); len(rows) != 1 {
		t.Fatal("unrelated revoke removed a device")
	}
	// A token that derives no identity cannot manage devices.
	forged := Identity{UserID: u.ID, Credential: CredentialAccessToken, ExpiresAt: now.Add(time.Hour)}
	if _, err := b.RememberedDevices(ctx, forged); err == nil {
		t.Fatal("forged identity listed devices")
	}
	if err := b.RevokeRememberedDevices(ctx, strong); err != nil {
		t.Fatalf("strong session revoke all: %v", err)
	}
	if rows, _ = b.RememberedDevices(ctx, strong); len(rows) != 0 {
		t.Fatal("revoke all left devices")
	}
}

type failingDeviceStore struct {
	*mfa.MemoryStore
	err error
}

func (f failingDeviceStore) DeviceByDigest(context.Context, string, string, []byte) (mfa.RememberedDevice, bool, error) {
	return mfa.RememberedDevice{}, false, f.err
}

type storeWithoutRisk struct{ mfa.Store }

type sessionsWithoutProof struct{ SessionStore }

// A failed device read does not silently rotate the browser onto a fresh
// cookie and row.
func TestDeviceStoreReadErrorDoesNotRotate(t *testing.T) {
	a, _, admin, u := memoryActPods(t)
	now := proofClock(t, a, a)
	ctx := t.Context()
	putRemember(t, a, admin, mfa.PlatformScope(), 3600)
	tok, _, err := a.RememberDevice(ctx, u.ID, "", "10.0.0.1", "ua-a", *now)
	if err != nil {
		t.Fatal(err)
	}
	orig := a.records.store
	base, ok := orig.(*mfa.MemoryStore)
	if !ok {
		t.Fatalf("unexpected store type %T", orig)
	}
	injected := errors.New("device read failed")
	a.records.store = failingDeviceStore{base, injected}
	defer func() { a.records.store = orig }()
	if _, _, err := a.RememberDevice(ctx, u.ID, tok, "10.0.0.1", "ua-a", *now); !errors.Is(err, injected) {
		t.Fatalf("device read error: got %v, want %v", err, injected)
	}
	rows, err := base.DevicesByUser(ctx, u.ID)
	if err != nil || len(rows) != 1 {
		t.Fatalf("failed read rotated the device: %d rows, %v", len(rows), err)
	}
}

type failingUserRead struct {
	identity.Store
	err error
}

func (f failingUserRead) GetUser(context.Context, string) (identity.User, error) {
	return identity.User{}, f.err
}

type brokenDeviceKeyRing struct{ mfa.KeyRing }

func (brokenDeviceKeyRing) DeriveKey(string, string) ([]byte, error) {
	return nil, errors.New("injected key derivation failure")
}

// A store or device-key failure during recognition reads as an unknown
// browser, so the new-device notice still goes out, and each failure source
// is logged.
func TestKnownDeviceFailureIsLogged(t *testing.T) {
	injected := errors.New("injected store failure")
	cases := []struct {
		name string
		fail func(t *testing.T, a *Service, base *mfa.MemoryStore)
		want string
	}{
		{"device store missing", func(_ *testing.T, a *Service, base *mfa.MemoryStore) { a.records.store = storeWithoutRisk{base} }, "device store unavailable"},
		{"device key", func(t *testing.T, a *Service, base *mfa.MemoryStore) {
			ring, ok := a.records.acts.ring.(mfa.KeyRing)
			if !ok {
				t.Fatalf("act ring %T is not an mfa key ring", a.records.acts.ring)
			}
			factors, err := mfa.NewService(base, brokenDeviceKeyRing{ring}, mfa.Options{Now: a.now, RecordsArmed: a.records.Armed})
			if err != nil {
				t.Fatal(err)
			}
			a.records.factors = factors
		}, "device key unavailable"},
		{"device read", func(_ *testing.T, a *Service, base *mfa.MemoryStore) {
			a.records.store = failingDeviceStore{base, injected}
		}, injected.Error()},
		{"account read", func(_ *testing.T, a *Service, _ *mfa.MemoryStore) { a.store = failingUserRead{a.store, injected} }, injected.Error()},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a, _, admin, u := memoryActPods(t)
			now := proofClock(t, a, a)
			ctx := t.Context()
			putRemember(t, a, admin, mfa.PlatformScope(), 3600)
			tok, _, err := a.RememberDevice(ctx, u.ID, "", "10.0.0.1", "ua-a", *now)
			if err != nil {
				t.Fatal(err)
			}
			if !a.KnownDevice(ctx, u.ID, tok, *now) {
				t.Fatal("control: issued device not recognised")
			}
			base, ok := a.records.store.(*mfa.MemoryStore)
			if !ok {
				t.Fatalf("unexpected store type %T", a.records.store)
			}
			var logs bytes.Buffer
			a.logger = iterlog.New(iterlog.LevelWarn, &logs)
			tc.fail(t, a, base)
			if a.KnownDevice(ctx, u.ID, tok, *now) {
				t.Fatal("failed recognition read recognised the browser")
			}
			if got := logs.String(); !strings.Contains(got, "device recognition failed") || !strings.Contains(got, tc.want) {
				t.Fatalf("recognition failure not logged: %q", got)
			}
		})
	}
}

// A failed account read drops the new-device notice with a log line; the
// same call with a readable account sends it.
func TestNewDeviceNoticeAccountReadFailureIsLogged(t *testing.T) {
	a, _, _, u := memoryActPods(t)
	now := proofClock(t, a, a)
	ctx := t.Context()
	mailer := &captureMailer{}
	var logs bytes.Buffer
	orig := a.store
	a.mailer, a.logger = mailer, iterlog.New(iterlog.LevelWarn, &logs)
	injected := errors.New("injected account read failure")
	a.store = failingUserRead{orig, injected}
	a.SendNewDeviceNotice(ctx, u.ID, "ua-a", "10.0.0.0/24", *now)
	if n := len(mailer.sent); n != 0 {
		t.Fatalf("notice sent %d messages without a readable account", n)
	}
	if got := logs.String(); !strings.Contains(got, "new-device notice not sent") || !strings.Contains(got, injected.Error()) {
		t.Fatalf("dropped notice not logged: %q", got)
	}
	a.store = orig
	a.SendNewDeviceNotice(ctx, u.ID, "ua-a", "10.0.0.0/24", *now)
	if n := len(mailer.sent); n != 1 {
		t.Fatalf("control: readable account sent %d notices, want 1", n)
	}
}

// Missing optional risk or proof store interfaces fail closed instead of
// silently dropping the clone-warning and stale-proof signals.
func TestSignalsFailClosedWithoutRiskOrProofStores(t *testing.T) {
	a, _, _, u := memoryActPods(t)
	now := proofClock(t, a, a)
	ctx := t.Context()
	origStore, origSessions := a.records.store, a.sessions
	a.records.store = storeWithoutRisk{origStore}
	sig, err := a.Signals(ctx, RiskInputs{AccountID: u.ID, Transport: mfa.TransportPQ, Now: *now})
	if err == nil || sig != mfa.AllSignals() {
		t.Fatalf("missing risk store: sig=%v err=%v; want all signals and error", sig.Rules(), err)
	}
	a.records.store = origStore
	a.sessions = sessionsWithoutProof{origSessions}
	sig, err = a.Signals(ctx, RiskInputs{AccountID: u.ID, Transport: mfa.TransportPQ, Now: *now})
	if err == nil || sig != mfa.AllSignals() {
		t.Fatalf("missing proof store: sig=%v err=%v; want all signals and error", sig.Rules(), err)
	}
	a.sessions = origSessions
}

// Listing only sweeps rows that are structurally dead; a policy-shortened
// device stays recognised until its own expiry.
func TestDeviceSweepOnlyStructural(t *testing.T) {
	a, _, admin, u := memoryActPods(t)
	now := proofClock(t, a, a)
	ctx := t.Context()
	putRemember(t, a, admin, mfa.PlatformScope(), 3600)
	tok, _, err := a.RememberDevice(ctx, u.ID, "", "10.0.0.1", "ua-a", *now)
	if err != nil {
		t.Fatal(err)
	}
	putRemember(t, a, admin, mfa.PlatformScope(), 0)
	if live, err := a.validDevices(ctx, u.ID); err != nil || len(live) != 0 {
		t.Fatalf("disabled duration listed %d devices, %v", len(live), err)
	}
	if _, found := deviceRow(t, a, u.ID, tok); !found {
		t.Fatal("disabled duration swept a structurally live row")
	}
	*now = now.Add(2 * time.Hour)
	if live, err := a.validDevices(ctx, u.ID); err != nil || len(live) != 0 {
		t.Fatalf("expired device listed %d, %v", len(live), err)
	}
	if _, found := deviceRow(t, a, u.ID, tok); found {
		t.Fatal("structurally expired row not swept by the list")
	}
	if a.KnownDevice(ctx, u.ID, tok, *now) {
		t.Fatal("expired device still recognised")
	}
}
