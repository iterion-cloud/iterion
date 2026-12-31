package cloudpublisher

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/queue"
	"github.com/iterion-cloud/iterion/pkg/runview"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// A keyed launch's rollback ends its own attempt and no other (#4441). The
// next submission of a key completes the run its first attempt persisted, as
// a new attempt queued under a later marker: the first attempt's rollback
// ends the run only while it is still queued by that attempt, and a failed
// completion leaves the credential slots of the run it completes to that run.

// launchAttempts is one scenario of keyed submissions on a run store and a
// team key capped at the fixture's max.
type launchAttempts struct {
	ctx   context.Context
	runs  store.RunStore
	keyID string
	// replica is a fresh publisher over runs: two of them are two replicas.
	replica func() *Publisher
	// seedLaterKey adds a second capped key (cappedFPLater, a cap of one)
	// that every later launch seals and reserves after the first.
	seedLaterKey func(t *testing.T)
}

func filesystemLaunchAttempts(t *testing.T, max int) launchAttempts {
	t.Helper()
	f := newCappedFixture(t, max)
	return launchAttempts{ctx: f.ctx, runs: f.spy, keyID: f.keyID, replica: f.publisher, seedLaterKey: f.seedLaterCappedKey}
}

func mongoLaunchAttempts(t *testing.T, max int) launchAttempts {
	t.Helper()
	f := newMongoCappedFixture(t, max)
	return launchAttempts{ctx: f.ctx, runs: f.rst, keyID: f.keyID, replica: f.publisher, seedLaterKey: f.seedLaterCappedKey}
}

// spec is the launch of key on the capped key; an empty key is an unkeyed
// launch.
func (a launchAttempts) spec(key string) runview.LaunchSpec {
	spec := launchSpec(map[string]string{"anthropic": a.keyID})
	spec.SubmissionKey = key
	return spec
}

// submit submits key's launch through p under ctx.
func (a launchAttempts) submit(ctx context.Context, p *Publisher, key string) (runview.LaunchSubmission, error) {
	return p.SubmitLaunch(ctx, runview.SubmissionRunID(cappedTeam, key), a.spec(key), cappedWorkflow(), &runview.CompiledSource{Hash: "hash"})
}

// observe reads run id through the read door, which reads a run of either
// data protocol, and returns it with the context bound to it.
func (a launchAttempts) observe(t *testing.T, id string) (context.Context, *store.Run) {
	t.Helper()
	bound, r, err := store.ObserveRun(a.ctx, a.runs, id)
	if err != nil {
		t.Fatalf("ObserveRun %s: %v", id, err)
	}
	return bound, r
}

// holdsSlot reports whether the capped key's ledger row names a holder.
func (a launchAttempts) holdsSlot(t *testing.T) bool {
	t.Helper()
	holders := store.AsCredSlotHoldersReader(a.runs)
	if holders == nil {
		t.Fatal("the scenario's store reads no credential-slot holders")
	}
	held, err := holders.HasCredSlotHolders(a.ctx, cappedFP)
	if err != nil {
		t.Fatalf("read the holders of the capped key: %v", err)
	}
	return held
}

// newcomerStatus launches another run on the capped key and returns the
// status the publisher answers: queued while a slot is free, parked
// (failed_resumable) while the key is full.
func (a launchAttempts) newcomerStatus(t *testing.T, key string) store.RunStatus {
	t.Helper()
	sub, err := a.submit(a.ctx, a.replica(), key)
	if err != nil {
		t.Fatalf("launch the newcomer %q: %v", key, err)
	}
	return sub.Status
}

// gatedBroker holds the one publication it receives until release closes,
// then answers err; a publication it accepts is recorded.
type gatedBroker struct {
	reached, release chan struct{}
	err              error
	once             sync.Once
	mu               sync.Mutex
	landed           []queue.RunMessage
}

func newGatedBroker(err error) *gatedBroker {
	return &gatedBroker{reached: make(chan struct{}), release: make(chan struct{}), err: err}
}

func (g *gatedBroker) publish(_ context.Context, m *queue.RunMessage) error {
	g.once.Do(func() { close(g.reached) })
	<-g.release
	if g.err != nil {
		return g.err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.landed = append(g.landed, *m)
	return nil
}

func (g *gatedBroker) messages() []queue.RunMessage {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]queue.RunMessage(nil), g.landed...)
}

