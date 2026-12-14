package main

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/storetest"
)

// The command-side readers of a run record — migrateRun (the source's and
// the destination's) and awaitTerminal (each poll) — read through the door
// (store.ObserveRunFrom). doorWitness shows the reads a store answers: the
// header observations, the loads (under the binding of an observed header,
// or bare) and the run's data reads (events, artifacts, interactions), and
// can bear a run again under its ID right after its header was observed.
// It holds the store as a store.RunStore, so the door observes the run's
// header through the witness's own ObserveRunDataHeader: that is where the
// rebirth after the header is made. That the readers observe a real store
// without its write lock is held by TestCommandReadersPlantNoLockFile.
type doorWitness struct {
	store.RunStore
	t  *testing.T
	fs *store.FilesystemRunStore
	// rebirth is the run borne again right after its header was observed.
	rebirth string
	reborn  bool
	// absent, when set, is closed by the absentAfter-th observation that
	// finds no run under its ID.
	absent      chan struct{}
	absentAfter int

	mu           sync.Mutex
	observations int
	// absentSeen counts the observations that found no run under the ID,
	// presentSeen those answered with a header.
	absentSeen  int
	presentSeen int
	loads       []loadSeen
	dataReads   []readSeen
}

// loadSeen is one run record load the store answered.
type loadSeen struct {
	runID string
	bound bool
	err   error
}

// readSeen is one read of a run's data (events, an artifact, an interaction).
type readSeen struct {
	what, runID string
	bound       bool
}

func (w *doorWitness) ObserveRunDataHeader(ctx context.Context, id string) (store.RunDataHeader, error) {
	h, err := w.fs.ObserveRunDataHeader(ctx, id)
	w.mu.Lock()
	w.observations++
	switch {
	case err == nil:
		w.presentSeen++
	case errors.Is(err, store.ErrRunNotFound):
		w.absentSeen++
		if w.absent != nil && w.absentSeen == w.absentAfter {
			close(w.absent)
		}
	}
	w.mu.Unlock()
	if err == nil && id == w.rebirth && !w.reborn {
		w.reborn = true
		w.bearAgain(id)
	}
	return h, err
}

func (w *doorWitness) LoadRun(ctx context.Context, id string) (*store.Run, error) {
	_, bound := store.RunDataBindingFrom(ctx)
	r, err := w.fs.LoadRun(ctx, id)
	w.mu.Lock()
	w.loads = append(w.loads, loadSeen{runID: id, bound: bound, err: err})
	w.mu.Unlock()
	return r, err
}

func (w *doorWitness) LoadEvents(ctx context.Context, runID string) ([]*store.Event, error) {
	w.sawRead("events", runID, ctx)
	return w.fs.LoadEvents(ctx, runID)
}

func (w *doorWitness) LoadArtifact(ctx context.Context, runID, nodeID string, version int) (*store.Artifact, error) {
	w.sawRead("artifact "+nodeID, runID, ctx)
	return w.fs.LoadArtifact(ctx, runID, nodeID, version)
}

func (w *doorWitness) LoadInteraction(ctx context.Context, runID, interactionID string) (*store.Interaction, error) {
	w.sawRead("interaction "+interactionID, runID, ctx)
	return w.fs.LoadInteraction(ctx, runID, interactionID)
}

func (w *doorWitness) sawRead(what, runID string, ctx context.Context) {
	_, bound := store.RunDataBindingFrom(ctx)
	w.mu.Lock()
	w.dataReads = append(w.dataReads, readSeen{what: what, runID: runID, bound: bound})
	w.mu.Unlock()
}

// snapshot returns what the store saw so far.
func (w *doorWitness) snapshot() (int, []loadSeen, []readSeen) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.observations, append([]loadSeen(nil), w.loads...), append([]readSeen(nil), w.dataReads...)
}

