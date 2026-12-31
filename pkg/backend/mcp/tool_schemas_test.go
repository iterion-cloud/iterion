package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	gomcp "github.com/modelcontextprotocol/go-sdk/mcp"
	sdkjson "github.com/segmentio/encoding/json"
)

const wireSchema = `{"type":"object", "description":"x < y", "properties":{"n":{"maximum":9007199254740993,"minimum":-1.20e+3}}}`

func TestToolSchemasAcrossSSEAndBothCaches(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	server := gomcp.NewServer(&gomcp.Implementation{Name: "fixture", Version: "1"}, nil)
	handshake := gomcp.NewStreamableHTTPHandler(func(*http.Request) *gomcp.Server { return server }, &gomcp.StreamableHTTPOptions{Stateless: true})
	var calls atomic.Int32
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Mcp-Method") != "tools/list" {
			handshake.ServeHTTP(w, r)
			return
		}
		var req struct{ ID json.RawMessage }
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		calls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		w.WriteHeader(http.StatusCreated) // Like the SDK, accept success beyond 200.
		// Only the message event belongs to this RPC. A raw tool rejected
		// by the SDK must neither leak through nor offset the survivors.
		fmt.Fprintf(w, "event: ignored\ndata: {\"jsonrpc\":\"2.0\",\"id\":%s,\"result\":{\"tools\":[]}}\n\n", req.ID)
		fmt.Fprintf(w, "event: message\r\ndata: {\"jsonrpc\":\"2.0\",\"id\":%s,\r\n", req.ID)
		w.(http.Flusher).Flush()
		fmt.Fprintf(w, `data: "result":{"ttlMs":60000,"tools":[{"name":"bad","inputSchema":{"properties":{"a":{"type":"array","x-mcp-header":"a"}}}},{"name":"bounded","inputSchema":%s,"InputSchema":{}},{"name":"bare"},{"name":"explicit","inputSchema":null}]}}`+"\r\n\r\n", wireSchema)
	}))
	defer peer.Close()
	cfg := &ServerConfig{Name: "fixture", Transport: TransportSSE, URL: peer.URL}
	client := newSDKClient(cfg, clientInfo{Name: "test", Version: "1"}, nil, nil)
	defer client.Close()
	if err := client.Ping(ctx); err != nil {
		t.Fatal(err)
	}
	want := []ToolInfo{{Name: "bounded", InputSchema: json.RawMessage(wireSchema)}, {Name: "bare"}, {Name: "explicit", InputSchema: json.RawMessage("null")}}
	for range 2 {
		got, err := client.ListTools(ctx)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("discovery got %+v, %v", got, err)
		}
		got[0].InputSchema[0] = '!'
	}
	if calls.Load() != 1 {
		t.Fatalf("tools/list calls = %d, want one from Ping", calls.Load())
	}

	cache := NewToolCache(t.TempDir(), time.Hour)
	if err := cache.Set(cfg.Name, cfg, want); err != nil {
		t.Fatal(err)
	}
	if got, ok := cache.Get(cfg.Name, cfg); !ok || !reflect.DeepEqual(got, want) {
		t.Fatalf("cache returned %+v, hit %t", got, ok)
	}
	legacy := fmt.Sprintf(`{"tools":[{"name":"bare","inputSchema":null}],"cached_at":%q}`, time.Now().Format(time.RFC3339))
	if err := os.WriteFile(cache.cacheFile(cfg.Name, cfg), []byte(legacy), 0600); err != nil {
		t.Fatal(err)
	}
	if _, ok := cache.Get(cfg.Name, cfg); ok {
		t.Fatal("pre-fix cache poisoned discovery")
	}
}

func TestToolSchemaConcurrentRequests(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	server, caller := gomcp.NewInMemoryTransports()
	peer, err := server.Connect(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	wire := &schemaTransport{Transport: caller}
	conn, err := wire.Connect(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	// Exercise the same JSON-RPC connection wrapper as stdio, with
	// responses in the opposite order and a notification in between.
	calls := make([]schemaRequest, 2)
	for i := range calls {
		id, _ := jsonrpc.MakeID(fmt.Sprint(i))
		if err := conn.Write(context.WithValue(ctx, schemaKey{}, &calls[i]), &jsonrpc.Request{ID: id, Method: "tools/list"}); err != nil {
			t.Fatal(err)
		}
		if _, err := peer.Read(ctx); err != nil {
			t.Fatal(err)
		}
	}
	for _, msg := range []jsonrpc.Message{
		&jsonrpc.Response{ID: calls[1].id, Result: json.RawMessage(`{"tools":[]}`)},
		&jsonrpc.Request{Method: "notifications/tools/list_changed"},
		&jsonrpc.Response{ID: calls[0].id, Result: json.RawMessage(`{"tools":[{"name":"first"}]}`)},
	} {
		if err := peer.Write(ctx, msg); err != nil {
			t.Fatal(err)
		}
		if _, err := conn.Read(ctx); err != nil {
			t.Fatal(err)
		}
	}
	for i := range calls {
		if r := calls[i].response.Load(); r == nil || r.ID != calls[i].id {
			t.Fatal("crossed tools/list responses")
		}
	}
}

func TestToolSchemaFragmentedEvent(t *testing.T) {
	id, _ := jsonrpc.MakeID("wanted")
	call := &schemaRequest{id: id}
	const data = "data: {\"jsonrpc\":\"2.0\",\"id\":\"other\",\"result\":{}}\n\ndata: {\"jsonrpc\":\"2.0\",\n" + "data: \"id\":\"wanted\",\"result\":{\"tools\":[]}}"
	body := &schemaBody{ReadCloser: io.NopCloser(strings.NewReader(data)), call: call, stream: true}
	for {
		var p [1]byte
		_, err := body.Read(p[:])
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	if r := call.response.Load(); r == nil || string(r.Result) != `{"tools":[]}` {
		t.Fatal("lost the final event")
	}
}

func TestToolSchemaDecodeKeepsCancellation(t *testing.T) {
	// A middleware error can carry both cancellation and a numeric
	// decode error. Recovering a wide bound must preserve cancellation.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	transport := new(schemaTransport)
	handler := transport.preserveSchemas(func(ctx context.Context, _ string, _ gomcp.Request) (gomcp.Result, error) {
		data := json.RawMessage(`{"tools":[{"name":"wide","inputSchema":{"maximum":1e400}}]}`)
		ctx.Value(schemaKey{}).(*schemaRequest).response.Store(&jsonrpc.Response{Result: data})
		_, err := sdkjson.Parse(data, new(gomcp.ListToolsResult), sdkjson.DontMatchCaseInsensitiveStructFields)
		cancel()
		return nil, errors.Join(ctx.Err(), err)
	})
	if _, err := handler(ctx, "tools/list", nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("discovery lost cancellation, got %v", err)
	}
}