// gatedReplica is a replica publishing through g, once: no retry.
func (a launchAttempts) gatedReplica(g *gatedBroker) *Publisher {
	p := a.replica()
	p.publishRun = g.publish
	p.publishRetryDelays = []time.Duration{}
	return p
}

// pendingSubmission is a submission running in its own goroutine.
type pendingSubmission struct {
	done chan struct{}
	sub  runview.LaunchSubmission
	err  error
}

func (a launchAttempts) start(p *Publisher, key string) *pendingSubmission {
	s := &pendingSubmission{done: make(chan struct{})}
	go func() {
		defer close(s.done)
		s.sub, s.err = a.submit(a.ctx, p, key)
	}()
	return s
}

// reachedWithin waits for ch to close.
func reachedWithin(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(30 * time.Second):
		t.Fatalf("%s was never reached", what)
	}
}

// requireSameAttempt fails unless r is still the row want is: the same
// status, version and queued_at, with no failure.
func requireSameAttempt(t *testing.T, r, want *store.Run, what string) {
	t.Helper()
	if r.Status != want.Status || r.CASVersion != want.CASVersion || r.QueuedAt == nil || !r.QueuedAt.Equal(*want.QueuedAt) || r.FailureCode != "" {
		t.Fatalf("%s: run %s is %s/%s at version %d, queued %v (%s): want it %s at version %d, queued %v, as that attempt wrote it",
			what, r.ID, r.Status, r.FailureCode, r.CASVersion, r.QueuedAt, r.Error, want.Status, want.CASVersion, want.QueuedAt)
	}
}

// requireSupersededRollbackLeavesTheSuccessor runs two attempts of one key.
// The first persists its run and is held at its publication; the second, the
// next submission of the key, completes that run as a new attempt; then the
// first attempt's publication fails and its rollback runs — after the second
// attempt published (rollbackFirst false), or between the second attempt's
// persistence and its publication (rollbackFirst true). The rollback leaves
// the second attempt's run as that attempt wrote it: queued at its marker,
// holding its slot, executable by its message. beforeSecond, when set, runs
// once the first attempt's run is persisted, before the second starts.
func (a launchAttempts) requireSupersededRollbackLeavesTheSuccessor(t *testing.T, rollbackFirst bool, beforeSecond func(t *testing.T, first *store.Run)) {
	t.Helper()
	const key = "superseded"
	id := runview.SubmissionRunID(cappedTeam, key)
	firstBroker := newGatedBroker(errors.New("publish: the broker never acknowledged the message"))
	first := a.start(a.gatedReplica(firstBroker), key)
	reachedWithin(t, firstBroker.reached, "the first attempt's publication")
	_, persistedFirst := a.observe(t, id)
	if !runview.QueuedBySubmission(persistedFirst) {
		t.Fatalf("premise: the first attempt's run %+v is not queued by its own attempt", persistedFirst)
	}
	if beforeSecond != nil {
		beforeSecond(t, persistedFirst)
	}

	secondBroker := newGatedBroker(nil)
	if !rollbackFirst {
		close(secondBroker.release)
	}
	second := a.start(a.gatedReplica(secondBroker), key)
	reachedWithin(t, secondBroker.reached, "the second attempt's publication")
	_, persistedSecond := a.observe(t, id)
	if persistedSecond.CASVersion != persistedFirst.CASVersion+1 || !persistedSecond.QueuedAt.After(*persistedFirst.QueuedAt) || !runview.QueuedBySubmission(persistedSecond) {
		t.Fatalf("premise: the second attempt left run %s at version %d, queued %v: want it completed at version %d, queued after %v",
			id, persistedSecond.CASVersion, persistedSecond.QueuedAt, persistedFirst.CASVersion+1, persistedFirst.QueuedAt)
	}
	if !rollbackFirst {
		reachedWithin(t, second.done, "the second attempt's end")
		if second.err != nil || second.sub.AlreadySubmitted || second.sub.Status != store.RunStatusQueued {
			t.Fatalf("the second attempt: %+v, %v: want it completed and published", second.sub, second.err)
		}
	}

	close(firstBroker.release)
	reachedWithin(t, first.done, "the first attempt's end")
	if first.err == nil {
		t.Fatalf("the first attempt, whose publication failed, returned %+v and no error", first.sub)
	}
	_, afterRollback := a.observe(t, id)
	requireSameAttempt(t, afterRollback, persistedSecond, "after the superseded attempt's rollback")
	if !a.holdsSlot(t) {
		t.Fatalf("the superseded attempt's rollback gave back the slot run %s holds for the attempt that superseded it", id)
	}

	if rollbackFirst {
		close(secondBroker.release)
		reachedWithin(t, second.done, "the second attempt's end")
		if second.err != nil || second.sub.AlreadySubmitted || second.sub.Status != store.RunStatusQueued {
			t.Fatalf("the second attempt: %+v, %v: want it completed and published", second.sub, second.err)
		}
	}
	bound, published := a.observe(t, id)
	requireSameAttempt(t, published, persistedSecond, "after the second attempt's publication")
	msgs := secondBroker.messages()
	if len(msgs) != 1 || msgs[0].RunID != id {
		t.Fatalf("the second attempt published %d messages, want its one launch message for %s", len(msgs), id)
	}
	publishedAt, err := time.Parse(time.RFC3339Nano, msgs[0].PublishedAtRFC)
	if err != nil {
		t.Fatal(err)
	}
	claimer := store.AsQueuedAttemptClaimer(a.runs)
	if claimer == nil {
		t.Fatal("the scenario's store claims no queued attempt")
	}
	if claimed, err := claimer.ClaimQueuedRunIfAttempt(bound, id, publishedAt); err != nil || !claimed {
		t.Fatalf("a runner's claim of %s for the second attempt's message: %v, %v: want the attempt it published executable", id, claimed, err)
	}
}

