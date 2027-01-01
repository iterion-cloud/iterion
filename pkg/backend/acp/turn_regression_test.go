package acp

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/internal/pricingtest"
	"github.com/iterion-cloud/iterion/pkg/backend/cost"
	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/backend/model"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
	"github.com/iterion-cloud/iterion/pkg/errtrack"
)

func TestMain(m *testing.M) { os.Exit(pricingtest.Run(m.Run)) }

// An early decision requests a real dispatcher effect. The simulated agent
// may withdraw it while session/close is in flight, or lose contact after the
// provider already served it. Observe the actual claw bill and effect count.
func TestTurnThroughClawRejectsStaleDecisionsAndRetainsSpend(t *testing.T) {
	for _, tc := range []struct {
		fault            string
		prompts, effects int32
		billed, unknown  int
		ambiguous        bool
	}{
		{fault: "success", prompts: 2, effects: 1, billed: 2},
		{fault: "over_budget", prompts: 1, billed: 1},
		{fault: "different_title"},
		{fault: "guard_refused"},
		{fault: "guard_lost", prompts: 1, effects: 1, billed: 1},
		{fault: "gateway_late", prompts: 1, ambiguous: true},
		{fault: "gateway_lost", prompts: 1, unknown: 1, ambiguous: true},
		{fault: "gateway_replaced", prompts: 1, billed: 1, ambiguous: true},
		{fault: "gateway_aux", prompts: 1, billed: 1, ambiguous: true},
		{fault: "retracted_decision", prompts: 1, billed: 1, ambiguous: true},
		{fault: "newer_after_idle", prompts: 1, billed: 1, ambiguous: true},
		{fault: "mixed", prompts: 1, billed: 1, ambiguous: true},
		{fault: "malformed", prompts: 1, billed: 1, ambiguous: true},
		{fault: "wrong_case", prompts: 1, billed: 1, ambiguous: true},
		{fault: "dupe_text", prompts: 1, billed: 1, ambiguous: true},
		{fault: "dupe_content", prompts: 1, billed: 1, ambiguous: true},
		{fault: "dupe_kind", prompts: 1, billed: 1, ambiguous: true},
		{fault: "dupe_stop", prompts: 1, billed: 1, ambiguous: true},
		{fault: "dupe_ack", prompts: 1, billed: 1, ambiguous: true},
		{fault: "wrong_case_ack", prompts: 1, billed: 1, ambiguous: true},
		{fault: "other_user", prompts: 1, billed: 1, ambiguous: true},
		{fault: "pre_echo_text", prompts: 1, billed: 1, ambiguous: true},
		{fault: "multiple_decisions", prompts: 1, billed: 1, ambiguous: true},
		{fault: "superseding_refusal", prompts: 1, billed: 1, ambiguous: true},
		{fault: "null_close", prompts: 1, billed: 1, ambiguous: true},
		{fault: "scalar_close", prompts: 1, billed: 1, ambiguous: true},
		{fault: "lost_close", prompts: 1, billed: 1, ambiguous: true},
		{fault: "lost_ack", prompts: 1, billed: 1, ambiguous: true},
		{fault: "rpc_after_echo", prompts: 1, billed: 1, ambiguous: true},
		{fault: "lost_ack_no_receipt", prompts: 1, unknown: 1, ambiguous: true},
		{fault: "no_receipt", prompts: 1, unknown: 1, ambiguous: true},
		{fault: "invalid_decision", prompts: 1, billed: 1},
		{fault: "usage_disagrees", prompts: 1, billed: 1},
		{fault: "usage_wrong_case", prompts: 1, billed: 1},
		{fault: "usage_duplicate", prompts: 1, billed: 1},
		{fault: "oversized_input", prompts: 1, billed: 1},
		{fault: "complete_stream", prompts: 2, effects: 1, billed: 2},
		{fault: "cancel_after_echo", prompts: 1, unknown: 1},
		{fault: "watchdog_after_effect", prompts: 2, effects: 1, billed: 1, unknown: 1, ambiguous: true},
	} {
		t.Run(tc.fault, func(t *testing.T) {
			if tc.fault == "watchdog_after_effect" {
				t.Setenv("ITERION_CLAW_STREAM_COLD_TIMEOUT", "500ms")
			}
			ctx, cancel := context.WithTimeout(t.Context(), 1*time.Minute)
			defer cancel()
			var reservations atomic.Int32
			denied := errors.New("owner unavailable")
			ctx = delegate.WithModelEffectGuard(ctx, func(context.Context) error {
				n := reservations.Add(1)
				if tc.fault == "guard_refused" || tc.fault == "guard_lost" && n > 1 {
					return denied
				}
				return nil
			}, nil)
			probe := &turnProbe{fault: tc.fault, cwd: t.TempDir(), cancel: cancel}
			p := &TurnProvider{Agent: Implementation{Name: "fixture", Version: "1"}, Model: probeModel, Open: probe.open}
			reg := model.NewRegistry()
			reg.Register("acp", func(string) (api.APIClient, error) { return p, nil })
			backend := model.NewClawBackend(reg, model.EventHooks{}, model.RetryPolicy{
				MaxAttempts: 2, MaxAttemptsTransient: 2, BackoffBase: time.Millisecond,
			})
			var effects atomic.Int32
			limit := 3 // Matching the reported output must still permit the tool.
			if tc.fault == "over_budget" || tc.fault == "gateway_replaced" {
				limit = 2
			}
			result, err := backend.Execute(ctx, delegate.Task{
				MaxTokens: limit,
				NodeID:    "test", Model: "acp/" + probeModel, UserPrompt: "run probe",
				HasTools: true, ToolMaxSteps: 3, ToolDefs: []delegate.ToolDef{{
					Name: "probe", Description: "Observe dispatch", InputSchema: json.RawMessage(`{"type":"object","properties":{"value":{"type":"string"}},"required":["value"]}`),
					Execute: func(context.Context, json.RawMessage) (string, error) {
						effects.Add(1)
						if tc.fault == "complete_stream" {
							// The second response arrives as a closed, fully buffered stream.
							// No real provider silence can occur after its first event.
							t.Setenv("ITERION_CLAW_STREAM_IDLE_TIMEOUT", "1ns")
						}
						return "done", nil
					},
				}},
			})
			if tc.fault == "cancel_after_echo" {
				if !errors.Is(err, context.Canceled) || errtrack.IsAmbiguousEffect(err) {
					t.Errorf("cancellation lost: %v", err)
				}
			} else if (err == nil) != (tc.fault == "success" || tc.fault == "complete_stream") || (err == nil && result.Output["text"] != "done") || ctx.Err() != nil {
				t.Errorf("unexpected terminal state: err=%v ctx=%v", err, ctx.Err())
			}
			if tc.fault == "different_title" && reservations.Load() != 0 {
				t.Error("reservation before successful negotiation")
			}
			if (tc.fault == "guard_refused" || tc.fault == "guard_lost") && !errors.Is(err, denied) {
				t.Errorf("missing guard refusal: %v", err)
			}
			var unsupported *delegate.ErrCapabilityUnsupported
			if tc.fault == "over_budget" && !errors.As(err, &unsupported) {
				t.Errorf("missing typed output cap refusal: %T", err)
			}
			if tc.fault == "oversized_input" && !errors.Is(err, model.ErrToolInputTooLarge) {
				t.Errorf("wrong refusal for oversized tool argument: %T", err)
			}
			if tc.ambiguous && !errtrack.IsAmbiguousEffect(err) {
				t.Errorf("lost ambiguous-effect classification: %v", err)
			}
			if probe.prompts.Load() != tc.prompts || effects.Load() != tc.effects {
				t.Errorf("prompts/effects=%d/%d, want %d/%d", probe.prompts.Load(), effects.Load(), tc.prompts, tc.effects)
			}
			if strings.HasPrefix(tc.fault, "gateway_") {
				want := int32(1)
				if tc.fault == "gateway_late" {
					want = 0
				}
				if got := probe.inferences.Load(); got != want {
					t.Errorf("inferences=%d want %d", got, want)
				}
			}
			rate := cost.EstimateUSD(probeModel, 10, 3)
			wantCost := rate * float64(tc.billed)
			if rate <= 0 || result.Tokens != 13*tc.billed || result.UnreportedCalls != tc.unknown || math.Abs(result.CostUSD-wantCost) > 1e-12 {
				t.Errorf("tokens/USD/unreported=%d/%g/%d, want %d/%g/%d", result.Tokens, result.CostUSD, result.UnreportedCalls, 13*tc.billed, wantCost, tc.unknown)
			}
		})
	}
}

