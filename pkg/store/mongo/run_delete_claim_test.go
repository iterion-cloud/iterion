package mongo

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	drivermongo "go.mongodb.org/mongo-driver/v2/mongo"

	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/blob"
	"github.com/iterion-cloud/iterion/pkg/store/storetest"
)

// ageStoppedTombstone dates a stopped deletion's tombstone two days back: a
// deletion that stopped days ago carries that old deleted_at, and an
// ordinary retention cutoff lets the prune reap it once it completes.
func ageStoppedTombstone(t *testing.T, s *Store, ctx context.Context, id string) {
	t.Helper()
	aged := time.Now().UTC().Add(-48 * time.Hour).Truncate(time.Millisecond)
	if _, err := s.runs.UpdateOne(ctx, bson.M{"_id": id}, bson.M{"$set": bson.M{"deleted_at": aged, "updated_at": aged}}); err != nil {
		t.Fatalf("fixture: age the pending tombstone of %s: %v", id, err)
	}
}

// cleanupClaim reads the claim the tombstone of id records: the instant its
// holder took it, the instant it was last kept, and whether one stands.
func cleanupClaim(t *testing.T, s *Store, ctx context.Context, id string) (time.Time, time.Time, bool) {
	t.Helper()
	raw, err := s.runs.FindOne(ctx, bson.M{"_id": id}).Raw()
	if err != nil {
		t.Fatal(err)
	}
	takenField, keptField := raw.Lookup(valueCleanupClaimedAtField), raw.Lookup(valueCleanupRenewedAtField)
	if takenField.Type == 0 && keptField.Type == 0 {
		return time.Time{}, time.Time{}, false
	}
	taken, _ := takenField.TimeOK()
	kept, _ := keptField.TimeOK()
	return taken, kept, true
}

// stageClaimKept rewrites the instant the claim under id was last kept at:
// a holder whose keeping stopped at at leaves it there. The claim's identity
// stands as it was.
func stageClaimKept(t *testing.T, s *Store, ctx context.Context, id string, at time.Time) time.Time {
	t.Helper()
	at = at.UTC().Truncate(time.Millisecond)
	if _, err := s.runs.UpdateOne(ctx, bson.M{"_id": id}, bson.M{"$set": bson.M{valueCleanupRenewedAtField: at}}); err != nil {
		t.Fatalf("fixture: stage the kept instant of the claim of %s: %v", id, err)
	}
	return at
}

// stageCleanupClaim writes the cleanup claim of id's pending tombstone as a
// call that took it at at and kept it never since leaves it: both instants
// dated at. It answers the instant it wrote.
func stageCleanupClaim(t *testing.T, s *Store, ctx context.Context, id string, at time.Time) time.Time {
	t.Helper()
	at = at.UTC().Truncate(time.Millisecond)
	if _, err := s.runs.UpdateOne(ctx, bson.M{"_id": id}, bson.M{"$set": bson.M{valueCleanupClaimedAtField: at, valueCleanupRenewedAtField: at}}); err != nil {
		t.Fatalf("fixture: stage the cleanup claim of %s: %v", id, err)
	}
	return at
}

// requireNoCleanupClaim fails when a cleanup claim stands under id.
func requireNoCleanupClaim(t *testing.T, s *Store, ctx context.Context, id string) {
	t.Helper()
	if taken, kept, stands := cleanupClaim(t, s, ctx, id); stands {
		t.Fatalf("a cleanup claim taken at %s and kept at %s stands under %s, want none", taken, kept, id)
	}
}

// requireCleanupClaim fails unless the cleanup claim under id was taken at
// at and kept at no other instant.
func requireCleanupClaim(t *testing.T, s *Store, ctx context.Context, id string, at time.Time) {
	t.Helper()
	requireCleanupClaimKept(t, s, ctx, id, at, at)
}

// requireCleanupClaimKept fails unless the cleanup claim under id was taken
// at taken and last kept at kept.
func requireCleanupClaimKept(t *testing.T, s *Store, ctx context.Context, id string, taken, kept time.Time) {
	t.Helper()
	gotTaken, gotKept, stands := cleanupClaim(t, s, ctx, id)
	if !stands || !gotTaken.Equal(taken) || !gotKept.Equal(kept) {
		t.Fatalf("the cleanup claim under %s = (taken %v, kept %v, stands %v), want taken %s and kept %s", id, gotTaken, gotKept, stands, taken, kept)
	}
}

// until waits, for at most half a minute, for what to hold, reading the
// store every few milliseconds; it fails the test naming what otherwise.
func until(t *testing.T, what string, holds func() bool) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for !holds() {
		if time.Now().After(deadline) {
			t.Fatalf("%s: not observed within 30s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

type claimSweepCallerKey struct{}

// claimSweepBlob is the blob of a legacy deletion with its first sweep (the
// artifacts namespace) observed per caller: the tag the caller's context
// carries (claimSweepCallerKey). Each arrival is announced and counted; a
// caller the test holds (hold) waits at its sweep until the test releases
// it (release).
type claimSweepBlob struct {
	*inMemoryBlob
	mu        sync.Mutex
	holds     map[int]chan struct{}
	released  map[int]bool
	cancelled map[int]bool
	sweeps    map[int]int
	arrived   chan int
}

func newClaimSweepBlob(real *inMemoryBlob) *claimSweepBlob {
	return &claimSweepBlob{inMemoryBlob: real, holds: map[int]chan struct{}{}, released: map[int]bool{}, cancelled: map[int]bool{}, sweeps: map[int]int{}, arrived: make(chan int, 32)}
}

func (b *claimSweepBlob) DeleteRun(ctx context.Context, runID string) error {
	caller, _ := ctx.Value(claimSweepCallerKey{}).(int)
	b.mu.Lock()
	b.sweeps[caller]++
	var gate chan struct{}
	if _, held := b.holds[caller]; held && !b.released[caller] {
		gate = b.holds[caller]
		if gate == nil {
			gate = make(chan struct{})
			b.holds[caller] = gate
		}
	}
	b.mu.Unlock()
	b.arrived <- caller
	if gate != nil {
		select {
		case <-ctx.Done():
			// The caller's context is gone while it is held: recorded, and
			// the caller stays held until its release.
			b.mu.Lock()
			b.cancelled[caller] = true
			b.mu.Unlock()
			<-gate
		case <-gate:
		}
	}
	return b.inMemoryBlob.DeleteRun(ctx, runID)
}

// contextCancelled answers whether the context caller sweeps under was
// done while the blob held it.
func (b *claimSweepBlob) contextCancelled(caller int) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.cancelled[caller]
}

// hold has caller wait at its sweep until release.
func (b *claimSweepBlob) hold(caller int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.holds[caller] = nil
}

// release lets caller past its sweep, now or when it arrives.
func (b *claimSweepBlob) release(caller int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.released[caller] = true
	if gate := b.holds[caller]; gate != nil {
		close(gate)
		b.holds[caller] = nil
	}
}

func (b *claimSweepBlob) sweepCount(caller int) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.sweeps[caller]
}

func (b *claimSweepBlob) totalSweeps() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := 0
	for _, c := range b.sweeps {
		n += c
	}
	return n
}