// completionFailure makes the completion of run id fail after its admission:
// under returns the context the completion is submitted under.
type completionFailure struct {
	name  string
	under func(t *testing.T, a launchAttempts, id string) context.Context
}

var completionFailures = []completionFailure{
	{"a guard that refuses the write", func(t *testing.T, a launchAttempts, id string) context.Context {
		return store.WithLaunchPersistenceGuard(a.ctx, func(context.Context, func(context.Context) error) error {
			return errors.New("the launch's persistence guard refused the write")
		})
	}},
	{"a compare-and-swap another write won", func(t *testing.T, a launchAttempts, id string) context.Context {
		bound, _ := a.observe(t, id)
		return store.WithLaunchPersistenceGuard(a.ctx, func(gctx context.Context, write func(context.Context) error) error {
			if _, err := a.runs.AddWatchedIssues(bound, id, []string{"raced"}); err != nil {
				t.Errorf("the racing write on %s: %v", id, err)
			}
			return write(gctx)
		})
	}},
	{"a request cancelled at the write", func(t *testing.T, a launchAttempts, id string) context.Context {
		ctx, cancel := context.WithCancel(a.ctx)
		t.Cleanup(cancel)
		return store.WithLaunchPersistenceGuard(ctx, func(gctx context.Context, write func(context.Context) error) error {
			cancel()
			return write(gctx)
		})
	}},
}

// requireFailedCompletionKeepsTheRunsSlots launches key, queued and
// published, holding a slot of the capped key; then the next submission of
// the key completes its run and fails after its admission, as fail makes it.
// The run stays queued by its first attempt, and the ledger still names it on
// the key: the completion's admission re-admitted the run's own entry in
// place, and that entry is the run's. It returns the run as it stands.
func (a launchAttempts) requireFailedCompletionKeepsTheRunsSlots(t *testing.T, fail completionFailure) (*store.Run, []store.CapacityHold) {
	t.Helper()
	const key = "completed-then-failed"
	id := runview.SubmissionRunID(cappedTeam, key)
	broker := newGatedBroker(nil)
	close(broker.release)
	if sub, err := a.submit(a.ctx, a.gatedReplica(broker), key); err != nil || sub.Status != store.RunStatusQueued {
		t.Fatalf("the keyed launch: %+v, %v: want queued", sub, err)
	}
	_, launched := a.observe(t, id)
	if !a.holdsSlot(t) {
		t.Fatal("premise: the keyed launch holds no slot of its capped key")
	}
	sub, err := a.submit(fail.under(t, a, id), a.replica(), key)
	if err == nil {
		t.Fatalf("the completion failed by %s returned %+v and no error", fail.name, sub)
	}
	_, after := a.observe(t, id)
	if after.Status != store.RunStatusQueued || after.QueuedAt == nil || !after.QueuedAt.Equal(*launched.QueuedAt) || !runview.QueuedBySubmission(after) {
		t.Fatalf("run %s is %s/%s queued %v after the failed completion: want it queued by its first attempt, at %v", id, after.Status, after.FailureCode, after.QueuedAt, launched.QueuedAt)
	}
	if !a.holdsSlot(t) {
		t.Fatalf("the completion failed by %s gave back the slot run %s holds, the run still queued by its first attempt", fail.name, id)
	}
	if status := a.newcomerStatus(t, "newcomer-while-held"); status != store.RunStatusFailedResumable {
		t.Fatalf("a newcomer on the key the run holds is %s, want it parked: the key's one slot is the run's", status)
	}
	return after, publishedHolds(t, broker)
}

