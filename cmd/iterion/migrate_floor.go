package main

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/spf13/cobra"

	"github.com/iterion-cloud/iterion/pkg/auth/passwordseal"
	iterconfig "github.com/iterion-cloud/iterion/pkg/config"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/migrate"
	"github.com/iterion-cloud/iterion/pkg/migrate/epoch"
	"github.com/iterion-cloud/iterion/pkg/secrets/keyagreement"
	mongostore "github.com/iterion-cloud/iterion/pkg/store/mongo"
)

// migrationFloorRead bounds the boot read of the ledger: one find on a
// collection of a few documents, after the store has already pinged.
const migrationFloorRead = 30 * time.Second

// migrationFloor is the boot floor of one cloud process that serves the
// database, with that process's escape hatch. The server and the runner
// pods each check it as soon as their Mongo store is open. By then the
// process has ensured its NATS streams and KV buckets (natsq.Connect) and
// the store's indexes (mongostore.New); the floor precedes the Mongo
// schema ensures beyond those indexes, the fleet registry join, the rollout
// epoch claim and, for a runner, the queue consumer bind. The runners are
// the main writers of run records.
type migrationFloor struct {
	process string
	skip    bool
}

var (
	serverMigrationFloor = &migrationFloor{process: "server"}
	runnerMigrationFloor = &migrationFloor{process: "runner"}
)

func init() {
	serverMigrationFloor.register(serverCmd)
	runnerMigrationFloor.register(runnerCmd)
}

// register adds the escape hatch, --skip-migration-floor, to cmd.
func (f *migrationFloor) register(cmd *cobra.Command) {
	cmd.Flags().BoolVar(&f.skip, migrate.FloorHatchFlag, false,
		"Cloud mode: boot even when the migration ledger records a step this binary does not know, a capability it lacks, a state it does not know, or a boot-required step not applied; each overridden refusal is logged")
}

// enforce refuses to serve a store whose migration ledger this binary
// cannot honour (migrate.CheckFloor), unless the process's
// --skip-migration-floor is set; each refusal the hatch overrides is
// logged at error level, which no configured level filters out.
func (f *migrationFloor) enforce(ctx context.Context, ledger migrate.Ledger, logger *iterlog.Logger) error {
	reg, err := epoch.Registry()
	if err != nil {
		return fmt.Errorf("%s: %w", f.process, err)
	}
	ctx, cancel := context.WithTimeout(ctx, migrationFloorRead)
	defer cancel()
	if err := migrate.EnforceFloor(ctx, ledger, reg, epoch.Capabilities(), f.skip, logger.Error); err != nil {
		return fmt.Errorf("%s: %w", f.process, err)
	}
	return nil
}

// applyMajorityTimeouts sets the operator's bounds of the writes a majority
// must acknowledge, and of the key agreement's reads, from the process's
// configuration (ITERION_MIGRATE_LEDGER_WRITE_TIMEOUT,
// ITERION_SECRETS_KEY_PIN_WRITE_TIMEOUT, ITERION_SECRETS_KEY_AGREEMENT_TIMEOUT;
// 30s each by default): every process that reaches the ledger or the pins
// calls it once, after loading its configuration.
func applyMajorityTimeouts(cfg iterconfig.Config) error {
	ph := cfg.Auth.PasswordHash
	if ph.LedgerWriteTimeout <= 0 {
		return fmt.Errorf("ITERION_MIGRATE_LEDGER_WRITE_TIMEOUT %s invalid (want > 0)", ph.LedgerWriteTimeout)
	}
	mongostore.LedgerWriteTimeout = ph.LedgerWriteTimeout
	return keyagreement.SetTimeouts(ph.KeyAgreementTimeout, ph.KeyPinWriteTimeout)
}

// compiledEpoch is what this binary knows of the migrate epoch: the ids of
// its steps and the capabilities it compiles in — recorded with every key
// check record (keyagreement.Record.Capabilities) and what the password
// hash sealing's tools refuse a store that moved past
// (passwordseal.Compat).
func compiledEpoch() passwordseal.Compat {
	return passwordseal.Compat{Steps: epoch.StepIDs(), Capabilities: epoch.CapabilityNames()}
}

