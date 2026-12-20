package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/backend/credroute"
	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/errtrack"
	"github.com/iterion-cloud/iterion/pkg/store"
)

func TestModelRelayRunnerChecksMarkerBeforeDispatch(t *testing.T) {
	marker := delegate.Envelope{Type: delegate.EnvelopeModelRelayV1}
	task := delegate.IOTask{Model: "acp/test-model"}
	funded := task
	funded.CredentialFunds = map[string]credroute.Spend{"other": {}}
	untrusted := task
	untrusted.WorkspaceTrust = store.RunTrustFork
	for _, tc := range []struct {
		name    string
		markers []delegate.Envelope
		task    delegate.IOTask
	}{
		{"absent", nil, task},
		{"duplicate", []delegate.Envelope{marker, marker}, task},
		{"with ID", []delegate.Envelope{{Type: marker.Type, ID: "private-id"}}, task},
		{"with data", []delegate.Envelope{{Type: marker.Type, Data: json.RawMessage(`{"private-data":true}`)}}, task},
		{"null", []delegate.Envelope{{Type: marker.Type, Data: json.RawMessage("null")}}, task},
		{"another provider", []delegate.Envelope{marker}, delegate.IOTask{Model: "unknown/model"}},
		{"no model", []delegate.Envelope{marker}, delegate.IOTask{Model: "acp/"}},
		{"gateway and relay", []delegate.Envelope{delegate.NewGatewayV1Envelope(), marker}, task},
		{"credential funds", []delegate.Envelope{marker}, funded},
		{"provider override", []delegate.Envelope{marker}, delegate.IOTask{Model: task.Model, ProviderHint: "other"}},
		{"unknown control", []delegate.Envelope{marker, {Type: "private-control"}}, task},
		{"bad task frame", []delegate.Envelope{marker, {Type: delegate.EnvelopeTask, Data: json.RawMessage(`["private-task",{}]`)}}, task},
		{"untrusted", []delegate.Envelope{marker}, untrusted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, earlier, stderr := driveClawRunnerCollecting(t, tc.markers, tc.task)
			if len(earlier) != 0 || !strings.Contains(result.Error, "model relay") || strings.Contains(result.Error+stderr, "private-") {
				t.Fatal("invalid marker was not refused privately before dispatch")
			}
		})
	}
}

func TestModelRelayRunnerDoesNotQuoteInvalidFrame(t *testing.T) {
	var stdout, stderr bytes.Buffer
	err := runClawRunner(t.Context(), strings.NewReader(`{"type":"model_relay_v1","data":"private-diagnostic"`), &stdout, &stderr)
	if err == nil || strings.Contains(err.Error()+stdout.String()+stderr.String(), "private-diagnostic") {
		t.Fatal("invalid frame was not refused privately")
	}
}

// Feed replies through the real dispatcher at the exact write boundary.
type modelRelayWriter func(delegate.Envelope)

func (w modelRelayWriter) Write(b []byte) (int, error) {
	var env delegate.Envelope
	if err := json.Unmarshal(b, &env); err != nil {
		return 0, err
	}
	w(env)
	return len(b), nil
}

func TestModelRelayRunnerSeparateIDs(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	var ids []string
	var d *proxyDispatcher
	d = newProxyDispatcher(strings.NewReader(""), modelRelayWriter(func(env delegate.Envelope) {
		ids = append(ids, env.ID)
		switch env.Type {
		case delegate.EnvelopeModelRequest:
			d.route(delegate.Envelope{Type: delegate.EnvelopeModelReply, ID: env.ID, Data: env.Data})
		case delegate.EnvelopeToolCall:
			reply, _ := delegate.NewToolResultEnvelope(env.ID, "ok", "")
			d.route(reply)
		default:
			t.Fatal("unexpected envelope")
		}
	}))
	const payload = `{"answer":9007199254740993}`
	for range 2 {
		raw, err := d.callModel(ctx, json.RawMessage(payload))
		if err != nil || string(raw) != payload {
			t.Fatalf("model call: %v", err)
		}
		if result, err := d.callTool(ctx, "probe", nil); err != nil || result != "ok" {
			t.Fatalf("tool call: %v", err)
		}
	}
	if !slices.Equal(ids, []string{"model-1", "call-1", "model-2", "call-2"}) {
		t.Fatalf("model and tool IDs must be independent: %v", ids)
	}
}

