package runview

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/runtime"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// Mutation: drop FailureSpendRefused from childEndKeepsBinding. A recorded
// child that ended on a refused spend keeps its parent's binding, and the
// parent's subbot node fails with the code its runtime latches a child's
// refusal on, naming the child to resume first — ahead of the child's words,
// without the child's own remedy (mutations: append the clause after the
// child's words; keep the text after the child's last hint separator). A
// child that ended on an ordinary code still lets the parent spawn a fresh
// one.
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
				childError := `node "spend": spend refused: _tokens -5000 is negative` + store.RunErrorHintSeparator + "fix the node's output or the provider, then resume the run by hand"
				if err := s.UpdateRunStatusCoded(ctx, "child", status, childError, tc.code); err != nil {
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
				if err == nil {
					return
				}
				msg := err.Error()
				clause := strings.Index(msg, "resume child run child first, or rewind the parent onto its subbot node")
				if clause < 0 {
					t.Errorf("the failure does not name the ways past the kept child: %v", err)
				}
				if words := strings.Index(msg, "_tokens -5000 is negative"); clause >= 0 && words >= 0 && clause > words {
					t.Errorf("CLAUSE_AFTER_CHILD_WORDS: the ways past the child follow the child's words, where a clip of the parent's record drops them first: %v", err)
				}
				if strings.Contains(msg, store.RunErrorHintSeparator) || strings.Contains(msg, "then resume the run by hand") {
					t.Errorf("CHILD_REMEDY_KEPT: the child's own remedy rides into the parent's failure, ahead of the remedy the parent appends: %v", err)
				}
			})
		}
	}
}

// keptChildReattach binds child to parent under invoke, ends the child
// failed_resumable with code, and re-attaches it through the engine's
// attachment observer, which onAttached stands for.
func keptChildReattach(t *testing.T, code store.FailureCode, onAttached func(string) error) (store.RunStore, error, bool) {
	t.Helper()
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
	if err := s.UpdateRunStatusCoded(ctx, "child", store.RunStatusFailedResumable, "the child's failure", code); err != nil {
		t.Fatal(err)
	}
	_, err, handled := ReattachSubbotChild(ctx, s, runtime.SubbotRequest{ParentRunID: "parent", NodeID: "invoke", ReattachKey: "invoke", OnChildAttached: onAttached}, iterlog.Nop())
	return s, err, handled
}

// Mutation: drop the attach call from ReattachSubbotChild's kept-child arm.
// An attempt that ends on a kept child records that child in its own event
// window, as an attempt that consumes or parks on one does, so the console
// lists the child under the attempt its failure names.
func TestReattachSubbotRecordsTheKeptChildInItsAttempt(t *testing.T) {
	for _, code := range []store.FailureCode{store.FailureSpendRefused, store.FailureAmbiguousEffect} {
		t.Run(string(code), func(t *testing.T) {
			var attached []string
			_, err, handled := keptChildReattach(t, code, func(id string) error {
				attached = append(attached, id)
				return nil
			})
			if !handled || runtime.ClassifyError(err) != code {
				t.Fatalf("scenario broken: the %s child is not kept: handled=%v err=%v", code, handled, err)
			}
			if !slices.Equal(attached, []string{"child"}) {
				t.Errorf("KEPT_CHILD_NOT_ATTACHED: the attempt that ends on the kept child records %v, want [child]", attached)
			}
		})
	}
}

