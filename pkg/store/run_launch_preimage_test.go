package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/valuecodec"
)

// runFieldClassificationProblems holds a classification table to a type: a
// field the table does not classify, a split field that is no struct or
// whose sub-field the table does not classify, a sub-field of a field that
// is not split, and an entry naming nothing.
func runFieldClassificationProblems(typ reflect.Type, table map[string]runFieldPhase) []string {
	var problems []string
	seen := map[string]bool{}
	for i := range typ.NumField() {
		f := typ.Field(i)
		seen[f.Name] = true
		phase, ok := table[f.Name]
		if !ok {
			problems = append(problems, "unclassified field "+f.Name)
			continue
		}
		if phase != splitField {
			continue
		}
		sub := f.Type
		for sub.Kind() == reflect.Pointer {
			sub = sub.Elem()
		}
		if sub.Kind() != reflect.Struct {
			problems = append(problems, "split field "+f.Name+" is no struct")
			continue
		}
		for j := range sub.NumField() {
			name := f.Name + "." + sub.Field(j).Name
			seen[name] = true
			p, ok := table[name]
			switch {
			case !ok:
				problems = append(problems, "unclassified sub-field "+name)
			case p == splitField:
				problems = append(problems, "sub-field "+name+" is split: a split classifies one level")
			}
		}
	}
	for name, phase := range table {
		if phase < launchField || phase > splitField {
			problems = append(problems, "unknown phase of "+name)
		}
		if !seen[name] {
			problems = append(problems, "the table classifies "+name+", which the type does not have")
		}
	}
	sort.Strings(problems)
	return problems
}

// TestEveryRunFieldIsClassified holds runFieldPhases to store.Run both ways
// (ADR-181 D3): every field is launch, execution, minted or split, a split
// field's every sub-field is classified, and no entry names a field Run
// lacks. A field added to Run fails here until its phase is decided.
func TestEveryRunFieldIsClassified(t *testing.T) {
	t.Parallel()
	if problems := runFieldClassificationProblems(reflect.TypeFor[Run](), runFieldPhases); len(problems) > 0 {
		t.Fatalf("store.Run and runFieldPhases disagree:\n  %s", strings.Join(problems, "\n  "))
	}
	// The ADR's two split fields, with the sub-field it names.
	for name, want := range map[string]runFieldPhase{"ExecutionContext": splitField, "ExecutionContext.Workspace": executionField, "ExecutionContext.Lineage": launchField, "Budget": splitField} {
		if runFieldPhases[name] != want {
			t.Errorf("runFieldPhases[%q] = %d, want %d", name, runFieldPhases[name], want)
		}
	}
	// ADR-181 D3: the store mints the birth identity, the epoch, the
	// timestamps and the binding.
	for _, name := range []string{"BirthID", "ExecutionEpoch", "CreatedAt", "UpdatedAt", "FormatVersion", "DataProtocol"} {
		if runFieldPhases[name] != mintedField {
			t.Errorf("%s is not minted by the store", name)
		}
	}
}

// TestRunFieldClassificationBites runs the classification check over a type
// it misclassifies in each way.
func TestRunFieldClassificationBites(t *testing.T) {
	t.Parallel()
	type inner struct{ A, B int }
	type sample struct {
		Known   string
		Missing string
		Split   *inner
		Flat    inner
	}
	table := map[string]runFieldPhase{
		"Known":   launchField,
		"Split":   splitField,
		"Split.A": executionField,
		"Flat":    executionField,
		"Gone":    launchField,
	}
	got := runFieldClassificationProblems(reflect.TypeFor[sample](), table)
	want := []string{"the table classifies Gone, which the type does not have", "unclassified field Missing", "unclassified sub-field Split.B"}
	if !slices.Equal(got, want) {
		t.Fatalf("problems = %q, want %q", got, want)
	}
}

// TestFreezeRunLaunchRefusesWhatTheStoreMints sets each field the store
// mints on a launch, one at a time: phase 0 refuses it before any effect,
// naming it.
func TestFreezeRunLaunchRefusesWhatTheStoreMints(t *testing.T) {
	t.Parallel()
	now := time.Now()
	for name, phase := range runFieldPhases {
		if phase != mintedField {
			continue
		}
		launch := &Run{ID: "r", WorkflowName: "wf"}
		f := reflect.ValueOf(launch).Elem().FieldByName(name)
		switch f.Kind() {
		case reflect.String:
			f.SetString("set")
		case reflect.Int, reflect.Int64:
			f.SetInt(1)
		case reflect.Pointer:
			f.Set(reflect.ValueOf(&now))
		case reflect.Struct:
			f.Set(reflect.ValueOf(now))
		default:
			t.Fatalf("minted field %s has kind %s: set it here", name, f.Kind())
		}
		_, err := FreezeRunLaunch(context.Background(), launch)
		if !errors.Is(err, ErrRunLaunchPreimage) || !strings.Contains(err.Error(), name) {
			t.Errorf("a launch setting %s: %v, want ErrRunLaunchPreimage naming it", name, err)
		}
	}
}