// requireNoSweep fails when any caller reached the blob's sweep.
func (b *claimSweepBlob) requireNoSweep(t *testing.T, what string) {
	t.Helper()
	if n := b.totalSweeps(); n != 0 {
		t.Fatalf("%s reached %d blob sweep(s), want none", what, n)
	}
}

// decidedDeleteOutcome is one DeleteDecidedRun call's answer.
type decidedDeleteOutcome struct {
	finished bool
	err      error
}

// requireFinished fails unless the call finished the deletion.
func (o decidedDeleteOutcome) requireFinished(t *testing.T, what string) {
	t.Helper()
	if o.err != nil || !o.finished {
		t.Fatalf("%s = (finished=%v, err=%v), want it finished", what, o.finished, o.err)
	}
}

// requireHeld fails unless the call reports a cleanup another call holds.
func (o decidedDeleteOutcome) requireHeld(t *testing.T, what string) {
	t.Helper()
	if o.finished || !errors.Is(o.err, store.ErrRunDeletionHeld) {
		t.Fatalf("%s = (finished=%v, err=%v), want (false, a refusal naming the held cleanup)", what, o.finished, o.err)
	}
}

// bearSuccessorUnderReapedID prunes id's completed tombstone with an ordinary
// retention cutoff and births a run under the ID, with an event and an
// artifact: what a prune and a launch do after a deletion completes.
func bearSuccessorUnderReapedID(t *testing.T, s *Store, ctx context.Context, id string) {
	t.Helper()
	reaped, err := s.PruneDeletionMarkers(ctx, time.Now().UTC().Add(-24*time.Hour))
	if err != nil || reaped != 1 {
		t.Fatalf("fixture: PruneDeletionMarkers = (%d, %v), want the one tombstone reaped", reaped, err)
	}
	if _, err := s.CreateRun(ctx, id, storetest.SuccessorWorkflow, nil); err != nil {
		t.Fatalf("fixture: the birth under the reaped ID: %v", err)
	}
	if _, err := s.AppendEvent(ctx, id, store.Event{Type: store.EventNodeStarted, Timestamp: time.Now().UTC()}); err != nil {
		t.Fatalf("fixture: the successor's event: %v", err)
	}
	if err := s.WriteArtifact(ctx, &store.Artifact{RunID: id, NodeID: "node", Version: 1, Data: map[string]any{"v": "successor"}}); err != nil {
		t.Fatalf("fixture: the successor's artifact: %v", err)
	}
	if _, err := s.LoadArtifact(ctx, id, "node", 1); err != nil {
		t.Fatalf("fixture: the successor's artifact does not load before the duplicate's sweep: %v", err)
	}
}

// TestDecidedDeleteMongoConcurrentDuplicateSweepsNothing: two decided
// deletes meet one stopped deletion. The first claims the pending cleanup in
// its deciding transaction and sweeps; the second, arriving while the first
// sweeps, meets that live claim: it sweeps nothing and answers the held
// cleanup. The first completes, the prune reaps the tombstone and a
// successor is born under the ID. A duplicate still sweeping there would
// empty the successor's objects, keyed by run ID alone: the successor keeps
// its document, its event and its artifact.
func TestDecidedDeleteMongoConcurrentDuplicateSweepsNothing(t *testing.T) {
	s, ctx := valueFormatMongo(t, false)
	const id = "decided-concurrent"
	finishedMongoRun(t, s, ctx, id)
	stageStoppedMongoDeletion(ctx, t, s, id)
	ageStoppedTombstone(t, s, ctx, id)
	requireCleanupState(t, s, ctx, id, true)
	requireNoCleanupClaim(t, s, ctx, id)
	real, ok := s.blob.(*inMemoryBlob)
	if !ok {
		t.Fatalf("fixture: blob is %T, want *inMemoryBlob", s.blob)
	}
	probe := newClaimSweepBlob(real)
	s.blob = probe
	t.Cleanup(func() { s.blob = real })
	// Both callers are held at their sweep: a duplicate that sweeps beside
	// the holder stays there while the holder completes, the prune reaps the
	// tombstone and the successor is born.
	probe.hold(0)
	probe.hold(1)

	holder := make(chan decidedDeleteOutcome, 1)
	go func() {
		finished, err := s.DeleteDecidedRun(context.WithValue(ctx, claimSweepCallerKey{}, 0), id)
		holder <- decidedDeleteOutcome{finished: finished, err: err}
	}()
	select {
	case caller := <-probe.arrived:
		if caller != 0 {
			t.Fatalf("caller %d reached the sweep first, want the holder's alone", caller)
		}
	case <-time.After(120 * time.Second):
		t.Fatal("the holder's decided delete never reached its sweep")
	}
	claimAt, _, _ := cleanupClaim(t, s, ctx, id)

	duplicate := make(chan decidedDeleteOutcome, 1)
	go func() {
		finished, err := s.DeleteDecidedRun(context.WithValue(ctx, claimSweepCallerKey{}, 1), id)
		duplicate <- decidedDeleteOutcome{finished: finished, err: err}
	}()
	var dup decidedDeleteOutcome
	sweeping := false
	select {
	case dup = <-duplicate:
	case caller := <-probe.arrived:
		if caller != 1 {
			t.Fatalf("caller %d reached the sweep, want the duplicate's alone", caller)
		}
		sweeping = true
	case <-time.After(120 * time.Second):
		t.Fatal("the duplicate neither answered nor reached the sweep")
	}
	// Read, and judged after the harm: the claim is the holder's while it sweeps.
	at, _, stood := cleanupClaim(t, s, ctx, id)
	claimStood := stood && !claimAt.IsZero() && at.Equal(claimAt)

	probe.release(0)
	var held decidedDeleteOutcome
	select {
	case held = <-holder:
	case <-time.After(120 * time.Second):
		t.Fatal("the holder's decided delete did not return once released")
	}
	held.requireFinished(t, "the decided delete that claimed the cleanup")
	requireCleanupState(t, s, ctx, id, false)
	requireNoCleanupClaim(t, s, ctx, id)

	bearSuccessorUnderReapedID(t, s, ctx, id)

	if sweeping {
		probe.release(1)
		select {
		case dup = <-duplicate:
		case <-time.After(120 * time.Second):
			t.Fatal("the duplicate's decided delete did not return once released")
		}
	}
	if _, err := s.LoadArtifact(ctx, id, "node", 1); err != nil {
		t.Fatalf("the successor's artifact did not survive the duplicate decided delete beside its holder (finished=%v, err=%v): %v", dup.finished, dup.err, err)
	}
	// The successor's own two events: its node_started and the artifact it wrote.
	if events, err := s.LoadEvents(ctx, id); err != nil || len(events) != 2 || events[0].Type != store.EventNodeStarted || events[1].Type != store.EventArtifactWritten {
		t.Fatalf("the successor's events after the duplicate decided delete = %d, %v; want its node_started and artifact_written", len(events), err)
	}
	if sweeping {
		t.Fatalf("the duplicate decided delete swept beside its holder (finished=%v, err=%v)", dup.finished, dup.err)
	}
	dup.requireHeld(t, "the duplicate decided delete beside the holder's sweep")
	if n := probe.sweepCount(1); n != 0 {
		t.Fatalf("the duplicate made %d blob sweep(s), want none", n)
	}
	if !claimStood || claimAt.Before(time.Now().Add(-valueCleanupClaimLease)) {
		t.Fatalf("the claim under %s while the holder sweeps = %v (stood=%v), want the holder's live one", id, at, stood)
	}
}

