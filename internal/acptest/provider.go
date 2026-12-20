// Package acptest supplies an in-memory v2 peer for end-to-end workflow tests.
package acptest

import (
	"context"
	"encoding/json"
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
	agent := acp.Implementation{Name: "fixture", Version: "1"}
	return &acp.TurnProvider{Agent: agent, Model: "test-model", Open: func(_ context.Context, limits acp.Limits) (acp.TurnLaunch, error) {
		a, b := net.Pipe()
		var count atomic.Int32
		ready := make(chan *acp.Conn, 1)
		peer := acp.NewConn(b, acp.ConnOptions{Request: func(ctx context.Context, method string, params json.RawMessage) (any, *acp.RPCError) {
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
