package runview

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// Plan mode keeps its state under the run's store dir, and in memory when
// the executor has none: building the executor, entering plan mode and
// leaving it write nothing in the process's working directory. A state dir
// joined to an empty store dir is the relative path `plan-mode`, which put
// the directory, and the settings plan mode writes, beside whatever built
// the executor (`pkg/server/plan-mode` after its tests).
//
// Mutant: the unguarded filepath.Join(spec.StoreDir, "plan-mode") → the
// no-store case reddens on the working directory's entries.
func TestBuildExecutor_PlanModeWritesNothingOutsideItsStore(t *testing.T) {
	for _, tc := range []struct {
		name     string
		storeDir func(t *testing.T) string
	}{
		{"NoStoreDir", func(*testing.T) string { return "" }},
		{"StoreDir", func(t *testing.T) string { return t.TempDir() }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cwd := t.TempDir()
			t.Chdir(cwd)
			storeDir := tc.storeDir(t)
			st, err := store.New(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			wf := &ir.Workflow{
				Name: "plan-mode-state",
				Nodes: map[string]ir.Node{
					"probe": &ir.AgentNode{
						BaseNode: ir.BaseNode{ID: "probe"},
						Tools:    []string{"enter_plan_mode", "exit_plan_mode"},
					},
				},
			}
			exec, err := BuildExecutor(preparedExecutorFixture(t, ExecutorSpec{
				Workflow: wf,
				Store:    st,
				RunID:    "plan-mode-state",
				StoreDir: storeDir,
				WorkDir:  t.TempDir(),
			}))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = exec.Close() })

			for _, name := range []string{"enter_plan_mode", "exit_plan_mode"} {
				out, err := exec.Execute(context.Background(), &ir.ToolNode{
					BaseNode: ir.BaseNode{ID: "invoke-" + name},
					Command:  name,
				}, map[string]any{})
				if err != nil {
					t.Fatalf("%s: %v", name, err)
				}
				if ok, _ := out["success"].(bool); !ok {
					t.Fatalf("%s answered %v, want success", name, out)
				}
			}
			entries, err := os.ReadDir(cwd)
			if err != nil {
				t.Fatal(err)
			}
			for _, e := range entries {
				t.Errorf("the working directory holds %q after the executor's build and plan mode", e.Name())
			}
			if storeDir != "" {
				if _, err := os.Stat(filepath.Join(storeDir, "plan-mode")); err != nil {
					t.Fatalf("plan mode's state dir under the store: %v", err)
				}
			}
		})
	}
}