const probeModel = "claude-sonnet-4-6"

type turnProbe struct {
	fault, cwd          string
	prompts, inferences atomic.Int32
	cancel              context.CancelFunc
}

func (p *turnProbe) open(_ context.Context, _ Limits) (TurnLaunch, error) {
	client, peer := net.Pipe()
	var gate *turnGateway
	if strings.HasPrefix(p.fault, "gateway_") {
		gate = &turnGateway{path: "/v1/messages", limits: Limits{Model: "pinned"},
			infer: func(context.Context, http.ResponseWriter, ModelInput) (ModelReply, error) {
				p.inferences.Add(1)
				if p.fault == "gateway_lost" {
					return ModelReply{}, ErrIndeterminate
				}
				answer := `{"calls":[{"name":"probe","arguments":{"value":"fixture"}}]}`
				if p.fault == "gateway_replaced" {
					answer = `{"text":"no effect"}`
				}
				if p.fault == "gateway_late" {
					return ModelReply{}, errors.New("inference admitted during close")
				}
				return ModelReply{Receipt: Receipt{Model: probeModel, Input: 10, Output: 3}, Text: answer}, nil
			},
		}
	}
	var server *Conn
	server = NewConn(peer, ConnOptions{Request: func(ctx context.Context, method string, params json.RawMessage) (any, *RPCError) {
		switch method {
		case "initialize":
			return json.RawMessage(`{"protocolVersion":2,"info":{"name":"fixture","version":"1"},"capabilities":{"session":{"title":{},"systemPrompt":{}}}}`), nil
		case "session/set_title":
			if p.fault == "different_title" {
				return map[string]string{"title": "Unexpected"}, nil
			}
			return map[string]string{"title": "Iterion"}, nil
		case "session/prompt":
			if gate != nil && p.fault != "gateway_late" {
				serveGate(gate, sampleRequest)
			}
			return p.prompt(ctx, server)
		case "session/close":
			switch p.fault {
			case "gateway_late":
				if serveGate(gate, sampleRequest) != http.StatusForbidden {
					return nil, &RPCError{Code: -32603}
				}
			case "gateway_aux":
				gate.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, gate.path+"?alternate", strings.NewReader(sampleRequest)))
			case "newer_after_idle":
				_ = update(ctx, server, `{"sessionUpdate":"agent_message","messageId":"new","content":[{"type":"text","text":"{\"text\":\"done\"}"}]}`)
			case "null_close":
				return json.RawMessage("null"), nil
			case "scalar_close":
				return json.RawMessage("false"), nil
			case "lost_close":
				server.fail(ErrClosed)
			case "superseding_refusal":
				_ = update(ctx, server, probeIdle("refusal"))
			case "retracted_decision":
				_ = update(ctx, server, `{"sessionUpdate":"agent_message","messageId":"a","content":null}`)
			}
			return map[string]string{}, nil
		}
		return baseHandler(ctx, method, params)
	}})
	if gate != nil {
		return TurnLaunch{Cwd: p.cwd, Stream: client, gateway: gate, Report: gate.report}, nil
	}
	return TurnLaunch{Cwd: p.cwd, Stream: client, Report: func() (Receipt, error) {
		if p.fault == "cancel_after_echo" || p.fault == "no_receipt" || p.fault == "lost_ack_no_receipt" {
			return Receipt{}, errors.New("no receipt")
		}
		return Receipt{Input: 10, Output: 3, Model: probeModel}, nil
	}}, nil
}

