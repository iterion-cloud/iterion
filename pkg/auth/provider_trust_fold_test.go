package auth

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/idpbind"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
)

// TestVoidFoldAcknowledgement: an account judges each committed void once,
// and never one that nothing committed: a pending void only a read sees
// keeps its protection without being acknowledged, so the void that lands
// later is still judged (ADR-191 §6).
func TestVoidFoldAcknowledgement(t *testing.T)      { voidFoldAcknowledgement(t, memoryActPods) }
func TestMongoVoidFoldAcknowledgement(t *testing.T) { voidFoldAcknowledgement(t, mongoActPods) }

func voidFoldAcknowledgement(t *testing.T, pods atomicPods) {
	t.Run("W92/UnknownWriterPendingDisappears", func(t *testing.T) {
		w, _, link := flaggedMember(t, pods)
		unknown := w.unknownWriter()
		unknown.Store(true)
		w.protected(true, "with a record no trusted binary wrote")
		w.resetPath(true, "with a record no trusted binary wrote")
		w.commits(w.a, challengeFixturePassword)
		w.kept(mfa.ProtectionVoid, linkID(link.ext))
		w.absorbed("sso", 0, 0)
		unknown.Store(false)
		w.protected(true, "once the record is trusted again")
		w.resetPath(false, "once the record is trusted again")
		w.voided(w.rotate("sso", "rotated", w.b))
		w.protected(true, "after the first void committed")
		w.refusesEnrolment(challengeFixturePassword, "after the first void committed")
	})
	t.Run("W92/StepUpsEndNothing", func(t *testing.T) {
		// A void this pod cannot commit is judged at every read: no step-up
		// ends the protection it keeps, nor reports an end.
		for name, pend := range map[string]func(*flaggedWorld){
			"UnknownWriter": func(w *flaggedWorld) { w.unknownWriter().Store(true) },
			"ConnectorGone": func(w *flaggedWorld) {
				for _, s := range []*Service{w.a, w.b} {
					s.SetDeploymentBindings(nil)
				}
			},
		} {
			t.Run(name, func(t *testing.T) {
				w, _, link := flaggedMember(t, pods)
				pend(w)
				for range 2 {
					w.commits(w.a, challengeFixturePassword)
					w.protected(true, "after a step-up under the pending void")
					w.kept(mfa.ProtectionVoid, linkID(link.ext))
					w.absorbed("sso", 0, 0)
					if n, p := w.reported("mfa.protection_ended"), w.stored(); n != 0 || p.ProtectionEndedSeq != 0 || !p.Sticky {
						t.Fatalf("%d ends reported, cursor %d, sticky %v: the protection stands", n, p.ProtectionEndedSeq, p.Sticky)
					}
				}
			})
		}
		for _, stands := range []string{"sso", "sso2"} {
			t.Run("OneOfTwo/"+stands, func(t *testing.T) {
				// The step-up commits the void of the provider that moved, not
				// that of the provider this fleet no longer configures.
				w, id, _ := flaggedMember(t, pods)
				w.bind("sso2", "https://other.example")
				w.link("sso2")
				w.flag("sso2")
				*w.now = w.now.Add(16 * time.Minute)
				p := requireStep(t, w.a, id, accountAction("change-password", id.UserID), mfa.KindPassword, nil)
				moved := map[string]string{"sso": "sso2", "sso2": "sso"}[stands]
				w.move(moved, w.bindings[moved].Issuer, "rotated")
				delete(w.bindings, stands)
				for _, s := range []*Service{w.a, w.b} {
					s.SetDeploymentBindings(w.bindings)
				}
				_, err := w.a.VerifyStepUp(t.Context(), id, p.Ticket, mfa.KindPassword, "password", challengeFixturePassword, "ua", "ip")
				checkRecord(t, err)
				w.absorbed(moved, 1, 1)
				w.absorbed(stands, 0, 0)
				w.protected(true, "after a step-up under a void that stands")
				if n, p := w.reported("mfa.protection_ended"), w.stored(); n != 0 || p.ProtectionEndedSeq != 0 || !p.Sticky {
					t.Fatalf("%d ends reported, cursor %d, sticky %v: the protection stands", n, p.ProtectionEndedSeq, p.Sticky)
				}
			})
		}
		t.Run("LinkCarryingMail", func(t *testing.T) {
			// The link a pending void takes gave no protection: what another
			// act kept ends with the owner's step-up.
			w := newFlaggedWorld(t, pods)
			w.bind("sso2", observeIssuer)
			w.a.trustedAutoLinkProviders = map[string]struct{}{"sso2": {}}
			_, err := w.a.LoginWithExternal(t.Context(), w.external("sso2"), "ua", "ip")
			checkRecord(t, err)
			w.arm()
			id, _ := w.link("sso")
			w.flag("sso")
			w.flag("sso2")
			w.reuse(w.b, id)
			w.unlinked("sso", "after the reuse")
			w.unknownWriter().Store(true)
			w.protected(true, "after the reuse")
			w.commits(w.a, challengeFixturePassword)
			w.protected(false, "after the owner's step-up")
			if n := w.reported("mfa.protection_ended"); n != 1 {
				t.Fatalf("%d ends reported, want the step-up's", n)
			}
		})
	})
	t.Run("W259/VoidsOfTwoProviders", func(t *testing.T) { voidsOfTwoProviders(t, pods) })
	t.Run("W92/BootWriteFailedThenReverted", func(t *testing.T) {
		failed := func(t *testing.T) (*flaggedWorld, LinkWrite) {
			t.Helper()
			w, _, link := flaggedMember(t, pods)
			w.move("sso", observeIssuer, "rotated")
			w.bootVoidFails("sso", w.a)
			return w, link
		}
		t.Run("WriterMaterializes", func(t *testing.T) {
			w, link := failed(t)
			if !w.mailedReset() {
				t.Fatal("the mailbox reset a protected account's password without recording mail")
			}
			w.move("sso", observeIssuer, observeClient)
			if w.record("sso").Stood() {
				t.Fatal("the flag stands again on a binding the member's act voided")
			}
			w.absorbed("sso", 1, 1)
			w.kept(mfa.ProtectionVoid, linkID(link.ext))
			w.protected(true, "once the deployment reverted")
			w.resetPath(true, "once the deployment reverted")
		})
		t.Run("NoWriterResidue", func(t *testing.T) {
			w, _ := failed(t)
			w.protected(true, "while the void is pending")
			w.move("sso", observeIssuer, observeClient)
			if !w.record("sso").Stood() {
				t.Fatal("a void nothing wrote ended the flag")
			}
			w.absorbed("sso", 0, 0)
			w.protected(true, "once the deployment reverted")
			w.resetPath(false, "once the deployment reverted")
			if p := w.stored(); p.Sticky || p.FlagKept != nil {
				t.Fatalf("a void only reads saw left sticky %v and obligation %+v", p.Sticky, p.FlagKept)
			}
		})
	})
	t.Run("W207/PendingFromOlderPodEdit", func(t *testing.T) {
		materialized := func(t *testing.T) (*flaggedWorld, string) {
			t.Helper()
			w := newFlaggedWorld(t, pods)
			w.arm()
			p := w.orgProvider("p", observeIssuer)
			_, link := w.link(p)
			w.flag(p)
			w.oldBinaryRepoints(p, "https://moved.example")
			w.commits(w.b, challengeFixturePassword)
			w.absorbed(p, 1, 1)
			w.kept(mfa.ProtectionVoid, linkID(link.ext))
			if n := len(w.audit.rows); n != 1 || !w.audit.rows[0].ByWriter || !w.audit.inTx[0] {
				t.Fatalf("audit %+v, want the writer's void alone, in its transaction", w.audit.rows)
			}
			return w, p
		}
		t.Run("Materialized", func(t *testing.T) {
			w, _ := materialized(t)
			w.resetPath(true, "after the void the member's act wrote")
			w.refusesEnrolment(challengeFixturePassword, "after the void the member's act wrote")
		})
		t.Run("RowRevertedAfter", func(t *testing.T) {
			w, p := materialized(t)
			w.oldBinaryRepoints(p, observeIssuer)
			if w.record(p).Stood() {
				t.Fatal("the row's return raised a voided flag")
			}
			w.resetPath(true, "once the row returned")
			w.flag(p)
			w.protected(true, "once the provider is flagged again")
			w.resetPath(false, "once the provider is flagged again")
			w.oldBinaryRepoints(p, "https://moved-again.example")
			w.protected(true, "after the second repoint")
			w.commits(w.a, challengeFixturePassword)
			w.absorbed(p, 2, 2)
			w.refusesEnrolment(challengeFixturePassword, "after the second repoint")
		})
	})
	t.Run("JudgedOnce/ClearStickyStays", func(t *testing.T) {
		for name, void := range map[string]func(*flaggedWorld){
			"Pending":   func(w *flaggedWorld) { w.move("sso", observeIssuer, "rotated") },
			"Committed": func(w *flaggedWorld) { w.voided(w.rotate("sso", "rotated", w.b)) },
		} {
			t.Run(name, func(t *testing.T) {
				w, _, _ := flaggedMember(t, pods)
				void(w)
				w.protected(true, "after the void")
				for _, s := range []*Service{w.a, w.b} {
					w.commits(s, challengeFixturePassword)
					w.absorbed("sso", 1, 1)
					w.protected(false, "once a step-up ended the kept protection")
					w.resetPath(true, "once a step-up ended the kept protection")
				}
			})
		}
	})
	t.Run("NeverAheadOfCommitted", func(t *testing.T) { neverAheadOfCommitted(t, pods) })
	t.Run("OfflineNeverMaterializesDeployment", func(t *testing.T) {
		w, _, _ := flaggedMember(t, pods)
		w.move("sso", observeIssuer, "rotated")
		// The offline recovery command reads the deployment's settings from
		// wherever an operator runs it: they void no flag.
		w.a.offline = true
		w.folds(w.a)
		w.absorbed("sso", 0, 0)
		if p := w.stored(); !p.Sticky || p.FlagKept == nil {
			t.Fatalf("the offline act kept sticky %v and obligation %+v, want both: the void is pending", p.Sticky, p.FlagKept)
		}
		_, err := w.a.OfflineReset(t.Context(), w.u.Email)
		checkRecord(t, err)
		w.absorbed("sso", 0, 0)
		if len(w.audit.rows) != 0 || !w.record("sso").Stood() {
			t.Fatalf("the offline command ended the flag: audit %+v", w.audit.rows)
		}
	})
	t.Run("OutsideReadEqualsWriter", func(t *testing.T) {
		same := func(w *flaggedWorld) {
			w.Helper()
			outside, a := w.facts(w.a)
			inside, b := w.folds(w.a)
			if !reflect.DeepEqual(outside.Provenance, inside.Provenance) {
				w.Fatalf("read outside a transaction %+v, inside %+v", outside.Provenance, inside.Provenance)
			}
			if !a.Protected() || a.Protected() != b.Protected() || a.ResetPath() != b.ResetPath() {
				w.Fatalf("protected %v and reset path %v outside, %v and %v inside", a.Protected(), a.ResetPath(), b.Protected(), b.ResetPath())
			}
			if again, _ := w.facts(w.b); !reflect.DeepEqual(again.Provenance, inside.Provenance) {
				w.Fatalf("read after the commit %+v, want what it wrote %+v", again.Provenance, inside.Provenance)
			}
		}
		t.Run("Materializable", func(t *testing.T) {
			w, _, _ := flaggedMember(t, pods)
			w.move("sso", observeIssuer, "rotated")
			same(w)
			w.absorbed("sso", 1, 1)
		})
		t.Run("NonMaterializable", func(t *testing.T) {
			w, _, _ := flaggedMember(t, pods)
			w.unknownWriter().Store(true)
			same(w)
			w.absorbed("sso", 0, 0)
			w.commits(w.b, challengeFixturePassword)
		})
		t.Run("NonMaterializable/FinalCode", func(t *testing.T) {
			w := newFlaggedWorld(t, pods)
			w.arm()
			id, _ := w.link("sso")
			w.flag("sso")
			codes := onlyRecoveryCodes(w, id)
			for _, code := range codes[1:] {
				w.recovers(w.a, code)
			}
			w.unknownWriter().Store(true)
			w.recovers(w.b, codes[0])
			w.absorbed("sso", 0, 0)
			if n := factorCount(t, w.b, w.u.ID); n != 0 {
				t.Fatalf("%d factors left after the last code", n)
			}
			same(w)
		})
		// The answer is admitted on a pending void that another pod commits
		// before the answer's own transaction.
		t.Run("AfterRacingMaterialization/PasswordAnswer", func(t *testing.T) {
			w, _, link := flaggedMember(t, pods)
			id := w.signIn(w.a, challengeFixturePassword)
			*w.now = w.now.Add(16 * time.Minute)
			p := requireStep(t, w.a, id, accountAction("change-password", id.UserID), mfa.KindPassword, nil)
			w.move("sso", observeIssuer, "rotated")
			racedAnswer(w, func() { w.voided(w.boot("sso", w.b)) }, func() (LoginResult, error) {
				return w.a.VerifyStepUp(t.Context(), id, p.Ticket, mfa.KindPassword, "password", challengeFixturePassword, "ua", "ip")
			})
			w.absorbed("sso", 1, 1)
			w.kept(mfa.ProtectionVoid, linkID(link.ext))
		})
		t.Run("AfterRacingMaterialization/FinalCode", func(t *testing.T) {
			w := newFlaggedWorld(t, pods)
			w.arm()
			id, _ := w.link("sso")
			w.flag("sso")
			codes := onlyRecoveryCodes(w, id)
			for _, code := range codes[1:] {
				w.recovers(w.a, code)
			}
			res, err := w.a.Login(t.Context(), w.u.Email, challengeFixturePassword, "ua", "ip")
			p := mustChallengeOnly(t, res, err, mfa.KindRecovery)
			w.move("sso", observeIssuer, "rotated")
			racedAnswer(w, func() { w.voided(w.boot("sso", w.b)) }, func() (LoginResult, error) {
				return w.a.VerifySecondFactor(t.Context(), p.Ticket, mfa.KindRecovery, "", codes[0], "ua", "ip")
			})
			w.absorbed("sso", 1, 1)
			if n := factorCount(t, w.b, w.u.ID); n != 0 {
				t.Fatalf("%d factors left after the last code", n)
			}
		})
	})
	t.Run("RefoldIdempotent", func(t *testing.T) {
		for name, pend := range map[string]func(*flaggedWorld){
			"Pending":   func(w *flaggedWorld) { w.unknownWriter().Store(true) },
			"Committed": func(w *flaggedWorld) { w.move("sso", observeIssuer, "rotated") },
		} {
			t.Run(name, func(t *testing.T) {
				w, _, link := flaggedMember(t, pods)
				pend(w)
				w.folds(w.a)
				first := w.stored()
				w.kept(mfa.ProtectionVoid, linkID(link.ext))
				for _, s := range []*Service{w.b, w.a} {
					w.folds(s)
					if again := w.stored(); !reflect.DeepEqual(first, again) {
						t.Fatalf("a second read of one void wrote %+v over %+v", again, first)
					}
				}
			})
		}
	})
}

