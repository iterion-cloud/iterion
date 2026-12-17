package auth

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"

	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/secrets"
)

// cheapHashConfig keeps the hasher tests fast; the cost is what the
// stored PHC string records, never what the assertions are about.
var cheapHashConfig = PasswordHashConfig{MemoryKiB: 256, Time: 1, Threads: 1}

// hashForTest returns the unsealed PHC string of pw under the default
// cost: what a service built without a sealer and without a
// PasswordHashConfig writes, so a login over it needs no rehash.
func hashForTest(pw string) (string, error) {
	return hashPHC(pw, defaultArgonParams)
}

// productionArgonDefaults are the defaults a production hasher takes; the
// suite runs under UseCheapPasswordHashingForTests.
var productionArgonDefaults = argonParams{memoryKiB: DefaultPasswordMemoryKiB, time: DefaultPasswordTime, threads: DefaultPasswordThreads}

func newTestHasher(t *testing.T, opts PasswordHasherOptions) *PasswordHasher {
	t.Helper()
	if opts.Config == (PasswordHashConfig{}) {
		opts.Config = cheapHashConfig
	}
	h, err := NewPasswordHasher(opts)
	if err != nil {
		t.Fatalf("NewPasswordHasher: %v", err)
	}
	return h
}

// newArmedHasher is newTestHasher with sealing armed: every hash it
// writes is sealed.
func newArmedHasher(t *testing.T, opts PasswordHasherOptions) *PasswordHasher {
	t.Helper()
	h := newTestHasher(t, opts)
	if err := h.ArmSealing(); err != nil {
		t.Fatalf("ArmSealing: %v", err)
	}
	return h
}

// counterValue reads a counter's current value.
func counterValue(t *testing.T, c prometheus.Counter) float64 {
	t.Helper()
	var m dto.Metric
	if err := c.Write(&m); err != nil {
		t.Fatal(err)
	}
	return m.GetCounter().GetValue()
}

// testKeyRing builds a ring holding a fresh 32-byte key per id.
func testKeyRing(t *testing.T, ids ...string) map[string][]byte {
	t.Helper()
	ring := map[string][]byte{}
	for _, id := range ids {
		k := make([]byte, 32)
		if _, err := rand.Read(k); err != nil {
			t.Fatal(err)
		}
		ring[id] = k
	}
	return ring
}

func sealerOver(t *testing.T, ring map[string][]byte, current string) secrets.KeyedSealer {
	t.Helper()
	s, err := secrets.NewKeyRingSealer(ring, current)
	if err != nil {
		t.Fatalf("NewKeyRingSealer: %v", err)
	}
	return s
}

func TestSealedPasswordHashRoundTrip(t *testing.T) {
	ctx := context.Background()
	ring := testKeyRing(t, "k1")
	sealer := sealerOver(t, ring, "k1")
	h := newArmedHasher(t, PasswordHasherOptions{Sealer: sealer})

	stored, err := h.Hash(ctx, "user-1", "correct horse")
	if err != nil {
		t.Fatalf("Hash: %v", err)
	}
	if !strings.HasPrefix(stored, "$iterion-sealed$v=1$k1$") {
		t.Fatalf("stored = %q, want the sealed format under k1", stored)
	}
	if strings.Contains(stored, "argon2id") {
		t.Fatalf("stored = %q carries the PHC string in clear", stored)
	}
	kid, inner, fallback, err := openSealedPasswordHash(sealer, "user-1", stored)
	if err != nil || kid != "k1" || fallback {
		t.Fatalf("open: kid=%q err=%v", kid, err)
	}
	if !strings.HasPrefix(inner, "$argon2id$v=19$m=256,t=1,p=1$") {
		t.Fatalf("sealed PHC = %q, want the configured parameters", inner)
	}
	ok, rehash, err := h.Verify(ctx, "user-1", "correct horse", stored)
	if err != nil || !ok || rehash {
		t.Fatalf("Verify = ok %v, rehash %v, err %v; want a match needing no rehash", ok, rehash, err)
	}
	if ok, _, err := h.Verify(ctx, "user-1", "wrong horse", stored); ok || err != nil {
		t.Fatalf("Verify of a wrong password = ok %v, err %v; want a plain mismatch", ok, err)
	}
}