// TestFreezeRunLaunchCopiesThroughTheExactCodec: phase 0 keeps exact values
// exactly, owns them (the caller editing its launch afterwards changes
// nothing the birth writes), and refuses a value the exact codec refuses, a
// resume's checkpoint and a listing projection.
func TestFreezeRunLaunchCopiesThroughTheExactCodec(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	nested := map[string]any{"big": json.Number("9007199254740993"), "lexeme": json.Number("1.10")}
	launch := &Run{ID: "r", WorkflowName: "wf", Inputs: map[string]any{"n": int64(9007199254740993), "nested": nested, "list": []any{"a", json.Number("2")}}}
	want := map[string]any{"n": int64(9007199254740993), "nested": map[string]any{"big": json.Number("9007199254740993"), "lexeme": json.Number("1.10")}, "list": []any{"a", json.Number("2")}}
	p, err := FreezeRunLaunch(ctx, launch)
	if err != nil {
		t.Fatal(err)
	}
	nested["big"] = json.Number("0")
	launch.Inputs["n"] = int64(0)
	if !reflect.DeepEqual(p.launch.Inputs, want) {
		t.Fatalf("frozen inputs = %#v, want %#v", p.launch.Inputs, want)
	}
	for name, bad := range map[string]*Run{
		"a non-finite input": {ID: "r", WorkflowName: "wf", Inputs: map[string]any{"x": math.NaN()}},
		"a checkpoint":       {ID: "r", WorkflowName: "wf", Checkpoint: &Checkpoint{}},
		"a projection":       {ID: "r", WorkflowName: "wf", SourceOmitted: true},
	} {
		if _, err := FreezeRunLaunch(ctx, bad); !errors.Is(err, ErrRunLaunchPreimage) {
			t.Errorf("a launch carrying %s: %v, want ErrRunLaunchPreimage", name, err)
		}
	}
}

// TestALegacyReadingReadsOnlyTheInputsTheExactCodecRefuses: when the exact
// codec refuses some of a launch's inputs, phase 0 reads only those through
// encoding/json (#4330); every sibling input keeps the value class it was
// given, which a legacy BSON record writes as given (an int32 as an int32, a
// double that holds an integer as a double), or refuses as it refuses that
// input with no refused sibling (a uint64 past int64, a uintptr).
func TestALegacyReadingReadsOnlyTheInputsTheExactCodecRefuses(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	when := time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC)
	p, err := FreezeRunLaunch(ctx, &Run{ID: "r", WorkflowName: "wf", Inputs: map[string]any{
		"n":    int32(3),
		"f":    2.0,
		"half": 2.5,
		"big":  int64(9007199254740993),
		"list": []any{int32(1), 1.0},
		"u":    uint64(1 << 63),
		"ptr":  uintptr(5),
		"when": when,
		"raw":  json.RawMessage(`{"a": [1, 2.50]}`),
	}})
	if err != nil {
		t.Fatal(err)
	}
	if p.inexact == nil {
		t.Fatal("phase 0 holds no refusal of a time.Time and a json.RawMessage")
	}
	want := map[string]any{
		"n":    int32(3),
		"f":    2.0,
		"half": 2.5,
		"big":  int64(9007199254740993),
		"list": []any{int32(1), 1.0},
		"u":    uint64(1 << 63),
		"ptr":  uintptr(5),
		"when": "2024-01-02T03:04:05Z",
		"raw":  map[string]any{"a": []any{json.Number("1"), json.Number("2.50")}},
	}
	if !reflect.DeepEqual(p.launch.Inputs, want) {
		t.Fatalf("phase 0 holds inputs %#v, want only the refused ones read back %#v", p.launch.Inputs, want)
	}
}

// TestALegacyReadingKeepsEncodingJSONsNameCollisionOrder: a name that is no
// UTF-8 reads as a name another input may hold, and the reading keeps the
// one encoding/json writes last, the later in byte order of the names as
// given, whichever of the two the exact codec refuses: the codec's copy of
// an input it accepts when that one is later, the refused input's reading
// when it is. encoding/json's own reading of the whole map is the oracle.
func TestALegacyReadingKeepsEncodingJSONsNameCollisionOrder(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	for _, tc := range []struct {
		name   string
		inputs map[string]any
		want   any
	}{
		// "k\xe9" < "k\uFFFD" in byte order: the accepted input is written last.
		{"the accepted input later", map[string]any{"k\xe9": "refused name", "k\uFFFD": int32(7)}, int32(7)},
		// "k\uFFFD" < "k\xff": the refused input is written last.
		{"the refused input later", map[string]any{"k\xff": "refused name", "k\uFFFD": int32(7)}, "refused name"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			raw, err := json.Marshal(tc.inputs)
			if err != nil {
				t.Fatal(err)
			}
			dec := json.NewDecoder(bytes.NewReader(raw))
			dec.UseNumber()
			var oracle map[string]any
			if err := dec.Decode(&oracle); err != nil {
				t.Fatal(err)
			}
			p, err := FreezeRunLaunch(ctx, &Run{ID: "r", WorkflowName: "wf", Inputs: tc.inputs})
			if err != nil {
				t.Fatal(err)
			}
			gotJSON, err := json.Marshal(p.launch.Inputs)
			if err != nil {
				t.Fatal(err)
			}
			wantJSON, err := json.Marshal(oracle)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(gotJSON, wantJSON) {
				t.Fatalf("phase 0 holds inputs written as %s, encoding/json reads the launch's back as %s", gotJSON, wantJSON)
			}
			if len(p.launch.Inputs) != len(oracle) || !reflect.DeepEqual(p.launch.Inputs["k\uFFFD"], tc.want) {
				t.Fatalf("phase 0 holds inputs %#v, want the name encoding/json writes last, %#v, holding %#v", p.launch.Inputs, oracle, tc.want)
			}
		})
	}
}