func probeIdle(stop string) string {
	return `{"sessionUpdate":"state_update","state":"idle","stopReason":"` + stop + `","background":[],"usage":{"inputTokens":10,"outputTokens":3,"cachedReadTokens":0,"cachedWriteTokens":0,"totalTokens":13}}`
}

func (p *turnProbe) prompt(ctx context.Context, server *Conn) (any, *RPCError) {
	n := p.prompts.Add(1)
	_ = update(ctx, server, `{"sessionUpdate":"state_update","state":"running","background":[]}`)
	switch p.fault {
	case "success":
		// An empty placeholder may precede the echo. No decision bytes yet.
		_ = update(ctx, server, `{"sessionUpdate":"agent_message","messageId":"a","content":[]}`)
	case "pre_echo_text":
		_ = update(ctx, server, `{"sessionUpdate":"agent_message_chunk","messageId":"a","content":{"type":"text","text":"{"}}`)
	}
	_ = update(ctx, server, `{"sessionUpdate":"user_message","messageId":"u","content":[]}`)
	switch p.fault {
	case "other_user":
		_ = update(ctx, server, `{"sessionUpdate":"user_message","messageId":"u2","content":[{"type":"text","text":"different user"}]}`)
	case "multiple_decisions":
		_ = update(ctx, server, `{"sessionUpdate":"agent_message","messageId":"x","content":[{"type":"text","text":"{\"text\":\"done\"}"}]}`)
	case "lost_ack", "lost_ack_no_receipt":
		server.fail(ErrClosed)
		return nil, nil
	case "cancel_after_echo":
		p.cancel()
		<-ctx.Done()
		return nil, nil
	case "rpc_after_echo":
		return nil, &RPCError{Code: -32603, Message: "failed after acceptance"}
	case "watchdog_after_effect":
		if n == 2 {
			// A fresh attempt would dispatch the same call on prompt 3.
			<-ctx.Done()
			return nil, nil
		}
	}
	answer := `{"text":"done"}`
	if n == 1 || n == 3 {
		answer = `{"calls":[{"name":"probe","arguments":{"value":"fixture"}}]}`
	}
	if p.fault == "oversized_input" {
		// Legal ACP frame, larger than claw’s 10 MiB tool-input limit.
		answer = `{"calls":[{"name":"probe","arguments":{"value":"` + strings.Repeat("x", 10<<20) + `"}}]}`
	}
	if p.fault == "invalid_decision" {
		answer = "invalid"
	}
	p.sendAnswer(ctx, server, answer)
	idle := probeIdle("end_turn")
	switch p.fault {
	case "dupe_stop":
		idle = strings.Replace(idle, `"stopReason":`, `"stopReason":"refusal","stopReason":`, 1)
	case "usage_wrong_case":
		idle = strings.Replace(idle, "inputTokens", "InputTokens", 1)
	case "usage_duplicate":
		idle = strings.Replace(idle, `"inputTokens":10`, `"inputTokens":99,"inputTokens":10`, 1)
	case "usage_disagrees":
		idle = `{"sessionUpdate":"state_update","state":"idle","stopReason":"end_turn","background":[],"usage":{"inputTokens":10,"outputTokens":4,"cachedReadTokens":0,"cachedWriteTokens":0,"totalTokens":14}}`
	}
	_ = update(ctx, server, idle)
	switch p.fault {
	case "dupe_ack":
		return json.RawMessage(`{"messageId":"different","messageId":"u"}`), nil
	case "wrong_case_ack":
		return json.RawMessage(`{"MessageId":"u"}`), nil
	}
	return map[string]string{"messageId": "u"}, nil
}

