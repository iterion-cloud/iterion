package auth

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"golang.org/x/sync/semaphore"

	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/secrets"
)

// Argon2id defaults: RFC 9106's second recommended option (64 MiB, 3
// passes, 4 lanes), the one sized for a memory-constrained server.
const (
	DefaultPasswordMemoryKiB uint32 = 64 * 1024
	DefaultPasswordTime      uint32 = 3
	DefaultPasswordThreads   uint8  = 4
	// DefaultPasswordHashBudgetFactor sizes the default memory budget: this
	// many hashes of the configured memory, or of the legacy cost's when it
	// is larger, at once.
	DefaultPasswordHashBudgetFactor uint64 = 4
	// DefaultPasswordHashWait is how long a hash waits for the memory
	// budget before it answers ErrPasswordHashingBusy.
	DefaultPasswordHashWait = 3 * time.Second
)

// previousReleaseArgonParams is the cost every password hash was written
// with before the cost became configurable (m=64 MiB, t=2, p=1): the
// hashes still stored under it are verified at it, and every refusal
// spends it too (PasswordHasher.Refuse), so a refusal does not tell which
// cost an account's hash has, nor whether the account exists.
var previousReleaseArgonParams = argonParams{memoryKiB: 64 * 1024, time: 2, threads: 1}

// The costs a hasher takes when built: the configured cost's defaults and
// the legacy cost every refusal spends. A test binary may make both cheap
// (UseCheapPasswordHashingForTests); a production process never does.
var (
	defaultArgonParams = argonParams{memoryKiB: DefaultPasswordMemoryKiB, time: DefaultPasswordTime, threads: DefaultPasswordThreads}
	legacyArgonParams  = previousReleaseArgonParams
)

// UseCheapPasswordHashingForTests makes every password hasher built from
// now on, in this test binary, default to a cheap cost (m=1 MiB, t=2, p=1)
// and spend a cheap legacy cost (m=1 MiB, t=1, p=1) on each refusal,
// instead of 64 MiB computations: a suite that hashes passwords as a side
// effect runs at a fraction of the cost. Call it from TestMain, before any
// test runs; it is never undone. The tests of the costs themselves build
// their hashers with explicit parameters. Production code never calls it
// (internal/sweep/fortestcallers).
func UseCheapPasswordHashingForTests() {
	defaultArgonParams = argonParams{memoryKiB: 1024, time: 2, threads: 1}
	legacyArgonParams = argonParams{memoryKiB: 1024, time: 1, threads: 1}
}

// Bounds NewService holds a PasswordHashConfig to. Below the RFC 9106
// figures a configuration is accepted with a warning; outside these it is
// refused.
const (
	// MaxPasswordMemoryKiB bounds Argon2id memory at 4 GiB per hash.
	MaxPasswordMemoryKiB uint32 = 4 * 1024 * 1024
	// MaxPasswordTime bounds the passes; a stored hash is held to the same
	// bound at verification.
	MaxPasswordTime = maxStoredArgonTime
	// MinPasswordHashBudgetKiB is the smallest memory budget accepted: one
	// hash at the legacy cost. Below it every hash written before the cost
	// became configurable would be refused as asking for too much memory.
	MinPasswordHashBudgetKiB uint64 = 64 * 1024
	// MinPasswordHashWait is the shortest wait for the budget accepted: a
	// shorter one answers busy as soon as two hashes overlap.
	MinPasswordHashWait = time.Millisecond
	// MaxPasswordHashWait bounds the wait for the memory budget: a request
	// blocked longer than this is better answered "busy".
	MaxPasswordHashWait = 5 * time.Minute
)

// argonWeight is the memory, in KiB, one Argon2id computation under p
// holds: Argon2 allocates at least 8 KiB per lane, whatever m asks for.
func argonWeight(p argonParams) uint64 {
	return max(uint64(p.memoryKiB), 8*uint64(p.threads))
}

// Sealed stored format: $iterion-sealed$v=1$<key id>$<base64 RawStd of the
// sealer's output>. The plaintext is the PHC string, the additional data
// binds it to its account.
const (
	sealedPasswordPrefix  = "$iterion-sealed$"
	sealedPasswordVersion = "v=1"
	sealedPasswordAADBase = "iterion/password-hash/v1:"
)

