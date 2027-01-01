package acp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/iterion-cloud/iterion/internal/acprunnertest"
	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
	"github.com/iterion-cloud/iterion/pkg/errtrack"
)

// TestVendorRefusalReadsOnlyTheErrorObject gives the host the error statuses of
// both vendors. The refusal is typed as a direct provider types it, from the
// words of the error object alone, and the CLI receives none of them.
func TestVendorRefusalReadsOnlyTheErrorObject(t *testing.T) {
	for _, tc := range []struct {
		name, model, body, want string
		status                  int
		retryable               bool
	}{
		{"claude", acprunnertest.ClaudeModel, `{"error":{"type":"rate_limit_error","message":"slow down"},"debug":"upstream-private"}`, "anthropic: API error 429: rate_limit_error: slow down", 429, true},
		{"codex", acprunnertest.CodexModel, `{"error":{"type":"invalid_request_error","code":"context_length_exceeded","message":"too long"}}`, "openai: API error 400: invalid_request_error: context_length_exceeded: too long", 400, false},
		{"numeric code", acprunnertest.CodexModel, `{"error":{"code":7,"message":"down"}}`, "openai: API error 503: down", 503, true},
		{"another form", acprunnertest.CodexModel, `{"error":"upstream-private"}`, "openai: API error 500: no reason given", 500, true},
		{"a page", acprunnertest.ClaudeModel, `<html>upstream-private</html>`, "anthropic: API error 502: no reason given", 502, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := Host{Transport: acprunnertest.Transport(func(*http.Request) (*http.Response, error) {
				return acprunnertest.Response(tc.status, tc.body), nil
			})}
			w := httptest.NewRecorder()
			reply, err := h.infer(t.Context(), w, "test", vendorFixture(tc.model))
			var refusal *api.APIError
			if !errors.As(err, &refusal) || refusal.StatusCode != tc.status || refusal.IsRetryable() != tc.retryable || err.Error() != tc.want || errors.Is(err, ErrIndeterminate) {
				t.Errorf("typed as %v", err)
			}
			if reply != (ModelReply{}) || w.Code != http.StatusBadGateway || w.Body.Len() != 0 {
				t.Errorf("the CLI receives %d %q", w.Code, w.Body)
			}
		})
	}
	long := vendorRefusal(acprunnertest.ClaudeModel, acprunnertest.Response(400, `{"error":{"message":"`+strings.Repeat("é", 4<<10)+`"}}`))
	if n := len(long.Error()); n > 1100 || n < 900 {
		t.Errorf("a refusal of %d bytes", n)
	}
	later := acprunnertest.Response(429, "")
	later.Header = http.Header{"Retry-After": {"7"}}
	if got := vendorRefusal(acprunnertest.ClaudeModel, later).RetryAfter; got != 7*time.Second {
		t.Errorf("the vendor's delay is read as %v", got)
	}
	// A redirect says nothing about what the vendor did.
	h := Host{Transport: acprunnertest.Transport(func(*http.Request) (*http.Response, error) { return acprunnertest.Response(302, ""), nil })}
	if _, err := h.infer(t.Context(), httptest.NewRecorder(), "test", vendorFixture(acprunnertest.ClaudeModel)); !errors.Is(err, ErrIndeterminate) {
		t.Errorf("a redirect is read as %v", err)
	}
}

// heldBody is a body that never ends until it is closed.
type heldBody struct{ closed chan struct{} }

func (b heldBody) Read([]byte) (int, error) { <-b.closed; return 0, io.ErrClosedPipe }
func (b heldBody) Close() error {
	select {
	case <-b.closed:
	default:
		close(b.closed)
	}
	return nil
}

// TestARefusalDoesNotWaitForItsBody has the vendor hold the body of a refusal.
func TestARefusalDoesNotWaitForItsBody(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := Host{Transport: acprunnertest.Transport(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 503, Body: heldBody{make(chan struct{})}}, nil
		})}
		start := time.Now()
		_, err := h.infer(t.Context(), httptest.NewRecorder(), "test", vendorFixture(acprunnertest.ClaudeModel))
		var refusal *api.APIError
		if waited := time.Since(start); !errors.As(err, &refusal) || waited != refusalBodyWait {
			t.Errorf("after %v: %v", waited, err)
		}
	})
}

