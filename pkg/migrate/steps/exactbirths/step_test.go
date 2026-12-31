package exactbirths_test

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/migrate"
	"github.com/iterion-cloud/iterion/pkg/migrate/steps/exactbirths"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// seedDrained writes a drained store: a finished, a failed and a cancelled
// run, and a deleted run whose delete left its legacy document behind.
func seedDrained(t *testing.T, e *env) {
	t.Helper()
	e.writeRun(t, runDoc{id: "r01-finished", status: store.RunStatusFinished})
	e.writeRun(t, runDoc{id: "r02-failed", status: store.RunStatusFailed})
	e.writeRun(t, runDoc{id: "r03-cancelled", status: store.RunStatusCancelled, updated: at.Add(time.Minute)})
	e.writeRun(t, runDoc{id: "r04-deleted", status: store.RunStatusFinished, deleted: true})
}

func apply(t *testing.T, e *env, caps migrate.Capabilities, resume bool, steps ...migrate.Step) ([]migrate.Report, error) {
	t.Helper()
	return newRunner(t, e, caps, steps...).Apply(context.Background(), []string{exactbirths.StepID}, migrate.ApplyOptions{Resume: resume})
}

func census(t *testing.T, e *env, steps ...migrate.Step) ([]migrate.Report, error) {
	t.Helper()
	return newRunner(t, e, withToken, steps...).Census(context.Background(), []string{exactbirths.StepID})
}

func mustCensus(t *testing.T, e *env) migrate.Report {
	t.Helper()
	reps, err := census(t, e)
	if err != nil {
		t.Fatalf("census: %v", err)
	}
	if len(reps) != 1 || reps[0].Outcome != migrate.OutcomeCensused || reps[0].State != migrate.StateCensused || reps[0].Count != 0 || reps[0].Fingerprint == "" {
		t.Fatalf("census report = %+v, want the step censused at count 0 with a fingerprint", reps)
	}
	return reps[0]
}

// The step is the flip: it needs the token, an empty fleet registry, the
// queue's streams and the bucket's listing, it is never part of an unnamed
// run, it is held to the census it applies under, and its entry is
// abortable.
func TestTheStepDeclaresTheFlip(t *testing.T) {
	s := exactbirths.Step{}
	req := s.Requirements()
	if s.ID() != "exact-births" || !slices.Equal(req.Capabilities, []string{store.ExactBirthsToken}) || !req.FleetEmpty || !req.QueueDrain || !req.BucketScan ||
		!req.ExplicitOnly || req.FleetGuard || req.Boot || req.StableCohort || req.TrackActivation || len(req.RequiresApplied) != 0 {
		t.Fatalf("%s requires %+v, want the token, an empty fleet registry, the queue's streams, the bucket's listing and an explicit --step alone", s.ID(), req)
	}
	var step migrate.Step = s
	if _, ok := step.(migrate.Abortable); !ok {
		t.Fatal("the step is not abortable")
	}
	if _, ok := step.(interface {
		ApplyCensused(context.Context, migrate.Target, int64, string) (int64, error)
	}); !ok {
		t.Fatal("the step is not held to the census it applies under (ApplyCensused)")
	}
	if _, ok := step.(migrate.Scoped); ok {
		t.Fatal("the step is scoped: it applies to every store")
	}
}

// Apply alone is refused (the runner applies through ApplyCensused), a
// count the census did not take is refused, an apply handed no read-only
// source is refused, and Verify never counts a record.
func TestTheApplyRefusesWhatSkipsItsCensus(t *testing.T) {
	ctx := context.Background()
	e := fsBackend{}.new(t)
	seedDrained(t, e)
	s := exactbirths.Step{}
	if _, err := s.Apply(ctx, e.handles.Target(), 0); err == nil || !strings.Contains(err.Error(), "ApplyCensused") {
		t.Fatalf("Apply: %v, want it refused, naming ApplyCensused", err)
	}
	c, err := s.Census(ctx, e.handles.Source())
	if err != nil {
		t.Fatal(err)
	}
	var mismatch *migrate.CountMismatchError
	if _, err := s.ApplyCensused(ctx, e.handles.Target(), 1, c.Fingerprint); !errors.As(err, &mismatch) || mismatch.Expected != 1 || mismatch.Live != 0 {
		t.Fatalf("ApplyCensused of a count of 1: %v, want a CountMismatchError 1 → 0", err)
	}
	if _, err := s.ApplyCensused(ctx, migrate.Target{Backend: migrate.BackendFS, StoreRoot: e.locator}, 0, c.Fingerprint); err == nil || !strings.Contains(err.Error(), "read-only source") {
		t.Fatalf("ApplyCensused without a source: %v, want it refused", err)
	}
	if n, err := s.ApplyCensused(ctx, e.handles.Target(), 0, c.Fingerprint); err != nil || n != 0 {
		t.Fatalf("ApplyCensused under its own census: %d, %v; want 0, nil", n, err)
	}
	if n, err := s.Verify(ctx, e.handles.Source()); err != nil || n != 0 {
		t.Fatalf("Verify = %d, %v; want 0", n, err)
	}
}

