package delegate

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/errtrack"
)

// inboxStub is an InboxServer a test scripts.
type inboxStub struct {
	serve func(context.Context, Envelope) (Envelope, error)
	owed  atomic.Bool
}

func (s *inboxStub) ServeInbox(ctx context.Context, env Envelope) (Envelope, error) {
	return s.serve(ctx, env)
}
func (s *inboxStub) InboxOwed() bool { return s.owed.Load() }

func emptyDrain(_ context.Context, e Envelope) (Envelope, error) {
	return InboxEnvelope(EnvelopeInboxDrainResult, e.ID, InboxReply{Complete: true})
}

// relayEnds sends the runner's result and returns what the relay made of it.
func (p *relayPeer) relayEnds(result IOResult) relayOutcome {
	p.t.Helper()
	p.write(NewResultEnvelope(result))
	return relayAwait(p.t, p.ctx, p.done, "terminal")
}

func TestInboxRelayIndependentLane(t *testing.T) {
	t.Parallel()
	entered, release := make(chan struct{}), make(chan struct{})
	p := startRelayPeer(t, MultiplexerHandler{
		Inbox: &inboxStub{serve: func(ctx context.Context, e Envelope) (Envelope, error) {
			close(entered)
			select {
			case <-ctx.Done():
				return Envelope{}, ctx.Err()
			case <-release:
			}
			return emptyDrain(ctx, e)
		}},
		OnModelRequest: func(_ context.Context, b json.RawMessage) (json.RawMessage, error) { return b, nil },
		OnPermissionAsk: func(context.Context, PermissionAskData) (PermissionDecisionData, error) {
			return PermissionDecisionData{Decision: "allow"}, nil
		},
	})
	p.write(InboxEnvelope(EnvelopeInboxDrain, "inbox-drain-1", InboxRequest{}))
	relayAwait(t, p.ctx, entered, "inbox worker")
	p.write(NewPermissionAskEnvelope("approval", PermissionAskData{}))
	p.write(modelRequest("model-1"), nil)
	var decision PermissionDecisionData
	p.read(EnvelopePermissionDecision, "approval", &decision)
	if decision.Decision != "allow" {
		t.Fatal(decision)
	}
	p.read(EnvelopeModelReply, "model-1", new(json.RawMessage))
	close(release)
	p.read(EnvelopeInboxDrainResult, "inbox-drain-1", new(InboxReply))
	if out := p.relayEnds(IOResult{}); out.err != nil {
		t.Fatal(out.err)
	}
}

func TestInboxRelayStalledWriteExpires(t *testing.T) {
	t.Parallel()
	p := startRelayPeer(t, MultiplexerHandler{Inbox: &inboxStub{serve: emptyDrain}},
		func(m *Multiplexer) { m.SetReplyDrainTimeout(100 * time.Millisecond) })
	p.write(InboxEnvelope(EnvelopeInboxDrain, "inbox-drain-1", InboxRequest{}))
	relayAwait(t, p.ctx, p.writing, "blocked reply")
	out := relayAwait(t, p.ctx, p.done, "transport stop")
	if out.err == nil || !strings.Contains(out.err.Error(), "inbox reply write deadline") {
		t.Fatalf("blocked write: %v", out.err)
	}
}

// A store slower than the runner's retry sees one request, and the runner one
// reply: the repeats join it. A repeat of an answered request is served
// again, and one whose contents changed ends the crossing.
func TestInboxRelayRepeatsJoinTheRequestInFlight(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	var served atomic.Int32
	p := startRelayPeer(t, MultiplexerHandler{Inbox: &inboxStub{serve: func(ctx context.Context, e Envelope) (Envelope, error) {
		served.Add(1)
		<-release
		return emptyDrain(ctx, e)
	}}})
	for range 3 * multiplexerPendingCalls {
		p.write(InboxEnvelope(EnvelopeInboxDrain, "inbox-drain-1", InboxRequest{}))
	}
	// An event is handled in wire order: the repeats before it are read.
	p.write(NewEventEnvelope("probe", nil))
	close(release)
	p.read(EnvelopeInboxDrainResult, "inbox-drain-1", new(InboxReply))
	if n := served.Load(); n != 1 {
		t.Fatalf("one request served %d times", n)
	}
	p.write(InboxEnvelope(EnvelopeInboxDrain, "inbox-drain-1", InboxRequest{}))
	p.read(EnvelopeInboxDrainResult, "inbox-drain-1", new(InboxReply))
	if n := served.Load(); n != 2 {
		t.Fatalf("a lost reply was not served again: %d", n)
	}
}

