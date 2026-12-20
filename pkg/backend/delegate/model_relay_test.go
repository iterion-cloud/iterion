package delegate

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/errtrack"
)

func modelRequest(id string) Envelope {
	return Envelope{Type: EnvelopeModelRequest, ID: id, Data: json.RawMessage(`{"n":9007199254740993}`)}
}

func TestModelRelayFIFO(t *testing.T) {
	t.Parallel()
	var order []string
	p := startRelayPeer(t, MultiplexerHandler{
		OnModelRequest: func(_ context.Context, data json.RawMessage) (json.RawMessage, error) {
			order = append(order, "model")
			return data, nil
		},
		OnToolCall: func(_ context.Context, name string, _ json.RawMessage) (string, error) {
			order = append(order, name)
			return "observed", nil
		},
	})
	p.write(modelRequest("model-1"), nil)
	p.write(NewToolCallEnvelope("call-1", "probe", nil))
	p.write(modelRequest("model-2"), nil)
	for _, id := range []string{"model-1", "model-2"} {
		var got json.RawMessage
		p.read(EnvelopeModelReply, id, &got)
		if string(got) != string(modelRequest(id).Data) {
			t.Fatal("model relay changed the payload")
		}
		if id == "model-1" {
			p.read(EnvelopeToolResult, "call-1", &ToolResultData{})
		}
	}
	p.write(NewResultEnvelope(IOResult{}))
	if out := relayAwait(t, p.ctx, p.done, "terminal"); out.err != nil || strings.Join(order, ",") != "model,probe,model" {
		t.Fatalf("order=%v err=%v", order, out.err)
	}
}

func TestModelRelayRejectsWrongSequence(t *testing.T) {
	t.Parallel()
	for _, id := range []string{"", "model-0", "model-1", "model-02", "model-3", "call-2", "private-id"} {
		t.Run(id, func(t *testing.T) {
			var calls atomic.Int32
			p := startRelayPeer(t, MultiplexerHandler{
				OnModelRequest: func(_ context.Context, data json.RawMessage) (json.RawMessage, error) {
					calls.Add(1)
					return data, nil
				},
			})
			p.write(modelRequest("model-1"), nil)
			p.read(EnvelopeModelReply, "model-1", new(json.RawMessage))
			p.write(modelRequest(id), nil)
			out := relayAwait(t, p.ctx, p.done, "sequence refusal")
			if out.err == nil || strings.Contains(out.err.Error(), "private-id") || calls.Load() != 1 {
				t.Fatalf("untrusted sequence reached the handler or was disclosed: calls=%d", calls.Load())
			}
		})
	}
}

func TestModelRelayRefusalIsPrivateAndTerminal(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		handler func(context.Context, json.RawMessage) (json.RawMessage, error)
	}{
		{"unbound", nil},
		{"failure", func(context.Context, json.RawMessage) (json.RawMessage, error) {
			return json.RawMessage(`{"text":"private"}`), errors.New("private")
		}},
		{"malformed reply", func(context.Context, json.RawMessage) (json.RawMessage, error) {
			return json.RawMessage(`{"private":`), nil
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var effects atomic.Int32
			p := startRelayPeer(t, MultiplexerHandler{
				OnModelRequest: tc.handler,
				OnToolCall: func(context.Context, string, json.RawMessage) (string, error) {
					effects.Add(1)
					return "", nil
				},
			})
			p.write(modelRequest("model-1"), nil)
			reply, err := p.recv.Read()
			if err != nil || reply.ID != "model-1" || reply.Type != EnvelopeModelReply || len(reply.Data) != 0 {
				t.Fatal("expected an empty correlated refusal")
			}
			p.write(NewToolCallEnvelope("call-1", "probe", nil))
			out := relayAwait(t, p.ctx, p.done, "refusal")
			if out.err == nil || strings.Contains(out.err.Error(), "private") || effects.Load() != 0 {
				t.Fatal("model refusal disclosed a diagnostic or permitted a later effect")
			}
		})
	}
}