// scriptedTurn is a provider whose agent answers a prompt with prompt, behind a
// gateway served by infer. closing runs when the session is closed.
func scriptedTurn(t *testing.T, infer func(context.Context, http.ResponseWriter, ModelInput) (ModelReply, error), prompt func(context.Context, *Conn, *turnGateway) (any, *RPCError), closing func()) TurnProvider {
	return relayFixture(func(context.Context, Limits) (TurnLaunch, error) {
		client, peer := net.Pipe()
		gate := &turnGateway{path: "/v1/messages", limits: Limits{Model: "pinned"}, infer: infer}
		ready := make(chan *Conn, 1)
		ready <- NewConn(peer, ConnOptions{Request: func(ctx context.Context, method string, params json.RawMessage) (any, *RPCError) {
			switch method {
			case "initialize":
				return json.RawMessage(`{"protocolVersion":2,"info":{"name":"fixture","version":"1"},"capabilities":{"session":{"title":{},"systemPrompt":{}}}}`), nil
			case "session/set_title":
				return map[string]string{"title": "Iterion"}, nil
			case "session/prompt":
				conn := <-ready
				ready <- conn
				return prompt(ctx, conn, gate)
			case "session/close":
				closing()
				return struct{}{}, nil
			}
			return baseHandler(ctx, method, params)
		}})
		return TurnLaunch{Stream: client, Cwd: t.TempDir(), gateway: gate, Report: gate.report}, nil
	})
}

// refusedTurn is a provider whose vendor refuses the only inference of a turn.
// The agent first acts as told, and never answers the prompt.
func refusedTurn(t *testing.T, status int, body string, act func(context.Context, *Conn)) TurnProvider {
	return scriptedTurn(t, func(context.Context, http.ResponseWriter, ModelInput) (ModelReply, error) {
		resp := acprunnertest.Response(status, body)
		resp.Header = http.Header{"Retry-After": {"7"}}
		return ModelReply{}, vendorRefusal(probeModel, resp)
	}, func(ctx context.Context, conn *Conn, gate *turnGateway) (any, *RPCError) {
		_ = update(ctx, conn, `{"sessionUpdate":"state_update","state":"running","background":[]}`)
		if act != nil {
			act(ctx, conn)
		}
		serveGate(gate, sampleRequest)
		<-ctx.Done()
		return nil, &RPCError{Code: -32603, Message: "ended"}
	}, func() {})
}

// TestARefusalCrossesTheRelayWithoutItsWords relays a refused turn. The launcher
// keeps the refusal. The runner reads that it may call again and when, or that
// the conversation is too long, and never the vendor's words.
func TestARefusalCrossesTheRelayWithoutItsWords(t *testing.T) {
	const tooLong = `{"error":{"code":"context_length_exceeded","message":"vendor-words"}}`
	for _, tc := range []struct {
		status    int
		body      string
		wire      relayFailure
		retryable bool
	}{
		{429, "", relayFailure{Status: 429, RetryAfterMs: 7000}, true},
		{503, "", relayFailure{Status: 503, RetryAfterMs: 7000}, true},
		{529, `{"error":{"type":"overloaded_error","message":"vendor-words"}}`, relayFailure{Status: 529, RetryAfterMs: 7000, Network: true}, true},
		{400, tooLong, relayFailure{ContextWindow: true}, false},
		{401, "", relayFailure{}, false},
		{400, "", relayFailure{}, false},
	} {
		if tc.body == "" {
			tc.body = `{"error":{"message":"vendor-words"}}`
		}
		p := refusedTurn(t, tc.status, tc.body, nil)
		runner := NewRelayClient(probeModel, func(ctx context.Context, data json.RawMessage) (json.RawMessage, error) {
			raw, bill, err := p.RelayTurn(ctx, data, 3, "")
			var refusal *api.APIError
			if !errors.As(err, &refusal) || refusal.StatusCode != tc.status || !strings.Contains(err.Error(), "vendor-words") || bill != (delegate.RelayUsage{}) {
				t.Errorf("%d: the launcher keeps %v, bill %+v", tc.status, err, bill)
			}
			var reply relayReply
			if !decodeRelay(ctx, raw, &reply) || reply.Failure == nil || *reply.Failure != tc.wire || bytes.Contains(raw, []byte("vendor-words")) {
				t.Errorf("%d: the runner receives %s, want %+v", tc.status, raw, tc.wire)
			}
			return raw, nil
		})
		_, err := runner.StreamResponse(testContext(t), api.CreateMessageRequest{Model: probeModel, MaxTokens: 3})
		var refusal *api.APIError
		if err == nil || errtrack.IsAmbiguousEffect(err) || delegate.IsNetworkError(err) != tc.wire.Network || delegate.IsContextWindowError(err) != tc.wire.ContextWindow ||
			(errors.As(err, &refusal) && refusal.IsRetryable()) != tc.retryable {
			t.Errorf("%d: the runner reads %v", tc.status, err)
		}
		if tc.retryable && (refusal.StatusCode != tc.status || refusal.RetryAfter != 7*time.Second) {
			t.Errorf("%d: the runner reads %+v", tc.status, refusal)
		}
	}
	for _, f := range []relayFailure{{Status: 401}, {Status: 200}, {Status: 429, RetryAfterMs: -1}, {Status: 429, Ambiguous: true}, {Status: 429, Unsupported: true}, {ContextWindow: true, Ambiguous: true}, {Network: true}} {
		var refusal *api.APIError
		if errors.As(f.cause(), &refusal) {
			t.Errorf("%+v is read as the vendor's refusal", f)
		}
	}
}

