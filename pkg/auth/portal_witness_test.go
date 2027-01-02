package auth

import (
	"errors"
	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
)

// The operator service shares all records with the two live pods. Its
// offline authority is never enabled on the HTTP service under test.
func operatorReset(t *testing.T, s *Service, u identity.User) ResetResult {
	t.Helper()
	op := &Service{offline: true, store: s.store, sessions: s.sessions, records: s.records, passwords: s.passwords, now: s.now, writePAT: s.writePAT}
	result, err := op.OfflineReset(t.Context(), u.Email)
	checkRecord(t, err)
	if result.Temporary == "" || result.Replayed || result.User.Status != identity.UserStatusPendingPasswordChange {
		t.Fatal("offline reset did not issue a pending password")
	}
	return result
}

func completeEnrollment(t *testing.T, s *Service, id Identity) Identity {
	t.Helper()
	actor, _, _ := enrollForRemoval(t, s, id)
	return actor
}
func enrollForRemoval(t *testing.T, s *Service, id Identity) (Identity, string, string) {
	t.Helper()
	ctx := t.Context()
	offer, err := s.BeginTOTP(ctx, id, mfa.TransportPQ)
	checkRecord(t, err)
	res, err := s.FinishTOTP(ctx, id, offer.ID, offer.Ticket, confirmBootEnrollment(t, offer.URI, s.now()), mfa.TransportPQ, "ua", "ip")
	checkRecord(t, err)
	if res.Session == nil || res.Session.Restricted || len(res.Codes) == 0 {
		t.Fatal("first enrollment did not grant a full replacement")
	}
	next, err := s.signer.Verify(res.Session.AccessToken)
	checkRecord(t, err)
	return next, res.Codes[0], offer.URI
}

func assertPlatform(t *testing.T, s *Service, id Identity, wantRestricted bool) {
	t.Helper()
	_, v, err := s.presentation(t.Context(), id, mfa.PlatformScope(), mfa.Check)
	checkRecord(t, err)
	if v.Restricted() != wantRestricted {
		t.Fatal("wrong platform landing")
	}
}

