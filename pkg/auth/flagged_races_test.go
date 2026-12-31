package auth

import (
	"context"
	"errors"
	"maps"
	"slices"
	"sync"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/auth/idpbind"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
)

// act reads the member in a transaction of pod s and commits what that read
// leaves, retried on a conflict as every act is.
func (w *flaggedWorld) act(s *Service) {
	w.Helper()
	if err := credentialtx.Retry(w.Context(), steadyActBudget, func(ctx context.Context) error {
		return s.records.acts.runner.Run(ctx, func(tx context.Context) error {
			_, _, err := s.facts(tx, w.u)
			return err
		})
	}); err != nil {
		w.Errorf("the member's act: %v", err)
	}
}

// bootOnce is pod s's boot comparison of slug under its own configuration,
// one attempt that may lose to another writer.
func (w *flaggedWorld) bootOnce(slug string, s *Service, live idpbind.Binding) {
	w.Helper()
	if _, step, err := s.bootBindingOnce(w.Context(), w.key(slug), live); err != nil {
		w.Errorf("the boot comparison failed at %s: %v", step, err)
	}
}

// observes is pod s's discovery of slug's configured provider, one attempt
// that may lose to another writer.
func (w *flaggedWorld) observes(slug string, s *Service) {
	w.Helper()
	fence, err := s.TrustFence(w.Context(), w.key(slug))
	if err != nil {
		w.Errorf("read the trust fence: %v", err)
		return
	}
	b := w.bindings[slug]
	b.JWKS, b.JWKSObserved = idpbind.Canonical(b.Issuer+"/jwks"), true
	if _, err = s.ObserveDiscovery(w.Context(), w.key(slug), fence, oidc.Observation{Binding: b, EndpointsHTTPS: true}); err != nil && !errors.Is(err, ErrObservationStale) {
		w.Errorf("the discovery: %v", err)
	}
}

// together runs every fn at once.
func together(fns ...func()) {
	var wg sync.WaitGroup
	for _, fn := range fns {
		wg.Go(fn)
	}
	wg.Wait()
}

// TestTrustVoidRaces: whoever meets a moved configuration first, one void
// is written, dated and audited, and the member judges it once.
func TestTrustVoidRaces(t *testing.T)      { trustVoidRaces(t, memoryActPods) }
func TestMongoTrustVoidRaces(t *testing.T) { trustVoidRaces(t, mongoActPods) }

