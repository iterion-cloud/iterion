package runner

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/queue"
	"github.com/iterion-cloud/iterion/pkg/runtime"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/store/storetest"
)

// A child declaring a clone credential name is refused before it runs, as
// its parent's launch would be: the child runs on the parent's sealed
// credentials, where the forge token is the clone credential only.
func TestASubbotChildDeclaringACloneCredentialIsRefused(t *testing.T) {
	r, _ := subbotTestRunner(t)
	dir := t.TempDir()
	parentDir := filepath.Join(dir, "parent")
	writeSubbotFixture(t, parentDir, "main.bot", subbotTestParent)
	child := strings.Replace(subbotTestChild, "vars:\n", "secrets:\n  gitlab_token:\n    as: file\n    optional: true\n\nvars:\n", 1)
	if child == subbotTestChild {
		t.Fatal("precondition: the child fixture was not given its declaration")
	}
	writeSubbotFixture(t, parentDir, "child.bot", child)
	msg := &queue.RunMessage{RunID: "run-parent", TenantID: "t1", OwnerID: "u1", BotID: "parent"}
	storetest.SeedParentRun(t, r.cfg.Store, msg.RunID)
	run := r.subbotRunnerFor(msg, parentDir, dir, iterlog.Nop())
	_, err := run(boundLegacySubbotFixture(t, context.Background(), msg.RunID), runtime.SubbotRequest{
		Source:      "child.bot",
		Vars:        map[string]any{"ticket": "T-9"},
		ParentRunID: msg.RunID,
		NodeID:      "run_ticket",
		ReattachKey: "run_ticket",
	})
	if !errors.Is(err, secrets.ErrCloneCredentialDeclared) {
		t.Fatalf("subbot runner = %v, want secrets.ErrCloneCredentialDeclared", err)
	}
}