func TestInboxRelayRefusesChangedRepeat(t *testing.T) {
	t.Parallel()
	p := startRelayPeer(t, MultiplexerHandler{Inbox: &inboxStub{serve: func(ctx context.Context, _ Envelope) (Envelope, error) {
		<-ctx.Done()
		return Envelope{}, ErrInboxUnanswered
	}}})
	p.write(InboxEnvelope(EnvelopeInboxDrain, "inbox-drain-1", InboxRequest{}))
	p.write(InboxEnvelope(EnvelopeInboxDrain, "inbox-drain-1", InboxRequest{After: "inbox-drain-0"}))
	if out := relayAwait(t, p.ctx, p.done, "refusal"); out.err == nil || !strings.Contains(out.err.Error(), "changed under its ID") {
		t.Fatalf("changed repeat: %v", out.err)
	}
}

// A request the launcher refuses, for a run it lost or a message it never
// handed out, ends the crossing on that cause: no reply would be true.
func TestInboxRelayRefusalEndsTheCrossing(t *testing.T) {
	t.Parallel()
	lost := errors.New("run changed owner")
	p := startRelayPeer(t, MultiplexerHandler{Inbox: &inboxStub{serve: func(context.Context, Envelope) (Envelope, error) {
		return Envelope{}, lost
	}}})
	p.write(InboxEnvelope(EnvelopeInboxDrain, "inbox-drain-1", InboxRequest{}))
	if out := relayAwait(t, p.ctx, p.done, "refusal"); !errors.Is(out.err, lost) {
		t.Fatalf("refused request: %v", out.err)
	}
}

// An unanswered request costs the runner a repeat, never the crossing.
func TestInboxRelayUnansweredRequestIsRepeated(t *testing.T) {
	t.Parallel()
	var served atomic.Int32
	refused := make(chan struct{})
	p := startRelayPeer(t, MultiplexerHandler{Inbox: &inboxStub{serve: func(ctx context.Context, e Envelope) (Envelope, error) {
		if served.Add(1) == 1 {
			close(refused)
			return Envelope{}, errors.Join(ErrInboxUnanswered, errors.New("store unavailable"))
		}
		return emptyDrain(ctx, e)
	}}})
	p.write(InboxEnvelope(EnvelopeInboxDrain, "inbox-drain-1", InboxRequest{}))
	relayAwait(t, p.ctx, refused, "first attempt")
	replies := make(chan string, 64)
	go func() {
		for {
			env, err := p.recv.Read()
			if err != nil {
				return
			}
			replies <- env.ID
		}
	}()
	// A repeat can still join the attempt that is ending, so the runner
	// sends another.
	for answered := false; !answered; {
		p.write(InboxEnvelope(EnvelopeInboxDrain, "inbox-drain-1", InboxRequest{}))
		select {
		case id := <-replies:
			answered = id == "inbox-drain-1"
		case <-time.After(20 * time.Millisecond):
		}
	}
	if out := p.relayEnds(IOResult{}); out.err != nil {
		t.Fatal(out.err)
	}
}

