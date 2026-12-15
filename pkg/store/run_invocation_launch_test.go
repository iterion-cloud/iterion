package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"math/big"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/valuecodec"
)

// TestLaunchBirthInvocationOwnsItsLegacyBirth: on a store whose policy births
// legacy, a launch preimage's birth (LaunchBirthInvocation) is owned as a
// NewLegacyRunInvocation's is: OwnedBirth, the original birth snapshot of the
// receipt, and a context bound to the born run's legacy format alone, with no
// data binding. A second birth of the same ID is refused, owned by no one,
// and leaves the first run untouched.
func TestLaunchBirthInvocationOwnsItsLegacyBirth(t *testing.T) {
	t.Parallel()
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	birth := func(value string) (PreparedRunInvocation, error) {
		p, err := FreezeRunLaunch(ctx, &Run{ID: "launched", WorkflowName: "wf", Inputs: map[string]any{"value": value}})
		if err != nil {
			t.Fatal(err)
		}
		return PrepareRunInvocation(ctx, s, LaunchBirthInvocation{Preimage: p})
	}
	prepared, err := birth("first")
	if err != nil {
		t.Fatal(err)
	}
	binding, expected, owned := prepared.OriginalBirth()
	if !prepared.OwnedBirth || !owned || binding != (RunValueFormat{RunID: "launched", Format: LegacyValueFormat}) || expected.Epoch != prepared.Run.ExecutionEpoch || expected.Version != 1 || expected.Status != RunStatusRunning {
		t.Fatalf("birth owned %v, original %+v %+v %v, want an owned legacy birth of its receipt", prepared.OwnedBirth, binding, expected, owned)
	}
	if id, ok := prepared.OriginalBirthID(); !ok || id != prepared.Run.BirthID {
		t.Fatalf("original birth ID %q %v, want the receipt's %q", id, ok, prepared.Run.BirthID)
	}
	if err := RequireRunValueFormat(prepared.Context, "launched"); err != nil {
		t.Fatalf("the prepared context is not bound to the born run: %v", err)
	}
	if _, bound := RunDataBindingFrom(prepared.Context); bound {
		t.Fatal("the prepared context of a legacy birth carries a data binding, which a NewLegacyRunInvocation's does not")
	}
	duplicate, err := birth("overwritten")
	if !errors.Is(err, fs.ErrExist) || duplicate.OwnedBirth || duplicate.Context != nil {
		t.Fatalf("a second birth of the ID = %+v, %v, want refused and owned by no one", duplicate, err)
	}
	if r, err := s.LoadRun(ctx, "launched"); err != nil || r.Inputs["value"] != "first" {
		t.Fatalf("the second birth changed the run: %+v %v", r, err)
	}
}

// cancelAfterInsert is a launch creator whose birth's Insert cancels its
// caller once the birth is inserted.
type cancelAfterInsert struct {
	*FilesystemRunStore
	cancel context.CancelFunc
}

func (s *cancelAfterInsert) SealRunLaunch(ctx context.Context, p *RunLaunchPreimage) (RunLaunchBirth, error) {
	birth, err := s.FilesystemRunStore.SealRunLaunch(ctx, p)
	if err != nil {
		return nil, err
	}
	return &cancellingBirth{RunLaunchBirth: birth, cancel: s.cancel}, nil
}

type cancellingBirth struct {
	RunLaunchBirth
	cancel context.CancelFunc
}

func (b *cancellingBirth) Insert(ctx context.Context) error {
	if err := b.RunLaunchBirth.Insert(ctx); err != nil {
		return err
	}
	b.cancel()
	return nil
}

func (b *cancellingBirth) receipt() (*Run, error) { return b.RunLaunchBirth.receipt() }

