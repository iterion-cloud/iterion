package subbottest

import (
	"bytes"
	"errors"
	"slices"
	"strings"
	"testing"

	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/runtime"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// ChildScreensLegacyRowsOnly runs a compute child under the same pins in
// two document formats. Only the inferred rows of an old root can omit a
// pin incompatible with today's grammar.
func ChildScreensLegacyRowsOnly(t *testing.T, adapter func(*testing.T, *iterlog.Logger) (store.RunStore, runtime.SubbotRunner, string)) {
	rows := []store.RunModelOverride{
		{Selector: "foo/bar", Model: "private-model"},
		{Selector: "*", Model: "openai/gpt-6-sol"},
		{Selector: "n#r", Effort: "high"},
		{Selector: "supervisor:watch", Provider: "private-provider"},
		{Selector: "next", Effort: "low"},
		{Selector: "bad["},
		{Selector: "parent/[ab]*"},
		{Selector: "[ab]*#route"},
	}
	for _, format := range []string{"legacy", "raw"} {
		t.Run(format, func(t *testing.T) {
			var log bytes.Buffer
			st, run, dir := adapter(t, iterlog.New(iterlog.LevelWarn, &log))
			parent, err := st.CreateRun(t.Context(), "parent", "seeded-parent", nil)
			if err != nil {
				t.Fatal(err)
			}
			parent.ModelOverrides = rows
			if format == "raw" {
				parent.LaunchModelOverrides = rows
			}
			if err := st.SaveRun(t.Context(), parent); err != nil {
				t.Fatal(err)
			}
			ctx, err := store.BindRunValueFormat(t.Context(), parent)
			if err != nil {
				t.Fatal(err)
			}
			out, err := run(ctx, BirthRequest(dir))
			if format == "raw" {
				var refusal *runtime.RuntimeError
				if !errors.As(err, &refusal) || refusal.Code != store.FailureIRUnloadable || !strings.Contains(err.Error(), "foo/bar") {
					t.Fatalf("recorded launch rows must still refuse the invalid selector, got %v", err)
				}
				return
			}
			if err != nil || out["ok"] != true {
				t.Fatalf("child did not finish under legacy rows: %v", err)
			}
			_, child, err := store.ObserveRun(t.Context(), st, OnlyChildOf(t, t.Context(), st))
			if err != nil {
				t.Fatal(err)
			}
			want := []store.RunModelOverride{rows[1], rows[4]}
			if !slices.Equal(child.LaunchModelOverrides, want) || !slices.Equal(child.ModelOverrides, want) {
				t.Fatal("child did not persist just the two valid rows in launch order")
			}
			sibling := BirthRequest(dir)
			sibling.NodeID, sibling.ReattachKey = "second", "second"
			if out, err := run(ctx, sibling); err != nil || out["ok"] != true {
				t.Fatalf("sibling did not finish under legacy rows: %v", err)
			}
			warnings := log.String()
			if strings.Count(warnings, "legacy model_overrides") != 1 || !strings.Contains(warnings, `root run "parent"`) ||
				!strings.Contains(warnings, "[1 3 4 6 7 8]") || strings.Contains(warnings, "private-") {
				t.Fatal("expected one warning identifying the root and skipped row numbers without pin values")
			}
		})
	}
}
