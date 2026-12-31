package cli

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/store"
)

// nodeFinished builds a node_finished event carrying the given output map.
func nodeFinished(seq int64, nodeID string, output map[string]any) *store.Event {
	return &store.Event{
		Seq:       seq,
		Timestamp: time.Unix(1_700_000_000+seq, 0).UTC(),
		Type:      store.EventNodeFinished,
		NodeID:    nodeID,
		Data:      map[string]any{"output": output},
	}
}

// testStore returns an empty file-backed store rooted at a temp dir (so
// buildReport's collectArtifacts finds no artifacts and returns cleanly).
func testStore(t *testing.T) store.RunStore {
	t.Helper()
	s, err := store.New(t.TempDir())
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	return s
}

// TestReportSurfacesVerifyCommand asserts the verify authoring node's summary
// (its {prepared, summary} contract) is lifted onto a `verify:` header line.
func TestReportSurfacesVerifyCommand(t *testing.T) {
	r := &store.Run{ID: "run-abc", WorkflowName: "feature-dev", CreatedAt: time.Unix(1_700_000_000, 0).UTC()}
	events := []*store.Event{
		nodeFinished(1, "verify_build", map[string]any{
			"prepared": true,
			"summary":  "devbox run -- go build ./...\nexcluded pre-existing failure in pkg/legacy",
		}),
	}

	rpt := buildReport(t.Context(), r, events, testStore(t))
	if rpt.VerifyCommand != "devbox run -- go build ./..." {
		t.Fatalf("VerifyCommand = %q, want the first line of the summary", rpt.VerifyCommand)
	}

	md := renderMarkdown(rpt)
	// The verify line must sit near the top — before the Summary table.
	verifyLine := "verify: devbox run -- go build ./..."
	if !strings.Contains(md, verifyLine) {
		t.Fatalf("rendered report missing %q:\n%s", verifyLine, md)
	}
	if idx, sumIdx := strings.Index(md, verifyLine), strings.Index(md, "## Summary"); idx == -1 || idx > sumIdx {
		t.Fatalf("verify line should appear before the Summary section (verify=%d summary=%d)", idx, sumIdx)
	}
}

// TestReportNoVerifyCommand asserts a run without a verify authoring node
// renders no `verify:` line (the feature is additive, never noisy).
func TestReportNoVerifyCommand(t *testing.T) {
	r := &store.Run{ID: "run-xyz", WorkflowName: "plain", CreatedAt: time.Unix(1_700_000_000, 0).UTC()}
	events := []*store.Event{
		// A node_finished without the {prepared} contract must not trigger it.
		nodeFinished(1, "campaign", map[string]any{"summary": "shipped a slice"}),
	}

	rpt := buildReport(t.Context(), r, events, testStore(t))
	if rpt.VerifyCommand != "" {
		t.Fatalf("VerifyCommand = %q, want empty for a run with no verify node", rpt.VerifyCommand)
	}
	if md := renderMarkdown(rpt); strings.Contains(md, "\nverify:") {
		t.Fatalf("rendered report should have no verify line:\n%s", md)
	}
}

// TestReportRendersSandboxSkipped: a run that executed WITHOUT the
// isolation its workflow asked for must say so in the chronological
// report, both when `auto` degraded and when an explicit container was
// refused. The default renderer prints `sandbox_skipped [<node id>]`,
// and this event is run-scoped — so the reason, which is the whole
// content, was dropped on the one surface an operator reads after a
// run (#1425).
//
// Mutation: remove the EventSandboxSkipped case from summarize() → the
// default arm renders "sandbox_skipped []" → red on both sub-cases.
func TestReportRendersSandboxSkipped(t *testing.T) {
	for _, c := range []struct {
		name string
		data map[string]any
		want string
	}{
		{
			name: "auto degraded",
			data: map[string]any{
				"mode":   "auto",
				"source": "workflow sandbox: block",
				"reason": "sandbox: auto degraded to unsandboxed: no container-runtime driver available",
			},
			want: "NOT isolated",
		},
		{
			name: "inline refused",
			data: map[string]any{
				"mode":       "inline",
				"refused":    true,
				"error_code": string(store.FailureSandboxDriverUnavailable),
				"reason":     "no container-runtime driver available",
			},
			want: "Sandbox refused [SANDBOX_DRIVER_UNAVAILABLE]",
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			rb := &reportBuilder{}
			var step reportStep
			if !rb.summarize(&store.Event{Type: store.EventSandboxSkipped, Data: c.data}, &step) {
				t.Fatal("the step must be appended: a run that lost its isolation is not a detail to skip")
			}
			if !strings.Contains(step.Summary, c.want) {
				t.Fatalf("summary = %q, want it to contain %q", step.Summary, c.want)
			}
			if reason, _ := c.data["reason"].(string); !strings.Contains(step.Summary, reason) {
				t.Fatalf("summary = %q dropped the reason %q — the event's whole content", step.Summary, reason)
			}
		})
	}
}

