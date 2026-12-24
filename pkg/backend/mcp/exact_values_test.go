package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	gomcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/backend/tool"
)

// An Exact run's values through an MCP tool (ADR-181 P9b). The witnesses
// drive the REAL registration closure over a REAL go-sdk client and server
// joined in memory: the server's handler sees the raw arguments the client
// wrote on the wire, and the client decodes the server's structuredContent
// as it does in production — into binary64 numbers.

// exactMCPServer is an in-memory MCP server with one tool: it records the
// raw arguments of each call and answers the scripted results in turn (the
// last one again once they are spent).
type exactMCPServer struct {
	mu        sync.Mutex
	arguments []string
	results   []*gomcp.CallToolResult
}

func (s *exactMCPServer) handle(_ context.Context, req *gomcp.CallToolRequest) (*gomcp.CallToolResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.arguments = append(s.arguments, string(req.Params.Arguments))
	return s.results[min(len(s.arguments), len(s.results))-1], nil
}

func (s *exactMCPServer) calls() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.arguments...)
}

// exactMCPTool registers a tool named toolName, served by server through a
// go-sdk client session, on a manager and returns the registry closure its
// discovery built.
func exactMCPTool(t *testing.T, toolName string, server *exactMCPServer) func(context.Context, json.RawMessage) (string, error) {
	t.Helper()
	return exactMCPToolOf(t, &gomcp.Tool{Name: toolName, InputSchema: map[string]any{"type": "object"}}, server)
}

// exactMCPToolOf is exactMCPTool for a declared tool.
func exactMCPToolOf(t *testing.T, declared *gomcp.Tool, server *exactMCPServer) func(context.Context, json.RawMessage) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	sdkServer := gomcp.NewServer(&gomcp.Implementation{Name: "exact-witness", Version: "1"}, nil)
	sdkServer.AddTool(declared, server.handle)
	serverWire, clientWire := gomcp.NewInMemoryTransports()
	serverSession, err := sdkServer.Connect(ctx, serverWire, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = serverSession.Close() })
	caller := gomcp.NewClient(&gomcp.Implementation{Name: "caller", Version: "1"}, nil)
	session, err := connectWithToolSchemas(ctx, caller, clientWire)
	if err != nil {
		t.Fatal(err)
	}
	client := newSDKClient(&ServerConfig{}, clientInfo{}, nil, nil)
	client.session, client.started = session, true
	t.Cleanup(func() { _ = client.Close() })

	m := NewManager(map[string]*ServerConfig{
		"probe": {Name: "probe", Transport: TransportStdio, Command: "true"},
	}, WithStartPolicy(StartAllServers))
	state, err := m.state("probe")
	if err != nil {
		t.Fatal(err)
	}
	state.client = client
	registry := tool.NewRegistry()
	if _, err := m.ensureServer(ctx, registry, "probe"); err != nil {
		t.Fatalf("ensureServer: %v", err)
	}
	def, err := registry.Resolve("mcp.probe." + declared.Name)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	return def.Execute
}

func exactCtx() context.Context {
	return delegate.WithValueContract(context.Background(), delegate.ExactValueContract())
}

func legacyCtx() context.Context {
	return delegate.WithValueContract(context.Background(), delegate.ValueContract{})
}

// exactArgumentNumbers reads the raw arguments the server received, every
// number its lexeme.
func exactArgumentNumbers(t *testing.T, raw string) map[string]any {
	t.Helper()
	args, ok, err := delegate.ExactValueContract().DecodeObject(context.Background(), []byte(raw))
	if err != nil || !ok {
		t.Fatalf("the server received %s, not a JSON object (%v)", raw, err)
	}
	return args
}