func TestModelRelayCancellationJoinsHandler(t *testing.T) {
	t.Parallel()
	started, stopped := make(chan struct{}), make(chan struct{})
	p := startRelayPeer(t, MultiplexerHandler{OnModelRequest: func(ctx context.Context, _ json.RawMessage) (json.RawMessage, error) {
		close(started)
		<-ctx.Done()
		close(stopped)
		return nil, ctx.Err()
	}})
	p.write(modelRequest("model-1"), nil)
	relayAwait(t, p.ctx, started, "handler")
	p.cancel()
	out := <-p.done
	if !errors.Is(out.err, context.Canceled) {
		t.Fatalf("cancellation lost: %v", out.err)
	}
	select {
	case <-stopped:
	default:
		t.Fatal("mux returned with a model request in flight")
	}
}

func TestModelRelayMalformedFrameIsPrivate(t *testing.T) {
	m := NewMultiplexer(strings.NewReader(`{"private":`), io.Discard, MultiplexerHandler{
		OnModelRequest: func(context.Context, json.RawMessage) (json.RawMessage, error) {
			t.Error("invalid frame dispatched")
			return nil, nil
		},
	})
	_, err := m.Run(t.Context())
	if err == nil || strings.Contains(err.Error(), `"private"`) {
		t.Fatal("model frame leaked into decode diagnostics")
	}
}

func TestModelRelayTerminalReceipt(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		next Envelope
	}{
		{"finish", Envelope{}},
		{"second decision", modelRequest("model-2")},
		{"tool", Envelope{Type: EnvelopeToolCall, ID: "call-1", Data: json.RawMessage(`{"name":"probe"}`)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls, effects, events, captures atomic.Int32
			const receipt = `{"failed":true,"tokens":13}`
			p := startRelayPeer(t, MultiplexerHandler{
				OnModelRequest: func(context.Context, json.RawMessage) (json.RawMessage, error) {
					calls.Add(1)
					return json.RawMessage(receipt), ErrModelRelayTerminal
				},
				OnToolCall: func(context.Context, string, json.RawMessage) (string, error) {
					effects.Add(1)
					return "", nil
				},
				OnEvent:          func(string, map[string]any) { events.Add(1) },
				OnSessionCapture: func(json.RawMessage) { captures.Add(1) },
			})
			p.write(modelRequest("model-1"), nil)
			var got json.RawMessage
			p.read(EnvelopeModelReply, "model-1", &got)
			if string(got) != receipt {
				t.Fatal("terminal receipt was lost")
			}
			p.write(NewEventEnvelope("step", map[string]any{"tokens": 13}))
			p.write(NewSessionCaptureEnvelope(json.RawMessage(`[]`)), nil)
			if tc.next.Type == "" {
				p.write(NewResultEnvelope(IOResult{Tokens: 13}))
			} else {
				p.write(tc.next, nil)
			}
			out := relayAwait(t, p.ctx, p.done, "terminal receipt")
			if tc.next.Type == "" && (out.err != nil || out.result.Tokens != 13) {
				t.Fatalf("final result lost: %v", out.err)
			}
			if tc.next.Type != "" && out.err == nil {
				t.Error("accepted a request after a terminal receipt")
			}
			if calls.Load() != 1 || effects.Load() != 0 || events.Load() != 1 || captures.Load() != 1 {
				t.Fatalf("calls=%d effects=%d events=%d captures=%d", calls.Load(), effects.Load(), events.Load(), captures.Load())
			}
		})
	}
}

