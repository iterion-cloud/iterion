package main

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/spf13/cobra"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/passwordseal"
	iterconfig "github.com/iterion-cloud/iterion/pkg/config"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/migrate"
	"github.com/iterion-cloud/iterion/pkg/migrate/epoch"
	"github.com/iterion-cloud/iterion/pkg/secrets/keyagreement"
	"github.com/iterion-cloud/iterion/pkg/store"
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
	if err := migrate.EnforceFloor(ctx, ledger, reg, migrate.NewCapabilities(compiledCapabilities()...), f.skip, logger.Error); err != nil {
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
// its steps and the epoch's capabilities, without the capability tokens —
// recorded with every key check record (keyagreement.Record.Capabilities)
// and what the password hash sealing's tools refuse a store that moved past
// (passwordseal.Compat).
func compiledEpoch() passwordseal.Compat {
	return passwordseal.Compat{Steps: epoch.StepIDs(), Capabilities: epoch.CapabilityNames()}
}

// capabilityTokens is the seam compiledCapabilities reads this binary's
// versioned capability tokens through (store.CapabilityTokens, ADR-181 D1).
// Only a test swaps it, restoring it in t.Cleanup, and such a test never
// runs in parallel.
var capabilityTokens = store.CapabilityTokens

// compiledCapabilities is every capability this binary compiles in: the
// epoch's (compiledEpoch().Capabilities), then the capability tokens, each
// once, in that order. It is the one set the boot floor holds the ledger's
// applies against (migrationFloor.enforce: a ledger capability that is not
// in it refuses the boot, past the escape hatch alone), `migrate epoch`
// holds a step's requirements against (migrateEpochRunner), `iterion
// contracts` lists, and presence advertises (advertisedCapabilities). No
// build of this tree mints a token, so today it is the epoch's.
func compiledCapabilities() []string {
	epochCaps, tokens := compiledEpoch().Capabilities, capabilityTokens()
	caps := make([]string, 0, len(epochCaps)+len(tokens))
	for _, c := range slices.Concat(epochCaps, tokens) {
		if !slices.Contains(caps, c) {
			caps = append(caps, c)
		}
	}
	return caps
}

// advertisedCapabilities is what this process advertises in its fleet
// registry record (queue.FleetMember.Capabilities) and what it holds a
// member's record against: compiledCapabilities, the set its boot floor
// holds the ledger against. migrate.CheckExactBirthsFleet requires
// store.ExactBirthsToken there of every live process.
func advertisedCapabilities() []string {
	return compiledCapabilities()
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
	observation, err := readMigration(ctx, ledger, passwordseal.StepID, warn)
	return observation.started, err
}

// A local fallback may prove a claim but cannot establish freshness.
type migrationObservation struct {
	entry     migrate.Entry
	committed bool
	started   bool
}

func readMigration(ctx context.Context, ledger sealingLedger, stepID string, warn func(format string, args ...any)) (migrationObservation, error) {
	ctx, cancel := context.WithTimeout(ctx, migrationFloorRead)
	defer cancel()
	mctx, mcancel := context.WithTimeout(ctx, sealingMajorityRead)
	e, ok, err := ledger.CommittedEntry(mctx, stepID)
	mcancel()
	if err == nil {
		return migrationObservation{entry: e, committed: true, started: ok && e.Apply != nil}, nil
	}
	warn("migration %s: the majority read did not answer within %s (%v), checking the primary for an acknowledged claim", stepID, sealingMajorityRead, err)
	local, ok, lerr := ledger.Entry(ctx, stepID)
	if lerr != nil {
		return migrationObservation{}, fmt.Errorf("read the %s ledger entry: at majority: %v, on the primary: %w", stepID, err, lerr)
	}
	return migrationObservation{entry: local, started: ok && claimHeldByAMajority(local)}, nil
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
	// A delayed tick is caught by age. Count missed periods separately
	// so a third punctual failure also closes authenticated service.
	missed            int
	pending           bool
	claim, activation time.Time
}

func newSealingArming(period time.Duration) *sealingArming {
	return &sealingArming{period: period, now: time.Now}
}

// observe records a poll before any potentially blocking arming work.
// A committed first claim and its pending state are published together.
// A fallback can start arming but never renews the committed-read lease.
func (a *sealingArming) observe(o migrationObservation) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if o.committed {
		a.lastRead = a.now()
		a.missed = 0
	} else if a.missed < 3 {
		a.missed++
	}
	// A primary-only acknowledgement proves the claim, but its own
	// activation write may roll back. After failover the committed
	// original claim may still be awaiting its shared timestamp.
	claimChanged := !a.claim.IsZero() && !a.claim.Equal(o.entry.FirstApplyAt())
	activationChanged := !a.activation.IsZero() && (o.entry.Activation == nil || !a.activation.Equal(o.entry.Activation.At))
	retry := o.started && o.committed && (claimChanged || activationChanged)
	if (o.started && !a.armed) || retry {
		a.pending = true
	}
	return !a.armed || (a.pending && o.committed && o.started)
}

