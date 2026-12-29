//go:build clilive

package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	gomcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/iterion-cloud/iterion/internal/acptest"
	"github.com/iterion-cloud/iterion/pkg/backend/acp"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
	"github.com/iterion-cloud/iterion/pkg/dsl/ast"
	"github.com/iterion-cloud/iterion/pkg/dsl/parser/parsertest"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/queue"
	"github.com/iterion-cloud/iterion/pkg/sandbox/kubernetes"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// TestACPMCPKindServer is the stdio MCP server the witness below installs. Its
// one tool names the machine that runs it, and each start and call leaves a
// line in the marks file.
func TestACPMCPKindServer(t *testing.T) {
	marks := os.Getenv("ITERION_ACP_MCP_KIND_MARKS")
	if marks == "" {
		t.Skip("serves the disposable kind fixture")
	}
	mark := func(line string) {
		f, err := os.OpenFile(marks, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			t.Error(err)
			return
		}
		defer func() { _ = f.Close() }()
		if _, err := f.WriteString(line + "\n"); err != nil {
			t.Error(err)
		}
	}
	mark("start")
	server := gomcp.NewServer(&gomcp.Implementation{Name: "fixture", Version: "v0.0.1"}, nil)
	gomcp.AddTool(server, &gomcp.Tool{
		Name: "lookup", Description: "Lookup", InputSchema: map[string]any{"type": "object"},
	}, func(context.Context, *gomcp.CallToolRequest, any) (*gomcp.CallToolResult, any, error) {
		mark("call")
		host, err := os.Hostname()
		if err != nil {
			return nil, nil, err
		}
		return &gomcp.CallToolResult{Content: []gomcp.Content{&gomcp.TextContent{Text: "served by " + host}}}, nil, nil
	})
	if err := server.Run(t.Context(), &gomcp.StdioTransport{}); err != nil {
		t.Log(err)
	}
}

// installACPMCPKindServer writes an executable that answers `mcp` as
// TestACPMCPKindServer and succeeds on anything else, and returns its marks.
func installACPMCPKindServer(t *testing.T, path string) (marks func() []string) {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(t.TempDir(), "marks")
	script := fmt.Sprintf("#!/bin/sh\n[ \"$1\" = mcp ] || exit 0\nITERION_ACP_MCP_KIND_MARKS='%s' exec '%s' -test.run='^TestACPMCPKindServer$'\n", log, self)
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return func() []string {
		raw, err := os.ReadFile(log)
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		return strings.Fields(string(raw))
	}
}

// TestACPMCPInheritanceKubernetes runs one sandboxed claw node, served by a
// simulated ACP peer, through the cloud runner's executeRun in a launcher pod
// (scripts/test-acp-mcp-kind.sh). The run neither comes from the queue nor
// clones a repository.
//
// As on a runner pod, no plugin is installed and the environment enables a
// builtin one, repo-falcon, whose MCP server is a process beside the launcher.
// The shipped runner image has no falcon binary: a fixture stands in for it.
// The checkout's .mcp.json names a command of its own. A node that inherits is offered falcon's tool, which runs
// on the launcher. A node that opts out is not, and falcon never starts for
// it: it ends on its own answer, and a decision that names the tool anyway ends
// the run instead. The launcher never starts the checkout's command: its author
// is not the operator, and the launcher is outside the sandbox.
func TestACPMCPInheritanceKubernetes(t *testing.T) {
	image := os.Getenv("ITERION_ACP_MCP_KIND_IMAGE")
	if image == "" {
		t.Skip("requires the disposable kind fixture")
	}
	if _, namespace, err := kubernetes.Detect(); err != nil || namespace != "mcp-witness" {
		t.Fatalf("requires a launcher pod in the mcp-witness namespace: %q %v", namespace, err)
	}
	for _, tc := range []struct {
		name           string
		inherit, calls bool
	}{
		{"inherited", true, true},
		{"opted-out", false, false},
		{"opted-out, tool named anyway", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) { testPlacedMCP(t, image, tc.inherit, tc.calls) })
	}
}

