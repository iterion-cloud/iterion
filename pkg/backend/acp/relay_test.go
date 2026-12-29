package acp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
	"github.com/iterion-cloud/iterion/pkg/errtrack"
)

func relayFixture(open func(context.Context, Limits) (TurnLaunch, error)) TurnProvider {
	return TurnProvider{Agent: Implementation{Name: "fixture", Version: "1"}, Model: probeModel, RelayMaxCalls: 1, Open: open}
}

func TestRelayOneDecision(t *testing.T) {
	req, images := imageRequest(t, probeModel, "png")
	req.MaxTokens, req.ReasoningEffort = 3, "high"
	req.System = "unused mirror"
	req.SystemBlocks = []api.ContentBlock{{Type: "text", Text: "first"}, {Type: "text", Text: "second", CacheControl: api.EphemeralCacheControl()}}
	const exact = "9007199254740993"
	req.Messages[1].Content[0].Input = map[string]any{"prior": json.Number(exact)}
	req.Tools = []api.Tool{{Name: "probe", InputSchema: api.InputSchema{Raw: json.RawMessage(
		`{"type":"object","properties":{"next":{"const":9007199254740993}},"required":["next"]}`)}}}
	req.ToolChoice = &api.ToolChoice{Type: "tool", Name: "probe"}
	req.Thinking = &api.ThinkingConfig{Type: "off"}

	client, peer := net.Pipe()
	ready := make(chan *Conn, 1)
	session, prompt := make(chan json.RawMessage, 1), make(chan json.RawMessage, 1)
	conn := NewConn(peer, ConnOptions{Request: func(ctx context.Context, method string, params json.RawMessage) (any, *RPCError) {
		switch method {
		case "initialize":
			return json.RawMessage(`{"protocolVersion":2,"info":{"name":"fixture","version":"1"},"capabilities":{"session":{"title":{},"systemPrompt":{},"prompt":{"image":{}}}}}`), nil
		case "session/new":
			session <- params
		case "session/set_title":
			return map[string]string{"title": "Iterion"}, nil
		case "session/prompt":
			prompt <- params
			server := <-ready
			_ = update(ctx, server, `{"sessionUpdate":"state_update","state":"running","background":[]}`)
			_ = update(ctx, server, `{"sessionUpdate":"user_message","messageId":"u","content":[]}`)
			(&turnProbe{}).sendAnswer(ctx, server, `{"calls":[{"name":"probe","arguments":{"next":9007199254740993}}]}`)
			_ = update(ctx, server, `{"sessionUpdate":"state_update","state":"idle","stopReason":"end_turn","background":[],"usage":{"inputTokens":10,"outputTokens":3,"cachedReadTokens":2,"cachedWriteTokens":4,"thoughtTokens":1,"totalTokens":19}}`)
			return map[string]string{"messageId": "u"}, nil
		case "session/close":
			return struct{}{}, nil
		}
		return baseHandler(ctx, method, params)
	}})
	ready <- conn
	defer conn.Close()
	opens, calls := 0, 0
	p := relayFixture(func(_ context.Context, l Limits) (TurnLaunch, error) {
		opens++
		if l.Model != probeModel || l.MaxTokens != 3 || l.ReasoningEffort != "high" || l.Thinking == nil || *l.Thinking != *req.Thinking {
			t.Fatal("request limits changed before launch")
		}
		return TurnLaunch{Stream: client, Cwd: t.TempDir(), Report: func() (Receipt, error) {
			return Receipt{Model: probeModel, Input: 10, Output: 3, CacheRead: 2, CacheWrite: 4, Thinking: 1}, nil
		}}, nil
	})
	c := NewRelayClient(probeModel, func(ctx context.Context, data json.RawMessage) (json.RawMessage, error) {
		calls++
		reply, bill, err := p.RelayTurn(ctx, data, 4, "high")
		if err != nil || bill != (delegate.RelayUsage{Input: 10, Output: 3, CacheRead: 2, CacheWrite: 4, Thinking: 1}) {
			t.Fatalf("launcher: %v, bill=%+v", err, bill)
		}
		return reply, nil
	})
	if complete, ok := c.(interface{ ReturnsCompleteStream() bool }); !ok || !complete.ReturnsCompleteStream() {
		t.Fatal("relay must return a complete buffered stream")
	}
	ch, err := c.StreamResponse(testContext(t), req)
	if err != nil || calls != 1 || opens != 1 || len(ch) != 6 {
		t.Fatalf("calls=%d opens=%d events=%d err=%v", calls, opens, len(ch), err)
	}
	init := <-session
	if !bytes.Contains(init, []byte(`first\nsecond`)) || bytes.Contains(init, []byte(req.System)) {
		t.Fatal("system blocks lost precedence")
	}
	var params struct{ Prompt []struct{ Text, Data string } }
	if json.Unmarshal(<-prompt, &params) != nil || len(params.Prompt) != 3 || params.Prompt[1].Data != images[0] || params.Prompt[2].Data != images[1] ||
		!strings.Contains(params.Prompt[0].Text, `"prior":`+exact) || !strings.Contains(params.Prompt[0].Text, `"const":`+exact) {
		t.Fatal("history, schema or attachments lost precision in transit")
	}
	start, tool, delta := <-ch, <-ch, <-ch
	<-ch
	stop, done := <-ch, <-ch
	if _, open := <-ch; open || start.InputTokens != 10 || start.CacheReadInputTokens != 2 || start.CacheCreationInputTokens != 4 ||
		tool.ContentBlock.Name != "probe" || tool.ContentBlock.ID != "acp_1" || delta.Delta.PartialJSON != `{"next":9007199254740993}` ||
		stop.StopReason != "tool_use" || stop.Usage.OutputTokens != 3 || stop.Usage.OutputTokensDetails.ThinkingTokens != 1 || done.Type != api.EventMessageStop {
		t.Fatal("incorrect decision or accounting in buffered stream")
	}
}

