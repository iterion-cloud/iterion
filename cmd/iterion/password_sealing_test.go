package main

import (
	"context"
	"crypto/rand"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	dto "github.com/prometheus/client_model/go"

	iterauth "github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/passwordseal"
	"github.com/iterion-cloud/iterion/pkg/cloud/metrics"
	iterconfig "github.com/iterion-cloud/iterion/pkg/config"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/migrate"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/secrets/keyagreement"
)

// The cloud auth stack holds the secrets key ring: without one it refuses
// to build. The service it builds writes unsealed hashes until sealing is
// armed, sealed hashes under the configured cost after, and counts the
// unsealed hashes it reads once armed on the counter it was given.
func TestCloudAuthStackSealsPasswordHashesOnceArmed(t *testing.T) {
	ctx := context.Background()
	var cfg iterconfig.Config
	cfg.Auth.RefreshTTL = time.Hour
	cfg.Auth.PasswordHash = iterconfig.PasswordHashConfig{MemoryKiB: 256, Time: 1, Threads: 1}
	a := &authStack{signer: testJWTSigner(t)}

	if _, err := cloudAuthConfig(cfg, a, &cloudStores{}, nil, nil, nil, iterlog.Nop()); err == nil || !strings.Contains(err.Error(), "ITERION_SECRETS_KEY") {
		t.Fatalf("a cloud auth stack without a key ring: err = %v, want it refused", err)
	}

	unsealed := metrics.New().PasswordHashUnsealedAfterArming
	authCfg, err := cloudAuthConfig(cfg, a, &cloudStores{}, nil, testKeyRing(t, "k1"), unsealed, iterlog.Nop())
	if err != nil {
		t.Fatalf("cloudAuthConfig: %v", err)
	}
	svc, err := iterauth.NewService(authCfg)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	before, err := svc.HashPassword(ctx, "u1", "a-password-1")
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	if !strings.HasPrefix(before, "$argon2id$v=19$m=256,t=1,p=1$") {
		t.Fatalf("before arming the cloud service stores %q, want a bare PHC string", before)
	}
	if err := svc.ArmPasswordSealing(); err != nil {
		t.Fatal(err)
	}
	after, err := svc.HashPassword(ctx, "u1", "a-password-1")
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	if !strings.HasPrefix(after, "$iterion-sealed$v=1$k1$") {
		t.Fatalf("once armed the cloud service stores %q, want a hash sealed under the ring's current key", after)
	}
	if _, _, err := svc.VerifyPassword(ctx, "u1", "a-password-1", before); err != nil {
		t.Fatal(err)
	}
	var m dto.Metric
	if err := unsealed.Write(&m); err != nil || m.GetCounter().GetValue() != 1 {
		t.Fatalf("iterion_password_hash_unsealed_after_arming_total = %v (%v), want 1", m.GetCounter().GetValue(), err)
	}
}

// armRecorder is the service armed by the ledger poll.
type armRecorder struct{ armed atomic.Int32 }

func (a *armRecorder) ArmPasswordSealing() error {
	a.armed.Add(1)
	return nil
}

// flakyLedger is a ledger whose reads fail while broken is set.
type flakyLedger struct {
	*migrate.FSLedger
	broken atomic.Bool
	reads  atomic.Int64
}

func (l *flakyLedger) CommittedEntry(ctx context.Context, id string) (migrate.Entry, bool, error) {
	l.reads.Add(1)
	if l.broken.Load() {
		return migrate.Entry{}, false, errors.New("ledger unreachable")
	}
	return l.FSLedger.CommittedEntry(ctx, id)
}

func (l *flakyLedger) Entry(ctx context.Context, id string) (migrate.Entry, bool, error) {
	if l.broken.Load() {
		return migrate.Entry{}, false, errors.New("ledger unreachable")
	}
	return l.FSLedger.Entry(ctx, id)
}

func recordApplied(t *testing.T, l migrate.Ledger) {
	t.Helper()
	census := &migrate.CensusRecord{Fingerprint: "fp"}
	if _, err := l.Swap(context.Background(), migrate.Entry{}, migrate.Entry{
		StepID: passwordseal.StepID, State: migrate.StateApplied, Census: census,
		Apply: &migrate.ApplyRecord{Fingerprint: "fp", Capabilities: []string{passwordseal.Capability}},
	}); err != nil {
		t.Fatal(err)
	}
}

