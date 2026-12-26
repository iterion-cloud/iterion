package runview

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/runtime"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// Mutation: drop FailureSpendRefused from childEndKeepsBinding. A recorded
// child that ended on a refused spend keeps its parent's binding, and the
// parent's subbot node fails with the code its runtime latches a child's
// refusal on, naming the child to resume first. A child that ended on an
// ordinary code still lets the parent spawn a fresh one.
func TestReattachSubbotKeepsSpendRefusedChild(t *testing.T) {
	for _, status := range []store.RunStatus{store.RunStatusFailed, store.RunStatusFailedResumable, store.RunStatusCancelled} {
		for _, tc := range []struct {
			code  store.FailureCode
			keeps bool
		}{
			{store.FailureSpendRefused, true},
			{store.FailureExecutionFailed, false},
		} {
			t.Run(fmt.Sprintf("%s/%s", status, tc.code), func(t *testing.T) {
				s := mustStore(t)
				ctx := context.Background()
				for _, id := range []string{"parent", "child"} {
					if _, err := s.CreateRun(ctx, id, id, nil); err != nil {
						t.Fatal(err)
					}
				}
				if err := s.SetSubbotChild(ctx, "parent", "invoke", "child"); err != nil {
					t.Fatal(err)
				}
				if err := s.UpdateRunStatusCoded(ctx, "child", status, `node "spend": spend refused: _tokens -5000 is negative`, tc.code); err != nil {
					t.Fatal(err)
				}
				_, err, handled := ReattachSubbotChild(ctx, s, runtime.SubbotRequest{ParentRunID: "parent", NodeID: "invoke", ReattachKey: "invoke"}, iterlog.Nop())
				p, lerr := s.LoadRun(ctx, "parent")
				if lerr != nil {
					t.Fatal(lerr)
				}
				binding := p.SubbotChildren["invoke"]
				if !tc.keeps {
					if handled || err != nil || binding != "" {
						t.Fatalf("a child that ended %s is not re-run fresh: handled=%v err=%v binding=%q", tc.code, handled, err, binding)
					}
					return
				}
				if !handled {
					t.Fatalf("SPEND_REFUSED_CHILD_RESPAWNED: handled=false err=%v binding=%q; want the child kept and its refusal returned", err, binding)
				}
				if got := runtime.ClassifyError(err); got != runtime.ErrCodeSpendRefused {
					t.Errorf("the parent reads the re-attached child's failure as %q, want %s: %v", got, runtime.ErrCodeSpendRefused, err)
				}
				if binding != "child" {
					t.Errorf("the refused child's binding is lost: %v", p.SubbotChildren)
				}
				if err == nil || !strings.Contains(err.Error(), "_tokens -5000 is negative") {
					t.Errorf("the failure loses the child's words: %v", err)
				}
				if err == nil || !strings.Contains(err.Error(), "resume child run child first, or rewind the parent onto its subbot node") {
					t.Errorf("the failure does not name the ways past the kept child: %v", err)
				}
			})
		}
	}
}

// spendGlitchChild is a child whose tool declares a spend no counter can
// hold on its first execution only, as a provider report read as a glitch
// would: every later execution of the node — a resume of this child, or a
// fresh child — returns a bookable output. The marker file records that the
// node ran.
const spendGlitchChild = `tool spend:
  command: ` + "`if [ -e '%[1]s' ]; then printf '{\"ok\":true}'; else : > '%[1]s'; printf '{\"_tokens\": -5000}'; fi`" + `

workflow spend_child:
  worktree: none
  sandbox: none
  entry: spend
  budget:
    max_tokens: 1000
  spend -> done
`

const spendGlitchParent = `subbot run_child:
  source: "spend_child.bot"

workflow spend_parent:
  worktree: none
  sandbox: none
  entry: run_child
  run_child -> done
`

// spendRefusedTree is a parent whose subbot child refused its spend on the
// parent's first execution: both runs ended failed_resumable with
// SPEND_REFUSED, and the parent still binds the child under run_child.
type spendRefusedTree struct {
	svc        *Service
	parentPath string
	parentID   string
	childID    string
}

