package runview

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/iterion-cloud/iterion/internal/gittest"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/store"
)

const namesChildBot = `
secrets:
  db_password: "${NAMES_DB_PASSWORD}"

schema gate_out:
  approved: bool

schema child_out:
  shopfront_version: string
  commit: string

human review:
  output: gate_out

tool wrap:
  command: ` + "`printf '{\"shopfront_version\":\"1.4.2\",\"commit\":\"abc\"}'`" + `
  output: child_out

workflow gate_child:
  worktree: none
  sandbox: none
  entry: review
  review -> wrap
  wrap -> done
`

const namesParentBot = `
schema pout:
  ready: bool

schema sum:
  version: string
  commit: string

tool prep:
  command: ` + "`printf '{\"ready\":true}'`" + `
  output: pout

subbot run_child:
  source: "gate_child.bot"

compute summarize:
  output: sum
  expr:
    version: "outputs.run_child.shopfront_version"
    commit: "outputs.run_child.commit"

workflow gate_parent:
  worktree: none
  sandbox: none
  entry: prep
  prep -> run_child
  run_child -> summarize
  summarize -> done
`

// A sub-bot that paused at a gate hands its output over through its event log,
// which is redacted. The parent reads a field by its name, so a declared secret
// that is a word of that name leaves the name as it is.
func TestAParentReadsASubbotFieldWhoseNameHoldsASecretsWord(t *testing.T) {
	t.Setenv("NAMES_DB_PASSWORD", "shopfront")
	dir := t.TempDir()
	parentPath := filepath.Join(dir, "gate_parent.bot")
	for path, src := range map[string]string{filepath.Join(dir, "gate_child.bot"): namesChildBot, parentPath: namesParentBot} {
		if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	ctx := context.Background()
	svc, err := NewService(dir, WithLogger(iterlog.Nop()), WithWorkDir(gittest.SourceRepo(t)))
	if err != nil {
		t.Fatal(err)
	}
	defer stopService(t, svc)
	res, err := svc.Launch(ctx, LaunchSpec{FilePath: parentPath})
	if err != nil {
		t.Fatal(err)
	}
	childID := waitForSubbotStatus(t, svc, res.RunID, store.RunStatusPausedWaitingHuman)
	child, err := svc.store.LoadRun(ctx, childID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Resume(ctx, ResumeSpec{RunID: childID, FilePath: child.FilePath, Answers: map[string]any{"approved": true}}); err != nil {
		t.Fatal(err)
	}
	awaitRunCompletion(t, res.Done, "the parent did not finish")
	var summary map[string]any
	if err := svc.store.ScanEvents(ctx, res.RunID, func(e *store.Event) bool {
		if e.Type == store.EventNodeFinished && e.NodeID == "summarize" {
			summary, _ = e.Data["output"].(map[string]any)
		}
		return true
	}); err != nil {
		t.Fatal(err)
	}
	if summary["version"] != "1.4.2" || summary["commit"] != "abc" {
		t.Errorf("the parent reads %v from its sub-bot, want version 1.4.2 and commit abc", summary)
	}
}