// An Exact run's tool input reaches the MCP server with every number as the
// caller wrote it; a legacy run's crosses binary64, as it always has.
func TestAnExactRunsArgumentsReachTheMCPServerAsWritten(t *testing.T) {
	t.Parallel()
	const input = `{"id":12345678901234567891,"amount":0.10000000000000000001,"nested":{"n":9007199254740993}}`
	server := &exactMCPServer{results: []*gomcp.CallToolResult{{Content: []gomcp.Content{&gomcp.TextContent{Text: "ok"}}}}}
	execute := exactMCPTool(t, "Fetch", server)

	if _, err := execute(exactCtx(), json.RawMessage(input)); err != nil {
		t.Fatalf("exact call: %v", err)
	}
	if _, err := execute(legacyCtx(), json.RawMessage(input)); err != nil {
		t.Fatalf("legacy call: %v", err)
	}
	calls := server.calls()
	if len(calls) != 2 {
		t.Fatalf("the server served %d calls, want 2", len(calls))
	}

	exact := exactArgumentNumbers(t, calls[0])
	nested, _ := exact["nested"].(map[string]any)
	for where, got := range map[string]any{"id": exact["id"], "amount": exact["amount"], "nested.n": nested["n"]} {
		want := map[string]string{"id": "12345678901234567891", "amount": "0.10000000000000000001", "nested.n": "9007199254740993"}[where]
		if n, ok := got.(json.Number); !ok || string(n) != want {
			t.Errorf("an Exact run's argument %s reached the server as %v (%s), want the lexeme %s", where, got, calls[0], want)
		}
	}

	legacy := exactArgumentNumbers(t, calls[1])
	if got := legacy["id"]; got != json.Number("12345678901234567000") {
		t.Errorf("a legacy run's argument id reached the server as %v (%s), want the binary64 rendering 12345678901234567000", got, calls[1])
	}
}

// An Exact run's input the exact reading cannot hold is refused before the
// call, typed.
func TestAnExactRunRefusesAnArgumentObjectItCannotHold(t *testing.T) {
	t.Parallel()
	server := &exactMCPServer{results: []*gomcp.CallToolResult{{Content: []gomcp.Content{&gomcp.TextContent{Text: "ok"}}}}}
	execute := exactMCPTool(t, "Fetch", server)

	_, err := execute(exactCtx(), json.RawMessage(`{"n":1,"n":2}`))
	if !errors.Is(err, delegate.ErrExactValueRefused) {
		t.Fatalf("an Exact run's repeated-key input answered %v, want the exact contract's refusal", err)
	}
	if calls := server.calls(); len(calls) != 0 {
		t.Fatalf("the refused input reached the server: %v", calls)
	}
}

// The structured result of an MCP call, as go-sdk hands it: decoded into
// binary64 numbers. An Exact run never reads it as a value. A result that
// carries no text is refused to every caller of the tool's text, a tool
// node's output among them; a legacy run reads its re-encoded rounding, as
// it always has.
func TestAnExactRunRefusesAStructuredOnlyResult(t *testing.T) {
	t.Parallel()
	server := &exactMCPServer{results: []*gomcp.CallToolResult{{
		StructuredContent: json.RawMessage(`{"id":12345678901234567890,"amount":0.1000000000000000055511}`),
	}}}
	execute := exactMCPTool(t, "Fetch", server)

	text, err := execute(exactCtx(), json.RawMessage(`{}`))
	if !errors.Is(err, delegate.ErrExactValueRefused) {
		t.Fatalf("an Exact run read a structured-only result as %q (err %v), want the exact contract's refusal", text, err)
	}
	if !strings.Contains(err.Error(), "mcp: probe.Fetch ran") {
		t.Errorf("the refusal %q does not say the tool ran", err)
	}

	text, err = execute(legacyCtx(), json.RawMessage(`{}`))
	if err != nil {
		t.Fatalf("legacy call: %v", err)
	}
	if want := `{"amount":0.1,"id":12345678901234567000}`; text != want {
		t.Errorf("a legacy run read the structured-only result as %s, want the binary64 re-encoding %s", text, want)
	}
}