func trustVoidRaces(t *testing.T, pods atomicPods) {
	moves := map[string]func(*flaggedWorld){
		"WriterMaterializes":       func(w *flaggedWorld) { w.move("sso", observeIssuer, "rotated") },
		"RepointOntoRefusedIssuer": func(w *flaggedWorld) { w.move("sso", googleIssuer, observeClient) },
	}
	// Each order commits its second name between the reads of its first and
	// the first's transaction, so the first to commit names it.
	orders := map[string]func(w *flaggedWorld) (byWriter bool){
		"WriterFirst": func(w *flaggedWorld) bool {
			betweenAdmissionAndWrite(w.T, w.b, func() { w.act(w.a) })
			w.bootOnce("sso", w.b, w.bindings["sso"])
			return true
		},
		"BootFirst": func(w *flaggedWorld) bool {
			betweenAdmissionAndWrite(w.T, w.a, func() { w.bootOnce("sso", w.b, w.bindings["sso"]) })
			w.act(w.a)
			return false
		},
		"ObserverFirst": func(w *flaggedWorld) bool {
			betweenAdmissionAndWrite(w.T, w.a, func() { w.observes("sso", w.b) })
			w.act(w.a)
			return false
		},
		"TwoWriters": func(w *flaggedWorld) bool {
			betweenAdmissionAndWrite(w.T, w.a, func() { w.act(w.b) })
			w.act(w.a)
			return true
		},
		"TwoWriters/LostCompareAndSet": func(w *flaggedWorld) bool {
			// The record moved between the act's read of it and its write.
			b := w.a.records.backfill
			b.configure()
			lost := false
			w.a.records.backfill.Evidence = trustEvidence{b.Evidence, materializeStore{TrustStore: b.Evidence.Trust(), fail: func() error {
				if lost {
					return nil
				}
				lost = true
				return mfa.ErrTrustMoved
			}}}
			w.act(w.a)
			if !lost {
				w.Fatal("premise: the act wrote no void")
			}
			return true
		},
		"Together": func(w *flaggedWorld) bool {
			together(
				func() { w.act(w.a) },
				func() { w.act(w.b) },
				func() { w.bootOnce("sso", w.b, w.bindings["sso"]) },
				func() { w.observes("sso", w.a) },
			)
			return len(w.audit.rows) > 0 && w.audit.rows[0].ByWriter
		},
	}
	for _, move := range slices.Sorted(maps.Keys(moves)) {
		for _, order := range slices.Sorted(maps.Keys(orders)) {
			t.Run(move+"/"+order, func(t *testing.T) {
				w, _, link := flaggedMember(t, pods)
				from := w.record("sso").ChangeSeq
				moves[move](w)
				byWriter := orders[order](w)
				w.absorbed("sso", 1, 1)
				if log := w.changes("sso", from); len(log) != 1 || !log[0].Before.Standing || log[0].After.Standing || log[0].Sequence != w.record("sso").VoidSeq {
					t.Fatalf("logged %+v, want one void", log)
				}
				if rows := w.audit.rows; len(rows) != 1 || rows[0].ByWriter != byWriter || !rows[0].Before.Stood() || rows[0].After.Stood() || !w.audit.inTx[0] {
					t.Fatalf("audited %+v, want one void, from standing to off, by the writer: %v", rows, byWriter)
				}
				w.kept(mfa.ProtectionVoid, linkID(link.ext))
				w.act(w.b)
				w.absorbed("sso", 1, 1)
				w.keepsMail("after the raced void")
			})
		}
	}
	// linkVsVoid races the member's first link to a flagged provider with
	// the boot of a pod that was given another configuration: that void takes
	// the link exactly when it was committed after it.
	linkVsVoid := func(t *testing.T, run func(w *flaggedWorld, link, boot func()), want *bool) {
		t.Helper()
		w := newFlaggedWorld(t, pods)
		w.arm()
		w.flag("sso")
		rotated, err := oidc.ConfigBinding(observeIssuer, "rotated")
		checkRecord(t, err)
		id := w.signIn(w.a, challengeFixturePassword)
		pending, err := w.a.ResumeLink(t.Context(), pendingAccountLink(t, w.a, id, "sso"))
		checkRecord(t, err)
		run(w, func() {
			got, err := w.a.ConnectExternal(pending, w.external("sso"), id.UserID, id.SessionLineage, id.SessionGeneration)
			if err != nil || !got.Created {
				w.Errorf("the link: created %v, %v", got.Created, err)
			}
		}, func() { w.bootOnce("sso", w.b, rotated) })
		rec, from := w.record("sso"), w.entry("sso").TrustFrom
		taken := rec.VoidSeq > from
		if rec.Voids != 1 || from > rec.VoidSeq || want != nil && taken != *want {
			t.Fatalf("%d voids, the last at %d, the link born at %d", rec.Voids, rec.VoidSeq, from)
		}
		w.act(w.a)
		w.absorbed("sso", 1, 1)
		after := "after the raced link"
		if taken {
			w.kept(mfa.ProtectionVoid, linkID(w.external("sso")))
			w.keepsMail(after)
			return
		}
		w.protected(false, after)
		w.resetPath(false, after)
	}
	t.Run("LinkVsVoid/LinkFirst", func(t *testing.T) {
		linkVsVoid(t, func(w *flaggedWorld, link, boot func()) {
			betweenAdmissionAndWrite(w.T, w.b, link)
			boot()
		}, new(true))
	})
	t.Run("LinkVsVoid/VoidFirst", func(t *testing.T) {
		linkVsVoid(t, func(w *flaggedWorld, link, boot func()) {
			betweenAdmissionAndWrite(w.T, w.a, boot)
			link()
		}, new(false))
	})
	t.Run("LinkVsVoid/Together", func(t *testing.T) {
		linkVsVoid(t, func(_ *flaggedWorld, link, boot func()) { together(link, boot) }, nil)
	})
}

// TestKeptFlaggedRaces: a void that races an act of the account, or its
// provider's restoration, is judged on what the account held when the act
// that judges it commits; no order loses the protection.
func TestKeptFlaggedRaces(t *testing.T)      { keptFlaggedRaces(t, memoryActPods) }
func TestMongoKeptFlaggedRaces(t *testing.T) { keptFlaggedRaces(t, mongoActPods) }