// passwordSealingStarted reports whether the ledger records an apply of the
// password-hash-sealing step (pkg/auth/passwordseal), running, finished or
// followed by a census: the fact the boot floor contracts on. From the
// first apply claim the floor refuses every binary without the step's
// capability, so every pod left reads sealed hashes and sealing can be
// armed. No entry, or a census that no apply followed, is not.
//
// The sequence it gates, expand then contract:
//  1. A release carrying the step is deployed on every pod. It reads sealed
//     and unsealed hashes and keeps writing unsealed ones, so a rollback to
//     the release before it stays possible.
//  2. `iterion migrate epoch --apply --step password-hash-sealing` applies
//     the step (`--resume --step password-hash-sealing` continues
//     an interrupted one): the existing hashes are sealed. From its first
//     claim the boot floor of servers and runners refuses any binary
//     without the step's capability: the previous release stops being a
//     rollback target.
//  3. Every server pod arms sealing within one poll of the ledger
//     (startPasswordSealingArming, ITERION_PASSWORD_HASH_ARM_POLL) and
//     writes sealed hashes. A hash written unsealed between 2 and the
//     arming of its pod is verified, counted
//     (iterion_password_hash_unsealed_after_arming_total) and sealed at its
//     account's next sign-in.
//
// It reads the entry a majority of the replica set acknowledged
// (migrate.CommittedReader), bounded by sealingMajorityRead: a claim only
// the primary holds is rolled back by a failover to a member that never had
// it, after which the previous release boots again and cannot read what an
// armed pod sealed. A primary elected while its majority is down answers no
// majority read until the set heals; the local entry is then read instead,
// and it arms only on a claim a majority acknowledged (claimHeldByAMajority),
// never on a bare claim (applying, perhaps refused). A read that answers neither way is an error,
// which never arms.
func passwordSealingStarted(ctx context.Context, ledger sealingLedger, warn func(format string, args ...any)) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, migrationFloorRead)
	defer cancel()
	mctx, mcancel := context.WithTimeout(ctx, sealingMajorityRead)
	e, ok, err := ledger.CommittedEntry(mctx, passwordseal.StepID)
	mcancel()
	if err == nil {
		return ok && e.Apply != nil, nil
	}
	warn("password hash sealing: the ledger's majority read did not answer within %s (%v): the %s entry is read on the primary instead, and arms only on a claim a majority acknowledged", sealingMajorityRead, err, passwordseal.StepID)
	local, ok, lerr := ledger.Entry(ctx, passwordseal.StepID)
	if lerr != nil {
		return false, fmt.Errorf("read the %s ledger entry: at majority: %v; on the primary: %w", passwordseal.StepID, err, lerr)
	}
	return ok && claimHeldByAMajority(local), nil
}

// claimHeldByAMajority answers, from the primary's own entry, whether the
// step's claim is one a failover cannot roll back: the runner records each
// of these only once a claim's majority write returned — the claim's
// acknowledgement (ApplyRecord.ClaimAcknowledgedAt), an apply finished
// (FinishedAt), or an apply-done event the history keeps across a later
// re-census and re-claim (whose own claim may have been refused). A bare
// claim, perhaps refused, carries none of them.
func claimHeldByAMajority(e migrate.Entry) bool {
	if e.Apply != nil && (!e.Apply.ClaimAcknowledgedAt.IsZero() || !e.Apply.FinishedAt.IsZero()) {
		return true
	}
	for _, ev := range e.History {
		if ev.Kind == migrate.EventApplyDone {
			return true
		}
	}
	return false
}

// sealingMajorityRead bounds the arming's majority read of the ledger before
// it falls back to the primary's own entry (passwordSealingStarted).
const sealingMajorityRead = 2 * time.Second

// sealingLedger is the ledger the arming reads: the entry a majority holds,
// and the primary's own.
type sealingLedger interface {
	migrate.CommittedReader
	Entry(ctx context.Context, stepID string) (migrate.Entry, bool, error)
}

