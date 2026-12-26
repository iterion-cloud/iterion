package main

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/iterion-cloud/iterion/pkg/migrate"
	"github.com/iterion-cloud/iterion/pkg/migrate/epoch"
	"github.com/iterion-cloud/iterion/pkg/queue"
	natsq "github.com/iterion-cloud/iterion/pkg/queue/nats"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// requirementsOnly is a step that declares req and does nothing else: what
// the binder reads of a step is its requirements.
type requirementsOnly struct{ req migrate.Requirements }

func (requirementsOnly) ID() string                                            { return "requirements-only" }
func (requirementsOnly) Summary() string                                       { return "a step that declares its requirements" }
func (s requirementsOnly) Requirements() migrate.Requirements                  { return s.req }
func (requirementsOnly) Verify(context.Context, migrate.Source) (int64, error) { return 0, nil }
func (requirementsOnly) Census(context.Context, migrate.Source) (migrate.Census, error) {
	return migrate.Census{}, errors.New("not run")
}
func (requirementsOnly) Apply(context.Context, migrate.Target, int64) (int64, error) {
	return 0, errors.New("not run")
}

type noFleet struct{}

func (noFleet) FleetMembers(context.Context) ([]queue.FleetMember, error) { return nil, nil }
func (noFleet) WatchFleet(context.Context, time.Duration, func([]queue.FleetMember) error) error {
	return nil
}

type noQueue struct{}

func (noQueue) QueueStreams(context.Context) ([]migrate.QueueStream, []string, error) {
	return nil, nil, nil
}

// openings records what the binder opened and closed.
type openings struct {
	fleet, drain, closed []string
	drainErr             error
}

func (o *openings) queue() migrateEpochQueue {
	return migrateEpochQueue{
		fleet: func(context.Context) (migrate.FleetWatcher, func(), error) {
			o.fleet = append(o.fleet, "open")
			return noFleet{}, func() { o.closed = append(o.closed, "fleet") }, nil
		},
		drain: func(context.Context) (migrate.QueueReader, func(), error) {
			o.drain = append(o.drain, "open")
			if o.drainErr != nil {
				return nil, nil, o.drainErr
			}
			return noQueue{}, func() { o.closed = append(o.closed, "drain") }, nil
		},
	}
}

// mongoShapedHandles are Mongo handles over a client that never reaches a
// server: the binder reads the backend alone.
func mongoShapedHandles(t *testing.T) *migrate.Handles {
	t.Helper()
	cli, err := mongo.Connect(options.Client().ApplyURI("mongodb://127.0.0.1:1").SetServerSelectionTimeout(time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cli.Disconnect(context.Background()) })
	h, err := migrate.ForMongo(cli.Database("unreached"))
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// `migrate epoch` binds on a Mongo store what the selected steps read of
// the queue, at --census, --apply and --resume: the fleet registry for a
// step with a fleet rule, the run and dead-letter streams for a step that
// declares QueueDrain, each once; neither at --verify or --abort, nor on a
// filesystem store.
func TestMigrateEpochBindsTheQueueReadersTheStepsRead(t *testing.T) {
	ctx := context.Background()
	drained := requirementsOnly{migrate.Requirements{FleetEmpty: true, QueueDrain: true}}
	guarded := requirementsOnly{migrate.Requirements{FleetGuard: true, Capabilities: []string{"cap"}}}
	plain := requirementsOnly{}
	for _, tc := range []struct {
		name         string
		mode         string
		fs           bool
		steps        []migrate.Step
		fleet, drain bool
	}{
		{name: "census of a step that drains", mode: "census", steps: []migrate.Step{drained}, fleet: true, drain: true},
		{name: "apply of a step that drains", mode: "apply", steps: []migrate.Step{plain, drained}, fleet: true, drain: true},
		{name: "resume of a step that drains", mode: "resume", steps: []migrate.Step{drained, guarded}, fleet: true, drain: true},
		{name: "census of a fleet-guarded step", mode: "census", steps: []migrate.Step{guarded}, fleet: true},
		{name: "census of a step that reads neither", mode: "census", steps: []migrate.Step{plain}},
		{name: "verify", mode: "verify", steps: []migrate.Step{drained}},
		{name: "abort", mode: "abort", steps: []migrate.Step{drained}},
		{name: "a filesystem store", mode: "census", fs: true, steps: []migrate.Step{drained}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var h *migrate.Handles
			if tc.fs {
				var err error
				if h, err = migrate.OpenFS(t.TempDir()); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = h.Close() })
			} else {
				h = mongoShapedHandles(t)
			}
			var o openings
			closeQueue, err := bindMigrateEpochQueue(ctx, tc.mode, h, tc.steps, o.queue())
			if err != nil {
				t.Fatal(err)
			}
			if got, want := len(o.fleet), map[bool]int{true: 1}[tc.fleet]; got != want {
				t.Fatalf("the fleet registry was opened %d time(s), want %d", got, want)
			}
			if got, want := len(o.drain), map[bool]int{true: 1}[tc.drain]; got != want {
				t.Fatalf("the drain reader was opened %d time(s), want %d", got, want)
			}
			if bound := h.Source().Queue != nil; bound != tc.drain {
				t.Fatalf("the census source carries a queue reader: %v, want %v", bound, tc.drain)
			}
			if bound := h.Target().Source.Queue != nil; bound != tc.drain {
				t.Fatalf("the apply's source carries a queue reader: %v, want %v", bound, tc.drain)
			}
			closeQueue()
			if len(o.closed) != len(o.fleet)+len(o.drain) {
				t.Fatalf("closed %v, want every reader opened closed", o.closed)
			}
		})
	}

	t.Run("a drain reader that does not open closes the fleet registry", func(t *testing.T) {
		h := mongoShapedHandles(t)
		boom := errors.New("broker unreachable")
		o := openings{drainErr: boom}
		if _, err := bindMigrateEpochQueue(ctx, "census", h, []migrate.Step{drained}, o.queue()); !errors.Is(err, boom) {
			t.Fatalf("bind: %v, want the drain reader's error", err)
		}
		if !slices.Equal(o.closed, []string{"fleet"}) || h.Source().Queue != nil {
			t.Fatalf("closed %v, queue bound %v; want the fleet registry closed, no queue bound", o.closed, h.Source().Queue != nil)
		}
	})
}

