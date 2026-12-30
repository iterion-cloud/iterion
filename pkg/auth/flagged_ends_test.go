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

// TestFlaggedProtectionEnds: an act its owner's untainted proofs authorize
// ends the protection a flagged link gave, unless the same act marks the
// account (ADR-191 §2 Rule 3).
func TestFlaggedProtectionEnds(t *testing.T)      { flaggedProtectionEnds(t, memoryActPods) }
func TestMongoFlaggedProtectionEnds(t *testing.T) { flaggedProtectionEnds(t, mongoActPods) }

func flaggedProtectionEnds(t *testing.T, pods atomicPods) {
	for name, act := range map[string]func(w *flaggedWorld, id Identity, link LinkWrite) error{
		"Unlink": func(w *flaggedWorld, id Identity, link LinkWrite) error {
			w.proves(w.a, id, mfa.ForUnlink, link.ext.Provider)
			return w.a.UnlinkExternal(WithIdentity(w.Context(), id), id.UserID, link.ext.Provider, link.ext.Subject)
		},
		"SignOutEverywhere": func(w *flaggedWorld, id Identity, _ LinkWrite) error {
			w.proves(w.a, id, mfa.ForSignOutEverywhere, id.UserID)
			_, err := w.a.EndSessionsAndWhatTheyMinted(WithIdentity(w.Context(), id), id.UserID, nil)
			return err
		},
	} {
		t.Run("Clean/"+name, func(t *testing.T) {
			w, id, link := flaggedMember(t, pods)
			before, err := w.b.store.GetUser(t.Context(), w.u.ID)
			checkRecord(t, err)
			checkRecord(t, act(w, id, link))
			w.unlinked("sso", "after the owner's act")
			w.protected(false, "after the owner's act")
			w.resetPath(false, "after the owner's act")
			after, err := w.b.store.GetUser(t.Context(), w.u.ID)
			checkRecord(t, err)
			if p := after.Provenance; p.Sticky || p.ProtectionEndedSeq == 0 {
				t.Fatalf("the act left sticky %v and the end's cursor %d", p.Sticky, p.ProtectionEndedSeq)
			}
			if after.ProtectionVersion <= before.ProtectionVersion {
				t.Fatalf("the protection ended at version %d, held at %d", after.ProtectionVersion, before.ProtectionVersion)
			}
			if ended, kept := w.reported("mfa.protection_ended"), w.reported("mfa.protection_kept"); ended != 1 || kept != 0 {
				t.Fatalf("%d mfa.protection_ended rows and %d mfa.protection_kept, want one and none", ended, kept)
			}
			if err := w.enrol(w.b, challengeFixturePassword); err != nil {
				t.Fatalf("the owner's enrolment on its password: %v", err)
			}
		})
	}
	// The declared administrator's last factor goes, and the act marks the
	// account: it is still protected, and nothing reads as an end.
	marks := func(t *testing.T, take func(w *flaggedWorld, id Identity, uri string)) {
		w, id, uri := enrolledFlagged(t, pods)
		w.off("sso")
		w.a.bootstrapAdminEmail, w.b.bootstrapAdminEmail = w.u.Email, w.u.Email
		take(w, id, uri)
		if n := factorCount(t, w.b, w.u.ID); n != 0 {
			t.Fatalf("premise: %d factors left", n)
		}
		w.protected(true, "once the act marked the declared administrator")
		if p := w.stored(); !p.Marked || p.Sticky || p.ProtectionEndedSeq != 0 || w.reported("mfa.protection_ended") != 0 {
			t.Fatalf("the act left marked %v, sticky %v, the end's cursor %d and %d mfa.protection_ended rows", p.Marked, p.Sticky, p.ProtectionEndedSeq, w.reported("mfa.protection_ended"))
		}
	}
	t.Run("MarkedByTheAct/LastFactor", func(t *testing.T) {
		marks(t, func(w *flaggedWorld, id Identity, uri string) { w.ownerRemovesFactors(id, uri) })
	})
	t.Run("MarkedByTheAct/LastCode", func(t *testing.T) {
		marks(t, func(w *flaggedWorld, id Identity, uri string) {
			_, code := lastRecoveryCode(w, id, uri)
			w.recovers(w.a, code)
		})
	})
}