// codecByte is a byte kind with a JSON codec of its own: encoding/json writes
// a slice of it as an array of what the codec writes, never as base64 text.
type codecByte uint8

func (codecByte) MarshalJSON() ([]byte, error) { return []byte(`"custom"`), nil }

// recordedInputBytes is the inputs of run id's run.json on s as written.
func recordedInputBytes(t *testing.T, s *FilesystemRunStore, id string) []byte {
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
	var compact bytes.Buffer
	if err := json.Compact(&compact, doc.Inputs); err != nil {
		t.Fatal(err)
	}
	return compact.Bytes()
}

// TestALegacyLaunchBirthRecordsAnEmptyCustomCodecByteSliceAsTheLegacyBirth:
// an empty slice of a byte kind with its own JSON codec is refused by the
// exact codec like a populated one, so a launch birth on a store whose policy
// births legacy records it as NewLegacyRunInvocation does, an empty array,
// alone or beside another refused input (#4412).
func TestALegacyLaunchBirthRecordsAnEmptyCustomCodecByteSliceAsTheLegacyBirth(t *testing.T) {
	t.Parallel()
	when := time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC)
	for name, inputs := range map[string]func() map[string]any{
		"alone":                  func() map[string]any { return map[string]any{"b": []codecByte{}} },
		"beside a refused input": func() map[string]any { return map[string]any{"b": []codecByte{}, "when": when} },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			legacy, err := New(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if _, err := PrepareRunInvocation(ctx, legacy, NewLegacyRunInvocation{Spec: RunCreateSpec{ID: "run", WorkflowName: "wf", Inputs: inputs()}}); err != nil {
				t.Fatalf("the creation spec's legacy birth: %v", err)
			}
			launched, err := New(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			p, err := FreezeRunLaunch(ctx, &Run{ID: "run", WorkflowName: "wf", Inputs: inputs()})
			if err != nil {
				t.Fatalf("phase 0: %v", err)
			}
			if p.inexact == nil {
				t.Fatal("phase 0 holds no refusal of an empty custom-codec byte slice")
			}
			if _, err := PrepareRunInvocation(ctx, launched, LaunchBirthInvocation{Preimage: p}); err != nil {
				t.Fatalf("the launch preimage's birth on a legacy store: %v", err)
			}
			want, got := recordedInputBytes(t, legacy, "run"), recordedInputBytes(t, launched, "run")
			if !bytes.Equal(got, want) || !bytes.Contains(got, []byte(`"b":[]`)) {
				t.Fatalf("the launch records inputs %s, the legacy birth %s, want both holding \"b\":[]", got, want)
			}
		})
	}
}

// nestedIn is inner nested depth arrays deep.
func nestedIn(inner any, depth int) any {
	v := inner
	for range depth {
		v = []any{v}
	}
	return v
}

// TestALegacyReadingRefusesAnInputNestedDeeperThanALegacyRecordReads: beside
// an input the exact codec refuses, phase 0 reads each input as a legacy JSON
// record holds it, {"inputs":{"deep":...}} inside the run object, and refuses
// one that record nests deeper than encoding/json reads back, naming it,
// whether the codec copies it (kept as given) or refuses it (read through
// JSON) (#4412): no legacy record holds it, and phase 0 is the only refusal
// before any effect. The deepest input that record reads back is held, and
// the legacy record of its reading is read back.
func TestALegacyReadingRefusesAnInputNestedDeeperThanALegacyRecordReads(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	when := time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC)
	// The run object and its inputs object add two levels to the reader's
	// limit of 10000.
	const held = 9998
	for name, inputs := range map[string]func(depth int) map[string]any{
		"copied beside a refused input": func(depth int) map[string]any {
			return map[string]any{"deep": nestedIn(json.Number("1"), depth), "when": when}
		},
		"refused": func(depth int) map[string]any {
			return map[string]any{"deep": nestedIn(when, depth)}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p, err := FreezeRunLaunch(ctx, &Run{ID: "deep", WorkflowName: "wf", Inputs: inputs(held)})
			if err != nil {
				t.Fatalf("phase 0 of an input nested %d deep: %v", held, err)
			}
			if p.inexact == nil {
				t.Fatalf("phase 0 of an input nested %d deep holds no refusal", held)
			}
			raw, err := EncodeValueRecordJSON(ctx, LegacyValueFormat, ExactRun, &p.launch)
			if err != nil {
				t.Fatalf("the legacy record of the reading: %v", err)
			}
			var read Run
			if err := DecodeValueRecordJSON(ctx, LegacyValueFormat, ExactRun, raw, &read); err != nil {
				t.Fatalf("the legacy record of an input nested %d deep is not read back: %v", held, err)
			}
			got, err := json.Marshal(read.Inputs["deep"])
			if err != nil {
				t.Fatal(err)
			}
			want, err := json.Marshal(p.launch.Inputs["deep"])
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, want) {
				t.Fatalf("the legacy record reads the input nested %d deep back unlike phase 0 holds it", held)
			}
			p, err = FreezeRunLaunch(ctx, &Run{ID: "deep", WorkflowName: "wf", Inputs: inputs(held + 1)})
			if p != nil || !errors.Is(err, ErrRunLaunchPreimage) || !strings.Contains(err.Error(), `input "deep"`) || !strings.Contains(err.Error(), "legacy JSON record") {
				t.Fatalf("phase 0 of an input nested %d deep = %v, want ErrRunLaunchPreimage naming input \"deep\" and the legacy record's depth", held+1, err)
			}
		})
	}
}