// The ledger poll arms sealing at the first tick that reads the step
// applied, and only then: a tick that reads nothing applied, or that
// cannot read the ledger (logged at error), leaves it unarmed and the poll
// goes on. Each tick is a send on an unbuffered channel: a send returns
// only once the previous tick's read is done.
func TestWatchPasswordSealingArmsOnceTheStepIsApplied(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ledger := &flakyLedger{FSLedger: migrate.NewFSLedger(t.TempDir())}
	armer := &armRecorder{}
	var logs lockedBuffer
	ticks := make(chan time.Time)
	done := make(chan struct{})
	go func() {
		defer close(done)
		watchPasswordSealing(ctx, ledger, armer, ticks, iterlog.New(iterlog.LevelError, &logs), nil, newSealingArming(time.Hour))
	}()

	// tick hands the poll one tick; a poll that returned instead of waiting
	// for it armed (or gave up) on the tick before.
	tick := func(what string) {
		t.Helper()
		select {
		case ticks <- time.Time{}:
		case <-done:
			t.Fatalf("the poll returned before %s, armed %d times: it stopped polling", what, armer.armed.Load())
		}
	}
	tick("the first tick") // nothing recorded
	ledger.broken.Store(true)
	tick("the first failed read")  // the read fails
	tick("the second failed read") // the read fails again; the previous one is done
	if armer.armed.Load() != 0 {
		t.Fatal("the poll armed sealing without reading the step applied")
	}
	if !strings.Contains(logs.String(), "ledger unreachable") {
		t.Fatalf("error log %q, want the failed read", logs.String())
	}
	ledger.broken.Store(false)
	recordApplied(t, ledger.FSLedger)
	tick("the step applied") // reads the step applied, arms
	// A send returns once the poll took the tick, before its read: the
	// count is awaited, never sampled.
	readsReach := func(want int64, what string) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for ledger.reads.Load() < want {
			if time.Now().After(deadline) {
				t.Fatalf("%d ledger reads after %s, want %d: an armed server keeps reading", ledger.reads.Load(), what, want)
			}
			time.Sleep(time.Millisecond)
		}
	}
	// Four ticks so far, one majority read each.
	readsReach(4, "the arming tick")
	// Armed, the poll keeps reading the ledger, one read per tick, and
	// arms nothing again.
	tick("a tick after the arming")
	tick("another tick after the arming")
	readsReach(6, "two ticks after the arming")
	if n := armer.armed.Load(); n != 1 {
		t.Fatalf("armed %d times, want once", n)
	}
	cancel()
	<-done
}

// The poll stops with the server: an ended context returns it unarmed.
func TestWatchPasswordSealingStopsWithTheServer(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	armer := &armRecorder{}
	done := make(chan struct{})
	go func() {
		defer close(done)
		watchPasswordSealing(ctx, migrate.NewFSLedger(t.TempDir()), armer, make(chan time.Time), iterlog.Nop(), nil, newSealingArming(time.Hour))
	}()
	cancel()
	<-done
	if armer.armed.Load() != 0 {
		t.Fatal("the stopped poll armed sealing")
	}
}