// extractInt reads a count the way the legacy float64 decode reads it, also
// when an Exact run's decoded event keeps the count as a json.Number lexeme
// (ADR-181): a fractional or exponent lexeme truncates toward zero. A legacy
// Mongo BSON decode yields int64 for wire integers; that form reads too.
func TestExtractInt_ReadsLegacyAndExactNumbers(t *testing.T) {
	for _, tc := range []struct {
		name  string
		value any
		want  int
	}{
		{"legacy int", 1200, 1200},
		{"legacy int64 from Mongo BSON decode", int64(1200), 1200},
		{"legacy negative int64 from Mongo BSON decode", int64(-7), -7},
		{"legacy float64 integer", float64(1200), 1200},
		{"legacy float64 fractional truncates", float64(1200.9), 1200},
		{"legacy float64 negative truncates", float64(-1200.9), -1200},
		{"exact integer lexeme", json.Number("1200"), 1200},
		{"exact fractional lexeme truncates", json.Number("1200.9"), 1200},
		{"exact exponent lexeme", json.Number("1e3"), 1000},
		{"exact negative fractional lexeme", json.Number("-1200.9"), -1200},
		{"exact unreadable lexeme", json.Number("many"), 0},
		{"string is not a number", "1200", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := extractTokens(map[string]any{"_tokens": tc.value}); got != tc.want {
				t.Errorf("extractTokens = %d, want %d", got, tc.want)
			}
			if got := extractInt(map[string]any{"input_tokens": tc.value}, "input_tokens"); got != tc.want {
				t.Errorf("extractInt(input_tokens) = %d, want %d", got, tc.want)
			}
		})
	}
}

// extractCost reads a cost the way the legacy float64 decode reads it, also
// when an Exact run's decoded event keeps it as a json.Number lexeme
// (ADR-181); a lexeme float64 cannot represent reads as 0, as a legacy
// decode refuses an overflowing number.
func TestExtractCost_ReadsLegacyAndExactNumbers(t *testing.T) {
	for _, tc := range []struct {
		name  string
		value any
		want  float64
	}{
		{"legacy float64", float64(1.25), 1.25},
		{"exact decimal lexeme", json.Number("1.25"), 1.25},
		{"exact exponent lexeme", json.Number("5e-2"), 0.05},
		{"exact integer lexeme", json.Number("3"), 3},
		{"exact overflowing lexeme is refused", json.Number("1e400"), 0},
		{"exact near-overflow lexeme is refused", json.Number("1e309"), 0},
		{"exact negative overflow lexeme is refused", json.Number("-1e400"), 0},
		{"exact unreadable lexeme is refused", json.Number("many"), 0},
		{"string is not a number", "1.25", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := extractCost(map[string]any{"_cost_usd": tc.value}); got != tc.want {
				t.Errorf("extractCost = %v, want %v", got, tc.want)
			}
		})
	}
}

// An Exact run's decoded cost may be a json.Number lexeme float64 cannot
// represent (e.g. 1e400): the report refuses it as 0 rather than letting +Inf
// reach the rendered total and break JSON encoding.
func TestBuildReport_ExactOverflowCostKeepsJSONEncodable(t *testing.T) {
	ctx := context.Background()
	s, err := store.New(t.TempDir())
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	run, err := s.CreateRunWithValueFormat(ctx, store.RunCreateSpec{
		ID: "run-exact-overflow-cost", WorkflowName: "wf", Format: store.ExactValueFormat,
	})
	if err != nil {
		t.Fatalf("CreateRunWithValueFormat: %v", err)
	}
	bound, err := store.BindRunValueFormat(ctx, run)
	if err != nil {
		t.Fatalf("BindRunValueFormat: %v", err)
	}
	if _, err := s.AppendEvent(bound, run.ID, store.Event{
		Type: store.EventNodeFinished, NodeID: "tool",
		Data: map[string]any{
			"output":    map[string]any{"_cost_usd": json.Number("1e400")},
			"_tokens":   json.Number("1200"),
			"_cost_usd": json.Number("1e400"),
		},
	}); err != nil {
		t.Fatalf("AppendEvent: %v", err)
	}
	events, err := s.LoadEvents(bound, run.ID)
	if err != nil {
		t.Fatalf("LoadEvents: %v", err)
	}
	rpt := buildReport(t.Context(), run, events, s)
	if _, err := json.Marshal(rpt); err != nil {
		t.Fatalf("json.Marshal(report) = %v, want the report encodable", err)
	}
	if rpt.Metrics.TotalCostUSD != 0 {
		t.Errorf("TotalCostUSD = %v, want 0 for an overflowing lexeme", rpt.Metrics.TotalCostUSD)
	}
	if rpt.Metrics.TotalTokens != 1200 {
		t.Errorf("TotalTokens = %d, want 1200", rpt.Metrics.TotalTokens)
	}
	if md := renderMarkdown(rpt); strings.Contains(md, "+Inf") || strings.Contains(md, "NaN") {
		t.Errorf("markdown report leaks a non-finite cost:\n%s", md)
	}
}
