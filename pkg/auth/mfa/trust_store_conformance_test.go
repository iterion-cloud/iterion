package mfa

import (
	"context"
	"crypto/rand"
	"errors"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/iterion-cloud/iterion/pkg/auth/idpbind"
	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
	"github.com/iterion-cloud/iterion/pkg/internal/mongotest"
)

// trustPods are two views of one deployment's trust store and policy log.
// concurrent holds when a second transaction can commit while a first one
// is open (Mongo); memory transactions serialize on the coordinator.
type trustPods struct {
	a, b       TrustStore
	logA, logB PolicyStore
	tx         credentialtx.Runner
	concurrent bool
}

func memoryTrustPods() trustPods {
	coord := credentialtx.NewMemory()
	log := NewMemoryStore(coord)
	store := NewMemoryTrustStore(coord, log)
	return trustPods{a: store, b: store, logA: log, logB: log, tx: coord}
}

// trustMongoDB is a fresh database of the disposable replica set, with the
// policy schema in place.
func trustMongoDB(t *testing.T) *mongo.Database {
	t.Helper()
	uri := os.Getenv("ITERION_TEST_MONGO_URI")
	if uri == "" {
		t.Skip("requires disposable Mongo replica set")
	}
	ctx, cancel := mongotest.Ctx(t)
	defer cancel()
	client, err := mongo.Connect(options.Client().ApplyURI(uri))
	if err != nil {
		t.Fatal("could not connect to test database")
	}
	db := client.Database("iterion_trust_" + rand.Text())
	t.Cleanup(func() {
		teardown, done := mongotest.TeardownCtx()
		defer done()
		if err := db.Drop(teardown); err != nil {
			t.Error("could not drop trust fixture")
		}
		if err := client.Disconnect(teardown); err != nil {
			t.Error("could not close test client")
		}
	})
	if err := NewMongoStore(db).EnsureSchema(ctx); err != nil {
		t.Fatal("policy schema setup failed")
	}
	return db
}

func mongoTrustPods(t *testing.T) trustPods {
	db := trustMongoDB(t)
	logA, logB := NewMongoStore(db), NewMongoStore(db)
	return trustPods{a: NewMongoTrustStore(db, logA), b: NewMongoTrustStore(db, logB), logA: logA, logB: logB, tx: credentialtx.NewMongo(db), concurrent: true}
}

func TestTrustStoreConformance(t *testing.T) {
	t.Run("Memory", func(t *testing.T) { runTrustStore(t, memoryTrustPods()) })
	t.Run("Mongo", func(t *testing.T) { runTrustStore(t, mongoTrustPods(t)) })
}

// trustKey is a key of its own for each subtest, so the subtests of one
// database never read each other's records or changes.
func trustKey(t *testing.T) ProviderKey {
	return OrgKey("o", strings.NewReplacer("/", ".", " ", "_").Replace(t.Name()))
}

func inTrustTx(t *testing.T, p trustPods, fn func(tx context.Context) error) {
	t.Helper()
	if err := p.tx.Run(t.Context(), fn); err != nil {
		t.Fatalf("transaction: %v", err)
	}
}

func readTrust(t *testing.T, s TrustStore, key ProviderKey) ProviderTrust {
	t.Helper()
	rec, err := s.Get(t.Context(), key)
	if err != nil {
		t.Fatalf("read %s: %v", key, err)
	}
	return rec
}

func trustChanges(t *testing.T, log TrustLog, key ProviderKey) []TrustChange {
	t.Helper()
	changes, err := log.TrustChanges(t.Context(), []ProviderKey{key}, 0)
	if err != nil {
		t.Fatalf("read changes of %s: %v", key, err)
	}
	return changes
}

// edit writes the record through Put after edit, as an act would.
func edit(t *testing.T, p trustPods, s TrustStore, key ProviderKey, cause TrustCause, at time.Time, change func(*ProviderTrust)) ProviderTrust {
	t.Helper()
	var out ProviderTrust
	inTrustTx(t, p, func(tx context.Context) error {
		rec, err := s.EnsureOff(tx, key, at)
		if err != nil {
			return err
		}
		next := rec.clone()
		change(&next)
		out, err = s.Put(tx, next, rec.Revision, rec.LinkSeq, cause, at)
		return err
	})
	return out
}

// flagOn makes the record stand on b, as a stepped-up flag-on would.
func flagOn(t *testing.T, p trustPods, key ProviderKey, b idpbind.Binding, at time.Time) ProviderTrust {
	t.Helper()
	return edit(t, p, p.a, key, TrustCauseFlagOn, at, func(r *ProviderTrust) {
		r.Enabled, r.LastEnabled, r.Binding = true, at, b
	})
}

// normalizeWrite applies the writers' binding decision through Put.
func normalizeWrite(t *testing.T, p trustPods, s TrustStore, key ProviderKey, live Live, at time.Time) (ProviderTrust, BindingOutcome) {
	t.Helper()
	var out ProviderTrust
	var decided BindingOutcome
	inTrustTx(t, p, func(tx context.Context) error {
		rec, err := s.EnsureOff(tx, key, at)
		if err != nil {
			return err
		}
		next, o := normalize(rec, live, at)
		decided, out = o, rec
		if o.Kind == OutcomeUnchanged {
			return nil
		}
		out, err = s.Put(tx, next, rec.Revision, rec.LinkSeq, outcomeCause(o), at)
		return err
	})
	return out, decided
}

func materialize(t *testing.T, p trustPods, s TrustStore, key ProviderKey, live Live, direct BindingCause, reopened bool, at time.Time) (ProviderTrust, BindingOutcome) {
	t.Helper()
	var out ProviderTrust
	var decided BindingOutcome
	fence := readTrust(t, s, key).Revision
	inTrustTx(t, p, func(tx context.Context) error {
		var err error
		out, decided, err = s.MaterializeBinding(tx, key, fence, live, direct, reopened, at)
		return err
	})
	return out, decided
}

// checkEntry asserts the key's last change and that the record names it.
func checkEntry(t *testing.T, p trustPods, rec ProviderTrust, standingBefore, standingAfter bool, cause TrustCause) TrustChange {
	t.Helper()
	changes := trustChanges(t, p.logB, rec.Key)
	if len(changes) == 0 {
		t.Fatal("no trust change logged")
	}
	last := changes[len(changes)-1]
	if last.Before.Standing != standingBefore || last.After.Standing != standingAfter || last.Cause != cause {
		t.Fatalf("last change %+v, want standing %v→%v cause %s", last, standingBefore, standingAfter, cause)
	}
	if rec.ChangeSeq != last.Sequence || !last.After.Equal(rec.State()) {
		t.Fatalf("record names change %d with state %+v, the log's last is %d with %+v", rec.ChangeSeq, rec.State(), last.Sequence, last.After)
	}
	return last
}