// A boot that reads the step applied arms before it returns; one that does
// not leaves sealing unarmed for the poll and says so once at warn; one
// that cannot read the ledger logs it at error and boots unarmed; a
// non-positive interval is refused.
func TestStartPasswordSealingArming(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	notYet := &armRecorder{}
	var warned lockedBuffer
	if _, err := startPasswordSealingArming(ctx, migrate.NewFSLedger(t.TempDir()), notYet, time.Hour, iterlog.New(iterlog.LevelWarn, &warned), nil); err != nil || notYet.armed.Load() != 0 {
		t.Fatalf("boot on a ledger without the step: err %v, armed %d; want unarmed", err, notYet.armed.Load())
	}
	if got := warned.String(); strings.Count(got, "not armed") != 1 {
		t.Fatalf("boot unarmed logged %q, want one warning", got)
	}
	unreadable := &flakyLedger{FSLedger: migrate.NewFSLedger(t.TempDir())}
	unreadable.broken.Store(true)
	var failed lockedBuffer
	broken := &armRecorder{}
	if _, err := startPasswordSealingArming(ctx, unreadable, broken, time.Hour, iterlog.New(iterlog.LevelError, &failed), nil); err != nil || broken.armed.Load() != 0 {
		t.Fatalf("boot on an unreadable ledger: err %v, armed %d; want a boot, unarmed", err, broken.armed.Load())
	}
	if !strings.Contains(failed.String(), "ledger unreachable") {
		t.Fatalf("boot on an unreadable ledger logged %q at error, want the failed read", failed.String())
	}
	applied := migrate.NewFSLedger(t.TempDir())
	recordApplied(t, applied)
	armer := &armRecorder{}
	if _, err := startPasswordSealingArming(ctx, applied, armer, time.Hour, iterlog.Nop(), nil); err != nil || armer.armed.Load() != 1 {
		t.Fatalf("boot on a ledger with the step applied: err %v, armed %d; want armed once", err, armer.armed.Load())
	}
	if _, err := startPasswordSealingArming(ctx, applied, &armRecorder{}, 0, iterlog.Nop(), nil); err == nil {
		t.Fatal("a zero arm poll was accepted")
	}
}

// Sealing is armed once the ledger records an apply of the step — the fact
// the boot floor contracts on: running, finished, or followed by a census
// (which must not disarm). Without an apply record the writes stay
// unsealed.
func TestPasswordSealingStartedReadsTheLedger(t *testing.T) {
	ctx := context.Background()
	census := &migrate.CensusRecord{Fingerprint: "fp"}
	apply := &migrate.ApplyRecord{Fingerprint: "fp", Capabilities: []string{passwordseal.Capability}}
	for _, tc := range []struct {
		name  string
		entry *migrate.Entry
		want  bool
	}{
		{"no entry", nil, false},
		{"censused", &migrate.Entry{StepID: passwordseal.StepID, State: migrate.StateCensused, Census: census}, false},
		{"applying", &migrate.Entry{StepID: passwordseal.StepID, State: migrate.StateApplying, Census: census, Apply: apply}, true},
		{"censused after an apply", &migrate.Entry{StepID: passwordseal.StepID, State: migrate.StateCensused, Census: census, Apply: apply}, true},
		{"applied", &migrate.Entry{StepID: passwordseal.StepID, State: migrate.StateApplied, Census: census, Apply: apply}, true},
		{"another step applied", &migrate.Entry{StepID: "another-step", State: migrate.StateApplied, Census: census, Apply: apply}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := migrate.NewFSLedger(t.TempDir())
			if tc.entry != nil {
				if _, err := l.Swap(ctx, migrate.Entry{}, *tc.entry); err != nil {
					t.Fatal(err)
				}
			}
			got, err := passwordSealingStarted(ctx, l, func(string, ...any) {})
			if err != nil || got != tc.want {
				t.Fatalf("passwordSealingStarted = %v (err %v), want %v", got, err, tc.want)
			}
		})
	}
}

// A server whose ring holds another key under an id a live server holds
// does not arm, though the step has an apply recorded: it says so at error
// and arms at a later poll once the rings agree.
func TestARingThatDivergesDoesNotArm(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	applied := migrate.NewFSLedger(t.TempDir())
	recordApplied(t, applied)
	var diverges atomic.Bool
	diverges.Store(true)
	check := func(context.Context) error {
		if diverges.Load() {
			return errors.New("pod-b holds another key under \"k2\"")
		}
		return nil
	}
	var logs lockedBuffer
	armer := &armRecorder{}
	if _, err := startPasswordSealingArming(ctx, applied, armer, time.Hour, iterlog.New(iterlog.LevelError, &logs), check); err != nil || armer.armed.Load() != 0 {
		t.Fatalf("boot on a divergent ring: err %v, armed %d; want a boot, unarmed", err, armer.armed.Load())
	}
	if !strings.Contains(logs.String(), "pod-b holds another key") {
		t.Fatalf("error log %q, want the divergence", logs.String())
	}
	ticks := make(chan time.Time)
	done := make(chan struct{})
	go func() {
		defer close(done)
		watchPasswordSealing(ctx, applied, armer, ticks, iterlog.Nop(), check, newSealingArming(time.Hour))
	}()
	ticks <- time.Time{}
	ticks <- time.Time{} // the first tick's check is done
	if armer.armed.Load() != 0 {
		t.Fatal("the poll armed a divergent ring")
	}
	// The second tick may still be under way and see the rings agree: the
	// poll then arms on it and returns, and the third tick is not needed.
	diverges.Store(false)
	ticks <- time.Time{}
	ticks <- time.Time{} // the third tick's arming is done
	cancel()
	<-done
	if armer.armed.Load() != 1 {
		t.Fatal("the poll did not arm once the rings agreed")
	}
}