// dummyBurnSalt is the salt of the dummy burn: the burn derives a key it
// never compares, so the salt only has to be the length a real one is.
var dummyBurnSalt = []byte("iterion-dummy-burn-salt!")[:argonSaltLen]

// Errors a PasswordHasher answers besides ErrInvalidPasswordHash. Each is
// wrapped with the context that produced it; errors.Is reaches the
// sentinel.
var (
	// ErrPasswordKeyUnavailable: a sealed stored hash names a key the ring
	// does not hold, or its seal does not open (another key's, another
	// account's, tampered). The account's password cannot be checked
	// until the key returns or the password is set again.
	ErrPasswordKeyUnavailable = errors.New("auth: password hash key unavailable")
	// ErrPasswordHashingBusy: the hashing memory budget was not available
	// within the configured wait. Transient: the caller may retry.
	ErrPasswordHashingBusy = errors.New("auth: password hashing is busy, retry shortly")
	// ErrPasswordSealRefused: sealing is armed and the seal gate is
	// closed — the key ring no longer matches the key pins
	// (pkg/secrets/keyagreement) — so no hash is sealed under it.
	ErrPasswordSealRefused = errors.New("auth: the secrets key ring does not match the key pins: no password hash is sealed under it")
)

// PasswordHashConfig tunes the Argon2id cost and the memory budget every
// hash, verification and refusal of one process shares. A zero field takes
// its default (DefaultPassword*; the budget defaults to four hashes of the
// configured memory, or of the legacy cost's 64 MiB when that is larger).
type PasswordHashConfig struct {
	MemoryKiB uint32
	Time      uint32
	Threads   uint8
	// BudgetKiB is the Argon2id memory the process computes with at once.
	// A stored hash asking for more than this is refused as malformed. At
	// least MinPasswordHashBudgetKiB.
	BudgetKiB uint64
	// Wait bounds how long a hash waits for the budget; at least
	// MinPasswordHashWait.
	Wait time.Duration
}

// resolve fills the defaults and refuses what no deployment means.
func (c PasswordHashConfig) resolve() (PasswordHashConfig, error) {
	return c.resolveWith(defaultArgonParams)
}

// resolveWith is resolve over the defaults d.
func (c PasswordHashConfig) resolveWith(d argonParams) (PasswordHashConfig, error) {
	if c.MemoryKiB == 0 {
		c.MemoryKiB = d.memoryKiB
	}
	if c.Time == 0 {
		c.Time = d.time
	}
	if c.Threads == 0 {
		c.Threads = d.threads
	}
	configured := argonParams{memoryKiB: c.MemoryKiB, time: c.Time, threads: c.Threads}
	if c.BudgetKiB == 0 {
		c.BudgetKiB = DefaultPasswordHashBudgetFactor * max(argonWeight(configured), MinPasswordHashBudgetKiB)
	}
	if c.Wait == 0 {
		c.Wait = DefaultPasswordHashWait
	}
	switch {
	case c.MemoryKiB > MaxPasswordMemoryKiB:
		return c, fmt.Errorf("auth: password hash memory %d KiB is above %d KiB (ITERION_PASSWORD_ARGON2_MEMORY_KIB)", c.MemoryKiB, MaxPasswordMemoryKiB)
	case c.MemoryKiB < 8*uint32(c.Threads):
		return c, fmt.Errorf("auth: password hash memory %d KiB is below 8 KiB per lane (%d lanes; ITERION_PASSWORD_ARGON2_MEMORY_KIB, ITERION_PASSWORD_ARGON2_THREADS)", c.MemoryKiB, c.Threads)
	case c.Time > MaxPasswordTime:
		return c, fmt.Errorf("auth: password hash time %d is above %d passes (ITERION_PASSWORD_ARGON2_TIME)", c.Time, MaxPasswordTime)
	case c.BudgetKiB < MinPasswordHashBudgetKiB:
		return c, fmt.Errorf("auth: password hash budget %d KiB is below %d KiB, one hash at the legacy cost: every password hash written before the cost became configurable would be refused (ITERION_PASSWORD_HASH_BUDGET_KIB)", c.BudgetKiB, MinPasswordHashBudgetKiB)
	case c.BudgetKiB < argonWeight(configured):
		return c, fmt.Errorf("auth: password hash budget %d KiB cannot hold one hash of %d KiB (ITERION_PASSWORD_HASH_BUDGET_KIB)", c.BudgetKiB, argonWeight(configured))
	case c.BudgetKiB > 1<<62:
		return c, fmt.Errorf("auth: password hash budget %d KiB is out of range (ITERION_PASSWORD_HASH_BUDGET_KIB)", c.BudgetKiB)
	case c.Wait < MinPasswordHashWait || c.Wait > MaxPasswordHashWait:
		return c, fmt.Errorf("auth: password hash wait %s is outside %s..%s (ITERION_PASSWORD_HASH_WAIT)", c.Wait, MinPasswordHashWait, MaxPasswordHashWait)
	}
	return c, nil
}