func TestSealedPasswordHashIsBoundToItsAccount(t *testing.T) {
	ctx := context.Background()
	h := newArmedHasher(t, PasswordHasherOptions{Sealer: sealerOver(t, testKeyRing(t, "k1"), "k1")})
	stored, err := h.Hash(ctx, "victim", "shared-password")
	if err != nil {
		t.Fatal(err)
	}
	// The attacker's account receives the victim's sealed hash: the seal
	// names the victim, so it opens for nobody else.
	ok, _, err := h.Verify(ctx, "attacker", "shared-password", stored)
	if ok || !errors.Is(err, ErrPasswordKeyUnavailable) {
		t.Fatalf("a sealed hash copied to another account: ok %v, err %v; want ErrPasswordKeyUnavailable", ok, err)
	}
}

func TestPasswordHashUnderARetiredCurrentKeyOpensAndAsksForRehash(t *testing.T) {
	ctx := context.Background()
	ring := testKeyRing(t, "k1", "k2")
	before := newArmedHasher(t, PasswordHasherOptions{Sealer: sealerOver(t, ring, "k1")})
	stored, err := before.Hash(ctx, "u", "pw-123456")
	if err != nil {
		t.Fatal(err)
	}
	after := newArmedHasher(t, PasswordHasherOptions{Sealer: sealerOver(t, ring, "k2")})
	ok, rehash, err := after.Verify(ctx, "u", "pw-123456", stored)
	if err != nil || !ok || !rehash {
		t.Fatalf("Verify under a rotated ring = ok %v, rehash %v, err %v; want a match that asks for a rehash", ok, rehash, err)
	}
	fresh, err := after.Hash(ctx, "u", "pw-123456")
	if err != nil || !strings.HasPrefix(fresh, "$iterion-sealed$v=1$k2$") {
		t.Fatalf("rehash = %q (%v), want sealed under k2", fresh, err)
	}
}

func TestPasswordHashUnderAnUnknownKeyIsKeyUnavailable(t *testing.T) {
	ctx := context.Background()
	h1 := newArmedHasher(t, PasswordHasherOptions{Sealer: sealerOver(t, testKeyRing(t, "k1"), "k1")})
	stored, err := h1.Hash(ctx, "u", "pw-123456")
	if err != nil {
		t.Fatal(err)
	}
	lost := newTestHasher(t, PasswordHasherOptions{Sealer: sealerOver(t, testKeyRing(t, "k2"), "k2")})
	if ok, _, err := lost.Verify(ctx, "u", "pw-123456", stored); ok || !errors.Is(err, ErrPasswordKeyUnavailable) {
		t.Fatalf("a hash sealed under a key the ring lost: ok %v, err %v; want ErrPasswordKeyUnavailable", ok, err)
	}
	// The same key id over other material: the seal does not open.
	swapped := newTestHasher(t, PasswordHasherOptions{Sealer: sealerOver(t, testKeyRing(t, "k1"), "k1")})
	if ok, _, err := swapped.Verify(ctx, "u", "pw-123456", stored); ok || !errors.Is(err, ErrPasswordKeyUnavailable) {
		t.Fatalf("a hash sealed under other key material: ok %v, err %v; want ErrPasswordKeyUnavailable", ok, err)
	}
	unsealed := newTestHasher(t, PasswordHasherOptions{})
	if ok, _, err := unsealed.Verify(ctx, "u", "pw-123456", stored); ok || !errors.Is(err, ErrPasswordKeyUnavailable) {
		t.Fatalf("a sealed hash read without a ring: ok %v, err %v; want ErrPasswordKeyUnavailable", ok, err)
	}
}

