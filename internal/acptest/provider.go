// Package acptest supplies an in-memory v2 peer for end-to-end workflow tests.
package acptest

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"sync/atomic"

	"github.com/iterion-cloud/iterion/pkg/backend/acp"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
)

type fixture interface {
	Cleanup(func())
	Errorf(string, ...any)
}

func Provider(t fixture, answer func(api.CreateMessageRequest) string) *acp.TurnProvider {
	return RecordingProvider(t, answer, nil)
}

// RecordingProvider is Provider whose peer hands record every frame it reads
// off the wire, raw and in order: each request and notification the client
// sends, before any decoding. A nil record records nothing.
func RecordingProvider(t fixture, answer func(api.CreateMessageRequest) string, record func(frame []byte)) *acp.TurnProvider {
	agent := acp.Implementation{Name: "fixture", Version: "1"}
	return &acp.TurnProvider{Agent: agent, Model: "test-model", Open: func(_ context.Context, limits acp.Limits) (acp.TurnLaunch, error) {
		a, b := net.Pipe()
		var stream io.ReadWriteCloser = b
		if record != nil {
			stream = &frameTee{ReadWriteCloser: b, record: record}
		}
		var count atomic.Int32
		ready := make(chan *acp.Conn, 1)
		peer := acp.NewConn(stream, acp.ConnOptions{Request: func(ctx context.Context, method string, params json.RawMessage) (any, *acp.RPCError) {
			switch method {
			case "initialize":
				return acp.InitializeResponse{ProtocolVersion: 2, Info: agent, Capabilities: acp.Entity{"session": json.RawMessage(`{"title":{},"systemPrompt":{}}`)}}, nil
			case "session/new":
				return acp.SessionResponse{SessionID: "s"}, nil
			case "session/set_title":
				return map[string]string{"title": "Iterion"}, nil
			case "session/close":
				return struct{}{}, nil
			case "session/prompt":
				if count.Add(1) != 1 {
					t.Errorf("repeated prompt")
					break
				}
				server := <-ready
				var p struct{ Prompt []struct{ Text string } }
				var req api.CreateMessageRequest
				if json.Unmarshal(params, &p) != nil || len(p.Prompt) == 0 || json.Unmarshal([]byte(p.Prompt[0].Text), &req) != nil {
					t.Errorf("malformed turn")
					break
				}
				req.Model = limits.Model
				text := answer(req)
				for _, u := range []any{
					json.RawMessage(`{"sessionUpdate":"state_update","state":"running","background":[]}`),
					json.RawMessage(`{"sessionUpdate":"user_message","messageId":"u","content":[]}`),
					map[string]any{"sessionUpdate": "agent_message", "messageId": "a", "content": []map[string]string{{"type": "text", "text": text}}},
					json.RawMessage(`{"sessionUpdate":"state_update","state":"idle","stopReason":"end_turn","background":[],"usage":{"inputTokens":10,"outputTokens":3,"cachedReadTokens":0,"cachedWriteTokens":0,"totalTokens":13}}`),
				} {
					if err := server.Notify(ctx, "session/update", map[string]any{"sessionId": "s", "update": u}); err != nil {
						t.Errorf("send update: %v", err)
						break
					}
				}
				return map[string]string{"messageId": "u"}, nil
			}
			return nil, &acp.RPCError{Code: -32601, Message: "unknown request"}
		}})
		ready <- peer
		t.Cleanup(func() { _ = peer.Close() })
		return acp.TurnLaunch{Stream: a, Cwd: "/", Report: func() (acp.Receipt, error) {
			if count.Load() != 1 {
				return acp.Receipt{}, acp.ErrProtocol
			}
			return acp.Receipt{Model: limits.Model, Input: 10, Output: 3}, nil
		}}, nil
	}}
}

// frameTee splits what the peer reads into newline-delimited frames, the
// framing acp.Conn writes, and records each one. Only the peer's reader
// calls Read, so pending needs no lock.
type frameTee struct {
	io.ReadWriteCloser
	record  func([]byte)
	pending []byte
}

func (f *frameTee) Read(p []byte) (int, error) {
	n, err := f.ReadWriteCloser.Read(p)
	f.pending = append(f.pending, p[:n]...)
	for {
		i := bytes.IndexByte(f.pending, '\n')
		if i < 0 {
			break
		}
		f.record(append([]byte(nil), f.pending[:i]...))
		f.pending = f.pending[i+1:]
	}
	// A frame cut by the end of the stream is recorded as it arrived.
	if err != nil && len(f.pending) > 0 {
		f.record(f.pending)
		f.pending = nil
	}
	return n, err
}