func portalWitnesses(t *testing.T) {
	portalActs(t)
	portalGrants(t)
	extraGrantWitnesses(t)
	t.Run("W29/Admin", func(t *testing.T) {
		s, u := unmanagedPasswordFixture(t, true)
		askReset(t, s, u)
		_, err := s.ConfirmPasswordReset(t.Context(), "synthetic", replacementPassword, "ua", "ip")
		checkRecord(t, err)
		pendingBoot(t, s, u)
		if !bootUser(t, s).Provenance.Password.Anchors.Contains(mfa.Mail) {
			t.Fatal("status discarded mail anchor")
		}
		res, err := s.ChangePasswordPending(t.Context(), u.Email, replacementPassword, "third-password", "ua", "ip")
		checkRecord(t, err)
		_, a, err := s.facts(t.Context(), bootUser(t, s))
		checkRecord(t, err)
		if !res.Restricted || !a.RecoveryPending() || !bootUser(t, s).Provenance.Password.Anchors.Contains(mfa.Mail) {
			t.Fatal("pending rotation laundered mail")
		}
	})
	t.Run("W49/Admin", func(t *testing.T) {
		s, u := unmanagedPasswordFixture(t, true)
		askReset(t, s, u)
		_, err := s.ConfirmPasswordReset(t.Context(), "synthetic", replacementPassword, "ua", "ip")
		checkRecord(t, err)
		if !bootUser(t, s).Provenance.Password.Anchors.Contains(mfa.Mail) {
			t.Fatal("missing initial mail anchor")
		}
		reset := operatorReset(t, s, bootUser(t, s))
		if len(reset.User.Provenance.Password.Anchors) != 0 {
			t.Fatal("offline credential retained mailbox trust")
		}
		res, err := s.ChangePasswordPending(t.Context(), u.Email, reset.Temporary, "third-password", "ua", "ip")
		checkRecord(t, err)
		id, err := s.signer.Verify(res.AccessToken)
		checkRecord(t, err)
		next := completeEnrollment(t, s, id)
		assertPlatform(t, s, next, false)
		called := false
		_, err = s.StandingWrite(t.Context(), next, "example-platform-act", nil, func(w Write) error { _ = w.Context(); called = true; return nil })
		if err != nil || !called {
			t.Fatalf("platform action refused: %v", err)
		}
	})
	t.Run("W188/Admin", func(t *testing.T) {
		for _, reboot := range []bool{false, true} {
			s, u := passwordFixture(t, true)
			reset := operatorReset(t, s, u)
			pw := initialPassword
			if reboot {
				boot(t, s)
			} else {
				s.bootstrapAdminPassword = ""
				pw = "operator-chosen-password"
				_, err := s.ChangePasswordPending(t.Context(), u.Email, reset.Temporary, pw, "ua", "ip")
				checkRecord(t, err)
				s.bootstrapAdminPassword = initialPassword
			}
			actor := signInForAct(t, s, u, pw)
			assertPlatform(t, s, actor, false)
			completeEnrollment(t, s, actor)
		}
	})
	t.Run("W189/Admin", func(t *testing.T) {
		s, u := passwordFixture(t, false)
		reset := operatorReset(t, s, u)
		_, a, err := s.facts(t.Context(), reset.User)
		checkRecord(t, err)
		if a.Protected() || s.records.Armed() {
			t.Fatal("premature protection")
		}
		if _, err = s.RegenerateRecovery(t.Context(), Identity{UserID: u.ID}, mfa.TransportPQ); err == nil {
			t.Fatal("issued recovery batch before claim")
		}
	})
	t.Run("W205/Admin", func(t *testing.T) {
		for _, offline := range []bool{false, true} {
			s, other, actor, u := adminActServices(t)
			old := signInForAct(t, s, u, "synthetic fixture only")
			if offline {
				operatorReset(t, s, u)
			} else {
				_, err := s.ResetAccount(t.Context(), actor, u)
				checkRecord(t, err)
			}
			expectEnded(t, other, old)
		}
	})
	t.Run("W1408/Admin", func(t *testing.T) {
		s, other, actor, u := adminActServices(t)
		r, err := s.ResetAccount(t.Context(), actor, u)
		checkRecord(t, err)
		if _, err = s.Login(t.Context(), u.Email, r.Temporary, "ua", "ip"); !errors.Is(err, ErrPasswordChangeRequired) {
			t.Fatal("pending credential opened a session")
		}
		// A legacy lineage is still revocable even though today's login
		// refuses the pending password before issuing a session.
		old, err := s.OpenSessionForTest(t.Context(), u.ID)
		checkRecord(t, err)
		_, err = other.ChangePasswordPending(t.Context(), u.Email, r.Temporary, replacementPassword, "ua", "ip")
		checkRecord(t, err)
		expectEnded(t, s, Identity{UserID: u.ID, SessionLineage: old.ID, SessionGeneration: old.Generation, Credential: CredentialAccessToken})
	})
	for _, test := range []string{"W296", "W298"} {
		t.Run(test+"/Admin", func(t *testing.T) {
			s := bootService(t, "", false)
			result := boot(t, s)
			if !result.Temporary {
				t.Fatal("initial issuance event missing")
			}
			// D1 withholds bootstrap material. Install an equivalent, synthetic
			// pending hash in the fixture, preserving the initial issuance event.
			installBootPassword(t, s, initialPassword, false)
			u := bootUser(t, s)
			_, err := s.ChangePasswordPending(t.Context(), u.Email, initialPassword, replacementPassword, "ua", "ip")
			checkRecord(t, err)
			if test == "W296" {
				boot(t, s)
			}
			armBoot(t, s)
			_, a, err := s.facts(t.Context(), bootUser(t, s))
			checkRecord(t, err)
			if !a.Protected() || !bootUser(t, s).Provenance.Password.Designated {
				t.Fatal("missing protection for the chosen credential")
			}
			id := signInForAct(t, s, u, replacementPassword)
			assertPlatform(t, s, id, false)
			completeEnrollment(t, s, id)
		})
	}
	t.Run("W900/Admin", func(t *testing.T) {
		s, u := passwordFixture(t, false)
		installBootPassword(t, s, replacementPassword, false)
		current := bootUser(t, s)
		p := current.Provenance.Clone()
		p.BootstrapVerifier = ""
		_, err := s.store.PatchUser(t.Context(), u.ID, identity.UserPatch{Provenance: p})
		checkRecord(t, err)
		s.bootstrapAdminPassword = replacementPassword
		result := boot(t, s)
		after := bootUser(t, s)
		if result.Rotated || result.Installed || after.PasswordHash != current.PasswordHash || after.Provenance.BootstrapVerifier == "" {
			t.Fatal("aligned migration changed a credential")
		}
		armBoot(t, s)
		id := signInForAct(t, s, u, replacementPassword)
		assertPlatform(t, s, id, false)
		completeEnrollment(t, s, id)
	})
}