// A hash whose named key is not in the ring, or does not open it, is tried
// under every ring key: one that opens it (the key material re-labelled,
// a ring rebuilt under other ids) verifies it, and once armed asks for a
// re-seal under the current key; before arming it is never rewritten.
func TestSealedPasswordHashOpensUnderAnotherRingKey(t *testing.T) {
	ctx := context.Background()
	material := testKeyRing(t, "k1")
	stored, err := newArmedHasher(t, PasswordHasherOptions{Sealer: sealerOver(t, material, "k1")}).Hash(ctx, "u", "pw-123456")
	if err != nil {
		t.Fatal(err)
	}
	relabelled := map[string][]byte{"k9": material["k1"]}
	for id, k := range testKeyRing(t, "k2") {
		relabelled[id] = k
	}
	h := newTestHasher(t, PasswordHasherOptions{Sealer: sealerOver(t, relabelled, "k2")})
	if ok, rehash, err := h.Verify(ctx, "u", "pw-123456", stored); err != nil || !ok || rehash {
		t.Fatalf("a hash its named key does not open, before arming = ok %v, rehash %v, err %v; want a match needing nothing", ok, rehash, err)
	}
	if err := h.ArmSealing(); err != nil {
		t.Fatal(err)
	}
	if ok, rehash, err := h.Verify(ctx, "u", "pw-123456", stored); err != nil || !ok || !rehash {
		t.Fatalf("a hash its named key does not open, once armed = ok %v, rehash %v, err %v; want a match that asks to be re-sealed", ok, rehash, err)
	}
	if ok, _, err := h.Verify(ctx, "another-account", "pw-123456", stored); ok || !errors.Is(err, ErrPasswordKeyUnavailable) {
		t.Fatalf("the ring-wide attempt under another account: ok %v, err %v; want ErrPasswordKeyUnavailable", ok, err)
	}
	// The named key is the current one but holds other material: the hash
	// opens under another ring key, and once armed is re-sealed even
	// though it names the current key.
	sameName := map[string][]byte{"k9": material["k1"]}
	for id, k := range testKeyRing(t, "k1") {
		sameName[id] = k
	}
	renamed := newArmedHasher(t, PasswordHasherOptions{Sealer: sealerOver(t, sameName, "k1")})
	if ok, rehash, err := renamed.Verify(ctx, "u", "pw-123456", stored); err != nil || !ok || !rehash {
		t.Fatalf("a hash naming the current key that another ring key opens, once armed = ok %v, rehash %v, err %v; want a match that asks to be re-sealed", ok, rehash, err)
	}
	resealed, err := ResealPasswordHash(h.sealer, "u", stored)
	if err != nil || !strings.HasPrefix(resealed, "$iterion-sealed$v=1$k2$") {
		t.Fatalf("ResealPasswordHash = %q (%v), want it sealed under k2", resealed, err)
	}
	if kid, ok := SealedPasswordHashKeyID(resealed); !ok || kid != "k2" {
		t.Fatalf("SealedPasswordHashKeyID = %q %v", kid, ok)
	}
	if ok, rehash, err := h.Verify(ctx, "u", "pw-123456", resealed); err != nil || !ok || rehash {
		t.Fatalf("the re-sealed hash = ok %v, rehash %v, err %v; want a current match", ok, rehash, err)
	}
}