func launchSpendRefusedTree(t *testing.T) spendRefusedTree {
	t.Helper()
	t.Setenv("ITERION_ORPHAN_RECONCILE_INTERVAL", "0")
	// The code under test gets a home and a temp dir the test owns.
	t.Setenv("HOME", t.TempDir())
	t.Setenv("TMPDIR", t.TempDir())
	dir := t.TempDir()
	writeFile(t, dir, "spend_child.bot", fmt.Sprintf(spendGlitchChild, filepath.Join(t.TempDir(), "spent")))
	parentPath := filepath.Join(dir, "spend_parent.bot")
	writeFile(t, dir, "spend_parent.bot", spendGlitchParent)
	svc, err := NewService(filepath.Join(dir, "store"), WithLogger(iterlog.Nop()), WithWorkDir(dir), WithSandboxDefault("none"))
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	t.Cleanup(func() { stopService(t, svc) })
	res, err := svc.Launch(context.Background(), LaunchSpec{FilePath: parentPath})
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}
	awaitRunCompletion(t, res.Done, "the parent did not end after its child refused a spend")
	tree := spendRefusedTree{svc: svc, parentPath: parentPath, parentID: res.RunID}
	children := childRunsOf(t, svc, tree.parentID)
	if len(children) != 1 {
		t.Fatalf("scenario broken: %d child runs after the first execution, want 1: %v", len(children), children)
	}
	tree.childID = children[0]
	requireRunEnded(t, svc, tree.childID, store.RunStatusFailedResumable, store.FailureSpendRefused)
	parent := requireRunEnded(t, svc, tree.parentID, store.RunStatusFailedResumable, store.FailureSpendRefused)
	if parent.SubbotChildren["run_child"] != tree.childID {
		t.Fatalf("scenario broken: the parent does not bind its refused child after the first execution: %v", parent.SubbotChildren)
	}
	return tree
}

// resumeParent re-drives the parent from its persisted state and waits for
// it to end.
func (tree spendRefusedTree) resumeParent(t *testing.T) {
	t.Helper()
	res, err := tree.svc.Resume(context.Background(), ResumeSpec{RunID: tree.parentID, FilePath: tree.parentPath})
	if err != nil {
		t.Fatalf("resume the parent: %v", err)
	}
	awaitRunCompletion(t, res.Done, "the re-driven parent did not end")
}

func childRunsOf(t *testing.T, svc *Service, parentID string) []string {
	t.Helper()
	ids, err := svc.store.ListChildRuns(context.Background(), parentID)
	if err != nil {
		t.Fatalf("list the child runs of %s: %v", parentID, err)
	}
	slices.Sort(ids)
	return ids
}

func requireRunEnded(t *testing.T, svc *Service, runID string, status store.RunStatus, code store.FailureCode) *store.Run {
	t.Helper()
	r, err := svc.store.LoadRun(context.Background(), runID)
	if err != nil {
		t.Fatalf("load run %s: %v", runID, err)
	}
	if r.Status != status || r.FailureCode != code {
		t.Fatalf("run %s ended %s (%s): %q; want %s (%s)", runID, r.Status, r.FailureCode, r.Error, status, code)
	}
	return r
}