func (a *sealingArming) read() { a.observe(migrationObservation{committed: true}) }

func (a *sealingArming) setArmed() {
	a.mu.Lock()
	a.armed = true
	a.pending = false
	a.mu.Unlock()
}

// State answers the sealing's state and the instant of the last read of
// the ledger that answered (zero: none since boot).
func (a *sealingArming) State() (SealingState, time.Time) {
	a.mu.Lock()
	defer a.mu.Unlock()
	switch {
	case !a.recentLocked():
		return SealingUnknown, a.lastRead
	case a.armed:
		return SealingArmed, a.lastRead
	}
	return SealingUnarmed, a.lastRead
}

func (a *sealingArming) recentLocked() bool {
	return !a.lastRead.IsZero() && a.now().Sub(a.lastRead) <= 3*a.period
}

// migrationArm describes one step observed by the shared ledger poller.
// A step can supply its own state to observe freshness independently of
// the one-way latch. arm must return only after all prerequisites, such as
// the declared administrator's marking, have committed.
type migrationArm struct {
	stepID     string
	state      *sealingArming
	check      ringCheck
	arm        func(context.Context, migrate.Entry) error
	noClaim    func()
	capability string
	fleet      migrate.FleetReader
}

func (a *sealingArming) isArmed() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.armed
}

func passwordArm(armer passwordSealingArmer, check ringCheck, state *sealingArming) migrationArm {
	return migrationArm{stepID: passwordseal.StepID, state: state, check: check,
		arm: func(context.Context, migrate.Entry) error { return armer.ArmPasswordSealing() },
	}
}

// poll observes a step even after it has armed. Failed ledger reads never
// disarm it and never advance the last majority read. A failed prerequisite
// or marking is retried at the next poll.
func (a migrationArm) poll(ctx context.Context, ledger sealingLedger, logger *iterlog.Logger, boot bool) error {
	observation, err := readMigration(ctx, ledger, a.stepID, logger.Warn)
	needsArm := a.state.observe(observation)
	if err != nil {
		logger.Error("server: migration %s: %v, retrying at the next poll", a.stepID, err)
	}
	if needsArm {
		if err != nil {
			return nil
		}
		if !observation.started {
			if boot && observation.committed && a.noClaim != nil && observation.entry.FirstApplyAt().IsZero() && observation.entry.ClaimSnapshot == "" {
				a.noClaim()
			}
			if boot {
				logger.Warn("server: migration %s not armed: no majority-acknowledged apply, checking again at every poll", a.stepID)
			}
			return nil
		}
		if a.check != nil {
			if err := a.check(ctx); err != nil {
				logger.Error("server: migration %s not armed: %v, checking again at the next poll", a.stepID, err)
				return nil
			}
		}
		if err := a.arm(ctx, observation.entry); err != nil {
			return fmt.Errorf("server: migration %s could not arm: %w", a.stepID, err)
		}
		a.state.setArmed()
		logger.Info("server: migration %s armed", a.stepID)
	}
	if a.capability != "" {
		if err := migrate.CheckFleet(ctx, a.fleet, []string{a.capability}); err != nil {
			logger.Error("server: fleet incompatible with armed migration %s: %v", a.stepID, err)
		}
	}
	return nil
}

