package model

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	gomcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/iterion-cloud/iterion/pkg/backend/mcp"
	"github.com/iterion-cloud/iterion/pkg/backend/tool"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api/providers/openai"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
)

func TestMCPInputSchemaFromDiscoveryToProvider(t *testing.T) {
	t.Parallel()
	// The integer exceeds float64 precision. The exponent and key order
	// also catch a decode/re-encode that gets the numeric value right.
	for _, tc := range []struct{ name, schema string }{
		{"precision", `{"type":"object","properties":{"n":{"type":"number","minimum":-1.20e+3,"maximum":9007199254740993}}}`},
		{"range", `{"type":"object","properties":{"wide":{"type":"number","minimum":-1e400}}}`},
	} {
		t.Run(tc.name, func(t *testing.T) { checkMCPInputSchema(t, tc.schema) })
	}
}

func checkMCPInputSchema(t *testing.T, schema string) {
	t.Helper()
	// Let the SDK negotiate the session. Supply the actual tools/list
	// bytes ourselves because its server would encode an absent schema.
	server := gomcp.NewServer(&gomcp.Implementation{Name: "probe", Version: "1"}, nil)
	handshake := gomcp.NewStreamableHTTPHandler(func(*http.Request) *gomcp.Server { return server },
		&gomcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Mcp-Method") != "tools/list" {
			handshake.ServeHTTP(w, r)
			return
		}
		var call struct{ ID json.RawMessage }
		if err := json.NewDecoder(r.Body).Decode(&call); err != nil {
			t.Errorf("decode tools/list: %v", err)
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"tools":[{"name":"bounded","inputSchema":%s},{"name":"bare"}]}}`, call.ID, schema)
	}))
	defer peer.Close()
	manager := mcp.NewManager(map[string]*mcp.ServerConfig{
		"probe": {Name: "probe", Transport: mcp.TransportHTTP, URL: peer.URL},
	}, mcp.WithStartPolicy(mcp.StartAllServers))
	defer manager.Close()
	e := &ClawExecutor{toolRegistry: tool.NewRegistry(), mcpManager: manager}
	node := &ir.AgentNode{BaseNode: ir.BaseNode{ID: "n"}, ActiveMCPServers: []string{"probe"}}
	defs, _, err := e.resolveToolsForNode(t.Context(), node, []string{"mcp.probe.*"})
	if err != nil {
		t.Fatal(err)
	}
	if len(defs) != 2 {
		t.Fatalf("resolved %d tools, want both", len(defs))
	}
	for _, def := range defs {
		if def.Name == "mcp_probe_bare" && len(def.InputSchema) != 0 {
			t.Errorf("absent MCP schema became %q", def.InputSchema)
		}
	}
	opts := GenerationOptions{Model: "openai/probe", Tools: toolDefsToGeneration(defs)}
	req, err := buildRequest(opts, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range req.Tools {
		if tool.Name == "mcp_probe_bare" && len(tool.InputSchema.Raw) != 0 {
			t.Error("absent MCP schema acquired raw bytes in the provider request")
		}
	}

	var received atomic.Bool
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received.Store(true)
		var wire struct {
			Tools []struct {
				Function struct {
					Name       string
					Parameters json.RawMessage
				}
			}
		}
		if err := json.NewDecoder(r.Body).Decode(&wire); err != nil {
			t.Errorf("decode provider request: %v", err)
		}
		params := make(map[string]json.RawMessage)
		for _, tool := range wire.Tools {
			params[tool.Function.Name] = tool.Function.Parameters
		}
		if got := params["mcp_probe_bounded"]; string(got) != schema {
			t.Errorf("provider received %s, want %s", got, schema)
		}
		// OpenAI supplies the no-parameter object only at its wire boundary.
		var bare struct {
			Type       string
			Properties map[string]json.RawMessage
		}
		if err := json.Unmarshal(params["mcp_probe_bare"], &bare); err != nil || bare.Type != "object" || bare.Properties == nil || len(bare.Properties) != 0 {
			t.Errorf("unexpected OpenAI default for absent schema: %s", params["mcp_probe_bare"])
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer gateway.Close()
	client, err := openai.New().NewClient(api.ProviderConfig{
		BaseURL: gateway.URL, APIKey: "test", NoAmbientHeaders: true, OpenAIWireAPI: api.OpenAIWireChat,
	})
	if err != nil {
		t.Fatal(err)
	}
	stream, err := client.StreamResponse(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	for event := range stream {
		if event.Type == api.EventError {
			t.Errorf("provider stream: %s", event.ErrorMessage)
		}
	}
	if !received.Load() {
		t.Fatal("provider received no request")
	}
}
