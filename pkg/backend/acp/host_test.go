package acp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/internal/acprunnertest"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
)

func vendorFixture(model string) ModelInput {
	in := ModelInput{Limits: Limits{Model: model, MaxTokens: 200, ReasoningEffort: "high"}}
	if model == acprunnertest.ClaudeModel {
		in.System = json.RawMessage(`[{"type":"text","text":"system","cache_control":{"type":"ephemeral"}}]`)
		in.Messages = json.RawMessage(`[{"role":"user","content":[{"type":"text","text":"question","cache_control":{"type":"ephemeral"}}]}]`)
	} else {
		in.Messages = json.RawMessage(`[{"type":"message","id":"drop-id","role":"developer","content":[{"type":"input_text","text":"system"}]},{"type":"message","role":"user","content":[{"type":"input_text","text":"question"}]}]`)
	}
	return in
}

func TestACPHostSingleVendorRequest(t *testing.T) {
	for _, want := range []Receipt{
		{Model: acprunnertest.ClaudeModel, Input: 10, Output: 3, CacheRead: 2, CacheWrite: 1},
		{Model: acprunnertest.CodexModel, Input: 9, Output: 5, CacheRead: 2, Thinking: 1},
	} {
		t.Run(want.Model, func(t *testing.T) {
			const decision = `{"text":"ok\n\n🚀"}`
			calls := 0
			h := Host{Transport: acprunnertest.Transport(func(r *http.Request) (*http.Response, error) {
				calls++
				raw, err := io.ReadAll(r.Body)
				if err != nil || r.Method != "POST" || r.GetBody != nil || strings.Contains(string(raw), "cache_control") || strings.Contains(string(raw), "drop-id") ||
					!strings.Contains(string(raw), "question") || !strings.Contains(string(raw), "system") || !strings.Contains(string(raw), `"effort":"high"`) {
					t.Error("unsafe or incomplete outgoing request")
				}
				var body map[string]any
				if json.Unmarshal(raw, &body) != nil || body["model"] != want.Model || body["stream"] != false || body["tools"] != nil {
					t.Error("unexpected generation options")
				}
				if want.Model == acprunnertest.ClaudeModel {
					if r.URL.String() != "https://api.anthropic.com/v1/messages" || r.Header.Get("X-Api-Key") != "test-key" || r.Header.Get("Authorization") != "" || body["max_tokens"] != float64(200) {
						t.Error("wrong Messages request")
					}
				} else if r.URL.String() != "https://api.openai.com/v1/responses" || r.Header.Get("Authorization") != "Bearer test-key" || r.Header.Get("X-Api-Key") != "" || body["max_output_tokens"] != float64(200) || body["store"] != false {
					t.Error("wrong Responses request")
				}
				return acprunnertest.Response(200, acprunnertest.VendorResponse(want.Model, decision)), nil
			})}
			w := httptest.NewRecorder()
			got, err := h.infer(t.Context(), w, "test-key", vendorFixture(want.Model))
			if err != nil || got.Receipt != want || got.Text != decision || calls != 1 || w.Code != 200 || !strings.Contains(w.Body.String(), "🚀") || strings.Contains(w.Body.String(), "upstream-private") {
				t.Fatal("vendor bill, decision or private stream mismatch")
			}
		})
	}
}

func TestACPHostAdaptiveThinking(t *testing.T) {
	in := vendorFixture(acprunnertest.ClaudeModel)
	body, ok := vendorPayload(in)
	thinking, _ := body["thinking"].(map[string]string)
	if !ok || thinking["type"] != "adaptive" {
		t.Fatal("lost the normal claw thinking policy")
	}
	in.Thinking = &api.ThinkingConfig{Type: "off"}
	if body, ok = vendorPayload(in); !ok || body["thinking"] != nil {
		t.Fatal("forced tool needs thinking off")
	}
}