// bearAgain removes run id and creates it again under the same ID, with a
// record of its own and no event: the successor whose (empty) data a
// migration would copy as the run's.
func (w *doorWitness) bearAgain(id string) {
	w.t.Helper()
	ctx := context.Background()
	if err := w.fs.DeleteRun(ctx, id); err != nil {
		w.t.Fatalf("delete %s: %v", id, err)
	}
	if _, err := w.fs.PruneDeletionMarkers(ctx, time.Now().Add(time.Hour)); err != nil {
		w.t.Fatalf("prune the deletion marker of %s: %v", id, err)
	}
	if _, err := w.fs.CreateRun(ctx, id, "wf-successor", nil); err != nil {
		w.t.Fatalf("recreate %s: %v", id, err)
	}
}

// requireDoorReads fails unless the store saw the given number of header
// observations of runID and the given number of loads of it, each made under
// the binding of the header observed before it and answered with the run,
// and every data read made under that binding.
func requireDoorReads(t *testing.T, w *doorWitness, runID string, observations, loads int) []readSeen {
	t.Helper()
	seen, gotLoads, reads := w.snapshot()
	if seen != observations {
		t.Fatalf("the store observed %d header(s), want %d of %s", seen, observations, runID)
	}
	if len(gotLoads) != loads {
		t.Fatalf("the store saw loads %+v, want %d load(s) of %s", gotLoads, loads, runID)
	}
	for i, l := range gotLoads {
		if l.runID != runID || !l.bound || l.err != nil {
			t.Fatalf("load %d = %+v, want a load of %s under the binding of the header observed before it, answered with the run", i, l, runID)
		}
	}
	for _, r := range reads {
		if r.runID != runID || !r.bound {
			t.Fatalf("a data read of %s (%s) was made without the binding of the header observed: %+v", r.runID, r.what, reads)
		}
	}
	return reads
}

// TestMigrateRunReadsBothStoresThroughTheDoor: the source run and the
// destination copy are each read under the binding of the header observed
// for it, and the source's events, artifacts and interactions are read under
// the source binding. The whole run lands on the far side, and a second pass
// reads the copy it made there the same way.
func TestMigrateRunReadsBothStoresThroughTheDoor(t *testing.T) {
	ctx := context.Background()
	srcStore := seedMigrationSource(t, t.TempDir())
	src := &doorWitness{RunStore: srcStore, t: t, fs: srcStore}
	dstStore, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dst := &doorWitness{RunStore: dstStore, t: t, fs: dstStore}

	if err := migrateRun(ctx, src, dst, "run-alpha", false, quietLogger()); err != nil {
		t.Fatalf("migrateRun: %v", err)
	}
	if reads := requireDoorReads(t, src, "run-alpha", 1, 1); len(reads) != 5 {
		t.Fatalf("the source's data reads = %+v, want its events, three artifact versions and one interaction (5 reads)", reads)
	}
	// The destination holds no copy yet: its header is observed absent, and
	// the absent run is never loaded.
	requireDoorReads(t, dst, "run-alpha", 1, 0)
	if versions := artifactVersions(t, dstStore, "run-alpha", "review"); len(versions) != 2 {
		t.Fatalf("the destination holds artifact versions %v for review, want [0 1]", versions)
	}
	if events, err := dstStore.LoadEvents(ctx, "run-alpha"); err != nil || len(events) != 4 {
		t.Fatalf("the destination holds %d event(s) (%v), want the run's 4", len(events), err)
	}

	// A second pass reads the copy the first one wrote under the binding of
	// its own header; the first pass's absent observation loaded nothing.
	if err := migrateRun(ctx, src, dst, "run-alpha", false, quietLogger()); err != nil {
		t.Fatalf("migrateRun a second time: %v", err)
	}
	requireDoorReads(t, src, "run-alpha", 2, 2)
	requireDoorReads(t, dst, "run-alpha", 2, 1)
}