// The server's agreement: its record is written at boot under its host
// name and a nonce; it arms only when every other live server holds its
// current key, the same — another key under a non-current id is logged at
// error and does not block (no first-boot-wins); the sign-in re-seal waits
// for the full agreement; the record is removed at shutdown.
func TestStartKeyRingAgreement(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	store := keyagreement.NewMemoryStore(nil)
	k0, k1 := make([]byte, 32), make([]byte, 32)
	other := make([]byte, 32)
	for _, b := range [][]byte{k0, k1, other} {
		if _, err := rand.Read(b); err != nil {
			t.Fatal(err)
		}
	}
	mine, err := secrets.NewKeyRingSealer(map[string][]byte{"k0": k0, "k1": k1}, "k1")
	if err != nil {
		t.Fatal(err)
	}
	var logs lockedBuffer
	agreement, stop, err := startKeyRingAgreement(ctx, store, mine, false, iterlog.New(iterlog.LevelError, &logs))
	if err != nil {
		t.Fatal(err)
	}
	if err := agreement.divergent(ctx); err != nil {
		t.Fatalf("a lone server may not arm: %v", err)
	}
	if !agreement.agreed(context.Background()) {
		t.Fatal("a lone server does not agree with itself")
	}
	nonCurrent, _ := secrets.NewKeyRingSealer(map[string][]byte{"k0": other, "k1": k1}, "k1")
	if err := store.Put(ctx, keyagreement.Record{ID: "pod-b/0001", Host: "pod-b", Current: "k1", Checks: nonCurrent.KeyChecks()}); err != nil {
		t.Fatal(err)
	}
	if err := agreement.divergent(ctx); err != nil {
		t.Fatalf("another key under the non-current k0 on pod-b: %v, want the arming allowed", err)
	}
	if !strings.Contains(logs.String(), "pod-b") || !strings.Contains(logs.String(), `"k0"`) {
		t.Fatalf("error log %q, want the non-current divergence named", logs.String())
	}
	if err := agreement.divergent(ctx); err != nil {
		t.Fatalf("the same divergence at the next poll: %v", err)
	}
	if n := strings.Count(logs.String(), "pod-b/0001 on pod-b holds another key"); n != 1 {
		t.Fatalf("the same divergence logged %d times over two polls, want once:\n%s", n, logs.String())
	}
	current, _ := secrets.NewKeyRingSealer(map[string][]byte{"k1": other}, "k1")
	if err := store.Put(ctx, keyagreement.Record{ID: "pod-c/0001", Host: "pod-c", Current: "k1", Checks: current.KeyChecks()}); err != nil {
		t.Fatal(err)
	}
	if err := agreement.divergent(ctx); !errors.Is(err, keyagreement.ErrDisagree) || !strings.Contains(err.Error(), "pod-c") {
		t.Fatalf("another key under the current k1 on pod-c: %v, want the arming blocked naming pod-c", err)
	}
	stop(ctx)
	live, err := store.Live(ctx, keyagreement.LiveWindow)
	if err != nil || len(live) != 2 {
		t.Fatalf("records after the shutdown = %+v (%v), want this server's removed", live, err)
	}
}