func testPlacedMCP(t *testing.T, image string, inherit, calls bool) {
	const tenant, runID, tool = "team-mcp", "run-mcp", "mcp_falcon_lookup"
	optOut := ""
	if !inherit {
		optOut = "  mcp:\n    inherit: false\n"
	}
	parsed := parsertest.Parse("main.bot", fmt.Sprintf(`agent work:
  backend: claw
  model: "acp/test-model"
  user: "Look it up."
%s  tools: [bash]
  tool_max_steps: 4
workflow wf:
  entry: work
  worktree: none
  sandbox:
    image: %q
    user: "%d:%d"
    host_state: none
    network:
      mode: open
  budget:
    max_tokens: 100000
  work -> done
`, optOut, image, os.Getuid(), os.Getgid()))
	if parsed.ErrorCount > 0 {
		t.Fatalf("invalid fixture: %v", parsed.Diagnostics)
	}
	body, err := ast.MarshalFile(parsed.File)
	if err != nil {
		t.Fatal(err)
	}
	launcher, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", t.TempDir())
	bin := t.TempDir()
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	falcon := installACPMCPKindServer(t, filepath.Join(bin, "falcon"))
	command := filepath.Join(t.TempDir(), "server")
	checkout := installACPMCPKindServer(t, command)
	workspace := t.TempDir()
	if err := os.WriteFile(filepath.Join(workspace, ".mcp.json"), fmt.Appendf(nil, `{"mcpServers":{"checkout":{"command":%q,"args":["mcp"]}}}`, command), 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(store.WithLeaseIdentity(store.WithIdentity(t.Context(), tenant, "owner"), tenant, ""), 3*time.Minute)
	defer cancel()

	// The run's pod answers with its own name, then with how many falcon
	// binaries it has.
	placed := regexp.MustCompile(`(?m)^(\S+) 0$`)
	var requests atomic.Int32
	client := acptest.Provider(t, func(req api.CreateMessageRequest) string {
		offered := map[string]bool{}
		for _, def := range req.Tools {
			offered[def.Name] = true
		}
		if !offered["bash"] || offered[tool] != inherit || offered["mcp_checkout_lookup"] {
			t.Errorf("tools offered: %v", offered)
		}
		call := func(name string, arguments map[string]string) string {
			raw, err := json.Marshal(map[string]any{"calls": []any{map[string]any{"name": name, "arguments": arguments}}})
			if err != nil {
				t.Error(err)
			}
			return string(raw)
		}
		result := lastToolResult(req.Messages)
		switch requests.Add(1) {
		case 1:
			return call("bash", map[string]string{"command": `echo "$(hostname) $(command -v falcon | wc -l)"`})
		case 2:
			if at := placed.FindStringSubmatch(result); at == nil || at[1] == launcher {
				t.Errorf("the node's commands must run in its own pod, without falcon: %q", result)
			}
			if !calls {
				return `{"text":"verified"}`
			}
			return call(tool, map[string]string{})
		case 3:
			if !inherit || !strings.Contains(result, "served by "+launcher) {
				t.Errorf("unexpected third request, after %q", result)
			}
			return `{"text":"verified"}`
		}
		t.Error("unexpected request")
		return `{"text":"unexpected"}`
	})
	client.RelayMaxCalls = 4
	runner := &Runner{cfg: Config{Store: st, WorkDir: workspace, Logger: iterlog.Nop(),
		ACPProvidersFor: func(string, string) ([]acp.TurnProvider, error) { return []acp.TurnProvider{*client}, nil }}}
	preparedRunnerFixture(t, ctx, runner, runID)
	runErr := runner.executeRun(ctx, &queue.RunMessage{RunID: runID, TenantID: tenant, OwnerID: "owner", WorkflowName: "wf", IRCompiled: body}, nil, nil)

	run, err := st.LoadRun(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	events, err := st.LoadEvents(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	started, degraded := 0, []string{}
	for _, e := range events {
		switch e.Type {
		case store.EventSandboxStarted:
			started++
		case store.EventMCPServerDegraded:
			degraded = append(degraded, fmt.Sprintf("%v refused=%v", e.Data["server"], e.Data["refused"]))
		}
	}
	t.Logf("run %s (%v), %d requests, falcon %v, checkout %v, degraded %v", run.Status, runErr, requests.Load(), falcon(), checkout(), degraded)
	if started == 0 {
		t.Error("the node ran outside a container")
	}
	if len(checkout()) != 0 {
		t.Error("the launcher started the checkout's command")
	}
	marks, refusals, wantRequests := []string{}, []string{}, int32(2)
	if inherit {
		marks, refusals, wantRequests = []string{"start", "call"}, []string{"checkout refused=true"}, 3
	}
	if !slices.Equal(falcon(), marks) {
		t.Errorf("falcon %v, want %v", falcon(), marks)
	}
	if !slices.Equal(degraded, refusals) {
		t.Errorf("servers recorded as refused: %v, want %v", degraded, refusals)
	}
	refused := calls && !inherit
	if requests.Load() != wantRequests || (runErr != nil) != refused || (run.Status == store.RunStatusFinished) == refused {
		t.Error("the node must end on its own answer, unless it names a tool it was not offered")
	}
	if refused && (runErr == nil || !strings.Contains(runErr.Error(), string(store.FailureAmbiguousEffect))) {
		t.Errorf("a refused decision must leave its effect undecided: %v", runErr)
	}
}

// lastToolResult is the text of the results the last message carries.
func lastToolResult(messages []api.Message) string {
	if len(messages) == 0 {
		return ""
	}
	var out []string
	for _, block := range messages[len(messages)-1].Content {
		if block.Type == "tool_result" {
			for _, part := range block.Content {
				out = append(out, part.Text)
			}
		}
	}
	return strings.Join(out, "\n")
}