func keptFlaggedRaces(t *testing.T, pods atomicPods) {
	rotatedTo := func(w *flaggedWorld, client string) idpbind.Binding {
		w.Helper()
		b, err := oidc.ConfigBinding(observeIssuer, client)
		checkRecord(w.T, err)
		return b
	}
	restoration := map[string]func(w *flaggedWorld, flag, void func()){
		"RestorationFirst": func(w *flaggedWorld, flag, void func()) {
			flag()
			w.resetPath(false, "between the restoration and the second void")
			void()
		},
		"VoidFirst": func(_ *flaggedWorld, flag, void func()) { void(); flag() },
		"Together":  func(_ *flaggedWorld, flag, void func()) { together(flag, void) },
	}
	for _, order := range slices.Sorted(maps.Keys(restoration)) {
		t.Run("RestorationVsSecondVoid/"+order, func(t *testing.T) {
			w, _, link := flaggedMember(t, pods)
			lo := linkID(link.ext)
			w.voided(w.rotate("sso", "rotated", w.b))
			w.act(w.a)
			w.kept(mfa.ProtectionVoid, lo)
			next := rotatedTo(w, "rotated-again")
			restoration[order](w, func() { w.flag("sso") }, func() { w.bootOnce("sso", w.b, next) })
			w.protected(true, "after the race")
			if rec := w.record("sso"); rec.Stood() {
				// The boot met a flag already off: it voided nothing.
				if rec.Voids != 1 {
					t.Fatalf("the flag stands after %d voids, want one", rec.Voids)
				}
				w.resetPath(false, "with the provider flagged again")
				return
			} else if rec.Voids != 2 {
				t.Fatalf("the flag is off after %d voids, want two", rec.Voids)
			}
			w.refusesEnrolment(challengeFixturePassword, "after the second void")
			w.act(w.a)
			w.kept(mfa.ProtectionVoid, lo)
			w.move("sso", observeIssuer, "rotated-again")
			w.flag("sso")
			w.resetPath(false, "once the provider is flagged again")
		})
	}

	// An enrolled member's removal of its last factor races the void of its
	// flagged link.
	removal := map[string]struct {
		run func(w *flaggedWorld, remove, void func())
		// owes is whether the void met the account without a factor; nil
		// where either order may win.
		owes *bool
	}{
		"RemovalFirst": {func(_ *flaggedWorld, remove, void func()) { remove(); void() }, new(true)},
		"VoidFirst": {func(w *flaggedWorld, remove, void func()) {
			betweenAdmissionAndWrite(w.T, w.a, void)
			remove()
		}, new(false)},
		"Together": {func(_ *flaggedWorld, remove, void func()) { together(remove, void) }, nil},
	}
	for _, order := range slices.Sorted(maps.Keys(removal)) {
		test := removal[order]
		t.Run("VoidVsLastFactorRemoval/"+order, func(t *testing.T) {
			w, owner, uri := enrolledFlagged(t, pods)
			owner = w.provenByTOTP(owner, uri)
			w.removes(owner, mfa.KindRecovery)
			held, err := w.a.records.factors.Credentials(t.Context(), w.u.ID)
			checkRecord(t, err)
			if len(held) != 1 {
				t.Fatalf("premise: %d factors held, want the TOTP alone", len(held))
			}
			next := rotatedTo(w, "rotated")
			test.run(w, func() {
				if _, err := w.a.RemoveFactor(t.Context(), owner, held[0].ID, "ua", "ip"); err != nil {
					t.Errorf("the owner's removal of its last factor: %v", err)
				}
			}, func() { w.bootOnce("sso", w.b, next) })
			w.act(w.b)
			w.absorbed("sso", 1, 1)
			w.protected(true, "after the race")
			p := w.stored()
			if !p.Sticky || p.ProtectionEndedSeq != 0 {
				t.Fatalf("the race left sticky %v and an end at %d", p.Sticky, p.ProtectionEndedSeq)
			}
			if test.owes != nil && (p.FlagKept != nil) != *test.owes {
				t.Fatalf("the race left the obligation %+v, want one: %v", p.FlagKept, *test.owes)
			}
			if p.FlagKept != nil {
				w.kept(mfa.ProtectionVoid, linkID(w.external("sso")))
				w.refusesEnrolment(challengeFixturePassword, "after a void met the account without a factor")
			}
		})
	}

	// A first enrolment on the password races the void of the flagged link.
	enrolment := map[string]struct {
		run    func(w *flaggedWorld, enrol, void func())
		enrols *bool
	}{
		"EnrolmentFirst": {func(_ *flaggedWorld, enrol, void func()) { enrol(); void() }, new(true)},
		"VoidFirst": {func(w *flaggedWorld, enrol, void func()) {
			betweenAdmissionAndWrite(w.T, w.a, void)
			enrol()
		}, new(false)},
		"Together": {func(_ *flaggedWorld, enrol, void func()) { together(enrol, void) }, nil},
	}
	for _, order := range slices.Sorted(maps.Keys(enrolment)) {
		test := enrolment[order]
		t.Run("VoidVsFirstEnrolment/"+order, func(t *testing.T) {
			w, _, _ := flaggedMember(t, pods)
			id := w.signIn(w.a, challengeFixturePassword)
			w.proves(w.a, id, mfa.ForFirstEnrolment, id.UserID)
			e, err := w.a.BeginTOTP(t.Context(), id, mfa.TransportPQ)
			checkRecord(t, err)
			code := authenticatorCode(t, e.URI, *w.now)
			next := rotatedTo(w, "rotated")
			var answer error
			test.run(w, func() {
				_, answer = w.a.FinishTOTP(t.Context(), id, e.ID, e.Ticket, code, mfa.TransportPQ, "ua", "ip")
			}, func() { w.bootOnce("sso", w.b, next) })
			if answer != nil && !errors.Is(answer, ErrResetPathRequired) || test.enrols != nil && (answer == nil) != *test.enrols {
				t.Fatalf("the first enrolment answered %v", answer)
			}
			if n := factorCount(t, w.b, w.u.ID); (n != 0) != (answer == nil) {
				t.Fatalf("%d factors after an enrolment that answered %v", n, answer)
			}
			w.act(w.b)
			w.absorbed("sso", 1, 1)
			w.protected(true, "after the race")
			if p := w.stored(); !p.Sticky || (p.FlagKept != nil) != (answer != nil) {
				t.Fatalf("an enrolment that answered %v left sticky %v and obligation %+v", answer, p.Sticky, p.FlagKept)
			}
		})
	}
}