// TestDecidedDeleteMongoTakesOverAClaimOlderThanTheLease: a holder whose
// sweep stopped with its process keeps its claim until the claim is older
// than the lease. A decided delete that meets such a claim takes the
// cleanup over and finishes the deletion; one that meets a live claim
// answers the held cleanup and sweeps nothing.
func TestDecidedDeleteMongoTakesOverAClaimOlderThanTheLease(t *testing.T) {
	s, ctx := valueFormatMongo(t, false)
	const id = "decided-taken-over"
	finishedMongoRun(t, s, ctx, id)
	stageStoppedMongoDeletion(ctx, t, s, id)
	real, ok := s.blob.(*inMemoryBlob)
	if !ok {
		t.Fatalf("fixture: blob is %T, want *inMemoryBlob", s.blob)
	}
	probe := newClaimSweepBlob(real)
	s.blob = probe
	t.Cleanup(func() { s.blob = real })

	stageCleanupClaim(t, s, ctx, id, time.Now())
	finished, err := s.DeleteDecidedRun(ctx, id)
	decidedDeleteOutcome{finished: finished, err: err}.requireHeld(t, "the decided delete under a live claim")
	probe.requireNoSweep(t, "the decided delete under a live claim")
	requireCleanupState(t, s, ctx, id, true)
	if n := eventCount(t, s, ctx, id); n != 1 {
		t.Fatalf("the refused decided delete left %d event(s) of the run, want the one it did not reach", n)
	}

	stageCleanupClaim(t, s, ctx, id, time.Now().Add(-valueCleanupClaimLease-time.Minute))
	finished, err = s.DeleteDecidedRun(ctx, id)
	decidedDeleteOutcome{finished: finished, err: err}.requireFinished(t, "the decided delete under a claim older than the lease")
	requireCleanupState(t, s, ctx, id, false)
	requireNoCleanupClaim(t, s, ctx, id)
	if n := eventCount(t, s, ctx, id); n != 0 {
		t.Fatalf("the finished deletion left %d event(s) of the run, want none", n)
	}
}

// TestDecidedDeleteMongoRefusesAClaimItCannotRead: a pending tombstone
// whose claim does not stand whole — an instant that is no date, or one of
// the two alone — is refused by name, by the decided delete and by a plain
// delete alike. Neither sweeps anything, and the claim stands as it was.
func TestDecidedDeleteMongoRefusesAClaimItCannotRead(t *testing.T) {
	const undecodable = "not a date"
	date := time.Now().UTC().Truncate(time.Millisecond)
	rows := []struct {
		name   string
		fields bson.M
	}{
		{"taken_instant_is_no_date", bson.M{valueCleanupClaimedAtField: undecodable}},
		{"kept_instant_is_no_date", bson.M{valueCleanupClaimedAtField: date, valueCleanupRenewedAtField: undecodable}},
		{"taken_instant_alone", bson.M{valueCleanupClaimedAtField: date}},
		{"kept_instant_alone", bson.M{valueCleanupRenewedAtField: date}},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			s, ctx := valueFormatMongo(t, false)
			const id = "decided-undecodable-claim"
			finishedMongoRun(t, s, ctx, id)
			stageStoppedMongoDeletion(ctx, t, s, id)
			real, ok := s.blob.(*inMemoryBlob)
			if !ok {
				t.Fatalf("fixture: blob is %T, want *inMemoryBlob", s.blob)
			}
			probe := newClaimSweepBlob(real)
			s.blob = probe
			t.Cleanup(func() { s.blob = real })
			if _, err := s.runs.UpdateOne(ctx, bson.M{"_id": id}, bson.M{"$set": row.fields}); err != nil {
				t.Fatalf("fixture: stage the claim of %s: %v", id, err)
			}
			before := rawRun(t, s, ctx, id)

			finished, err := s.DeleteDecidedRun(ctx, id)
			if finished || err == nil || !strings.Contains(err.Error(), "invalid cleanup claim") {
				t.Fatalf("the decided delete under a claim it cannot read = (%v, %v), want a refusal naming the claim", finished, err)
			}
			if err := s.DeleteRun(ctx, id); err == nil || !strings.Contains(err.Error(), "invalid cleanup claim") {
				t.Fatalf("DeleteRun under a claim it cannot read = %v, want a refusal naming the claim", err)
			}
			probe.requireNoSweep(t, "a delete under a claim it cannot read")
			requireCleanupState(t, s, ctx, id, true)
			for _, field := range []string{valueCleanupClaimedAtField, valueCleanupRenewedAtField} {
				if got, want := rawRun(t, s, ctx, id).Lookup(field), before.Lookup(field); got.String() != want.String() {
					t.Fatalf("the refused deletes rewrote %s to %s, want %s", field, got, want)
				}
			}
		})
	}
}