// The exact-births step, registered in the iterion_exact build, is one the
// binder opens both readers for; a release build does not register it.
func TestMigrateEpochBindsBothReadersForTheExactBirthsStep(t *testing.T) {
	reg, err := epoch.Registry()
	if err != nil {
		t.Fatal(err)
	}
	steps, err := reg.Select([]string{"exact-births"})
	if !store.ExactQualificationBuild() {
		if err == nil {
			t.Fatalf("a release build selects %v as exact-births, want it unregistered", steps)
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	var o openings
	closeQueue, err := bindMigrateEpochQueue(context.Background(), "census", mongoShapedHandles(t), steps, o.queue())
	if err != nil {
		t.Fatal(err)
	}
	closeQueue()
	if len(o.fleet) != 1 || len(o.drain) != 1 {
		t.Fatalf("the binder opened the fleet registry %d time(s) and the drain reader %d for exact-births, want each once", len(o.fleet), len(o.drain))
	}
}

type drainState struct {
	st  natsq.DrainState
	err error
}

func (d drainState) RunStreams(context.Context) (natsq.DrainState, error) { return d.st, d.err }

// The drain reader reaches the migrate seam field for field: name, kind,
// depth and last sequence, and the absent shared streams; its error stays
// its error.
func TestTheDrainReaderReachesTheMigrateSeamFieldForField(t *testing.T) {
	ctx := context.Background()
	got, absent, err := drainQueueReader{r: drainState{st: natsq.DrainState{
		Streams: []natsq.StreamState{
			{Name: "ITERION_RUNS", Msgs: 1, LastSeq: 7},
			{Name: "ITERION_RUNS_POOL_gpu_DLQ", Pool: "gpu", DLQ: true, Msgs: 2, LastSeq: 9},
		},
		Absent: []string{"ITERION_RUNS_DLQ"},
	}}}.QueueStreams(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want := []migrate.QueueStream{
		{Name: "ITERION_RUNS", Messages: 1, LastSeq: 7},
		{Name: "ITERION_RUNS_POOL_gpu_DLQ", DeadLetter: true, Messages: 2, LastSeq: 9},
	}
	if !slices.Equal(got, want) || !slices.Equal(absent, []string{"ITERION_RUNS_DLQ"}) {
		t.Fatalf("QueueStreams = %+v, absent %v; want %+v, [ITERION_RUNS_DLQ]", got, absent, want)
	}
	boom := errors.New("listing failed")
	if _, _, err := (drainQueueReader{r: drainState{err: boom}}).QueueStreams(ctx); !errors.Is(err, boom) {
		t.Fatalf("QueueStreams over a failed read: %v, want its error", err)
	}
}