// The password is deliberately verified before arming in this fixture.
// A presentation can remain valid long after its proof ceased to be fresh.
func portalActs(t *testing.T) {
	t.Run("W222/Admin", func(t *testing.T) {
		for _, armed := range []bool{false, true} {
			s, u := passwordFixture(t, false)
			ctx := t.Context()
			id := signInForAct(t, s, u, initialPassword)
			opened, err := s.Register(ctx, "target@example.org", replacementPassword, "target", "", "ua", "ip")
			checkRecord(t, err)
			grant := true
			target, _, err := s.ChangeAccount(ctx, id, opened.User, identity.UserPatch{IsSuperAdmin: &grant})
			checkRecord(t, err)
			if armed {
				armBoot(t, s)
			}
			now := s.now().Add(72 * time.Hour)
			s.now = func() time.Time { return now }
			id.ExpiresAt = now.Add(time.Hour)
			demote := false
			address := "new@example.org"
			disabled, active, pending := identity.UserStatusDisabled, identity.UserStatusActive, identity.UserStatusPendingPasswordChange
			for _, patch := range []identity.UserPatch{{IsSuperAdmin: &grant}, {IsSuperAdmin: &demote}, {Email: &address}, {Status: &disabled}, {Status: &active}, {Status: &pending}} {
				if _, _, err = s.ChangeAccount(ctx, id, target, patch); !errors.Is(err, ErrStepUp) {
					t.Fatalf("stale proof accepted or wrong refusal for admin patch, armed=%t: %v", armed, err)
				}
			}
			if _, err = s.ResetAccount(ctx, id, target); !errors.Is(err, ErrStepUp) {
				t.Fatalf("admin reset: %v", err)
			}
			if _, err = s.beginErasure(WithIdentity(ctx, id), target, &EraseResult{}); !errors.Is(err, ErrStepUp) {
				t.Fatalf("admin erasure: %v", err)
			}
			live, err := s.store.GetUser(ctx, target.ID)
			checkRecord(t, err)
			if !live.IsSuperAdmin || live.Status != active || live.Email != target.Email || live.CredentialVersion != target.CredentialVersion {
				t.Fatal("rejected act touched target")
			}
		}
	})
	t.Run("W275/Admin", permanentRoleBeforeRecords)
	for _, test := range []string{"W809", "W1300", "W1002"} {
		t.Run(test+"/Admin", func(t *testing.T) {
			s, u := passwordFixture(t, false)
			ctx := t.Context()
			if test == "W1002" {
				replaceBoundHash(t, s, u, initialPassword)
			} else {
				s.bootstrapAdminPassword = ""
			}
			armBoot(t, s)
			actor := signInForAct(t, s, u, initialPassword)
			assertPlatform(t, s, actor, false)
			enrolled, code, _ := enrollForRemoval(t, s, actor)
			ext := oidc.ExternalUser{Provider: "google", Subject: "g", Email: u.Email, Name: "test"}
			if test == "W1300" {
				_, err := s.LinkExternalToUser(ctx, ext, u.ID, enrolled.SessionLineage, enrolled.SessionGeneration)
				checkRecord(t, err)
			}
			if test == "W1002" {
				replaceBoundHash(t, s, bootUser(t, s), initialPassword)
			}
			removeBootCredentials(t, s, enrolled, code, func() (LoginResult, error) { return s.Login(ctx, u.Email, initialPassword, "ua", "ip") })
			current := bootUser(t, s)
			if !current.Provenance.Marked || !current.Provenance.Password.Designated {
				t.Fatal("last removal failed to mark and designate")
			}
			if test == "W1002" {
				actor = signInForAct(t, s, u, initialPassword)
				assertPlatform(t, s, actor, false)
				completeEnrollment(t, s, actor)
				return
			}
			askReset(t, s, current)
			_, err := s.ConfirmPasswordReset(ctx, "synthetic", replacementPassword, "ua", "ip")
			checkRecord(t, err)
			if !bootUser(t, s).Provenance.Password.Anchors.Contains(mfa.Mail) {
				t.Fatal("lost protection after last removal")
			}
			if test == "W1300" {
				result, err := s.LoginWithExternal(ctx, ext, "ua", "ip")
				checkRecord(t, err)
				if !result.Restricted {
					t.Fatal("link displaced designation")
				}
				id, err := s.signer.Verify(result.AccessToken)
				checkRecord(t, err)
				if _, _, err = s.StandingFor(ctx, id, ""); !errors.Is(err, ErrRestricted) {
					t.Fatal("unrestricted team use")
				}
				return
			}
			boot(t, s)
			mailed := signInForAct(t, s, u, replacementPassword)
			assertPlatform(t, s, mailed, true)
			if _, err = s.BeginTOTP(ctx, mailed, mfa.TransportPQ); err == nil {
				t.Fatal("mailed password enrolled")
			}
		})
	}
}

