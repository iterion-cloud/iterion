package delegate

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/dispatcher/native/boardops"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
)

// TestNoStdioServerForABoardOfTheHost gives an unsandboxed node of a CLI
// backend no board server when the run's board is the host's: the stdio one
// opens a file store, which is another board. The node's log says so.
func TestNoStdioServerForABoardOfTheHost(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "iterion")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ITERION_BIN", bin)
	for _, host := range []bool{false, true} {
		task := Task{NodeID: "n", AllowedTools: []string{"Read"}, Capabilities: []string{boardops.CapBoardRead}, StoreDir: "/store", HostBoard: host}
		var claudeLog, piLog bytes.Buffer
		var extras []string
		claude := len((&ClaudeCodeBackend{Logger: iterlog.New(iterlog.LevelWarn, &claudeLog)}).wireBoardMCP(task, nil, &extras))
		pi := len(piMCPServers(task, iterlog.New(iterlog.LevelWarn, &piLog)))
		want := 1
		if host {
			want = 0
		}
		if claude != want || pi != want || (len(extras) > 0) == host {
			t.Errorf("host board %v: claude_code gets %d servers and the tools %v, pi %d servers, want %d", host, claude, extras, pi, want)
		}
		for backend, log := range map[string]string{"claude_code": claudeLog.String(), "pi": piLog.String()} {
			if strings.Contains(log, "the run's board is the host's") != host {
				t.Errorf("host board %v: %s says %q", host, backend, log)
			}
		}
	}

	// A sandboxed node reaches the host's board over HTTP.
	task := Task{NodeID: "n", Capabilities: []string{boardops.CapBoardRead}, HostBoard: true, BoardHTTPEndpoint: "http://host/board", BoardRunToken: "token"}
	if got := piMCPServers(task, nil); len(got) != 1 || got[0].Transport != "http" {
		t.Errorf("pi over HTTP: %+v", got)
	}
}
