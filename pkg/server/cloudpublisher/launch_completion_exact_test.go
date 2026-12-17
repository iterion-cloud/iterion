//go:build iterion_exact

package cloudpublisher

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/queue"
	"github.com/iterion-cloud/iterion/pkg/runview"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// The tests of this file hold the process-wide exact-births grant: none calls
// t.Parallel (storetest.GrantExactBirths).

// ADR-181 D3, "a completion never mints" (Exact P8c): the next submission of
// a key whose launch was born Exact × Incarnation, and is still queued by its
// own attempt, completes that run as a new attempt over its incarnation
// (launchBirth.complete). The run keeps its birth identity, format, protocol,
// epoch and creation instant; the version the publisher read is the write's
// precondition, so of two concurrent completions one wins and the other is
// refused, typed, writing nothing.

// launchMessages records every queue message a scenario's publishers emit.
type launchMessages struct {
	mu   sync.Mutex
	msgs []queue.RunMessage
}

func (m *launchMessages) publish(_ context.Context, msg *queue.RunMessage) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.msgs = append(m.msgs, *msg)
	return nil
}

// of returns the messages published for run id, in order.
func (m *launchMessages) of(id string) []queue.RunMessage {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []queue.RunMessage
	for _, msg := range m.msgs {
		if msg.RunID == id {
			out = append(out, msg)
		}
	}
	return out
}

// exactCompletion is the scenario on one run store whose birth policy is
// exact, with a team key capped at the fixture's max.
type exactCompletion struct {
	ctx      context.Context
	runs     store.RunStore
	keys     *secrets.MemoryApiKeyStore
	keyID    string
	messages *launchMessages
	// replica is one publisher over the store, publishing into messages.
	replica func() *Publisher
	// stored is the document the store holds for run id, as its bytes.
	stored func(t *testing.T, id string) string
	// retryArmed reports whether run id's retry is armed.
	retryArmed func(t *testing.T, id string) bool
}

func exactCompletionOnFilesystem(t *testing.T, max int) (exactCompletion, *saveCountingSpy) {
	t.Helper()
	f, s := exactCappedFixture(t, max)
	root := f.spy.RunStore.(*store.FilesystemRunStore).Root()
	msgs := &launchMessages{}
	return exactCompletion{
		ctx: f.ctx, runs: s, keys: f.keys, keyID: f.keyID, messages: msgs,
		replica: func() *Publisher {
			p := exactPublisher(f, s)
			p.publishRun = msgs.publish
			return p
		},
		stored: func(t *testing.T, id string) string {
			t.Helper()
			raw, err := os.ReadFile(filepath.Join(root, "runs", id, "run.json"))
			if err != nil {
				t.Fatal(err)
			}
			return string(raw)
		},
		retryArmed: func(t *testing.T, id string) bool {
			armed, ok := f.spy.armedFor(id)
			return ok && armed.reason == store.RetryReasonCredSlot
		},
	}, s
}

func exactCompletionOnMongo(t *testing.T, max int) exactCompletion {
	t.Helper()
	f := newExactMongoFixture(t, max)
	msgs := &launchMessages{}
	c := exactCompletion{
		ctx: f.ctx, runs: f.rst, keys: f.keys, keyID: f.keyID, messages: msgs,
		replica: func() *Publisher {
			p := f.publisher()
			p.publishRun = msgs.publish
			return p
		},
		stored: func(t *testing.T, id string) string {
			t.Helper()
			raw, err := f.rst.DB().Collection("runs").FindOne(f.ctx, map[string]any{"_id": id}).Raw()
			if err != nil {
				t.Fatal(err)
			}
			return raw.String()
		},
	}
	c.retryArmed = func(t *testing.T, id string) bool {
		_, r := c.observe(t, id)
		return r.RetryState != nil && r.RetryState.RetryAfter != nil && r.RetryState.Reason == store.RetryReasonCredSlot
	}
	return c
}

func (c exactCompletion) submit(ctx context.Context, p *Publisher, key string) (runview.LaunchSubmission, error) {
	spec := goldenLaunchSpec()
	spec.SubmissionKey = key
	spec.KeyOverrides = map[string]string{"anthropic": c.keyID}
	return p.SubmitLaunch(ctx, runview.SubmissionRunID(cappedTeam, key), spec, cappedWorkflow(), &runview.CompiledSource{Hash: "hash"})
}