// A result that carries its JSON as text crosses an Exact run's tool text
// through that text, every lexeme as sent; its structured half is refused to
// a codemode program, whose sink would hold the binary64 rounding. A legacy
// program receives that rounding, as it always has.
func TestAnExactRunRefusesAStructuredResultToAProgram(t *testing.T) {
	t.Parallel()
	const sent = `{"id":12345678901234567890,"amount":0.1000000000000000055511}`
	server := &exactMCPServer{results: []*gomcp.CallToolResult{{
		Content:           []gomcp.Content{&gomcp.TextContent{Text: sent}},
		StructuredContent: json.RawMessage(sent),
	}}}
	execute := exactMCPTool(t, "Fetch", server)

	text, err := execute(exactCtx(), json.RawMessage(`{}`))
	if err != nil {
		t.Fatalf("an Exact run's direct call with a text result: %v", err)
	}
	if text != sent {
		t.Errorf("an Exact run's tool text is %s, want the server's text %s", text, sent)
	}

	sink := tool.NewRichResultSink()
	text, err = execute(tool.WithRichResultSink(exactCtx(), sink), json.RawMessage(`{}`))
	if !errors.Is(err, delegate.ErrExactValueRefused) {
		t.Fatalf("an Exact run handed a program the structured result (text %q, err %v), want the exact contract's refusal", text, err)
	}
	if raw, ok := sink.Result(); ok {
		t.Errorf("the refused call fed the program's sink %s", raw)
	}

	sink = tool.NewRichResultSink()
	if _, err := execute(tool.WithRichResultSink(legacyCtx(), sink), json.RawMessage(`{}`)); err != nil {
		t.Fatalf("legacy program call: %v", err)
	}
	if raw, ok := sink.Result(); !ok || string(raw) != `{"amount":0.1,"id":12345678901234567000}` {
		t.Errorf("a legacy program's sink holds %s (ok=%t), want the binary64 re-encoding", raw, ok)
	}
}

// The Read cap reads an Exact run's json.Number limit as a number: an
// oversized limit is capped to 500, as a legacy run's float64 is.
func TestTheReadCapReadsAnExactRunsLimit(t *testing.T) {
	t.Parallel()
	server := &exactMCPServer{results: []*gomcp.CallToolResult{{Content: []gomcp.Content{&gomcp.TextContent{Text: "read"}}}}}
	execute := exactMCPTool(t, "Read", server)

	for _, ctx := range []context.Context{exactCtx(), legacyCtx()} {
		if _, err := execute(ctx, json.RawMessage(`{"file_path":"doc.md","limit":1000}`)); err != nil {
			t.Fatal(err)
		}
	}
	for i, raw := range server.calls() {
		if got := exactArgumentNumbers(t, raw)["limit"]; got != json.Number("500") {
			t.Errorf("call %d (exact, then legacy) reached the server with limit %v (%s), want the cap 500", i, got, raw)
		}
	}
}

