package auth

import (
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
)

// TestLaggingPodLoss: a pod that has not observed the idp-trust step armed
// yet judges the loss of a flagged link as an armed pod does, and writes
// what it judged: the obligation a kept protection leaves, or the cursor of
// one that ended.
func TestLaggingPodLoss(t *testing.T)      { laggingPodLoss(t, memoryActPods) }
func TestMongoLaggingPodLoss(t *testing.T) { laggingPodLoss(t, mongoActPods) }

func laggingPodLoss(t *testing.T, pods atomicPods) {
	// lagging is a world whose pod late alone is not armed.
	lagging := func(t *testing.T, late func(*flaggedWorld) *Service) *flaggedWorld {
		t.Helper()
		w := newFlaggedWorld(t, pods)
		for _, s := range []*Service{w.a, w.b} {
			if s == late(w) {
				armProofs(*w.now, s)
			} else {
				w.arm(s)
			}
		}
		if late(w).IdPTrustArmed() {
			t.Fatal("premise: the lagging pod is armed")
		}
		return w
	}
	podA, podB := func(w *flaggedWorld) *Service { return w.a }, func(w *flaggedWorld) *Service { return w.b }
	ended := func(w *flaggedWorld) {
		w.Helper()
		if p, n := w.stored(), w.reported("mfa.protection_ended"); p.Sticky || p.ProtectionEndedSeq == 0 || n != 1 {
			w.Fatalf("sticky %v, cursor %d, %d ends reported, want an ended protection", p.Sticky, p.ProtectionEndedSeq, n)
		}
	}
	type loss func(w *flaggedWorld, id Identity, link LinkWrite)
	for name, act := range map[string]struct {
		cause mfa.ProtectionCause
		run   loss
	}{
		"Reuse": {mfa.ProtectionReuse, func(w *flaggedWorld, id Identity, _ LinkWrite) { w.reuse(w.b, id) }},
		"Undo": {mfa.ProtectionUndo, func(w *flaggedWorld, _ Identity, link LinkWrite) {
			checkRecord(w.T, w.b.UndoLinkWrite(w.Context(), link))
		}},
		"Disable": {mfa.ProtectionDisable, func(w *flaggedWorld, _ Identity, _ LinkWrite) {
			admin, status := w.administrator(), identity.UserStatusDisabled
			u, _ := w.facts(w.a)
			_, _, err := w.b.ChangeAccount(w.Context(), admin, u, identity.UserPatch{Status: &status})
			checkRecord(w.T, err)
		}},
		"EndOtherSessions": {mfa.ProtectionSignOut, func(w *flaggedWorld, _ Identity, _ LinkWrite) {
			admin := w.administrator()
			u, _ := w.facts(w.a)
			_, err := w.b.EndOtherSessions(w.Context(), admin, u)
			checkRecord(w.T, err)
		}},
		"GoneLink": {mfa.ProtectionGoneLink, func(w *flaggedWorld, _ Identity, _ LinkWrite) {
			w.oldBinaryRemoves("sso")
			w.folds(w.b)
		}},
	} {
		t.Run("Kept/"+name, func(t *testing.T) {
			w := lagging(t, podB)
			id, link := w.link("sso")
			w.flag("sso")
			act.run(w, id, link)
			w.unlinked("sso", "after the act")
			w.kept(act.cause)
			if n := w.reported("mfa.protection_kept"); !w.stored().Sticky || n != 1 {
				t.Fatalf("sticky %v, %d kept protections reported, want one kept", w.stored().Sticky, n)
			}
		})
	}
	for name, run := range map[string]loss{
		"Unlink": func(w *flaggedWorld, id Identity, link LinkWrite) {
			checkRecord(w.T, w.b.UnlinkExternal(WithIdentity(w.Context(), id), id.UserID, link.ext.Provider, link.ext.Subject))
		},
		"SignOutEverywhere": func(w *flaggedWorld, id Identity, _ LinkWrite) {
			_, err := w.b.EndSessionsAndWhatTheyMinted(WithIdentity(w.Context(), id), id.UserID, nil)
			checkRecord(w.T, err)
		},
		"StepUpAfterVoid": func(w *flaggedWorld, _ Identity, link LinkWrite) {
			w.voided(w.rotate("sso", "rotated", w.a))
			w.commits(w.b, challengeFixturePassword)
			w.kept(mfa.ProtectionVoid, linkID(link.ext))
		},
	} {
		t.Run("Ended/"+name, func(t *testing.T) {
			w := lagging(t, podB)
			id, link := w.link("sso")
			w.flag("sso")
			run(w, id, link)
			ended(w)
		})
	}
	for name, run := range map[string]func(w *flaggedWorld, owner Identity, uri string){
		"LastFactor": func(w *flaggedWorld, owner Identity, uri string) { w.ownerRemovesFactors(owner, uri) },
		"LastCode": func(w *flaggedWorld, owner Identity, uri string) {
			_, code := lastRecoveryCode(w, owner, uri)
			w.recovers(w.a, code)
		},
	} {
		t.Run("Ended/"+name, func(t *testing.T) {
			w := lagging(t, podA)
			id, _ := w.link("sso")
			w.flag("sso")
			*w.now = w.now.Add(time.Minute)
			owner, _, uri := enrollForRemoval(t, w.a, id)
			w.off("sso")
			run(w, owner, uri)
			ended(w)
		})
	}
}

// TestArmingFoldsTheAdminsVoid: a pod that restarts marks the declared
// administrator and arms its records though a void took the link that
// protected that account and no act has judged it yet.
func TestArmingFoldsTheAdminsVoid(t *testing.T)      { armingFoldsTheAdminsVoid(t, memoryActPods) }
func TestMongoArmingFoldsTheAdminsVoid(t *testing.T) { armingFoldsTheAdminsVoid(t, mongoActPods) }

func armingFoldsTheAdminsVoid(t *testing.T, pods atomicPods) {
	w, _, _ := flaggedMember(t, pods)
	w.voided(w.rotate("sso", "rotated", w.a))
	w.absorbed("sso", 1, 0)
	w.b.records = unobservedRecords(w.b.records)
	w.b.bootstrapAdminEmail, w.b.bootstrapAdminPassword = w.u.Email, challengeFixturePassword
	if w.b.records.Armed() {
		t.Fatal("premise: the restarted pod is armed")
	}
	checkRecord(t, w.b.ArmRecords(t.Context(), w.now.Add(-time.Hour), map[string]bool{}))
	if p := w.stored(); !w.b.records.Armed() || !p.Marked {
		t.Fatalf("the restarted pod left armed %v, marked %v", w.b.records.Armed(), p.Marked)
	}
	w.absorbed("sso", 1, 1)
}
