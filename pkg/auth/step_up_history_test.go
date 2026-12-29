package auth

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
	"github.com/iterion-cloud/iterion/pkg/identity"
)

// The model allows a voluntary second primary at sign-in. The browser
// asks for it only when recovery needs one. Feed two independently
// verified primaries to the same Open decision and conditional writer.
// Never use a carried proof as the second primary of a step-up.
func openingPair(t *testing.T, s *Service, one, two Identity, repair bool) {
	t.Helper()
	ctx := t.Context()
	proofs := []mfa.Proof{matrixProofs(t, s, one)[0], matrixProofs(t, s, two)[0]}
	if one.UserID != two.UserID || one.SessionLineage == two.SessionLineage || !proofs[0].Unproven {
		t.Fatal("invalid primary history fixture")
	}
	err := s.records.acts.runner.Run(ctx, func(tx context.Context) error {
		u, request, err := s.presentationRequest(tx, one, mfa.AccountScope(), mfa.Check)
		if err != nil {
			return err
		}
		request.Use, request.Carried, request.Verified = mfa.Open, mfa.Assurance{}, proofs
		d := mfa.Evaluate(request)
		if d.Outcome != mfa.Full || len(d.Verdict.Assurance().Latest()) != 2 ||
			repair && (len(d.Changes) != 1 || !d.Changes[0].Proved || d.Changes[0].ID != proofs[0].FactorID) ||
			!repair && len(d.Changes) != 0 {
			return errors.New("wrong repair decision for independently verified primaries")
		}
		return s.applyProofChanges(tx, u, request.Account, d, &mfa.PreparedVerification{}, nil)
	})
	checkRecord(t, err)
}

func verifiedLinkLogin(t *testing.T, s *Service, ext oidc.ExternalUser) Identity {
	t.Helper()
	ext.AuthTime = s.now()
	session, err := s.LoginWithExternal(t.Context(), ext, "ua", "ip")
	checkRecord(t, err)
	id, err := s.signer.Verify(session.AccessToken)
	checkRecord(t, err)
	if session.Restricted {
		t.Fatal("unproven primary did not reach a full opening")
	}
	return id
}