func TestRelayRequestPolicyBeforeLaunch(t *testing.T) {
	const valid = `{"model":"claude-sonnet-4-6","max_tokens":3,"reasoning_effort":"low","messages":[],"stream":false}`
	for _, tc := range []struct{ name, from, to string }{
		{"disabled", "", ""},
		{"model", probeModel, "other"},
		{"effort", "low", "high"},
		{"zero", ":3", ":0"},
		{"negative", ":3", ":-1"},
		{"above", ":3", ":4"},
		{"stream", "false", "true"},
		{"alias", "max_tokens", "MAX_TOKENS"},
		{"duplicate", "{", `{"max_tokens":3,`},
		{"unknown", "{", `{"native":true,`},
		{"sampling", "{", `{"temperature":0,`},
		{"format", "{", `{"response_format":{"type":"json_object"},`},
		{"ignored", "{", `{"stop":null,`},
		{"thinking", "{", `{"thinking":{"type":"adaptive"},`},
		{"unforced", "{", `{"thinking":{"type":"off"},`},
		{"missing_off", "{", `{"tool_choice":{"type":"any"},`},
		{"budget", "{", `{"tool_choice":{"type":"any"},"thinking":{"type":"off","budget_tokens":2},`},
		{"display", "{", `{"tool_choice":{"type":"tool","name":"probe"},"thinking":{"type":"off","display":"omitted"},`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := relayFixture(func(context.Context, Limits) (TurnLaunch, error) {
				t.Fatal("forbidden request launched an agent")
				return TurnLaunch{}, nil
			})
			if tc.name == "disabled" {
				p.RelayMaxCalls = 0
			}
			data := json.RawMessage(strings.Replace(valid, tc.from, tc.to, 1))
			raw, bill, err := p.RelayTurn(t.Context(), data, 3, "low")
			var unsupported *delegate.ErrCapabilityUnsupported
			var reply relayReply
			if !errors.As(err, &unsupported) || errtrack.IsAmbiguousEffect(err) || bill != (delegate.RelayUsage{}) || !decodeRelay(t.Context(), raw, &reply) ||
				reply.Failure == nil || !reply.Failure.Unsupported || reply.Receipt != nil || reply.Answer != "" {
				t.Fatal("expected a typed, unbilled refusal")
			}
		})
	}
}

func TestRelayFailureAccounting(t *testing.T) {
	const private = "private-fixture-diagnostic"
	for _, tc := range []struct {
		fault                          string
		billed, ambiguous, unsupported bool
	}{
		{"lost_ack", true, true, false},
		{"lost_ack_no_receipt", false, true, false},
		{"over_budget", true, false, true},
		{"usage_disagrees", true, false, false},
		{"invalid_decision", true, false, false},
		{"private", false, false, true},
	} {
		t.Run(tc.fault, func(t *testing.T) {
			probe := &turnProbe{cwd: t.TempDir(), fault: tc.fault}
			p := relayFixture(probe.open)
			req := api.CreateMessageRequest{Model: probeModel, MaxTokens: 3}
			if tc.fault == "private" {
				p.Open = func(context.Context, Limits) (TurnLaunch, error) {
					return TurnLaunch{}, &delegate.ErrCapabilityUnsupported{Backend: "acp", Capability: private}
				}
			}
			if tc.fault == "over_budget" {
				req.MaxTokens = 2
			}
			calls := 0
			c := NewRelayClient(probeModel, func(ctx context.Context, data json.RawMessage) (json.RawMessage, error) {
				calls++
				raw, bill, err := p.RelayTurn(ctx, data, 3, "")
				var unsupported *delegate.ErrCapabilityUnsupported
				var want delegate.RelayUsage
				if tc.billed {
					want.Input, want.Output = 10, 3
				} else if tc.ambiguous {
					want.UnreportedCalls = 1
				}
				if err == nil || errtrack.IsAmbiguousEffect(err) != tc.ambiguous || errors.As(err, &unsupported) != tc.unsupported ||
					len(raw) == 0 || bytes.Contains(raw, []byte(private)) || strings.Contains(err.Error(), private) || bill != want {
					t.Fatalf("unexpected launcher classification or accounting, bill=%+v", bill)
				}
				return raw, nil
			})
			ch, err := c.StreamResponse(testContext(t), req)
			var unsupported *delegate.ErrCapabilityUnsupported
			var failed *failedTurn
			if err == nil || ch != nil || calls != 1 || strings.Contains(err.Error(), private) || errtrack.IsAmbiguousEffect(err) != tc.ambiguous ||
				errors.As(err, &unsupported) != tc.unsupported || errors.As(err, &failed) != tc.billed ||
				(tc.billed && failed.receipt != (Receipt{Model: probeModel, Input: 10, Output: 3})) {
				t.Fatal("runner lost receipt, error classification or single-call contract")
			}
		})
	}
}