// voidsOfTwoProviders voids both flags that protect the member: the reset
// path they leave lifts once both stand again, whether an act read the
// member between the two voids or one read folded them together, and
// whether or not they were ever committed (ADR-191 §4).
func voidsOfTwoProviders(t *testing.T, pods atomicPods) {
	twice := func(t *testing.T) (w *flaggedWorld, links []string) {
		t.Helper()
		w, _, link := flaggedMember(t, pods)
		w.bind("sso2", "https://second.example")
		_, other := w.link("sso2")
		w.flag("sso2")
		return w, []string{linkID(link.ext), linkID(other.ext)}
	}
	for _, order := range [][]string{{"sso", "sso2"}, {"sso2", "sso"}} {
		for _, acts := range []bool{true, false} {
			t.Run(fmt.Sprintf("%sFirst/ActBetween=%t", order[0], acts), func(t *testing.T) {
				w, links := twice(t)
				w.voided(w.rotate(order[0], "rotated", w.b))
				w.flag(order[0])
				if acts {
					w.commits(w.a, challengeFixturePassword)
				}
				w.voided(w.rotate(order[1], "rotated", w.b))
				w.commits(w.a, challengeFixturePassword)
				w.kept(mfa.ProtectionVoid, links...)
				w.refusesEnrolment(challengeFixturePassword, "while one flag is void")
				w.flag(order[1])
				w.protected(true, "once both providers are flagged again")
				w.resetPath(false, "once both providers are flagged again")
			})
		}
	}
	t.Run("PendingDisappear", func(t *testing.T) {
		w, links := twice(t)
		unknown := w.unknownWriter()
		unknown.Store(true)
		w.commits(w.a, challengeFixturePassword)
		w.kept(mfa.ProtectionVoid, links...)
		unknown.Store(false)
		w.protected(true, "once both records are trusted again")
		w.resetPath(false, "once both records are trusted again")
	})
}

