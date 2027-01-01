package acptest

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"

	"github.com/iterion-cloud/iterion/pkg/backend/acp"
	"github.com/iterion-cloud/iterion/pkg/backend/modelroute"
)

// PinnedProvision places a pinned pair in memory for acp.Host. One ACP peer
// stands in for the adapter and its CLI: it negotiates as the pair's
// adapter, posts each prompt to the launcher's gateway handler in-process,
// in the pair's native wire, reads the decision stream the gateway writes
// back, and reports the usage that stream carries the way the qualified
// adapter reports it. No process, listener or network is involved: the
// gateway address is a loopback placeholder the launcher validates and
// never dials, and the guest paths are never touched.
func PinnedProvision(t fixture) acp.Provision { return pinnedProvision(t, false) }

// RetryingProvision is PinnedProvision with a CLI that keeps retrying a request
// its gateway refuses, until the launcher ends the turn.
func RetryingProvision(t fixture) acp.Provision { return pinnedProvision(t, true) }

func pinnedProvision(t fixture, retries bool) acp.Provision {
	return func(_ context.Context, pair acp.Pair, limits acp.Limits) (acp.Sandbox, error) {
		return acp.Sandbox{
			Node: "/usr/bin/node", Adapter: "/opt/acp/adapter.js", CLI: "/usr/bin/" + pair.CLI.Name,
			Home: "/home/guest", Work: "/work", Temp: "/tmp",
			Gateway: "http://127.0.0.1:9",
			Start: func(_ context.Context, program acp.Program) (io.ReadWriteCloser, error) {
				a, b := net.Pipe()
				peer := &pinnedPeer{t: t, pair: pair, limits: limits, retries: retries, gateway: program.Handler, ready: make(chan *acp.Conn, 1)}
				conn := acp.NewConn(b, acp.ConnOptions{Request: peer.request})
				peer.ready <- conn
				t.Cleanup(func() { _ = conn.Close() })
				return a, nil
			},
			Release: func() {},
		}, nil
	}
}

type pinnedPeer struct {
	t       fixture
	pair    acp.Pair
	limits  acp.Limits
	retries bool
	gateway http.Handler
	ready   chan *acp.Conn
	system  string
}

// modeOptions is the Claude adapter's session mode selector, already on the
// default mode the launcher requires.
var modeOptions = json.RawMessage(`[{"configId":"mode","type":"select","currentValue":"default","options":[{"value":"default","name":"Default"}]}]`)

func (p *pinnedPeer) claude() bool { return p.limits.Model == modelroute.ACPClaudeModel }

func (p *pinnedPeer) request(ctx context.Context, method string, params json.RawMessage) (any, *acp.RPCError) {
	switch method {
	case "initialize":
		// The modes each pinned adapter advertises.
		session := `{"title":{},"systemPrompt":{}}`
		if p.claude() {
			session = `{"title":{},"systemPrompt":{"mode":{"override":{}}}}`
		}
		return acp.InitializeResponse{ProtocolVersion: 2, Info: p.pair.Adapter, Capabilities: acp.Entity{"session": json.RawMessage(session)}}, nil
	case "session/new":
		var req struct {
			SystemPrompt struct {
				Content []struct{ Text string } `json:"content"`
			} `json:"systemPrompt"`
		}
		if json.Unmarshal(params, &req) != nil || len(req.SystemPrompt.Content) == 0 {
			p.t.Errorf("session/new without a system prompt")
			return nil, &acp.RPCError{Code: -32602, Message: "invalid params"}
		}
		p.system = req.SystemPrompt.Content[0].Text
		resp := acp.SessionResponse{SessionID: "s"}
		if p.claude() {
			resp.ConfigOptions = modeOptions
		}
		return resp, nil
	case "session/set_config_option":
		return map[string]json.RawMessage{"configOptions": modeOptions}, nil
	case "session/set_title":
		return map[string]string{"title": "Iterion"}, nil
	case "session/close":
		return struct{}{}, nil
	case "session/prompt":
		return p.prompt(ctx, params)
	}
	return nil, &acp.RPCError{Code: -32601, Message: "unknown request"}
}

