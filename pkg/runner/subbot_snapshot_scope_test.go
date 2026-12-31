package runner

import (
	"context"
	"path/filepath"
	"testing"

	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/queue"
	"github.com/iterion-cloud/iterion/pkg/runtime"
	"github.com/iterion-cloud/iterion/pkg/store/storetest"
)

// A materialized collection has no .git boundary. Neither a loose main.bot
// nor another loose workflow may pick up the host's enclosing bundle.
func TestSnapshotSubbotFindsOnlyOwnersInItsCollection(t *testing.T) {
	for _, tc := range []struct {
		name, file string
		bundled    bool
	}{
		{"nested", "main.bot", true},
		{"loose main", "main.bot", false},
		{"loose workflow", "step.bot", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, st := subbotTestRunner(t)
			host := t.TempDir()
			writeSubbotFixture(t, host, "main.bot", subbotTestChild)
			writeSubbotFixture(t, host, "manifest.yaml", "name: outside\n")
			root := filepath.Join(host, "collection")
			parent := filepath.Join(root, "parent")
			writeSubbotFixture(t, parent, "main.bot", subbotTestParent)
			kit := filepath.Join(root, "kit")
			var wantDir, wantName string
			if tc.bundled {
				writeSubbotFixture(t, kit, "main.bot", subbotTestParent)
				writeSubbotFixture(t, kit, "manifest.yaml", "name: kitbot\n")
				wantDir, wantName = kit, "kitbot"
			}
			path := writeSubbotFixture(t, filepath.Join(kit, "sub"), tc.file, subbotTestChild)
			msg := &queue.RunMessage{RunID: "snapshot-parent", TenantID: "t1", OwnerID: "u1", BotID: "parent"}
			storetest.SeedParentRun(t, st, msg.RunID)
			ctx := boundLegacySubbotFixture(t, context.Background(), msg.RunID)
			run := r.subbotRunnerFor(msg, parent, t.TempDir(), iterlog.Nop(), root)
			_, err := run(ctx, runtime.SubbotRequest{
				Source: "../kit/sub/" + tc.file, Vars: map[string]any{"ticket": "snapshot"},
				ParentRunID: msg.RunID, NodeID: "child", ReattachKey: "child",
			})
			if err != nil {
				t.Fatal(err)
			}
			ids, err := st.ListChildRuns(ctx, msg.RunID)
			if err != nil || len(ids) != 1 {
				t.Fatalf("children=%v err=%v", ids, err)
			}
			child, err := st.LoadRun(ctx, ids[0])
			if err != nil {
				t.Fatal(err)
			}
			if child.FilePath != path || child.BundlePath != wantDir || child.BundleName != wantName {
				t.Fatalf("child %q got bundle %q (%q), want %q in %q (%q)", child.FilePath, child.BundlePath, child.BundleName, path, wantDir, wantName)
			}
		})
	}
}