// TestAnAgentThatActedLeavesARefusalUndecided has the agent act around the
// vendor's refusal, whatever the client had time to read of it. Its effects are
// unknown, so the turn is not one to retry.
func TestAnAgentThatActedLeavesARefusalUndecided(t *testing.T) {
	const tool = `{"sessionUpdate":"tool_call_update","toolCallId":"t","title":"native"}`
	for _, tc := range []struct {
		name  string
		turns int
		act   func(context.Context, *Conn)
	}{
		{"nothing", 20, nil},
		{"answered request", 20, func(ctx context.Context, c *Conn) {
			_ = c.Call(ctx, "session/request_permission", map[string]string{"sessionId": "s"}, nil)
		}},
		{"request on its way", 200, func(ctx context.Context, c *Conn) {
			_ = c.write(ctx, wireMessage{JSONRPC: "2.0", ID: json.RawMessage(`"p1"`), Method: "session/request_permission", Params: json.RawMessage(`{"sessionId":"s"}`)})
		}},
		{"tool on its way", 200, func(ctx context.Context, c *Conn) { _ = update(ctx, c, tool) }},
		{"request outside any session", 200, func(ctx context.Context, c *Conn) {
			_ = c.write(ctx, wireMessage{JSONRPC: "2.0", ID: json.RawMessage(`"p1"`), Method: "terminal/create", Params: json.RawMessage(`{}`)})
		}},
		{"tool of another session", 20, func(ctx context.Context, c *Conn) {
			_ = c.Notify(ctx, "session/update", map[string]any{"sessionId": "other", "update": json.RawMessage(tool)})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			acted, wrong := tc.act != nil, 0
			for range tc.turns {
				_, err := refusedTurn(t, 503, "", tc.act).StreamResponse(testContext(t), api.CreateMessageRequest{Model: probeModel, MaxTokens: 3})
				var refusal *api.APIError
				if err == nil || errtrack.IsAmbiguousEffect(err) != acted || !acted && !errors.As(err, &refusal) {
					wrong++
				}
			}
			if wrong != 0 {
				t.Errorf("%d turns of %d are misread", wrong, tc.turns)
			}
		})
	}
	// The refusal arrives as the agent ends its turn well.
	for range 200 {
		release, prompted := make(chan struct{}), make(chan struct{})
		p := scriptedTurn(t, func(context.Context, http.ResponseWriter, ModelInput) (ModelReply, error) {
			close(prompted)
			<-release
			return ModelReply{}, vendorRefusal(probeModel, acprunnertest.Response(503, ""))
		}, func(ctx context.Context, conn *Conn, gate *turnGateway) (any, *RPCError) {
			go serveGate(gate, sampleRequest)
			<-prompted
			for _, u := range []string{
				`{"sessionUpdate":"state_update","state":"running","background":[]}`,
				`{"sessionUpdate":"user_message","messageId":"u","content":[]}`,
				tool,
				`{"sessionUpdate":"agent_message","messageId":"a","content":[{"type":"text","text":"done"}]}`,
				`{"sessionUpdate":"state_update","state":"idle","stopReason":"end_turn","background":[]}`,
			} {
				_ = update(ctx, conn, u)
			}
			return map[string]string{"messageId": "u"}, nil
		}, func() { close(release) })
		if _, err := p.StreamResponse(testContext(t), api.CreateMessageRequest{Model: probeModel, MaxTokens: 3}); !errtrack.IsAmbiguousEffect(err) {
			t.Fatalf("a turn whose agent ran a tool ends with %v", err)
		}
	}
}