// requireKeptSlotGoesBackOnceTheRunStopsSpending: the slot a failed
// completion left to its run is the run's until the run stops spending the
// key. Here the run stays queued with no message a runner will take — its
// first attempt's message lost or never sent — and the queue sweeper ends
// that wait (runview.RecordOrphan, failed_resumable): from then on the run
// no longer spends the key (store.Run.SpendsCredential), and the next
// admission that finds the key full evicts its entry (store.CredSlotHolderStale)
// and takes the slot.
func (a launchAttempts) requireKeptSlotGoesBackOnceTheRunStopsSpending(t *testing.T) {
	t.Helper()
	held, _ := a.requireFailedCompletionKeepsTheRunsSlots(t, completionFailures[0])
	bound, run := a.observe(t, held.ID)
	orphaned, err := runview.RecordOrphan(bound, a.runs, run, store.RunStatusFailedResumable,
		"orphaned by a runner crash or exhausted redelivery — resume to retry",
		store.RunOutcomeMeta{Code: store.FailureProcessOrphaned, Continuation: store.ContinuationFinal})
	if err != nil || !orphaned {
		t.Fatalf("the queue sweeper's flip of %s: %v, %v", held.ID, orphaned, err)
	}
	if status := a.newcomerStatus(t, "newcomer-after-the-sweep"); status != store.RunStatusQueued {
		t.Fatalf("a newcomer on the key is %s once the run that held it stopped spending, want it queued on the slot the reconcile freed", status)
	}
}

// birth is the run id and the launch of a birth of key, unkeyed when key is
// empty.
func (a launchAttempts) birth(key string) (string, runview.LaunchSpec) {
	if key == "" {
		return "unkeyed-birth", a.spec("")
	}
	return runview.SubmissionRunID(cappedTeam, key), a.spec(key)
}

// requireFailedBirthIsEnded: a birth whose publication fails is ended
// LAUNCH_FAILED and gives its slot back, keyed or not.
func (a launchAttempts) requireFailedBirthIsEnded(t *testing.T, key string) {
	t.Helper()
	id, spec := a.birth(key)
	p := a.replica()
	p.publishRun = func(context.Context, *queue.RunMessage) error {
		return errors.New("publish: the broker refused the message")
	}
	p.publishRetryDelays = []time.Duration{}
	if sub, err := p.SubmitLaunch(a.ctx, id, spec, cappedWorkflow(), &runview.CompiledSource{Hash: "hash"}); err == nil {
		t.Fatalf("a birth whose publication failed returned %+v and no error", sub)
	}
	_, r := a.observe(t, id)
	if r.Status != store.RunStatusFailed || r.FailureCode != store.FailureLaunchFailed {
		t.Fatalf("run %s is %s/%s after its publication failed, want failed/%s", id, r.Status, r.FailureCode, store.FailureLaunchFailed)
	}
	if a.holdsSlot(t) {
		t.Fatalf("run %s, ended by its launch's rollback, still holds its slot", id)
	}
	if status := a.newcomerStatus(t, "newcomer-after-"+key); status != store.RunStatusQueued {
		t.Fatalf("a newcomer on the key is %s after the failed birth, want it queued on the slot the birth gave back", status)
	}
}

