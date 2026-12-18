package runtime

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// node_finished's console line names the node's spend in the same format for
// a legacy float64 and for the json.Number lexeme an Exact run's decoded
// data keeps (ADR-181); an absent, zero or unreadable cost stays out.
func TestLogEvent_ReadsAnExactRunsDecodedCost(t *testing.T) {
	for _, tc := range []struct {
		name       string
		data       map[string]any
		wantTokens string
		wantCost   string
	}{
		{"legacy int tokens and float64 cost", map[string]any{"_tokens": 1200, "_cost_usd": 1.25}, ", 1200 tokens", ", $1.2500"},
		{"legacy zero cost is omitted", map[string]any{"_tokens": 1200, "_cost_usd": float64(0)}, ", 1200 tokens", ""},
		{"exact integer tokens and decimal cost", map[string]any{"_tokens": json.Number("1200"), "_cost_usd": json.Number("1.2500")}, ", 1200 tokens", ", $1.2500"},
		{"exact integral cost", map[string]any{"_cost_usd": json.Number("3")}, "", ", $3.0000"},
		{"exact zero cost is omitted", map[string]any{"_cost_usd": json.Number("0")}, "", ""},
		{"exact unreadable lexeme is omitted", map[string]any{"_cost_usd": json.Number("free")}, "", ""},
		{"exact overflowing lexeme is omitted", map[string]any{"_cost_usd": json.Number("1e309")}, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			e := &Engine{logger: iterlog.New(iterlog.LevelInfo, &buf)}
			e.logEvent(store.EventNodeFinished, "plan", "", tc.data)
			line := buf.String()
			if !strings.Contains(line, "Node finished: plan") {
				t.Fatalf("log = %q, want the node_finished line", line)
			}
			if tc.wantTokens != "" && !strings.Contains(line, tc.wantTokens) {
				t.Errorf("log = %q, want tokens %q", line, tc.wantTokens)
			}
			if tc.wantCost == "" {
				if strings.Contains(line, "$") {
					t.Errorf("log = %q, want no cost", line)
				}
			} else if !strings.Contains(line, tc.wantCost) {
				t.Errorf("log = %q, want cost %q", line, tc.wantCost)
			}
		})
	}
}