// A result does not depend on an inbox request the runner gave up on.
func TestInboxRelayResultLeavesInboxRequestBehind(t *testing.T) {
	t.Parallel()
	entered := make(chan struct{})
	p := startRelayPeer(t, MultiplexerHandler{Inbox: &inboxStub{serve: func(ctx context.Context, _ Envelope) (Envelope, error) {
		close(entered)
		<-ctx.Done()
		return Envelope{}, ErrInboxUnanswered
	}}})
	p.write(InboxEnvelope(EnvelopeInboxDrain, "inbox-drain-1", InboxRequest{}))
	relayAwait(t, p.ctx, entered, "drain")
	if out := p.relayEnds(IOResult{Tokens: 7}); out.err != nil || out.result.Tokens != 7 {
		t.Fatalf("result: %+v %v", out.result, out.err)
	}
}

// The end of generation leaves the transport open while the inbox owes a
// settlement: the acknowledgement is served, a request sent before the runner
// read its stop is not, and the runner's own account comes back.
func TestInboxRelayStopSettlesWhatIsOwed(t *testing.T) {
	t.Parallel()
	generation, cancel := context.WithCancel(t.Context())
	defer cancel()
	inbox := &inboxStub{}
	inbox.owed.Store(true)
	inbox.serve = func(ctx context.Context, e Envelope) (Envelope, error) {
		if err := ctx.Err(); err != nil {
			return Envelope{}, errors.Join(ErrInboxUnanswered, err)
		}
		inbox.owed.Store(false)
		return InboxEnvelope(EnvelopeInboxAckResult, e.ID, InboxReply{Complete: true})
	}
	p := startGenerationPeer(t, generation, MultiplexerHandler{Inbox: inbox, OnToolCall: func(context.Context, string, json.RawMessage) (string, error) {
		t.Error("a tool ran after the stop")
		return "", nil
	}})
	cancel()
	p.readStop()
	p.write(NewToolCallEnvelope("call-1", "write", nil))
	p.write(InboxEnvelope(EnvelopeInboxDrain, "inbox-drain-1", InboxRequest{}))
	p.write(InboxEnvelope(EnvelopeInboxAck, "inbox-ack-2", InboxRequest{IDs: []string{"one"}}))
	p.read(EnvelopeInboxAckResult, "inbox-ack-2", new(InboxReply))
	if out := p.relayEnds(IOResult{Tokens: 7, Error: "stopped"}); out.err != nil || out.result.Tokens != 7 {
		t.Fatalf("the runner's account: %+v %v", out.result, out.err)
	}
}

// A launcher call still queued when the node stops never runs: the relay
// outlives the node only to settle its messages.
func TestInboxRelayStopDropsQueuedCalls(t *testing.T) {
	t.Parallel()
	generation, cancel := context.WithCancel(t.Context())
	defer cancel()
	inbox := &inboxStub{serve: emptyDrain}
	inbox.owed.Store(true)
	entered, queued := make(chan struct{}), make(chan struct{})
	p := startGenerationPeer(t, generation, MultiplexerHandler{
		Inbox: inbox,
		OnToolCall: func(ctx context.Context, name string, _ json.RawMessage) (string, error) {
			if name != "first" {
				t.Error("a queued tool ran after the stop")
				return "", nil
			}
			close(entered)
			<-ctx.Done()
			return "", ctx.Err()
		},
		OnEvent: func(string, map[string]any) { close(queued) },
	})
	p.write(NewToolCallEnvelope("call-1", "first", nil))
	p.write(NewToolCallEnvelope("call-2", "second", nil))
	p.write(NewEventEnvelope("queued", nil))
	relayAwait(t, p.ctx, entered, "first call")
	relayAwait(t, p.ctx, queued, "second call queued")
	cancel()
	// The stop and the first call's answer come in either order.
	for range 2 {
		if _, err := p.recv.Read(); err != nil {
			t.Fatal(err)
		}
	}
	if out := p.relayEnds(IOResult{Error: "stopped"}); out.err != nil {
		t.Fatalf("the runner's account: %v", out.err)
	}
}

func (p *relayPeer) readStop() {
	p.t.Helper()
	if env, err := p.recv.Read(); err != nil || env.Type != EnvelopeCancelGeneration {
		p.t.Fatalf("want the stop, got %q %v", env.Type, err)
	}
}

