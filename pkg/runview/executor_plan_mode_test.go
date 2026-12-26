package runview

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// Plan mode keeps its state under the run's store dir, and in memory when
// the executor has none: building the executor, entering plan mode and
// leaving it write nothing outside the run store and the store dir, and
// without a store the tools name no file. A state dir joined to an empty
// store dir is the relative path `plan-mode`, which put the directory, and
// the settings plan mode writes, beside whatever built the executor
// (`pkg/server/plan-mode` after its tests).
//
// The working directory, the run's workspace, the run store and the store
// dir live under one parent, itself inside the test's own temp dir, and
// that whole tree is compared before and after: a write beside the
// workspace or beside the parent counts as much as one inside it, and a
// symlink under a store that leads out of the stores counts as a write
// outside them. A write outside the test's temp dir is beyond this check.
//
// Mutants: the unguarded filepath.Join(spec.StoreDir, "plan-mode") → the
// no-store case reddens on the working directory's entry; the no-store
// state rooted in the workspace → it reddens on the paths the tools name
// and on the workspace's entry.
func TestBuildExecutor_PlanModeWritesNothingOutsideItsStore(t *testing.T) {
	for _, withStore := range []bool{false, true} {
		name := "NoStoreDir"
		if withStore {
			name = "StoreDir"
		}
		t.Run(name, func(t *testing.T) {
			outer := t.TempDir()
			parent := filepath.Join(outer, "parent")
			if err := os.Mkdir(parent, 0o755); err != nil {
				t.Fatal(err)
			}
			cwd, workDir, runStore := filepath.Join(parent, "cwd"), filepath.Join(parent, "workspace"), filepath.Join(parent, "runstore")
			storeDir := ""
			if withStore {
				storeDir = filepath.Join(parent, "store")
			}
			for _, dir := range []string{cwd, workDir, storeDir} {
				if dir != "" {
					if err := os.Mkdir(dir, 0o755); err != nil {
						t.Fatal(err)
					}
				}
			}
			t.Chdir(cwd)
			st, err := store.New(runStore)
			if err != nil {
				t.Fatal(err)
			}
			// Only the run store and the store dir may change.
			owned := func(path string) bool {
				for _, root := range []string{runStore, storeDir} {
					if root != "" && (path == root || strings.HasPrefix(path, root+string(filepath.Separator))) {
						return true
					}
				}
				return false
			}
			before := treeOutside(t, outer, owned)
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
				WorkDir:  workDir,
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
				if !withStore && (out["settingsPath"] != "" || out["statePath"] != "") {
					t.Errorf("%s without a store names settings %v and state %v, want no file", name, out["settingsPath"], out["statePath"])
				}
			}
			after := treeOutside(t, outer, owned)
			for _, p := range after {
				if !slices.Contains(before, p) {
					t.Errorf("the executor's build and plan mode wrote %s, outside the run store and the store dir", p)
				}
			}
			if withStore {
				if _, err := os.Stat(filepath.Join(storeDir, "plan-mode")); err != nil {
					t.Fatalf("plan mode's state dir under the store: %v", err)
				}
			}
		})
	}
}

// treeOutside lists every path under root, relative to it, except those
// owned reports, and adds every symlink under an owned path whose target
// is not owned: a write through it lands outside.
func treeOutside(t *testing.T, root string, owned func(string) bool) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if owned(path) {
			if d.Type()&fs.ModeSymlink != 0 {
				target, err := filepath.EvalSymlinks(path)
				if err != nil || !owned(target) {
					out = append(out, path+" -> "+target)
				}
			}
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		out = append(out, rel)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}
