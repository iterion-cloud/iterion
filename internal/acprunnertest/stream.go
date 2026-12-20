package acprunnertest

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/internal/envtrust"
)

const (
	ClaudeModel = "claude-sonnet-4-6"
	CodexModel  = "gpt-5.4"
)

// Binaries selects an explicitly configured qualification pair. A machine
// with no pair skips its tests. A partial selection is a setup error.
func Binaries(t *testing.T, adapter, cli string) (string, string, string) {
	t.Helper()
	if adapter == "" && cli == "" {
		t.Skip("set the adapter and CLI paths for the pinned qualification pair")
	}
	if !filepath.IsAbs(adapter) || !filepath.IsAbs(cli) {
		t.Fatal("adapter and CLI paths must both be absolute")
	}
	if info, err := os.Stat(adapter); err != nil || !info.Mode().IsRegular() {
		t.Fatal("adapter must be a regular file")
	}
	resolvedCLI, err := envtrust.LookPath(cli)
	if err != nil {
		t.Fatal("CLI must be executable")
	}
	node, err := envtrust.LookPath("node")
	if err != nil {
		t.Fatal(err)
	}
	return node, adapter, resolvedCLI
}

// CodexReply uses distinct item IDs for each stream. A duplicate assistant
// ID is a patch that cannot be attributed to the next prompt.
func CodexReply(w http.ResponseWriter, n int, text string) {
	w.Header().Set("Content-Type", "text/event-stream")
	quoted, _ := json.Marshal(text)
	events := []string{
		`{"type":"response.created","response":{"id":"resp_#","status":"in_progress"}}`,
		`{"type":"response.output_item.added","output_index":0,"item":{"id":"msg_#","type":"message","role":"assistant","content":[],"phase":"final_answer"}}`,
		`{"type":"response.output_text.delta","item_id":"msg_#","output_index":0,"content_index":0,"delta":$}`,
		`{"type":"response.output_item.done","output_index":0,"item":{"id":"msg_#","type":"message","role":"assistant","phase":"final_answer","content":[{"type":"output_text","text":$}]}}`,
		`{"type":"response.completed","response":{"id":"resp_#","status":"completed","usage":{"input_tokens":11,"output_tokens":5,"total_tokens":16,"input_tokens_details":{"cached_tokens":2},"output_tokens_details":{"reasoning_tokens":1}}}}`,
	}
	expand := strings.NewReplacer("#", fmt.Sprint(n), "$", string(quoted))
	for _, e := range events {
		_, _ = fmt.Fprintf(w, "data: %s\n\n", expand.Replace(e))
	}
}

// ScriptedDecision writes a Messages API stream for a single Claude turn.
func ScriptedDecision(w http.ResponseWriter, text string) {
	w.Header().Set("Content-Type", "text/event-stream")
	quoted, _ := json.Marshal(text)
	for _, event := range []string{
		`{"type":"message_start","message":{"id":"msg_fixture","type":"message","role":"assistant","model":"` + ClaudeModel + `","content":[],"stop_reason":null,"usage":{"input_tokens":10,"output_tokens":0}}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		fmt.Sprintf(`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":%s}}`, quoted),
		`{"type":"content_block_stop","index":0}`,
		`{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":3}}`,
		`{"type":"message_stop"}`,
	} {
		var e struct{ Type string }
		_ = json.Unmarshal([]byte(event), &e)
		_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", e.Type, event)
	}
}