// requireUnpersistedBirthGivesItsSlotBack: a birth whose persistence fails
// leaves no run, and gives back the slot its admission reserved for it, keyed
// or not.
func (a launchAttempts) requireUnpersistedBirthGivesItsSlotBack(t *testing.T, key string) {
	t.Helper()
	id, spec := a.birth(key)
	refused := store.WithLaunchPersistenceGuard(a.ctx, func(context.Context, func(context.Context) error) error {
		return errors.New("the launch's persistence guard refused the write")
	})
	if sub, err := a.replica().SubmitLaunch(refused, id, spec, cappedWorkflow(), &runview.CompiledSource{Hash: "hash"}); err == nil {
		t.Fatalf("a birth whose persistence failed returned %+v and no error", sub)
	}
	if _, _, err := store.ObserveRun(a.ctx, a.runs, id); !errors.Is(err, store.ErrRunNotFound) {
		t.Fatalf("ObserveRun %s after its persistence failed: %v, want store.ErrRunNotFound", id, err)
	}
	if a.holdsSlot(t) {
		t.Fatalf("the birth of %s, which persisted no run, still holds its slot", id)
	}
	if status := a.newcomerStatus(t, "newcomer-after-unpersisted-"+key); status != store.RunStatusQueued {
		t.Fatalf("a newcomer on the key is %s after the unpersisted birth, want it queued on the slot the birth gave back", status)
	}
}

// requireCompletionQueuesAfterTheAttemptItCompletes: a completion queues
// under the marker that retires the attempt it completes
// (store.RetiringQueuedAt: two milliseconds past the later of its own
// millisecond and that attempt's), whatever this replica's clock reads —
// here the first attempt's marker stands a second ahead of it, as another
// replica's clock may. The legacy twin mints in SubmitLaunch, the Exact one
// through store.LaunchCompletionOf: each site is pinned by this value. The
// completion's attempt is its submission's.
func (a launchAttempts) requireCompletionQueuesAfterTheAttemptItCompletes(t *testing.T) {
	t.Helper()
	const key = "completed-after-a-clock-ahead"
	id := runview.SubmissionRunID(cappedTeam, key)
	if sub, err := a.submit(a.ctx, a.replica(), key); err != nil || sub.Status != store.RunStatusQueued {
		t.Fatalf("the keyed launch: %+v, %v: want queued", sub, err)
	}
	bound, r := a.observe(t, id)
	ahead := store.QueuedFlipAt(time.Now().Add(time.Second))
	submitted := ahead
	r.QueuedAt, r.SubmissionAttemptAt = &ahead, &submitted
	if err := a.runs.SaveRun(bound, r); err != nil {
		t.Fatalf("move the first attempt's marker of %s ahead: %v", id, err)
	}
	_, first := a.observe(t, id)
	if !runview.QueuedBySubmission(first) {
		t.Fatalf("premise: run %s is not queued by its own attempt at %v", id, ahead)
	}
	if sub, err := a.submit(a.ctx, a.replica(), key); err != nil || sub.AlreadySubmitted || sub.Status != store.RunStatusQueued {
		t.Fatalf("the completion of %s: %+v, %v: want it completed queued", id, sub, err)
	}
	_, completed := a.observe(t, id)
	if want := ahead.Add(2 * time.Millisecond); completed.QueuedAt == nil || !completed.QueuedAt.Equal(want) {
		t.Fatalf("the completion of %s queued at %v, want the marker that retires the attempt it completes (%v), two milliseconds past it: %v", id, completed.QueuedAt, ahead, want)
	}
	if !runview.QueuedBySubmission(completed) {
		t.Fatalf("the completion of %s queued at %v records its submission attempt at %v, want the attempt it queued", id, completed.QueuedAt, completed.SubmissionAttemptAt)
	}
}

func rollbackOrders(t *testing.T, each func(t *testing.T, rollbackFirst bool)) {
	for _, rollbackFirst := range []bool{false, true} {
		name := "rollback after the successor's publication"
		if rollbackFirst {
			name = "rollback before the successor's publication"
		}
		t.Run(name, func(t *testing.T) { each(t, rollbackFirst) })
	}
}