// TestDecidedDeleteMongoGivesItsClaimBackWhenItsSweepFails: a decided
// delete claims the cleanup, and its sweep is refused again. It answers the
// refusal and keeps no claim: the next call takes the cleanup at once,
// instead of meeting a held one until the lease ages, and finishes.
func TestDecidedDeleteMongoGivesItsClaimBackWhenItsSweepFails(t *testing.T) {
	s, ctx := valueFormatMongo(t, false)
	const id = "decided-refused-again"
	finishedMongoRun(t, s, ctx, id)
	stopped := &stoppedDeletionBlob{Client: s.blob}
	s.blob = stopped
	t.Cleanup(func() { s.blob = stopped.Client })
	stopped.refusing.Store(true)
	if err := s.DeleteRun(ctx, id); err == nil {
		t.Fatal("fixture: the delete meant to stop part-way completed")
	}
	requireCleanupState(t, s, ctx, id, true)
	requireNoCleanupClaim(t, s, ctx, id)

	stopped.refusing.Store(true)
	finished, err := s.DeleteDecidedRun(ctx, id)
	if finished || err == nil || !strings.Contains(err.Error(), "the attachment sweep was refused") {
		t.Fatalf("the decided delete whose sweep is refused again = (%v, %v), want the sweep's refusal", finished, err)
	}
	requireCleanupState(t, s, ctx, id, true)
	requireNoCleanupClaim(t, s, ctx, id)

	finished, err = s.DeleteDecidedRun(ctx, id)
	decidedDeleteOutcome{finished: finished, err: err}.requireFinished(t, "the decided delete after the refused one")
	requireCleanupState(t, s, ctx, id, false)
	requireNoCleanupClaim(t, s, ctx, id)
}

// deleteRunCallers are the two kinds of DeleteRun caller a pending cleanup
// meets: a plain one, and one bound to the run as a read door saw it live
// before its deletion stopped. Each row runs once per kind, on a fixture of
// its own, so a defect in either path reddens its own subtest.
var deleteRunCallers = []struct {
	name  string
	bound bool
}{{"plain", false}, {"bound", true}}

// deleteRunCallerContext answers the context a DeleteRun of the caller kind
// runs under on the live run id: the store's own, or bound to the run as the
// read door sees it.
func deleteRunCallerContext(t *testing.T, s *Store, ctx context.Context, id string, bound bool) context.Context {
	t.Helper()
	if !bound {
		return ctx
	}
	b, _, err := store.ObserveRun(ctx, s, id)
	if err != nil {
		t.Fatalf("fixture: the read door on the live run = %v", err)
	}
	return b
}

// stoppedDeletionFor stages, on a fresh store, a finished run whose deletion
// stopped after its tombstone transaction, its cleanup pending and
// unclaimed, and answers the context a DeleteRun of the caller kind runs
// under: the store's own, or bound to the run as the read door saw it live.
func stoppedDeletionFor(t *testing.T, id string, bound bool) (*Store, context.Context, context.Context) {
	t.Helper()
	s, ctx := valueFormatMongo(t, false)
	finishedMongoRun(t, s, ctx, id)
	caller := deleteRunCallerContext(t, s, ctx, id, bound)
	stageStoppedMongoDeletion(ctx, t, s, id)
	requireCleanupState(t, s, ctx, id, true)
	requireNoCleanupClaim(t, s, ctx, id)
	return s, ctx, caller
}

// TestDeleteRunMongoLeavesAHeldCleanupToItsHolder: a DeleteRun that meets a
// pending cleanup another call holds — plain, or bound to the run as a read
// door saw it live before the deletion stopped — sweeps nothing and answers
// store.ErrRunDeletionHeld, never the nil of a finished deletion, which its
// caller would report while the run's records still stand. It names when the
// claim was taken and the instant it lapses unless its holder keeps it: one
// lease after the holder last kept it, not after it took it. The claim, the
// cleanup state and the run's records stand as they were. The holder then
// completes under its own claim.
func TestDeleteRunMongoLeavesAHeldCleanupToItsHolder(t *testing.T) {
	for _, caller := range deleteRunCallers {
		t.Run(caller.name, func(t *testing.T) {
			const id = "decided-held"
			s, ctx, callerCtx := stoppedDeletionFor(t, id, caller.bound)
			real, ok := s.blob.(*inMemoryBlob)
			if !ok {
				t.Fatalf("fixture: blob is %T, want *inMemoryBlob", s.blob)
			}
			probe := newClaimSweepBlob(real)
			s.blob = probe
			t.Cleanup(func() { s.blob = real })
			// Taken four minutes ago and kept one minute ago: the claim is
			// live, and the two lapse instants it could be read for differ.
			held := stageCleanupClaim(t, s, ctx, id, time.Now().Add(-4*time.Minute))
			kept := stageClaimKept(t, s, ctx, id, time.Now().Add(-time.Minute))

			err := s.DeleteRun(callerCtx, id)
			if !errors.Is(err, store.ErrRunDeletionHeld) {
				t.Fatalf("the %s DeleteRun on a pending cleanup another call holds = %v, want %v: the deletion is not finished", caller.name, err, store.ErrRunDeletionHeld)
			}
			lapse := kept.Add(5 * time.Minute).UTC().Format("2006-01-02T15:04:05.000Z07:00")
			early := held.Add(5 * time.Minute).UTC().Format("2006-01-02T15:04:05.000Z07:00")
			if !strings.Contains(err.Error(), "lapses at "+lapse) || strings.Contains(err.Error(), early) {
				t.Fatalf("the %s DeleteRun's answer under a held cleanup = %q, want it to name the instant the claim lapses, %s (last kept + lease), not %s (taken + lease)", caller.name, err, lapse, early)
			}
			if since := held.UTC().Format(time.RFC3339); !strings.Contains(err.Error(), "since "+since) {
				t.Fatalf("the %s DeleteRun's answer under a held cleanup = %q, want it to name when the claim was taken, %s", caller.name, err, since)
			}
			probe.requireNoSweep(t, "DeleteRun under a held cleanup")
			requireCleanupState(t, s, ctx, id, true)
			requireCleanupClaimKept(t, s, ctx, id, held, kept)
			if n := eventCount(t, s, ctx, id); n != 1 {
				t.Fatalf("DeleteRun under a held cleanup left %d event(s) of the run, want the one it did not reach", n)
			}

			raw := rawRun(t, s, ctx, id)
			deletedAt, ok := raw.Lookup("deleted_at").TimeOK()
			if !ok {
				t.Fatalf("fixture: %s records no deleted_at (%v)", id, raw)
			}
			target := valueDeletion{Format: store.LegacyValueFormat, At: deletedAt, ClaimedAt: held}
			err = s.completeValueDeletion(ctx, id, target, func(ctx context.Context) error {
				_, err := s.events.DeleteMany(ctx, withTenantFilter(ctx, bson.M{"run_id": id}))
				return err
			})
			if err != nil {
				t.Fatalf("the holder's completion under its own claim = %v", err)
			}
			requireCleanupState(t, s, ctx, id, false)
			requireNoCleanupClaim(t, s, ctx, id)
			if n := eventCount(t, s, ctx, id); n != 0 {
				t.Fatalf("the holder's completion left %d event(s) of the run, want none", n)
			}
		})
	}
}

