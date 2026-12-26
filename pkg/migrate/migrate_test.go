package migrate_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/iterion-cloud/iterion/pkg/migrate"
	"github.com/iterion-cloud/iterion/pkg/migrate/migratetest"
)

func TestFSLedgerContract(t *testing.T) {
	migratetest.LedgerContract(t, func(t *testing.T) migrate.Ledger {
		return migrate.NewFSLedger(t.TempDir())
	})
}

func TestFSEnforcementActivation(t *testing.T) {
	migratetest.ActivationContract(t, migratetest.FSBackend{})
}

func TestFSRunnerContract(t *testing.T) {
	migratetest.RunnerContract(t, migratetest.FSBackend{})
}

func TestFSCensusContract(t *testing.T) {
	migratetest.CensusContract(t, migratetest.FSBackend{})
}

func TestFSKillMidApplyThenResume(t *testing.T) {
	migratetest.KillMidApply(t, migratetest.FSBackend{}, "TestFSMigrateHelperProcess")
}

// TestFSMigrateHelperProcess is the child TestFSKillMidApplyThenResume
// re-runs; it skips in a normal run.
func TestFSMigrateHelperProcess(t *testing.T) {
	migratetest.HelperProcess(t, migratetest.FSBackend{})
}

func TestFSLedgerLivesUnderTheStoreRoot(t *testing.T) {
	root := t.TempDir()
	l := migrate.NewFSLedger(root)
	if want := filepath.Join(root, migrate.FSLedgerFile); l.Path() != want {
		t.Fatalf("ledger path = %s, want %s", l.Path(), want)
	}
	if _, err := l.Swap(context.Background(), migrate.Entry{}, migrate.Entry{StepID: "s1", State: migrate.StateCensused}); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(l.Path())
	if err != nil {
		t.Fatalf("the swap wrote no ledger file: %v", err)
	}
	if !strings.Contains(string(b), `"format": 1`) || !strings.Contains(string(b), `"step_id": "s1"`) {
		t.Fatalf("ledger file = %s, want format 1 and the entry", b)
	}
	leftovers, err := filepath.Glob(filepath.Join(root, "."+migrate.FSLedgerFile+".atomic-*"))
	if err != nil || len(leftovers) != 0 {
		t.Fatalf("the atomic write left temp files: %v (%v)", leftovers, err)
	}
}

func TestFSLedgerRefusesAFileItCannotRead(t *testing.T) {
	ctx := context.Background()
	for name, content := range map[string]string{
		"newer format": `{"format": 2, "entries": []}`,
		"no format":    `{"entries": []}`,
		"not json":     `{"format": 1, "entries": [`,
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			l := migrate.NewFSLedger(root)
			if err := os.WriteFile(l.Path(), []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := l.Entries(ctx); err == nil {
				t.Fatal("Entries read a ledger it cannot interpret")
			}
			if _, err := l.Swap(ctx, migrate.Entry{}, migrate.Entry{StepID: "s1", State: migrate.StateCensused}); err == nil {
				t.Fatal("Swap overwrote a ledger it cannot interpret")
			}
			if b, _ := os.ReadFile(l.Path()); string(b) != content {
				t.Fatalf("the refused swap rewrote the file: %s", b)
			}
		})
	}
}

func TestOpenFSRefusesAMissingRoot(t *testing.T) {
	if _, err := migrate.OpenFS(filepath.Join(t.TempDir(), "absent")); err == nil {
		t.Fatal("OpenFS opened a store root that does not exist")
	}
	if _, err := migrate.OpenFS(""); err == nil {
		t.Fatal("OpenFS accepted an empty root")
	}
}

// A writing aggregation is refused before it leaves the process: the
// client below points at nothing, so reaching the network would fail
// with a server-selection error instead of ErrReadOnly. The live
// counterpart runs in pkg/store/mongo's runner contract.
func TestReadOnlyMongoHandleRefusesWritingStagesBeforeTheNetwork(t *testing.T) {
	cli, err := mongo.Connect(options.Client().ApplyURI("mongodb://127.0.0.1:1").SetServerSelectionTimeout(1))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cli.Disconnect(context.Background()) })
	h, err := migrate.ForMongo(cli.Database("ro"))
	if err != nil {
		t.Fatal(err)
	}
	coll := h.Source().Mongo.Collection("c")
	for _, stage := range []string{"$out", "$merge"} {
		_, err := coll.Aggregate(context.Background(), mongo.Pipeline{
			{{Key: "$match", Value: bson.D{}}},
			{{Key: stage, Value: "other"}},
		})
		if !errors.Is(err, migrate.ErrReadOnly) {
			t.Errorf("aggregate ending in %s: err = %v, want ErrReadOnly", stage, err)
		}
	}
}