type recordsArmer interface {
	ArmRecords(context.Context, time.Time, map[string]bool) error
	NoRecordsClaim()
}

// Read the immutable snapshot referenced by the acknowledged claim, even
// after a resume. A missing snapshot never becomes an empty role set.
func recordsArm(armer recordsArmer, fleet migrate.FleetReader, load func(context.Context, string) (map[string]bool, error)) migrationArm {
	return migrationArm{stepID: epoch.RecordsStepID, capability: epoch.RecordsCapability, fleet: fleet, noClaim: armer.NoRecordsClaim,
		arm: func(ctx context.Context, e migrate.Entry) error {
			at := e.FirstApplyAt()
			if at.IsZero() || e.ClaimSnapshot == "" {
				return fmt.Errorf("incomplete first-apply claim")
			}
			roles, err := load(ctx, e.ClaimSnapshot)
			if err != nil {
				return fmt.Errorf("read the first-apply snapshot: %w", err)
			}
			return armer.ArmRecords(ctx, at, roles)
		},
	}
}

// enforcementArm and its prerequisite share the poller's ticker, but
// have independent freshness. The claim orders writer annotations. The
// activation starts enforcement for the hold-date calculation (ADR-191 §4).
func enforcementArm(records *migrationArm, period time.Duration, ledger migrate.ActivationObserver) (migrationArm, func() (time.Time, time.Time, bool)) {
	r := newSealingArming(period)
	records.state = r
	s := newSealingArming(period)
	arm := migrationArm{
		stepID: epoch.EnforcementStepID, capability: epoch.EnforcementCapability,
		state: s, fleet: records.fleet,
		arm: func(ctx context.Context, e migrate.Entry) error {
			claim := e.FirstApplyAt()
			if claim.IsZero() || e.Activation == nil {
				return fmt.Errorf("incomplete enforcement claim")
			}
			at := e.Activation.At
			if at.IsZero() {
				if ledger == nil {
					return fmt.Errorf("no ledger for enforcement activation")
				}
				// The reader beat the runner's acknowledgement. Wait for
				// a shared, majority-confirmed timestamp before serving.
				var err error
				at, err = ledger.ObserveActivation(ctx, e)
				if err != nil {
					return fmt.Errorf("confirm enforcement activation: %w", err)
				}
				if at.IsZero() {
					return fmt.Errorf("missing enforcement activation")
				}
			}
			s.mu.Lock()
			if !s.claim.IsZero() && !claim.Equal(s.claim) {
				s.mu.Unlock()
				return fmt.Errorf("enforcement claim changed after arming")
			}
			s.claim, s.activation = claim, at
			s.mu.Unlock()
			return nil
		},
	}
	// Each arm needs its own observation and freshness, before and after
	// its one-way latch closes: a local fallback arms records without a
	// committed read and makes no pod known, and three missed periods on
	// either arm close authenticated service while the arm stays armed
	// (ADR-191 §9; W168). A pending marking or an unknown records
	// observation never produces a known dormant verdict either.
	return arm, func() (time.Time, time.Time, bool) {
		s.mu.Lock()
		defer s.mu.Unlock()
		r.mu.Lock()
		defer r.mu.Unlock()
		ready := !r.pending && r.missed < 3 && r.recentLocked()
		return s.claim, s.activation, ready && !s.pending && s.missed < 3 && s.recentLocked()
	}
}

// stepUpArm uses the same polling loop but owns its own freshness lease.
// Unlike enforcement, it needs no activation write or grace calculation.
func stepUpArm(fleet migrate.FleetReader, period time.Duration) (migrationArm, func() (time.Time, time.Time, bool)) {
	s := newSealingArming(period)
	arm := migrationArm{
		stepID: epoch.StepUpStepID, capability: epoch.StepUpCapability,
		state: s, fleet: fleet,
		arm: func(_ context.Context, e migrate.Entry) error {
			claim := e.FirstApplyAt()
			if e.StepID != epoch.StepUpStepID || claim.IsZero() || e.Apply == nil {
				return fmt.Errorf("incomplete step-up claim")
			}
			s.mu.Lock()
			defer s.mu.Unlock()
			if !s.claim.IsZero() && !claim.Equal(s.claim) {
				return fmt.Errorf("step-up claim changed after arming")
			}
			s.claim = claim
			return nil
		},
	}
	return arm, func() (time.Time, time.Time, bool) {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.claim, s.claim, !s.pending && s.missed < 3 && s.recentLocked()
	}
}