// claimedSweepRefusal is the store's blob with a run's attachment sweep
// refused, every call: at the refusal it reads, through during, the state
// the sweeping call left the tombstone in.
type claimedSweepRefusal struct {
	blob.Client
	during func()
}

func (b *claimedSweepRefusal) RunObjectsForFormat(int) (blob.RunObjects, error) { return b, nil }

func (b *claimedSweepRefusal) DeleteRunAttachments(context.Context, string) error {
	b.during()
	return errors.New("claimedSweepRefusal: the attachment sweep was refused")
}

// TestDeleteRunMongoGivesItsClaimBackWhenItsSweepFails: a DeleteRun — plain,
// or bound to the run as a read door saw it live — that meets the unclaimed
// pending cleanup of a stopped deletion takes its claim, and its sweep is
// refused. It answers the refusal and keeps no claim — it keeps none alive
// either — so its own retry takes the cleanup at once and finishes, instead
// of meeting a held cleanup for the lease.
func TestDeleteRunMongoGivesItsClaimBackWhenItsSweepFails(t *testing.T) {
	for _, caller := range deleteRunCallers {
		t.Run(caller.name, func(t *testing.T) {
			const id = "plain-refused-again"
			s, ctx, callerCtx := stoppedDeletionFor(t, id, caller.bound)
			claimedWhileSweeping := false
			refusing := &claimedSweepRefusal{Client: s.blob, during: func() {
				_, _, claimedWhileSweeping = cleanupClaim(t, s, ctx, id)
			}}
			real := s.blob
			s.blob = refusing
			err := s.DeleteRun(callerCtx, id)
			s.blob = real
			if err == nil || !strings.Contains(err.Error(), "the attachment sweep was refused") {
				t.Fatalf("the %s DeleteRun whose sweep is refused = %v, want the sweep's refusal", caller.name, err)
			}
			if !claimedWhileSweeping {
				t.Fatalf("fixture: the %s DeleteRun swept the pending cleanup without its claim", caller.name)
			}
			requireCleanupState(t, s, ctx, id, true)
			requireNoCleanupClaim(t, s, ctx, id)

			if err := s.DeleteRun(callerCtx, id); err != nil {
				t.Fatalf("the %s DeleteRun's own retry after its refused sweep = %v, want the deletion finished", caller.name, err)
			}
			requireCleanupState(t, s, ctx, id, false)
			requireNoCleanupClaim(t, s, ctx, id)
		})
	}
}

// TestDeleteRunMongoGivesBackItsOwnClaimOnly: a DeleteRun — plain, or bound
// to the run as a read door saw it live — takes the claim of a stopped
// deletion's pending cleanup and does not keep it alive: while it sweeps,
// its claim lapses and another call takes the cleanup over. Its
// sweep is then refused. Its give-back matches its own claim alone: the
// claim of the call that took the cleanup over stands, so no third call
// takes the cleanup from under that holder to sweep beside it.
func TestDeleteRunMongoGivesBackItsOwnClaimOnly(t *testing.T) {
	for _, caller := range deleteRunCallers {
		t.Run(caller.name, func(t *testing.T) {
			const id = "plain-taken-over"
			s, ctx, callerCtx := stoppedDeletionFor(t, id, caller.bound)
			var own, takeover time.Time
			refusing := &claimedSweepRefusal{Client: s.blob, during: func() {
				own, _, _ = cleanupClaim(t, s, ctx, id)
				// The takeover's claim, taken after this call's, displaces
				// it as a takeover writes it.
				at := time.Now().UTC().Truncate(time.Millisecond)
				if !at.After(own) {
					at = own.Add(time.Millisecond)
				}
				takeover = stageCleanupClaim(t, s, ctx, id, at)
			}}
			real := s.blob
			s.blob = refusing
			err := s.DeleteRun(callerCtx, id)
			s.blob = real
			if err == nil || !strings.Contains(err.Error(), "the attachment sweep was refused") {
				t.Fatalf("the %s DeleteRun whose sweep is refused = %v, want the sweep's refusal", caller.name, err)
			}
			if own.IsZero() {
				t.Fatalf("fixture: the %s DeleteRun swept the pending cleanup without its claim", caller.name)
			}
			requireCleanupState(t, s, ctx, id, true)
			requireCleanupClaim(t, s, ctx, id, takeover)
		})
	}
}

// TestDeleteRunMongoPlanterGivesBackNoClaim: the DeleteRun that plants a
// run's tombstone — plain, or bound to the run as a read door saw it live —
// claims nothing of its cleanup. A call arriving while it sweeps claims the
// pending cleanup, and the planter's sweep is then refused. The planter
// gives nothing back: the claim of the call beside it stands, so no third
// call takes the cleanup from under that holder to sweep beside it.
func TestDeleteRunMongoPlanterGivesBackNoClaim(t *testing.T) {
	for _, caller := range deleteRunCallers {
		t.Run(caller.name, func(t *testing.T) {
			const id = "planter-refused"
			s, ctx := valueFormatMongo(t, false)
			finishedMongoRun(t, s, ctx, id)
			callerCtx := deleteRunCallerContext(t, s, ctx, id, caller.bound)
			plantedClaimed := true
			var beside time.Time
			refusing := &claimedSweepRefusal{Client: s.blob, during: func() {
				_, _, plantedClaimed = cleanupClaim(t, s, ctx, id)
				beside = stageCleanupClaim(t, s, ctx, id, time.Now())
			}}
			real := s.blob
			s.blob = refusing
			err := s.DeleteRun(callerCtx, id)
			s.blob = real
			if err == nil || !strings.Contains(err.Error(), "the attachment sweep was refused") {
				t.Fatalf("the planting %s DeleteRun whose sweep is refused = %v, want the sweep's refusal", caller.name, err)
			}
			if plantedClaimed {
				t.Fatalf("the planting %s DeleteRun swept under a claim on the cleanup of the tombstone it planted, want none", caller.name)
			}
			requireCleanupState(t, s, ctx, id, true)
			requireCleanupClaim(t, s, ctx, id, beside)
		})
	}
}