// A drained store passes at count 0: its cancelled run with it, named in a
// note, a deleted run's legacy document counted; on a filesystem store the
// fleet, the queue and the bucket are reported not applicable, on Mongo the
// registry is read once, the queue once and the bucket listed once under
// each exact root, its empty roots named in a note.
func TestTheCensusOfADrainedStorePasses(t *testing.T) {
	eachBackend(t, func(t *testing.T, b backend) {
		e := b.new(t)
		seedDrained(t, e)
		rep := mustCensus(t, e)
		notes := strings.Join(rep.Notes, "\n")
		if !strings.Contains(notes, "1 cancelled run(s) pass") {
			t.Fatalf("notes %q do not name the cancelled run that passes", notes)
		}
		switch b.name() {
		case "fs":
			if !strings.Contains(notes, "fleet registry: not applicable") || !strings.Contains(notes, "queue streams: not applicable") ||
				!strings.Contains(notes, "object-storage bucket: not applicable") {
				t.Fatalf("notes %q do not report the fleet, the queue and the bucket not applicable", notes)
			}
		case "mongo":
			if reads, watches := e.fleet.Counts(); reads != 1 || watches != 0 {
				t.Fatalf("the census read the registry %d time(s) and watched it %d, want one read", reads, watches)
			}
			if e.queue.reads != 1 {
				t.Fatalf("the census read the queue %d time(s), want once", e.queue.reads)
			}
			if got, want := e.bucket.served(), listings(exactRoots...); !slices.Equal(got, want) {
				t.Fatalf("the census sent the bucket %v, want %v", got, want)
			}
			if want := "object-storage bucket " + e.blob.Bucket() + ": no object under " + strings.Join(exactRoots, ", "); !strings.Contains(notes, want) {
				t.Fatalf("notes %q do not say %q", notes, want)
			}
		}
		if e := mustEntry(t, e); e.Census == nil || e.Census.Count != 0 || e.Census.Fingerprint != rep.Fingerprint || e.Apply != nil {
			t.Fatalf("entry = %s, want the census recorded, no apply", canon(t, e))
		}
		// An unchanged store fingerprints the same.
		if again := mustCensus(t, e); again.Fingerprint != rep.Fingerprint {
			t.Fatalf("a second census of an unchanged store reads %s, the first %s", again.Fingerprint, rep.Fingerprint)
		}
	})
}

// A run document of the exact format or the incarnation protocol, either
// one alone, refuses the census, a deleted run's included: the predicate
// reads both fields.
func TestTheCensusRefusesAnExactFormatOrAnIncarnationProtocolAlone(t *testing.T) {
	eachBackend(t, func(t *testing.T, b backend) {
		for _, tc := range []struct {
			name string
			doc  runDoc
		}{
			{"format 1 × protocol 1", runDoc{id: "r-p1", status: store.RunStatusFinished, format: 1, protocol: 1}},
			{"format 2 × protocol 0", runDoc{id: "r-f2", status: store.RunStatusFinished, format: 2}},
			{"format 2 × protocol 1", runDoc{id: "r-f2p1", status: store.RunStatusFinished, format: 2, protocol: 1}},
			{"format 1 × protocol 1, deleted", runDoc{id: "r-p1-deleted", status: store.RunStatusFinished, format: 1, protocol: 1, deleted: true}},
			{"format 2 × protocol 0, deleted", runDoc{id: "r-f2-deleted", status: store.RunStatusFinished, format: 2, deleted: true}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				e := b.new(t)
				seedDrained(t, e)
				e.writeRun(t, tc.doc)
				_, err := census(t, e)
				nd := notDrained(t, err)
				if got := offenders(nd); !slices.Equal(got, []string{"premature-run:" + tc.doc.id}) {
					t.Fatalf("offenders = %v, want the %s document alone", got, tc.name)
				}
				if _, ok := entry(t, e); ok {
					t.Fatal("a refused census recorded an entry")
				}
			})
		}
	})
}

