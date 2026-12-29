package auth

import (
	"errors"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
)

// TestActsOnPendingVoid: an act on an account whose provider's flag just
// lost its binding lands like any other, whether the configuration moved
// before the act, inside it, or another pod committed the void meanwhile;
// and the void is judged with it (ADR-191 §6).
func TestActsOnPendingVoid(t *testing.T)      { actsOnPendingVoid(t, memoryActPods) }
func TestMongoActsOnPendingVoid(t *testing.T) { actsOnPendingVoid(t, mongoActPods) }

func actsOnPendingVoid(t *testing.T, pods atomicPods) {
	// An act runs on an account sso protects, enrolled or not. owes is
	// whether the first enrolment waits for an administrator once the act is
	// done. raced is what the act answers, writing nothing, when the void
	// appears between the reads it is admitted on and its transaction: a
	// password answer holds only on the provenance it was admitted on. ends
	// is whether the act proves enough to end the protection the void kept,
	// in the transaction that judges it; keeps, whether it leaves it.
	type act struct {
		enrolled, owes bool
		ends, keeps    bool
		raced          error
		prepare        func(w *flaggedWorld, id Identity, link LinkWrite, uri string) func() error
	}
	stepUp := func(kind mfa.Kind) func(*flaggedWorld, Identity, LinkWrite, string) func() error {
		return func(w *flaggedWorld, id Identity, _ LinkWrite, uri string) func() error {
			*w.now = w.now.Add(16 * time.Minute)
			p := requireStep(w.T, w.a, id, accountAction("change-password", id.UserID), kind, nil)
			return func() error {
				code := challengeFixturePassword
				if kind == mfa.KindTOTP {
					code = authenticatorCode(w.T, uri, *w.now)
				}
				_, err := w.a.VerifyStepUp(w.Context(), id, p.Ticket, kind, p.Factors[0].ID, code, "ua", "ip")
				return err
			}
		}
	}
	acts := map[string]act{
		"StepUp": {owes: true, ends: true, raced: mfa.ErrExpiredChallenge, prepare: stepUp(mfa.KindPassword)},
		"ChangePassword": {owes: true, prepare: func(w *flaggedWorld, id Identity, _ LinkWrite, _ string) func() error {
			return func() error {
				_, err := w.a.ChangePassword(WithIdentity(w.Context(), id), id.UserID, challengeFixturePassword, replacementPassword, "ua", "ip")
				return err
			}
		}},
		"MailedReset": {owes: true, prepare: func(w *flaggedWorld, _ Identity, _ LinkWrite, _ string) func() error {
			askReset(w.T, w.a, w.u)
			return func() error {
				_, err := w.a.ConfirmPasswordReset(w.Context(), "synthetic", replacementPassword, "ua", "ip")
				if !errors.Is(err, ErrSecondFactor) {
					return errors.Join(errors.New("the mailbox alone opened a session on a protected account"), err)
				}
				if !w.stored().Password.Anchors.Contains(mfa.Mail) {
					return errors.New("the mailbox's reset recorded no mail")
				}
				return nil
			}
		}},
		"EmailChange": {owes: true, prepare: func(w *flaggedWorld, id Identity, _ LinkWrite, _ string) func() error {
			w.emailChanges()
			u, _ := w.facts(w.a)
			checkRecord(w.T, w.a.putEmailAct(WithIdentity(w.Context(), id), u, EmailChange{ID: u.ID, UserID: u.ID, FromEmail: u.Email, ToEmail: "moved@example.org",
				TokenHash: HashRefreshToken("synthetic-change"), Generation: id.SessionGeneration, CreatedAt: *w.now, ExpiresAt: w.now.Add(time.Hour)}))
			return func() error {
				_, err := w.a.ConfirmEmailChange(w.Context(), "synthetic-change")
				return err
			}
		}},
		"Unlink": {owes: true, prepare: func(w *flaggedWorld, id Identity, link LinkWrite, _ string) func() error {
			return func() error {
				return w.a.UnlinkExternal(WithIdentity(w.Context(), id), id.UserID, link.ext.Provider, link.ext.Subject)
			}
		}},
		"SignOutEverywhere": {owes: true, prepare: func(w *flaggedWorld, id Identity, _ LinkWrite, _ string) func() error {
			return func() error {
				_, err := w.a.EndSessionsAndWhatTheyMinted(WithIdentity(w.Context(), id), id.UserID, nil)
				return err
			}
		}},
		"Reuse": {owes: true, prepare: func(w *flaggedWorld, id Identity, _ LinkWrite, _ string) func() error {
			row, found, err := w.a.sessions.LiveLineageSession(w.Context(), id.UserID, id.SessionLineage)
			if checkRecord(w.T, err); !found {
				w.Fatal("no live session of the lineage")
			}
			return func() error {
				if err := w.a.reuseDetected(w.Context(), row); !errors.Is(err, ErrSessionRevoked) {
					return errors.Join(errors.New("the replay was not refused"), err)
				}
				return nil
			}
		}},
		"UndoLink": {owes: true, prepare: func(w *flaggedWorld, _ Identity, link LinkWrite, _ string) func() error {
			return func() error { return w.a.UndoLinkWrite(w.Context(), link) }
		}},
		"Disable": {owes: true, prepare: func(w *flaggedWorld, _ Identity, _ LinkWrite, _ string) func() error {
			admin, status := w.administrator(), identity.UserStatusDisabled
			u, _ := w.facts(w.a)
			return func() error {
				_, _, err := w.a.ChangeAccount(w.Context(), admin, u, identity.UserPatch{Status: &status})
				return err
			}
		}},
		"PlatformRole": {owes: true, prepare: func(w *flaggedWorld, _ Identity, _ LinkWrite, _ string) func() error {
			admin, role := w.administrator(), true
			u, _ := w.facts(w.a)
			return func() error {
				_, _, err := w.a.ChangeAccount(w.Context(), admin, u, identity.UserPatch{IsSuperAdmin: &role})
				return err
			}
		}},
		"AdminReset": {prepare: func(w *flaggedWorld, _ Identity, _ LinkWrite, _ string) func() error {
			admin := w.administrator()
			u, _ := w.facts(w.a)
			return func() error {
				_, err := w.a.ResetAccount(w.Context(), admin, u)
				return err
			}
		}},
		"StepUpHeld": {enrolled: true, ends: true, prepare: stepUp(mfa.KindTOTP)},
		"SignInHeld": {enrolled: true, prepare: func(w *flaggedWorld, _ Identity, _ LinkWrite, uri string) func() error {
			*w.now = w.now.Add(time.Minute)
			res, err := w.a.Login(w.Context(), w.u.Email, challengeFixturePassword, "ua", "ip")
			p := mustChallengeOnly(w.T, res, err, mfa.KindTOTP)
			return func() error {
				_, err := w.a.VerifySecondFactor(w.Context(), p.Ticket, mfa.KindTOTP, p.Factors[0].ID, authenticatorCode(w.T, uri, *w.now), "ua", "ip")
				return err
			}
		}},
		"RegenerateRecovery": {enrolled: true, prepare: func(w *flaggedWorld, id Identity, _ LinkWrite, uri string) func() error {
			id = w.provenByTOTP(id, uri)
			return func() error {
				_, err := w.a.RegenerateRecovery(w.Context(), id, mfa.TransportPQ)
				return err
			}
		}},
		"RemoveFactor": {enrolled: true, prepare: func(w *flaggedWorld, id Identity, _ LinkWrite, uri string) func() error {
			id = w.provenByTOTP(id, uri)
			w.removes(id, mfa.KindRecovery)
			return func() error { w.removes(id, mfa.KindTOTP); return nil }
		}},
		"RemoveOtherFactor": {enrolled: true, keeps: true, prepare: func(w *flaggedWorld, id Identity, _ LinkWrite, uri string) func() error {
			id = w.provenByTOTP(id, uri)
			return func() error { w.removes(id, mfa.KindRecovery); return nil }
		}},
		"FinalCode": {enrolled: true, prepare: func(w *flaggedWorld, id Identity, _ LinkWrite, uri string) func() error {
			_, code := lastRecoveryCode(w, id, uri)
			res, err := w.a.Login(w.Context(), w.u.Email, challengeFixturePassword, "ua", "ip")
			p := mustChallengeOnly(w.T, res, err, mfa.KindRecovery)
			return func() error {
				_, err := w.a.VerifySecondFactor(w.Context(), p.Ticket, mfa.KindRecovery, "", code, "ua", "ip")
				return err
			}
		}},
		"StepUpFinalCode": {enrolled: true, ends: true, prepare: func(w *flaggedWorld, id Identity, _ LinkWrite, uri string) func() error {
			id, code := lastRecoveryCode(w, id, uri)
			*w.now = w.now.Add(16 * time.Minute)
			p := requireStep(w.T, w.a, id, accountAction("change-password", id.UserID), mfa.KindRecovery, nil)
			return func() error {
				_, err := w.a.VerifyStepUp(w.Context(), id, p.Ticket, mfa.KindRecovery, p.Factors[0].ID, code, "ua", "ip")
				return err
			}
		}},
	}
	moves := map[string]func(w *flaggedWorld, run func() error) error{
		"MovedBefore": func(w *flaggedWorld, run func() error) error {
			w.move("sso", observeIssuer, "rotated")
			return run()
		},
		"MovedInside": func(w *flaggedWorld, run func() error) error {
			betweenAdmissionAndWrite(w.T, w.a, func() { w.move("sso", observeIssuer, "rotated") })
			return run()
		},
		"CommittedInside": func(w *flaggedWorld, run func() error) error {
			w.move("sso", observeIssuer, "rotated")
			betweenAdmissionAndWrite(w.T, w.a, func() { w.voided(w.boot("sso", w.b)) })
			return run()
		},
	}
	for name, act := range acts {
		for when, move := range moves {
			t.Run(name+"/"+when, func(t *testing.T) {
				var w *flaggedWorld
				var id Identity
				var link LinkWrite
				var uri string
				if act.enrolled {
					w, id, uri = enrolledFlagged(t, pods)
				} else {
					w, id, link = flaggedMember(t, pods)
				}
				run := act.prepare(w, id, link, uri)
				w.absorbed("sso", 0, 0)
				var want error
				if when == "MovedInside" {
					want = act.raced
				}
				if err := move(w, run); !errors.Is(err, want) {
					t.Fatalf("the act answered %v, want %v", err, want)
				}
				if want != nil {
					w.absorbed("sso", 0, 0)
				} else if act.ends || act.keeps {
					if w.absorbed("sso", 1, 1); w.stored().Sticky != act.keeps {
						t.Fatalf("the act left sticky %v, want %v", !act.keeps, act.keeps)
					}
				}
				w.folds(w.b)
				w.absorbed("sso", 1, 1)
				w.resetPath(act.owes, "after the act")
			})
		}
	}
}

// lastRecoveryCode leaves the enrolled member one recovery code and no other
// second factor, and answers it with a session opened on the code before it.
func lastRecoveryCode(w *flaggedWorld, id Identity, uri string) (Identity, string) {
	w.Helper()
	res, err := w.a.RegenerateRecovery(w.Context(), w.provenByTOTP(id, uri), mfa.TransportPQ)
	checkRecord(w.T, err)
	id = w.signInHeld(w.a, uri)
	w.removes(w.provenByTOTP(id, uri), mfa.KindTOTP)
	for _, code := range res.Codes[1:] {
		id = w.recovers(w.a, code)
	}
	return id, res.Codes[0]
}
