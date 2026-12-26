package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"reflect"
	"sync"
	"sync/atomic"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	sdkjson "github.com/segmentio/encoding/json"
)

// The SDK decodes Tool.InputSchema into any (including float64). Keep the
// matching JSON-RPC result just for the duration of tools/list, and restore
// the raw fields before the SDK filters header annotations and caches tools.
// No second discovery RPC, including when a Ping populated the SDK cache.
func connectWithToolSchemas(ctx context.Context, client *mcp.Client, transport mcp.Transport) (*mcp.ClientSession, error) {
	t := &schemaTransport{Transport: transport}
	client.AddSendingMiddleware(t.preserveSchemas)
	if stream, ok := transport.(*mcp.StreamableClientTransport); ok {
		// Its connection implements a private SDK interface for session
		// updates (including starting standalone SSE on older servers).
		// Observe the response body instead of hiding that interface.
		hc := stream.HTTPClient
		if hc == nil {
			hc = http.DefaultClient
		}
		httpClient := *hc
		httpClient.Transport = schemaRoundTripper{hc.Transport}
		stream.HTTPClient = &httpClient
		return client.Connect(ctx, stream, nil)
	}
	return client.Connect(ctx, t, nil)
}

type schemaTransport struct {
	mcp.Transport
	pending sync.Map // stdio JSON-RPC ID -> *schemaRequest
}

type schemaKey struct{}

type schemaRequest struct {
	id       jsonrpc.ID
	response atomic.Pointer[jsonrpc.Response]
}

func (t *schemaTransport) preserveSchemas(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		if method != "tools/list" {
			return next(ctx, method, req)
		}
		call := new(schemaRequest)
		result, err := next(context.WithValue(ctx, schemaKey{}, call), method, req)
		t.pending.Delete(call.id) // also on cancellation or a failed write
		response := call.response.Load()
		if err != nil {
			// A valid JSON bound such as 1e400 overflows the SDK's default
			// float64 before it can return a list. Retry just that decode
			// with its own decoder and field matching, preserving numbers.
			var mismatch *json.UnmarshalTypeError
			if ctx.Err() != nil || response == nil || response.Error != nil ||
				!errors.As(err, &mismatch) || mismatch.Type != reflect.TypeFor[float64]() {
				return nil, err
			}
			list := new(mcp.ListToolsResult)
			if _, retryErr := sdkjson.Parse(response.Result, list, sdkjson.DontMatchCaseInsensitiveStructFields|sdkjson.UseNumber); retryErr != nil {
				return nil, err
			}
			result = list
		}
		if response == nil {
			return nil, errors.New("mcp: missing tools/list wire response")
		}
		list := result.(*mcp.ListToolsResult)
		// The SDK matches exact field names. Do not let a differently
		// cased extension substitute its schema for the declared one.
		var raw struct {
			Tools []ToolInfo `json:"tools"`
		}
		if _, err := sdkjson.Parse(response.Result, &raw, sdkjson.DontMatchCaseInsensitiveStructFields); err != nil || len(raw.Tools) != len(list.Tools) {
			return nil, errors.New("mcp: inconsistent tools/list response")
		}
		for i, tool := range list.Tools {
			if tool == nil || raw.Tools[i].Name != tool.Name {
				return nil, errors.New("mcp: inconsistent tools/list entry")
			}
			tool.InputSchema = raw.Tools[i].InputSchema
		}
		return list, nil
	}
}

func (t *schemaTransport) Connect(ctx context.Context) (mcp.Connection, error) {
	conn, err := t.Transport.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return &schemaConn{conn, t}, nil
}

type schemaConn struct {
	mcp.Connection
	t *schemaTransport
}

func (c *schemaConn) Write(ctx context.Context, msg jsonrpc.Message) error {
	if req, ok := msg.(*jsonrpc.Request); ok && req.Method == "tools/list" {
		if call, ok := ctx.Value(schemaKey{}).(*schemaRequest); ok {
			call.id = req.ID
			c.t.pending.Store(req.ID, call)
		}
	}
	return c.Connection.Write(ctx, msg)
}

func (c *schemaConn) Read(ctx context.Context) (jsonrpc.Message, error) {
	msg, err := c.Connection.Read(ctx)
	if resp, ok := msg.(*jsonrpc.Response); ok {
		if call, ok := c.t.pending.LoadAndDelete(resp.ID); ok {
			call.(*schemaRequest).response.Store(resp)
		}
	}
	return msg, err
}

type schemaRoundTripper struct{ base http.RoundTripper }

func (rt schemaRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	base := rt.base
	if base == nil {
		base = http.DefaultTransport
	}
	call, ok := req.Context().Value(schemaKey{}).(*schemaRequest)
	if !ok {
		return base.RoundTrip(req)
	}
	// The SDK posts a bytes.Reader. Read its independent copy so that
	// notifications, retries and resumed GET streams cannot swap replies.
	if req.Method == http.MethodPost && req.GetBody != nil {
		body, err := req.GetBody()
		if err != nil {
			return nil, err
		}
		data, err := io.ReadAll(body)
		body.Close()
		if err != nil {
			return nil, err
		}
		msg, err := jsonrpc.DecodeMessage(data)
		rpc, ok := msg.(*jsonrpc.Request)
		if err != nil || !ok || rpc.Method != "tools/list" {
			return base.RoundTrip(req)
		}
		call.id = rpc.ID
	}
	resp, err := base.RoundTrip(req)
	if err != nil || resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return resp, err
	}
	media, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if media == "application/json" || media == "text/event-stream" {
		resp.Body = &schemaBody{ReadCloser: resp.Body, call: call, stream: media == "text/event-stream"}
	}
	return resp, nil
}

// Observe the bytes as the SDK reads them. SSE can stay open after the
// reply, so consume one event at a time, never read the stream to EOF.
type schemaBody struct {
	io.ReadCloser
	call       *schemaRequest
	stream     bool
	line, data []byte
	event      string
}

func (b *schemaBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if b.call.response.Load() != nil {
		return n, err
	}
	if !b.stream {
		b.data = append(b.data, p[:n]...)
		if err == io.EOF {
			b.finish()
		}
		return n, err
	}
	for buf := p[:n]; len(buf) > 0; {
		part, rest, complete := bytes.Cut(buf, []byte{'\n'})
		b.line = append(b.line, part...)
		if complete {
			b.acceptLine()
		}
		buf = rest
	}
	if err == io.EOF {
		b.acceptLine()
		b.finish()
	}
	return n, err
}

// Mirror the SDK's scanEvents framing, including multi-line data and CRLF.
func (b *schemaBody) acceptLine() {
	line := bytes.TrimRight(b.line, "\r")
	b.line = b.line[:0]
	if len(line) == 0 {
		b.finish()
		return
	}
	key, value, _ := bytes.Cut(line, []byte{':'})
	switch string(key) {
	case "event":
		b.event = string(bytes.TrimSpace(value))
	case "data":
		b.data = append(b.data, bytes.TrimSpace(value)...)
		b.data = append(b.data, '\n')
	}
}

func (b *schemaBody) finish() {
	if len(b.data) > 0 && (b.event == "" || b.event == "message") {
		msg, _ := jsonrpc.DecodeMessage(b.data)
		if resp, ok := msg.(*jsonrpc.Response); ok && resp.ID == b.call.id {
			b.call.response.CompareAndSwap(nil, resp)
		}
	}
	b.event, b.data = "", nil
}