func (p *turnProbe) sendAnswer(ctx context.Context, server *Conn, answer string) {
	if p.fault == "success" {
		_ = update(ctx, server, `{"sessionUpdate":"agent_message_chunk","messageId":"a","content":{"type":"text","text":"{","_meta":{"id":1}}}`)
	}
	if p.fault == "success" || p.fault == "pre_echo_text" {
		answer = answer[1:]
	}
	msg, _ := json.Marshal(answer)
	block := `{"type":"text","text":` + string(msg) + `}`
	var content string
	switch p.fault {
	case "dupe_content":
		_ = update(ctx, server, `{"sessionUpdate":"agent_message","messageId":"a","content":[{"type":"text","text":"stop"}],"content":[`+block+`]}`)
		return
	case "dupe_kind":
		_ = update(ctx, server, `{"sessionUpdate":"agent_thought","sessionUpdate":"agent_message","messageId":"a","content":[`+block+`]}`)
		return
	case "mixed":
		content = block + `,{"type":"image","data":"AA==","mimeType":"image/png"}`
	case "malformed":
		content = block + `,{"type":"text","text":123}`
	case "wrong_case":
		content = `{"type":"text","Text":` + string(msg) + `}`
	case "dupe_text":
		content = `{"type":"text","text":"stop","text":` + string(msg) + `}`
	default:
		_ = update(ctx, server, `{"sessionUpdate":"agent_message_chunk","messageId":"a","content":`+block+`}`)
		return
	}
	_ = update(ctx, server, `{"sessionUpdate":"agent_message","messageId":"a","content":[`+content+`]}`)
}