func TestUnsealedPasswordHashesAcrossArming(t *testing.T) {
	ctx := context.Background()
	legacy, err := hashPHC("pw-123456", argonParams{memoryKiB: 256, time: 1, threads: 1})
	if err != nil {
		t.Fatal(err)
	}
	ring := testKeyRing(t, "k1", "k2")
	var logs bytes.Buffer
	unsealed := prometheus.NewCounter(prometheus.CounterOpts{Name: "test_unsealed_after_arming_total"})
	h := newTestHasher(t, PasswordHasherOptions{Sealer: sealerOver(t, ring, "k2"), UnsealedAfterArming: unsealed, Logger: iterlog.New(iterlog.LevelWarn, &logs)})
	underK1, err := newArmedHasher(t, PasswordHasherOptions{Sealer: sealerOver(t, ring, "k1")}).Hash(ctx, "u", "pw-123456")
	if err != nil {
		t.Fatal(err)
	}

	// Before arming: an unsealed hash under the configured cost is current,
	// a sealed one is never asked to be rewritten (the rewrite would be
	// unsealed), and nothing is logged or counted.
	logs.Reset() // the below-recommendation warning of the cheap test cost
	if h.SealingArmed() {
		t.Fatal("a hasher is armed before ArmSealing")
	}
	if ok, rehash, err := h.Verify(ctx, "u", "pw-123456", legacy); err != nil || !ok || rehash {
		t.Fatalf("unsealed before arming = ok %v, rehash %v, err %v; want a match needing nothing", ok, rehash, err)
	}
	if ok, rehash, err := h.Verify(ctx, "u", "pw-123456", underK1); err != nil || !ok || rehash {
		t.Fatalf("sealed under an old key before arming = ok %v, rehash %v, err %v; want a match needing nothing", ok, rehash, err)
	}
	if logs.Len() != 0 || counterValue(t, unsealed) != 0 {
		t.Fatalf("before arming: log %q, counter %v; want neither", logs.String(), counterValue(t, unsealed))
	}

	// After arming: the unsealed hash still verifies, asks to be sealed and
	// is counted (the warning is the sign-in's, where the seal is written);
	// the old-key hash asks to be re-sealed.
	if err := h.ArmSealing(); err != nil {
		t.Fatal(err)
	}
	ok, rehash, err := h.Verify(ctx, "user-42", "pw-123456", legacy)
	if err != nil || !ok || !rehash {
		t.Fatalf("unsealed after arming = ok %v, rehash %v, err %v; want a match that asks to be sealed", ok, rehash, err)
	}
	if logs.Len() != 0 {
		t.Fatalf("the verification logged %q: the warning belongs where the seal is written", logs.String())
	}
	if got := counterValue(t, unsealed); got != 1 {
		t.Fatalf("unsealed-after-arming counter = %v, want 1", got)
	}
	// Only a verified password is counted and logged: a wrong one is not
	// an unsealed hash the next sign-in seals.
	logs.Reset()
	if ok, _, err := h.Verify(ctx, "user-43", "a-wrong-password", legacy); ok || err != nil {
		t.Fatalf("a wrong password after arming: ok %v, err %v", ok, err)
	}
	if got := counterValue(t, unsealed); got != 1 || logs.Len() != 0 {
		t.Fatalf("a wrong password after arming: counter %v, log %q; want 1 and silence", got, logs.String())
	}
	if ok, rehash, err := h.Verify(ctx, "u", "pw-123456", underK1); err != nil || !ok || !rehash {
		t.Fatalf("sealed under an old key after arming = ok %v, rehash %v, err %v; want a match that asks to be re-sealed", ok, rehash, err)
	}
	if err := newTestHasher(t, PasswordHasherOptions{}).ArmSealing(); err == nil {
		t.Fatal("a hasher without a key ring was armed")
	}
}