// Nothing owed: the node's end is the relay's, with its cause, whatever the
// runner does. Owed and never settled: the grace bounds the wait.
func TestInboxRelayStopIsBounded(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		owed  bool
		inbox bool
		grace time.Duration
	}{
		{"nothing owed", false, true, time.Hour},
		{"grace ended", true, true, 50 * time.Millisecond},
		{"no inbox", false, false, time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cause := errors.New("the node's own cause")
			generation, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			var handler MultiplexerHandler
			if tc.inbox {
				inbox := &inboxStub{serve: emptyDrain}
				inbox.owed.Store(tc.owed)
				handler.Inbox = inbox
			}
			p := startGenerationPeer(t, generation, handler, func(m *Multiplexer) { m.inboxGrace = tc.grace })
			cancel(cause)
			if tc.owed {
				p.readStop()
			}
			if out := relayAwait(t, p.ctx, p.done, "stop"); !errors.Is(out.err, cause) {
				t.Fatalf("stop: %v", out.err)
			}
		})
	}
}

// A launcher call that fails the relay ends the turn, but the model calls
// before it carried their messages: the runner settles them, and nothing it
// reports replaces the verdict. An effect the runner lost itself joins it.
func TestInboxRelayFailedCallSettlesBeforeItStops(t *testing.T) {
	t.Parallel()
	lostEffect := MultiplexerHandler{OnToolCall: func(context.Context, string, json.RawMessage) (string, error) {
		return "", errtrack.ErrAmbiguousEffect
	}}
	oversized := MultiplexerHandler{OnAskUser: func(context.Context, AskUserData) (map[string]string, error) {
		return map[string]string{"q": strings.Repeat("x", MaxEnvelopeLineBytes)}, nil
	}}
	tool, err := NewToolCallEnvelope("call-1", "write", nil)
	if err != nil {
		t.Fatal(err)
	}
	ask := Envelope{Type: EnvelopeAskUser, ID: "ask-1", Data: json.RawMessage(`{}`)}
	for _, tc := range []struct {
		name      string
		handler   MultiplexerHandler
		call      Envelope
		answer    IOResult
		want      error
		ambiguous bool
	}{
		{"launcher lost an effect", lostEffect, tool, IOResult{Tokens: 7}, errtrack.ErrAmbiguousEffect, true},
		{"runner lost one too", oversized, ask, IOResult{Tokens: 7, AmbiguousEffect: true}, ErrEnvelopeLineTooLong, true},
		{"no effect lost", oversized, ask, IOResult{Tokens: 7}, ErrEnvelopeLineTooLong, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			inbox := &inboxStub{serve: func(_ context.Context, e Envelope) (Envelope, error) {
				return InboxEnvelope(EnvelopeInboxAckResult, e.ID, InboxReply{Complete: true})
			}}
			inbox.owed.Store(true)
			tc.handler.Inbox = inbox
			p := startRelayPeer(t, tc.handler)
			p.write(tc.call, nil)
			p.readStop()
			p.write(InboxEnvelope(EnvelopeInboxAck, "inbox-ack-1", InboxRequest{IDs: []string{"one"}}))
			p.read(EnvelopeInboxAckResult, "inbox-ack-1", new(InboxReply))
			out := p.relayEnds(tc.answer)
			if !errors.Is(out.err, tc.want) || errtrack.IsAmbiguousEffect(out.err) != tc.ambiguous || out.result.Tokens != 0 {
				t.Fatalf("verdict: %+v %v", out.result, out.err)
			}
		})
	}
}

