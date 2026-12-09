package store

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
)

// TestRunFieldDifferencesNamesEachFieldInDeclarationOrder: the comparison
// the post-birth stamp of an Exact run makes names every differing field,
// in the declaration order of Run, a split field by its sub-fields, with its
// phase; a nil split field reads as its zero sub-fields; values compare by
// their exact encoding, so inputs differ by value class and an empty list
// equals the nil a store reads it back as; a field JSON omits still
// compares.
func TestRunFieldDifferencesNamesEachFieldInDeclarationOrder(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	base := func() *Run {
		return &Run{ID: "r", WorkflowName: "wf", Name: "n", Trust: RunTrustFork, Inputs: map[string]any{"n": json.Number("9007199254740993")}, Budget: &RunBudget{WarnTokens: 7, MaxTokens: 9}}
	}
	for name, tc := range map[string]struct {
		edit func(*Run)
		want []RunFieldDifference
	}{
		"equal":                {edit: func(*Run) {}},
		"same inputs, a copy":  {edit: func(r *Run) { r.Inputs = map[string]any{"n": json.Number("9007199254740993")} }},
		"input value class":    {edit: func(r *Run) { r.Inputs = map[string]any{"n": float64(9007199254740993)} }, want: []RunFieldDifference{{Field: "Inputs", Launch: true}}},
		"execution sub-field":  {edit: func(r *Run) { r.Budget.MaxTokens = 1 }, want: []RunFieldDifference{{Field: "Budget.MaxTokens"}}},
		"launch sub-field":     {edit: func(r *Run) { r.Budget.WarnTokens = 1 }, want: []RunFieldDifference{{Field: "Budget.WarnTokens", Launch: true}}},
		"nil split field":      {edit: func(r *Run) { r.Budget = nil }, want: []RunFieldDifference{{Field: "Budget.MaxTokens"}, {Field: "Budget.WarnTokens", Launch: true}}},
		"zero split sub-field": {edit: func(r *Run) { r.Budget = &RunBudget{WarnTokens: 7, MaxTokens: 9, MaxIterations: 0} }},
		"declaration order":    {edit: func(r *Run) { r.Name, r.Trust = "other", RunTrustDefault }, want: []RunFieldDifference{{Field: "Name"}, {Field: "Trust", Launch: true}}},
		"field JSON omits":     {edit: func(r *Run) { r.FrozenProgram = &FrozenProgram{} }, want: []RunFieldDifference{{Field: "FrozenProgram"}}},
		"empty as stored":      {edit: func(r *Run) { r.ExtraSkills = []string{} }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a, b := base(), base()
			tc.edit(b)
			got, err := RunFieldDifferences(ctx, a, b)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("RunFieldDifferences = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// TestLaunchProjectionFieldsAreTheLaunchFields: the launch projection is
// every launch field of runFieldPhases and every launch sub-field of a split
// field, and nothing else: ExecutionContext without its workspace, Budget by
// its warning threshold alone.
func TestLaunchProjectionFieldsAreTheLaunchFields(t *testing.T) {
	t.Parallel()
	fields, err := LaunchProjectionFields()
	if err != nil {
		t.Fatal(err)
	}
	var want []string
	for name, phase := range runFieldPhases {
		if phase == launchField {
			want = append(want, name)
		}
	}
	if got := slices.Sorted(slices.Values(fields)); !slices.Equal(got, slices.Sorted(slices.Values(want))) {
		t.Fatalf("LaunchProjectionFields = %v, want the launch fields of runFieldPhases %v", got, slices.Sorted(slices.Values(want)))
	}
	for _, name := range []string{"ExecutionContext.Lineage", "Budget.WarnTokens", "Inputs", "Trust"} {
		if !slices.Contains(fields, name) {
			t.Errorf("the launch projection misses %s", name)
		}
	}
	for _, name := range []string{"ExecutionContext.Workspace", "Budget.MaxCostUSD", "Budget", "ExecutionContext", "Status"} {
		if slices.Contains(fields, name) {
			t.Errorf("the launch projection holds %s", name)
		}
	}
}