func TestACPHostNoFallbackOnTransportFailure(t *testing.T) {
	for _, status := range []int{0, 200, 302, 307, 429, 503} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			calls := 0
			h := Host{MaxResponseBytes: 10, Transport: acprunnertest.Transport(func(r *http.Request) (*http.Response, error) {
				calls++
				if status == 0 {
					return nil, errors.New("private-failure")
				}
				response := acprunnertest.Response(status, "private-failure")
				response.Header = http.Header{"Location": {"https://example.invalid"}}
				return response, nil
			})}
			w := httptest.NewRecorder()
			got, err := h.infer(t.Context(), w, "test", vendorFixture(acprunnertest.CodexModel))
			if calls != 1 || err == nil || got != (ModelReply{}) || strings.Contains(err.Error(), "private-failure") || w.Body.Len() != 0 || w.Code < 400 {
				t.Fatal("retried or disclosed an upstream failure")
			}
		})
	}
}

func TestACPHostReceiptBeforeDecision(t *testing.T) {
	for _, tc := range []struct {
		model, from, to string
		charged         bool
	}{
		{acprunnertest.ClaudeModel, "end_turn", "max_tokens", true},
		{acprunnertest.ClaudeModel, "end_turn", "tool_use", true},
		{acprunnertest.ClaudeModel, `"type":"text"`, `"type":"tool_use"`, true},
		{acprunnertest.ClaudeModel, `"input_tokens":10`, `"input_tokens":10,"input_tokens":1`, false},
		{acprunnertest.ClaudeModel, `"output_tokens":3`, `"output_tokens":null`, false},
		{acprunnertest.ClaudeModel, `"cache_read_input_tokens":2`, `"cache_read_input_tokens":-1`, false},
		{acprunnertest.CodexModel, "completed", "incomplete", true},
		{acprunnertest.CodexModel, "output_text", "refusal", true},
		{acprunnertest.CodexModel, "final_answer", "commentary", true},
		{acprunnertest.CodexModel, `"type":"reasoning"`, `"type":"function_call"`, true},
		{acprunnertest.CodexModel, `"cached_tokens":2`, `"cached_tokens":12`, false},
		{acprunnertest.CodexModel, `"total_tokens":16`, `"total_tokens":14`, false},
		{acprunnertest.CodexModel, `"reasoning_tokens":1`, `"reasoning_tokens":6`, false},
		{acprunnertest.CodexModel, `"reasoning_tokens":1`, `"reasoning_tokens":5`, true},
		{acprunnertest.CodexModel, `"type":"reasoning"`, `"type":"reasoning","status":"incomplete"`, true},
		{acprunnertest.ClaudeModel, `"output_tokens":3`, `"output_tokens":3,"output_tokens_details":{"thinking_tokens":3}`, true},
		{acprunnertest.CodexModel, "gpt-5.4-2026-03-05", "gpt-5.4-mini", false},
	} {
		t.Run(tc.to, func(t *testing.T) {
			body := strings.Replace(acprunnertest.VendorResponse(tc.model, `{"text":"ok"}`), tc.from, tc.to, 1)
			reply, ok := vendorReply(t.Context(), tc.model, []byte(body))
			if ok != tc.charged || reply.Text != "" || (reply.Output > 0) != tc.charged {
				t.Fatal("wrong receipt or released a decision")
			}
		})
	}
}