// belowRecommendation names how c falls below RFC 9106's second
// recommendation, empty when it does not. The lane count is not a floor:
// fewer lanes over the same memory and passes cost an attacker no less.
func (c PasswordHashConfig) belowRecommendation() string {
	var below []string
	if c.MemoryKiB < DefaultPasswordMemoryKiB {
		below = append(below, fmt.Sprintf("memory %d KiB < %d KiB", c.MemoryKiB, DefaultPasswordMemoryKiB))
	}
	if c.Time < DefaultPasswordTime {
		below = append(below, fmt.Sprintf("time %d < %d", c.Time, DefaultPasswordTime))
	}
	return strings.Join(below, ", ")
}

// PasswordHasherOptions builds a PasswordHasher.
type PasswordHasherOptions struct {
	Config PasswordHashConfig
	// Sealer opens every sealed hash read and, once sealing is armed
	// (ArmSealing), seals every hash written; nil reads and writes unsealed
	// PHC strings only (tests, auth-disabled local mode). A cloud server
	// passes the secrets key ring.
	Sealer secrets.KeyedSealer
	// UnsealedAfterArming counts the unsealed hashes verified once sealing
	// is armed; nil counts nothing.
	UnsealedAfterArming prometheus.Counter
	// Logger receives the below-recommendation warning and the unsealed
	// hashes verified once sealing is armed; nil logs nothing.
	Logger *iterlog.Logger
}

// PasswordHasher hashes and verifies account passwords: Argon2id under
// the configured cost, every computation inside one memory budget. It
// writes the bare PHC string until sealing is armed, then seals it under
// the secrets key ring, bound to its account (expand/contract: a release
// that reads sealed hashes is everywhere before any is written).
//
// Every refusal of a password does the same work: one computation at the
// configured cost and one at the legacy cost, the verification of the
// stored hash standing in for the one of its own cost (Verify, Refuse).
// An unknown, locked, disabled or password-less account, a stored hash
// that cannot be read and a wrong password are answered alike — after the
// same computations, through the same budget, busy under the same load.
type PasswordHasher struct {
	params              argonParams
	budget              *semaphore.Weighted
	budgetKiB           uint64
	wait                time.Duration
	sealer              secrets.KeyedSealer
	armed               atomic.Bool
	unsealedAfterArming prometheus.Counter
	logger              *iterlog.Logger
	// legacy is the cost every refusal spends besides the configured one.
	legacy argonParams
	// resealGate, when set, tells whether a sign-in may seal a hash again
	// at its own cost under the current key (SetResealGate).
	resealGate atomic.Pointer[func(context.Context) bool]
	// sealGate, when set, tells whether anything may be sealed under the
	// ring at all (SetSealGate).
	sealGate atomic.Pointer[func() bool]
	// onDerive, when set, observes every Argon2id computation's cost.
	onDerive func(argonParams)
}

// NewPasswordHasher validates opts and returns the hasher.
func NewPasswordHasher(opts PasswordHasherOptions) (*PasswordHasher, error) {
	cfg, err := opts.Config.resolve()
	if err != nil {
		return nil, err
	}
	if below := cfg.belowRecommendation(); below != "" && opts.Logger != nil {
		opts.Logger.Warn("auth: Argon2id password hashing is configured below RFC 9106's second recommendation (%s): each stored hash is cheaper to guess offline", below)
	}
	if opts.Sealer != nil {
		if err := checkSealedKeyID(opts.Sealer.CurrentKeyID()); err != nil {
			return nil, err
		}
	}
	return &PasswordHasher{
		params:              argonParams{memoryKiB: cfg.MemoryKiB, time: cfg.Time, threads: cfg.Threads},
		budget:              semaphore.NewWeighted(int64(cfg.BudgetKiB)),
		budgetKiB:           cfg.BudgetKiB,
		wait:                cfg.Wait,
		sealer:              opts.Sealer,
		unsealedAfterArming: opts.UnsealedAfterArming,
		logger:              opts.Logger,
		legacy:              legacyArgonParams,
	}, nil
}