// A tool submitted concurrently with a model call can already be in the
// FIFO when that call returns a terminal receipt. Its caller is waiting
// for a reply, so waiting for another inbound frame would deadlock.
func TestModelRelayRefusesAlreadyQueuedEffects(t *testing.T) {
	t.Parallel()
	release, queued := make(chan struct{}), make(chan struct{})
	var effects atomic.Int32
	p := startRelayPeer(t, MultiplexerHandler{
		OnModelRequest: func(ctx context.Context, data json.RawMessage) (json.RawMessage, error) {
			select {
			case <-release:
				return data, ErrModelRelayTerminal
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		},
		OnToolCall: func(context.Context, string, json.RawMessage) (string, error) {
			effects.Add(1)
			return "", nil
		},
		OnEvent: func(string, map[string]any) { close(queued) },
	})
	p.write(modelRequest("model-1"), nil)
	p.write(NewToolCallEnvelope("call-1", "probe", nil))
	p.write(NewEventEnvelope("queued", nil))
	relayAwait(t, p.ctx, queued, "FIFO insertion")
	close(release)
	p.read(EnvelopeModelReply, "model-1", new(json.RawMessage))
	out := relayAwait(t, p.ctx, p.done, "refusal of queued call")
	if out.err == nil || effects.Load() != 0 {
		t.Fatal("terminal receipt did not stop the queued effect")
	}
}

func TestModelRelayAmbiguousLauncherEffectStopsTheFIFO(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                   string
		permission, disconnect bool
	}{
		{"tool", false, false},
		{"approval", true, false},
		{"tool and EOF", false, true},
		{"approval and EOF", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			started, queued, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
			var calls atomic.Int32
			effect := func(ctx context.Context) error {
				if calls.Add(1) != 1 {
					return nil
				}
				close(started)
				select {
				case <-release:
				case <-ctx.Done():
				}
				return errors.Join(&ErrAskUser{Question: "private-question"}, errtrack.ErrAmbiguousEffect)
			}
			p := startRelayPeer(t, MultiplexerHandler{
				OnToolCall: func(ctx context.Context, _ string, _ json.RawMessage) (string, error) {
					return "private-output", effect(ctx)
				},
				OnPermissionAsk: func(ctx context.Context, _ PermissionAskData) (PermissionDecisionData, error) {
					return PermissionDecisionData{}, effect(ctx)
				},
				OnEvent: func(string, map[string]any) { close(queued) },
			})
			if tc.permission {
				p.write(NewPermissionAskEnvelope("approval-1", PermissionAskData{ToolName: "mcp__fixture__write", Input: json.RawMessage(`{}`)}))
			} else {
				p.write(NewToolCallEnvelope("call-1", "mcp__fixture__write", nil))
			}
			relayAwait(t, p.ctx, started, "launcher effect")
			p.write(NewToolCallEnvelope("call-2", "next", nil))
			p.write(NewEventEnvelope("queued", nil))
			relayAwait(t, p.ctx, queued, "second call queued")
			if tc.disconnect {
				_ = p.stdout.Close()
			} else {
				close(release)
			}
			if _, err := p.recv.Read(); !errors.Is(err, io.EOF) {
				t.Fatal("an indeterminate effect must not produce an ordinary reply")
			}
			out := relayAwait(t, p.ctx, p.done, "terminal ambiguity")
			if !errtrack.IsAmbiguousEffect(out.err) || strings.Contains(out.err.Error(), "private-") || calls.Load() != 1 {
				t.Fatalf("lost the terminal ambiguity, exposed a diagnostic or executed the queued tool: calls=%d", calls.Load())
			}
		})
	}
}

func TestModelRelayRefusesToolOnReservedID(t *testing.T) {
	t.Parallel()
	p := startRelayPeer(t, MultiplexerHandler{
		OnModelRequest: func(context.Context, json.RawMessage) (json.RawMessage, error) {
			t.Error("cross-channel traffic reached the model")
			return nil, nil
		},
		OnToolCall: func(context.Context, string, json.RawMessage) (string, error) {
			t.Error("model correlation ID admitted to tool dispatch")
			return "", nil
		},
	})
	p.write(NewToolCallEnvelope("model-1", "probe", nil))
	if out := relayAwait(t, p.ctx, p.done, "reserved ID refusal"); out.err == nil {
		t.Fatal("model ID accepted for an unrelated side effect")
	}
}