// passwordSealingArmer is the service whose password hasher is armed.
type passwordSealingArmer interface {
	ArmPasswordSealing() error
}

// armedSignal arms through armer and closes Armed the first time an arming
// succeeds: what was written unsealed before (the bootstrap admin's
// declared password) can be reconciled again once the pod seals
// (reconcileOnceArmed).
type armedSignal struct {
	armer passwordSealingArmer
	armed chan struct{}
	once  sync.Once
}

func newArmedSignal(armer passwordSealingArmer) *armedSignal {
	return &armedSignal{armer: armer, armed: make(chan struct{})}
}

// ArmPasswordSealing implements passwordSealingArmer.
func (a *armedSignal) ArmPasswordSealing() error {
	if err := a.armer.ArmPasswordSealing(); err != nil {
		return err
	}
	a.once.Do(func() { close(a.armed) })
	return nil
}

// Armed is closed once sealing is armed.
func (a *armedSignal) Armed() <-chan struct{} { return a.armed }

// reconcileOnceArmed runs reconcile once armed is closed, unless ctx ends
// first; a failure is logged at error. A pod that armed after its boot
// wrote the bootstrap admin's password unsealed seals it then
// (resealBootstrapAdmin), or leaves it for the next sign-in while the
// servers disagree on the key ring.
func reconcileOnceArmed(ctx context.Context, armed <-chan struct{}, reconcile func(context.Context) error, logger *iterlog.Logger) {
	select {
	case <-ctx.Done():
		return
	case <-armed:
	}
	if err := reconcile(ctx); err != nil {
		logger.Error("server: the bootstrap admin's reseal once sealing armed: %v; the next boot or the admin's next sign-in seals the password", err)
	}
}

// ringCheck answers whether this server's key ring may seal: nil, or why
// not (keyagreement.Divergent: another live server holds another key under
// an id this ring holds). nil checks nothing.
type ringCheck func(ctx context.Context) error

// SealingState is what a server knows of its password hash sealing:
// armed, unarmed, or unknown — no read of the ledger has answered since
// boot, or the last one that did is older than three poll periods.
type SealingState string

const (
	SealingArmed   SealingState = "armed"
	SealingUnarmed SealingState = "unarmed"
	SealingUnknown SealingState = "unknown"
)

// sealingArming is the arming's state, read by State: the seam a consumer
// of the sealing's state (ADR-191) reads. Arming is a latch: once armed, a
// server stays armed, and keeps reading the ledger at every poll so its
// state says how recent its knowledge is.
type sealingArming struct {
	period time.Duration
	now    func() time.Time

	mu       sync.Mutex
	armed    bool
	lastRead time.Time
}

func newSealingArming(period time.Duration) *sealingArming {
	return &sealingArming{period: period, now: time.Now}
}

// read records a read of the ledger that answered.
func (a *sealingArming) read() {
	a.mu.Lock()
	a.lastRead = a.now()
	a.mu.Unlock()
}

func (a *sealingArming) setArmed() {
	a.mu.Lock()
	a.armed = true
	a.mu.Unlock()
}

// State answers the sealing's state and the instant of the last read of
// the ledger that answered (zero: none since boot).
func (a *sealingArming) State() (SealingState, time.Time) {
	a.mu.Lock()
	defer a.mu.Unlock()
	switch {
	case a.lastRead.IsZero() || a.now().Sub(a.lastRead) > 3*a.period:
		return SealingUnknown, a.lastRead
	case a.armed:
		return SealingArmed, a.lastRead
	}
	return SealingUnarmed, a.lastRead
}