func TestRegistryValidatesAndOrders(t *testing.T) {
	step := func(id string) migrate.Step { return &migratetest.RecordsStep{StepID: id} }
	if _, err := migrate.NewRegistry(step("ok"), step("ok")); err == nil {
		t.Fatal("a duplicate id was registered")
	}
	for _, bad := range []string{"", "Upper", "has space", "a/b", "-lead"} {
		if _, err := migrate.NewRegistry(step(bad)); err == nil {
			t.Errorf("id %q was registered", bad)
		}
	}
	if _, err := migrate.NewRegistry(&migratetest.RecordsStep{StepID: "c", Caps: []string{""}}); err == nil {
		t.Fatal("an empty capability name was registered")
	}
	reg, err := migrate.NewRegistry(step("v8-020-b"), step("v8-010-a"), step("v8.030.c"))
	if err != nil {
		t.Fatal(err)
	}
	got, err := reg.Select([]string{"v8.030.c", "v8-020-b"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].ID() != "v8-020-b" || got[1].ID() != "v8.030.c" {
		t.Fatalf("Select kept the caller's order or lost a step: %v", []string{got[0].ID(), got[1].ID()})
	}
	if _, err := reg.Select([]string{"unknown"}); err == nil {
		t.Fatal("Select accepted an unknown id")
	}
	if all, _ := reg.Select(nil); len(all) != 3 || all[0].ID() != "v8-020-b" {
		t.Fatal("Select(nil) is not every step in registration order")
	}
}

func TestRegistryValidatesCensusItems(t *testing.T) {
	item := func(id string, version int) migrate.CensusItem {
		return &migratetest.RecordsItem{ItemID: id, ItemVersion: version}
	}
	reg, err := migrate.NewRegistry(&migratetest.RecordsStep{StepID: "a-step"})
	if err != nil {
		t.Fatal(err)
	}
	for name, items := range map[string][]migrate.CensusItem{
		"duplicate id":    {item("dup", 1), item("dup", 1)},
		"step id":         {item("a-step", 1)},
		"malformed id":    {item("Upper", 1)},
		"version zero":    {&migratetest.RecordsItem{ItemID: "v0", ItemVersion: -1}},
		"nil census item": {nil},
	} {
		if _, err := reg.WithCensusItems(items...); err == nil {
			t.Errorf("%s: the census items were registered", name)
		}
	}
	with, err := reg.WithCensusItems(item("z-last", 2), item("a-first", 1))
	if err != nil {
		t.Fatal(err)
	}
	got := with.CensusItems()
	if len(got) != 2 || got[0].ID() != "z-last" || got[1].ID() != "a-first" || got[0].Version() != 2 {
		t.Fatalf("census items lost their registration order or version: %v", got)
	}
	if len(with.Steps()) != 1 || len(reg.CensusItems()) != 0 {
		t.Fatal("WithCensusItems dropped the steps or changed the registry it was called on")
	}
}

func TestFingerprintIsStableAndUnambiguous(t *testing.T) {
	sum := func(step string, parts ...[]string) string {
		f := migrate.NewFingerprint(step)
		for _, p := range parts {
			f.Add(p...)
		}
		return f.Sum()
	}
	if a, b := sum("s", []string{"x"}, []string{"y"}), sum("s", []string{"x"}, []string{"y"}); a != b {
		t.Fatal("the same records gave two fingerprints")
	}
	if sum("s", []string{"ab", "c"}) == sum("s", []string{"a", "bc"}) {
		t.Fatal("part boundaries do not reach the digest")
	}
	if sum("s", []string{"a", "b"}) == sum("s", []string{"a"}, []string{"b"}) {
		t.Fatal("record boundaries do not reach the digest")
	}
	if sum("s1", []string{"x"}) == sum("s2", []string{"x"}) {
		t.Fatal("two steps reading the same records share a fingerprint")
	}
	if !strings.HasPrefix(sum("s"), "sha256:") {
		t.Fatal("fingerprint lacks its algorithm prefix")
	}
}

func TestRunnerRefusesAnIncompleteSetup(t *testing.T) {
	reg, _ := migrate.NewRegistry()
	h, err := migrate.OpenFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Close() })
	l := migrate.NewFSLedger(t.TempDir())
	for name, r := range map[string]*migrate.Runner{
		"no registry": {Ledger: l, Handles: h, Actor: "a"},
		"no ledger":   {Registry: reg, Handles: h, Actor: "a"},
		"no handles":  {Registry: reg, Ledger: l, Actor: "a"},
		"no actor":    {Registry: reg, Ledger: l, Handles: h},
	} {
		if _, err := r.Census(context.Background(), nil); err == nil {
			t.Errorf("%s: the runner ran", name)
		}
	}
}