// checkSealedKeyID refuses a key id the sealed format cannot carry.
func checkSealedKeyID(kid string) error {
	if kid == "" || strings.Contains(kid, "$") {
		return fmt.Errorf("auth: secrets key id %q cannot name a sealed password hash (empty or contains '$')", kid)
	}
	return nil
}

// ArmSealing makes every hash written from now on sealed, and an unsealed
// or old-key hash verified one to rewrite. It is one-way: nothing disarms
// it. The server arms once the password-hash-sealing migration has started
// applying: every pod then runs a release that reads sealed hashes. A
// hasher without a sealer cannot be armed.
func (h *PasswordHasher) ArmSealing() error {
	if h.sealer == nil {
		return errors.New("auth: arm password hash sealing: no secrets key ring")
	}
	h.armed.Store(true)
	return nil
}

// SealingArmed reports whether the hasher seals what it writes.
func (h *PasswordHasher) SealingArmed() bool { return h.armed.Load() }

// derive runs one Argon2id computation under p inside the budget.
func (h *PasswordHasher) derive(ctx context.Context, pw string, salt []byte, p argonParams, keyLen uint32) ([]byte, error) {
	release, err := h.acquire(ctx, argonWeight(p))
	if err != nil {
		return nil, err
	}
	defer release()
	if h.onDerive != nil {
		h.onDerive(p)
	}
	return argonDerive(pw, salt, p, keyLen), nil
}

// Hash derives pw under the configured cost and returns the value to
// store for account userID: sealed under the current key once sealing is
// armed, the bare PHC string before.
func (h *PasswordHasher) Hash(ctx context.Context, userID, pw string) (string, error) {
	armed := h.armed.Load()
	if armed && userID == "" {
		return "", errors.New("auth: hash a password: a sealed hash needs its account id")
	}
	encoded, err := h.hashPHC(ctx, pw)
	if err != nil {
		return "", err
	}
	if !armed {
		return encoded, nil
	}
	if !h.sealAllowed() {
		return "", ErrPasswordSealRefused
	}
	return SealPasswordHash(h.sealer, userID, encoded)
}

// sealAllowed answers the seal gate; true without one.
func (h *PasswordHasher) sealAllowed() bool {
	gate := h.sealGate.Load()
	return gate == nil || (*gate)()
}

// SetSealGate makes the hasher seal only while gate answers true: a server
// answers whether its ring matches the key pins (keyagreement.CheckPins).
// Closed, a new password of an armed hasher is refused
// (ErrPasswordSealRefused) and a sign-in seals nothing.
func (h *PasswordHasher) SetSealGate(gate func() bool) {
	h.sealGate.Store(&gate)
}

// hashPHC derives pw under the configured cost, inside the budget, and
// encodes the bare PHC string.
func (h *PasswordHasher) hashPHC(ctx context.Context, pw string) (string, error) {
	salt, err := newArgonSalt()
	if err != nil {
		return "", err
	}
	key, err := h.derive(ctx, pw, salt, h.params, argonKeyLen)
	if err != nil {
		return "", err
	}
	return encodePHC(h.params, salt, key), nil
}

// costBelow reports whether cost a is strictly below cost b in one total
// order: memory × passes, then lanes, then memory, then passes. Any two
// different costs are ordered, so two replicas configured differently agree
// on which of their hashes to rewrite — the lower one, once — and never
// rewrite each other's back and forth; a lanes-only or crossed change is
// rewritten like any other once it is lower. The key and salt lengths are
// no cost: a stronger hash imported with other lengths is kept.
func costBelow(a, b argonParams) bool {
	wa, wb := uint64(a.memoryKiB)*uint64(a.time), uint64(b.memoryKiB)*uint64(b.time)
	switch {
	case wa != wb:
		return wa < wb
	case a.threads != b.threads:
		return a.threads < b.threads
	case a.memoryKiB != b.memoryKiB:
		return a.memoryKiB < b.memoryKiB
	}
	return a.time < b.time
}