func (p *pinnedPeer) prompt(ctx context.Context, params json.RawMessage) (any, *acp.RPCError) {
	conn := <-p.ready
	p.ready <- conn
	var req struct {
		Prompt []struct{ Text string } `json:"prompt"`
	}
	if json.Unmarshal(params, &req) != nil || len(req.Prompt) == 0 {
		p.t.Errorf("malformed turn")
		return nil, &acp.RPCError{Code: -32602, Message: "invalid params"}
	}
	path, body := p.vendorRequest(req.Prompt[0].Text)
	call := httptest.NewRequestWithContext(ctx, http.MethodPost, path, bytes.NewReader(body))
	call.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	p.gateway.ServeHTTP(rec, call)
	if rec.Code != http.StatusOK && p.retries {
		p.gateway.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(ctx, http.MethodPost, path, bytes.NewReader(body)))
		<-ctx.Done()
		return nil, &acp.RPCError{Code: -32603, Message: "upstream refused"}
	}
	if rec.Code != http.StatusOK {
		p.t.Errorf("gateway refused the turn: status %d", rec.Code)
		return nil, &acp.RPCError{Code: -32603, Message: "upstream refused"}
	}
	text, usage := p.readDecision(rec.Body.Bytes())
	for _, u := range []any{
		json.RawMessage(`{"sessionUpdate":"state_update","state":"running","background":[]}`),
		json.RawMessage(`{"sessionUpdate":"user_message","messageId":"u","content":[]}`),
		map[string]any{"sessionUpdate": "agent_message", "messageId": "a", "content": []map[string]string{{"type": "text", "text": text}}},
		map[string]any{"sessionUpdate": "state_update", "state": "idle", "stopReason": "end_turn", "background": []any{}, "usage": usage},
	} {
		if err := conn.Notify(ctx, "session/update", map[string]any{"sessionId": "s", "update": u}); err != nil {
			p.t.Errorf("send update: %v", err)
			return nil, &acp.RPCError{Code: -32603, Message: "update lost"}
		}
	}
	return map[string]string{"messageId": "u"}, nil
}

// vendorRequest is the streaming request the pair's CLI sends its model
// endpoint: the Messages wire for Claude, the Responses wire for Codex.
func (p *pinnedPeer) vendorRequest(turn string) (string, []byte) {
	if p.claude() {
		body, _ := json.Marshal(map[string]any{
			"model": p.limits.Model, "stream": true,
			"system":   []map[string]string{{"type": "text", "text": p.system}},
			"messages": []map[string]any{{"role": "user", "content": []map[string]string{{"type": "text", "text": turn}}}},
		})
		return "/v1/messages?beta=true", body
	}
	body, _ := json.Marshal(map[string]any{
		"model": p.limits.Model, "stream": true,
		"instructions": p.system,
		"input":        []map[string]any{{"type": "message", "role": "user", "content": []map[string]string{{"type": "input_text", "text": turn}}}},
	})
	return "/v1/responses", body
}

// readDecision folds the gateway's server-sent events into the answer text
// and the adapter's usage report. Claude's adapter bundles thinking inside
// outputTokens; Codex's counts input net of the cached share and reports
// reasoning as thoughtTokens.
func (p *pinnedPeer) readDecision(stream []byte) (string, map[string]int) {
	var text strings.Builder
	var input, output, cacheRead, cacheWrite, thinking int
	scanner := bufio.NewScanner(bytes.NewReader(stream))
	scanner.Buffer(make([]byte, 0, 64<<10), 16<<20)
	for scanner.Scan() {
		data, ok := strings.CutPrefix(scanner.Text(), "data: ")
		if !ok {
			continue
		}
		var e struct {
			Type    string
			Delta   json.RawMessage
			Message struct {
				Usage struct {
					InputTokens              int `json:"input_tokens"`
					CacheReadInputTokens     int `json:"cache_read_input_tokens"`
					CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
				}
			}
			Usage struct {
				OutputTokens        int `json:"output_tokens"`
				OutputTokensDetails struct {
					ThinkingTokens int `json:"thinking_tokens"`
				} `json:"output_tokens_details"`
			}
			Response struct {
				Usage struct {
					InputTokens        int `json:"input_tokens"`
					OutputTokens       int `json:"output_tokens"`
					InputTokensDetails struct {
						CachedTokens int `json:"cached_tokens"`
					} `json:"input_tokens_details"`
					OutputTokensDetails struct {
						ReasoningTokens int `json:"reasoning_tokens"`
					} `json:"output_tokens_details"`
				}
			}
		}
		if json.Unmarshal([]byte(data), &e) != nil {
			p.t.Errorf("malformed decision event")
			continue
		}
		switch e.Type {
		case "message_start":
			u := e.Message.Usage
			input, cacheRead, cacheWrite = u.InputTokens, u.CacheReadInputTokens, u.CacheCreationInputTokens
		case "content_block_delta":
			var d struct{ Text string }
			_ = json.Unmarshal(e.Delta, &d)
			text.WriteString(d.Text)
		case "message_delta":
			output, thinking = e.Usage.OutputTokens, e.Usage.OutputTokensDetails.ThinkingTokens
		case "response.output_text.delta":
			var d string
			_ = json.Unmarshal(e.Delta, &d)
			text.WriteString(d)
		case "response.completed":
			u := e.Response.Usage
			cacheRead = u.InputTokensDetails.CachedTokens
			input, output, thinking = u.InputTokens-cacheRead, u.OutputTokens, u.OutputTokensDetails.ReasoningTokens
		}
	}
	usage := map[string]int{"inputTokens": input, "outputTokens": output, "cachedReadTokens": cacheRead, "cachedWriteTokens": cacheWrite,
		"totalTokens": input + output + cacheRead + cacheWrite}
	if !p.claude() && thinking != 0 {
		usage["thoughtTokens"] = thinking
	}
	return text.String(), usage
}