// TestDeleteRunMongoReportsARefusedGiveBack: a DeleteRun — plain, or bound
// to the run as a read door saw it live — takes the claim of a stopped
// deletion's pending cleanup, its sweep is refused, and the store then
// refuses the write that gives the claim back. The call answers both
// refusals, the store's own error carried, never the sweep's alone: the
// claim stands as the call took it, and only the lease ages it out.
func TestDeleteRunMongoReportsARefusedGiveBack(t *testing.T) {
	for _, caller := range deleteRunCallers {
		t.Run(caller.name, func(t *testing.T) {
			const id = "plain-give-back-refused"
			s, ctx, callerCtx := stoppedDeletionFor(t, id, caller.bound)
			validate := func(rule bson.M) error {
				return s.db.RunCommand(ctx, bson.D{{Key: "collMod", Value: colRuns}, {Key: "validator", Value: rule}}).Err()
			}
			var taken, kept time.Time
			var armed error
			refusing := &claimedSweepRefusal{Client: s.blob, during: func() {
				taken, kept, _ = cleanupClaim(t, s, ctx, id)
				// A pending tombstone that holds no claim fails the runs
				// collection's validator: the store refuses the give-back's
				// write, the one write left to the call.
				armed = validate(bson.M{"$or": bson.A{
					bson.M{valueCleanupPendingField: bson.M{"$ne": true}},
					bson.M{valueCleanupClaimedAtField: bson.M{"$exists": true}},
				}})
			}}
			real := s.blob
			s.blob = refusing
			err := s.DeleteRun(callerCtx, id)
			s.blob = real
			if armed != nil {
				t.Fatalf("fixture: the validator that refuses the give-back = %v", armed)
			}
			if e := validate(bson.M{}); e != nil {
				t.Fatalf("fixture: lift the validator: %v", e)
			}
			if err == nil || !strings.Contains(err.Error(), "the attachment sweep was refused") || !strings.Contains(err.Error(), "release the cleanup claim of run "+id) {
				t.Fatalf("the %s DeleteRun whose sweep and give-back are refused = %v, want both refusals", caller.name, err)
			}
			var refused drivermongo.WriteException
			if !errors.As(err, &refused) || !refused.HasErrorCode(121) {
				t.Fatalf("the %s DeleteRun whose give-back is refused = %v, want the store's DocumentValidationFailure (121) carried", caller.name, err)
			}
			if taken.IsZero() {
				t.Fatalf("fixture: the %s DeleteRun swept the pending cleanup without its claim", caller.name)
			}
			requireCleanupState(t, s, ctx, id, true)
			requireCleanupClaimKept(t, s, ctx, id, taken, kept)
		})
	}
}

// TestValueCleanupCompletionIsFencedOnTheClaim: the completion of a cleanup
// a call claimed is written under that claim. A holder whose claim another
// call took over completes nothing — its side tables stay, the tombstone
// stays pending under the newer claim, and it answers the conflict — and
// the call that holds the claim completes under it and clears it.
func TestValueCleanupCompletionIsFencedOnTheClaim(t *testing.T) {
	s, ctx := valueFormatMongo(t, false)
	const id = "decided-fenced-completion"
	finishedMongoRun(t, s, ctx, id)
	stageStoppedMongoDeletion(ctx, t, s, id)
	raw := rawRun(t, s, ctx, id)
	deletedAt, ok := raw.Lookup("deleted_at").TimeOK()
	if !ok {
		t.Fatalf("fixture: %s records no deleted_at (%v)", id, raw)
	}
	empty := func(context.Context) error { return nil }
	stale := valueDeletion{Format: store.LegacyValueFormat, At: deletedAt, ClaimedAt: stageCleanupClaim(t, s, ctx, id, time.Now().Add(-2*valueCleanupClaimLease))}
	taken := stageCleanupClaim(t, s, ctx, id, time.Now())

	swept := false
	err := s.completeValueDeletion(ctx, id, stale, func(context.Context) error { swept = true; return nil })
	if !errors.Is(err, store.ErrRunConflict) || swept {
		t.Fatalf("the stale holder's completion = (%v, swept=%v), want ErrRunConflict and nothing swept", err, swept)
	}
	requireCleanupState(t, s, ctx, id, true)
	requireCleanupClaim(t, s, ctx, id, taken)
	if n := eventCount(t, s, ctx, id); n != 1 {
		t.Fatalf("the stale holder's completion left %d event(s), want the one it did not reach", n)
	}

	err = s.completeValueDeletion(ctx, id, valueDeletion{Format: store.LegacyValueFormat, At: deletedAt, ClaimedAt: taken}, empty)
	if err != nil {
		t.Fatalf("the claim holder's completion = %v", err)
	}
	requireCleanupState(t, s, ctx, id, false)
	requireNoCleanupClaim(t, s, ctx, id)
	// A completion written twice is the duplicate's answer, not a conflict.
	if err := s.completeValueDeletion(ctx, id, valueDeletion{Format: store.LegacyValueFormat, At: deletedAt, ClaimedAt: taken}, empty); err != nil {
		t.Fatalf("the claim holder's repeated completion = %v, want the duplicate's nil", err)
	}
}