// A stored hash asks to be rewritten for its cost only when the cost is
// below the configured one in the total order costBelow defines (memory ×
// passes, then lanes, memory, passes): two replicas configured differently
// agree on which hash to rewrite and never rewrite each other's back and
// forth, and lanes-only or crossed changes are rewritten once lower.
func TestPasswordHashAsksForRehashOnlyUnderALowerCost(t *testing.T) {
	ctx := context.Background()
	h := newTestHasher(t, PasswordHasherOptions{Config: PasswordHashConfig{MemoryKiB: 512, Time: 2, Threads: 2}})
	for _, tc := range []struct {
		p    argonParams
		want bool
	}{
		{argonParams{memoryKiB: 256, time: 2, threads: 2}, true},
		{argonParams{memoryKiB: 512, time: 1, threads: 2}, true},
		{argonParams{memoryKiB: 512, time: 2, threads: 2}, false},
		{argonParams{memoryKiB: 1024, time: 2, threads: 2}, false},
		{argonParams{memoryKiB: 512, time: 3, threads: 2}, false},
		// Lanes only: lower is rewritten, higher kept.
		{argonParams{memoryKiB: 512, time: 2, threads: 1}, true},
		{argonParams{memoryKiB: 512, time: 2, threads: 4}, false},
		// Crossed: memory × passes decides.
		{argonParams{memoryKiB: 256, time: 3, threads: 2}, true},
		{argonParams{memoryKiB: 2048, time: 1, threads: 2}, false},
		// Same memory × passes and lanes: memory, then passes, decide.
		{argonParams{memoryKiB: 256, time: 4, threads: 2}, true},
		{argonParams{memoryKiB: 1024, time: 1, threads: 2}, false},
	} {
		stored, err := hashPHC("pw-123456", tc.p)
		if err != nil {
			t.Fatal(err)
		}
		ok, rehash, err := h.Verify(ctx, "u", "pw-123456", stored)
		if err != nil || !ok || rehash != tc.want {
			t.Errorf("%+v under m=512,t=2,p=2: ok %v, rehash %v, err %v; want rehash %v", tc.p, ok, rehash, err, tc.want)
		}
	}
	// Antisymmetric: of two different costs, exactly one is below the other.
	costs := []argonParams{{512, 2, 2}, {1024, 1, 2}, {256, 4, 2}, {512, 2, 1}, {256, 3, 4}}
	for _, a := range costs {
		for _, b := range costs {
			if a != b && costBelow(a, b) == costBelow(b, a) {
				t.Errorf("costBelow(%+v, %+v) == costBelow(%+v, %+v): two replicas would disagree", a, b, b, a)
			}
		}
	}
}

// A hash whose key or salt length differs from what Hash writes is no
// lower cost: an imported stronger hash is kept as it is.
func TestAnImportedStrongerHashIsNotRewrittenDown(t *testing.T) {
	ctx := context.Background()
	h := newTestHasher(t, PasswordHasherOptions{Config: PasswordHashConfig{MemoryKiB: 256, Time: 1, Threads: 1}})
	strong := argonParams{memoryKiB: 512, time: 2, threads: 1}
	salt := []byte("an-imported-salt-of-32-bytes!!!!")
	stored := encodePHC(strong, salt, argonDerive("pw-123456", salt, strong, 64))
	ok, rehash, err := h.Verify(ctx, "u", "pw-123456", stored)
	if err != nil || !ok || rehash {
		t.Fatalf("an imported m=512,t=2 hash with a 64-byte key and 32-byte salt = ok %v, rehash %v, err %v; want a match kept as it is", ok, rehash, err)
	}
}

func TestStoredPasswordHashOutsideTheBoundsIsRefused(t *testing.T) {
	ctx := context.Background()
	h := newTestHasher(t, PasswordHasherOptions{Config: PasswordHashConfig{MemoryKiB: 256, Time: 1, Threads: 1, BudgetKiB: 65536}})
	salt, key := "c2FsdHNhbHRzYWx0c2FsdA", "a2V5a2V5a2V5a2V5a2V5a2V5a2V5a2V5a2V5a2V5a2U"
	for name, stored := range map[string]string{
		"memory above the budget": fmt.Sprintf("$argon2id$v=19$m=%d,t=1,p=1$%s$%s", 65537, salt, key),
		"memory far above":        fmt.Sprintf("$argon2id$v=19$m=%d,t=1,p=1$%s$%s", 4294967295, salt, key),
		"time above the bound":    fmt.Sprintf("$argon2id$v=19$m=256,t=%d,p=1$%s$%s", 65, salt, key),
		"time zero":               fmt.Sprintf("$argon2id$v=19$m=256,t=0,p=1$%s$%s", salt, key),
		"lanes zero":              fmt.Sprintf("$argon2id$v=19$m=256,t=1,p=0$%s$%s", salt, key),
		"lanes above a byte":      fmt.Sprintf("$argon2id$v=19$m=256,t=1,p=256$%s$%s", salt, key),
		"a parameter repeated":    fmt.Sprintf("$argon2id$v=19$m=256,m=256,t=1$%s$%s", salt, key),
		"an oversized key":        fmt.Sprintf("$argon2id$v=19$m=256,t=1,p=1$%s$%s", salt, strings.Repeat("A", 200)),
	} {
		if ok, _, err := h.Verify(ctx, "u", "pw", stored); ok || !errors.Is(err, ErrInvalidPasswordHash) {
			t.Errorf("%s: ok %v, err %v; want ErrInvalidPasswordHash", name, ok, err)
		}
	}
}

