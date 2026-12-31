package dispatcher

import (
	"path/filepath"
	"testing"

	"github.com/iterion-cloud/iterion/internal/subbottest"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/runtime"
	"github.com/iterion-cloud/iterion/pkg/runview"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// TestSubbotChildKeepsTheLegacyRecord witnesses
// subbottest.ChildKeepsTheLegacyRecord (ADR-181 D3, Exact P7a) on the child
// the dispatcher births through its heartbeat store
// (subbotRunnerForDispatch), against this launcher's own
// subbotLegacyChildGolden.
func TestSubbotChildKeepsTheLegacyRecord(t *testing.T) {
	subbottest.ChildKeepsTheLegacyRecord(t, heartbeatSubbotLauncher, subbotLegacyChildGolden)
}

// heartbeatSubbotLauncher is the dispatcher's sub-bot runner over its
// heartbeat store (heartbeatParentAdapter).
var heartbeatSubbotLauncher = subbottest.Launcher{Adapter: heartbeatParentAdapter, LineageRefused: runview.ErrSubbotLineageRefused}

// heartbeatParentAdapter is reviewParentAdapter with the dispatcher's
// heartbeat decorator around the store its subbot runner births through, as
// the engine runner wires it (newHeartbeatStore): the child is born through
// the port of the store the heartbeat decorates.
func heartbeatParentAdapter(t *testing.T) (store.RunStore, runtime.SubbotRunner, string) {
	t.Helper()
	st, _, dir := reviewParentAdapter(t)
	run := subbotRunnerForDispatch(filepath.Join(dir, "parent.bot"), st.Root(), dir, newHeartbeatStore(st, func(string) {}), nil, nil, iterlog.Nop())
	return st, run, dir
}