// TestFlaggedLossInputs: what a judgement of a lost protection reads.
func TestFlaggedLossInputs(t *testing.T)      { flaggedLossInputs(t, memoryActPods) }
func TestMongoFlaggedLossInputs(t *testing.T) { flaggedLossInputs(t, mongoActPods) }

func flaggedLossInputs(t *testing.T, pods atomicPods) {
	t.Run("VoidTakesEveryLinkOfTheProvider", func(t *testing.T) {
		w, _, link := flaggedMember(t, pods)
		second := oidc.ExternalUser{Provider: "sso", Subject: "second", Email: w.u.Email}
		id := w.signIn(w.a, challengeFixturePassword)
		w.proves(w.a, id, mfa.ForLinkWrite, second.Provider)
		linkFixture(t, w.a, id, second)
		w.voided(w.rotate("sso", "rotated", w.b))
		w.commits(w.a, challengeFixturePassword)
		w.kept(mfa.ProtectionVoid, linkID(link.ext), linkID(second))
		w.absorbed("sso", 1, 1)
	})
	t.Run("GoneLinkCarryingMail", func(t *testing.T) {
		// Whoever holds the mailbox could have written the link: the flag of
		// its provider protected nothing.
		w := newFlaggedWorld(t, pods)
		w.a.trustedAutoLinkProviders = map[string]struct{}{"sso": {}}
		_, err := w.a.LoginWithExternal(t.Context(), w.external("sso"), "ua", "ip")
		checkRecord(t, err)
		if !w.entry("sso").Mail {
			t.Fatal("premise: a link written on its address alone carries no mail")
		}
		w.arm()
		w.flag("sso")
		w.protected(false, "through a link carrying mail")
		w.oldBinaryRemoves("sso")
		w.noSource("after a link carrying mail vanished")
	})
	t.Run("GoneLinkOfRefusedProvider", func(t *testing.T) {
		// A provider no flag may ever stand on protects nothing, whatever
		// its missing record leaves unknown.
		w := newFlaggedWorld(t, pods)
		w.arm()
		w.bind("google", googleIssuer)
		w.link("google")
		w.losesRecord("google")
		w.oldBinaryRemoves("google")
		w.noSource("after a link to a provider no flag may stand on vanished")
	})
	t.Run("HeldFactorsNotLoaded", func(t *testing.T) {
		for name, take := range map[string]func(w *flaggedWorld){
			"Void":     func(w *flaggedWorld) { w.voided(w.rotate("sso", "rotated", w.b)) },
			"GoneLink": func(w *flaggedWorld) { w.oldBinaryRemoves("sso") },
		} {
			t.Run(name, func(t *testing.T) {
				w, _, _ := flaggedMember(t, pods)
				take(w)
				b := w.a.records.backfill
				b.configure()
				b.Held, b.trust = nil, w.a.trustView()
				if _, err := b.plan(t.Context(), w.a.store, w.u.ID, w.a.records.epoch.Load().claim, false, false); !errors.Is(err, errHeldInventoryMissing) {
					t.Fatalf("a loss judged without the held factors answered %v", err)
				}
			})
		}
	})
	t.Run("KeptLinkIsNotTaken", func(t *testing.T) {
		// The removal of an account's session links keeps the last sign-in
		// link of a passwordless one: that link protects on, and owes nothing.
		w := newFlaggedWorld(t, pods)
		w.arm()
		w.link("sso")
		w.bind("sso2", "https://sso2.example")
		*w.now = w.now.Add(time.Minute)
		w.link("sso2")
		w.flag("sso")
		empty := ""
		_, err := w.a.store.PatchUser(t.Context(), w.u.ID, identity.UserPatch{PasswordHash: &empty})
		checkRecord(t, err)
		u, _ := w.facts(w.a)
		_, err = w.a.EndOtherSessions(t.Context(), w.administrator(), u)
		checkRecord(t, err)
		if rows, err := w.a.store.ListOIDCLinksByUser(t.Context(), w.u.ID); err != nil || len(rows) != 1 || rows[0].Provider != "sso" {
			t.Fatalf("premise: the sign-out left the links %+v (%v), want sso's", rows, err)
		}
		if p := w.stored(); p.Sticky || p.FlagKept != nil || w.reported("mfa.protection_kept") != 0 {
			t.Fatalf("a kept link reads as taken: sticky %v, obligation %+v", p.Sticky, p.FlagKept)
		}
		w.protected(true, "through the link the sign-out kept")
		w.resetPath(false, "after the sign-out")
	})
	t.Run("RefusedEnrolmentDatesItsDeadline", func(t *testing.T) {
		// The admission of a refused first enrolment read a requirement in
		// force: the deadline it dates outlives the refusal.
		w, id, _ := flaggedMember(t, pods)
		w.reuse(w.b, id)
		scope := mfa.ScopeForOrg("policy")
		checkRecord(t, w.b.store.(grantGuard).Store.UpsertOrgMembership(t.Context(), identity.OrgMembership{UserID: w.u.ID, OrgID: "policy", Role: identity.OrgRoleMember}))
		session := w.signIn(w.a, challengeFixturePassword)
		w.revises(scope, policyRequirement("org:member", mfa.AAL2))
		levels := func() []mfa.Deadline {
			line, err := w.a.records.store.ReadTimeline(t.Context(), w.u.ID)
			checkRecord(t, err)
			return line.Levels
		}
		if got := levels(); len(got) != 0 {
			t.Fatalf("premise: deadlines %+v before the refused read", got)
		}
		if _, err := w.a.factorAuthority(t.Context(), session, ""); !errors.Is(err, ErrResetPathRequired) {
			t.Fatalf("the admission of a first enrolment answered %v, want ErrResetPathRequired", err)
		}
		if got := levels(); len(got) != 1 || got[0].Due.IsZero() {
			t.Fatalf("the refused read left the deadlines %+v, want one dated", got)
		}
	})
}