// A computation holds what Argon2 allocates, at least 8 KiB per lane: the
// budget is charged that, and a stored hash is bounded by it, however
// little memory it names.
func TestPasswordHashBudgetChargesTheEffectiveMemory(t *testing.T) {
	ctx := context.Background()
	if got := argonWeight(argonParams{memoryKiB: 8, time: 1, threads: 200}); got != 1600 {
		t.Fatalf("weight of m=8,p=200 = %d KiB, want 1600", got)
	}
	h := newTestHasher(t, PasswordHasherOptions{Config: PasswordHashConfig{MemoryKiB: 256, Time: 1, Threads: 1, BudgetKiB: 65536, Wait: 20 * time.Millisecond}})
	stored, err := hashPHC("pw-123456", argonParams{memoryKiB: 8, time: 1, threads: 200})
	if err != nil {
		t.Fatal(err)
	}
	// Leave 1599 KiB free: the stored hash's 8 KiB fit, its 1600 do not.
	if err := h.budget.Acquire(ctx, int64(h.budgetKiB-1599)); err != nil {
		t.Fatal(err)
	}
	defer h.budget.Release(int64(h.budgetKiB - 1599))
	if _, _, err := h.Verify(ctx, "u", "pw-123456", stored); !errors.Is(err, ErrPasswordHashingBusy) {
		t.Fatalf("a 200-lane hash with 1599 KiB free: %v, want it to wait for its 1600 KiB (busy)", err)
	}
}