func replaceBoundHash(t *testing.T, s *Service, u identity.User, pw string) {
	t.Helper()
	hash, err := s.passwords.Hash(t.Context(), u.ID, pw)
	checkRecord(t, err)
	p := u.Provenance.Clone()
	if !p.RebindPassword(u.PasswordHash, hash) {
		t.Fatal("missing password stamp")
	}
	_, err = s.store.PatchUser(t.Context(), u.ID, identity.UserPatch{PasswordHash: &hash, IfPasswordHash: &u.PasswordHash, Provenance: p, IfProvenance: &u.Provenance})
	checkRecord(t, err)
}

func removeBootCredentials(t *testing.T, s *Service, id Identity, code string, login func() (LoginResult, error)) {
	t.Helper()
	ctx := t.Context()
	held, err := s.ListFactors(ctx, id)
	checkRecord(t, err)
	var totp, recovery string
	for _, c := range held {
		switch c.Method {
		case mfa.KindTOTP:
			totp = c.ID
		case mfa.KindRecovery:
			recovery = c.ID
		}
	}
	if totp == "" || recovery == "" {
		t.Fatal("missing held credentials")
	}
	_, err = s.RemoveFactor(ctx, id, totp, "ua", "ip")
	checkRecord(t, err)
	_, err = login()
	var challenge *ChallengeError
	if !errors.As(err, &challenge) {
		t.Fatalf("recovery not required after removing TOTP: %v", err)
	}
	next, err := s.VerifySecondFactor(ctx, challenge.Prompt.Ticket, mfa.KindRecovery, recovery, code, "ua", "ip")
	checkRecord(t, err)
	latest, err := s.signer.Verify(next.AccessToken)
	checkRecord(t, err)
	_, err = s.RemoveFactor(ctx, latest, recovery, "ua", "ip")
	checkRecord(t, err)
	checkBootFactors(t, s, 0)
}

func portalGrants(t *testing.T) {
	t.Run("W84/Grants", func(t *testing.T) {
		s, u := unmanagedPasswordFixture(t, false)
		before, err := s.Login(t.Context(), u.Email, initialPassword, "ua", "ip")
		checkRecord(t, err)
		actor, err := s.signer.Verify(before.AccessToken)
		checkRecord(t, err)
		askReset(t, s, u)
		_, err = s.ConfirmPasswordReset(t.Context(), "synthetic", replacementPassword, "ua", "ip")
		checkRecord(t, err)
		expectEnded(t, s, actor)
		if _, err = s.Refresh(t.Context(), before.RefreshToken, "ua", "ip"); err == nil {
			t.Fatal("old refresh accepted after reset")
		}
	})
}

func permanentRoleBeforeRecords(t *testing.T) {
	s, other := passwordFixture(t, false)
	ctx := t.Context()
	ext := oidc.ExternalUser{Provider: "google", Subject: "external", Name: "external", Email: "external@example.org"}
	created, err := s.LoginWithExternal(ctx, ext, "ua", "ip")
	checkRecord(t, err)
	u, err := s.store.GetUser(ctx, created.User.ID)
	checkRecord(t, err)
	promote := true
	u.Provenance.SetPlatformRole(true, s.now())
	u, err = s.store.PatchUser(ctx, u.ID, identity.UserPatch{IsSuperAdmin: &promote, Provenance: u.Provenance})
	checkRecord(t, err)
	login, err := s.LoginWithExternal(ctx, ext, "ua", "ip")
	checkRecord(t, err)
	id, err := s.signer.Verify(login.AccessToken)
	checkRecord(t, err)
	if _, _, err = s.ChangeAccount(ctx, id, other, identity.UserPatch{IsSuperAdmin: &promote}); !errors.Is(err, ErrStepUp) {
		t.Fatalf("untimed assertion authorized a grant: %v", err)
	}
	askReset(t, s, u)
	result, err := s.ConfirmPasswordReset(ctx, "synthetic", replacementPassword, "ua", "ip")
	checkRecord(t, err)
	actor, err := s.signer.Verify(result.AccessToken)
	checkRecord(t, err)
	_, _, err = s.ChangeAccount(ctx, actor, other, identity.UserPatch{IsSuperAdmin: &promote})
	checkRecord(t, err)
}
