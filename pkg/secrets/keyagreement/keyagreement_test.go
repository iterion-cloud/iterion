package keyagreement

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
	"time"

	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/secrets"
)

func material(t *testing.T) []byte {
	t.Helper()
	k := make([]byte, 32)
	if _, err := rand.Read(k); err != nil {
		t.Fatal(err)
	}
	return k
}

func ring(t *testing.T, keys map[string][]byte, current string) *secrets.KeyRingSealer {
	t.Helper()
	r, err := secrets.NewKeyRingSealer(keys, current)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// A check value is the same for the same key, differs for another, and is
// not the key.
func TestKeyCheckValueTellsKeysApartWithoutTheKey(t *testing.T) {
	a, b := material(t), material(t)
	if secrets.KeyCheckValue(a) != secrets.KeyCheckValue(append([]byte(nil), a...)) {
		t.Fatal("one key gave two check values")
	}
	if secrets.KeyCheckValue(a) == secrets.KeyCheckValue(b) {
		t.Fatal("two keys gave one check value")
	}
	if v := secrets.KeyCheckValue(a); strings.Contains(v, hex.EncodeToString(a)) || len(v) != 96 {
		t.Fatalf("check value %q: want 48 bytes of HMAC-SHA-384, never the key", v)
	}
	checks := ring(t, map[string][]byte{"k1": a, "k2": b}, "k2").KeyChecks()
	if checks["k1"] != secrets.KeyCheckValue(a) || checks["k2"] != secrets.KeyCheckValue(b) || len(checks) != 2 {
		t.Fatalf("ring checks %v", checks)
	}
}

// rec is the record of a server holding r.
func rec(id string, r Ring) Record {
	return Record{ID: id + "/n", Host: id, Current: r.CurrentKeyID(), Checks: r.KeyChecks()}
}

// The tool's current key agrees with every live server holding it under
// the same check value and current too; a server holding another key
// under that id, not holding it, or still sealing under another key, is
// named; a stale record, or one dated in the future, is not a live
// server; no live server is a refusal too.
func TestAgree(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	a, b, c := material(t), material(t), material(t)
	mine := ring(t, map[string][]byte{"k1": a, "k2": b}, "k2")
	same := ring(t, map[string][]byte{"k1": a, "k2": b}, "k2")
	stillOld := ring(t, map[string][]byte{"k1": a, "k2": b}, "k1")
	other := ring(t, map[string][]byte{"k2": c}, "k2")
	without := ring(t, map[string][]byte{"k1": a}, "k1")

	st := NewMemoryStore(func() time.Time { return now })
	if err := Agree(ctx, st, mine, LiveWindow); !errors.Is(err, ErrDisagree) || !strings.Contains(err.Error(), "no server") {
		t.Fatalf("no server recorded: %v, want a refusal", err)
	}
	st.PutAt(rec("s1", mine), now.Add(-time.Minute))
	st.PutAt(rec("s2", same), now.Add(-time.Minute))
	if err := Agree(ctx, st, mine, LiveWindow); err != nil {
		t.Fatalf("every live server holds k2, current: %v", err)
	}
	st.PutAt(rec("s3", other), now.Add(-time.Minute))
	st.PutAt(rec("s4", without), now.Add(-2*time.Minute))
	st.PutAt(rec("s5", other), now.Add(-LiveWindow-time.Second))
	st.PutAt(rec("s6", other), now.Add(time.Minute))
	st.PutAt(rec("s7", stillOld), now)
	err := Agree(ctx, st, mine, LiveWindow)
	if !errors.Is(err, ErrDisagree) {
		t.Fatalf("live servers differ: %v, want ErrDisagree", err)
	}
	for _, want := range []string{`"k2"`, "s3/n on s3 (another key under that id)", "s4/n on s4 (does not hold it)", "s7/n on s7 (current key k1)", "3 of 5 live servers differ"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("refusal %q does not say %q", err, want)
		}
	}
	for _, unwanted := range []string{"s1/", "s2/", "s5/", "s6/"} {
		if strings.Contains(err.Error(), unwanted) {
			t.Fatalf("refusal %q names %s (agreeing, stale or dated in the future)", err, unwanted)
		}
	}
}

// The tool's whole ring is compared, not its current key alone: a live
// server holding a key under an id the tool lacks, or another key under a
// non-current id, refuses the agreement.
func TestAgreeComparesEveryKeyID(t *testing.T) {
	ctx := context.Background()
	a, b, c := material(t), material(t), material(t)
	mine := ring(t, map[string][]byte{"k1": a, "k2": b}, "k2")
	for name, theirs := range map[string]*secrets.KeyRingSealer{
		`holds "k3", which this ring lacks`: ring(t, map[string][]byte{"k1": a, "k2": b, "k3": c}, "k2"),
		`another key under "k1"`:            ring(t, map[string][]byte{"k1": c, "k2": b}, "k2"),
	} {
		st := NewMemoryStore(nil)
		_ = st.Put(ctx, rec("s1", theirs))
		if err := Agree(ctx, st, mine, LiveWindow); !errors.Is(err, ErrDisagree) || !strings.Contains(err.Error(), name) {
			t.Errorf("a server that %s: %v, want ErrDisagree saying so", name, err)
		}
	}
	st := NewMemoryStore(nil)
	_ = st.Put(ctx, rec("s1", ring(t, map[string][]byte{"k2": b}, "k2")))
	if err := Agree(ctx, st, mine, LiveWindow); err != nil {
		t.Fatalf("a server holding a subset of the ring, the same: %v, want agreement", err)
	}
}