// TestLaunchBirthInvocationRetainsABirthCancelledAfterItsInsert: a birth
// inserted while its context is being cancelled is still the caller's, as a
// NewLegacyRunInvocation's is: the prepared invocation owns it, its context
// is bound to it, and the cancellation is returned beside it, so the caller
// retires the birth it made.
func TestLaunchBirthInvocationRetainsABirthCancelledAfterItsInsert(t *testing.T) {
	t.Parallel()
	fsStore, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s := &cancelAfterInsert{FilesystemRunStore: fsStore, cancel: cancel}
	p, err := FreezeRunLaunch(ctx, &Run{ID: "cancelled", WorkflowName: "wf"})
	if err != nil {
		t.Fatal(err)
	}
	prepared, err := PrepareRunInvocation(ctx, s, LaunchBirthInvocation{Preimage: p})
	if !errors.Is(err, context.Canceled) || !prepared.OwnedBirth || prepared.Context == nil {
		t.Fatalf("invocation %+v error %v, want the owned birth beside the cancellation", prepared, err)
	}
	if err := RequireRunValueFormat(context.WithoutCancel(prepared.Context), "cancelled"); err != nil {
		t.Fatal(err)
	}
	if _, err := fsStore.LoadRun(t.Context(), "cancelled"); err != nil {
		t.Fatalf("the cancelled birth is not on the store: %v", err)
	}
}

// launchCreatorHidden is a store that births no launch preimage: it is a
// RunStore and nothing else.
type launchCreatorHidden struct{ RunStore }