// Neither the step's census nor the runner's census of it writes a record:
// the store reads the same before and after, the ledger included for the
// step's own census, and so does a census that refuses; on Mongo every
// request they send the bucket is a listing, and it holds what it held.
func TestTheCensusWritesNothing(t *testing.T) {
	eachBackend(t, func(t *testing.T, b backend) {
		ctx := context.Background()
		e := b.new(t)
		seedDrained(t, e)
		all := e.snapshotAll(t)
		if _, err := (exactbirths.Step{}).Census(ctx, e.handles.Source()); err != nil {
			t.Fatal(err)
		}
		if got := e.snapshotAll(t); got != all {
			t.Fatalf("the step's census wrote:\nbefore %s\n after %s", all, got)
		}
		records := e.snapshot(t)
		mustCensus(t, e)
		if got := e.snapshot(t); got != records {
			t.Fatalf("the runner's census wrote a record:\nbefore %s\n after %s", records, got)
		}
		e.writeRun(t, runDoc{id: "r05-running", status: store.RunStatusRunning})
		all = e.snapshotAll(t)
		if _, err := census(t, e); !errors.Is(err, exactbirths.ErrNotDrained) {
			t.Fatalf("census over a running run: %v, want it refused", err)
		}
		if got := e.snapshotAll(t); got != all {
			t.Fatalf("a refused census wrote:\nbefore %s\n after %s", all, got)
		}
		if b.name() == "mongo" {
			for _, r := range e.bucket.served() {
				if !strings.HasPrefix(r, "LIST ") {
					t.Fatalf("the censuses sent the bucket %v, want listings alone", e.bucket.served())
				}
			}
			if keys := e.bucket.keys(); len(keys) != 0 {
				t.Fatalf("the bucket holds %v after the censuses, want nothing", keys)
			}
		}
	})
}

// The fleet registry is empty: a presence record expired 60 s after its
// last write and no longer lists the process. That proves nothing about the
// runs: every live run the cut strands refuses the census whatever the
// registry says, and only a cancelled one passes among the resumable runs.
func TestAnEmptyRegistryHoldsNoLiveRunPastTheCensus(t *testing.T) {
	refused := map[store.RunStatus]bool{
		store.RunStatusRunning: true, store.RunStatusQueued: true,
		store.RunStatusPausedWaitingHuman: true, store.RunStatusPausedOperator: true, store.RunStatusFailedResumable: true,
		store.RunStatusFinished: false, store.RunStatusFailed: false, store.RunStatusCancelled: false,
	}
	for _, s := range store.AllRunStatuses {
		if _, ok := refused[s]; !ok {
			t.Fatalf("status %q is not in this table: say whether the census refuses it", s)
		}
	}
	if len(refused) != len(store.AllRunStatuses) {
		t.Fatalf("the table names %d statuses, the store %d", len(refused), len(store.AllRunStatuses))
	}
	statuses := make([]store.RunStatus, 0, len(refused))
	for s := range refused {
		statuses = append(statuses, s)
	}
	slices.Sort(statuses)
	eachBackend(t, func(t *testing.T, b backend) {
		for _, s := range statuses {
			t.Run(string(s), func(t *testing.T) {
				e := b.new(t)
				if e.fleet != nil && len(e.fleet.Members) != 0 {
					t.Fatalf("the registry lists %v, want it empty", e.fleet.Members)
				}
				e.writeRun(t, runDoc{id: "r-live", status: s})
				reps, err := census(t, e)
				if !refused[s] {
					if err != nil || reps[0].Count != 0 {
						t.Fatalf("census over a %s run: %+v, %v; want it to pass", s, reps, err)
					}
					return
				}
				nd := notDrained(t, err)
				if len(nd.Offenders) != 1 || nd.Offenders[0] != (exactbirths.Offender{Kind: exactbirths.OffenderRun, Name: "r-live", Detail: string(s)}) {
					t.Fatalf("offenders = %+v, want the %s run named with its status", nd.Offenders, s)
				}
			})
		}
		t.Run("a status the store does not know", func(t *testing.T) {
			e := b.new(t)
			e.writeRun(t, runDoc{id: "r-odd", status: "rebooting"})
			_, err := census(t, e)
			if got := offenders(notDrained(t, err)); !slices.Equal(got, []string{"run:r-odd"}) {
				t.Fatalf("offenders = %v, want the run of an unknown status held", got)
			}
		})
		t.Run("a deleted run is not live", func(t *testing.T) {
			e := b.new(t)
			e.writeRun(t, runDoc{id: "r-gone", status: store.RunStatusRunning, deleted: true})
			mustCensus(t, e)
		})
	})
}

