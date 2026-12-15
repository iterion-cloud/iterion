//go:build iterion_exact

package store

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/valuecodec"
)

// TestLaunchBirthInvocationBindsAnExactBirthWhole: on a store whose policy
// births exact, a launch preimage's birth is Exact × Incarnation, owned, and
// its prepared context carries the born run's format and its data binding,
// birth identity included, which a run of protocol 1 needs to be read.
func TestLaunchBirthInvocationBindsAnExactBirthWhole(t *testing.T) {
	grantExactBirths(t)
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	setExactBirthsLedger(t, s, ExactBirthsApplied)
	ctx := t.Context()
	p, err := FreezeRunLaunch(ctx, &Run{ID: "exact-launch", WorkflowName: "wf", Inputs: map[string]any{"value": "kept"}})
	if err != nil {
		t.Fatal(err)
	}
	prepared, err := PrepareRunInvocation(ctx, s, LaunchBirthInvocation{Preimage: p})
	if err != nil {
		t.Fatal(err)
	}
	format, protocol := ExactBirths.Binding()
	binding, _, owned := prepared.OriginalBirth()
	if !owned || binding.Format != format || ValueFormat(prepared.Run.FormatVersion) != format || prepared.Run.DataProtocol != protocol {
		t.Fatalf("birth %+v owned %v, receipt format %d × protocol %d, want an owned Exact × Incarnation birth", binding, owned, prepared.Run.FormatVersion, prepared.Run.DataProtocol)
	}
	data, bound := RunDataBindingFrom(prepared.Context)
	if !bound || data.Header() != (RunDataHeader{RunID: "exact-launch", Format: format, Protocol: protocol, BirthID: prepared.Run.BirthID}) {
		t.Fatalf("the prepared context binds %+v (%v), want the born run's header", data.Header(), bound)
	}
	if _, err := s.LoadRun(prepared.Context, "exact-launch"); err != nil {
		t.Fatalf("the born run cannot be read under its prepared context: %v", err)
	}
}

// TestAnExactLaunchBirthRefusesInputsTheExactCodecRefuses keeps the exact
// contract beside the legacy reading of a launch's inputs (#3953): phase 0
// freezes a launch whose inputs the exact codec refuses, and on a store whose
// policy births exact its birth is refused at the seal, typed
// (ErrRunLaunchPreimage, the codec's ErrUnsupportedValue), owned by no one,
// writing nothing. The tests of this file hold the process-wide grant: none
// calls t.Parallel.
func TestAnExactLaunchBirthRefusesInputsTheExactCodecRefuses(t *testing.T) {
	grantExactBirths(t)
	for name, inputs := range map[string]map[string]any{
		"a string that is no UTF-8": {"target": "caf\xe9"},
		"a name that is no UTF-8":   {"k\xe9": "v"},
		"a time.Time":               {"when": time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC)},
		"a json.RawMessage":         {"raw": json.RawMessage(`{"a": 1}`)},
		"a struct":                  {"point": struct{ X int }{X: 1}},
	} {
		t.Run(name, func(t *testing.T) {
			s, err := New(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			setExactBirthsLedger(t, s, ExactBirthsApplied)
			ctx := t.Context()
			p, err := FreezeRunLaunch(ctx, &Run{ID: "exact-refused", WorkflowName: "wf", Inputs: inputs})
			if err != nil {
				t.Fatalf("phase 0 of a launch whose inputs a legacy birth stores: %v", err)
			}
			prepared, err := PrepareRunInvocation(ctx, s, LaunchBirthInvocation{Preimage: p})
			if !errors.Is(err, ErrRunLaunchPreimage) || !errors.Is(err, valuecodec.ErrUnsupportedValue) || prepared.OwnedBirth || prepared.Run != nil {
				t.Fatalf("the exact birth of inputs the exact codec refuses = %+v, %v, want refused at the seal, typed, owned by no one", prepared, err)
			}
			if _, err := os.Stat(s.runJSONPath("exact-refused")); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("the refused exact birth wrote its run: %v", err)
			}
		})
	}
}