func TestACPHostInputIsDataOnly(t *testing.T) {
	for _, messages := range []string{
		`[{"type":"message","role":"user","content":[{"type":"input_image","image_url":"https://example.invalid"}]}]`,
		`[{"type":"message","role":"user","content":[{"type":"input_image","image_url":"data:image/png;base64,invalid"}]}]`,
		`[{"type":"message","role":"user","content":[{"type":"input_file","file_id":"fixture"}]}]`,
		`[{"type":"item_reference","id":"fixture"}]`,
		`[{"type":"function_call_output","role":"user","content":[{"type":"input_text","text":"x"}]}]`,
		`[{"role":"user","content":[{"type":"image","source":{"type":"url","url":"https://example.invalid"}}]}]`,
		`[{"role":"user","content":[{"type":"tool_use"}]}]`,
	} {
		for _, model := range []string{acprunnertest.ClaudeModel, acprunnertest.CodexModel} {
			in := vendorFixture(model)
			in.Messages = json.RawMessage(messages)
			if _, ok := vendorPayload(in); ok {
				t.Fatal("unexpected external reference or tool passed")
			}
		}
	}
	_, data := imageRequest(t, acprunnertest.ClaudeModel, "png")
	for _, tc := range []struct{ model, template string }{
		{acprunnertest.ClaudeModel, `[{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"%s"}}]}]`},
		{acprunnertest.CodexModel, `[{"type":"message","role":"user","content":[{"type":"input_image","image_url":"data:image/png;base64,%s"}]}]`},
	} {
		in := vendorFixture(tc.model)
		in.Messages = json.RawMessage(fmt.Sprintf(tc.template, data[0]))
		if _, ok := vendorPayload(in); !ok {
			t.Fatal("valid inline image refused")
		}
	}
	for _, limits := range []Limits{
		{Model: acprunnertest.CodexModel, MaxTokens: 0},
		{Model: acprunnertest.ClaudeModel, MaxTokens: 42, ReasoningEffort: "xhigh"},
		{Model: acprunnertest.CodexModel, MaxTokens: 42, ReasoningEffort: "max"},
		{Model: acprunnertest.ClaudeModel, MaxTokens: 42, Thinking: &api.ThinkingConfig{Type: "on"}},
		{Model: "other", MaxTokens: 10},
	} {
		if _, ok := generationFields(limits); ok {
			t.Fatal("unsupported generation controls accepted")
		}
	}
}

func TestACPHostCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	started := make(chan struct{})
	h := Host{Transport: acprunnertest.Transport(func(req *http.Request) (*http.Response, error) {
		close(started)
		<-req.Context().Done()
		return nil, req.Context().Err()
	})}
	done := make(chan error, 1)
	go func() {
		_, err := h.infer(ctx, httptest.NewRecorder(), "test", vendorFixture(acprunnertest.ClaudeModel))
		done <- err
	}()
	<-started
	cancel()
	if err := <-done; err == nil {
		t.Fatal("lost upstream cancellation")
	}
}

type partialStream struct{ closed int }

func (*partialStream) Read([]byte) (int, error)    { return 0, io.EOF }
func (*partialStream) Write(p []byte) (int, error) { return len(p), nil }
func (s *partialStream) Close() error              { s.closed++; return nil }

func TestACPPartialLaunchAndHTTPResponse(t *testing.T) {
	stream := new(partialStream)
	released := 0
	p := relayFixture(func(context.Context, Limits) (TurnLaunch, error) {
		return TurnLaunch{Stream: stream, Release: func() { released++ }}, ErrUnsupported
	})
	_, err := p.StreamResponse(t.Context(), api.CreateMessageRequest{Model: probeModel})
	if err == nil || stream.closed != 1 || released != 1 {
		t.Fatal("partial launch was not released exactly once")
	}
	body := new(partialStream)
	h := Host{Transport: acprunnertest.Transport(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 503, Body: body}, ErrIndeterminate
	})}
	if _, err := h.infer(t.Context(), httptest.NewRecorder(), "fixture", vendorFixture(acprunnertest.CodexModel)); err == nil || body.closed != 1 {
		t.Fatal("partial response was not closed exactly once")
	}
}

func TestACPHostNoAttemptOnLocalRefusal(t *testing.T) {
	calls := 0
	h := Host{Transport: acprunnertest.Transport(func(*http.Request) (*http.Response, error) { calls++; return nil, ErrIndeterminate })}
	g := turnGateway{path: "/v1/messages", limits: Limits{Model: acprunnertest.ClaudeModel, MaxTokens: 200}, infer: func(ctx context.Context, w http.ResponseWriter, input ModelInput) (ModelReply, error) {
		return h.infer(ctx, w, "fixture", input)
	}}
	g.arm()
	refused := `{"model":"claude-sonnet-4-6","stream":true,"messages":[{"role":"invalid"}]}`
	if code := serveGate(&g, refused); code != http.StatusBadRequest {
		t.Fatalf("status=%d", code)
	}
	if !g.disarm() || !g.notDispatched() || calls != 0 {
		t.Fatal("gateway entry was mistaken for a vendor attempt")
	}
}