// TestMigrateRunCopiesNothingOfASuccessor: the source run is born again
// under its ID between the header the migration observed and its load. The
// load under that binding refuses the successor: no event, artifact or
// interaction of it is copied, and nothing reaches the destination.
func TestMigrateRunCopiesNothingOfASuccessor(t *testing.T) {
	ctx := context.Background()
	srcStore := seedMigrationSource(t, t.TempDir())
	src := &doorWitness{RunStore: srcStore, t: t, fs: srcStore, rebirth: "run-alpha"}
	dstStore, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dst := &doorWitness{RunStore: dstStore, t: t, fs: dstStore}

	err = migrateRun(ctx, src, dst, "run-alpha", false, quietLogger())
	if !errors.Is(err, store.ErrRunDataIdentityChanged) {
		t.Fatalf("migrateRun over a run born again between its header and its load = %v, want ErrRunDataIdentityChanged", err)
	}
	if !src.reborn {
		t.Fatal("fixture: the run was never born again")
	}
	if _, loads, _ := src.snapshot(); len(loads) != 1 || !loads[0].bound || !errors.Is(loads[0].err, store.ErrRunDataIdentityChanged) {
		t.Fatalf("the store saw loads %+v, want one load under the observed binding, refused with ErrRunDataIdentityChanged", loads)
	}
	if _, _, reads := src.snapshot(); len(reads) != 0 {
		t.Fatalf("the migration read the successor's data: %+v", reads)
	}
	if seen, loads, _ := dst.snapshot(); seen != 0 || len(loads) != 0 {
		t.Fatalf("the destination observed %d header(s) and saw loads %+v, want none: the migration stopped at the source", seen, loads)
	}
	if _, err := dstStore.LoadRun(ctx, "run-alpha"); !errors.Is(err, store.ErrRunNotFound) {
		t.Fatalf("the destination's record of run-alpha = %v, want none", err)
	}
}

// TestAwaitTerminalReadsEachPollThroughTheDoor: one poll observes the
// shard's header and loads its record under that binding.
func TestAwaitTerminalReadsEachPollThroughTheDoor(t *testing.T) {
	ctx := context.Background()
	rs, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rs.CreateRun(ctx, "shard-aaaa00000000aaaa", "wf", nil); err != nil {
		t.Fatal(err)
	}
	if err := rs.UpdateRunStatus(ctx, "shard-aaaa00000000aaaa", store.RunStatusFinished, ""); err != nil {
		t.Fatal(err)
	}
	w := &doorWitness{RunStore: rs, t: t, fs: rs}
	results := []shardResult{{Plan: shardPlan{Index: 0, RunID: "shard-aaaa00000000aaaa"}}}

	awaitTerminal(ctx, w, results, 10*time.Millisecond)

	requireDoorReads(t, w, "shard-aaaa00000000aaaa", 1, 1)
	if results[0].Status != store.RunStatusFinished || results[0].Started == nil || results[0].Finished == nil {
		t.Fatalf("the shard = %+v, want its finished status and instants", results[0])
	}
}

// TestAwaitTerminalKeepsPollingARunTheStoreDoesNotHoldYet: a shard whose
// document the publisher has not written yet is observed absent, never
// loaded, and reported once it appears. The run is born only after
// absentPolls polls observed it absent, and polls may find it between its
// birth and its end: each header observed present is loaded once, under its
// binding, and none observed absent is. How many polls fit before and after
// the birth is the runner's speed, and decides nothing here. The witness
// hides the store's lock-free listing observation, so the polls observe
// through the run's write lock; TestLockFreeObservationAnswersWhatTheDoorAnswers
// (pkg/store) holds that the lock-free observation of an absent run loads
// nothing either.
func TestAwaitTerminalKeepsPollingARunTheStoreDoesNotHoldYet(t *testing.T) {
	const absentPolls = 3
	ctx := context.Background()
	rs, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	w := &doorWitness{RunStore: rs, t: t, fs: rs, absent: make(chan struct{}), absentAfter: absentPolls}
	runID := "shard-late00000000000"
	results := []shardResult{{Plan: shardPlan{Index: 0, RunID: runID}}}
	pollCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	errUnborn := errors.New("polling ended before the run was born")
	born := make(chan error, 1)
	go func() {
		select {
		case <-w.absent:
		case <-pollCtx.Done():
			select {
			case <-w.absent:
			default:
				born <- errUnborn
				return
			}
		}
		if _, err := rs.CreateRun(context.Background(), runID, "wf", nil); err != nil {
			born <- err
			return
		}
		born <- rs.UpdateRunStatus(context.Background(), runID, store.RunStatusFinished, "")
	}()

	awaitTerminal(pollCtx, w, results, 10*time.Millisecond)
	cancel()
	if err := <-born; errors.Is(err, errUnborn) {
		w.mu.Lock()
		absent := w.absentSeen
		w.mu.Unlock()
		t.Fatalf("awaitTerminal stopped after observing the run absent %d time(s), with the shard %+v: want it to keep polling a run the store does not hold yet", absent, results[0])
	} else if err != nil {
		t.Fatalf("fixture: the run was not born: %v", err)
	}

	if results[0].Status != store.RunStatusFinished || results[0].Started == nil {
		t.Fatalf("the shard = %+v, want finished, with its start, once its document appeared", results[0])
	}
	w.mu.Lock()
	absent, present, loads := w.absentSeen, w.presentSeen, append([]loadSeen(nil), w.loads...)
	w.mu.Unlock()
	if absent < absentPolls || present == 0 || len(loads) != present {
		t.Fatalf("the store observed the run absent %d time(s), present %d time(s), and saw loads %+v, want the absent polls never loaded and one load per header observed present", absent, present, loads)
	}
	for i, l := range loads {
		if l.runID != runID || !l.bound || l.err != nil {
			t.Fatalf("load %d = %+v, want a load of %s under the binding of the header observed before it, answered with the run", i, l, runID)
		}
	}
}