// HoldsCurrent asks of every other live server only the current key, the
// same: what a server needs before it arms.
func TestHoldsCurrent(t *testing.T) {
	ctx := context.Background()
	a, b, c := material(t), material(t), material(t)
	mine := ring(t, map[string][]byte{"k0": a, "k1": b}, "k1")
	st := NewMemoryStore(nil)
	_ = st.Put(ctx, rec("self", mine))
	_ = st.Put(ctx, rec("old-k0", ring(t, map[string][]byte{"k0": c, "k1": b}, "k1")))
	if err := HoldsCurrent(ctx, st, mine, "self/n", LiveWindow); err != nil {
		t.Fatalf("another key under a non-current id: %v, want no block", err)
	}
	_ = st.Put(ctx, rec("rogue", ring(t, map[string][]byte{"k1": c}, "k1")))
	_ = st.Put(ctx, rec("behind", ring(t, map[string][]byte{"k0": a}, "k0")))
	err := HoldsCurrent(ctx, st, mine, "self/n", LiveWindow)
	if !errors.Is(err, ErrDisagree) || !strings.Contains(err.Error(), "rogue/n on rogue (another key under that id)") || !strings.Contains(err.Error(), "behind/n on behind (does not hold it)") || strings.Contains(err.Error(), "old-k0") {
		t.Fatalf("HoldsCurrent = %v, want rogue and behind named, old-k0 not", err)
	}
}

// Divergent names only another key under an id this ring holds — not a key
// it lacks, nor another current key, both of which a rotation produces —
// and never this server's own record.
func TestDivergent(t *testing.T) {
	ctx := context.Background()
	a, b, c := material(t), material(t), material(t)
	mine := ring(t, map[string][]byte{"k1": a}, "k1")
	st := NewMemoryStore(nil)
	_ = st.Put(ctx, rec("self", mine))
	_ = st.Put(ctx, rec("adding", ring(t, map[string][]byte{"k1": a, "k2": b}, "k2")))
	if err := Divergent(ctx, st, mine, "self/n", LiveWindow); err != nil {
		t.Fatalf("a rotation in progress diverges: %v", err)
	}
	_ = st.Put(ctx, rec("rogue", ring(t, map[string][]byte{"k1": c}, "k1")))
	err := Divergent(ctx, st, mine, "self/n", LiveWindow)
	if !errors.Is(err, ErrDivergent) || !strings.Contains(err.Error(), "rogue") || !strings.Contains(err.Error(), `"k1"`) || strings.Contains(err.Error(), "adding") {
		t.Fatalf("another key under k1: %v, want ErrDivergent naming rogue and k1 only", err)
	}
	if err := Divergent(ctx, st, ring(t, map[string][]byte{"k1": c}, "k1"), "rogue/n", LiveWindow); !errors.Is(err, ErrDivergent) {
		t.Fatalf("the rogue's own view: %v, want it divergent from the others", err)
	}
}

// A recorder writes its record under the host name and a boot nonce at
// once, takes the agreement's verdict, and removes the record at stop; an
// empty host name is refused.
func TestRecorder(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	st := NewMemoryStore(nil)
	r := ring(t, map[string][]byte{"k1": material(t)}, "k1")
	if _, err := NewRecorder(st, "", r, iterlog.Nop()); err == nil {
		t.Fatal("a recorder without a host name was built")
	}
	one, err := NewRecorder(st, "pod-a", r, iterlog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	two, err := NewRecorder(st, "pod-a", r, iterlog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	if one.ID() == two.ID() || !strings.HasPrefix(one.ID(), "pod-a/") {
		t.Fatalf("record ids %q and %q: want the host name and a nonce, distinct across boots", one.ID(), two.ID())
	}
	stop := one.Start(ctx, time.Hour)
	recs, err := st.Live(ctx, LiveWindow)
	if err != nil || len(recs) != 1 || recs[0].ID != one.ID() || recs[0].Host != "pod-a" || recs[0].Checks["k1"] != r.KeyChecks()["k1"] {
		t.Fatalf("records after the start = %+v (%v)", recs, err)
	}
	if !one.Agreed() {
		t.Fatal("a lone server does not agree with itself")
	}
	_ = st.Put(ctx, rec("pod-b", ring(t, map[string][]byte{"k1": material(t)}, "k1")))
	if err := one.Record(ctx); err != nil || one.Agreed() {
		t.Fatalf("after another key under k1 appeared: err %v, agreed %v; want disagreement", err, one.Agreed())
	}
	stop(ctx)
	if recs, _ := st.Live(ctx, LiveWindow); len(recs) != 1 || recs[0].ID != "pod-b/n" {
		t.Fatalf("records after the stop = %+v, want pod-a's removed", recs)
	}
}