// A server whose ring holds another key under a key id already pinned — a
// mistyped Secret — refuses to boot, naming the id, even once the server
// that pinned it is gone (no live peer left to compare with); and a server
// that booted under the right ring refuses to arm once its ring no longer
// matches the pins.
func TestAServerWithAMistypedKeyRefusesToBoot(t *testing.T) {
	ctx := context.Background()
	store := keyagreement.NewMemoryStore(nil)
	k1, k2, typo := make([]byte, 32), make([]byte, 32), make([]byte, 32)
	for _, b := range [][]byte{k1, k2, typo} {
		if _, err := rand.Read(b); err != nil {
			t.Fatal(err)
		}
	}
	good, _ := secrets.NewKeyRingSealer(map[string][]byte{"default": k1, "k2": k2}, "k2")
	mistyped, _ := secrets.NewKeyRingSealer(map[string][]byte{"default": k1, "k2": typo}, "k2")
	_, stopGood, err := startKeyRingAgreement(ctx, store, good, false, iterlog.Nop())
	if err != nil {
		t.Fatalf("the first server: %v", err)
	}
	stopGood(ctx)
	_, stop, err := startKeyRingAgreement(ctx, store, mistyped, false, iterlog.Nop())
	if !errors.Is(err, keyagreement.ErrPinMismatch) || !strings.Contains(err.Error(), `"k2"`) || stop != nil {
		t.Fatalf("a server on a mistyped k2: %v, want the boot refused naming k2", err)
	}
	live, err := store.Live(ctx, keyagreement.LiveWindow)
	if err != nil || len(live) != 0 {
		t.Fatalf("records = %+v (%v), want none: the refused server records nothing", live, err)
	}
	check := armingCheck(store, mistyped, "pod-a/0001", iterlog.Nop())
	if err := check(ctx); !errors.Is(err, keyagreement.ErrPinMismatch) {
		t.Fatalf("arming on a ring that does not match the pins: %v, want ErrPinMismatch", err)
	}
}

// failingPins is a key-check store whose pin transaction fails.
type failingPins struct{ *keyagreement.MemoryStore }

func (failingPins) PinAbsent(context.Context, map[string]string) (map[string]string, error) {
	return nil, errors.New("connection reset by peer")
}

// A boot refused because the pins could not be written says what failed,
// and does not send the operator to the key ring: only a pin mismatch
// carries the ITERION_SECRETS_KEYS hint.
func TestAPinStoreFailureDoesNotBlameTheKeyRing(t *testing.T) {
	ctx := context.Background()
	ring := testKeyRing(t, "k1")
	_, _, err := startKeyRingAgreement(ctx, failingPins{keyagreement.NewMemoryStore(nil)}, ring, false, iterlog.Nop())
	if err == nil || !strings.Contains(err.Error(), "connection reset by peer") || strings.Contains(err.Error(), "ITERION_SECRETS_KEYS") {
		t.Fatalf("a boot whose pins could not be written: %v, want the failure named and no key-ring hint", err)
	}
}

// slowLive is a key-check store whose read of the live records, once
// slow is set, hangs until its context ends.
type slowLive struct {
	*keyagreement.MemoryStore
	slow *atomic.Bool
}

func (s slowLive) Live(ctx context.Context, window time.Duration) ([]keyagreement.Record, error) {
	if !s.slow.Load() {
		return s.MemoryStore.Live(ctx, window)
	}
	<-ctx.Done()
	return nil, ctx.Err()
}