func TestACensusMustReturnAFingerprintAndACount(t *testing.T) {
	root := t.TempDir()
	h, err := migrate.OpenFS(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Close() })
	for name, c := range map[string]migrate.Census{
		"empty fingerprint": {Count: 1},
		"negative count":    {Fingerprint: "sha256:x", Count: -1},
	} {
		reg, err := migrate.NewRegistry(&fixedCensus{c: c})
		if err != nil {
			t.Fatal(err)
		}
		r := &migrate.Runner{Registry: reg, Ledger: migrate.NewFSLedger(root), Handles: h, Actor: "a"}
		if _, err := r.Census(context.Background(), nil); err == nil {
			t.Errorf("%s: the census was accepted", name)
		}
	}
}

type fixedCensus struct{ c migrate.Census }

func (f *fixedCensus) ID() string                                            { return "fixed" }
func (f *fixedCensus) Summary() string                                       { return "fixed census" }
func (f *fixedCensus) Requirements() migrate.Requirements                    { return migrate.Requirements{} }
func (f *fixedCensus) Verify(context.Context, migrate.Source) (int64, error) { return 0, nil }
func (f *fixedCensus) Census(context.Context, migrate.Source) (migrate.Census, error) {
	return f.c, nil
}
func (f *fixedCensus) Apply(context.Context, migrate.Target, int64) (int64, error) { return 0, nil }

// failingStep is a step whose every apply fails, naming its attempt.
type failingStep struct{ attempts int }

func (*failingStep) ID() string                         { return "always-fails" }
func (*failingStep) Summary() string                    { return "an apply that always fails" }
func (*failingStep) Requirements() migrate.Requirements { return migrate.Requirements{} }
func (*failingStep) Census(context.Context, migrate.Source) (migrate.Census, error) {
	return migrate.Census{Fingerprint: "sha256:fixed", Count: 1}, nil
}
func (s *failingStep) Apply(context.Context, migrate.Target, int64) (int64, error) {
	s.attempts++
	return 0, fmt.Errorf("attempt %d fails", s.attempts)
}
func (*failingStep) Verify(context.Context, migrate.Source) (int64, error) { return 1, nil }

// An apply that fails again and again keeps the last HistoryFailuresKept
// failures in its entry's history and counts the ones before them: one
// failure past the cap drops the oldest, and every other action stays.
func TestTheHistoryKeepsTheLastFailedAppliesAndCountsTheRest(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	h, err := migrate.OpenFS(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Close() })
	step := &failingStep{}
	reg, err := migrate.NewRegistry(step)
	if err != nil {
		t.Fatal(err)
	}
	ledger := migrate.NewFSLedger(root)
	r := &migrate.Runner{Registry: reg, Ledger: ledger, Handles: h, Capabilities: migrate.NewCapabilities(), Actor: "history-test"}
	if _, err := r.Census(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Apply(ctx, nil, migrate.ApplyOptions{}); err == nil {
		t.Fatal("the failing apply succeeded")
	}
	for range migrate.HistoryFailuresKept {
		if _, err := r.Apply(ctx, nil, migrate.ApplyOptions{Resume: true}); err == nil {
			t.Fatal("the failing resume succeeded")
		}
	}
	e, ok, err := ledger.Entry(ctx, step.ID())
	if err != nil || !ok {
		t.Fatalf("entry: ok %v err %v", ok, err)
	}
	kinds := map[migrate.EventKind]int{}
	var failures []string
	for _, ev := range e.History {
		kinds[ev.Kind]++
		if ev.Kind == migrate.EventApplyFailed {
			failures = append(failures, ev.Error)
		}
	}
	if step.attempts != migrate.HistoryFailuresKept+1 {
		t.Fatalf("%d attempts, want %d", step.attempts, migrate.HistoryFailuresKept+1)
	}
	if len(failures) != migrate.HistoryFailuresKept || e.FailuresDropped != 1 {
		t.Fatalf("history lists %d failed applies and counts %d dropped, want %d listed and 1 dropped", len(failures), e.FailuresDropped, migrate.HistoryFailuresKept)
	}
	if strings.Contains(failures[0], "attempt 1 fails") || !strings.Contains(failures[len(failures)-1], fmt.Sprintf("attempt %d fails", step.attempts)) {
		t.Fatalf("failures kept run from %q to %q, want the oldest dropped and the last kept", failures[0], failures[len(failures)-1])
	}
	if kinds[migrate.EventCensus] != 1 || kinds[migrate.EventApplyStart] != 1 || kinds[migrate.EventResume] != migrate.HistoryFailuresKept {
		t.Fatalf("history kinds %v: an action other than a failed apply was dropped", kinds)
	}
}

