package model

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/iterion-cloud/iterion/pkg/backend/secretguard"
	"github.com/iterion-cloud/iterion/pkg/backend/tool"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
	connexec "github.com/iterion-cloud/iterion/pkg/connector/exec"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/valuecodec"
)

// Text that is not UTF-8 (ADR-181): a program prints what bytes it likes. An
// Exact run's outputs hold the text a legacy record reads back, each byte that
// is no UTF-8 U+FFFD, and no node fails for one. A legacy run's live output
// keeps its bytes.

func TestAnExactRunReadsAToolNodesBytesAsText(t *testing.T) {
	t.Parallel()
	registry := tool.NewRegistry()
	if err := registry.RegisterBuiltin("probe_bytes", "prints bytes", json.RawMessage(`{"type":"object"}`), func(context.Context, json.RawMessage) (string, error) {
		return "caf\xe9\n", nil
	}); err != nil {
		t.Fatal(err)
	}
	exec := newTestClawExecutor(NewRegistry(), &ir.Workflow{Prompts: map[string]*ir.Prompt{}, Schemas: map[string]*ir.Schema{}}, WithToolRegistry(registry))
	printing := func(answer string) *ir.ToolNode {
		node, _ := exactFixtureToolNode(t, "emit", answer)
		return node
	}
	// Its recipe fails after it printed JSON the exact reading refuses: the
	// ladder keeps what it printed, as text, once the postcondition holds.
	verified, ran := exactFixtureToolNode(t, "verified", "{\"n\":1,\"n\":2,\"s\":\"\xe9\"}")
	verified.Command += "; exit 3"
	verified.Postcondition = "test -f '" + ran + "' && printf '{\"ok\":true}'"

	for _, c := range []struct {
		name          string
		node          *ir.ToolNode
		exact, legacy map[string]any
	}{
		{"text", printing("caf\xe9 \xff\xff"),
			map[string]any{"result": "caf\ufffd \ufffd\ufffd"}, map[string]any{"result": "caf\xe9 \xff\xff"}},
		{"an object", printing("{\"name\":\"caf\xe9\",\"n\":1.10}"),
			map[string]any{"name": "caf\ufffd", "n": json.Number("1.10")}, map[string]any{"name": "caf\ufffd", "n": 1.1}},
		{"an object whose names read the same", printing("{\"k\xe9\":1,\"k\xe8\":2}"),
			map[string]any{"k\ufffd": json.Number("2")}, map[string]any{"k\ufffd": float64(2)}},
		{"a registry tool", &ir.ToolNode{BaseNode: ir.BaseNode{ID: "reg"}, Command: "probe_bytes"},
			map[string]any{"result": "caf\ufffd\n"}, map[string]any{"result": "caf\xe9\n"}},
		{"a failed recipe whose goal holds", verified,
			map[string]any{"result": "{\"n\":1,\"n\":2,\"s\":\"\ufffd\"}", "ok": true}, map[string]any{"n": float64(2), "s": "\ufffd", "ok": true}},
	} {
		t.Run(c.name, func(t *testing.T) {
			for format, want := range map[store.ValueFormat]map[string]any{store.ExactValueFormat: c.exact, store.LegacyValueFormat: c.legacy} {
				_ = os.Remove(ran)
				out, err := exec.Execute(exactRunContext(t, "run-text", format), c.node, map[string]any{})
				if err != nil {
					t.Fatalf("format %d: %v", format, err)
				}
				delete(out, "_verified_action")
				if !reflect.DeepEqual(out, want) {
					t.Errorf("format %d: output = %q, want %q", format, out, want)
				}
			}
		})
	}
}