// Without the token the apply is refused before anything is recorded: the
// entry stays the census it was; the same census applies on a binary that
// mints the token.
func TestWithoutTheTokenTheApplyIsRefusedAndTheEntryStaysCensused(t *testing.T) {
	eachBackend(t, func(t *testing.T, b backend) {
		e := b.new(t)
		seedDrained(t, e)
		if _, err := newRunner(t, e, migrate.NewCapabilities()).Census(context.Background(), []string{exactbirths.StepID}); err != nil {
			t.Fatalf("census on a binary without the token: %v", err)
		}
		before := mustEntry(t, e)
		_, err := apply(t, e, migrate.NewCapabilities(), false)
		if !errors.Is(err, migrate.ErrCapabilityMissing) || !strings.Contains(err.Error(), store.ExactBirthsToken) {
			t.Fatalf("apply without the token: %v, want ErrCapabilityMissing naming %s", err, store.ExactBirthsToken)
		}
		if after := mustEntry(t, e); canon(t, after) != canon(t, before) || after.State != migrate.StateCensused {
			t.Fatalf("a refused apply changed the entry:\nbefore %s\n after %s", canon(t, before), canon(t, after))
		}
		reps, err := apply(t, e, withToken, false)
		if err != nil || reps[0].Outcome != migrate.OutcomeApplied {
			t.Fatalf("apply with the token: %+v, %v; want applied", reps, err)
		}
	})
}

// The apply is the claim: it records the token, changes no record and ends
// applied at zero. Then the floor refuses a binary that does not know the
// step and one that knows it without the token, and boots one that mints
// it.
func TestTheApplyIsTheClaimAndTheFloorHoldsEveryBinaryToTheToken(t *testing.T) {
	eachBackend(t, func(t *testing.T, b backend) {
		ctx := context.Background()
		e := b.new(t)
		seedDrained(t, e)
		mustCensus(t, e)
		records := e.snapshot(t)
		reps, err := apply(t, e, withToken, false)
		if err != nil || reps[0].Outcome != migrate.OutcomeApplied || reps[0].Count != 0 || reps[0].State != migrate.StateApplied {
			t.Fatalf("apply: %+v, %v; want applied, nothing changed", reps, err)
		}
		got := mustEntry(t, e)
		if got.Apply == nil || !slices.Equal(got.Apply.Capabilities, []string{store.ExactBirthsToken}) || got.Apply.Changed != 0 || got.Apply.ClaimAcknowledgedAt.IsZero() ||
			got.Verify == nil || got.Verify.Remaining != 0 || kinds(got) != "[census apply-start apply-done]" {
			t.Fatalf("entry = %s, want applied under the token, acknowledged, nothing changed, verify 0", canon(t, got))
		}
		if after := e.snapshot(t); after != records {
			t.Fatalf("the apply wrote a record:\nbefore %s\n after %s", records, after)
		}
		if b.name() == "mongo" {
			if _, watches := e.fleet.Counts(); watches != 1 {
				t.Fatalf("the claim watched the registry %d time(s), want once", watches)
			}
		}
		assertFloor(t, ctx, e, 1)
	})
}

// assertFloor checks the boot floor over e's ledger: a binary that does not
// know the step and one that knows it without the token are refused (want
// 1) or both boot (want 0); a binary that knows the step and mints the
// token always boots.
func assertFloor(t *testing.T, ctx context.Context, e *env, want int) {
	t.Helper()
	older, err := migrate.NewRegistry()
	if err != nil {
		t.Fatal(err)
	}
	knows, err := migrate.NewRegistry(exactbirths.Step{})
	if err != nil {
		t.Fatal(err)
	}
	vs, err := migrate.CheckFloor(ctx, e.ledger, older, withToken)
	if err != nil || len(vs) != want || (want == 1 && (vs[0].StepID != exactbirths.StepID || !strings.Contains(vs[0].Reason, "does not know the step"))) {
		t.Fatalf("the floor of a binary that does not know the step: %v, %v; want %d refusal(s)", vs, err, want)
	}
	vs, err = migrate.CheckFloor(ctx, e.ledger, knows, migrate.NewCapabilities())
	if err != nil || len(vs) != want || (want == 1 && !strings.Contains(vs[0].Reason, store.ExactBirthsToken)) {
		t.Fatalf("the floor of a binary that knows the step without the token: %v, %v; want %d refusal(s) naming the token", vs, err, want)
	}
	if vs, err := migrate.CheckFloor(ctx, e.ledger, knows, withToken); err != nil || len(vs) != 0 {
		t.Fatalf("the floor of a binary that mints the token: %v, %v; want it to boot", vs, err)
	}
}