// boundStep is a census-bound step whose store reads as fingerprint
// sha256:<version> and bound bound:<version>: it records the bound each
// apply is given, and its first apply changes a record and then fails.
type boundStep struct {
	version int
	given   []string
	plain   int
}

func (*boundStep) ID() string                         { return "census-bound" }
func (*boundStep) Summary() string                    { return "an apply held to its census" }
func (*boundStep) Requirements() migrate.Requirements { return migrate.Requirements{} }
func (s *boundStep) Census(context.Context, migrate.Source) (migrate.Census, error) {
	return migrate.Census{Fingerprint: fmt.Sprintf("sha256:%d", s.version), Bound: fmt.Sprintf("bound:%d", s.version), Count: 1}, nil
}
func (s *boundStep) Apply(context.Context, migrate.Target, int64) (int64, error) {
	s.plain++
	return 0, errors.New("the runner called Apply on a census-bound step")
}
func (s *boundStep) ApplyCensused(_ context.Context, _ migrate.Target, _ int64, bound string) (int64, error) {
	s.given = append(s.given, bound)
	if len(s.given) == 1 {
		return 1, errors.New("one record changed, then the apply fails")
	}
	return 1, nil
}
func (s *boundStep) Verify(context.Context, migrate.Source) (int64, error) {
	if len(s.given) < 2 {
		return 1, nil
	}
	return 0, nil
}
func (*boundStep) AppliedNotes(changed int64) []string {
	return []string{fmt.Sprintf("%d record(s) changed", changed)}
}

// The runner hands a census-bound step the bound of the live census it
// takes before the apply — on --apply, a census that fingerprints as the
// one the ledger recorded; on --resume, the census the resume runs under —
// never the fingerprint the ledger records, and never calls its plain
// Apply; an apply that changed records and then failed still reports the
// step's notes and stays applying.
func TestTheRunnerHoldsACensusBoundApplyToItsCensus(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	h, err := migrate.OpenFS(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Close() })
	step := &boundStep{version: 1}
	reg, err := migrate.NewRegistry(step)
	if err != nil {
		t.Fatal(err)
	}
	r := &migrate.Runner{Registry: reg, Ledger: migrate.NewFSLedger(root), Handles: h, Capabilities: migrate.NewCapabilities(), Actor: "bound-test"}
	if _, err := r.Census(ctx, nil); err != nil {
		t.Fatal(err)
	}
	reps, err := r.Apply(ctx, nil, migrate.ApplyOptions{})
	if err == nil {
		t.Fatal("the failing apply succeeded")
	}
	if fmt.Sprint(step.given) != "[bound:1]" || step.plain != 0 {
		t.Fatalf("the apply was given %v and Apply was called %d time(s), want the census's bound and never", step.given, step.plain)
	}
	if notes := strings.Join(reps[0].Notes, "\n"); reps[0].Outcome != migrate.OutcomeFailed || !strings.Contains(notes, "1 record(s) changed") {
		t.Fatalf("the failed apply's report = %+v, want the step's notes for the record it changed", reps[0])
	}
	if e, ok, err := r.Ledger.Entry(ctx, step.ID()); err != nil || !ok || e.State != migrate.StateApplying || e.Apply == nil || e.Apply.Fingerprint != "sha256:1" {
		t.Fatalf("after the failed apply: %+v %v %v, want applying under the recorded fingerprint", e, ok, err)
	}
	step.version = 2
	reps, err = r.Apply(ctx, nil, migrate.ApplyOptions{Resume: true})
	if err != nil || reps[0].Outcome != migrate.OutcomeApplied {
		t.Fatalf("resume: %+v %v, want applied", reps, err)
	}
	if want := []string{"bound:1", "bound:2"}; fmt.Sprint(step.given) != fmt.Sprint(want) || step.plain != 0 {
		t.Fatalf("the applies were given %v and Apply was called %d time(s), want %v and never", step.given, step.plain, want)
	}
	e, ok, err := r.Ledger.Entry(ctx, step.ID())
	if err != nil || !ok || e.State != migrate.StateApplied {
		t.Fatalf("after the resume: %+v %v %v, want applied", e, ok, err)
	}
	if done := e.History[len(e.History)-1]; done.Kind != migrate.EventApplyDone || done.Fingerprint != "sha256:2" {
		t.Fatalf("the last event = %+v, want apply-done recording the fingerprint of the census the resume ran under", done)
	}
}