func TestRelayInvalidDeliveryIsAmbiguous(t *testing.T) {
	for _, fault := range []string{"transport", "empty", "duplicate", "model", "receipt", "budget", "unoffered", "mixed"} {
		t.Run(fault, func(t *testing.T) {
			calls := 0
			c := NewRelayClient(probeModel, func(context.Context, json.RawMessage) (json.RawMessage, error) {
				calls++
				r := relayReply{Model: probeModel, Answer: `{"text":"done"}`, Receipt: &Receipt{Model: probeModel, Output: 1}}
				switch fault {
				case "transport":
					return nil, errors.New("private-fixture-diagnostic")
				case "empty":
					return nil, nil
				case "duplicate":
					return json.RawMessage(`{"model":"claude-sonnet-4-6","model":"claude-sonnet-4-6","failure":{"unsupported":true,"ambiguous":false}}`), nil
				case "model":
					r.Model = "other"
				case "receipt":
					r.Receipt = nil
				case "budget":
					r.Receipt.Output = 4
				case "unoffered":
					r.Answer = `{"calls":[{"name":"unoffered","arguments":{}}]}`
				case "mixed":
					r.Failure = &relayFailure{}
				}
				return json.Marshal(r)
			})
			ch, err := c.StreamResponse(t.Context(), api.CreateMessageRequest{Model: probeModel, MaxTokens: 3})
			if !errtrack.IsAmbiguousEffect(err) || strings.Contains(err.Error(), "private-fixture-diagnostic") || ch != nil || calls != 1 {
				t.Fatal("lost or malformed reply must fail closed without retry or diagnostics")
			}
		})
	}
}

func TestRelayCancellationAfterSettlement(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	probe := turnProbe{fault: "success", cwd: t.TempDir()}
	p := relayFixture(func(ctx context.Context, l Limits) (TurnLaunch, error) {
		launch, err := probe.open(ctx, l)
		launch.Release = cancel
		return launch, err
	})
	req := api.CreateMessageRequest{Model: probeModel, MaxTokens: 5, Tools: []api.Tool{{Name: "probe", InputSchema: api.InputSchema{Raw: json.RawMessage(`{"type":"object","properties":{"value":{"type":"string"}},"required":["value"]}`)}}}}
	client := NewRelayClient(probeModel, func(_ context.Context, b json.RawMessage) (json.RawMessage, error) {
		reply, bill, err := p.RelayTurn(ctx, b, 5, "")
		if err == nil || bill.Input != 10 || bill.Output != 3 || bill.UnreportedCalls != 0 {
			t.Error("cancellation lost its receipt or released a decision")
		}
		return reply, nil
	})
	// The tool process has not observed the launcher cancellation yet.
	ch, err := client.StreamResponse(t.Context(), req)
	var failed *failedTurn
	if ch != nil || !errors.As(err, &failed) || failed.receipt.Output != 3 {
		t.Error("cancelled decision passed through the relay")
	}
}

func TestRelayRequestLineLimit(t *testing.T) {
	t.Parallel()
	calls := 0
	client := NewRelayClient(probeModel, func(context.Context, json.RawMessage) (json.RawMessage, error) {
		calls++
		return nil, errors.New("unexpected dispatch")
	})
	req := api.CreateMessageRequest{Model: probeModel, MaxTokens: 3, System: "private-marker" + strings.Repeat("<", delegate.MaxEnvelopeLineBytes/6)}
	ch, err := client.StreamResponse(t.Context(), req)
	if !errors.Is(err, delegate.ErrEnvelopeLineTooLong) || strings.Contains(err.Error(), "private-marker") || ch != nil || calls != 0 {
		t.Fatalf("oversized model request: calls=%d err=%v", calls, err)
	}
}