// endingContext is a context whose Err turns context.Canceled from its
// (live+1)th call on, ending a phase 0 at each of its context checks in turn.
type endingContext struct {
	context.Context
	calls, live int
}

func (c *endingContext) Err() error {
	c.calls++
	if c.calls > c.live {
		return context.Canceled
	}
	return nil
}

// TestAPhase0ItsContextEndsIsNoRefusal: a phase 0 whose context ends, at any
// of its context checks, returns the context's error and no refusal of the
// launch's values, the per-input legacy reading included (#4412).
func TestAPhase0ItsContextEndsIsNoRefusal(t *testing.T) {
	t.Parallel()
	when := time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC)
	launch := func() *Run {
		return &Run{ID: "ending", WorkflowName: "wf", Inputs: map[string]any{"a": json.Number("1"), "when": when}}
	}
	ended := 0
	for live := 0; ; live++ {
		ctx := &endingContext{Context: context.Background(), live: live}
		p, err := FreezeRunLaunch(ctx, launch())
		if err == nil {
			if p.inexact == nil {
				t.Fatal("phase 0 holds no refusal of a time.Time input")
			}
			break
		}
		ended++
		if p != nil || !errors.Is(err, context.Canceled) || errors.Is(err, ErrRunLaunchPreimage) || errors.Is(err, valuecodec.ErrUnsupportedValue) || strings.Contains(err.Error(), "cannot hold") {
			t.Fatalf("phase 0 ended at context check %d = %v, want context.Canceled and no refusal", live+1, err)
		}
	}
	if ended < 20 {
		t.Fatalf("phase 0 ended at %d context checks, fewer than the 20 this test is built to end it at", ended)
	}
}

// TestAdmitJoinsEachOutputOnceBeforeTheSeal: phase 1 joins the admission
// outputs, the injected inputs replacing the launch's of their name; an
// output given twice is refused, as is any admission once the preimage is
// sealed.
func TestAdmitJoinsEachOutputOnceBeforeTheSeal(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	p, err := FreezeRunLaunch(ctx, &Run{ID: "admitted", WorkflowName: "wf", Status: RunStatusQueued, Inputs: map[string]any{"review_mode": "mono", "keep": "k"}})
	if err != nil {
		t.Fatal(err)
	}
	stamp := RunCredStamp{Fingerprints: []string{"fp"}, Tiers: []string{"byok"}}
	ec := &ExecutionContext{RunStore: ContextRef{ID: "id", Kind: "filesystem"}}
	if err := p.Admit(ctx, RunLaunchAdmission{Inputs: map[string]any{"review_mode": "dual"}, PinnedProviders: []string{"anthropic"}, CredStamp: &stamp, ExecutionContext: ec}); err != nil {
		t.Fatal(err)
	}
	stamp.Fingerprints[0] = "edited"
	if got := p.launch; got.Inputs["review_mode"] != "dual" || got.Inputs["keep"] != "k" || !slices.Equal(got.PinnedProviders, []string{"anthropic"}) || !slices.Equal(got.CredFingerprints, []string{"fp"}) || got.ExecutionContext.Version != ExecutionContextVersion || got.ExecutionContext.Policy != ContextPolicyLegacy {
		t.Fatalf("admitted launch = %+v", got)
	}
	if err := p.Admit(ctx, RunLaunchAdmission{PinnedProviders: []string{"openai"}}); !errors.Is(err, ErrRunLaunchPreimage) {
		t.Fatalf("pinned providers twice: %v, want ErrRunLaunchPreimage", err)
	}
	if err := p.Admit(ctx, RunLaunchAdmission{Inputs: map[string]any{"review_mode": "lenient", "fresh": 1}}); !errors.Is(err, ErrRunLaunchPreimage) {
		t.Fatalf("an input an earlier admission injected, injected again: %v, want ErrRunLaunchPreimage", err)
	}
	if got := p.launch.Inputs; got["review_mode"] != "dual" || got["fresh"] != nil {
		t.Fatalf("a refused admission changed the inputs: %v", got)
	}
	if err := p.Admit(ctx, RunLaunchAdmission{Inputs: map[string]any{"keep": "admitted"}}); err != nil {
		t.Fatalf("an admission injecting a launch input no admission injected: %v", err)
	}
	if got := p.launch.Inputs["keep"]; got != "admitted" {
		t.Fatalf("injected keep = %v, want the admission's value over the launch's", got)
	}
	if _, err := s.SealRunLaunch(ctx, p); err != nil {
		t.Fatal(err)
	}
	if err := p.Admit(ctx, RunLaunchAdmission{Inputs: map[string]any{"late": true}}); !errors.Is(err, ErrRunLaunchPreimage) {
		t.Fatalf("admission after the seal: %v, want ErrRunLaunchPreimage", err)
	}
	if err := p.RecordSubmissionAttempt(); !errors.Is(err, ErrRunLaunchPreimage) {
		t.Fatalf("submission attempt after the seal: %v, want ErrRunLaunchPreimage", err)
	}

	// An empty field joins nothing: an empty pin list leaves the pins to a
	// later admission.
	unpinned, err := FreezeRunLaunch(ctx, &Run{ID: "unpinned", WorkflowName: "wf"})
	if err != nil {
		t.Fatal(err)
	}
	if err := unpinned.Admit(ctx, RunLaunchAdmission{PinnedProviders: []string{}}); err != nil {
		t.Fatal(err)
	}
	if got := unpinned.launch.PinnedProviders; len(got) != 0 {
		t.Fatalf("an empty pin list joined %q", got)
	}
	if err := unpinned.Admit(ctx, RunLaunchAdmission{PinnedProviders: []string{"anthropic"}}); err != nil {
		t.Fatalf("the first pins after an empty list: %v", err)
	}
	if got := unpinned.launch.PinnedProviders; !slices.Equal(got, []string{"anthropic"}) {
		t.Fatalf("pinned providers = %q", got)
	}
}