func TestSupersededLaunchAttemptRollbackLeavesItsSuccessorsRun(t *testing.T) {
	rollbackOrders(t, func(t *testing.T, rollbackFirst bool) {
		filesystemLaunchAttempts(t, 1).requireSupersededRollbackLeavesTheSuccessor(t, rollbackFirst, nil)
	})
}

func TestMongoSupersededLaunchAttemptRollbackLeavesItsSuccessorsRun(t *testing.T) {
	rollbackOrders(t, func(t *testing.T, rollbackFirst bool) {
		mongoLaunchAttempts(t, 1).requireSupersededRollbackLeavesTheSuccessor(t, rollbackFirst, nil)
	})
}

func TestFailedCompletionKeepsTheSlotsOfTheRunItCompletes(t *testing.T) {
	for _, fail := range completionFailures {
		t.Run(fail.name, func(t *testing.T) {
			filesystemLaunchAttempts(t, 1).requireRedeliveryAfterFailure(t, fail)
		})
	}
}

func TestMongoFailedCompletionKeepsTheSlotsOfTheRunItCompletes(t *testing.T) {
	for _, fail := range completionFailures {
		t.Run(fail.name, func(t *testing.T) {
			mongoLaunchAttempts(t, 1).requireRedeliveryAfterFailure(t, fail)
		})
	}
}

func TestKeptCompletionSlotGoesBackOnceItsRunStopsSpending(t *testing.T) {
	filesystemLaunchAttempts(t, 1).requireKeptSlotGoesBackOnceTheRunStopsSpending(t)
}

func TestMongoKeptCompletionSlotGoesBackOnceItsRunStopsSpending(t *testing.T) {
	mongoLaunchAttempts(t, 1).requireKeptSlotGoesBackOnceTheRunStopsSpending(t)
}

func TestFailedLaunchBirthIsEndedAndGivesItsSlotBack(t *testing.T) {
	for _, key := range []string{"keyed-birth", ""} {
		t.Run("key="+key, func(t *testing.T) { filesystemLaunchAttempts(t, 1).requireFailedBirthIsEnded(t, key) })
	}
}

func TestMongoFailedLaunchBirthIsEndedAndGivesItsSlotBack(t *testing.T) {
	for _, key := range []string{"keyed-birth", ""} {
		t.Run("key="+key, func(t *testing.T) { mongoLaunchAttempts(t, 1).requireFailedBirthIsEnded(t, key) })
	}
}

func TestUnpersistedLaunchBirthGivesItsSlotBack(t *testing.T) {
	for _, key := range []string{"keyed-birth", ""} {
		t.Run("key="+key, func(t *testing.T) { filesystemLaunchAttempts(t, 1).requireUnpersistedBirthGivesItsSlotBack(t, key) })
	}
}

func TestMongoUnpersistedLaunchBirthGivesItsSlotBack(t *testing.T) {
	for _, key := range []string{"keyed-birth", ""} {
		t.Run("key="+key, func(t *testing.T) { mongoLaunchAttempts(t, 1).requireUnpersistedBirthGivesItsSlotBack(t, key) })
	}
}

func TestKeyedCompletionQueuesAfterTheAttemptItCompletes(t *testing.T) {
	filesystemLaunchAttempts(t, 1).requireCompletionQueuesAfterTheAttemptItCompletes(t)
}

func TestMongoKeyedCompletionQueuesAfterTheAttemptItCompletes(t *testing.T) {
	mongoLaunchAttempts(t, 1).requireCompletionQueuesAfterTheAttemptItCompletes(t)
}

func publishedHolds(t *testing.T, broker *gatedBroker) []store.CapacityHold {
	t.Helper()
	msgs := broker.messages()
	if len(msgs) != 1 || msgs[0].Capacity == nil || len(msgs[0].Capacity.Holds) != 1 {
		t.Fatal("expected one published capacity hold")
	}
	return msgs[0].Capacity.Holds
}