// errPasswordMismatch marks a verification whose comparison already
// failed when the work that follows it (the complement of the refusal's
// work) could not be done: the caller counts the failed proof, then
// answers the transient error like any other.
var errPasswordMismatch = errors.New("auth: password proof failed")

// verdict is what a verification found.
type verdict struct {
	ok bool
	// lower: the stored hash is under a cost below the configured one
	// (costBelow): rewrite it at the configured cost.
	lower bool
	// reseal: once sealing is armed, the stored hash is unsealed, names a
	// key that is not current, or opened only under another ring key: seal
	// its own PHC string under the current key, at its own cost.
	reseal bool
	// unsealedArmed: an unsealed hash verified while sealing is armed.
	unsealedArmed bool
	// phc is the verified PHC string.
	phc string
	// params is the verified hash's cost.
	params argonParams
	// sealed: the stored hash is sealed; openedBy is the ring key that
	// opened it (empty when unknown).
	sealed   bool
	openedBy string
}

// burnComplement spends, after a verification whose verdict is v, the
// computation a refusal spends besides it (Verify's complement): a right
// password refused after its verification (a lock landed meanwhile) costs
// what a refusal costs.
func (h *PasswordHasher) burnComplement(ctx context.Context, pw string, v verdict) error {
	complement := h.legacy
	if v.params == h.legacy {
		complement = h.params
	}
	_, err := h.derive(ctx, pw, dummyBurnSalt, complement, argonKeyLen)
	return err
}

// rewrite returns the value a verified login stores in place of a hash v
// says is behind, under one rule:
//
//   - a sealed hash is never replaced by an unsealed one: an unarmed
//     hasher leaves it as it is;
//   - a write under the current key happens only while the reseal gate is
//     open (the live servers agree on that key). With the gate closed, a
//     cost rehash of a sealed hash is sealed under the key that opened the
//     stored hash — skipped when that key is unknown — and a seal-only
//     rewrite (v.reseal) is skipped;
//   - an unsealed hash is rehashed sealed under the current key once armed
//     with the gate open, unsealed otherwise.
//
// "" when nothing is to be written.
func (h *PasswordHasher) rewrite(ctx context.Context, userID, pw string, v verdict) (string, error) {
	if !v.lower && !v.reseal {
		return "", nil
	}
	armed := h.armed.Load()
	sealOK := h.sealAllowed()
	switch {
	case v.lower:
		// A sealed hash is never rewritten unsealed: an unarmed hasher,
		// which writes unsealed, leaves it at whatever cost it has, and so
		// does one whose seal gate is closed.
		if v.sealed && (!armed || !sealOK) {
			return "", nil
		}
		encoded, err := h.hashPHC(ctx, pw)
		if err != nil {
			return "", err
		}
		// The reseal gate is asked at the write, after the rehash's budget
		// wait and computation, right before the key is chosen: a server
		// answers it from a fresh read of the live servers' agreement.
		gateOpen := h.resealGateOpen(ctx)
		if v.sealed && !gateOpen && v.openedBy == "" {
			return "", nil
		}
		switch {
		case v.sealed && !gateOpen:
			return sealPasswordHashUnder(h.sealer, v.openedBy, userID, encoded)
		case armed && gateOpen && sealOK:
			return SealPasswordHash(h.sealer, userID, encoded)
		}
		return encoded, nil
	case v.reseal:
		if !sealOK || !h.resealGateOpen(ctx) {
			return "", nil
		}
		return SealPasswordHash(h.sealer, userID, v.phc)
	}
	return "", nil
}

// ResealStored returns stored sealed again at its own cost under the
// current key when it is behind on its seal only — unsealed while sealing
// is armed, naming a key that is not current, or opened only under another
// ring key — and "" when nothing is to be written: the hasher not armed,
// its seal gate or reseal gate closed (the rewrite rule), or the hash
// current. It needs no password: the stored PHC string is sealed as it is.
// A stored value no ring key opens, or that does not parse, is an error.
func (h *PasswordHasher) ResealStored(ctx context.Context, userID, stored string) (string, error) {
	if !h.armed.Load() || !h.sealAllowed() || !h.resealGateOpen(ctx) {
		return "", nil
	}
	encoded, sealed, err := h.open(userID, stored)
	if err != nil {
		return "", err
	}
	if _, err := parsePHC(encoded); err != nil {
		return "", err
	}
	if sealed.sealed && !sealed.fallback && sealed.kid == h.sealer.CurrentKeyID() {
		return "", nil
	}
	return SealPasswordHash(h.sealer, userID, encoded)
}