// observe reads run id through store.ObserveRun and returns it with the
// context bound to it.
func (c exactCompletion) observe(t *testing.T, id string) (context.Context, *store.Run) {
	t.Helper()
	bound, r, err := store.ObserveRun(c.ctx, c.runs, id)
	if err != nil {
		t.Fatalf("ObserveRun %s: %v", id, err)
	}
	return bound, r
}

// launchKeyed launches key, queued and published, and returns its run born
// Exact × Incarnation.
func (c exactCompletion) launchKeyed(t *testing.T, key string) *store.Run {
	t.Helper()
	if sub, err := c.submit(c.ctx, c.replica(), key); err != nil || sub.Status != store.RunStatusQueued {
		t.Fatalf("the keyed launch %q: %+v, %v: want queued", key, sub, err)
	}
	_, born := c.observe(t, runview.SubmissionRunID(cappedTeam, key))
	requireBornExact(t, born)
	pastInstant(t, *born.QueuedAt)
	return born
}

// pastInstant returns once the wall clock reads a millisecond after at: a
// completion made from then on is queued after at on every store, Mongo
// keeping a datetime to the millisecond.
func pastInstant(t *testing.T, at time.Time) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for !time.Now().UTC().Truncate(time.Millisecond).After(at) {
		if time.Now().After(deadline) {
			t.Fatalf("the wall clock never passed %v", at)
		}
		time.Sleep(100 * time.Microsecond)
	}
}

// requireIncarnationKept fails unless r keeps what born's birth minted: its
// birth identity, format, protocol and creation instant.
func requireIncarnationKept(t *testing.T, r, born *store.Run) {
	t.Helper()
	if r.BirthID != born.BirthID || r.FormatVersion != born.FormatVersion || r.DataProtocol != born.DataProtocol || !r.CreatedAt.Equal(born.CreatedAt) {
		t.Fatalf("run %s is birth %q, format %d × protocol %d, created %v: want its birth's %q, %d × %d, %v", r.ID, r.BirthID, r.FormatVersion, r.DataProtocol, r.CreatedAt, born.BirthID, born.FormatVersion, born.DataProtocol, born.CreatedAt)
	}
}

// requireCompletedOnce fails unless r is born's run completed once, queued:
// the incarnation and the execution epoch kept, the next version, queued anew
// by the completion's attempt.
func requireCompletedOnce(t *testing.T, r, born *store.Run) {
	t.Helper()
	requireIncarnationKept(t, r, born)
	if r.ExecutionEpoch != born.ExecutionEpoch {
		t.Fatalf("run %s holds epoch %q after its completion, want its birth's %q", r.ID, r.ExecutionEpoch, born.ExecutionEpoch)
	}
	if r.Status != store.RunStatusQueued || r.CASVersion != born.CASVersion+1 || !r.QueuedAt.After(*born.QueuedAt) || !runview.QueuedBySubmission(r) {
		t.Fatalf("run %s is %s at version %d, queued %v: want queued at version %d by its completion's attempt, after %v", r.ID, r.Status, r.CASVersion, r.QueuedAt, born.CASVersion+1, born.QueuedAt)
	}
}