// A stop that catches a launcher tool in flight keeps both accounts: the
// runner's result and the effect the tool could not settle.
func TestInboxRelayStopKeepsBothAccounts(t *testing.T) {
	t.Parallel()
	generation, cancel := context.WithCancel(t.Context())
	defer cancel()
	inbox := &inboxStub{serve: emptyDrain}
	inbox.owed.Store(true)
	entered := make(chan struct{})
	p := startGenerationPeer(t, generation, MultiplexerHandler{Inbox: inbox, OnToolCall: func(ctx context.Context, _ string, _ json.RawMessage) (string, error) {
		close(entered)
		<-ctx.Done()
		return "", errtrack.ErrAmbiguousEffect
	}})
	p.write(NewToolCallEnvelope("call-1", "write", nil))
	relayAwait(t, p.ctx, entered, "tool")
	cancel()
	p.readStop()
	if out := p.relayEnds(IOResult{Tokens: 7}); out.result.Tokens != 7 || !errtrack.IsAmbiguousEffect(out.err) || strings.Contains(out.err.Error(), "unanswered") {
		t.Fatalf("accounts: %+v %v", out.result, out.err)
	}
}

// A runner that ends without reading its last inbox reply still left its
// result in the pipe.
func TestInboxRelayReadsTheResultPastAFailedReply(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	served := make(chan struct{})
	p := startRelayPeer(t, MultiplexerHandler{Inbox: &inboxStub{serve: func(ctx context.Context, e Envelope) (Envelope, error) {
		<-release
		defer close(served)
		return emptyDrain(ctx, e)
	}}}, func(m *Multiplexer) { m.SetReplyDrainTimeout(time.Minute) })
	p.write(InboxEnvelope(EnvelopeInboxDrain, "inbox-drain-1", InboxRequest{}))
	_ = p.stdin.Close()
	close(release)
	relayAwait(t, p.ctx, served, "drain")
	relayAwait(t, p.ctx, p.writing, "failed reply")
	select {
	case out := <-p.done:
		t.Fatalf("the failed reply hid the result: %v", out.err)
	case <-time.After(50 * time.Millisecond):
	}
	if out := p.relayEnds(IOResult{Tokens: 7}); out.err != nil || out.result.Tokens != 7 {
		t.Fatalf("result: %+v %v", out.result, out.err)
	}
}

func TestInboxRelayRefusesWhatWasNotNegotiated(t *testing.T) {
	t.Parallel()
	p := startRelayPeer(t, MultiplexerHandler{})
	p.write(InboxEnvelope(EnvelopeInboxDrain, "inbox-drain-1", InboxRequest{}))
	if out := relayAwait(t, p.ctx, p.done, "refusal"); out.err == nil || !strings.Contains(out.err.Error(), "not negotiated") {
		t.Fatalf("unnegotiated request: %v", out.err)
	}
}

// A request is cancelled when its budget ends, by a cancellation: a store
// client may take a context deadline as leave to retry until then.
func TestInboxLaneBudget(t *testing.T) {
	t.Parallel()
	for _, budget := range []time.Duration{-time.Second, 20 * time.Millisecond} {
		attempts := make(chan error, 1)
		lane := newInboxLane(&inboxStub{serve: func(ctx context.Context, _ Envelope) (Envelope, error) {
			if _, ok := ctx.Deadline(); ok {
				t.Error("the store reads a deadline")
			}
			select {
			case <-ctx.Done():
				attempts <- nil
			case <-time.After(time.Second):
				attempts <- errors.New("still running past its budget")
			}
			return Envelope{}, ErrInboxUnanswered
		}}, func(Envelope) { t.Error("an unanswered request got a reply") })
		ctx, stop := context.WithCancel(t.Context())
		ended := make(chan error, 1)
		go func() { ended <- lane.serve(ctx, ctx) }()
		lane.jobs <- inboxJob{Envelope{Type: EnvelopeInboxAck, ID: "inbox-ack-1"}, time.Now().Add(budget)}
		if err := <-attempts; err != nil {
			t.Fatalf("budget %s: %v", budget, err)
		}
		stop()
		if err := <-ended; err != nil {
			t.Fatal(err)
		}
	}
}