// TestHeldFactorsHonourTheWriter: the held factors a loss is judged on are
// read under the writer check of that read.
func TestHeldFactorsHonourTheWriter(t *testing.T) {
	w, _, _ := enrolledFlagged(t, memoryActPods)
	for known, want := range map[bool]int{true: 0, false: 1} {
		held, err := w.a.records.backfill.Held(t.Context(), w.u.ID, func(time.Time, []string) bool { return known })
		checkRecord(t, err)
		unusable := 0
		for _, c := range held {
			if c.Method == mfa.KindTOTP && c.Unusable {
				unusable++
			}
		}
		if len(held) == 0 || unusable != want {
			t.Errorf("writer known %v: %d unusable authenticators in %+v, want %d", known, unusable, held, want)
		}
	}
}

// revises commits the first policy of scope.
func (w *flaggedWorld) revises(scope mfa.Scope, p mfa.PolicySpec) {
	w.Helper()
	checkRecord(w.T, w.a.records.acts.runner.Run(w.Context(), func(tx context.Context) error {
		return w.a.records.store.CommitPolicy(tx, mfa.Revision{Key: scope.PolicyKey(), Scope: scope, Revision: 1, At: w.now.UTC(), Policy: p})
	}))
}

// TestFactsWithoutRecords: a service without an MFA store still reads the
// loss state the account carries.
func TestFactsWithoutRecords(t *testing.T) {
	u := identity.User{Provenance: &identity.AccountProvenance{Sticky: true, FlagKept: &mfa.KeptFlag{Cause: mfa.ProtectionReuse}}}
	_, a, err := (&Service{}).facts(t.Context(), u)
	checkRecord(t, err)
	if !a.Protected() || !a.ResetPath() {
		t.Fatalf("protected %v, reset path %v", a.Protected(), a.ResetPath())
	}
}