// requireCompletionKeepsTheIncarnation completes a keyed launch still queued
// by its own attempt: the run is completed once, its completion published
// under an attempt of its own, and only that attempt is executable.
func (c exactCompletion) requireCompletionKeepsTheIncarnation(t *testing.T) {
	t.Helper()
	born := c.launchKeyed(t, "completed")
	id := born.ID
	sub, err := c.submit(c.ctx, c.replica(), "completed")
	if err != nil || sub.AlreadySubmitted || sub.Status != store.RunStatusQueued {
		t.Fatalf("the completion of %s: %+v, %v: want it completed queued", id, sub, err)
	}
	bound, completed := c.observe(t, id)
	requireCompletedOnce(t, completed, born)
	msgs := c.messages.of(id)
	if len(msgs) != 2 || msgs[0].LaunchAttempt != "" || !sameAttempt(msgs[1].LaunchAttempt, *completed.QueuedAt) {
		t.Fatalf("published %d messages for %s, want the birth's and the completion's under its attempt %v", len(msgs), id, completed.QueuedAt)
	}
	claimer := store.AsQueuedAttemptClaimer(c.runs)
	if claimer == nil {
		t.Fatal("the scenario's store claims no queued attempt")
	}
	for i, wantClaimed := range []bool{false, true} {
		published, err := time.Parse(time.RFC3339Nano, msgs[i].PublishedAtRFC)
		if err != nil {
			t.Fatal(err)
		}
		claimed, err := claimer.ClaimQueuedRunIfAttempt(bound, id, published)
		if err != nil || claimed != wantClaimed {
			t.Fatalf("a runner's claim of %s for message %d: %v, %v: want claimed=%v (only the completion's attempt is executable)", id, i, claimed, err, wantClaimed)
		}
	}
}

// sameAttempt reports whether the message attempt identity names queuedAt,
// the run's queued instant as its store reads it back: Mongo keeps a
// datetime to the millisecond.
func sameAttempt(attempt string, queuedAt time.Time) bool {
	at, err := time.Parse(time.RFC3339Nano, attempt)
	return err == nil && at.Truncate(time.Millisecond).Equal(queuedAt.Truncate(time.Millisecond))
}

// heldSubmission is a keyed submission running in its own goroutine, held
// at its persistence guard until released: it read the run and sealed its
// write before the guard.
type heldSubmission struct {
	reached, release, done chan struct{}
	sub                    runview.LaunchSubmission
	err                    error
}

func (c exactCompletion) holdSubmission(t *testing.T, key string) *heldSubmission {
	t.Helper()
	h := &heldSubmission{reached: make(chan struct{}), release: make(chan struct{}), done: make(chan struct{})}
	guarded := store.WithLaunchPersistenceGuard(c.ctx, func(gctx context.Context, write func(context.Context) error) error {
		close(h.reached)
		<-h.release
		return write(gctx)
	})
	p := c.replica()
	go func() {
		defer close(h.done)
		h.sub, h.err = c.submit(guarded, p, key)
	}()
	waitClosed(t, h.reached, "the submission's persistence guard")
	return h
}

// finish releases h and waits for its end.
func (h *heldSubmission) finish(t *testing.T) {
	t.Helper()
	close(h.release)
	waitClosed(t, h.done, "the held submission's end")
}

func waitClosed(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(30 * time.Second):
		t.Fatalf("%s was never reached", what)
	}
}

// requireOneOfTwoCompletionsWins runs two completions of one keyed run
// concurrently: both read it at one version and seal their write, held at
// their persistence guard, then one is released, then the other. The first
// released wins; the second is refused with store.ErrRunConflict, and writes
// nothing: the run stays as the winner wrote it, not ended, and no queue
// message is published for it. firstWins picks which of the two, by order of
// start, is released first: the verdict never depends on which read first.
func (c exactCompletion) requireOneOfTwoCompletionsWins(t *testing.T, firstWins bool) {
	t.Helper()
	born := c.launchKeyed(t, "raced")
	id := born.ID
	first := c.holdSubmission(t, "raced")
	second := c.holdSubmission(t, "raced")
	winner, loser := first, second
	if !firstWins {
		winner, loser = second, first
	}
	winner.finish(t)
	if winner.err != nil || winner.sub.AlreadySubmitted || winner.sub.Status != store.RunStatusQueued {
		t.Fatalf("the completion released first: %+v, %v: want it completed queued", winner.sub, winner.err)
	}
	won, messages := c.stored(t, id), len(c.messages.of(id))
	loser.finish(t)
	if !errors.Is(loser.err, store.ErrRunConflict) {
		t.Fatalf("the completion released second, sealed on the read the first completion moved past: %+v, %v: want store.ErrRunConflict", loser.sub, loser.err)
	}
	if after := c.stored(t, id); after != won {
		t.Fatalf("the refused completion wrote to the run:\n%s\nwant the winner's:\n%s", after, won)
	}
	if n := len(c.messages.of(id)); n != messages {
		t.Fatalf("the refused completion published %d queue messages, want none", n-messages)
	}
	_, r := c.observe(t, id)
	requireCompletedOnce(t, r, born)
}