// An error result that carries only structuredContent crosses a legacy run
// re-encoded in binary64, as it always has, and is refused in an Exact run
// as a structured-only success is: the MCP client already read its numbers
// into binary64, and formatToolResult would re-encode that rounding. An
// error result that carries its text keeps the server's text as sent in both,
// and a failed call never feeds a codemode program's sink.
func TestAnExactRunRefusesAStructuredOnlyErrorResult(t *testing.T) {
	t.Parallel()
	const sent = `{"id":12345678901234567890,"amount":0.1000000000000000055511}`
	const rounded = `{"amount":0.1,"id":12345678901234567000}`

	t.Run("structured only", func(t *testing.T) {
		t.Parallel()
		server := &exactMCPServer{results: []*gomcp.CallToolResult{{
			IsError:           true,
			StructuredContent: json.RawMessage(sent),
		}}}
		execute := exactMCPTool(t, "Fetch", server)

		text, err := execute(exactCtx(), json.RawMessage(`{}`))
		if !errors.Is(err, delegate.ErrExactValueRefused) {
			t.Fatalf("an Exact run read a structured-only error result as %q (err %v), want the exact contract's refusal", text, err)
		}
		if !strings.Contains(err.Error(), "mcp: probe.Fetch") {
			t.Errorf("the refusal %q does not name the tool", err)
		}

		_, err = execute(legacyCtx(), json.RawMessage(`{}`))
		if err == nil || err.Error() != "mcp: "+rounded {
			t.Fatalf("a legacy run's structured-only error result answered %v, want the binary64 re-encoding mcp: %s", err, rounded)
		}
	})

	t.Run("text result", func(t *testing.T) {
		t.Parallel()
		server := &exactMCPServer{results: []*gomcp.CallToolResult{{
			IsError:           true,
			Content:           []gomcp.Content{&gomcp.TextContent{Text: sent}},
			StructuredContent: json.RawMessage(sent),
		}}}
		execute := exactMCPTool(t, "Fetch", server)

		sink := tool.NewRichResultSink()
		_, err := execute(tool.WithRichResultSink(exactCtx(), sink), json.RawMessage(`{}`))
		if err == nil || err.Error() != "mcp: "+sent {
			t.Fatalf("an Exact run's error result with text answered %v, want the server's text as sent", err)
		}
		if errors.Is(err, delegate.ErrExactValueRefused) {
			t.Fatalf("an Exact run refused an error result that carries its text: %v", err)
		}
		if raw, ok := sink.Result(); ok {
			t.Errorf("a failed call fed the program's sink %s", raw)
		}

		_, err = execute(legacyCtx(), json.RawMessage(`{}`))
		if err == nil || err.Error() != "mcp: "+sent {
			t.Fatalf("a legacy run's error result with text answered %v, want the server's text as sent", err)
		}
	})
}

// The Read cap treats a json.Number outside binary64's range (1e400, which
// only the exact reading keeps) as a number beyond every finite bound: it
// is capped to 500, never passed through uncapped. A legacy run reads the
// same inputs as before: its decode refuses 1e400 before any call, and a
// finite 1e308 is capped.
func TestTheReadCapCapsAnOutOfRangeLimit(t *testing.T) {
	t.Parallel()
	server := &exactMCPServer{results: []*gomcp.CallToolResult{{Content: []gomcp.Content{&gomcp.TextContent{Text: "read"}}}}}
	execute := exactMCPTool(t, "Read", server)

	outOfRange := []string{"1e400", "-1e400"}
	for _, limit := range outOfRange {
		if text, err := execute(exactCtx(), json.RawMessage(`{"file_path":"doc.md","limit":`+limit+`}`)); err != nil {
			t.Fatalf("an Exact run's out-of-range limit %s failed: %v (text %q)", limit, err, text)
		}
	}
	for _, limit := range outOfRange {
		if _, err := execute(legacyCtx(), json.RawMessage(`{"file_path":"doc.md","limit":`+limit+`}`)); err == nil || !strings.Contains(err.Error(), limit) {
			t.Fatalf("a legacy run's out-of-range limit %s answered %v, want its decode refusal naming it", limit, err)
		}
	}
	if _, err := execute(legacyCtx(), json.RawMessage(`{"file_path":"doc.md","limit":1e308}`)); err != nil {
		t.Fatalf("a legacy run's finite large limit: %v", err)
	}
	calls := server.calls()
	if len(calls) != len(outOfRange)+1 {
		t.Fatalf("the server served %v, want the Exact runs' %d calls and the legacy finite one", calls, len(outOfRange))
	}
	for i, raw := range calls[:len(outOfRange)] {
		if got := exactArgumentNumbers(t, raw)["limit"]; got != json.Number("500") {
			t.Errorf("an Exact run's out-of-range limit %s reached the server as %v (%s), want the cap 500", outOfRange[i], got, raw)
		}
	}
	if got := exactArgumentNumbers(t, calls[len(outOfRange)])["limit"]; got != json.Number("500") {
		t.Errorf("a legacy run's finite large limit reached the server as %v (%s), want the cap 500", got, calls[len(outOfRange)])
	}
}