// TestAdmitRefusesEveryOutputGivenTwice holds every output Admit joins to one
// source (RunLaunchAdmission): a second admission of an output's kind is
// refused, naming it, and leaves the preimage as the first admission made
// it. Each output gets its own preimage, so the guard under test is never
// armed by the scenario before it.
func TestAdmitRefusesEveryOutputGivenTwice(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	retryAfter := time.Now().Add(time.Hour)
	for _, tc := range []struct {
		what          string
		first, second RunLaunchAdmission
	}{
		{`the injected input "review_mode"`,
			RunLaunchAdmission{Inputs: map[string]any{"review_mode": "dual"}},
			RunLaunchAdmission{Inputs: map[string]any{"review_mode": "lenient", "fresh": 1}}},
		{"pinned providers",
			RunLaunchAdmission{PinnedProviders: []string{"anthropic"}},
			RunLaunchAdmission{PinnedProviders: []string{"openai"}}},
		{"a credential stamp",
			RunLaunchAdmission{CredStamp: &RunCredStamp{Fingerprints: []string{"fp"}, Tiers: []string{"byok"}}},
			RunLaunchAdmission{CredStamp: &RunCredStamp{Fingerprints: []string{"other"}, Tiers: []string{"pool"}}}},
		{"a content boundary",
			RunLaunchAdmission{ContentBoundary: &RunContentBoundary{Kind: ContentBoundaryTeamGateway, KeyID: "key-1", GatewayHost: "gateway.test"}},
			RunLaunchAdmission{ContentBoundary: &RunContentBoundary{Kind: ContentBoundaryOwnKeys}}},
		{"an execution context",
			RunLaunchAdmission{ExecutionContext: &ExecutionContext{RunStore: ContextRef{ID: "id", Kind: "filesystem"}}},
			RunLaunchAdmission{ExecutionContext: &ExecutionContext{}}},
		{"a park",
			RunLaunchAdmission{Park: &CapacityPark{Code: FailureCredSlotWait, Error: "parked", Reason: RetryReasonCredSlot, RetryAfter: retryAfter}},
			RunLaunchAdmission{Park: &CapacityPark{Code: FailureCredSlotWait, Error: "parked again", Reason: RetryReasonCredSlot, RetryAfter: retryAfter}}},
	} {
		t.Run(tc.what, func(t *testing.T) {
			t.Parallel()
			p, err := FreezeRunLaunch(ctx, &Run{ID: "once", WorkflowName: "wf", Status: RunStatusQueued})
			if err != nil {
				t.Fatal(err)
			}
			if err := p.Admit(ctx, tc.first); err != nil {
				t.Fatalf("the first admission of %s: %v", tc.what, err)
			}
			launch, park := p.launch, p.park
			err = p.Admit(ctx, tc.second)
			if !errors.Is(err, ErrRunLaunchPreimage) || !strings.Contains(err.Error(), "already holds "+tc.what) {
				t.Fatalf("a second admission of %s: %v, want ErrRunLaunchPreimage naming it", tc.what, err)
			}
			if !reflect.DeepEqual(p.launch, launch) || !reflect.DeepEqual(p.park, park) {
				t.Fatalf("the refused admission of %s changed the preimage", tc.what)
			}
		})
	}
}

