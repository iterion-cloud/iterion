package runner

import (
	"context"
	"errors"
	"strings"
	"testing"

	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/queue"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// A bundle reference without a frozen snapshot — what a publisher older than
// snapshots wrote, back through a DLQ replay — is refused, never rebuilt from
// the bot store: a slug deleted and created again restarts its versions, so
// "the launch's version" can be another bot's program (#3871). The refusal is
// typed ErrLegacyBotBundle, an ErrIRUnloadable, names the bot and the way
// out, and hands back no bundle. Red when a legacy reference materializes
// anything, or when its refusal stops being typed.
func TestMaterializeBotBundle_ALegacyReferenceIsRefused(t *testing.T) {
	r := &Runner{}
	for _, ref := range []*queue.BotBundleRef{
		{TenantID: "t1", Slug: "probe", Version: 1},
		{TenantID: "__platform__", Slug: "probe", Version: 7},
	} {
		b, cleanup, err := r.materializeBotBundle(context.Background(), ref)
		if b != nil || cleanup != nil {
			t.Fatalf("legacy reference %+v materialized a bundle", ref)
		}
		if !errors.Is(err, ErrLegacyBotBundle) || !errors.Is(err, ErrIRUnloadable) {
			t.Fatalf("legacy reference %+v: err = %v, want ErrLegacyBotBundle (an ErrIRUnloadable)", ref, err)
		}
		for _, want := range []string{ref.Slug, "resume"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("refusal %q does not name %q", err, want)
			}
		}
	}
}

// The public road: a delivery whose message names a stored bot without a
// frozen snapshot — a DLQ replay of a pre-snapshot publication — is refused
// before the engine. The run is left failed_resumable with IR_UNLOADABLE and
// a refusal that names the way out (a resume re-resolves and freezes), and
// the delivery is acked: a redelivery would reach the same refusal. Red when
// the run executes, is left for a redelivery, or stops saying how to resume.
func TestExecuteRun_ALegacyBotBundleMessageIsRefusedForAResume(t *testing.T) {
	fs, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := fs.CreateRun(ctx, "run-legacy", "first", nil); err != nil {
		t.Fatal(err)
	}
	r := &Runner{cfg: Config{Store: fs, WorkDir: t.TempDir(), Logger: iterlog.New(iterlog.LevelDebug, nil)}}
	msg := &queue.RunMessage{RunID: "run-legacy", WorkflowName: "first", BotID: "probe", IRCompiled: irProgram(t, "first"),
		BotBundle: &queue.BotBundleRef{TenantID: "t1", Slug: "probe", Version: 1}}
	execErr := r.executeRun(ctx, msg, nil, nil)
	if !errors.Is(execErr, ErrLegacyBotBundle) {
		t.Fatalf("executeRun err = %v, want ErrLegacyBotBundle", execErr)
	}
	if got := classifyExecResult(execErr, msg.RunID); got.action != actionAck || got.finalStatus != "bot_bundle_unfrozen" {
		t.Fatalf("classified as %s/%v, want bot_bundle_unfrozen/ack: a redelivery reaches the same refusal", got.finalStatus, got.action)
	}
	run, err := fs.LoadRun(ctx, "run-legacy")
	if err != nil {
		t.Fatal(err)
	}
	if run.Status != store.RunStatusFailedResumable || run.FailureCode != store.FailureIRUnloadable {
		t.Fatalf("run = %s/%s, want failed_resumable/IR_UNLOADABLE", run.Status, run.FailureCode)
	}
	if run.PreEngineRefusal == nil || !strings.Contains(run.PreEngineRefusal.Message, "resume the run to re-resolve the bot") {
		t.Fatalf("refusal = %+v, want the way out: a resume re-resolves and freezes the bot", run.PreEngineRefusal)
	}
}