func (a launchAttempts) requireRedeliveryAfterFailure(t *testing.T, fail completionFailure) {
	t.Helper()
	run, holds := a.requireFailedCompletionKeepsTheRunsSlots(t, fail)
	bound, r := a.observe(t, run.ID)
	changed, err := runview.RecordOrphan(bound, a.runs, r, store.RunStatusFailedResumable, "interrupted", store.RunOutcomeMeta{Code: store.FailureProcessOrphaned, Continuation: store.ContinuationFinal})
	if err != nil || !changed {
		t.Fatalf("park before redelivery: %v, %v", changed, err)
	}
	entry, err := store.EnterCapacityTransit(bound, store.AsCapacityTransitStore(a.runs), store.AsCredSlotStore(a.runs), run.ID, holds, store.CapacityTransit{Until: store.TransitInstant(time.Now().Add(time.Minute))})
	if err != nil || !entry.Started || entry.Lost != "" || len(entry.Held) != 1 {
		t.Fatalf("redelivery failed to retain the published hold: %+v, %v", entry, err)
	}
}

func (a launchAttempts) requireTwinBirthKeepsSlot(t *testing.T) {
	const key = "twin-birth"
	id := runview.SubmissionRunID(cappedTeam, key)
	broker := newGatedBroker(nil)
	close(broker.release)
	// The loser has already observed absence when the winner publishes.
	loser := a.replica()
	gate := &beforeReservation{refusingKeyLedger: refusingKeyLedger{RunStore: loser.store, ledger: store.AsCredSlotStore(loser.store)}, before: func() {
		if sub, err := a.submit(a.ctx, a.gatedReplica(broker), key); err != nil || sub.Status != store.RunStatusQueued {
			t.Fatalf("winner: %+v %v", sub, err)
		}
	}}
	loser.store = gate
	refused := errors.New("losing birth refused")
	ctx := store.WithLaunchPersistenceGuard(a.ctx, func(context.Context, func(context.Context) error) error { return refused })
	if _, err := a.submit(ctx, loser, key); !errors.Is(err, refused) {
		t.Fatalf("want losing birth refused, got %v", err)
	}
	if !a.holdsSlot(t) {
		t.Fatal("losing birth released the winner's slot")
	}
	h := publishedHolds(t, broker)[0]
	if re, err := store.AsCredSlotStore(a.runs).ReassertCredSlot(a.ctx, h.Subject, id, h.Token); err != nil || !re.Held {
		t.Fatalf("published admission no longer holds the slot: %+v, %v", re, err)
	}
}

type beforeReservation struct {
	refusingKeyLedger
	before func()
}

func (s *beforeReservation) ReserveCredSlot(ctx context.Context, fp, id string, max int) (store.CredSlotAdmission, error) {
	s.before()
	return s.ledger.ReserveCredSlot(ctx, fp, id, max)
}
func TestTwinBirthKeepsSlot(t *testing.T) {
	filesystemLaunchAttempts(t, 1).requireTwinBirthKeepsSlot(t)
}
func TestMongoTwinBirthKeepsSlot(t *testing.T) {
	mongoLaunchAttempts(t, 1).requireTwinBirthKeepsSlot(t)
}

// Both replicas see no run. The inner attempt borrows the outer admission,
// then neither persists. No run remains to spend the slot.
func (a launchAttempts) requireBothBirthsRefused(t *testing.T) {
	t.Helper()
	const key = "both-refused"
	refused := errors.New("birth refused")
	reject := store.WithLaunchPersistenceGuard(a.ctx, func(context.Context, func(context.Context) error) error { return refused })
	outer := store.WithLaunchPersistenceGuard(a.ctx, func(context.Context, func(context.Context) error) error {
		if _, err := a.submit(reject, a.replica(), key); !errors.Is(err, refused) {
			t.Fatalf("inner birth: %v", err)
		}
		return refused
	})
	if _, err := a.submit(outer, a.replica(), key); !errors.Is(err, refused) {
		t.Fatalf("outer birth: %v", err)
	}
	if a.holdsSlot(t) {
		t.Fatal("both births refused but the admission remains")
	}
	if status := a.newcomerStatus(t, "after-two-refusals"); status != store.RunStatusQueued {
		t.Fatalf("newcomer: %s, want queued", status)
	}
}
func TestBothBirthsRefused(t *testing.T)      { filesystemLaunchAttempts(t, 1).requireBothBirthsRefused(t) }
func TestMongoBothBirthsRefused(t *testing.T) { mongoLaunchAttempts(t, 1).requireBothBirthsRefused(t) }