// A second --apply of the applied step is a recorded no-op: the entry gains
// its apply-noop event and nothing else, and no record moves.
func TestASecondApplyIsANoopThatChangesNothing(t *testing.T) {
	eachBackend(t, func(t *testing.T, b backend) {
		e := b.new(t)
		seedDrained(t, e)
		mustCensus(t, e)
		if _, err := apply(t, e, withToken, false); err != nil {
			t.Fatalf("first apply: %v", err)
		}
		first, records := mustEntry(t, e), e.snapshot(t)
		reps, err := apply(t, e, withToken, false)
		if err != nil || reps[0].Outcome != migrate.OutcomeNoop || reps[0].State != migrate.StateApplied {
			t.Fatalf("second apply: %+v, %v; want a recorded noop", reps, err)
		}
		second := mustEntry(t, e)
		if len(second.History) != len(first.History)+1 || second.History[len(second.History)-1].Kind != migrate.EventApplyNoop {
			t.Fatalf("history after the second apply = %s, want the first's then apply-noop", kinds(second))
		}
		want := first.Clone()
		want.History = append(want.History, second.History[len(second.History)-1])
		want.Revision, want.UpdatedAt = first.Revision+1, second.UpdatedAt
		if canon(t, second) != canon(t, want) {
			t.Fatalf("the second apply changed the entry beyond its apply-noop event:\n got %s\nwant %s", canon(t, second), canon(t, want))
		}
		if after := e.snapshot(t); after != records {
			t.Fatalf("the second apply wrote a record:\nbefore %s\n after %s", records, after)
		}
	})
}

// What moves the fingerprint between --census and --apply refuses the
// apply before its claim: a run born, and on Mongo a message published and
// consumed on a run stream, another bucket bound, or the bucket said
// unconfigured. A message still queued, or an object written under an exact
// root of the bucket, refuses it as not drained. Either way the entry stays
// the census it was.
func TestAMovedSnapshotRefusesTheApply(t *testing.T) {
	eachBackend(t, func(t *testing.T, b backend) {
		for _, tc := range []struct {
			name  string
			mongo bool
			move  func(t *testing.T, e *env)
			want  error
		}{
			{name: "a run born", move: func(t *testing.T, e *env) {
				e.writeRun(t, runDoc{id: "r05-born", status: store.RunStatusFinished, updated: at.Add(time.Hour)})
			}, want: migrate.ErrSnapshotMoved},
			{name: "a message published and consumed", mongo: true, move: func(_ *testing.T, e *env) {
				e.queue.publish(runStream, false)
				e.queue.consume(runStream)
			}, want: migrate.ErrSnapshotMoved},
			{name: "a dead-letter stream appearing empty", mongo: true, move: func(_ *testing.T, e *env) {
				e.queue.publish("ITERION_RUNS_POOL_gpu_DLQ", true)
				e.queue.consume("ITERION_RUNS_POOL_gpu_DLQ")
			}, want: migrate.ErrSnapshotMoved},
			{name: "a message still queued", mongo: true, move: func(_ *testing.T, e *env) {
				e.queue.publish(runStream, false)
			}, want: exactbirths.ErrNotDrained},
			{name: "an object written under an exact root", mongo: true, move: func(_ *testing.T, e *env) {
				e.bucket.put("attachments-v2/r-orphan/a/f.txt")
			}, want: exactbirths.ErrNotDrained},
			{name: "another bucket bound", mongo: true, move: func(t *testing.T, e *env) {
				other := newBucketGateway(t, "exactbirths-other")
				client, err := newFixtureS3(context.Background(), other.url, "exactbirths-other")
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = client.Close() })
				e.handles.WithBucket(client)
			}, want: migrate.ErrSnapshotMoved},
			{name: "the bucket said unconfigured", mongo: true, move: func(_ *testing.T, e *env) {
				e.handles.WithoutBucket("ITERION_S3_BUCKET is not set")
			}, want: migrate.ErrSnapshotMoved},
		} {
			t.Run(tc.name, func(t *testing.T) {
				if tc.mongo && b.name() != "mongo" {
					t.Skip("a filesystem store has no queue and no bucket")
				}
				e := b.new(t)
				seedDrained(t, e)
				mustCensus(t, e)
				before := mustEntry(t, e)
				tc.move(t, e)
				if _, err := apply(t, e, withToken, false); !errors.Is(err, tc.want) {
					t.Fatalf("apply after %s: %v, want %v", tc.name, err, tc.want)
				}
				if after := mustEntry(t, e); canon(t, after) != canon(t, before) {
					t.Fatalf("a refused apply changed the entry:\nbefore %s\n after %s", canon(t, before), canon(t, after))
				}
			})
		}
	})
}