// startPasswordSealingArming arms password hash sealing now when the ledger
// records the password-hash-sealing step applying or applied, and polls the
// ledger every interval until ctx ends (watchPasswordSealing): to arm once
// it does, and, once armed, to keep reading it, one read per period, so the
// state it answers says how recent its knowledge is. A pod left unarmed
// says so once, at warn; a ledger that cannot be read is logged at error
// and polled again: unarmed, the pod writes unsealed hashes, which every
// binary reads. A ring that diverges from another live server's (check) is
// not armed: the refusal is logged at error and the poll goes on, so the
// server arms once the divergence is resolved — until then every hash it
// writes, the bootstrap admin's included, stays unsealed.
func startPasswordSealingArming(ctx context.Context, ledger sealingLedger, armer passwordSealingArmer, interval time.Duration, logger *iterlog.Logger, check ringCheck) (*sealingArming, error) {
	if interval <= 0 {
		return nil, fmt.Errorf("password hash sealing: arm poll %s invalid (want > 0, ITERION_PASSWORD_HASH_ARM_POLL)", interval)
	}
	state := newSealingArming(interval)
	if _, err := tryArmPasswordSealing(ctx, ledger, armer, logger, check, state); err != nil {
		return nil, err
	}
	ticker := time.NewTicker(interval)
	go func() {
		defer ticker.Stop()
		watchPasswordSealing(ctx, ledger, armer, ticker.C, logger, check, state)
	}()
	return state, nil
}

// tryArmPasswordSealing arms when the ledger records an apply of the step
// and the ring does not diverge; it logs why not otherwise (the boot's
// one-time warning when the step has no apply). err is an arming that
// failed on a ring-less hasher.
func tryArmPasswordSealing(ctx context.Context, ledger sealingLedger, armer passwordSealingArmer, logger *iterlog.Logger, check ringCheck, state *sealingArming) (bool, error) {
	started, err := passwordSealingStarted(ctx, ledger, logger.Warn)
	if err == nil {
		state.read()
	}
	switch {
	case err != nil:
		logger.Error("server: password hash sealing: %v; not armed, the ledger is read again at the next poll", err)
		return false, nil
	case !started:
		logger.Warn("server: password hash sealing not armed: the ledger shows no apply of the %s migration a majority of the replica set acknowledged (none recorded, or a claim not acknowledged yet); password hashes are written unsealed until it does (the ledger is read again at every poll)", passwordseal.StepID)
		return false, nil
	}
	if check != nil {
		if err := check(ctx); err != nil {
			logger.Error("server: password hash sealing not armed although the %s migration has an apply recorded: %v; password hashes stay unsealed until the rings agree", passwordseal.StepID, err)
			return false, nil
		}
	}
	if err := armer.ArmPasswordSealing(); err != nil {
		return false, err
	}
	state.setArmed()
	logger.Info("server: password hash sealing armed: the %s migration has an apply recorded", passwordseal.StepID)
	return true, nil
}

// watchPasswordSealing re-reads the ledger at every tick until ctx ends:
// it arms sealing once the password-hash-sealing step has an apply
// recorded and the ring does not diverge, and once armed keeps reading,
// one read per tick, recording each read that answers in state. A read
// that fails is logged at error and retried at the next tick: it never
// arms. An arming that fails on a ring-less hasher is logged at error and
// ends the watch.
func watchPasswordSealing(ctx context.Context, ledger sealingLedger, armer passwordSealingArmer, ticks <-chan time.Time, logger *iterlog.Logger, check ringCheck, state *sealingArming) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticks:
		}
		started, err := passwordSealingStarted(ctx, ledger, logger.Warn)
		if err != nil {
			logger.Error("server: password hash sealing: %v; read again at the next poll", err)
			continue
		}
		state.read()
		if st, _ := state.State(); st == SealingArmed || !started {
			continue
		}
		if check != nil {
			if err := check(ctx); err != nil {
				logger.Error("server: password hash sealing not armed although the %s migration has an apply recorded: %v; checked again at the next poll", passwordseal.StepID, err)
				continue
			}
		}
		if err := armer.ArmPasswordSealing(); err != nil {
			logger.Error("server: password hash sealing: the %s migration has an apply recorded and sealing cannot be armed: %v", passwordseal.StepID, err)
			return
		}
		state.setArmed()
		logger.Info("server: password hash sealing armed: the %s migration has an apply recorded", passwordseal.StepID)
	}
}