func TestModelRelayRunnerNoReplay(t *testing.T) {
	for _, tc := range []struct {
		name  string
		reply delegate.Envelope
	}{
		{"refused", delegate.Envelope{Type: delegate.EnvelopeModelReply, ID: "model-1"}},
		{"late marker", delegate.Envelope{Type: delegate.EnvelopeModelRelayV1}},
		{"wrong direction", delegate.Envelope{Type: delegate.EnvelopeModelRequest}},
		{"wrong lane", delegate.Envelope{Type: delegate.EnvelopeToolResult, ID: "model-1", Data: json.RawMessage(`{"private":true}`)}},
		{"wrong sequence", delegate.Envelope{Type: delegate.EnvelopeModelReply, ID: "model-2", Data: json.RawMessage(`{}`)}},
		{"null", delegate.Envelope{Type: delegate.EnvelopeModelReply, ID: "model-1", Data: json.RawMessage("null")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			calls := 0
			var d *proxyDispatcher
			d = newProxyDispatcher(strings.NewReader(""), modelRelayWriter(func(delegate.Envelope) {
				calls++
				d.route(tc.reply)
			}))
			for range 2 {
				if data, err := d.callModel(ctx, json.RawMessage(`{}`)); !errors.Is(err, errModelRelay) || len(data) != 0 {
					t.Fatal("expected a private, terminal model refusal")
				}
			}
			if calls != 1 {
				t.Fatalf("replayed a rejected model request: calls=%d", calls)
			}
		})
	}
}

func TestModelRelayRunnerCancellation(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	writes := make(chan string, 3)
	d := newProxyDispatcher(strings.NewReader(""), modelRelayWriter(func(env delegate.Envelope) { writes <- env.ID }))
	turn, stop := context.WithCancel(ctx)
	defer stop()
	done := make(chan error, 1)
	go func() { _, err := d.callModel(turn, json.RawMessage(`{}`)); done <- err }()
	select {
	case <-writes:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	wait, leave := context.WithCancel(ctx)
	leave()
	if _, err := d.callModel(wait, json.RawMessage(`{}`)); !errors.Is(err, context.Canceled) {
		t.Fatalf("queued request: %v", err)
	}
	stop()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("in-flight request: %v", err)
	}
	d.route(delegate.Envelope{Type: delegate.EnvelopeModelReply, ID: "model-1", Data: json.RawMessage(`{}`)})
	if _, err := d.callModel(ctx, json.RawMessage(`{}`)); !errors.Is(err, errModelRelay) || len(writes) != 0 {
		t.Fatal("late reply permitted another send")
	}
}

func TestModelRelayRunnerAmbiguousEffectCrossesResult(t *testing.T) {
	for _, values := range []delegate.ValueContract{{}, delegate.ExactValueContract()} {
		for _, tc := range []struct {
			err       error
			ambiguous bool
		}{
			{nil, false},
			{errors.New(errtrack.ErrAmbiguousEffect.Error()), false},
			{errors.Join(errors.New("turn failed"), errtrack.ErrAmbiguousEffect), true},
		} {
			ioRes := clawRunnerResult(delegate.Result{Tokens: 13, Values: values}, tc.err)
			for _, r := range []delegate.IOResult{ioRes, oversizedResultFallback(ioRes, delegate.ErrEnvelopeLineTooLong)} {
				frame, err := delegate.NewResultEnvelope(r)
				if err != nil {
					t.Fatal(err)
				}
				got, err := delegate.DecodeIOResult(t.Context(), frame.Data, values)
				if err != nil || got.AmbiguousEffect != tc.ambiguous || got.Tokens != 13 || got.AnnouncesExactValues() != values.Exact() ||
					bytes.Contains(frame.Data, []byte(`"ambiguous_effect":true`)) != tc.ambiguous {
					t.Fatalf("contract=%s ambiguity=%t tokens=%d err=%v", values.String(), got.AmbiguousEffect, got.Tokens, err)
				}
			}
		}
	}
}