// TestDecidedDeleteMongoKeepsItsClaimWhileItSweeps: a holder's sweep
// outlasts the lease — the instant its claim was last kept is that old. The
// holder keeps its claim while it sweeps, so it is live again and stays so:
// a duplicate arriving then is held and sweeps nothing, and a successor born
// after the holder completes keeps its objects. A claim nobody keeps would
// be taken over, and the duplicate would sweep beside the holder.
func TestDecidedDeleteMongoKeepsItsClaimWhileItSweeps(t *testing.T) {
	s, ctx := valueFormatMongo(t, false)
	s.valueCleanupRenewEvery = 20 * time.Millisecond
	const id = "decided-kept-while-sweeping"
	finishedMongoRun(t, s, ctx, id)
	stageStoppedMongoDeletion(ctx, t, s, id)
	ageStoppedTombstone(t, s, ctx, id)
	real, ok := s.blob.(*inMemoryBlob)
	if !ok {
		t.Fatalf("fixture: blob is %T, want *inMemoryBlob", s.blob)
	}
	probe := newClaimSweepBlob(real)
	s.blob = probe
	t.Cleanup(func() { s.blob = real })
	probe.hold(0)
	probe.hold(1)

	holder := make(chan decidedDeleteOutcome, 1)
	go func() {
		finished, err := s.DeleteDecidedRun(context.WithValue(ctx, claimSweepCallerKey{}, 0), id)
		holder <- decidedDeleteOutcome{finished: finished, err: err}
	}()
	select {
	case caller := <-probe.arrived:
		if caller != 0 {
			t.Fatalf("caller %d reached the sweep first, want the holder's alone", caller)
		}
	case <-time.After(120 * time.Second):
		t.Fatal("the holder's decided delete never reached its sweep")
	}
	taken, _, _ := cleanupClaim(t, s, ctx, id)

	// The sweep outlasts the lease since its claim was last kept: that
	// instant is older than the lease, the claim's identity unchanged.
	past := stageClaimKept(t, s, ctx, id, time.Now().Add(-valueCleanupClaimLease-time.Minute))
	until(t, "the holder still sweeping past the lease keeps its claim", func() bool {
		at, kept, stands := cleanupClaim(t, s, ctx, id)
		return stands && at.Equal(taken) && kept.After(past)
	})

	duplicate := make(chan decidedDeleteOutcome, 1)
	go func() {
		finished, err := s.DeleteDecidedRun(context.WithValue(ctx, claimSweepCallerKey{}, 1), id)
		duplicate <- decidedDeleteOutcome{finished: finished, err: err}
	}()
	var dup decidedDeleteOutcome
	sweeping := false
	select {
	case dup = <-duplicate:
	case caller := <-probe.arrived:
		if caller != 1 {
			t.Fatalf("caller %d reached the sweep, want the duplicate's alone", caller)
		}
		sweeping = true
	case <-time.After(120 * time.Second):
		t.Fatal("the duplicate neither answered nor reached the sweep")
	}
	at, kept, stands := cleanupClaim(t, s, ctx, id)
	keptInsideLease := stands && at.Equal(taken) && kept.After(time.Now().Add(-valueCleanupClaimLease))

	probe.release(0)
	var held decidedDeleteOutcome
	select {
	case held = <-holder:
	case <-time.After(120 * time.Second):
		t.Fatal("the holder's decided delete did not return once released")
	}
	held.requireFinished(t, "the decided delete that kept its claim while sweeping")
	requireCleanupState(t, s, ctx, id, false)
	requireNoCleanupClaim(t, s, ctx, id)

	bearSuccessorUnderReapedID(t, s, ctx, id)

	if sweeping {
		probe.release(1)
		select {
		case dup = <-duplicate:
		case <-time.After(120 * time.Second):
			t.Fatal("the duplicate's decided delete did not return once released")
		}
	}
	if _, err := s.LoadArtifact(ctx, id, "node", 1); err != nil {
		t.Fatalf("the successor's artifact did not survive the duplicate decided delete beside the holder that keeps its claim (finished=%v, err=%v): %v", dup.finished, dup.err, err)
	}
	if sweeping {
		t.Fatalf("the duplicate decided delete swept beside the holder that keeps its claim (finished=%v, err=%v)", dup.finished, dup.err)
	}
	dup.requireHeld(t, "the duplicate decided delete beside the sweeping holder")
	if n := probe.sweepCount(1); n != 0 {
		t.Fatalf("the duplicate made %d blob sweep(s), want none", n)
	}
	if !keptInsideLease || taken.IsZero() {
		t.Fatalf("the claim under %s while its holder sweeps = (taken %s, kept %s, stands %v), want the holder's, kept inside the lease", id, at, kept, stands)
	}
}

// TestDecidedDeleteMongoAHolderThatLostItsClaimStops: a holder whose claim
// another call took over learns it at its next keeping. The context it
// sweeps under is cancelled; its completion refuses, so it sweeps no side
// table and reports the takeover, never a finished deletion. The tombstone
// stays pending under the claim that displaced it.
func TestDecidedDeleteMongoAHolderThatLostItsClaimStops(t *testing.T) {
	s, ctx := valueFormatMongo(t, false)
	s.valueCleanupRenewEvery = 20 * time.Millisecond
	const id = "decided-dispossessed-holder"
	finishedMongoRun(t, s, ctx, id)
	stageStoppedMongoDeletion(ctx, t, s, id)
	real, ok := s.blob.(*inMemoryBlob)
	if !ok {
		t.Fatalf("fixture: blob is %T, want *inMemoryBlob", s.blob)
	}
	probe := newClaimSweepBlob(real)
	s.blob = probe
	t.Cleanup(func() { s.blob = real })
	probe.hold(0)

	holder := make(chan decidedDeleteOutcome, 1)
	go func() {
		finished, err := s.DeleteDecidedRun(context.WithValue(ctx, claimSweepCallerKey{}, 0), id)
		holder <- decidedDeleteOutcome{finished: finished, err: err}
	}()
	select {
	case caller := <-probe.arrived:
		if caller != 0 {
			t.Fatalf("caller %d reached the sweep, want the holder's alone", caller)
		}
	case <-time.After(120 * time.Second):
		t.Fatal("the holder's decided delete never reached its sweep")
	}
	if first, _, stands := cleanupClaim(t, s, ctx, id); !stands || first.IsZero() {
		t.Fatalf("fixture: the sweeping holder holds no claim (taken %s, stands %v)", first, stands)
	}

	// Another call takes the cleanup over behind the holder: its claim
	// displaces the holder's, as a takeover writes it.
	displacing := stageCleanupClaim(t, s, ctx, id, time.Now())
	until(t, "the holder whose claim was taken over has the context of its sweep cancelled", func() bool {
		return probe.contextCancelled(0)
	})

	probe.release(0)
	var held decidedDeleteOutcome
	select {
	case held = <-holder:
	case <-time.After(120 * time.Second):
		t.Fatal("the holder's decided delete did not return once released")
	}
	if held.finished || !errors.Is(held.err, context.Canceled) || !strings.Contains(held.err.Error(), "taken over") {
		t.Fatalf("the holder whose claim was taken over = (finished=%v, err=%v), want no finished deletion and the cancellation naming the takeover", held.finished, held.err)
	}
	requireCleanupState(t, s, ctx, id, true)
	requireCleanupClaim(t, s, ctx, id, displacing)
	if n := eventCount(t, s, ctx, id); n != 1 {
		t.Fatalf("the dispossessed holder left %d event(s) of the run, want the one it did not reach", n)
	}
}

// callerGoneBlob is the blob of a delete whose caller goes away mid-sweep:
// the attachment sweep finds the caller's context cancelled and answers its
// error, as a sweep honoring its context does. during, when set, reads
// first the state the sweeping call left the tombstone in.
type callerGoneBlob struct {
	blob.Client
	cancel context.CancelFunc
	once   sync.Once
	during func()
}

func (b *callerGoneBlob) RunObjectsForFormat(int) (blob.RunObjects, error) { return b, nil }

func (b *callerGoneBlob) DeleteRunAttachments(ctx context.Context, runID string) error {
	if b.during != nil {
		b.during()
	}
	b.once.Do(b.cancel)
	select {
	case <-ctx.Done():
	case <-time.After(30 * time.Second):
		return errors.New("callerGoneBlob: the sweep's context outlived the cancelled caller")
	}
	return ctx.Err()
}