// A refused model call ends the turn's effects, not the settlement of the
// messages its earlier calls carried.
func TestInboxRelaySettlesAfterModelRefusal(t *testing.T) {
	t.Parallel()
	refused := make(chan struct{})
	p := startRelayPeer(t, MultiplexerHandler{
		Inbox: &inboxStub{serve: func(ctx context.Context, e Envelope) (Envelope, error) {
			if e.Type == EnvelopeInboxDrain {
				<-ctx.Done()
				close(refused)
				return Envelope{}, ErrInboxUnanswered
			}
			if err := ctx.Err(); err != nil {
				return Envelope{}, errors.Join(ErrInboxUnanswered, err)
			}
			return InboxEnvelope(EnvelopeInboxAckResult, e.ID, InboxReply{Complete: true})
		}},
		OnModelRequest: func(context.Context, json.RawMessage) (json.RawMessage, error) { return nil, ErrModelRelayTerminal },
	})
	p.write(InboxEnvelope(EnvelopeInboxDrain, "inbox-drain-2", InboxRequest{}))
	p.write(modelRequest("model-1"), nil)
	if env, err := p.recv.Read(); err != nil || env.Type != EnvelopeModelReply {
		t.Fatalf("refusal: %v %v", env.Type, err)
	}
	relayAwait(t, p.ctx, refused, "end of the turn's effects")
	p.write(InboxEnvelope(EnvelopeInboxAck, "inbox-ack-1", InboxRequest{IDs: []string{"one"}}))
	p.read(EnvelopeInboxAckResult, "inbox-ack-1", new(InboxReply))
	if out := p.relayEnds(IOResult{Error: "refused"}); out.err != nil {
		t.Fatal(out.err)
	}
}

// A call the launcher can no longer serve, its model call refused, still
// leaves the runner the time to settle: a node that lives fails on that call,
// a node that stopped before it drops it.
func TestInboxRelaySettlesPastACallAfterARefusal(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name          string
		stopped       bool // the refused call is the node's stop
		early, failed bool // the late call was sent before the refusal
	}{
		{name: "node stopped", stopped: true},
		{name: "node stopped, call queued", stopped: true, early: true},
		{name: "node alive", failed: true},
		{name: "node alive, call queued", early: true, failed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			generation, cancel := context.WithCancel(t.Context())
			defer cancel()
			inbox := &inboxStub{serve: func(_ context.Context, e Envelope) (Envelope, error) {
				return InboxEnvelope(EnvelopeInboxAckResult, e.ID, InboxReply{Complete: true})
			}}
			inbox.owed.Store(true)
			entered, refuse, queued := make(chan struct{}), make(chan struct{}), make(chan struct{})
			p := startGenerationPeer(t, generation, MultiplexerHandler{
				Inbox: inbox,
				OnModelRequest: func(ctx context.Context, _ json.RawMessage) (json.RawMessage, error) {
					close(entered)
					select {
					case <-refuse:
					case <-ctx.Done():
					}
					return nil, ErrModelRelayTerminal
				},
				OnToolCall: func(context.Context, string, json.RawMessage) (string, error) {
					t.Error("a tool ran after the refusal")
					return "", nil
				},
				OnEvent: func(string, map[string]any) { close(queued) },
			})
			p.write(modelRequest("model-1"), nil)
			relayAwait(t, p.ctx, entered, "model call")
			if tc.early {
				p.write(NewToolCallEnvelope("call-1", "late", nil))
			}
			p.write(NewEventEnvelope("queued", nil))
			relayAwait(t, p.ctx, queued, "what the runner sent before the refusal")
			if tc.stopped {
				cancel()
			} else {
				close(refuse)
			}
			got := map[EnvelopeType]bool{}
			read := func() {
				env, err := p.recv.Read()
				if err != nil {
					t.Fatal(err)
				}
				got[env.Type] = true
			}
			read()
			if tc.stopped || tc.early {
				read()
			}
			if !tc.early {
				p.write(NewToolCallEnvelope("call-1", "late", nil))
			}
			if !tc.stopped && !tc.early {
				read()
			}
			if !got[EnvelopeModelReply] || !got[EnvelopeCancelGeneration] {
				t.Fatalf("the runner read %v", got)
			}
			p.write(InboxEnvelope(EnvelopeInboxAck, "inbox-ack-1", InboxRequest{IDs: []string{"one"}}))
			p.read(EnvelopeInboxAckResult, "inbox-ack-1", new(InboxReply))
			out := p.relayEnds(IOResult{Error: "stopped"})
			if failed := out.err != nil && strings.Contains(out.err.Error(), "request after model relay refusal"); failed != tc.failed || !failed && out.err != nil {
				t.Fatalf("verdict: %+v %v", out.result, out.err)
			}
		})
	}
}