func stepUpHistories(t *testing.T, pods atomicPods) {
	t.Run("W239/UnprovenLink", func(t *testing.T) {
		a, b, admin, u := pods(t)
		now := proofClock(t, a, b)
		// Keep access valid beyond the simulated three-day proof age.
		a.signer.accessTTL, b.signer.accessTTL = 4*24*time.Hour, 4*24*time.Hour
		ctx := t.Context()
		row, err := a.store.GetUser(ctx, admin.UserID)
		checkRecord(t, err)
		stale := signInForAct(t, a, row, challengeFixturePassword)
		_, owner := openedStep(t, a, u)
		victim, err := b.Register(ctx, "victim@example.test", challengeFixturePassword, "Second admin", "", "ua", "ip")
		checkRecord(t, err)
		enrolled := promoteForPolicy(t, b, admin, victim.User)
		enrollChallengeFixture(t, b, enrolled)
		*now = now.Add(3 * 24 * time.Hour)
		bad := oidc.ExternalUser{Provider: "oidc", Subject: "dormant", Email: row.Email}
		good := oidc.ExternalUser{Provider: "oidc", Subject: "owner", Email: u.Email}
		linkFixture(t, a, stale, bad)
		linkFixture(t, b, owner, good)
		id := verifiedLinkLogin(t, b, bad)
		yes := true
		u, err = a.store.GetUser(ctx, u.ID)
		checkRecord(t, err)
		if _, _, err = a.ChangeAccount(WithTarget(ctx, u), id, u, identity.UserPatch{IsSuperAdmin: &yes}); !errors.Is(err, ErrStepUp) {
			t.Fatal("unproven link not denied at platform role proof")
		}
		enrolled, err = b.store.GetUser(ctx, enrolled.ID)
		checkRecord(t, err)
		if _, err = b.ResetAccount(ctx, id, enrolled); !errors.Is(err, ErrStepUp) {
			t.Fatal("unproven link not denied at reset proof")
		}
		if _, err = a.BeginTOTP(ctx, id, mfa.TransportPQ); !errors.Is(err, ErrStepUp) {
			t.Fatal("unproven link proved enrollment")
		}
		_, pass := openedStep(t, a, u)
		openingPair(t, a, verifiedLinkLogin(t, b, good), pass, true)
		persistedEnrollment(t, b, a, verifiedLinkLogin(t, a, good))
		armProofs(*now, a, b)
		if _, err = b.StartLink(ctx, verifiedLinkLogin(t, a, bad), "google"); !errors.Is(err, ErrStepUp) {
			t.Fatal("unproven primary authorized a second link after activation")
		}
	})
	t.Run("W257/TwoUnproven", func(t *testing.T) {
		a, b, _, u := pods(t)
		now := proofClock(t, a, b)
		// Keep access valid beyond the simulated three-day proof age.
		a.signer.accessTTL, b.signer.accessTTL = 4*24*time.Hour, 4*24*time.Hour
		_, id := openedStep(t, a, u)
		*now = now.Add(3 * 24 * time.Hour)
		first := oidc.ExternalUser{Provider: "google", Subject: "first", Email: u.Email}
		second := oidc.ExternalUser{Provider: "github", Subject: "second", Email: u.Email}
		linkFixture(t, a, id, first)
		linkFixture(t, b, id, second)
		armProofs(*now, a, b)
		one, two := verifiedLinkLogin(t, a, first), verifiedLinkLogin(t, b, second)
		openingPair(t, a, one, two, false)
		openingPair(t, b, two, one, false)
		if _, err := a.BeginTOTP(t.Context(), verifiedLinkLogin(t, b, first), mfa.TransportPQ); !errors.Is(err, ErrStepUp) {
			t.Fatal("two unproven primaries authorized enrollment")
		}
	})
	for _, name := range []string{"password", "google", "reset", "unproven", "providerOnly"} {
		t.Run("W285/PasswordHistory/"+name, func(t *testing.T) {
			a, b, admin, u := pods(t)
			ctx := t.Context()
			now := proofClock(t, a, b)
			ext := oidc.ExternalUser{Provider: "google", Subject: "history", Email: u.Email}
			current := challengeFixturePassword
			if name == "providerOnly" {
				ext.Email = "external-only@example.test"
				id := verifiedLinkLogin(t, a, ext)
				if _, err := b.ChangePassword(WithIdentity(ctx, id), id.UserID, "", replacementPassword, "ua", "ip"); err == nil {
					t.Fatal("set password without reproof")
				}
				return
			}
			if name == "google" || name == "unproven" {
				// W285 begins with an independently established primary.
				// An address auto-link would instead be anchored to mail.
				row := identity.OIDCLink{UserID: u.ID, Provider: ext.Provider, ProviderUserID: ext.Subject, CreatedAt: *now}
				row.Provenance = row.BindLink(historicLink(row, *now, ""), *now)
				checkRecord(t, a.store.UpsertOIDCLink(ctx, row))
				prev, err := a.store.GetUser(ctx, u.ID)
				checkRecord(t, err)
				p := prev.Provenance.Clone()
				p.RecordLink(row, *now, 0)
				_, err = a.store.PatchUser(ctx, u.ID, identity.UserPatch{Provenance: p})
				checkRecord(t, err)
			}
			if name == "reset" {
				enrollChallengeFixture(t, b, u)
				target, err := a.store.GetUser(ctx, u.ID)
				checkRecord(t, err)
				reset, err := a.ResetAccount(ctx, admin, target)
				checkRecord(t, err)
				current = "synthetic prior rotation"
				_, err = b.ChangePasswordPending(ctx, u.Email, reset.Temporary, current, "ua", "ip")
				checkRecord(t, err)
			}
			if name == "unproven" {
				// No current writer can produce this historical input.
				prev, err := a.store.GetUser(ctx, u.ID)
				checkRecord(t, err)
				p := prev.Provenance.Clone()
				p.Password.SessionWritten, p.Password.Unproven = true, true
				_, err = b.store.PatchUser(ctx, u.ID, identity.UserPatch{Provenance: p})
				checkRecord(t, err)
			}
			id := signInForAct(t, a, u, current)
			_, err := b.ChangePassword(WithIdentity(ctx, id), id.UserID, current, replacementPassword, "ua", "ip")
			checkRecord(t, err)
			armProofs(*now, a, b)
			next := signInForAct(t, b, u, replacementPassword)
			if name == "unproven" {
				if _, err = a.StartLink(ctx, next, "oidc"); !errors.Is(err, ErrStepUp) {
					t.Fatal("reproof of an unproven password authorized linking")
				}
				if _, err = b.BeginTOTP(ctx, next, mfa.TransportPQ); !errors.Is(err, ErrStepUp) {
					t.Fatal("reproof of an unproven password authorized enrollment")
				}
				openingPair(t, b, next, verifiedLinkLogin(t, a, ext), true)
				next = signInForAct(t, a, u, replacementPassword)
			}
			persistedEnrollment(t, b, a, next)
		})
	}
}

