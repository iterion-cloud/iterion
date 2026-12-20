package bots

import (
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/iterion-cloud/iterion/internal/catalogtest"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
)

type catalogWorkflowFixture struct {
	mu sync.Mutex
	wf *ir.Workflow
}

var catalogWorkflowFixtures sync.Map // checked-in bot path -> *catalogWorkflowFixture

// readOnlyCatalogWorkflow compiles a shipped bot (including its imports) once
// per test process. Only inspect the result. Tests that change the inputs,
// compiler settings or IR must call catalogtest.CompileBotFile themselves.
func readOnlyCatalogWorkflow(t *testing.T, rel string) *ir.Workflow {
	t.Helper()
	if !filepath.IsLocal(rel) {
		return catalogtest.CompileBotFile(t, rel)
	}
	entry, _ := catalogWorkflowFixtures.LoadOrStore(rel, &catalogWorkflowFixture{})
	fixture := entry.(*catalogWorkflowFixture)
	// Publish only a complete workflow. CompileBotFile can call t.Fatal, which
	// would leave a sync.Once marked done without a result for the next test.
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	if fixture.wf == nil {
		fixture.wf = catalogtest.CompileBotFile(t, rel)
	}
	return fixture.wf
}

// Only the strings leave this helper. Each case renders and runs its own body.
func toolBody(t *testing.T, rel, node string) (command, script string) {
	t.Helper()
	raw, ok := readOnlyCatalogWorkflow(t, rel).Nodes[node]
	if !ok {
		t.Fatalf("%s: no %s node", rel, node)
	}
	tn, ok := raw.(*ir.ToolNode)
	if !ok {
		t.Fatalf("%s: %s is %T, want *ir.ToolNode", rel, node, raw)
	}
	return tn.Command, tn.Script
}

func toolCommand(t *testing.T, rel, node string) string {
	t.Helper()
	command, _ := toolBody(t, rel, node)
	return command
}

func toolScript(t *testing.T, rel, node string) string {
	t.Helper()
	_, script := toolBody(t, rel, node)
	if strings.TrimSpace(script) == "" {
		t.Fatalf("%s: %s has no script body", rel, node)
	}
	return script
}