// Mutation: return the attachment write's error alone from the kept-child
// arm. The write failing does not change what the attempt ends on: the
// parent still reads the child's code, the write's failure is reported after
// it, and the binding stays.
func TestReattachSubbotKeepsTheChildCodeWhenItsAttachmentFails(t *testing.T) {
	for _, code := range []store.FailureCode{store.FailureSpendRefused, store.FailureAmbiguousEffect} {
		t.Run(string(code), func(t *testing.T) {
			s, err, handled := keptChildReattach(t, code, func(string) error {
				return errors.New("event log unreachable")
			})
			if !handled {
				t.Fatalf("a kept child whose attachment write fails is released: err=%v", err)
			}
			if got := runtime.ClassifyError(err); got != code {
				t.Errorf("ATTACH_FAILURE_HIDES_CODE: the parent reads %q, want the child's %s: %v", got, code, err)
			}
			if err == nil || !strings.Contains(err.Error(), "record subbot attachment: event log unreachable") || !strings.Contains(err.Error(), "the child's failure") {
				t.Errorf("the failure loses the child's words or the write's: %v", err)
			}
			p, lerr := s.LoadRun(context.Background(), "parent")
			if lerr != nil {
				t.Fatal(lerr)
			}
			if p.SubbotChildren["invoke"] != "child" {
				t.Errorf("the kept child's binding is lost: %v", p.SubbotChildren)
			}
		})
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
	requireChildRemedy(t, parent, tree.childID)
	return tree
}

// The parent's record must tell the operator which child to resume in its
// own remedy, even when the earlier text already mentions a kept child.
func requireChildRemedy(t *testing.T, parent *store.Run, childID string) {
	t.Helper()
	_, hint, ok := strings.Cut(parent.Error, store.RunErrorHintSeparator)
	if !ok || strings.Contains(hint, store.RunErrorHintSeparator) ||
		!strings.Contains(hint, "resume child run "+childID+" first") ||
		!strings.Contains(hint, "rewind the parent onto its subbot node") ||
		!strings.Contains(hint, "or inside a fan-out onto its router") ||
		strings.Contains(hint, "then resume the run by hand") {
		t.Errorf("want one parent remedy naming child %s and how to release it, got %q", childID, parent.Error)
	}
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

// attachedChildren lists the child run ids a run's subbot_attached events
// name, in event order.
func attachedChildren(t *testing.T, svc *Service, runID string) []string {
	t.Helper()
	events, err := svc.store.LoadEvents(context.Background(), runID)
	if err != nil {
		t.Fatalf("load the events of %s: %v", runID, err)
	}
	var ids []string
	for _, e := range events {
		if e.Type == store.EventSubbotAttached {
			ids = append(ids, fmt.Sprint(e.Data["child_run_id"]))
		}
	}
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
			requireChildRemedy(t, parent, tree.childID)
			if parent.SubbotChildren["run_child"] != tree.childID {
				t.Errorf("the refused child's binding is lost: %v", parent.SubbotChildren)
			}
			if got := attachedChildren(t, tree.svc, tree.parentID); !slices.Equal(got, []string{tree.childID}) {
				t.Errorf("the re-driven attempt records attached children %v, want the refused child %s", got, tree.childID)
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

const nestedSpendMid = `subbot grand_node:
  source: "%s"

workflow spend_mid:
  worktree: none
  sandbox: none
  entry: grand_node
  grand_node -> done
`

const nestedSpendTop = `subbot mid_node:
  source: "%s"

workflow spend_top:
  worktree: none
  sandbox: none
  entry: mid_node
  mid_node -> done
`

// runsListErrorRunes is the bound the runs list clips a run's error to
// (pkg/runops, store.ClipRunError).
const runsListErrorRunes = 1200

// A refusal two subbot levels down, followed message by message: the top
// names its direct child to resume first, and that child, resumed, re-attaches
// its own refused child and names it. Each level cuts its child's remedy, so
// the top's record carries one, its own, and the clause naming the direct
// child sits at the head of the record, which the runs list's clip keeps when
// the chain runs past that bound (mutations: append the clause after the
// child's words; keep the child's remedy).
func TestANestedSpendRefusalNamesTheDirectChildFirst(t *testing.T) {
	t.Setenv("ITERION_ORPHAN_RECONCILE_INTERVAL", "0")
	// The code under test gets a home and a temp dir the test owns.
	t.Setenv("HOME", t.TempDir())
	t.Setenv("TMPDIR", t.TempDir())
	dir := t.TempDir()
	// Long sources make the top's record run past the runs list's bound.
	grandFile := strings.Repeat("g", 230) + ".bot"
	midFile := strings.Repeat("m", 230) + ".bot"
	writeFile(t, dir, grandFile, fmt.Sprintf(spendGlitchChild, filepath.Join(t.TempDir(), "spent")))
	writeFile(t, dir, midFile, fmt.Sprintf(nestedSpendMid, grandFile))
	topPath := filepath.Join(dir, "spend_top.bot")
	writeFile(t, dir, "spend_top.bot", fmt.Sprintf(nestedSpendTop, midFile))
	svc, err := NewService(filepath.Join(dir, "store"), WithLogger(iterlog.Nop()), WithWorkDir(dir), WithSandboxDefault("none"))
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	t.Cleanup(func() { stopService(t, svc) })
	ctx := context.Background()
	res, err := svc.Launch(ctx, LaunchSpec{FilePath: topPath})
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}
	awaitRunCompletion(t, res.Done, "the top did not end after its grandchild refused a spend")
	top := requireRunEnded(t, svc, res.RunID, store.RunStatusFailedResumable, store.FailureSpendRefused)
	midID := top.SubbotChildren["mid_node"]
	if midID == "" {
		t.Fatalf("scenario broken: the top binds no child: %v", top.SubbotChildren)
	}
	mid := requireRunEnded(t, svc, midID, store.RunStatusFailedResumable, store.FailureSpendRefused)
	grandID := mid.SubbotChildren["grand_node"]
	if grandID == "" {
		t.Fatalf("scenario broken: the middle run binds no child: %v", mid.SubbotChildren)
	}

	requireChildRemedy(t, top, midID)
	requireChildRemedy(t, mid, grandID)

	rm, err := svc.Resume(ctx, ResumeSpec{RunID: midID, FilePath: mid.FilePath})
	if err != nil {
		t.Fatalf("resume the middle run: %v", err)
	}
	awaitRunCompletion(t, rm.Done, "the resumed middle run did not end")
	mid = requireRunEnded(t, svc, midID, store.RunStatusFailedResumable, store.FailureSpendRefused)
	requireChildRemedy(t, mid, grandID)

	rt, err := svc.Resume(ctx, ResumeSpec{RunID: res.RunID, FilePath: topPath})
	if err != nil {
		t.Fatalf("resume the top: %v", err)
	}
	awaitRunCompletion(t, rt.Done, "the resumed top did not end")
	top = requireRunEnded(t, svc, res.RunID, store.RunStatusFailedResumable, store.FailureSpendRefused)
	if n := utf8.RuneCountInString(top.Error); n <= runsListErrorRunes {
		t.Fatalf("scenario broken: the top's failure is %d runes, within the runs list's %d-rune bound: %q", n, runsListErrorRunes, top.Error)
	}
	requireChildRemedy(t, top, midID)
	midClause := "resume child run " + midID + " first"
	if i, j := strings.Index(top.Error, midClause), strings.Index(top.Error, "resume child run "+grandID+" first"); i < 0 || j < 0 || i > j {
		t.Errorf("the top's failure does not name its direct child %s ahead of the grandchild %s: %q", midID, grandID, top.Error)
	}
	if clipped := store.ClipRunError(top.Error, runsListErrorRunes); !strings.Contains(clipped, midClause) {
		t.Errorf("CLAUSE_CLIPPED: the runs list's clip of the top's failure drops the child to resume first: %q", clipped)
	}
}

// Mutation: join the attachment write's error with %w whatever it is, or
// with %v whatever it is. A cancel of the parent landing while its re-driven
// attempt records the kept child fails that write with the attempt's context
// error; the error the subbot node returns keeps the child's code and the
// write's words, but no context error in its chain, which the runtime reads
// as a stopped child and settles as the parent's cancellation over the
// child's deterministic refusal. An authority refusal the write meets — the
// run's value format changed — stays in the chain, which the runtime reads to
// write no failure over a successor.
func TestReattachSubbotKeepsAKeptChildVerdictOverAStoppedAttachment(t *testing.T) {
	for _, tc := range []struct {
		name      string
		writeErr  error
		ctxErr    error
		authority bool
	}{
		{"cancelled", fmt.Errorf("runtime: emit subbot_attached: %w", context.Canceled), context.Canceled, false},
		{"deadline", fmt.Errorf("runtime: emit subbot_attached: %w", context.DeadlineExceeded), context.DeadlineExceeded, false},
		{"value format changed", fmt.Errorf("runtime: emit subbot_attached: %w", store.ErrValueFormatChanged), nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err, handled := keptChildReattach(t, store.FailureSpendRefused, func(string) error { return tc.writeErr })
			if !handled || runtime.ClassifyError(err) != runtime.ErrCodeSpendRefused {
				t.Fatalf("scenario broken: the refused child is not kept: handled=%v err=%v", handled, err)
			}
			if !strings.Contains(err.Error(), tc.writeErr.Error()) {
				t.Errorf("the failure loses the write's words: %v", err)
			}
			if tc.ctxErr != nil && errors.Is(err, tc.ctxErr) {
				t.Errorf("STOPPED_ATTACH_IN_CHAIN: the kept child's failure carries the write's %v, which the runtime reads as a stopped child: %v", tc.ctxErr, err)
			}
			if tc.authority && !store.IsValueFormatRefusal(err) {
				t.Errorf("AUTHORITY_REFUSAL_DROPPED: the write's value-format refusal leaves the chain: %v", err)
			}
		})
	}
}

// fanRefusalChild is a fan-out item's child: its tool marks that the item ran,
// then runs the refusal logic the test picks.
const fanRefusalChild = `vars:
  ticket: string = "none"

tool work:
  command: ` + "`printf x >> '%[1]s/ran-{{vars.ticket}}'; %[2]s`" + `

workflow fan_child:
  worktree: none
  sandbox: none
  entry: work
  budget:
    max_tokens: 1000
  work -> done
`

// The first child to run refuses its spend once.
const fanRefuseFirst = `if [ ! -e '%[1]s/spent' ]; then : > '%[1]s/spent'; printf '{"_tokens": -5000}'; else printf '{"ok":true}'; fi`

// The second child to run refuses its spend once; the first finishes.
const fanRefuseSecond = `if [ ! -e '%[1]s/first' ]; then : > '%[1]s/first'; printf '{"ok":true}'; elif [ ! -e '%[1]s/spent' ]; then : > '%[1]s/spent'; printf '{"_tokens": -5000}'; else printf '{"ok":true}'; fi`

const fanRefusalParent = `schema items_out:
  items: json

router dispatch:
  mode: fan_out_each
  over: "{{outputs.make_items.items}}"
  as: ep

tool make_items:
  command: "printf '{\"items\":[{\"id\":\"ep1\"},{\"id\":\"ep2\"}]}'"
  output: items_out

compute collect:
  await: wait_all
  expr:
    done: "true"

subbot run_child:
  source: "fan_child.bot"
  with {
    ticket: "{{outputs.dispatch.ep.id}}",
  }

workflow fan_parent:
  worktree: none
  sandbox: none
  entry: make_items
  budget:
    max_parallel_branches: 1
  make_items -> dispatch
  dispatch -> run_child
  run_child -> collect
  collect -> done
`

// Mutation: drop the fan-out router from the SPEND_REFUSED clause. Inside a
// fan-out whose refused child ran first, the fan-out never reached its subbot
// node, so a rewind onto it is refused (#4746): the re-driven parent's failure
// names the rewind onto the fan-out's router, and that rewind releases the
// refused child, whichever item's child refused, so the next resume finishes.
func TestAFanOutParentNamesItsRouterToReleaseARefusedChild(t *testing.T) {
	for _, order := range []struct{ name, logic string }{
		{"refused child runs first", fanRefuseFirst},
		{"sibling finishes first", fanRefuseSecond},
	} {
		t.Run(order.name, func(t *testing.T) {
			t.Setenv("ITERION_ORPHAN_RECONCILE_INTERVAL", "0")
			// The code under test gets a home and a temp dir the test owns.
			t.Setenv("HOME", t.TempDir())
			t.Setenv("TMPDIR", t.TempDir())
			dir := t.TempDir()
			marks := t.TempDir()
			writeFile(t, dir, "fan_child.bot", fmt.Sprintf(fanRefusalChild, marks, fmt.Sprintf(order.logic, marks)))
			parentPath := filepath.Join(dir, "fan_parent.bot")
			writeFile(t, dir, "fan_parent.bot", fanRefusalParent)
			svc, err := NewService(filepath.Join(dir, "store"), WithLogger(iterlog.Nop()), WithWorkDir(dir), WithSandboxDefault("none"))
			if err != nil {
				t.Fatalf("NewService: %v", err)
			}
			t.Cleanup(func() { stopService(t, svc) })
			ctx := context.Background()
			res, err := svc.Launch(ctx, LaunchSpec{FilePath: parentPath})
			if err != nil {
				t.Fatalf("Launch: %v", err)
			}
			awaitRunCompletion(t, res.Done, "the fan-out parent did not end after a child refused a spend")
			first := requireRunEnded(t, svc, res.RunID, store.RunStatusFailedResumable, store.FailureSpendRefused)
			tree := spendRefusedTree{svc: svc, parentPath: parentPath, parentID: res.RunID}
			for _, id := range childRunsOf(t, svc, res.RunID) {
				r, err := svc.store.LoadRun(ctx, id)
				if err != nil {
					t.Fatal(err)
				}
				if r.FailureCode == store.FailureSpendRefused {
					tree.childID = id
				}
			}
			if tree.childID == "" {
				t.Fatalf("scenario broken: no child refused its spend: %v", childRunsOf(t, svc, res.RunID))
			}
			requireChildRemedy(t, first, tree.childID)
			tree.resumeParent(t)
			parent := requireRunEnded(t, svc, res.RunID, store.RunStatusFailedResumable, store.FailureSpendRefused)
			requireChildRemedy(t, parent, tree.childID)
			rw, err := svc.Rewind(ctx, RewindSpec{RunID: res.RunID, NodeID: "dispatch"})
			if err != nil {
				t.Fatalf("rewind the parent onto its fan-out router: %v", err)
			}
			if !slices.Contains(rw.OrphanedChildRuns, tree.childID) {
				t.Fatalf("the rewind onto the router did not release the refused child %s: %v", tree.childID, rw.OrphanedChildRuns)
			}
			tree.resumeParent(t)
			requireRunEnded(t, svc, res.RunID, store.RunStatusFinished, "")
		})
	}
}