// The Read cap injects no default limit beside a pages range, and still caps
// a limit the caller supplied with pages — an out-of-range Exact
// json.Number 1e400 among them — so no limit above the cap reaches the
// server.
func TestTheReadCapCapsASuppliedLimitWithPages(t *testing.T) {
	t.Parallel()
	server := &exactMCPServer{results: []*gomcp.CallToolResult{{Content: []gomcp.Content{&gomcp.TextContent{Text: "read"}}}}}
	execute := exactMCPTool(t, "Read", server)

	for _, ctx := range []context.Context{exactCtx(), legacyCtx()} {
		if _, err := execute(ctx, json.RawMessage(`{"file_path":"doc.pdf","pages":"1-2","limit":1000}`)); err != nil {
			t.Fatalf("pages with a supplied limit: %v", err)
		}
		if _, err := execute(ctx, json.RawMessage(`{"file_path":"doc.pdf","pages":"1-2"}`)); err != nil {
			t.Fatalf("pages without a limit: %v", err)
		}
		if _, err := execute(ctx, json.RawMessage(`{"file_path":"doc.pdf","pages":"1-2","limit":100}`)); err != nil {
			t.Fatalf("pages with a small limit: %v", err)
		}
	}
	if _, err := execute(exactCtx(), json.RawMessage(`{"file_path":"doc.pdf","pages":"1-2","limit":1e400}`)); err != nil {
		t.Fatalf("an Exact run's out-of-range limit with pages: %v", err)
	}
	calls := server.calls()
	if len(calls) != 7 {
		t.Fatalf("the server served %v, want 7 calls", calls)
	}
	for i := 0; i < 6; i += 3 {
		args := exactArgumentNumbers(t, calls[i])
		if got := args["limit"]; got != json.Number("500") {
			t.Errorf("call %d pages+limit 1000 reached the server with limit %v (%s), want the cap 500", i, got, calls[i])
		}
		if got := args["pages"]; got != "1-2" {
			t.Errorf("call %d dropped pages: %v (%s)", i, got, calls[i])
		}
		noLimit := exactArgumentNumbers(t, calls[i+1])
		if got, ok := noLimit["limit"]; ok {
			t.Errorf("call %d pages alone gained limit %v (%s), want none", i+1, got, calls[i+1])
		}
		small := exactArgumentNumbers(t, calls[i+2])
		if got := small["limit"]; got != json.Number("100") {
			t.Errorf("call %d pages+limit 100 reached the server with limit %v (%s), want 100 kept", i+2, got, calls[i+2])
		}
	}
	out := exactArgumentNumbers(t, calls[6])
	if got := out["limit"]; got != json.Number("500") {
		t.Errorf("an Exact run's out-of-range limit with pages reached the server as %v (%s), want the cap 500", got, calls[6])
	}
}

// The Read auto-retry reads an Exact run's json.Number limit as a number: a
// caller's limit already under the retry's 300 is not raised to it.
func TestTheReadRetryKeepsAnExactRunsSmallerLimit(t *testing.T) {
	t.Parallel()
	for name, ctx := range map[string]context.Context{"exact": exactCtx(), "legacy": legacyCtx()} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			server := &exactMCPServer{results: []*gomcp.CallToolResult{
				{IsError: true, Content: []gomcp.Content{&gomcp.TextContent{Text: "content exceeds maximum allowed tokens"}}},
				{Content: []gomcp.Content{&gomcp.TextContent{Text: "short"}}},
			}}
			// The input schema declares `limit`, the shape the auto-retry gates on.
			execute := exactMCPToolOf(t, &gomcp.Tool{Name: "Read", InputSchema: map[string]any{
				"type":       "object",
				"properties": map[string]any{"file_path": map[string]any{"type": "string"}, "limit": map[string]any{"type": "integer"}},
			}}, server)
			if _, err := execute(ctx, json.RawMessage(`{"file_path":"doc.md","limit":100}`)); err == nil {
				t.Fatal("the oversized answer under the caller's own limit succeeded, want its error")
			}
			if calls := server.calls(); len(calls) != 1 {
				t.Fatalf("the server served %v, want the caller's call alone — its limit 100 is under the retry's 300", calls)
			}
		})
	}
}