// resealGateOpen answers the reseal gate, asked on the request's context;
// true without one.
func (h *PasswordHasher) resealGateOpen(ctx context.Context) bool {
	gate := h.resealGate.Load()
	return gate == nil || (*gate)(ctx)
}

// SetResealGate makes a sign-in seal a behind hash again at its own cost
// only while gate answers true: a server answers whether the live servers
// agree on its current key (pkg/secrets/keyagreement), so it never
// re-seals under a key another server holds differently. Without a gate,
// a hash is re-sealed whenever it is behind.
func (h *PasswordHasher) SetResealGate(gate func(context.Context) bool) {
	h.resealGate.Store(&gate)
}

// Verify reports whether pw is the password stored for account userID.
//
// A wrong password is answered after the work of every refusal (Refuse):
// the verification counts as the computation of the stored hash's cost —
// the legacy one, or else the configured one — and the other one is spent
// after it. When that second computation cannot be done (the budget busy,
// the context ended), the error wraps errPasswordMismatch too: the proof
// failed, and the caller counts it before answering the transient error.
//
// needsRehash is true when the stored value is behind what Hash writes
// today: under a lower cost (costBelow), or — once sealing
// is armed — unsealed, under a key that is not current, or opened only by
// another ring key. Before arming a sealed hash is never asked to be
// rewritten, since the rewrite would be unsealed.
//
// Any other error is either structural — ErrInvalidPasswordHash,
// ErrPasswordKeyUnavailable — or transient: ErrPasswordHashingBusy, the
// context's error. A structural error did no computation: the caller owes
// the refusal's work (Refuse).
func (h *PasswordHasher) Verify(ctx context.Context, userID, pw, stored string) (ok, needsRehash bool, err error) {
	v, err := h.verify(ctx, userID, pw, stored, nil)
	return v.ok, v.lower || v.reseal, err
}

// verify is Verify with the verdict; onMismatch, when set, runs as soon as
// the comparison failed — before the rest of the refusal's work, which may
// meet a busy budget or an ended context — so the caller counts the failed
// proof whatever comes after.
func (h *PasswordHasher) verify(ctx context.Context, userID, pw, stored string, onMismatch func()) (verdict, error) {
	encoded, sealed, err := h.open(userID, stored)
	if err != nil {
		return verdict{}, err
	}
	p, err := parsePHC(encoded)
	if err != nil {
		return verdict{}, err
	}
	if w := argonWeight(p.params); w > h.budgetKiB {
		return verdict{}, fmt.Errorf("%w: stored hash asks for %d KiB, above the %d KiB hashing budget", ErrInvalidPasswordHash, w, h.budgetKiB)
	}
	if p.params.time > maxStoredArgonTime {
		return verdict{}, fmt.Errorf("%w: stored hash asks for %d passes, above %d", ErrInvalidPasswordHash, p.params.time, maxStoredArgonTime)
	}
	derived, err := h.derive(ctx, pw, p.salt, p.params, uint32(len(p.key)))
	if err != nil {
		return verdict{}, err
	}
	if !p.matches(derived) {
		if onMismatch != nil {
			onMismatch()
		}
		complement := h.legacy
		if p.params == h.legacy {
			complement = h.params
		}
		if _, err := h.derive(ctx, pw, dummyBurnSalt, complement, argonKeyLen); err != nil {
			return verdict{}, fmt.Errorf("%w: %w", errPasswordMismatch, err)
		}
		return verdict{}, nil
	}
	armed := h.armed.Load()
	v := verdict{
		ok: true, phc: encoded, params: p.params,
		lower:    costBelow(p.params, h.params),
		sealed:   sealed.sealed,
		openedBy: sealed.openedBy,
	}
	if armed {
		v.reseal = !sealed.sealed || sealed.fallback || sealed.kid != h.sealer.CurrentKeyID()
		v.unsealedArmed = !sealed.sealed
	}
	if v.unsealedArmed && h.unsealedAfterArming != nil {
		h.unsealedAfterArming.Inc()
	}
	return v, nil
}

