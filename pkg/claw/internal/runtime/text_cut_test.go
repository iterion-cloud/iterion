package runtime

import (
	"context"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/iterion-cloud/iterion/pkg/claw/internal/api"
	"github.com/iterion-cloud/iterion/pkg/claw/internal/mcp"
)

// oneToolServer is an MCP server that lists one tool.
type oneToolServer struct{ description string }

func (s oneToolServer) Send(_ context.Context, req mcp.Request) (mcp.Response, error) {
	result := map[string]any{}
	if req.Method == "tools/list" {
		result["tools"] = []any{map[string]any{"name": "probe", "description": s.description}}
	}
	return mcp.Response{ID: req.ID, Result: result}, nil
}

func (oneToolServer) Notify(mcp.Notification) error { return nil }
func (oneToolServer) Close() error                  { return nil }

// What a person or a model reads of a longer text ends on a character, wherever
// the bound falls.
func TestACutTextEndsOnACharacter(t *testing.T) {
	for shift := range utf8.UTFMax {
		text := strings.Repeat("a", shift) + strings.Repeat("é€😀", 500)
		servers := mcp.NewRegistry()
		if err := servers.AddServer(t.Context(), "s", oneToolServer{text}); err != nil {
			t.Fatal(err)
		}
		messages := []api.Message{{Role: "user", Content: []api.ContentBlock{
			{Type: "text", Text: text}, {Type: "tool_result", Content: []api.ContentBlock{{Type: "text", Text: text}}},
		}}}
		adapter := &LoopAdapter{loop: &ConversationLoop{Session: &Session{Messages: messages}}}
		history, err := adapter.ShowHistory(1)
		if err != nil || len(history) != 1 {
			t.Fatalf("ShowHistory = %v (%v)", history, err)
		}
		transcript := buildTranscript(messages)
		if !strings.Contains(transcript, "... [truncated]\n") || !strings.Contains(transcript, "... (truncated)]\n") {
			t.Fatalf("scenario broken: the transcript is not cut:\n%s", transcript)
		}
		for name, got := range map[string]string{
			"prompt": truncate(text, 100), "tool input": summarizeToolInput(map[string]any{"command": text}),
			"compaction transcript": transcript, "history": history[0],
			"MCP tool description": (&ConversationLoop{MCPRegistry: servers}).MCPList(),
		} {
			if !utf8.ValidString(got) {
				t.Errorf("shift %d: the %s is cut inside a character", shift, name)
			}
		}
	}
}

// So does the transcript a parent keeps of a sub-agent.
func TestASubagentsTranscriptEndsOnACharacter(t *testing.T) {
	for shift := range utf8.UTFMax {
		loop := newWorkflowLoop(strings.Repeat("a", shift) + strings.Repeat("😀", subagentOutputCap/utf8.UTFMax+1))
		runWorkflow(t, loop, map[string]any{"script": "await agent('go')"})
		tasks := loop.TaskRegistry.List(nil)
		if len(tasks) != 1 || !strings.HasSuffix(tasks[0].Output, "😀\n… [output truncated]") {
			t.Fatalf("shift %d: %d sub-agents, the transcript ends on %q", shift, len(tasks), tasks[0].Output[max(0, len(tasks[0].Output)-40):])
		}
	}
}