// A secret that is not UTF-8 stays out of the events of an Exact run, whose
// output holds the text of it.
func TestAnExactRunsOutputHidesASecretThatIsNotUTF8(t *testing.T) {
	t.Parallel()
	const secret = "tok-\xff\xfe-9f8e7d6c5b4a"
	guard := secretguard.New([]secretguard.Secret{{Name: "raw", Value: secret}}, secretguard.DefaultConfig())
	exec := newTestClawExecutor(NewRegistry(), &ir.Workflow{Prompts: map[string]*ir.Prompt{}, Schemas: map[string]*ir.Schema{}}, WithSecretGuard(guard))
	node, _ := exactFixtureToolNode(t, "emit", "using "+secret)
	for _, format := range []store.ValueFormat{store.ExactValueFormat, store.LegacyValueFormat} {
		out, err := exec.Execute(exactRunContext(t, "run-secret", format), node, map[string]any{})
		if err != nil {
			t.Fatal(err)
		}
		if got := exec.ScrubOutput(out)["result"]; got != "using "+secretguard.PlaceholderForName("raw") {
			t.Errorf("format %d: the event carries %q", format, got)
		}
	}
}

// What a connector answers and what a model answers is decoded JSON, or XML,
// whose readers leave no byte that is not text: an Exact run's node takes it
// as it is.
func TestAnExactRunsDecodedAnswersAreText(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("{\"name\":\"caf\xe9\",\"k\xe9\":\"\xff\"}"))
	}))
	t.Cleanup(srv.Close)
	reg := NewRegistry()
	reg.Register("test", func(string) (api.APIClient, error) {
		return &scriptedClient{scripts: [][]api.StreamEvent{toolUseEvents("tu_1", "structured_output", `{"answer":"caf\u00e9"}`, 1, 1)}}, nil
	})
	schemas := map[string]*ir.Schema{"answer": {Name: "answer", Fields: []*ir.SchemaField{{Name: "answer", Type: ir.FieldTypeString}}}}
	exec := newTestClawExecutor(reg, &ir.Workflow{Prompts: map[string]*ir.Prompt{}, Schemas: schemas},
		WithConnectors(&exactActionResolver{pkg: exactActionPackage(srv.URL), base: srv.URL}, connexec.MarkGuarded(srv.Client())))
	for _, node := range []ir.Node{
		&ir.ToolNode{BaseNode: ir.BaseNode{ID: "get"}, Action: "probe.item.get", Connection: "main"},
		&ir.JudgeNode{BaseNode: ir.BaseNode{ID: "judge"}, LLMFields: ir.LLMFields{Model: "test/test-model"}, SchemaFields: ir.SchemaFields{OutputSchema: "answer"}},
	} {
		out, err := exec.Execute(exactRunContext(t, "run-answers", store.ExactValueFormat), node, map[string]any{"q": "go"})
		if err != nil {
			t.Fatalf("%s: %v", node.NodeID(), err)
		}
		if _, err := valuecodec.EncodeValue(t.Context(), out); err != nil {
			t.Errorf("%s: an Exact record refuses the output %q: %v", node.NodeID(), out, err)
		}
	}
}

type previewSink struct{ body []byte }

func (s *previewSink) WriteToolBlob(_ context.Context, _, _, _ string, body []byte) (int64, error) {
	s.body = body
	return int64(len(body)), nil
}

// The preview of a long tool body ends on a character, wherever the threshold
// falls, and the sidecar holds the whole body.
func TestAToolBodysPreviewEndsOnACharacter(t *testing.T) {
	t.Parallel()
	for shift := range utf8.UTFMax {
		body := strings.Repeat("a", toolInlineThreshold-shift) + "é€😀" + strings.Repeat("b", 100)
		sink, data := &previewSink{}, map[string]any{}
		persistToolPayload(t.Context(), nil, sink, "run", "toolu_1", "output", []byte(body), data)
		preview, _ := data["output_preview"].(string)
		if !utf8.ValidString(preview) || !strings.HasPrefix(body, preview) || len(preview) > toolInlineThreshold || len(preview) <= toolInlineThreshold-utf8.UTFMax {
			t.Errorf("shift %d: the preview ends on %q after %d bytes, want whole characters up to %d bytes", shift, preview[max(0, len(preview)-6):], len(preview), toolInlineThreshold)
		}
		if string(sink.body) != body || data["output_size"] != int64(len(body)) {
			t.Errorf("shift %d: the sidecar holds %d bytes and the event says %v, want %d", shift, len(sink.body), data["output_size"], len(body))
		}
	}
}
