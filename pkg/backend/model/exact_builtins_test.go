package model

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/backend/tool"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// A claw built-in that forwards its arguments — structured_output echoes its
// payload, remote_trigger posts its json body — reads them under the run's
// value contract: a tool node naming it in an Exact run hands every number to
// its output or to the remote as written. A legacy run reads as it always
// has, binary64.

// exactBuiltinsExecutor is an executor whose registry holds the claw
// built-ins RegisterClawAll registers without a dependency.
func exactBuiltinsExecutor(t *testing.T) *ClawExecutor {
	t.Helper()
	reg := tool.NewRegistry()
	if err := tool.RegisterClawSimple(reg); err != nil {
		t.Fatal(err)
	}
	return newTestClawExecutor(NewRegistry(), &ir.Workflow{Prompts: map[string]*ir.Prompt{}, Schemas: map[string]*ir.Schema{}}, WithToolRegistry(reg))
}

// exactBuiltinPayload is the fixture a node hands a forwarding built-in:
// 2^53+1, the lexeme 1.10 and an integer beyond int64.
func exactBuiltinPayload() map[string]any {
	return map[string]any{
		"big": json.Number(exactFixtureBig),
		"dec": json.Number(exactFixtureDec),
		"id":  json.Number("12345678901234567891"),
	}
}

func TestStructuredOutputEchoesAnExactRunsNumbersAsWritten(t *testing.T) {
	t.Parallel()
	exec := exactBuiltinsExecutor(t)
	node := &ir.ToolNode{BaseNode: ir.BaseNode{ID: "echo"}, Command: "structured_output"}
	input := map[string]any{"payload": exactBuiltinPayload()}

	payloadOf := func(out map[string]any) map[string]any {
		t.Helper()
		echoed, _ := out["structured_output"].(map[string]any)
		payload, _ := echoed["payload"].(map[string]any)
		if payload == nil {
			t.Fatalf("structured_output answered %v, want the echoed payload", out)
		}
		return payload
	}

	out, err := exec.Execute(exactRunContext(t, "run-exact", store.ExactValueFormat), node, input)
	if err != nil {
		t.Fatal(err)
	}
	payload := payloadOf(out)
	requireLexeme(t, payload["big"], exactFixtureBig, "an Exact run's structured_output.payload.big")
	requireLexeme(t, payload["dec"], exactFixtureDec, "an Exact run's structured_output.payload.dec")
	requireLexeme(t, payload["id"], "12345678901234567891", "an Exact run's structured_output.payload.id")

	out, err = exec.Execute(exactRunContext(t, "run-legacy", store.LegacyValueFormat), node, input)
	if err != nil {
		t.Fatal(err)
	}
	payload = payloadOf(out)
	if got := payload["big"]; got != float64(9007199254740992) {
		t.Fatalf("a legacy run's structured_output.payload.big = %T(%v), want the legacy binary64 9007199254740992", got, got)
	}
	if got := payload["dec"]; got != 1.1 {
		t.Fatalf("a legacy run's structured_output.payload.dec = %T(%v), want the legacy binary64 1.1", got, got)
	}
}

func TestRemoteTriggerPostsAnExactRunsNumbersAsWritten(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(body))
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)
	exec := exactBuiltinsExecutor(t)
	node := &ir.ToolNode{BaseNode: ir.BaseNode{ID: "post"}, Command: "remote_trigger"}
	// timeout_seconds is the number remote_trigger consumes: an Exact run
	// hands it over as a json.Number, which the call accepts.
	input := map[string]any{"url": srv.URL, "json": exactBuiltinPayload(), "timeout_seconds": json.Number("5")}

	received := func() string {
		t.Helper()
		mu.Lock()
		defer mu.Unlock()
		if len(bodies) != 1 {
			t.Fatalf("the remote received %d bodies %v, want 1", len(bodies), bodies)
		}
		body := bodies[0]
		bodies = nil
		return body
	}

	out, err := exec.Execute(exactRunContext(t, "run-exact", store.ExactValueFormat), node, input)
	if err != nil {
		t.Fatal(err)
	}
	if out["success"] != true {
		t.Fatalf("an Exact run's remote_trigger answered %v", out)
	}
	if got, want := received(), `{"big":9007199254740993,"dec":1.10,"id":12345678901234567891}`; got != want {
		t.Fatalf("an Exact run's remote received %s, want %s", got, want)
	}

	if _, err := exec.Execute(exactRunContext(t, "run-legacy", store.LegacyValueFormat), node, input); err != nil {
		t.Fatal(err)
	}
	if got, want := received(), `{"big":9007199254740992,"dec":1.1,"id":12345678901234567000}`; got != want {
		t.Fatalf("a legacy run's remote received %s, want the legacy binary64 %s", got, want)
	}
}