// TestDecidedDeleteMongoGivesItsClaimBackWhenItsCallerGoesAway: a decided
// delete claims the cleanup, and its caller goes away mid-sweep: the sweep
// stops on the caller's cancelled context. The claim is given back under the
// caller's identity, not its cancellation, so the next call takes the
// cleanup at once instead of meeting a held claim until the lease ages.
func TestDecidedDeleteMongoGivesItsClaimBackWhenItsCallerGoesAway(t *testing.T) {
	s, ctx := valueFormatMongo(t, false)
	const id = "decided-caller-gone"
	finishedMongoRun(t, s, ctx, id)
	stageStoppedMongoDeletion(ctx, t, s, id)
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	gone := &callerGoneBlob{Client: s.blob, cancel: cancel}
	s.blob = gone
	t.Cleanup(func() { s.blob = gone.Client })

	finished, err := s.DeleteDecidedRun(cctx, id)
	if finished || !errors.Is(err, context.Canceled) {
		t.Fatalf("the decided delete whose caller went away = (%v, %v), want no finished deletion and the cancellation", finished, err)
	}
	requireCleanupState(t, s, ctx, id, true)
	requireNoCleanupClaim(t, s, ctx, id)

	s.blob = gone.Client
	finished, err = s.DeleteDecidedRun(ctx, id)
	decidedDeleteOutcome{finished: finished, err: err}.requireFinished(t, "the decided delete after the caller went away")
	requireCleanupState(t, s, ctx, id, false)
	requireNoCleanupClaim(t, s, ctx, id)
	if n := eventCount(t, s, ctx, id); n != 0 {
		t.Fatalf("the finished deletion left %d event(s) of the run, want none", n)
	}
}

// TestDeleteRunMongoGivesItsClaimBackWhenItsCallerGoesAway: a DeleteRun —
// plain, or bound to the run as a read door saw it live — takes the claim
// of a stopped deletion's pending cleanup, and its caller goes away
// mid-sweep: the sweep stops on the caller's cancelled context. DeleteRun
// gives the claim back under the caller's identity, not its cancellation,
// so the caller's retry takes the cleanup at once and finishes, instead of
// meeting a held claim until the lease ages.
func TestDeleteRunMongoGivesItsClaimBackWhenItsCallerGoesAway(t *testing.T) {
	for _, caller := range deleteRunCallers {
		t.Run(caller.name, func(t *testing.T) {
			const id = "plain-caller-gone"
			s, ctx, callerCtx := stoppedDeletionFor(t, id, caller.bound)
			cctx, cancel := context.WithCancel(callerCtx)
			defer cancel()
			claimedWhileSweeping := false
			gone := &callerGoneBlob{Client: s.blob, cancel: cancel, during: func() {
				_, _, claimedWhileSweeping = cleanupClaim(t, s, ctx, id)
			}}
			s.blob = gone
			t.Cleanup(func() { s.blob = gone.Client })

			err := s.DeleteRun(cctx, id)
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("the %s DeleteRun whose caller went away = %v, want the cancellation", caller.name, err)
			}
			if !claimedWhileSweeping {
				t.Fatalf("fixture: the %s DeleteRun swept the pending cleanup without its claim", caller.name)
			}
			requireCleanupState(t, s, ctx, id, true)
			requireNoCleanupClaim(t, s, ctx, id)

			s.blob = gone.Client
			if err := s.DeleteRun(callerCtx, id); err != nil {
				t.Fatalf("the %s DeleteRun's retry after its caller went away = %v, want the deletion finished", caller.name, err)
			}
			requireCleanupState(t, s, ctx, id, false)
			requireNoCleanupClaim(t, s, ctx, id)
			if n := eventCount(t, s, ctx, id); n != 0 {
				t.Fatalf("the finished deletion left %d event(s) of the run, want none", n)
			}
		})
	}
}

// TestDecidedDeleteMongoBesideThePlantersSweepStopsAtItsCompletion: the
// call that plants a tombstone holds no claim on its cleanup. A decided
// delete arriving while the planter sweeps claims the pending cleanup and
// sweeps beside it. The planter's completion clears that claim: at its
// next keeping the decided delete has the context of its sweep cancelled,
// and it answers the complete tombstone's (false, nil), never a finished
// deletion.
func TestDecidedDeleteMongoBesideThePlantersSweepStopsAtItsCompletion(t *testing.T) {
	s, ctx := valueFormatMongo(t, false)
	s.valueCleanupRenewEvery = 20 * time.Millisecond
	const id = "decided-beside-the-planter"
	finishedMongoRun(t, s, ctx, id)
	real, ok := s.blob.(*inMemoryBlob)
	if !ok {
		t.Fatalf("fixture: blob is %T, want *inMemoryBlob", s.blob)
	}
	probe := newClaimSweepBlob(real)
	s.blob = probe
	t.Cleanup(func() { s.blob = real })
	probe.hold(0)
	probe.hold(1)

	planter := make(chan error, 1)
	go func() { planter <- s.DeleteRun(context.WithValue(ctx, claimSweepCallerKey{}, 0), id) }()
	select {
	case caller := <-probe.arrived:
		if caller != 0 {
			t.Fatalf("caller %d reached the sweep first, want the planter's alone", caller)
		}
	case <-time.After(120 * time.Second):
		t.Fatal("the planting DeleteRun never reached its sweep")
	}
	requireCleanupState(t, s, ctx, id, true)
	requireNoCleanupClaim(t, s, ctx, id)

	decided := make(chan decidedDeleteOutcome, 1)
	go func() {
		finished, err := s.DeleteDecidedRun(context.WithValue(ctx, claimSweepCallerKey{}, 1), id)
		decided <- decidedDeleteOutcome{finished: finished, err: err}
	}()
	select {
	case caller := <-probe.arrived:
		if caller != 1 {
			t.Fatalf("caller %d reached the sweep, want the decided delete's", caller)
		}
	case got := <-decided:
		t.Fatalf("fixture: the decided delete beside the planter's sweep answered (%v, %v) before it swept", got.finished, got.err)
	case <-time.After(120 * time.Second):
		t.Fatal("the decided delete never reached its sweep beside the planter's")
	}

	probe.release(0)
	select {
	case err := <-planter:
		if err != nil {
			t.Fatalf("the planting DeleteRun = %v, want its completion", err)
		}
	case <-time.After(120 * time.Second):
		t.Fatal("the planting DeleteRun did not return once released")
	}
	requireCleanupState(t, s, ctx, id, false)
	requireNoCleanupClaim(t, s, ctx, id)
	until(t, "the decided delete whose claim the planter's completion cleared has the context of its sweep cancelled", func() bool {
		return probe.contextCancelled(1)
	})

	probe.release(1)
	select {
	case got := <-decided:
		if got.finished || got.err != nil {
			t.Fatalf("the decided delete beside the planter's sweep = (%v, %v), want (false, nil): another call completed the tombstone", got.finished, got.err)
		}
	case <-time.After(120 * time.Second):
		t.Fatal("the decided delete did not return once released")
	}
	requireCleanupState(t, s, ctx, id, false)
}