// idpTrustArm observes mfa-idp-trust-armed as stepUpArm observes step-up:
// the arm is its first apply claim, fixed once armed. It is not installed
// until the step is registered, with every protection it arms, by the
// slice's last commit; until then a pod reads the step unarmed.
func idpTrustArm(fleet migrate.FleetReader, period time.Duration) (migrationArm, func() (time.Time, time.Time, bool)) {
	s := newSealingArming(period)
	arm := migrationArm{
		stepID: epoch.IdPTrustStepID, capability: epoch.IdPTrustCapability,
		state: s, fleet: fleet,
		arm: func(_ context.Context, e migrate.Entry) error {
			claim := e.FirstApplyAt()
			if e.StepID != epoch.IdPTrustStepID || claim.IsZero() || e.Apply == nil {
				return fmt.Errorf("incomplete idp-trust claim")
			}
			s.mu.Lock()
			defer s.mu.Unlock()
			if !s.claim.IsZero() && !claim.Equal(s.claim) {
				return fmt.Errorf("idp-trust claim changed after arming")
			}
			s.claim = claim
			return nil
		},
	}
	return arm, func() (time.Time, time.Time, bool) {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.claim, s.claim, !s.pending && s.missed < 3 && s.recentLocked()
	}
}

// Install all MFA observers before any boot read. The single ticker polls
// prerequisites first, with an independent committed-read lease per arm.
func mfaObservers(svc *auth.Service, records migrationArm, period time.Duration, ledger migrate.ActivationObserver) []migrationArm {
	enforcement, observe := enforcementArm(&records, period, ledger)
	svc.SetEnforcementObserver(observe)
	stepUp, observeStepUp := stepUpArm(records.fleet, period)
	svc.SetStepUpObserver(observeStepUp)
	return []migrationArm{records, enforcement, stepUp}
}

// startPasswordSealingArming keeps the sealing API while observing all
// supplied arm steps at boot and on one ticker.
func startPasswordSealingArming(ctx context.Context, ledger sealingLedger, armer passwordSealingArmer, interval time.Duration, logger *iterlog.Logger, check ringCheck, others ...migrationArm) (*sealingArming, error) {
	if interval <= 0 {
		return nil, fmt.Errorf("password hash sealing: arm poll %s invalid (want > 0, ITERION_PASSWORD_HASH_ARM_POLL)", interval)
	}
	state := newSealingArming(interval)
	arms := append([]migrationArm{passwordArm(armer, check, state)}, others...)
	for i, arm := range arms {
		if arm.stepID == "" || arm.arm == nil {
			return nil, fmt.Errorf("server: invalid migration observer for step %q", arm.stepID)
		}
		if arm.state == nil {
			arm.state = newSealingArming(interval)
			arms[i] = arm
		}
		if err := arm.poll(ctx, ledger, logger, true); err != nil {
			// A ring-less password hasher remains a configuration error
			// at boot. An interrupted records marking can be retried.
			if i == 0 {
				return nil, err
			}
			logger.Error("%v, retrying at the next poll", err)
		}
	}
	ticker := time.NewTicker(interval)
	go func() {
		defer ticker.Stop()
		watchMigrationArms(ctx, ledger, ticker.C, logger, arms)
	}()
	return state, nil
}

func watchMigrationArms(ctx context.Context, ledger sealingLedger, ticks <-chan time.Time, logger *iterlog.Logger, arms []migrationArm) {
	for {
		select {
		case <-ctx.Done():
			return
		case _, ok := <-ticks:
			if !ok {
				return
			}
		}
		for _, arm := range arms {
			if err := arm.poll(ctx, ledger, logger, false); err != nil {
				logger.Error("%v, retrying at the next poll", err)
			}
		}
	}
}