// A live run born after the claim, inside the apply, is found by the
// apply's own census: the store moved, nothing was changed, and the step's
// first claim is undone, the entry censused again with no apply record, so
// the floor of an older binary boots again.
func TestARunBornInsideTheApplyReturnsTheStepToCensused(t *testing.T) {
	eachBackend(t, func(t *testing.T, b backend) {
		e := b.new(t)
		seedDrained(t, e)
		mustCensus(t, e)
		step := &hooked{inApply: func() { e.writeRun(t, runDoc{id: "r05-late", status: store.RunStatusRunning}) }}
		_, err := apply(t, e, withToken, false, step)
		if !errors.Is(err, migrate.ErrSnapshotMoved) || !errors.Is(err, exactbirths.ErrNotDrained) || !strings.Contains(err.Error(), "r05-late") {
			t.Fatalf("apply over a run born inside it: %v, want the store moved, the run named", err)
		}
		got := mustEntry(t, e)
		if got.State != migrate.StateCensused || got.Apply != nil || kinds(got) != "[census apply-failed]" {
			t.Fatalf("entry = %s, want censused again, no apply record, history [census apply-failed]", canon(t, got))
		}
		assertFloor(t, context.Background(), e, 0)
	})
}

// Incarnation run data refuses the census: an entry under the filesystem
// store's protocol-1 root, a document of a run_data_v1_* collection.
func TestTheCensusRefusesIncarnationRunData(t *testing.T) {
	eachBackend(t, func(t *testing.T, b backend) {
		e := b.new(t)
		seedDrained(t, e)
		e.writeRunData(t)
		_, err := census(t, e)
		want := map[string]string{"fs": "run-data:.run-data-v1/f2/r-incarnation", "mongo": "run-data:run_data_v1_events"}[b.name()]
		if got := offenders(notDrained(t, err)); !slices.Equal(got, []string{want}) {
			t.Fatalf("offenders = %v, want %s", got, want)
		}
	})
}

// On Mongo a run_data_v1_* collection the census does not read by name
// refuses it, empty as it is: the census never vouches for a collection it
// did not read.
func TestTheCensusRefusesARunDataCollectionItDoesNotRead(t *testing.T) {
	e := newMongoBackend(t).new(t)
	seedDrained(t, e)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := e.fixtures.(mongoFixtures).db.CreateCollection(ctx, "run_data_v1_future"); err != nil {
		t.Fatalf("create the collection: %v", err)
	}
	_, err := census(t, e)
	nd := notDrained(t, err)
	if got := offenders(nd); !slices.Equal(got, []string{"run-data:run_data_v1_future"}) || !strings.Contains(nd.Offenders[0].Detail, "does not read") {
		t.Fatalf("offenders = %+v, want the collection the census does not read named", nd.Offenders)
	}
}