// requireParkedCompletionKeepsTheIncarnation completes a keyed launch whose
// key's cap fell below the runs holding it: the completion's admission parks
// it, and the parked run keeps its incarnation, its retry armed, nothing
// published for that attempt.
func (c exactCompletion) requireParkedCompletionKeepsTheIncarnation(t *testing.T) (parked, born *store.Run) {
	t.Helper()
	c.launchKeyed(t, "holder")
	born = c.launchKeyed(t, "parked")
	id := born.ID
	lowerCappedKey(t, c.ctx, c.keys, c.keyID, 1)
	sub, err := c.submit(c.ctx, c.replica(), "parked")
	if err != nil || sub.AlreadySubmitted || sub.Status != store.RunStatusFailedResumable || sub.FailureCode != store.FailureCredSlotWait {
		t.Fatalf("the completion of %s on a key whose cap fell below its holders: %+v, %v: want it parked, failed_resumable/%s", id, sub, err, store.FailureCredSlotWait)
	}
	_, parked = c.observe(t, id)
	requireIncarnationKept(t, parked, born)
	if parked.Status != store.RunStatusFailedResumable || parked.FailureCode != store.FailureCredSlotWait || !parked.QueuedAt.After(*born.QueuedAt) {
		t.Fatalf("run %s reads %s/%s queued %v, want failed_resumable/%s queued by its completion's attempt, after %v", id, parked.Status, parked.FailureCode, parked.QueuedAt, store.FailureCredSlotWait, born.QueuedAt)
	}
	if !c.retryArmed(t, id) {
		t.Fatalf("the parked completion of %s has no credential-slot retry armed", id)
	}
	if n := len(c.messages.of(id)); n != 1 {
		t.Fatalf("published %d messages for %s, want only its birth's", n, id)
	}
	return parked, born
}

// TestAnExactCompletionKeepsItsIncarnation on a filesystem store whose birth
// policy is exact: the completion makes no whole-document save.
func TestAnExactCompletionKeepsItsIncarnation(t *testing.T) {
	c, s := exactCompletionOnFilesystem(t, 2)
	c.requireCompletionKeepsTheIncarnation(t)
	if n := s.savesSeen(); n != 0 {
		t.Fatalf("the launch and its completion made %d whole-document saves, want none", n)
	}
}

func TestMongoExactCompletionKeepsItsIncarnation(t *testing.T) {
	exactCompletionOnMongo(t, 2).requireCompletionKeepsTheIncarnation(t)
}

func TestOneOfTwoConcurrentExactCompletionsWins(t *testing.T) {
	for _, firstWins := range []bool{true, false} {
		t.Run(map[bool]string{true: "first released first", false: "second released first"}[firstWins], func(t *testing.T) {
			c, _ := exactCompletionOnFilesystem(t, 2)
			c.requireOneOfTwoCompletionsWins(t, firstWins)
		})
	}
}

func TestMongoOneOfTwoConcurrentExactCompletionsWins(t *testing.T) {
	for _, firstWins := range []bool{true, false} {
		t.Run(map[bool]string{true: "first released first", false: "second released first"}[firstWins], func(t *testing.T) {
			exactCompletionOnMongo(t, 2).requireOneOfTwoCompletionsWins(t, firstWins)
		})
	}
}