// TestFilesystemLaunchBirthInsertsTheSealedBytes: the filesystem seal
// writes nothing; its Insert creates run.json with exactly the sealed
// bytes; the receipt and a reload are the launch with what the store
// minted; a second Insert of the same birth is refused, never a second run.
func TestFilesystemLaunchBirthInsertsTheSealedBytes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	p, err := FreezeRunLaunch(ctx, &Run{ID: "born", WorkflowName: "wf", Status: RunStatusQueued, BotID: "bot", OwnerID: "u", Inputs: map[string]any{"n": json.Number("1.10")}})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.RecordSubmissionAttempt(); err != nil {
		t.Fatal(err)
	}
	birth, err := s.SealRunLaunch(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(s.runJSONPath("born")); !os.IsNotExist(err) {
		t.Fatalf("the seal wrote: %v", err)
	}
	if _, err := birth.receipt(); !errors.Is(err, ErrRunLaunchPreimage) {
		t.Fatalf("a receipt before the insert: %v, want ErrRunLaunchPreimage", err)
	}
	if err := birth.Insert(ctx); err != nil {
		t.Fatal(err)
	}
	onDisk, err := os.ReadFile(s.runJSONPath("born"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(onDisk, birth.Encoding()) {
		t.Fatalf("run.json differs from the sealed encoding:\n%s\n%s", onDisk, birth.Encoding())
	}
	r, err := birth.receipt()
	if err != nil {
		t.Fatal(err)
	}
	if r.BirthID != birth.BirthID() || r.CASVersion != 1 || r.ExecutionEpoch == "" || r.Status != RunStatusQueued || r.QueuedAt == nil || r.SubmissionAttemptAt == nil || !r.QueuedAt.Equal(*r.SubmissionAttemptAt) || r.FormatVersion != int(LegacyValueFormat) || r.BotID != "bot" || r.OwnerID != "u" {
		t.Fatalf("receipt = %+v", r)
	}
	loaded, err := s.LoadRun(ctx, "born")
	if err != nil {
		t.Fatal(err)
	}
	if loaded.BirthID != r.BirthID || loaded.ExecutionEpoch != r.ExecutionEpoch || loaded.Inputs["n"] == nil {
		t.Fatalf("reloaded run = %+v, receipt %+v", loaded, r)
	}
	if err := birth.Insert(ctx); err == nil {
		t.Fatal("a second insert of the same birth succeeded")
	}
}

// TestFilesystemRefusesAParkedLaunch: the filesystem hosts no capacity park,
// so it seals no parked preimage.
func TestFilesystemRefusesAParkedLaunch(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	p, err := FreezeRunLaunch(ctx, &Run{ID: "parked", WorkflowName: "wf"})
	if err != nil {
		t.Fatal(err)
	}
	park := CapacityPark{Code: FailureCredSlotWait, Error: "parked", Reason: RetryReasonCredSlot, RetryAfter: time.Now().Add(time.Hour)}
	if err := p.Admit(ctx, RunLaunchAdmission{Park: &park}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SealRunLaunch(ctx, p); !errors.Is(err, ErrRunLaunchPreimage) {
		t.Fatalf("a parked preimage on the filesystem: %v, want ErrRunLaunchPreimage", err)
	}
}

// TestLaunchChildInheritsItsParentsProvenance: a child preimage is born
// with its parent's trust; a launch stating another is refused.
func TestLaunchChildInheritsItsParentsProvenance(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SaveRun(ctx, &Run{ID: "parent", WorkflowName: "wf", Status: RunStatusRunning, Trust: RunTrustFork, ForkAuthorSubject: "author"}); err != nil {
		t.Fatal(err)
	}
	parentCtx, _, err := LoadRunWithValueFormat(ctx, s, "parent")
	if err != nil {
		t.Fatal(err)
	}
	child, err := FreezeRunLaunch(parentCtx, &Run{ID: "child", WorkflowName: "wf", ParentRunID: "parent"})
	if err != nil {
		t.Fatal(err)
	}
	r, err := PersistLaunchBirth(ctx, s, child)
	if err != nil {
		t.Fatal(err)
	}
	if r.Trust != RunTrustFork || r.ForkAuthorSubject != "author" {
		t.Fatalf("child born with trust %q subject %q, want the parent's", r.Trust, r.ForkAuthorSubject)
	}
	liar, err := FreezeRunLaunch(parentCtx, &Run{ID: "liar", WorkflowName: "wf", ParentRunID: "parent", ForkAuthorSubject: "someone-else"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := PersistLaunchBirth(ctx, s, liar); !errors.Is(err, ErrRunLaunchPreimage) {
		t.Fatalf("a child stating its own metering subject: %v, want ErrRunLaunchPreimage", err)
	}
}

// TestLaunchBirthInsertRefusesAParentMovedSinceTheSeal: the insert re-reads
// the parent under its lock (LaunchResolution.Verify) and refuses a child
// whose parent changed its provenance between the seal and the insert, with
// nothing written: a store-bound child and an explicit legacy child alike.
// A parent's trust and metering subject are write-once (SaveRun), so the
// move is their first write.
func TestLaunchBirthInsertRefusesAParentMovedSinceTheSeal(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for name, freeze := range map[string]func(parentCtx context.Context) (*RunLaunchPreimage, error){
		"store-bound": func(parentCtx context.Context) (*RunLaunchPreimage, error) {
			return FreezeRunLaunch(parentCtx, &Run{ID: "child", WorkflowName: "wf", ParentRunID: "parent"})
		},
		"explicit legacy": func(context.Context) (*RunLaunchPreimage, error) {
			return FreezeRunCreateSpec(ctx, RunCreateSpec{ID: "child", WorkflowName: "wf", ParentRunID: "parent", Format: LegacyValueFormat}, Run{ID: "child", WorkflowName: "wf", ParentRunID: "parent"})
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, err := New(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if err := s.SaveRun(ctx, &Run{ID: "parent", WorkflowName: "wf", Status: RunStatusRunning}); err != nil {
				t.Fatal(err)
			}
			parentCtx, _, err := LoadRunWithValueFormat(ctx, s, "parent")
			if err != nil {
				t.Fatal(err)
			}
			p, err := freeze(parentCtx)
			if err != nil {
				t.Fatal(err)
			}
			birth, err := s.SealRunLaunch(ctx, p)
			if err != nil {
				t.Fatal(err)
			}
			parent, err := s.LoadRun(ctx, "parent")
			if err != nil {
				t.Fatal(err)
			}
			parent.Trust, parent.ForkAuthorSubject = RunTrustFork, "author"
			if err := s.SaveRun(ctx, parent); err != nil {
				t.Fatal(err)
			}
			if err := birth.Insert(ctx); !errors.Is(err, ErrBirthRefused) {
				t.Fatalf("an insert after the parent's provenance moved: %v, want ErrBirthRefused", err)
			}
			if _, err := os.Stat(s.runJSONPath("child")); !os.IsNotExist(err) {
				t.Fatalf("the refused insert wrote run.json: %v", err)
			}
		})
	}
}

// TestRunLaunchBirthHandsOutNoReceipt: a sealed birth exposes no exported
// method that returns the born run, neither on its interface nor on the
// concrete type a store returns, which a caller may assert. Its Insert may
// run in a transaction the caller still aborts, so only PersistLaunchBirth,
// once its guard returned nil, and the store's own creators, once their own
// write committed, adopt it (ADR-181 D3). The interface keeps an unexported
// method, so no type outside this package implements it.
func TestRunLaunchBirthHandsOutNoReceipt(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	p, err := FreezeRunLaunch(ctx, &Run{ID: "sealed", WorkflowName: "wf"})
	if err != nil {
		t.Fatal(err)
	}
	birth, err := s.SealRunLaunch(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	iface := reflect.TypeFor[RunLaunchBirth]()
	unexported := false
	for i := range iface.NumMethod() {
		unexported = unexported || !iface.Method(i).IsExported()
	}
	if !unexported {
		t.Errorf("RunLaunchBirth declares no unexported method: a type outside this package could implement it and hand out a receipt")
	}
	for _, typ := range []reflect.Type{iface, reflect.TypeOf(birth)} {
		for i := range typ.NumMethod() {
			m := typ.Method(i)
			if !m.IsExported() {
				continue
			}
			for j := range m.Type.NumOut() {
				if out := m.Type.Out(j); out == reflect.TypeFor[*Run]() || out == reflect.TypeFor[Run]() {
					t.Errorf("%s.%s returns %s: a sealed birth hands its run to no caller of Insert", typ, m.Name, out)
				}
			}
		}
	}
}

// recordingLaunchCreator seals through the real resolution and mint, and
// records the bytes each Insert is handed instead of writing them: the
// guard's world without a database.
type recordingLaunchCreator struct {
	RunStore
	inserts [][]byte
}

func (c *recordingLaunchCreator) SealRunLaunch(ctx context.Context, p *RunLaunchPreimage) (RunLaunchBirth, error) {
	res, err := ResolveLaunchBirth(ctx, c.RunStore, p, RunStatusQueued)
	if err != nil {
		return nil, err
	}
	born := res.Mint(time.Now().UTC())
	encoding, err := json.Marshal(born)
	if err != nil {
		return nil, err
	}
	return SealLaunchBirth(p, res, born, encoding, func(_ context.Context, b []byte) error {
		c.inserts = append(c.inserts, b)
		return nil
	})
}

// TestPersistLaunchBirthAdoptsTheReceiptOnlyAfterTheGuard is the replay
// invariant of ADR-181 D3 at the store boundary: a guard that replays its
// callback has it insert the same bytes; a guard that aborts after a
// successful insert, or reports its commit uncertain, leaves the caller no
// receipt and reports the launch not persisted.
func TestPersistLaunchBirthAdoptsTheReceiptOnlyAfterTheGuard(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fs, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	freeze := func(id string) *RunLaunchPreimage {
		t.Helper()
		p, err := FreezeRunLaunch(ctx, &Run{ID: id, WorkflowName: "wf"})
		if err != nil {
			t.Fatal(err)
		}
		return p
	}

	replays := &recordingLaunchCreator{RunStore: fs}
	replaying := WithLaunchPersistenceGuard(ctx, func(ctx context.Context, write func(context.Context) error) error {
		for range 2 {
			if err := write(ctx); err != nil {
				return err
			}
		}
		return nil
	})
	r, err := PersistLaunchBirth(replaying, replays, freeze("replayed"))
	if err != nil {
		t.Fatal(err)
	}
	if len(replays.inserts) != 2 || !bytes.Equal(replays.inserts[0], replays.inserts[1]) {
		t.Fatalf("a replayed callback inserted %d encodings, equal=%v: every attempt inserts the sealed bytes", len(replays.inserts), len(replays.inserts) == 2 && bytes.Equal(replays.inserts[0], replays.inserts[1]))
	}
	var inserted Run
	if err := json.Unmarshal(replays.inserts[1], &inserted); err != nil {
		t.Fatal(err)
	}
	if r.BirthID == "" || inserted.BirthID != r.BirthID {
		t.Fatalf("the receipt holds birth %q, the inserted bytes %q", r.BirthID, inserted.BirthID)
	}

	for name, outcome := range map[string]error{
		"aborted":   errors.New("transaction aborted after the insert"),
		"uncertain": errors.New("commit outcome unknown"),
	} {
		creator := &recordingLaunchCreator{RunStore: fs}
		guarded := WithLaunchPersistenceGuard(ctx, func(ctx context.Context, write func(context.Context) error) error {
			if err := write(ctx); err != nil {
				return err
			}
			return outcome
		})
		r, err := PersistLaunchBirth(guarded, creator, freeze(name))
		if !errors.Is(err, outcome) || r != nil {
			t.Errorf("%s: receipt held=%v, err %v; want no receipt and the guard's report", name, r != nil, err)
		}
		if len(creator.inserts) != 1 {
			t.Errorf("%s: %d inserts, want the one the guard ran", name, len(creator.inserts))
		}
	}
}

// TestReservedBirthUnderAGuardIsRefusedUnconsumed: Publish consumes its
// reservation on entry and a guard may replay its write, so a reserved
// birth under a guard is refused, the reservation still unused (ADR-181
// D3); without the guard the same reservation publishes.
func TestReservedBirthUnderAGuardIsRefusedUnconsumed(t *testing.T) {
	t.Parallel()
	if !runBirthAtomicPublicationSupported() {
		t.Skip("atomic no-replace publication is unavailable on this platform")
	}
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	spec := RunCreateSpec{ID: "reserved", WorkflowName: "wf", Format: LegacyValueFormat}
	bound, err := WithRunValueFormat(context.Background(), RunValueFormat{RunID: spec.ID, Format: spec.Format})
	if err != nil {
		t.Fatal(err)
	}
	reservation, err := s.BeginRunBirth(bound, spec.ID)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reservation.Unlock() })
	guarded := WithLaunchPersistenceGuard(bound, func(ctx context.Context, write func(context.Context) error) error { return write(ctx) })
	if _, err := PrepareRunInvocation(guarded, s, ReservedRunInvocation{Spec: spec, Reservation: reservation}); !errors.Is(err, ErrReservedBirthUnderGuard) {
		t.Fatalf("reserved birth under a guard: %v, want ErrReservedBirthUnderGuard", err)
	}
	if _, err := os.Stat(s.runJSONPath(spec.ID)); !os.IsNotExist(err) {
		t.Fatalf("the refused reserved birth left a run: %v", err)
	}
	prepared, err := PrepareRunInvocation(bound, s, ReservedRunInvocation{Spec: spec, Reservation: reservation})
	if err != nil {
		t.Fatalf("the reservation was consumed by the refusal: %v", err)
	}
	if prepared.Run == nil || prepared.Run.ID != spec.ID {
		t.Fatalf("prepared = %+v", prepared)
	}
}

// lazyCancelledValue is a launch value whose own encoding fails with a
// context.Canceled of its own, while the launch's context is live.
type lazyCancelledValue struct{}

func (lazyCancelledValue) MarshalJSON() ([]byte, error) {
	return nil, fmt.Errorf("fetch lazy value: %w", context.Canceled)
}

// TestAValuesOwnCancellationIsARefusalWhileItsContextIsLive: only the
// launch's context ending makes phase 0 answer with the context's error. A
// value whose encoding reports a cancellation of its own, under a live
// context, is a launch value no record can hold: refused as one.
func TestAValuesOwnCancellationIsARefusalWhileItsContextIsLive(t *testing.T) {
	t.Parallel()
	when := time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC)
	p, err := FreezeRunLaunch(context.Background(), &Run{ID: "lazy", WorkflowName: "wf", Inputs: map[string]any{"lazy": lazyCancelledValue{}, "when": when}})
	if p != nil || !errors.Is(err, ErrRunLaunchPreimage) {
		t.Fatalf("phase 0 of a value whose encoding reports its own cancellation = %v, want ErrRunLaunchPreimage under a live context", err)
	}
}