// A parent re-driven while its subbot child stays refused — redelivered after
// the process died between the child's SPEND_REFUSED write and its own
// failure write, or resumed by hand — re-attaches that child: it ends
// SPEND_REFUSED itself, no fresh child runs the refused node again, and the
// binding stays for the next resume. A fresh child here returns a bookable
// output, so a parent that spawned one would finish past a spend no cap saw.
func TestAReDrivenParentReattachesItsSpendRefusedChild(t *testing.T) {
	for _, redrive := range []struct {
		name   string
		before func(t *testing.T, tree spendRefusedTree)
	}{
		{"resumed by hand", func(*testing.T, spendRefusedTree) {}},
		{"redelivered after its own failure write was lost", func(t *testing.T, tree spendRefusedTree) {
			if err := tree.svc.store.UpdateRunStatusCoded(context.Background(), tree.parentID, store.RunStatusFailedResumable, "interrupted: the process exited", store.FailureInterrupted); err != nil {
				t.Fatalf("record the parent as interrupted: %v", err)
			}
			requireRunEnded(t, tree.svc, tree.parentID, store.RunStatusFailedResumable, store.FailureInterrupted)
		}},
	} {
		t.Run(redrive.name, func(t *testing.T) {
			tree := launchSpendRefusedTree(t)
			redrive.before(t, tree)
			tree.resumeParent(t)
			if children := childRunsOf(t, tree.svc, tree.parentID); !slices.Equal(children, []string{tree.childID}) {
				t.Errorf("FRESH_CHILD_SPAWNED: child runs %v, want only the refused child %s", children, tree.childID)
			}
			parent, err := tree.svc.store.LoadRun(context.Background(), tree.parentID)
			if err != nil {
				t.Fatal(err)
			}
			if parent.Status != store.RunStatusFailedResumable || parent.FailureCode != store.FailureSpendRefused {
				t.Errorf("REFUSAL_NOT_LATCHED: the parent ended %s (%s): %q; want failed_resumable (SPEND_REFUSED)", parent.Status, parent.FailureCode, parent.Error)
			}
			if !strings.Contains(parent.Error, "resume child run "+tree.childID+" first") {
				t.Errorf("the parent's failure does not name the child to resume first: %q", parent.Error)
			}
			if parent.SubbotChildren["run_child"] != tree.childID {
				t.Errorf("the refused child's binding is lost: %v", parent.SubbotChildren)
			}
		})
	}
}

// The way on that docs/resume.md names: the operator resumes the refused
// child, which runs its node again and finishes, then the parent, which picks
// up that child's output — still one child run.
func TestAParentGoesOnOnceItsSpendRefusedChildIsResumed(t *testing.T) {
	tree := launchSpendRefusedTree(t)
	child, err := tree.svc.store.LoadRun(context.Background(), tree.childID)
	if err != nil {
		t.Fatal(err)
	}
	res, err := tree.svc.Resume(context.Background(), ResumeSpec{RunID: tree.childID, FilePath: child.FilePath})
	if err != nil {
		t.Fatalf("resume the child: %v", err)
	}
	awaitRunCompletion(t, res.Done, "the resumed child did not end")
	requireRunEnded(t, tree.svc, tree.childID, store.RunStatusFinished, "")
	tree.resumeParent(t)
	requireRunEnded(t, tree.svc, tree.parentID, store.RunStatusFinished, "")
	if children := childRunsOf(t, tree.svc, tree.parentID); !slices.Equal(children, []string{tree.childID}) {
		t.Errorf("child runs %v, want only the resumed child %s", children, tree.childID)
	}
}

// The other way on: a rewind of the parent onto its subbot node releases the
// refused child, so the next resume runs a fresh one.
func TestRewindReleasesASpendRefusedChildToAFreshOne(t *testing.T) {
	tree := launchSpendRefusedTree(t)
	rw, err := tree.svc.Rewind(context.Background(), RewindSpec{RunID: tree.parentID, NodeID: "run_child"})
	if err != nil {
		t.Fatalf("rewind the parent onto its subbot node: %v", err)
	}
	if !slices.Contains(rw.OrphanedChildRuns, tree.childID) {
		t.Fatalf("the rewind did not release the refused child %s: %v", tree.childID, rw.OrphanedChildRuns)
	}
	tree.resumeParent(t)
	requireRunEnded(t, tree.svc, tree.parentID, store.RunStatusFinished, "")
	children := childRunsOf(t, tree.svc, tree.parentID)
	if len(children) != 2 || !slices.Contains(children, tree.childID) {
		t.Fatalf("child runs %v, want the refused child %s and one fresh child", children, tree.childID)
	}
	for _, id := range children {
		if id != tree.childID {
			requireRunEnded(t, tree.svc, id, store.RunStatusFinished, "")
		}
	}
}