// Refuse spends the work of a password refusal — one computation at the
// configured cost and one at the legacy cost, through the budget — on keys
// it never compares: the answer to an attempt on an account that does not
// exist, that may not sign in, or whose stored hash cannot be checked,
// takes what a wrong password takes, and is busy when it would be busy.
func (h *PasswordHasher) Refuse(ctx context.Context, pw string) error {
	for _, p := range []argonParams{h.params, h.legacy} {
		if _, err := h.derive(ctx, pw, dummyBurnSalt, p, argonKeyLen); err != nil {
			return err
		}
	}
	return nil
}

// sealedState describes how a stored value was opened.
type sealedState struct {
	sealed bool
	// kid is the key id the sealed value names.
	kid string
	// openedBy is the id of the ring key that opened it; empty when the
	// sealer names no keys and only its ring-wide open succeeded.
	openedBy string
	// fallback is true when the named key did not open it and another ring
	// key did.
	fallback bool
}

// open returns the PHC string a stored value carries and how it was
// sealed.
func (h *PasswordHasher) open(userID, stored string) (string, sealedState, error) {
	switch {
	case strings.HasPrefix(stored, sealedPasswordPrefix):
		if h.sealer == nil {
			return "", sealedState{}, fmt.Errorf("%w: the hash of account %s is sealed and no secrets key ring is configured", ErrPasswordKeyUnavailable, userID)
		}
		o, err := OpenSealedPasswordHash(h.sealer, userID, stored)
		if err != nil {
			return "", sealedState{}, err
		}
		return o.PHC, sealedState{sealed: true, kid: o.Named, openedBy: o.OpenedBy, fallback: o.OpenedBy != o.Named}, nil
	case strings.HasPrefix(stored, unsealedPHCPrefix):
		return stored, sealedState{}, nil
	}
	return "", sealedState{}, fmt.Errorf("%w: account %s holds no hash this server writes", ErrInvalidPasswordHash, userID)
}

// acquire takes kib of the memory budget, waiting at most the configured
// wait and never past ctx.
func (h *PasswordHasher) acquire(ctx context.Context, kib uint64) (func(), error) {
	wctx, cancel := context.WithTimeout(ctx, h.wait)
	defer cancel()
	if err := h.budget.Acquire(wctx, int64(kib)); err != nil {
		if cerr := ctx.Err(); cerr != nil {
			return nil, fmt.Errorf("auth: wait for the password hashing budget: %w", cerr)
		}
		return nil, fmt.Errorf("%w: %d KiB not free within %s (budget %d KiB)", ErrPasswordHashingBusy, kib, h.wait, h.budgetKiB)
	}
	return func() { h.budget.Release(int64(kib)) }, nil
}

// IsUnsealedPasswordHash reports whether stored is a bare Argon2id PHC
// string, the format the password-hash-sealing migration seals.
func IsUnsealedPasswordHash(stored string) bool {
	return strings.HasPrefix(stored, unsealedPHCPrefix)
}

// SealPasswordHash seals the PHC string encoded for account userID under
// the sealer's current key, in the stored format
// $iterion-sealed$v=1$<key id>$<sealed>. The account id is the additional
// data: the value opens for that account only.
func SealPasswordHash(sealer secrets.KeyedSealer, userID, encoded string) (string, error) {
	return sealPasswordHashUnder(sealer, sealer.CurrentKeyID(), userID, encoded)
}

// sealPasswordHashUnder is SealPasswordHash under the ring key kid.
func sealPasswordHashUnder(sealer secrets.KeyedSealer, kid, userID, encoded string) (string, error) {
	if userID == "" {
		return "", errors.New("auth: seal a password hash: empty account id")
	}
	if err := checkSealedKeyID(kid); err != nil {
		return "", err
	}
	blob, err := sealer.SealWith(kid, []byte(encoded), sealedPasswordAAD(userID))
	if err != nil {
		return "", fmt.Errorf("auth: seal the password hash of account %s under key %s: %w", userID, kid, err)
	}
	return sealedPasswordPrefix + sealedPasswordVersion + "$" + kid + "$" + base64.RawStdEncoding.EncodeToString(blob), nil
}

// SealedPasswordHashKeyID returns the key id a sealed stored hash names;
// ok is false for any other value.
func SealedPasswordHashKeyID(stored string) (kid string, ok bool) {
	kid, _, err := splitSealedPasswordHash(stored)
	return kid, err == nil
}