// TestAnExactCompletionItsRunRefusesHasNoAdmissionEffect: the submission of a
// key whose run, still queued by its own attempt, holds another write-once
// launch value (the lane's forge provider) is refused at phase 0
// (store.CheckLaunchCompletion), before its admission: no credential sealed
// or recorded as used, no queue message, nothing the run store holds moved,
// and the slot the run's first attempt holds of its capped key still held.
func TestAnExactCompletionItsRunRefusesHasNoAdmissionEffect(t *testing.T) {
	f, s := exactCappedFixture(t, 1)
	root := f.spy.RunStore.(*store.FilesystemRunStore).Root()
	id := runview.SubmissionRunID(cappedTeam, "restated")
	submit := func(p *Publisher, forge string) (runview.LaunchSubmission, error) {
		spec := goldenLaunchSpec()
		spec.SubmissionKey = "restated"
		spec.KeyOverrides = map[string]string{"anthropic": f.keyID}
		spec.CloneForgeProvider = forge
		return p.SubmitLaunch(f.ctx, id, spec, cappedWorkflow(), &runview.CompiledSource{Hash: "hash"})
	}
	if sub, err := submit(exactPublisher(f, s), "github"); err != nil || sub.Status != store.RunStatusQueued {
		t.Fatalf("the keyed launch: %+v, %v: want queued", sub, err)
	}
	born := loadExact(t, f, id)
	requireBornExact(t, born)
	pastInstant(t, *born.QueuedAt)
	holders := store.AsCredSlotHoldersReader(s)
	if holders == nil {
		t.Fatal("the scenario's store reads no credential-slot holders")
	}
	held := func() bool {
		t.Helper()
		has, err := holders.HasCredSlotHolders(f.ctx, cappedFP)
		if err != nil {
			t.Fatalf("read the holders of the capped key: %v", err)
		}
		return has
	}
	if !held() {
		t.Fatal("the keyed launch holds no slot of its capped key")
	}

	p := exactPublisher(f, s)
	w := installReplayTripwire(t, p)
	before, messages := filesystemDigest(t, root)+"\n"+retrySpyDigest(f.spy), len(f.published.ids())
	w.arm()
	sub, err := submit(p, "gitlab")
	seen := w.disarm()
	if !errors.Is(err, store.ErrRunLaunchPreimage) {
		t.Fatalf("the submission of %s stating another forge provider than its run holds (%q): %+v, %v: want store.ErrRunLaunchPreimage", id, born.CloneForgeProvider, sub, err)
	}
	if !held() {
		t.Fatalf("the refused completion gave back the slot run %s's first attempt holds, the run still queued", id)
	}
	if len(seen) != 0 {
		t.Fatalf("the refused completion wrote %d times before it was refused: %v", len(seen), seen)
	}
	if after := filesystemDigest(t, root) + "\n" + retrySpyDigest(f.spy); after != before {
		t.Fatalf("the refused completion moved what the run store holds:\nbefore:\n%s\nafter:\n%s", before, after)
	}
	if n := len(f.published.ids()); n != messages {
		t.Fatalf("the refused completion published %d queue messages, want none", n-messages)
	}
	if r := loadExact(t, f, id); r.CASVersion != born.CASVersion || !runview.QueuedBySubmission(r) {
		t.Fatalf("run %s is %s at version %d after the refused completion, want it queued by its first attempt at version %d", id, r.Status, r.CASVersion, born.CASVersion)
	}
}

// TestAnExactCompletionThatParksKeepsItsIncarnation on a filesystem store,
// which hosts no capacity park: the run is completed queued, then parked by
// the granular writers (parkQueuedLaunch), its status write a transition of
// its own.
func TestAnExactCompletionThatParksKeepsItsIncarnation(t *testing.T) {
	c, s := exactCompletionOnFilesystem(t, 2)
	parked, born := c.requireParkedCompletionKeepsTheIncarnation(t)
	if parked.CASVersion != born.CASVersion+2 {
		t.Fatalf("the parked completion is at version %d, want %d: the completion's write, then the park's", parked.CASVersion, born.CASVersion+2)
	}
	if n := s.savesSeen(); n != 0 {
		t.Fatalf("the launches and the parked completion made %d whole-document saves, want none", n)
	}
}

// TestMongoExactCompletionThatParksKeepsItsIncarnation: on Mongo the park
// shares the completion's one write, which keeps the execution epoch too.
func TestMongoExactCompletionThatParksKeepsItsIncarnation(t *testing.T) {
	parked, born := exactCompletionOnMongo(t, 2).requireParkedCompletionKeepsTheIncarnation(t)
	if parked.CASVersion != born.CASVersion+1 || parked.ExecutionEpoch != born.ExecutionEpoch {
		t.Fatalf("the parked completion is at version %d, epoch %q: want version %d, its birth's epoch %q, by its one write", parked.CASVersion, parked.ExecutionEpoch, born.CASVersion+1, born.ExecutionEpoch)
	}
}