// TestPasswordHashingBudgetRefusesWhenFull holds the whole budget, so every
// computation that needs it waits out the configured wait and answers busy:
// a hash, a verification and a refusal all go through the budget.
func TestPasswordHashingBudgetRefusesWhenFull(t *testing.T) {
	ctx := context.Background()
	h := newTestHasher(t, PasswordHasherOptions{Config: PasswordHashConfig{MemoryKiB: 256, Time: 1, Threads: 1, BudgetKiB: 65536, Wait: 20 * time.Millisecond}})
	stored, err := h.Hash(ctx, "u", "pw-123456")
	if err != nil {
		t.Fatal(err)
	}
	if err := h.budget.Acquire(ctx, int64(h.budgetKiB)); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Hash(ctx, "u", "pw-123456"); !errors.Is(err, ErrPasswordHashingBusy) {
		t.Errorf("Hash on a full budget: %v, want ErrPasswordHashingBusy", err)
	}
	if ok, _, err := h.Verify(ctx, "u", "pw-123456", stored); ok || !errors.Is(err, ErrPasswordHashingBusy) {
		t.Errorf("Verify on a full budget: ok %v, err %v; want ErrPasswordHashingBusy", ok, err)
	}
	if err := h.Refuse(ctx, "pw-123456"); !errors.Is(err, ErrPasswordHashingBusy) {
		t.Errorf("Refuse on a full budget: %v, want ErrPasswordHashingBusy", err)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if err := h.Refuse(cancelled, "pw-123456"); errors.Is(err, ErrPasswordHashingBusy) || !errors.Is(err, context.Canceled) {
		t.Errorf("Refuse under a cancelled context: %v, want the context's error, not busy", err)
	}
	h.budget.Release(int64(h.budgetKiB))
	if err := h.Refuse(ctx, "pw-123456"); err != nil {
		t.Errorf("Refuse once the budget is free: %v", err)
	}
	if ok, _, err := h.Verify(ctx, "u", "pw-123456", stored); !ok || err != nil {
		t.Errorf("Verify once the budget is free: ok %v, err %v", ok, err)
	}
}

func TestPasswordHashConfigResolve(t *testing.T) {
	got, err := PasswordHashConfig{}.resolveWith(productionArgonDefaults)
	if err != nil {
		t.Fatal(err)
	}
	want := PasswordHashConfig{MemoryKiB: 65536, Time: 3, Threads: 4, BudgetKiB: 4 * 65536, Wait: 3 * time.Second}
	if got != want {
		t.Fatalf("defaults = %+v, want %+v", got, want)
	}
	for name, c := range map[string]PasswordHashConfig{
		"memory above 4 GiB":         {MemoryKiB: MaxPasswordMemoryKiB + 1},
		"memory below 8 KiB a lane":  {MemoryKiB: 16, Threads: 4},
		"time above the bound":       {Time: 65},
		"budget below one hash":      {MemoryKiB: 131072, BudgetKiB: 131071},
		"budget below the legacy":    {MemoryKiB: 256, BudgetKiB: 65535},
		"wait below a millisecond":   {Wait: time.Millisecond - 1},
		"negative wait":              {Wait: -time.Second},
		"wait above the bound":       {Wait: MaxPasswordHashWait + time.Second},
		"budget beyond the weighted": {BudgetKiB: 1 << 63},
	} {
		if _, err := c.resolve(); err == nil {
			t.Errorf("%s: %+v accepted", name, c)
		}
	}
	if _, err := (PasswordHashConfig{BudgetKiB: 65535}).resolve(); err == nil || !strings.Contains(err.Error(), "65535") {
		t.Fatalf("a budget below the legacy cost: %v, want it refused naming the value", err)
	}
	// The default budget holds four hashes of the configured memory, or of
	// the legacy cost's 64 MiB when that is larger.
	if got, err := (PasswordHashConfig{MemoryKiB: 256}).resolve(); err != nil || got.BudgetKiB != 4*65536 {
		t.Fatalf("default budget under m=256: %+v (%v), want %d", got, err, 4*65536)
	}
	if got, err := (PasswordHashConfig{MemoryKiB: 131072}).resolve(); err != nil || got.BudgetKiB != 4*131072 {
		t.Fatalf("default budget under m=128 MiB: %+v (%v), want %d", got, err, 4*131072)
	}
	if _, err := (PasswordHashConfig{Wait: time.Millisecond}).resolve(); err != nil {
		t.Fatalf("a 1ms wait: %v", err)
	}
	var buf bytes.Buffer
	if _, err := NewPasswordHasher(PasswordHasherOptions{Config: PasswordHashConfig{MemoryKiB: 19456, Time: 2, Threads: 1}, Logger: iterlog.New(iterlog.LevelWarn, &buf)}); err != nil {
		t.Fatalf("a configuration below the recommendation must be accepted: %v", err)
	}
	if !strings.Contains(buf.String(), "RFC 9106") {
		t.Fatalf("no warning for a configuration below the recommendation: %q", buf.String())
	}
	buf.Reset()
	if _, err := NewPasswordHasher(PasswordHasherOptions{Config: PasswordHashConfig{MemoryKiB: DefaultPasswordMemoryKiB, Time: DefaultPasswordTime, Threads: DefaultPasswordThreads}, Logger: iterlog.New(iterlog.LevelWarn, &buf)}); err != nil || buf.Len() != 0 {
		t.Fatalf("the defaults: err %v, log %q; want silence", err, buf.String())
	}
}

func TestPasswordHasherRefusesAKeyIDTheFormatCannotCarry(t *testing.T) {
	s := sealerOver(t, testKeyRing(t, "a$b"), "a$b")
	if _, err := NewPasswordHasher(PasswordHasherOptions{Config: cheapHashConfig, Sealer: s}); err == nil {
		t.Fatal("a current key id containing '$' was accepted")
	}
}