// TestARefusalReleasesTheModelEffect follows the guard a node sets around its
// inferences: a refusal undoes the one it armed, and stays undecided when that
// cannot be recorded.
func TestARefusalReleasesTheModelEffect(t *testing.T) {
	lost := errors.New("store down")
	for _, failure := range []error{nil, lost} {
		var armed, released int
		ctx := delegate.WithModelEffectGuard(testContext(t),
			func(context.Context) error { armed++; return nil },
			func(context.Context) error { released++; return failure })
		_, err := refusedTurn(t, 429, "", nil).StreamResponse(ctx, api.CreateMessageRequest{Model: probeModel, MaxTokens: 3})
		var refusal *api.APIError
		if armed != 1 || released != 1 || !errors.As(err, &refusal) || errtrack.IsAmbiguousEffect(err) != (failure != nil) || failure != nil && !errors.Is(err, failure) {
			t.Errorf("release=%v: armed %d, released %d, %v", failure, armed, released, err)
		}
		raw, _, err := refusedTurn(t, 429, "", nil).RelayTurn(ctx, json.RawMessage(`{"model":"`+probeModel+`","max_tokens":3,"messages":[],"stream":false}`), 3, "")
		var reply relayReply
		if !decodeRelay(ctx, raw, &reply) || reply.Failure.Ambiguous != (failure != nil) || (reply.Failure.Status == 0) != (failure != nil) {
			t.Errorf("release=%v: the runner receives %s after %v", failure, raw, err)
		}
	}
	var armed, released int
	ctx := delegate.WithModelEffectGuard(testContext(t), func(context.Context) error { armed++; return nil }, func(context.Context) error { released++; return nil })
	act := func(ctx context.Context, c *Conn) {
		_ = c.Call(ctx, "session/request_permission", map[string]string{"sessionId": "s"}, nil)
	}
	if _, err := refusedTurn(t, 429, "", act).StreamResponse(ctx, api.CreateMessageRequest{Model: probeModel, MaxTokens: 3}); released != 0 || !errtrack.IsAmbiguousEffect(err) {
		t.Errorf("an agent that acted: released %d, %v", released, err)
	}
	// The caller withdraws the call while its reservation is written.
	armed, released = 0, 0
	withdrawn := delegate.WithModelReceipt(testContext(t))
	withdrawn = delegate.WithModelEffectGuard(withdrawn, func(ctx context.Context) error { armed++; delegate.WithdrawModelSetup(ctx); return nil }, func(context.Context) error { released++; return nil })
	if _, err := refusedTurn(t, 429, "", nil).StreamResponse(withdrawn, api.CreateMessageRequest{Model: probeModel, MaxTokens: 3}); armed != 1 || released != 1 || !errors.Is(err, context.Canceled) || errtrack.IsAmbiguousEffect(err) {
		t.Errorf("a withdrawn call: armed %d, released %d, %v", armed, released, err)
	}
}

// closingStream runs hook as the client closes it.
type closingStream struct {
	io.ReadWriteCloser
	once sync.Once
	hook func()
}

func (s *closingStream) Close() error { s.once.Do(s.hook); return s.ReadWriteCloser.Close() }

// TestAFailedTurnStartsNoInference has the CLI send its request while the turn,
// already failed, closes.
func TestAFailedTurnStartsNoInference(t *testing.T) {
	var inferences atomic.Int32
	p := scriptedTurn(t, func(context.Context, http.ResponseWriter, ModelInput) (ModelReply, error) {
		inferences.Add(1)
		return ModelReply{}, vendorRefusal(probeModel, acprunnertest.Response(503, ""))
	}, func(context.Context, *Conn, *turnGateway) (any, *RPCError) {
		return nil, &RPCError{Code: -32603, Message: "the adapter gave up"}
	}, func() {})
	open := p.Open
	p.Open = func(ctx context.Context, limits Limits) (TurnLaunch, error) {
		launch, err := open(ctx, limits)
		launch.Stream = &closingStream{ReadWriteCloser: launch.Stream, hook: func() { serveGate(launch.gateway, sampleRequest) }}
		return launch, err
	}
	var refusal *api.APIError
	if _, err := p.StreamResponse(testContext(t), api.CreateMessageRequest{Model: probeModel, MaxTokens: 3}); err == nil || errors.As(err, &refusal) || inferences.Load() != 0 {
		t.Errorf("%d inferences, %v", inferences.Load(), err)
	}
}