// The agreement a sign-in's reseal reads is bounded at agreementReadTimeout
// on the request's context: a slow read skips the reseal (the gate answers
// closed) within the bound, and a request already over answers at once.
func TestTheResealAgreementReadIsBounded(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	slow := &atomic.Bool{}
	agreement, stop, err := startKeyRingAgreement(ctx, slowLive{keyagreement.NewMemoryStore(nil), slow}, testKeyRing(t, "k1"), false, iterlog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	defer stop(ctx)
	slow.Store(true)
	start := time.Now()
	if agreement.agreed(context.Background()) {
		t.Fatal("a read that never answered agreed")
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Fatalf("the agreement read took %s, want it bounded at about a second", took)
	}
	done, cancelReq := context.WithCancel(context.Background())
	cancelReq()
	start = time.Now()
	if agreement.agreed(done) || time.Since(start) > 200*time.Millisecond {
		t.Fatalf("a request already over: the gate took %s, want closed at once", time.Since(start))
	}
}

// failingSchema is a key-check store whose index ensure fails.
type failingSchema struct{}

func (failingSchema) EnsureSchema(context.Context) error {
	return errors.New("keyagreement: ensure the secrets_key_checks TTL index did not answer in time")
}

// The TTL index of the key-check records is hygiene: its failure is said at
// warn and the boot goes on.
func TestATTLEnsureFailureOnlyWarns(t *testing.T) {
	var logs lockedBuffer
	ensureKeyCheckTTL(context.Background(), failingSchema{}, iterlog.New(iterlog.LevelWarn, &logs))
	if !strings.Contains(logs.String(), "the boot goes on") || !strings.Contains(logs.String(), "did not answer in time") {
		t.Fatalf("log %q, want the failure said at warn", logs.String())
	}
}

// Every key-check record a server writes carries the migrate capabilities
// it compiles in: what a password-hash tool of an older release reads to
// refuse a store this server moved past.
func TestAServersKeyCheckRecordCarriesItsCapabilities(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	store := keyagreement.NewMemoryStore(nil)
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	ring, err := secrets.NewKeyRingSealer(map[string][]byte{"k1": key}, "k1")
	if err != nil {
		t.Fatal(err)
	}
	_, stop, err := startKeyRingAgreement(ctx, store, ring, false, iterlog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	defer stop(ctx)
	live, err := store.Live(ctx, keyagreement.LiveWindow)
	if err != nil || len(live) != 1 {
		t.Fatalf("the server's record: %+v (%v)", live, err)
	}
	if !slices.Equal(live[0].Capabilities, compiledEpoch().Capabilities) || len(live[0].Capabilities) == 0 {
		t.Fatalf("the record carries capabilities %v, want the binary's %v", live[0].Capabilities, compiledEpoch().Capabilities)
	}
}

// The arming's state: unknown before any read of the ledger answered,
// unarmed after one that finds no apply, armed once armed — and unknown
// again, armed or not, once the last read that answered is older than
// three poll periods.
func TestTheSealingStateSaysArmedUnarmedOrUnknown(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	a := newSealingArming(time.Minute)
	a.now = func() time.Time { return now }
	want := func(state SealingState, read time.Time) {
		t.Helper()
		if got, at := a.State(); got != state || !at.Equal(read) {
			t.Fatalf("State() = %s at %s, want %s at %s", got, at, state, read)
		}
	}
	want(SealingUnknown, time.Time{})
	a.read()
	want(SealingUnarmed, now)
	read := now
	a.setArmed()
	want(SealingArmed, read)
	now = now.Add(3 * time.Minute)
	want(SealingArmed, read)
	now = now.Add(time.Second)
	want(SealingUnknown, read)
	a.read()
	want(SealingArmed, now)
}

// A runner whose ring holds another key under an id a server pinned is
// refused at boot (it would seal records under the wrong key); the same
// key, or an id no pin holds, boots — and the comparison pins nothing.
func TestARunnerRingIsComparedWithThePins(t *testing.T) {
	ctx := context.Background()
	store := keyagreement.NewMemoryStore(nil)
	k1, other := make([]byte, 32), make([]byte, 32)
	_, _ = rand.Read(k1)
	_, _ = rand.Read(other)
	server, err := secrets.NewKeyRingSealer(map[string][]byte{"k1": k1}, "k1")
	if err != nil {
		t.Fatal(err)
	}
	if err := keyagreement.CheckPins(ctx, store, server, true); err != nil {
		t.Fatal(err)
	}
	same, _ := secrets.NewKeyRingSealer(map[string][]byte{"k1": k1}, "k1")
	mistyped, _ := secrets.NewKeyRingSealer(map[string][]byte{"k1": other}, "k1")
	unpinned, _ := secrets.NewKeyRingSealer(map[string][]byte{"k1": k1, "k9": other}, "k9")
	if err := checkRunnerRingAgainstPins(ctx, store, same); err != nil {
		t.Fatalf("a runner holding the pinned key: %v", err)
	}
	if err := checkRunnerRingAgainstPins(ctx, store, mistyped); !errors.Is(err, keyagreement.ErrPinMismatch) {
		t.Fatalf("a runner holding another key under a pinned id: %v, want the boot refused", err)
	}
	if err := checkRunnerRingAgainstPins(ctx, store, unpinned); err != nil {
		t.Fatalf("a runner holding an id no pin holds: %v", err)
	}
	pins, err := store.Pins(ctx, []string{"k1", "k9"})
	if err != nil || len(pins) != 1 {
		t.Fatalf("pins after the runners' comparisons: %v (%v), want the server's one alone", pins, err)
	}
}