// TestCommandReadersPlantNoLockFile: migrateRun reads the source run and the
// destination copy, and awaitTerminal reads each poll, with
// store.LockFreeObservation. Over stores that count the header observations
// made through the run's write lock, neither reader makes one, and a run the
// store never held gets no lock file from them, where the door's default
// observation leaves one under its ID.
func TestCommandReadersPlantNoLockFile(t *testing.T) {
	ctx := context.Background()
	t.Run("migrateRun, the source", func(t *testing.T) {
		srcDir := t.TempDir()
		srcStore, err := store.New(srcDir)
		if err != nil {
			t.Fatal(err)
		}
		dstStore, err := store.New(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		src, dst := storetest.NewLockCountingStore(srcStore), storetest.NewLockCountingStore(dstStore)
		if err := migrateRun(ctx, src, dst, "never-born", false, quietLogger()); !errors.Is(err, store.ErrRunNotFound) {
			t.Fatalf("migrateRun of a run the source never held = %v, want ErrRunNotFound", err)
		}
		storetest.RequireNoRunWriteLocks(t, srcDir)
		if src.Locked != 0 || dst.Locked != 0 {
			t.Fatalf("the migration observed %d source and %d destination header(s) through the run's write lock, want none", src.Locked, dst.Locked)
		}
	})
	t.Run("migrateRun, the destination copy", func(t *testing.T) {
		srcStore := seedMigrationSource(t, t.TempDir())
		dstStore, err := store.New(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		src, dst := storetest.NewLockCountingStore(srcStore), storetest.NewLockCountingStore(dstStore)
		if err := migrateRun(ctx, src, dst, "run-alpha", false, quietLogger()); err != nil {
			t.Fatalf("migrateRun: %v", err)
		}
		// The copy the first pass wrote is read back, without the lock.
		if err := migrateRun(ctx, src, dst, "run-alpha", false, quietLogger()); err != nil {
			t.Fatalf("migrateRun a second time: %v", err)
		}
		if src.Locked != 0 || dst.Locked != 0 {
			t.Fatalf("the migration observed %d source and %d destination header(s) through the run's write lock, want none", src.Locked, dst.Locked)
		}
	})
	t.Run("awaitTerminal", func(t *testing.T) {
		dir := t.TempDir()
		rs, err := store.New(dir)
		if err != nil {
			t.Fatal(err)
		}
		w := storetest.NewLockCountingStore(rs)
		pollCtx, cancel := context.WithTimeout(ctx, 150*time.Millisecond)
		defer cancel()
		awaitTerminal(pollCtx, w, []shardResult{{Plan: shardPlan{Index: 0, RunID: "shard-never00000000"}}}, 20*time.Millisecond)
		storetest.RequireNoRunWriteLocks(t, dir)
		if w.Locked != 0 {
			t.Fatalf("the polls observed %d header(s) through the run's write lock, want none", w.Locked)
		}
	})
}