func runTrustStore(t *testing.T, p trustPods) {
	at := trustAt
	a := discovered(issuerA, "https://idp-a.example/keys")
	google := configured(googleIssuer)

	t.Run("EnsureOffReturnsRecord", func(t *testing.T) {
		t.Run("Inserted", func(t *testing.T) {
			key := trustKey(t)
			var rec ProviderTrust
			inTrustTx(t, p, func(tx context.Context) error {
				var err error
				rec, err = p.a.EnsureOff(tx, key, at)
				return err
			})
			if rec.Key != key || rec.Enabled || !rec.CreatedAt.Equal(at) || rec.Revision != 0 || rec.LinkSeq != 0 || rec.Binding.Bound() {
				t.Fatalf("inserted %+v", rec)
			}
		})
		t.Run("Existing", func(t *testing.T) {
			key := trustKey(t)
			flagOn(t, p, key, a, at)
			var rec ProviderTrust
			inTrustTx(t, p, func(tx context.Context) error {
				var err error
				rec, err = p.b.EnsureOff(tx, key, at.Add(time.Hour))
				return err
			})
			if !rec.Stood() || rec.Revision != 1 || !rec.CreatedAt.Equal(at) {
				t.Fatalf("EnsureOff over a standing record returned %+v", rec)
			}
		})
	})

	t.Run("CAS", func(t *testing.T) {
		key := trustKey(t)
		rec := flagOn(t, p, key, a, at)
		for name, exp := range map[string][2]int64{"Revision": {rec.Revision - 1, rec.LinkSeq}, "LinkSeq": {rec.Revision, rec.LinkSeq + 1}} {
			err := p.tx.Run(t.Context(), func(tx context.Context) error {
				next := rec.clone()
				next.Enabled = false
				_, err := p.b.Put(tx, next, exp[0], exp[1], TrustCauseFlagOff, at)
				return err
			})
			if !errors.Is(err, ErrTrustMoved) {
				t.Fatalf("%s miss: %v, want ErrTrustMoved", name, err)
			}
		}
		if got := readTrust(t, p.a, key); got.Revision != rec.Revision || !got.Stood() || len(trustChanges(t, p.logA, key)) != 1 {
			t.Fatalf("a missed compare-and-set wrote: %+v", got)
		}
		off := edit(t, p, p.b, key, TrustCauseFlagOff, at, func(r *ProviderTrust) { r.Enabled = false })
		if off.Revision != rec.Revision+1 || readTrust(t, p.a, key).Stood() {
			t.Fatalf("the other pod's write is not seen: %+v", off)
		}
	})

	t.Run("EnsureOffVsFlagOn", func(t *testing.T) {
		t.Run("EnsureFirst", func(t *testing.T) {
			key := trustKey(t)
			inTrustTx(t, p, func(tx context.Context) error { _, err := p.a.EnsureOff(tx, key, at); return err })
			rec := flagOn(t, p, key, a, at)
			if rec.Revision != 1 || !rec.Stood() {
				t.Fatalf("flag-on after an insert-off: %+v", rec)
			}
		})
		t.Run("FlagFirst", func(t *testing.T) {
			key := trustKey(t)
			inTrustTx(t, p, func(tx context.Context) error {
				next := ProviderTrust{Key: key, Enabled: true, Binding: a, CreatedAt: at}
				_, err := p.a.Put(tx, next, 0, 0, TrustCauseFlagOn, at)
				return err
			})
			var rec ProviderTrust
			inTrustTx(t, p, func(tx context.Context) error {
				var err error
				rec, err = p.b.EnsureOff(tx, key, at.Add(time.Minute))
				return err
			})
			if rec.Revision != 1 || !rec.Stood() || !rec.CreatedAt.Equal(at) {
				t.Fatalf("insert-off after a flag-on: %+v", rec)
			}
		})
	})

	t.Run("LinkSeq", func(t *testing.T) {
		key := trustKey(t)
		var seqs []int64
		for i, s := range []TrustStore{p.a, p.b, p.a} {
			inTrustTx(t, p, func(tx context.Context) error {
				rec, err := s.AdvanceLinkSeq(tx, key, at)
				seqs = append(seqs, rec.LinkSeq)
				if i == 0 && (rec.Enabled || !rec.CreatedAt.Equal(at)) {
					t.Errorf("AdvanceLinkSeq did not insert off: %+v", rec)
				}
				return err
			})
		}
		if !slices.Equal(seqs, []int64{1, 2, 3}) {
			t.Fatalf("link sequences %v, want gap-free and monotonic", seqs)
		}
		inTrustTx(t, p, func(tx context.Context) error { _, err := p.b.EnsureOff(tx, key, at); return err })
		rec := readTrust(t, p.a, key)
		if rec.LinkSeq != 3 || rec.Revision != 0 || len(trustChanges(t, p.logA, key)) != 0 {
			t.Fatalf("EnsureOff or AdvanceLinkSeq moved the record: %+v", rec)
		}
		err := p.tx.Run(t.Context(), func(tx context.Context) error {
			_, err := p.a.Put(tx, rec, rec.Revision, 2, TrustCauseFlagOn, at)
			return err
		})
		if !errors.Is(err, ErrTrustMoved) {
			t.Fatalf("a stale link sequence: %v, want ErrTrustMoved", err)
		}
	})

	t.Run("ProviderEverOnAfter", func(t *testing.T) {
		everOn := func(t *testing.T, s TrustStore, key ProviderKey, after int64, want bool) {
			t.Helper()
			got, err := s.ProviderEverOn(t.Context(), key, after)
			if err != nil || got != want {
				t.Fatalf("ProviderEverOn(%s, %d) = %v, %v; want %v", key, after, got, err, want)
			}
		}
		t.Run("Absent", func(t *testing.T) { everOn(t, p.a, trustKey(t), 0, true) })
		t.Run("OffAtCursor", func(t *testing.T) {
			key := trustKey(t)
			flagOn(t, p, key, a, at)
			off := edit(t, p, p.a, key, TrustCauseFlagOff, at, func(r *ProviderTrust) { r.Enabled = false })
			everOn(t, p.b, key, off.ChangeSeq, false)
			everOn(t, p.b, key, off.ChangeSeq-1, true)
		})
		t.Run("OffAfterCursor", func(t *testing.T) {
			key := trustKey(t)
			flagOn(t, p, key, a, at)
			off := edit(t, p, p.a, key, TrustCauseFlagOff, at, func(r *ProviderTrust) { r.Enabled = false })
			normalizeWrite(t, p, p.a, key, configLive(configured(issuerB)), at)
			everOn(t, p.b, key, off.ChangeSeq, false)
		})
		t.Run("OnAfterCursor", func(t *testing.T) {
			key := trustKey(t)
			cursor := edit(t, p, p.a, key, TrustCauseRebind, at, func(r *ProviderTrust) { r.Binding = a }).ChangeSeq
			flagOn(t, p, key, a, at)
			edit(t, p, p.a, key, TrustCauseFlagOff, at, func(r *ProviderTrust) { r.Enabled = false })
			everOn(t, p.b, key, cursor, true)
		})
		t.Run("OnBeforeCursorThenOff", func(t *testing.T) {
			key, other := trustKey(t), OrgKey("o", "other-"+strings.ReplaceAll(t.Name(), "/", "."))
			flagOn(t, p, key, a, at)
			cursor := edit(t, p, p.a, other, TrustCauseRebind, at, func(r *ProviderTrust) { r.Binding = a }).ChangeSeq
			edit(t, p, p.a, key, TrustCauseFlagOff, at, func(r *ProviderTrust) { r.Enabled = false })
			everOn(t, p.b, key, cursor, true)
		})
		t.Run("ClockIndependent", func(t *testing.T) {
			// The store clock steps back while the sequence moves on.
			key := trustKey(t)
			flagOn(t, p, key, a, at.Add(3*time.Hour))
			off := edit(t, p, p.a, key, TrustCauseFlagOff, at.Add(2*time.Hour), func(r *ProviderTrust) { r.Enabled = false })
			normalizeWrite(t, p, p.a, key, configLive(configured(issuerB)), at.Add(time.Hour))
			everOn(t, p.b, key, off.ChangeSeq, false)
			everOn(t, p.b, key, off.ChangeSeq-1, true)
		})
		t.Run("FromZeroRebindsOnly", func(t *testing.T) {
			key := trustKey(t)
			normalizeWrite(t, p, p.a, key, configLive(configured(issuerA)), at)
			normalizeWrite(t, p, p.a, key, configLive(configured(issuerB)), at)
			if n := len(trustChanges(t, p.logA, key)); n != 2 {
				t.Fatalf("%d changes, want the adopt and the rebind", n)
			}
			everOn(t, p.b, key, 0, false)
		})
		t.Run("FromZeroStanding", func(t *testing.T) {
			key := trustKey(t)
			flagOn(t, p, key, a, at)
			edit(t, p, p.a, key, TrustCauseFlagOff, at, func(r *ProviderTrust) { r.Enabled = false })
			everOn(t, p.b, key, 0, true)
		})
		t.Run("SetAnywayNeverOn", func(t *testing.T) {
			key := trustKey(t)
			flagOn(t, p, key, google, at)
			everOn(t, p.b, key, 0, false)
		})
	})

	t.Run("Normalize", func(t *testing.T) {
		type want struct {
			out                BindingOutcome
			epoch, voids       int64
			binding            idpbind.Binding
			standing, disabled bool
		}
		check := func(t *testing.T, before, got ProviderTrust, out BindingOutcome, w want) {
			t.Helper()
			if out != w.out {
				t.Fatalf("outcome %+v, want %+v", out, w.out)
			}
			if got.Epoch != before.Epoch+w.epoch || got.Voids != before.Voids+w.voids || got.Binding != w.binding || got.Stood() != w.standing || got.LastDisabled.IsZero() == w.disabled {
				t.Fatalf("record %+v (before %+v), want %+v", got, before, w)
			}
			if w.epoch > 0 && (got.RequiredAMR != nil || got.Family != "" || got.Enabled) {
				t.Fatalf("a new epoch kept settings: %+v", got)
			}
			if out.Kind == OutcomeUnchanged {
				if got.Revision != before.Revision {
					t.Fatalf("an unchanged binding moved the revision")
				}
				return
			}
			if got.Revision != before.Revision+1 || got.BindingDigest != got.Binding.Digest() {
				t.Fatalf("revision %d (before %d), digest %q", got.Revision, before.Revision, got.BindingDigest)
			}
			if w.voids > 0 {
				if got.VoidSeq != got.ChangeSeq || !got.LastVoided.Equal(got.LastDisabled) {
					t.Fatalf("void sequence %d, change %d", got.VoidSeq, got.ChangeSeq)
				}
			} else if got.VoidSeq != before.VoidSeq {
				t.Fatalf("a non-void moved VoidSeq")
			}
			read := readTrust(t, p.b, got.Key)
			if read.Revision != got.Revision || read.Binding != got.Binding || read.Epoch != got.Epoch {
				t.Fatalf("the other pod reads %+v", read)
			}
		}
		offObserved := func(t *testing.T) ProviderKey {
			key := trustKey(t)
			normalizeWrite(t, p, p.a, key, fullLive(a), at)
			return key
		}
		t.Run("OffJWKSMovedRebinds", func(t *testing.T) {
			key := offObserved(t)
			before := readTrust(t, p.a, key)
			moved := discovered(issuerA, "https://idp-a.example/other")
			got, out := normalizeWrite(t, p, p.a, key, fullLive(moved), at)
			check(t, before, got, out, want{out: BindingOutcome{OutcomeRebind, CauseJWKSMoved}, epoch: 1, binding: moved})
			checkEntry(t, p, got, false, false, TrustCauseRebind)
		})
		t.Run("OffConfigMovedRebinds", func(t *testing.T) {
			key := offObserved(t)
			before := readTrust(t, p.a, key)
			got, out := normalizeWrite(t, p, p.a, key, configLive(configured(issuerB)), at)
			check(t, before, got, out, want{out: BindingOutcome{OutcomeRebind, CauseConfigMoved}, epoch: 1, binding: configured(issuerB)})
			checkEntry(t, p, got, false, false, TrustCauseRebind)
		})
		t.Run("OffUnboundAdopts", func(t *testing.T) {
			key := trustKey(t)
			got, out := normalizeWrite(t, p, p.a, key, configLive(configured(issuerA)), at)
			check(t, ProviderTrust{Key: key}, got, out, want{out: BindingOutcome{OutcomeAdopt, CauseConfigMoved}, binding: configured(issuerA)})
			checkEntry(t, p, got, false, false, TrustCauseRebind)
		})
		t.Run("OffUnobservedAdopts", func(t *testing.T) {
			key := trustKey(t)
			normalizeWrite(t, p, p.a, key, configLive(configured(issuerA)), at)
			before := readTrust(t, p.a, key)
			got, out := normalizeWrite(t, p, p.a, key, fullLive(a), at)
			check(t, before, got, out, want{out: BindingOutcome{OutcomeAdopt, CauseUnobserved}, binding: a})
		})
		t.Run("OffUnobservedWithSettingsRebinds", func(t *testing.T) {
			key := trustKey(t)
			normalizeWrite(t, p, p.a, key, configLive(configured(issuerA)), at)
			before := edit(t, p, p.a, key, TrustCauseRequiredAMR, at, func(r *ProviderTrust) { r.RequiredAMR = [][]string{{"mfa"}} })
			got, out := normalizeWrite(t, p, p.a, key, fullLive(a), at)
			check(t, before, got, out, want{out: BindingOutcome{OutcomeRebind, CauseUnobservedSettings}, epoch: 1, binding: a})
		})
		t.Run("OnJWKSMovedVoids", func(t *testing.T) {
			key := trustKey(t)
			before := flagOn(t, p, key, a, at)
			moved := discovered(issuerA, "https://idp-a.example/other")
			got, out := normalizeWrite(t, p, p.a, key, fullLive(moved), at.Add(time.Minute))
			check(t, before, got, out, want{out: BindingOutcome{OutcomeVoid, CauseJWKSMoved}, epoch: 1, voids: 1, binding: moved, disabled: true})
			checkEntry(t, p, got, true, false, TrustCauseVoid)
			if !got.LastDisabled.Equal(at.Add(time.Minute)) {
				t.Fatalf("LastDisabled %v", got.LastDisabled)
			}
		})
		t.Run("OnUnobservedVoids", func(t *testing.T) {
			key := trustKey(t)
			before := flagOn(t, p, key, configured(issuerA), at)
			got, out := normalizeWrite(t, p, p.a, key, fullLive(a), at)
			check(t, before, got, out, want{out: BindingOutcome{OutcomeVoid, CauseUnobserved}, epoch: 1, voids: 1, binding: a, disabled: true})
		})
		t.Run("ConfigOnlyLiveKeepsJWKS", func(t *testing.T) {
			key := offObserved(t)
			before := readTrust(t, p.a, key)
			got, out := normalizeWrite(t, p, p.a, key, configLive(configured(issuerA)), at)
			check(t, before, got, out, want{binding: a})
		})
		t.Run("EqualFullUnchanged", func(t *testing.T) {
			key := offObserved(t)
			before := readTrust(t, p.a, key)
			got, out := normalizeWrite(t, p, p.a, key, fullLive(a), at)
			check(t, before, got, out, want{binding: a})
		})
		t.Run("AbsentJWKSIsAMove", func(t *testing.T) {
			key := offObserved(t)
			before := readTrust(t, p.a, key)
			absent := discovered(issuerA, "")
			got, out := normalizeWrite(t, p, p.a, key, fullLive(absent), at)
			check(t, before, got, out, want{out: BindingOutcome{OutcomeRebind, CauseJWKSMoved}, epoch: 1, binding: absent})
		})
		t.Run("OnMovedOntoRefusedIssuerVoids", func(t *testing.T) {
			key := trustKey(t)
			before := flagOn(t, p, key, a, at)
			got, out := normalizeWrite(t, p, p.a, key, configLive(google), at)
			check(t, before, got, out, want{out: BindingOutcome{OutcomeVoid, CauseConfigMoved}, epoch: 1, voids: 1, binding: google, disabled: true})
			e := checkEntry(t, p, got, true, false, TrustCauseVoid)
			if e.After.Binding != google {
				t.Fatalf("the entry's state is bound to %+v", e.After.Binding)
			}
		})
		t.Run("SetAnywayMovedRebinds", func(t *testing.T) {
			key := trustKey(t)
			before := flagOn(t, p, key, google, at)
			if before.Stood() {
				t.Fatal("a flag on Google's issuer stands")
			}
			got, out := normalizeWrite(t, p, p.a, key, configLive(configured(issuerA)), at)
			check(t, before, got, out, want{out: BindingOutcome{OutcomeRebind, CauseConfigMoved}, epoch: 1, binding: configured(issuerA)})
			checkEntry(t, p, got, false, false, TrustCauseRebind)
			if got.VoidSeq != 0 {
				t.Fatalf("a flag that never stood logged a void at %d", got.VoidSeq)
			}
		})
	})

	t.Run("Observe", func(t *testing.T) {
		boundA := func(t *testing.T, b idpbind.Binding, change func(*ProviderTrust)) ProviderKey {
			key := trustKey(t)
			edit(t, p, p.a, key, TrustCauseRebind, at, func(r *ProviderTrust) { r.Binding = b; change(r) })
			return key
		}
		expect := func(t *testing.T, key ProviderKey, before ProviderTrust, live Live, reopened bool, want BindingOutcome) ProviderTrust {
			t.Helper()
			got, out := materialize(t, p, p.b, key, live, "", reopened, at)
			if out != want {
				t.Fatalf("observe %+v, want %+v", out, want)
			}
			read := readTrust(t, p.a, key)
			if want.Kind == OutcomeUnchanged {
				if read.Revision != before.Revision || read.Binding != before.Binding {
					t.Fatalf("an unchanged observation wrote %+v", read)
				}
				return read
			}
			if read.Revision != before.Revision+1 || read.Epoch != before.Epoch+1 || read.Binding != live.bound() || read.settingsStand() {
				t.Fatalf("observation wrote %+v (before %+v)", read, before)
			}
			if got.Revision != read.Revision {
				t.Fatalf("MaterializeBinding returned %+v, the store holds %+v", got, read)
			}
			if (want.Kind == OutcomeVoid) != (read.Voids == before.Voids+1) {
				t.Fatalf("voids %d → %d for %+v", before.Voids, read.Voids, want)
			}
			return read
		}
		moved := configLive(configured(issuerB))
		t.Run("OffConfigMoved", func(t *testing.T) {
			t.Run("RequiredAMRRebinds", func(t *testing.T) {
				key := boundA(t, a, func(r *ProviderTrust) { r.RequiredAMR = [][]string{{"mfa"}} })
				expect(t, key, readTrust(t, p.a, key), moved, false, BindingOutcome{OutcomeRebind, CauseConfigMoved})
			})
			t.Run("FamilyRebinds", func(t *testing.T) {
				key := boundA(t, a, func(r *ProviderTrust) { r.Family = FamilyEntra })
				expect(t, key, readTrust(t, p.a, key), moved, false, BindingOutcome{OutcomeRebind, CauseConfigMoved})
			})
			t.Run("ReopenedRebinds", func(t *testing.T) {
				key := boundA(t, a, func(*ProviderTrust) {})
				expect(t, key, readTrust(t, p.a, key), moved, true, BindingOutcome{OutcomeRebind, CauseConfigMoved})
			})
			t.Run("NothingStandingUnchanged", func(t *testing.T) {
				key := boundA(t, a, func(*ProviderTrust) {})
				expect(t, key, readTrust(t, p.a, key), moved, false, BindingOutcome{})
			})
		})
		t.Run("OnConfigMovedVoids", func(t *testing.T) {
			key := trustKey(t)
			before := flagOn(t, p, key, a, at)
			got := expect(t, key, before, moved, false, BindingOutcome{OutcomeVoid, CauseConfigMoved})
			checkEntry(t, p, got, true, false, TrustCauseVoid)
		})
		t.Run("OffJWKSMovedRebinds", func(t *testing.T) {
			key := boundA(t, a, func(*ProviderTrust) {})
			expect(t, key, readTrust(t, p.a, key), fullLive(discovered(issuerA, "https://idp-a.example/other")), false, BindingOutcome{OutcomeRebind, CauseJWKSMoved})
		})
		t.Run("UnboundUnchanged", func(t *testing.T) {
			key := trustKey(t)
			inTrustTx(t, p, func(tx context.Context) error { _, err := p.a.EnsureOff(tx, key, at); return err })
			expect(t, key, readTrust(t, p.a, key), configLive(configured(issuerA)), false, BindingOutcome{})
		})
		t.Run("UnboundStoodVoids", func(t *testing.T) {
			key := trustKey(t)
			before := edit(t, p, p.a, key, TrustCauseFlagOn, at, func(r *ProviderTrust) { r.Enabled = true })
			if !before.Stood() || before.Binding.Bound() {
				t.Fatalf("fixture %+v", before)
			}
			expect(t, key, before, configLive(configured(issuerA)), false, BindingOutcome{OutcomeVoid, CauseConfigMoved})
		})
		t.Run("UnobservedOffUnchanged", func(t *testing.T) {
			key := boundA(t, configured(issuerA), func(*ProviderTrust) {})
			expect(t, key, readTrust(t, p.a, key), fullLive(a), false, BindingOutcome{})
		})
		t.Run("OnConfigMovedOntoRefusedIssuerVoids", func(t *testing.T) {
			key := trustKey(t)
			before := flagOn(t, p, key, a, at)
			got := expect(t, key, before, configLive(google), false, BindingOutcome{OutcomeVoid, CauseConfigMoved})
			checkEntry(t, p, got, true, false, TrustCauseVoid)
		})
		t.Run("SetAnywayConfigMovedRebinds", func(t *testing.T) {
			key := trustKey(t)
			before := flagOn(t, p, key, discovered(googleIssuer, "https://www.googleapis.com/oauth2/v3/certs"), at)
			got := expect(t, key, before, configLive(configured(issuerA)), false, BindingOutcome{OutcomeRebind, CauseConfigMoved})
			checkEntry(t, p, got, false, false, TrustCauseRebind)
		})
		t.Run("SetAnywayEqualUnchanged", func(t *testing.T) {
			key := trustKey(t)
			g := discovered(googleIssuer, "https://www.googleapis.com/oauth2/v3/certs")
			before := flagOn(t, p, key, g, at)
			expect(t, key, before, fullLive(g), false, BindingOutcome{})
		})
		t.Run("FenceMissWritesNothing", func(t *testing.T) {
			key := trustKey(t)
			before := flagOn(t, p, key, a, at)
			err := p.tx.Run(t.Context(), func(tx context.Context) error {
				_, _, err := p.b.MaterializeBinding(tx, key, before.Revision-1, moved, "", false, at)
				return err
			})
			if !errors.Is(err, ErrTrustMoved) {
				t.Fatalf("a stale fence: %v, want ErrTrustMoved", err)
			}
			if got := readTrust(t, p.a, key); got.Revision != before.Revision || got.Voids != 0 || len(trustChanges(t, p.logA, key)) != 1 {
				t.Fatalf("a missed fence wrote %+v", got)
			}
		})
		t.Run("Direct", func(t *testing.T) {
			t.Run("RowAbsentVoids", func(t *testing.T) {
				key := trustKey(t)
				before := flagOn(t, p, key, a, at)
				got, out := materialize(t, p, p.b, key, Live{Row: RowAbsent}, CauseRowAbsent, false, at)
				if out != (BindingOutcome{OutcomeVoid, CauseRowAbsent}) || got.Voids != 1 || got.Stood() || got.Epoch != before.Epoch+1 {
					t.Fatalf("row_absent: %+v %+v", out, got)
				}
				checkEntry(t, p, got, true, false, TrustCauseVoid)
			})
			t.Run("OrgPurgedLogsPurge", func(t *testing.T) {
				key := trustKey(t)
				flagOn(t, p, key, a, at)
				got, out := materialize(t, p, p.b, key, Live{Row: RowAbsent}, CauseOrgPurged, false, at)
				if out != (BindingOutcome{OutcomeVoid, CauseOrgPurged}) || got.Voids != 1 {
					t.Fatalf("org_purged: %+v %+v", out, got)
				}
				checkEntry(t, p, got, true, false, TrustCausePurge)
			})
			t.Run("UnknownCauseRefused", func(t *testing.T) {
				key := trustKey(t)
				flagOn(t, p, key, a, at)
				fence := readTrust(t, p.a, key).Revision
				err := p.tx.Run(t.Context(), func(tx context.Context) error {
					_, _, err := p.b.MaterializeBinding(tx, key, fence, moved, CauseJWKSMoved, false, at)
					return err
				})
				if err == nil || errors.Is(err, ErrTrustMoved) {
					t.Fatalf("a direct jwks_moved: %v", err)
				}
			})
		})
	})

	t.Run("EpochBumpClearsSettings", func(t *testing.T) {
		withSettings := func(t *testing.T, enabled bool) ProviderKey {
			key := trustKey(t)
			edit(t, p, p.a, key, TrustCauseFlagOn, at, func(r *ProviderTrust) {
				r.Binding, r.Enabled, r.RequiredAMR, r.Family = a, enabled, [][]string{{"mfa", "hwk"}}, FamilyOkta
			})
			return key
		}
		cleared := func(t *testing.T, before, got ProviderTrust) {
			t.Helper()
			if got.Enabled || got.RequiredAMR != nil || got.Family != "" || got.Epoch != before.Epoch+1 {
				t.Fatalf("after the epoch: %+v", got)
			}
		}
		t.Run("Void", func(t *testing.T) {
			key := withSettings(t, true)
			before := readTrust(t, p.a, key)
			got, _ := normalizeWrite(t, p, p.a, key, configLive(configured(issuerB)), at)
			cleared(t, before, got)
		})
		t.Run("Rebind", func(t *testing.T) {
			key := withSettings(t, false)
			before := readTrust(t, p.a, key)
			got, _ := normalizeWrite(t, p, p.a, key, configLive(configured(issuerB)), at)
			cleared(t, before, got)
		})
		t.Run("Delete", func(t *testing.T) {
			key := withSettings(t, true)
			before := readTrust(t, p.a, key)
			got := edit(t, p, p.b, key, TrustCauseDelete, at, bumpEpoch)
			cleared(t, before, got)
			checkEntry(t, p, got, true, false, TrustCauseDelete)
		})
	})

	t.Run("VoidSeq", func(t *testing.T) {
		voided := func(t *testing.T) (ProviderKey, ProviderTrust) {
			key := trustKey(t)
			flagOn(t, p, key, a, at)
			rec, _ := normalizeWrite(t, p, p.a, key, configLive(configured(issuerB)), at)
			return key, rec
		}
		t.Run("IsEntrySequence", func(t *testing.T) {
			_, rec := voided(t)
			e := checkEntry(t, p, rec, true, false, TrustCauseVoid)
			if rec.VoidSeq != e.Sequence || rec.VoidSeq <= 0 || rec.VoidSeq > rec.ChangeSeq || rec.Voids != 1 {
				t.Fatalf("VS1: voids %d, void %d, change %d, entry %d", rec.Voids, rec.VoidSeq, rec.ChangeSeq, e.Sequence)
			}
		})
		t.Run("RebindKeeps", func(t *testing.T) {
			key, rec := voided(t)
			got, out := normalizeWrite(t, p, p.a, key, fullLive(discovered(issuerA, "https://idp-a.example/keys")), at)
			if out.Kind != OutcomeRebind || got.VoidSeq != rec.VoidSeq || got.ChangeSeq <= rec.ChangeSeq {
				t.Fatalf("rebind %+v: void %d → %d, change %d → %d", out, rec.VoidSeq, got.VoidSeq, rec.ChangeSeq, got.ChangeSeq)
			}
		})
		t.Run("AdoptKeeps", func(t *testing.T) {
			key, rec := voided(t)
			got, out := normalizeWrite(t, p, p.a, key, fullLive(discovered(issuerB, "https://idp-b.example/keys")), at)
			if out.Kind != OutcomeAdopt || got.VoidSeq != rec.VoidSeq || got.ChangeSeq <= rec.ChangeSeq {
				t.Fatalf("adopt %+v: void %d → %d", out, rec.VoidSeq, got.VoidSeq)
			}
		})
		t.Run("FlagActKeeps", func(t *testing.T) {
			key, rec := voided(t)
			got := edit(t, p, p.a, key, TrustCauseFlagOn, at, func(r *ProviderTrust) { r.Enabled = true })
			if got.VoidSeq != rec.VoidSeq || got.Voids != rec.Voids {
				t.Fatalf("a flag act moved the void: %+v", got)
			}
		})
		t.Run("CASMissWritesNone", func(t *testing.T) {
			key, rec := voided(t)
			err := p.tx.Run(t.Context(), func(tx context.Context) error {
				next, _ := normalize(rec, configLive(configured(issuerA)), at)
				_, err := p.b.Put(tx, next, rec.Revision-1, rec.LinkSeq, TrustCauseRebind, at)
				return err
			})
			got := readTrust(t, p.a, key)
			if !errors.Is(err, ErrTrustMoved) || got.VoidSeq != rec.VoidSeq || got.ChangeSeq != rec.ChangeSeq || len(trustChanges(t, p.logA, key)) != 2 {
				t.Fatalf("a missed write: %v, %+v", err, got)
			}
		})
		t.Run("NeverStoodNoVoid", func(t *testing.T) {
			key := trustKey(t)
			flagOn(t, p, key, google, at)
			got, out := normalizeWrite(t, p, p.a, key, configLive(configured(issuerA)), at)
			if out.Kind != OutcomeRebind || got.Voids != 0 || got.VoidSeq != 0 || !got.LastDisabled.IsZero() {
				t.Fatalf("VS4: a flag that never stood voided: %+v %+v", out, got)
			}
		})
		t.Run("TwoPodsVoidOnce", func(t *testing.T) {
			key := trustKey(t)
			before := flagOn(t, p, key, a, at)
			live := configLive(configured(issuerB))
			var wg sync.WaitGroup
			errs := make([]error, 2)
			for i, s := range []TrustStore{p.a, p.b} {
				wg.Add(1)
				go func() {
					defer wg.Done()
					errs[i] = credentialtx.Retry(t.Context(), 10*time.Second, func(ctx context.Context) error {
						return p.tx.Run(ctx, func(tx context.Context) error {
							_, _, err := s.MaterializeBinding(tx, key, before.Revision, live, "", false, at)
							return err
						})
					})
				}()
			}
			wg.Wait()
			won := 0
			for _, err := range errs {
				switch {
				case err == nil:
					won++
				case !errors.Is(err, ErrTrustMoved):
					t.Fatalf("a pod failed otherwise: %v", err)
				}
			}
			got := readTrust(t, p.a, key)
			changes := trustChanges(t, p.logA, key)
			if won != 1 || got.Voids != 1 || len(changes) != 2 || got.VoidSeq != changes[1].Sequence {
				t.Fatalf("%d winners, voids %d, %d changes, void sequence %d", won, got.Voids, len(changes), got.VoidSeq)
			}
		})
	})

	t.Run("WriteShape", func(t *testing.T) {
		refused := func(t *testing.T, key ProviderKey, change func(*ProviderTrust)) {
			t.Helper()
			before := readTrust(t, p.a, key)
			err := p.tx.Run(t.Context(), func(tx context.Context) error {
				next := before.clone()
				change(&next)
				_, err := p.b.Put(tx, next, before.Revision, before.LinkSeq, TrustCauseFlagOn, at)
				return err
			})
			if err == nil || errors.Is(err, ErrTrustMoved) {
				t.Fatalf("a write of the wrong shape: %v", err)
			}
			if got := readTrust(t, p.a, key); got.Revision != before.Revision || got.Voids != before.Voids || got.Epoch != before.Epoch {
				t.Fatalf("a refused write left %+v", got)
			}
		}
		t.Run("VoidsMoveWithoutVoid", func(t *testing.T) {
			key := trustKey(t)
			flagOn(t, p, key, a, at)
			refused(t, key, func(r *ProviderTrust) { r.Voids++ })
		})
		t.Run("EpochMoveKeepsFlag", func(t *testing.T) {
			key := trustKey(t)
			flagOn(t, p, key, a, at)
			refused(t, key, func(r *ProviderTrust) { r.Epoch += 5 })
		})
		t.Run("EpochBackwards", func(t *testing.T) {
			key := trustKey(t)
			flagOn(t, p, key, a, at)
			normalizeWrite(t, p, p.a, key, configLive(configured(issuerB)), at)
			refused(t, key, func(r *ProviderTrust) { r.Epoch--; r.Binding, r.Enabled = a, true })
		})
		t.Run("VoidUnderAnotherCause", func(t *testing.T) {
			key := trustKey(t)
			before := flagOn(t, p, key, a, at)
			refused(t, key, func(r *ProviderTrust) {
				r.Voids++
				bumpEpoch(r)
			})
			refused(t, key, func(r *ProviderTrust) {
				next, _ := normalize(before, configLive(configured(issuerB)), at)
				next.LastVoided = time.Time{}
				*r = next
			})
		})
		t.Run("VoidRestatedInOneWrite", func(t *testing.T) {
			key := trustKey(t)
			before := flagOn(t, p, key, a, at)
			refused(t, key, func(r *ProviderTrust) {
				next, _ := normalize(before, configLive(configured(issuerB)), at)
				next.Enabled = true
				*r = next
			})
		})
	})

	t.Run("ObserveRequiresPresentRow", func(t *testing.T) {
		key := trustKey(t)
		before := flagOn(t, p, key, a, at)
		for _, row := range []RowState{0, RowAbsent, RowDeleted, RowGitHub} {
			err := p.tx.Run(t.Context(), func(tx context.Context) error {
				_, _, err := p.b.MaterializeBinding(tx, key, before.Revision, Live{Row: row}, "", false, at)
				return err
			})
			if err == nil {
				t.Fatalf("an observation of row state %d was accepted", row)
			}
		}
		if got := readTrust(t, p.a, key); got.Revision != before.Revision || got.Voids != 0 {
			t.Fatalf("a refused observation wrote %+v", got)
		}
	})

	t.Run("PutInsertAfterConcurrentEnsureOff", func(t *testing.T) {
		if !p.concurrent {
			t.Skip("memory transactions serialize on the coordinator")
		}
		key := trustKey(t)
		attempts := 0
		err := credentialtx.Retry(t.Context(), 10*time.Second, func(ctx context.Context) error {
			return p.tx.Run(ctx, func(tx context.Context) error {
				attempts++
				if _, err := p.a.Get(tx, key); err != nil {
					return err
				}
				if attempts == 1 {
					// Another writer inserts the record after this attempt's
					// snapshot and commits.
					if _, err := p.b.EnsureOff(t.Context(), key, at); err != nil {
						return err
					}
				}
				_, err := p.a.Put(tx, ProviderTrust{Key: key, Enabled: true, Binding: a, CreatedAt: at}, 0, 0, TrustCauseFlagOn, at)
				return err
			})
		})
		got := readTrust(t, p.b, key)
		if err != nil || attempts < 2 || !got.Stood() || got.Revision != 1 {
			t.Fatalf("a flag-on racing an insert-off: %v after %d attempts, %+v", err, attempts, got)
		}
	})

	t.Run("Generation", func(t *testing.T) {
		t.Run("AbsentIsZero", func(t *testing.T) {
			rev, epoch, err := p.a.Generation(t.Context(), trustKey(t))
			if err != nil || rev != 0 || epoch != 0 {
				t.Fatalf("an absent record's generation: %d %d %v", rev, epoch, err)
			}
		})
		t.Run("ReadsPublished", func(t *testing.T) {
			key := trustKey(t)
			flagOn(t, p, key, a, at)
			got, _ := normalizeWrite(t, p, p.a, key, configLive(configured(issuerB)), at)
			rev, epoch, err := p.b.Generation(t.Context(), key)
			if err != nil || rev != got.Revision || epoch != got.Epoch {
				t.Fatalf("generation %d %d %v, the record is at %d %d", rev, epoch, err, got.Revision, got.Epoch)
			}
		})
		t.Run("InTransactionRefused", func(t *testing.T) {
			key := trustKey(t)
			before := flagOn(t, p, key, a, at)
			err := p.tx.Run(t.Context(), func(tx context.Context) error {
				if _, _, err := p.a.MaterializeBinding(tx, key, before.Revision, configLive(configured(issuerB)), "", false, at); err != nil {
					return err
				}
				rev, epoch, err := p.b.Generation(tx, key)
				if !errors.Is(err, ErrGenerationInTransaction) || rev != 0 || epoch != 0 {
					t.Errorf("a generation read inside a transaction: %d %d %v", rev, epoch, err)
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
		})
	})

	t.Run("TrustChangeLog", func(t *testing.T) {
		t.Run("Atomic", func(t *testing.T) {
			key := trustKey(t)
			before := flagOn(t, p, key, a, at)
			boom := errors.New("act failed after the write")
			err := p.tx.Run(t.Context(), func(tx context.Context) error {
				next := before.clone()
				next.Enabled = false
				if _, err := p.a.Put(tx, next, before.Revision, before.LinkSeq, TrustCauseFlagOff, at); err != nil {
					return err
				}
				return boom
			})
			if !errors.Is(err, boom) {
				t.Fatalf("transaction: %v", err)
			}
			if got := readTrust(t, p.b, key); got.Revision != before.Revision || !got.Stood() || len(trustChanges(t, p.logB, key)) != 1 {
				t.Fatalf("an aborted write left %+v", got)
			}
		})
		t.Run("CASMissWritesNothing", func(t *testing.T) {
			key := trustKey(t)
			before := flagOn(t, p, key, a, at)
			err := p.tx.Run(t.Context(), func(tx context.Context) error {
				next := before.clone()
				next.Enabled = false
				_, err := p.b.Put(tx, next, before.Revision+1, before.LinkSeq, TrustCauseFlagOff, at)
				return err
			})
			if !errors.Is(err, ErrTrustMoved) || len(trustChanges(t, p.logA, key)) != 1 {
				t.Fatalf("a missed compare-and-set logged: %v", err)
			}
		})
		t.Run("Chain", func(t *testing.T) {
			key := trustKey(t)
			flagOn(t, p, key, a, at)
			edit(t, p, p.b, key, TrustCauseRequiredAMR, at, func(r *ProviderTrust) { r.RequiredAMR = [][]string{{"mfa"}} })
			edit(t, p, p.a, key, TrustCauseFamily, at, func(r *ProviderTrust) { r.Family = FamilyEntra })
			normalizeWrite(t, p, p.b, key, configLive(configured(issuerB)), at)
			flagOn(t, p, key, configured(issuerB), at)
			changes := trustChanges(t, p.logA, key)
			if len(changes) != 5 {
				t.Fatalf("%d changes, want 5", len(changes))
			}
			if !changes[0].Before.Equal(TrustState{}) {
				t.Fatalf("the first change starts from %+v", changes[0].Before)
			}
			for i := 1; i < len(changes); i++ {
				if !changes[i].Before.Equal(changes[i-1].After) || changes[i].Sequence <= changes[i-1].Sequence {
					t.Fatalf("I-T2 broken at %d: %+v after %+v", i, changes[i], changes[i-1])
				}
			}
			if rec := readTrust(t, p.b, key); !changes[4].After.Equal(rec.State()) || rec.ChangeSeq != changes[4].Sequence {
				t.Fatalf("the last change %+v is not the record %+v", changes[4], rec.State())
			}
		})
		t.Run("SharedSequenceWithPolicy", func(t *testing.T) {
			key := trustKey(t)
			first := flagOn(t, p, key, a, at)
			scope := ScopeForOrg("seq-" + strings.ReplaceAll(t.Name(), "/", "."))
			var revision Revision
			inTrustTx(t, p, func(tx context.Context) error {
				revision = Revision{Key: scope.PolicyKey(), Scope: scope, Revision: 1, At: at, Actor: "actor", Act: "act", Policy: PolicySpec{}}
				return p.logB.CommitPolicy(tx, revision)
			})
			snap, err := p.logA.PolicySnapshot(t.Context(), []string{scope.PolicyKey()}, -1)
			if err != nil {
				t.Fatal(err)
			}
			policySeq := snap.Current[scope.PolicyKey()].Sequence
			second := edit(t, p, p.a, key, TrustCauseFlagOff, at, func(r *ProviderTrust) { r.Enabled = false })
			if first.ChangeSeq >= policySeq || policySeq >= second.ChangeSeq {
				t.Fatalf("sequences trust %d, policy %d, trust %d: not one total order", first.ChangeSeq, policySeq, second.ChangeSeq)
			}
		})
		t.Run("RebindOfOffRecordLogged", func(t *testing.T) {
			key := trustKey(t)
			normalizeWrite(t, p, p.a, key, fullLive(a), at)
			got, out := normalizeWrite(t, p, p.b, key, fullLive(discovered(issuerA, "https://idp-a.example/other")), at)
			if out.Kind != OutcomeRebind {
				t.Fatalf("outcome %+v", out)
			}
			checkEntry(t, p, got, false, false, TrustCauseRebind)
		})
		t.Run("EnsureOffAndLinkSeqNotLogged", func(t *testing.T) {
			key := trustKey(t)
			inTrustTx(t, p, func(tx context.Context) error {
				if _, err := p.a.EnsureOff(tx, key, at); err != nil {
					return err
				}
				_, err := p.b.AdvanceLinkSeq(tx, key, at)
				return err
			})
			if n := len(trustChanges(t, p.logA, key)); n != 0 {
				t.Fatalf("%d changes logged", n)
			}
		})
		t.Run("KeysAfterQuery", func(t *testing.T) {
			k1 := trustKey(t)
			k2, k3 := k1+"-2", k1+"-3"
			s1 := flagOn(t, p, k1, a, at).ChangeSeq
			flagOn(t, p, k2, a, at)
			s3 := flagOn(t, p, k3, a, at).ChangeSeq
			s1b := edit(t, p, p.a, k1, TrustCauseFlagOff, at, func(r *ProviderTrust) { r.Enabled = false }).ChangeSeq
			got, err := p.logB.TrustChanges(t.Context(), []ProviderKey{k1, k3}, s1)
			if err != nil {
				t.Fatal(err)
			}
			var seqs []int64
			for _, c := range got {
				seqs = append(seqs, c.Sequence)
			}
			if !slices.Equal(seqs, []int64{s3, s1b}) {
				t.Fatalf("changes after %d of k1 and k3: %v, want %v", s1, seqs, []int64{s3, s1b})
			}
			if none, err := p.logB.TrustChanges(t.Context(), nil, 0); err != nil || len(none) != 0 {
				t.Fatalf("no keys read %d changes, %v", len(none), err)
			}
		})
		t.Run("NilEqualsEmptyRequiredAMR", func(t *testing.T) {
			key := trustKey(t)
			flagOn(t, p, key, a, at)
			edit(t, p, p.a, key, TrustCauseRequiredAMR, at, func(r *ProviderTrust) { r.RequiredAMR = [][]string{} })
			edit(t, p, p.a, key, TrustCauseRequiredAMR, at, func(r *ProviderTrust) { r.RequiredAMR = [][]string{{"mfa", "hwk"}, {"otp"}} })
			edit(t, p, p.a, key, TrustCauseRequiredAMR, at, func(r *ProviderTrust) { r.RequiredAMR = [][]string{{"otp", "otp"}, {"hwk", "mfa"}} })
			if n := len(trustChanges(t, p.logA, key)); n != 2 {
				t.Fatalf("%d changes, want the flag-on and one amr change", n)
			}
		})
		t.Run("FencesTheKey", func(t *testing.T) {
			ms, ok := p.logA.(*MongoStore)
			if !ok {
				t.Skip("the memory twin fences by its coordinator")
			}
			key := trustKey(t)
			flagOn(t, p, key, a, at)
			n, err := ms.policyFences.CountDocuments(t.Context(), bson.M{"_id": TrustFenceKey(key)})
			if err != nil || n != 1 {
				t.Fatalf("trust fence rows %d, %v", n, err)
			}
		})
	})
}

func TestPolicyStoreConformance(t *testing.T) {
	t.Run("Memory", func(t *testing.T) {
		coord := credentialtx.NewMemory()
		s := NewMemoryStore(coord)
		runPolicySequence(t, s, s, coord, false)
	})
	t.Run("Mongo", func(t *testing.T) {
		db := trustMongoDB(t)
		runPolicySequence(t, NewMongoStore(db), NewMongoStore(db), credentialtx.NewMongo(db), true)
	})
}

// runPolicySequence needs a fresh store: EmptyIsZero reads the counter
// before any allocation.
func runPolicySequence(t *testing.T, a, b PolicyStore, tx credentialtx.Runner, concurrent bool) {
	change := func(key string) TrustChange {
		return TrustChange{Key: ProviderKey(key), At: trustAt, After: TrustState{Standing: true}, Cause: TrustCauseFlagOn}
	}
	t.Run("Sequence", func(t *testing.T) {
		t.Run("EmptyIsZero", func(t *testing.T) {
			if err := tx.Run(t.Context(), func(ctx context.Context) error {
				n, err := a.Sequence(ctx)
				if err == nil && n != 0 {
					t.Errorf("an empty store's sequence is %d", n)
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
		})
		t.Run("OutsideTransactionRefused", func(t *testing.T) {
			if _, err := a.Sequence(t.Context()); !errors.Is(err, ErrTransactionRequired) {
				t.Fatalf("Sequence outside a transaction: %v", err)
			}
		})
		t.Run("SeesOwnAllocation", func(t *testing.T) {
			if err := tx.Run(t.Context(), func(ctx context.Context) error {
				s, err := a.CommitTrustChange(ctx, change("org:o/own"))
				if err != nil {
					return err
				}
				n, err := a.Sequence(ctx)
				if err == nil && n != s {
					t.Errorf("Sequence %d after allocating %d", n, s)
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
		})
		t.Run("Snapshot", func(t *testing.T) {
			t.Run("AllocFirst", func(t *testing.T) {
				var sB int64
				if err := tx.Run(t.Context(), func(ctx context.Context) error {
					var err error
					sB, err = b.CommitTrustChange(ctx, change("org:o/alloc-first"))
					return err
				}); err != nil {
					t.Fatal(err)
				}
				if err := tx.Run(t.Context(), func(ctx context.Context) error {
					n, err := a.Sequence(ctx)
					if err != nil {
						return err
					}
					seen, err := a.TrustChanges(ctx, []ProviderKey{"org:o/alloc-first"}, 0)
					if err == nil && (n < sB || len(seen) != 1) {
						t.Errorf("after B's commit at %d, A reads sequence %d and %d changes", sB, n, len(seen))
					}
					return err
				}); err != nil {
					t.Fatal(err)
				}
			})
			// A's snapshot holds a prefix of the sequence: a change B commits
			// after A's first read is neither counted by A's Sequence nor
			// returned by A's TrustChanges.
			t.Run("ReadFirst", func(t *testing.T) {
				type result struct {
					seq int64
					err error
				}
				done := make(chan result, 1)
				var seqA int64
				var seenA []TrustChange
				waited := false
				err := tx.Run(t.Context(), func(ctx context.Context) error {
					if _, err := a.ReadTimeline(ctx, "snapshot-anchor"); err != nil {
						return err
					}
					go func() {
						var r result
						r.err = tx.Run(t.Context(), func(ctx context.Context) error {
							var err error
							r.seq, err = b.CommitTrustChange(ctx, change("org:o/read-first"))
							return err
						})
						done <- r
					}()
					if concurrent {
						r := <-done
						if r.err != nil {
							return r.err
						}
						done <- r
						waited = true
					}
					var err error
					if seqA, err = a.Sequence(ctx); err != nil {
						return err
					}
					seenA, err = a.TrustChanges(ctx, []ProviderKey{"org:o/read-first"}, 0)
					return err
				})
				if err != nil {
					t.Fatal(err)
				}
				r := <-done
				if r.err != nil {
					t.Fatal(r.err)
				}
				if concurrent && !waited {
					t.Fatal("B did not commit while A was open")
				}
				if seqA >= r.seq || len(seenA) != 0 {
					t.Fatalf("A read sequence %d and %d changes; B committed %d after A's first read", seqA, len(seenA), r.seq)
				}
			})
		})
	})
}