// TestLaunchBirthInvocationOnAStoreThatBirthsNoPreimage: a store that is no
// RunLaunchCreator births the preimage's creation spec, legacy, as a
// NewLegacyRunInvocation does on it, owned by the caller. A preimage holding
// an admission output has no creation spec, and is refused before any
// write.
func TestLaunchBirthInvocationOnAStoreThatBirthsNoPreimage(t *testing.T) {
	t.Parallel()
	fsStore, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := launchCreatorHidden{fsStore}
	ctx := t.Context()
	p, err := FreezeRunLaunch(ctx, &Run{ID: "spec-born", WorkflowName: "wf", FilePath: "/bots/wf.bot", Name: "named", Inputs: map[string]any{"value": "kept"}})
	if err != nil {
		t.Fatal(err)
	}
	prepared, err := PrepareRunInvocation(ctx, s, LaunchBirthInvocation{Preimage: p})
	if err != nil || !prepared.OwnedBirth {
		t.Fatalf("the creation spec's birth = %+v, %v, want an owned birth", prepared, err)
	}
	r, err := fsStore.LoadRun(ctx, "spec-born")
	if err != nil || r.WorkflowName != "wf" || r.Inputs["value"] != "kept" || r.FilePath != "" || r.Name == "named" || r.FormatVersion != int(LegacyValueFormat) {
		t.Fatalf("the run reads %+v (%v), want the creation spec alone, legacy", r, err)
	}
	admitted, err := FreezeRunLaunch(ctx, &Run{ID: "admitted", WorkflowName: "wf"})
	if err != nil {
		t.Fatal(err)
	}
	if err := admitted.Admit(ctx, RunLaunchAdmission{PinnedProviders: []string{"anthropic"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := PrepareRunInvocation(ctx, s, LaunchBirthInvocation{Preimage: admitted}); !errors.Is(err, ErrRunLaunchPreimage) {
		t.Fatalf("an admitted preimage on a store that births no preimage = %v, want ErrRunLaunchPreimage", err)
	}
	if _, err := fsStore.LoadRun(ctx, "admitted"); !errors.Is(err, ErrRunNotFound) {
		t.Fatalf("the refused birth wrote: %v", err)
	}
}

// inexactLaunchInputs are launch inputs the exact codec refuses and a legacy
// birth stores: a string and a name that are no UTF-8, a name that reads as
// another one once JSON reads it back, values with a JSON or text codec of
// their own (a time.Time, a json.RawMessage, a *big.Int), a struct, beside an
// integer past the range a float64 holds exactly.
func inexactLaunchInputs() map[string]any {
	huge, _ := new(big.Int).SetString("123456789012345678901234567890", 10)
	return map[string]any{
		"latin":   "caf\xe9\xe9",
		"k\xe9":   "var",
		"k\uFFFD": "preset",
		"when":    time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC),
		"raw":     json.RawMessage(`{"a": [1, 2.50]}`),
		"huge":    huge,
		"point": struct {
			X int `json:"x"`
		}{X: 1},
		"n": int64(9007199254740993),
	}
}

// recordedInputs reads the inputs of run id's run.json on s as written, each
// number kept as its text, and the run through the read door.
func recordedInputs(t *testing.T, s *FilesystemRunStore, id string) (*Run, map[string]any) {
	t.Helper()
	raw, err := os.ReadFile(s.runJSONPath(id))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Inputs json.RawMessage `json:"inputs"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	dec := json.NewDecoder(bytes.NewReader(doc.Inputs))
	dec.UseNumber()
	var inputs map[string]any
	if err := dec.Decode(&inputs); err != nil {
		t.Fatalf("decode the recorded inputs %s: %v", doc.Inputs, err)
	}
	_, r, err := ObserveRun(t.Context(), s, id)
	if err != nil {
		t.Fatal(err)
	}
	return r, inputs
}

// TestALegacyLaunchBirthRecordsWhatTheLegacyBirthRecords is the one reading
// of a launch's inputs (FreezeRunLaunch, #3953): phase 0 refuses no input a
// legacy birth stores, and on a store whose policy births legacy the run a
// launch preimage births records the inputs the creation spec's legacy birth
// records (NewLegacyRunInvocation, every local launcher's birth before the
// port): its run.json inputs read alike, number texts included, and the two
// runs differ on what each birth mints alone. Both the birth of a launch
// creator and the creation spec a store that births no preimage births.
func TestALegacyLaunchBirthRecordsWhatTheLegacyBirthRecords(t *testing.T) {
	t.Parallel()
	minted := []string{"BirthID", "ExecutionEpoch", "CreatedAt", "UpdatedAt"}
	for name, wrap := range map[string]func(*FilesystemRunStore) RunStore{
		"launch creator": func(s *FilesystemRunStore) RunStore { return s },
		"creation spec":  func(s *FilesystemRunStore) RunStore { return launchCreatorHidden{s} },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			legacy, err := New(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if _, err := PrepareRunInvocation(ctx, legacy, NewLegacyRunInvocation{Spec: RunCreateSpec{ID: "run", WorkflowName: "wf", Inputs: inexactLaunchInputs()}}); err != nil {
				t.Fatalf("the creation spec's legacy birth: %v", err)
			}
			launched, err := New(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			p, err := FreezeRunLaunch(ctx, &Run{ID: "run", WorkflowName: "wf", Inputs: inexactLaunchInputs()})
			if err != nil {
				t.Fatalf("phase 0 of a launch whose inputs a legacy birth stores: %v", err)
			}
			if _, err := PrepareRunInvocation(ctx, wrap(launched), LaunchBirthInvocation{Preimage: p}); err != nil {
				t.Fatalf("the launch preimage's birth on a legacy store: %v", err)
			}

			want, wantInputs := recordedInputs(t, legacy, "run")
			got, gotInputs := recordedInputs(t, launched, "run")
			if !reflect.DeepEqual(gotInputs, wantInputs) {
				t.Fatalf("the launch records inputs %#v, the legacy birth %#v", gotInputs, wantInputs)
			}
			read := map[string]any{
				"latin":   "caf\uFFFD\uFFFD",
				"k\uFFFD": "preset",
				"when":    "2024-01-02T03:04:05Z",
				"raw":     map[string]any{"a": []any{json.Number("1"), json.Number("2.50")}},
				"huge":    json.Number("123456789012345678901234567890"),
				"point":   map[string]any{"x": json.Number("1")},
				"n":       json.Number("9007199254740993"),
			}
			if !reflect.DeepEqual(gotInputs, read) {
				t.Fatalf("the launch records inputs %#v, want them as a legacy record reads them back %#v", gotInputs, read)
			}
			diffs, err := RunFieldDifferences(ctx, want, got)
			if err != nil {
				t.Fatal(err)
			}
			for _, d := range diffs {
				if !slices.Contains(minted, d.Field) {
					t.Errorf("the launch's run differs from the legacy birth's on %s", d.Field)
				}
			}
		})
	}
}

// TestSealLaunchBirthRefusesInexactInputsOnlyOutsideTheLegacyFormat holds the
// seal's check (#3953) to the format the born run is encoded in, as
// NormalizeValueFormat reads it: a launch whose inputs the exact codec
// refused seals as a legacy birth (format 1, or 0, which reads legacy), and
// is refused, typed and unsealed, as a birth in the exact format or in a
// format no build reads. A launch the codec copies seals in any format.
func TestSealLaunchBirthRefusesInexactInputsOnlyOutsideTheLegacyFormat(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	insert := func(context.Context, []byte) error { return nil }
	for _, tc := range []struct {
		format  int
		inputs  map[string]any
		refused bool
	}{
		{1, inexactLaunchInputs(), false},
		{0, inexactLaunchInputs(), false},
		{2, inexactLaunchInputs(), true},
		{99, inexactLaunchInputs(), true},
		{2, map[string]any{"target": "main"}, false},
	} {
		p, err := FreezeRunLaunch(ctx, &Run{ID: "sealed", WorkflowName: "wf", Inputs: tc.inputs})
		if err != nil {
			t.Fatal(err)
		}
		res, err := ResolveLaunchBirth(ctx, s, p, RunStatusRunning)
		if err != nil {
			t.Fatal(err)
		}
		born := res.Mint(time.Now().UTC())
		born.FormatVersion = tc.format
		_, err = SealLaunchBirth(p, res, born, []byte("{}"), insert)
		if refused := err != nil; refused != tc.refused || (refused && (!errors.Is(err, ErrRunLaunchPreimage) || p.sealed)) {
			t.Errorf("the seal in format %d of inputs %v = %v (sealed %v), want refused %v, typed and unsealed", tc.format, tc.inputs, err, p.sealed, tc.refused)
		}
	}
}

// TestARefusalOfLaunchInputsStatesItsRunOnce: a refusal of a launch's inputs
// states the sentinel and the run once, typed as the codec's refusal, both
// when phase 0 refuses an input no legacy record holds either and when the
// seal refuses an exact birth of an input the exact codec refused.
func TestARefusalOfLaunchInputsStatesItsRunOnce(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	once := func(what string, err error) {
		t.Helper()
		if !errors.Is(err, ErrRunLaunchPreimage) || !errors.Is(err, valuecodec.ErrUnsupportedValue) {
			t.Fatalf("%s = %v, want ErrRunLaunchPreimage and valuecodec.ErrUnsupportedValue", what, err)
		}
		for _, part := range []string{ErrRunLaunchPreimage.Error(), "run refused:"} {
			if n := strings.Count(err.Error(), part); n != 1 {
				t.Errorf("%s = %q states %q %d times, want once", what, err, part, n)
			}
		}
	}
	_, err := FreezeRunLaunch(ctx, &Run{ID: "refused", WorkflowName: "wf", Inputs: map[string]any{"c": complex(1, 2)}})
	once("phase 0 of an input no record holds", err)

	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	p, err := FreezeRunLaunch(ctx, &Run{ID: "refused", WorkflowName: "wf", Inputs: map[string]any{"bad": "\xff"}})
	if err != nil {
		t.Fatal(err)
	}
	res, err := ResolveLaunchBirth(ctx, s, p, RunStatusRunning)
	if err != nil {
		t.Fatal(err)
	}
	born := res.Mint(time.Now().UTC())
	born.FormatVersion = int(ExactValueFormat)
	_, err = SealLaunchBirth(p, res, born, []byte("{}"), func(context.Context, []byte) error { return nil })
	once("the exact seal of an input the codec refused", err)
}