// The legacy lineage carries no proof object, but the account already
// depends on X. Proving both identities together may establish the second
// primary. It must not remove X from the grant or enrollment it sponsors.
func legacyProof(t *testing.T) {
	f := newRecordsFixture(t, "a")
	// The provider created this account. A later link would instead
	// represent an automatic mailbox match.
	f.link(t, "a", f.slug, "", f.now.Add(-time.Hour))
	f.now = time.Now().UTC().Truncate(time.Millisecond)
	f.signIn("a")
	s := legacyService(t, f)
	ctx := t.Context()
	checkRecord(t, f.sessions.CreateSession(ctx, Session{ID: "first", UserID: "a", IssuedAt: f.now.Add(-time.Hour), ExpiresAt: f.now.Add(time.Hour)}))
	google := oidc.ExternalUser{Provider: "google", Subject: "g", Email: "a@example.org"}
	org := oidc.ExternalUser{Provider: f.slug, Subject: "a", Email: google.Email}
	made, err := s.LinkExternalToUser(ctx, google, "a", "first", 0)
	checkRecord(t, err)
	if !made {
		t.Fatal("no legacy link")
	}
	f.now = f.now.Add(time.Second)
	checkRecord(t, s.ArmRecords(ctx, f.now, map[string]bool{}))
	factorsService, err := mfa.NewService(s.records.store, s.records.acts.ring.(mfa.KeyRing), mfa.Options{Now: s.now, RecordsArmed: s.records.Armed})
	checkRecord(t, err)
	s.records.factors = factorsService
	linked := verifiedLinkLogin(t, s, google)
	if _, err := s.BeginTOTP(ctx, linked, mfa.TransportPQ); !errors.Is(err, ErrStepUp) {
		t.Fatal("unproven primary authorized enrollment")
	}
	anchor := verifiedLinkLogin(t, s, org)
	_, r, err := s.presentationRequest(ctx, linked, mfa.AccountScope(), mfa.Check)
	checkRecord(t, err)
	if !r.Account.Providers.Contains(f.anchor) {
		t.Fatal("missing active provider")
	}
	linkedRow, err := s.store.GetOIDCLink(ctx, google.Provider, google.Subject)
	checkRecord(t, err)
	if !linkedRow.Provenance.Credential.Anchors.Equal(mfa.Anchors{f.anchor}) {
		t.Fatal("lost legacy provider")
	}
	if !r.Account.AccountTrust().Contains(f.anchor) {
		t.Fatal("missing inherited trust")
	}
	if !r.Carried.Proofs[0].Unproven {
		t.Fatal("legacy link already proved")
	}
	if matrixProofs(t, s, anchor)[0].Unproven {
		t.Fatal("legacy primary not independent")
	}
	openingPair(t, s, linked, anchor, true)
	fresh := verifiedLinkLogin(t, s, google)
	enrolled := completeEnrollment(t, s, fresh)
	factors, err := s.records.store.Factors(ctx, "a")
	checkRecord(t, err)
	if len(factors) != 1 || !factors[0].Anchors.Equal(mfa.Anchors{f.anchor}) {
		t.Fatal("credential lost its first anchor")
	}
	armProofs(f.now, s)
	_, r, err = s.presentationRequest(ctx, enrolled, mfa.ScopeForOrg("Y"), mfa.Check)
	checkRecord(t, err)
	r.Policy.Binding = []mfa.Requirement{{Scope: r.Scope, Minimum: mfa.AAL2}}
	if mfa.Evaluate(r).Outcome != mfa.Restricted {
		t.Fatal("inherited proof granted trust in Y")
	}
}

func persistedEnrollment(t *testing.T, writer, reader *Service, actor Identity) {
	t.Helper()
	next := completeEnrollment(t, writer, actor)
	factors, err := reader.records.store.Factors(t.Context(), actor.UserID)
	checkRecord(t, err)
	if len(factors) != 1 || next.UserID != actor.UserID {
		t.Fatal("first enrollment did not persist for the proving account")
	}
}