// The refusal names every offender, in the order the census read them:
// runs by id, then run data, then streams by name, then the bucket's exact
// roots.
func TestTheRefusalNamesEveryOffender(t *testing.T) {
	eachBackend(t, func(t *testing.T, b backend) {
		e := b.new(t)
		seedDrained(t, e)
		e.writeRun(t, runDoc{id: "r10-running", status: store.RunStatusRunning})
		e.writeRun(t, runDoc{id: "r11-human", status: store.RunStatusPausedWaitingHuman})
		e.writeRun(t, runDoc{id: "r12-exact", status: store.RunStatusFailedResumable, format: 2})
		e.writeRunData(t)
		want := []string{"run:r10-running", "run:r11-human", "premature-run:r12-exact", "run:r12-exact"}
		switch b.name() {
		case "fs":
			want = append(want, "run-data:.run-data-v1/f2/r-incarnation")
		case "mongo":
			want = append(want, "run-data:run_data_v1_events")
			e.queue.publish(runStream, false)
			e.queue.publish("ITERION_RUNS_POOL_gpu_DLQ", true)
			e.bucket.put("tools-v2/r12-exact/u/output", "run-data-v1/f2/r-incarnation/birth-1/events")
			want = append(want, "stream:"+runStream, "stream:ITERION_RUNS_POOL_gpu_DLQ", "object:run-data-v1/", "object:tools-v2/")
		}
		_, err := census(t, e)
		nd := notDrained(t, err)
		if got := offenders(nd); !slices.Equal(got, want) {
			t.Fatalf("offenders = %v, want %v", got, want)
		}
		for _, o := range nd.Offenders {
			if !strings.Contains(err.Error(), o.String()) {
				t.Fatalf("the refusal %q does not name %s", err, o)
			}
		}
	})
}

// A filesystem store has no fleet registry: the census, and the live census
// of the claim, run under the ledger's cross-process lock instead, and the
// report says the fleet and the queue do not apply.
func TestOnAFilesystemStoreTheCensusAndTheClaimHoldTheLedgerLock(t *testing.T) {
	e := fsBackend{}.new(t)
	seedDrained(t, e)
	lock := filepath.Join(e.locator, migrate.FSLedgerFile+".lock")
	var held []bool
	step := &hooked{inCensus: func() {
		lk, err := store.AcquireFileLock(lock, "exact-births test probe")
		if err == nil {
			_ = lk.Unlock()
		}
		held = append(held, err != nil)
	}}
	reps, err := census(t, e, step)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(held, []bool{true}) {
		t.Fatalf("the ledger lock was held at the census: %v, want [true]", held)
	}
	if !strings.Contains(strings.Join(reps[0].Notes, "\n"), "fleet registry: not applicable") {
		t.Fatalf("census notes %v do not report the fleet not applicable", reps[0].Notes)
	}
	reps, err = apply(t, e, withToken, false, step)
	if err != nil || reps[0].Outcome != migrate.OutcomeApplied {
		t.Fatalf("apply: %+v, %v", reps, err)
	}
	if !slices.Equal(held, []bool{true, true}) {
		t.Fatalf("the ledger lock was held at the census and the claim's census: %v, want [true true]", held)
	}
}

// The census reads the runs the filesystem store itself wrote, through its
// own field names: the live runs it strands refuse it, a deleted run's
// directory holds no document, and once they end the census passes.
func TestTheCensusReadsTheRunsTheFilesystemStoreWrote(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	s, err := store.New(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range []struct {
		id     string
		status store.RunStatus
	}{
		{"r1-running", store.RunStatusRunning},
		{"r2-operator", store.RunStatusPausedOperator},
		{"r3-resumable", store.RunStatusFailedResumable},
		{"r4-finished", store.RunStatusFinished},
		{"r5-cancelled", store.RunStatusCancelled},
		{"r6-deleted", store.RunStatusFinished},
	} {
		if _, err := s.CreateRun(ctx, r.id, "wf", nil); err != nil {
			t.Fatal(err)
		}
		if err := s.UpdateRunStatus(ctx, r.id, r.status, ""); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.DeleteRun(ctx, "r6-deleted"); err != nil {
		t.Fatal(err)
	}
	e, release, err := fsBackend{}.reopen(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(release)
	_, err = census(t, e)
	if got, want := offenders(notDrained(t, err)), []string{"run:r1-running", "run:r2-operator", "run:r3-resumable"}; !slices.Equal(got, want) {
		t.Fatalf("offenders = %v, want %v", got, want)
	}
	for _, id := range []string{"r1-running", "r2-operator", "r3-resumable"} {
		if err := s.UpdateRunStatus(ctx, id, store.RunStatusFinished, ""); err != nil {
			t.Fatal(err)
		}
	}
	rep := mustCensus(t, e)
	if !strings.Contains(strings.Join(rep.Notes, "\n"), "1 cancelled run(s) pass") {
		t.Fatalf("notes %v do not name the cancelled run", rep.Notes)
	}
}