// A call cut by the relay's own failure adds its lost effect to that failure
// and never replaces it.
func TestInboxRelayKeepsItsFirstFailure(t *testing.T) {
	t.Parallel()
	broken := errors.New("the inbox refused the request")
	entered := make(chan struct{})
	p := startRelayPeer(t, MultiplexerHandler{
		Inbox: &inboxStub{serve: func(context.Context, Envelope) (Envelope, error) { return Envelope{}, broken }},
		OnToolCall: func(ctx context.Context, _ string, _ json.RawMessage) (string, error) {
			close(entered)
			<-ctx.Done()
			return "", errtrack.ErrAmbiguousEffect
		},
	})
	p.write(NewToolCallEnvelope("call-1", "write", nil))
	relayAwait(t, p.ctx, entered, "tool call")
	p.write(InboxEnvelope(EnvelopeInboxDrain, "inbox-drain-1", InboxRequest{}))
	if out := relayAwait(t, p.ctx, p.done, "the end"); !errors.Is(out.err, broken) || !errtrack.IsAmbiguousEffect(out.err) {
		t.Fatalf("verdict: %v", out.err)
	}
}

// The negotiation decides one thing, whether the crossing has an inbox. What
// it read instead of an announcement still reaches Run.
func TestNegotiateInbox(t *testing.T) {
	t.Parallel()
	announce := `{"type":"runner_capabilities","data":["later_v9","inbox_relay_v1"]}` + "\n"
	result, err := NewResultEnvelope(IOResult{Tokens: 7})
	if err != nil {
		t.Fatal(err)
	}
	line, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	answer := string(line) + "\n"
	for _, tc := range []struct {
		name, first, later string
		enabled            bool
		wait               time.Duration
		runErr             string
		ended              bool
	}{
		{name: "announced", first: announce, later: answer, enabled: true, wait: time.Minute},
		{name: "announced late", later: announce + answer, wait: 20 * time.Millisecond},
		{name: "disabled", first: announce, later: answer},
		{name: "other capability", first: `{"type":"runner_capabilities","data":["later_v9"]}` + "\n", later: answer, wait: time.Minute},
		{name: "refused preamble", first: answer, wait: time.Minute, ended: true},
		{name: "early exit", wait: time.Minute, runErr: "EOF", ended: true},
		{name: "not an envelope", first: "panic: runner\n", wait: time.Minute, runErr: "panic: runner", ended: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			out, runner := io.Pipe()
			mux := NewMultiplexer(out, io.Discard, MultiplexerHandler{})
			negotiated := make(chan struct{})
			go func() {
				_, _ = io.WriteString(runner, tc.first)
				if tc.later != "" {
					<-negotiated
					_, _ = io.WriteString(runner, tc.later)
				}
				_ = runner.Close()
			}()
			reason := mux.NegotiateInbox(t.Context(), tc.wait, &inboxStub{serve: emptyDrain})
			close(negotiated)
			if (reason == nil) != tc.enabled || (mux.handler.Inbox != nil) != tc.enabled || errors.Is(reason, ErrRunnerEnded) != tc.ended {
				t.Fatalf("enabled=%v reason=%v", mux.handler.Inbox != nil, reason)
			}
			got, err := mux.Run(t.Context())
			if tc.runErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.runErr) {
					t.Fatalf("Run lost the runner's end: %v", err)
				}
				return
			}
			if err != nil || got.Tokens != 7 {
				t.Fatalf("Run: %+v %v", got, err)
			}
		})
	}
}
