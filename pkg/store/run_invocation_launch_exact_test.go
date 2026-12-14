//go:build iterion_exact

package store

import "testing"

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