// racedAnswer answers challenge p of pod a's session once other ran, between
// the reads the answer is judged on and the transaction it commits in.
func racedAnswer(w *flaggedWorld, other func(), answer func() (LoginResult, error)) {
	w.Helper()
	betweenAdmissionAndWrite(w.T, w.a, other)
	if _, err := answer(); err != nil {
		w.Fatalf("an answer raced by a void: %v", err)
	}
}

// neverAheadOfCommitted interleaves the member's acts with flags, boots and
// moves of its provider: whatever the order, no commit leaves the member
// ahead of the voids committed, and the next act leaves it level.
func neverAheadOfCommitted(t *testing.T, pods atomicPods) {
	w, _, _ := flaggedMember(t, pods)
	key := w.key("sso")
	clients := make([]idpbind.Binding, 3)
	for i, client := range []string{observeClient, "second", "third"} {
		b, err := oidc.ConfigBinding(observeIssuer, client)
		checkRecord(t, err)
		clients[i] = b
	}
	level := func(ctx context.Context) error {
		u, err := w.a.store.GetUser(ctx, w.u.ID)
		if err != nil {
			return err
		}
		// Voids only grows: read after the account, it bounds what the
		// account may have absorbed.
		rec, err := w.trust.Get(ctx, key)
		if err != nil {
			return err
		}
		if seen := trustSeen(u.Provenance.TrustSeen, key); seen > rec.Voids {
			return fmt.Errorf("the member absorbed %d voids, %d are committed", seen, rec.Voids)
		}
		return nil
	}
	var wg sync.WaitGroup
	for worker := range 3 {
		wg.Go(func() {
			r := rand.New(rand.NewPCG(uint64(time.Now().UnixNano()), uint64(worker)))
			for range 16 {
				s := []*Service{w.a, w.b}[r.IntN(2)]
				op, client := r.IntN(4), clients[r.IntN(len(clients))]
				err := credentialtx.Retry(t.Context(), 0, func(ctx context.Context) error {
					switch op {
					case 0:
						s.SetDeploymentBindings(map[string]idpbind.Binding{"sso": client})
						return nil
					case 1:
						_, _, err := s.bootBindingOnce(ctx, key, client)
						return err
					case 2:
						return s.records.acts.runner.Run(ctx, func(tx context.Context) error {
							rec, err := w.trust.Get(tx, key)
							if err != nil {
								return err
							}
							next := rec
							next.Binding = client
							next.Binding.JWKS, next.Binding.JWKSObserved = idpbind.Canonical(observeIssuer+"/jwks"), true
							next.Enabled, next.LastEnabled = true, time.Now().UTC()
							_, err = w.trust.Put(tx, next, rec.Revision, rec.LinkSeq, mfa.TrustCauseFlagOn, time.Now().UTC())
							return err
						})
					default:
						return s.records.acts.runner.Run(ctx, func(tx context.Context) error {
							_, _, err := s.facts(tx, w.u)
							return err
						})
					}
				})
				if err != nil && !errors.Is(err, mfa.ErrTrustMoved) && !errors.Is(err, credentialtx.ErrConflict) {
					t.Errorf("act %d of worker %d: %v", op, worker, err)
				}
				if err := level(t.Context()); err != nil {
					t.Errorf("after act %d of worker %d: %v", op, worker, err)
				}
			}
		})
	}
	wg.Wait()
	w.folds(w.a)
	rec := w.record("sso")
	if rec.Voids == 0 {
		t.Fatal("no interleaving voided the flag: nothing was tested")
	}
	w.absorbed("sso", rec.Voids, rec.Voids)
}