// ResealPasswordHash opens a sealed stored hash of account userID under
// any key of the ring and seals it again under the current key. It is the
// re-seal an old key's retirement waits for.
func ResealPasswordHash(sealer secrets.KeyedSealer, userID, stored string) (string, error) {
	_, encoded, _, err := openSealedPasswordHash(sealer, userID, stored)
	if err != nil {
		return "", err
	}
	return SealPasswordHash(sealer, userID, encoded)
}

// SealedPasswordHash is a sealed stored hash, opened.
type SealedPasswordHash struct {
	// Named is the key id the stored value names.
	Named string
	// OpenedBy is the id of the ring key that opened it: Named, or
	// another one holding the key it was sealed under; empty when the
	// sealer names no keys and only its ring-wide open succeeded.
	OpenedBy string
	// PHC is the Argon2id PHC string inside.
	PHC string
}

// OpenSealedPasswordHash opens a sealed stored hash of account userID: the
// named key first, then every other ring key, each attempt authenticated
// under the account's additional data. A value no ring key opens is
// ErrPasswordKeyUnavailable.
func OpenSealedPasswordHash(sealer secrets.KeyedSealer, userID, stored string) (SealedPasswordHash, error) {
	named, blob, err := splitSealedPasswordHash(stored)
	if err != nil {
		return SealedPasswordHash{}, fmt.Errorf("account %s: %w", userID, err)
	}
	aad := sealedPasswordAAD(userID)
	pt, namedErr := sealer.OpenWith(named, blob, aad)
	if namedErr == nil {
		return SealedPasswordHash{Named: named, OpenedBy: named, PHC: string(pt)}, nil
	}
	if ring, ok := sealer.(interface{ KeyIDs() []string }); ok {
		for _, id := range ring.KeyIDs() {
			if id == named {
				continue
			}
			if pt, err := sealer.OpenWith(id, blob, aad); err == nil {
				return SealedPasswordHash{Named: named, OpenedBy: id, PHC: string(pt)}, nil
			}
		}
		return SealedPasswordHash{}, fmt.Errorf("%w: account %s, key %s: %v; no other ring key opens it", ErrPasswordKeyUnavailable, userID, named, namedErr)
	}
	pt, err = sealer.Open(blob, aad)
	if err != nil {
		return SealedPasswordHash{}, fmt.Errorf("%w: account %s, key %s: %v; no other ring key opens it: %v", ErrPasswordKeyUnavailable, userID, named, namedErr, err)
	}
	return SealedPasswordHash{Named: named, PHC: string(pt)}, nil
}

// splitSealedPasswordHash parses $iterion-sealed$v=1$<kid>$<base64>.
func splitSealedPasswordHash(stored string) (kid string, blob []byte, err error) {
	rest, ok := strings.CutPrefix(stored, sealedPasswordPrefix)
	if !ok {
		return "", nil, fmt.Errorf("%w: not a sealed hash", ErrInvalidPasswordHash)
	}
	version, rest, ok := strings.Cut(rest, "$")
	if !ok || version != sealedPasswordVersion {
		return "", nil, fmt.Errorf("%w: unsupported sealed hash version", ErrInvalidPasswordHash)
	}
	kid, b64, ok := strings.Cut(rest, "$")
	if !ok || kid == "" || b64 == "" || strings.Contains(b64, "$") {
		return "", nil, fmt.Errorf("%w: malformed sealed hash", ErrInvalidPasswordHash)
	}
	if blob, err = base64.RawStdEncoding.DecodeString(b64); err != nil {
		return "", nil, fmt.Errorf("%w: sealed hash: %v", ErrInvalidPasswordHash, err)
	}
	return kid, blob, nil
}

// openSealedPasswordHash opens a sealed stored value of account userID
// (OpenSealedPasswordHash) and returns the key id it names, the PHC string
// inside, and whether a key other than the named one opened it.
func openSealedPasswordHash(sealer secrets.KeyedSealer, userID, stored string) (kid, encoded string, fallback bool, err error) {
	o, err := OpenSealedPasswordHash(sealer, userID, stored)
	if err != nil {
		return "", "", false, err
	}
	return o.Named, o.PHC, o.OpenedBy != o.Named, nil
}

func sealedPasswordAAD(userID string) []byte {
	return []byte(sealedPasswordAADBase + userID)
}
