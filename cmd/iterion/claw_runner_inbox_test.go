package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// inboxPeer is the launcher's end of a runner inbox's channel. It reads all
// the runner writes, so a repeat never blocks it. Like the launcher, it sends
// the reply of an answered request again when the runner repeats it.
type inboxPeer struct {
	t     *testing.T
	ctx   context.Context // the transport
	inbox *runnerInbox
	disp  *proxyDispatcher
	recv  chan delegate.Envelope
	send  *delegate.EnvelopeWriter

	mu      sync.Mutex
	replies map[string]delegate.Envelope // by request ID
}

func newInboxPeer(t *testing.T, retry time.Duration) *inboxPeer {
	t.Helper()
	return newInboxPeerFor(t, retry, 5*time.Second)
}

func newInboxPeerFor(t *testing.T, retry, life time.Duration) *inboxPeer {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), life)
	stdin, host := io.Pipe()
	stdout, runner := io.Pipe()
	stop := context.AfterFunc(ctx, func() { stdin.Close(); stdout.Close() })
	t.Cleanup(func() { stop(); cancel(); stdin.Close(); stdout.Close() })
	d := newProxyDispatcher(stdin, runner)
	p := &inboxPeer{
		t: t, ctx: ctx, disp: d, inbox: &runnerInbox{dispatcher: d, retry: retry},
		recv: make(chan delegate.Envelope, 256), replies: make(map[string]delegate.Envelope), send: delegate.NewEnvelopeWriter(host),
	}
	p.inbox.Bind(ctx, "")
	go func() {
		defer close(p.recv)
		for reader := delegate.NewEnvelopeReader(stdout); ; {
			env, err := reader.Read()
			if err != nil {
				return
			}
			if reply, ok := p.answered(env.ID); !ok {
				p.recv <- env
			} else if p.send.Write(reply) != nil {
				return
			}
		}
	}()
	return p
}

func (p *inboxPeer) answered(id string) (delegate.Envelope, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	reply, ok := p.replies[id]
	return reply, ok
}

func (p *inboxPeer) expect(kind delegate.EnvelopeType, n uint64, req delegate.InboxRequest) string {
	p.t.Helper()
	want, err := json.Marshal(req)
	if err != nil {
		p.t.Fatal(err)
	}
	env, ok := <-p.recv
	for ok {
		// A repeat read before its request was answered: the reply sent
		// since settles it.
		if _, repeat := p.answered(env.ID); !repeat {
			break
		}
		env, ok = <-p.recv
	}
	if !ok {
		p.t.Fatalf("the runner ended before %s", delegate.InboxID(kind, n))
	}
	if env.Type != kind || env.ID != delegate.InboxID(kind, n) || string(env.Data) != string(want) {
		p.t.Fatalf("got %s %s %s, want %s %s", env.Type, env.ID, env.Data, delegate.InboxID(kind, n), want)
	}
	return env.ID
}

func (p *inboxPeer) reply(kind delegate.EnvelopeType, id string, body delegate.InboxReply) {
	p.t.Helper()
	env, err := delegate.InboxEnvelope(kind, id, body)
	if err != nil {
		p.t.Fatal(err)
	}
	p.mu.Lock()
	p.replies[id] = env
	p.mu.Unlock()
	if err := p.send.Write(env); err != nil {
		p.t.Fatal(err)
	}
}

type drained struct {
	texts []string
	err   error
}

func (p *inboxPeer) drain(ctx context.Context) <-chan drained {
	out := make(chan drained, 1)
	go func() { texts, err := p.inbox.Drain(ctx); out <- drained{texts, err} }()
	return out
}

func (p *inboxPeer) consume(ctx context.Context) <-chan error {
	out := make(chan error, 1)
	go func() { out <- p.inbox.Consume(ctx) }()
	return out
}

func TestRunnerInboxLostReplies(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		p := newInboxPeer(t, 50*time.Millisecond)
		p.disp.start()
		const drain, drainResult = delegate.EnvelopeInboxDrain, delegate.EnvelopeInboxDrainResult
		got := p.drain(p.ctx)
		after := ""
		for i, page := range []delegate.InboxReply{
			{Items: []delegate.InboxItem{{ID: "one", Text: "a"}}, More: true},
			{Items: []delegate.InboxItem{{ID: "one", Text: "界", Offset: 1, Final: true}}, More: true},
			{Items: []delegate.InboxItem{{ID: "two", Text: "next", Final: true}}, Complete: true},
		} {
			// The first reply to every request is lost.
			p.expect(drain, uint64(i+1), delegate.InboxRequest{After: after})
			after = p.expect(drain, uint64(i+1), delegate.InboxRequest{After: after})
			p.reply(drainResult, after, page)
		}
		if out := <-got; out.err != nil || !slices.Equal(out.texts, []string{"a界", "next"}) {
			t.Fatalf("drain: %q %v", out.texts, out.err)
		}
		acked := p.consume(p.ctx)
		for i, mid := range []string{"one", "two"} {
			req := delegate.InboxRequest{IDs: []string{mid}}
			p.expect(delegate.EnvelopeInboxAck, uint64(i+4), req)
			p.reply(delegate.EnvelopeInboxAckResult, p.expect(delegate.EnvelopeInboxAck, uint64(i+4), req), delegate.InboxReply{Complete: true})
		}
		if err := <-acked; err != nil || len(p.inbox.ids) != 0 {
			t.Fatalf("settlement: %v, remaining %v", err, p.inbox.ids)
		}
	})
}

func TestRunnerInboxCancellationReplaysPendingAck(t *testing.T) {
	t.Parallel()
	p := newInboxPeer(t, time.Minute)
	generation, cancel := context.WithCancel(p.ctx)
	defer cancel()
	p.disp.cancelGeneration = cancel
	p.disp.start()
	p.inbox.ids = []string{"one"}
	req := delegate.InboxRequest{IDs: []string{"one"}}
	stopped := p.consume(generation)
	p.expect(delegate.EnvelopeInboxAck, 1, req)
	if err := p.send.Write(delegate.Envelope{Type: delegate.EnvelopeCancelGeneration}); err != nil {
		t.Fatal(err)
	}
	if err := <-stopped; !errors.Is(err, context.Canceled) {
		t.Fatalf("generation did not stop: %v", err)
	}
	acked := p.consume(p.ctx)
	p.reply(delegate.EnvelopeInboxAckResult, p.expect(delegate.EnvelopeInboxAck, 1, req), delegate.InboxReply{Complete: true})
	if err := <-acked; err != nil || len(p.inbox.ids) != 0 {
		t.Fatalf("ack: %v, remaining %v", err, p.inbox.ids)
	}
}

// The failure of the attempt an earlier wait gave up on is not the answer to
// this one: the exit acknowledgement still asks the store itself, once, unless
// no retry can settle the message.
func TestRunnerInboxCutAckLeavesAnAttempt(t *testing.T) {
	t.Parallel()
	failed := delegate.InboxReply{Error: "uncertain", Unacked: []string{"one"}}
	for name, tc := range map[string]struct {
		replies       []delegate.InboxReply
		settled, left bool
	}{
		"settled":  {[]delegate.InboxReply{failed, {Complete: true}}, true, false},
		"failed":   {[]delegate.InboxReply{failed, failed}, false, true},
		"given up": {[]delegate.InboxReply{{Error: "uncertain"}}, false, false},
	} {
		p := newInboxPeer(t, time.Minute)
		p.disp.start()
		p.inbox.ids = []string{"one"}
		req := delegate.InboxRequest{IDs: []string{"one"}}
		generation, cancel := context.WithCancel(p.ctx)
		stopped := p.consume(generation)
		p.expect(delegate.EnvelopeInboxAck, 1, req)
		cancel()
		if err := <-stopped; !errors.Is(err, context.Canceled) {
			t.Fatalf("generation did not stop: %v", err)
		}
		acked := p.consume(p.ctx)
		for i, reply := range tc.replies {
			p.reply(delegate.EnvelopeInboxAckResult, p.expect(delegate.EnvelopeInboxAck, uint64(i+1), req), reply)
		}
		if err := <-acked; (err == nil) != tc.settled || (len(p.inbox.ids) != 0) != tc.left {
			t.Fatalf("%s: %v, remaining %v", name, err, p.inbox.ids)
		}
	}
}

// A drain cut between a fragment and its reply resumes under the same ID,
// past an acknowledgement sent meanwhile, and joins the fragments it held.
// The end of that older selection does not prove the inbox empty.
func TestRunnerInboxResumesACutDrain(t *testing.T) {
	t.Parallel()
	p := newInboxPeer(t, time.Minute)
	p.disp.start()
	p.inbox.ids = []string{"zero"}
	const drain, drainResult = delegate.EnvelopeInboxDrain, delegate.EnvelopeInboxDrainResult

	attempt, cut := context.WithCancel(p.ctx)
	defer cut()
	got := p.drain(attempt)
	first := p.expect(drain, 1, delegate.InboxRequest{})
	p.reply(drainResult, first, delegate.InboxReply{Items: []delegate.InboxItem{{ID: "one", Text: "a"}}, More: true})
	second := p.expect(drain, 2, delegate.InboxRequest{After: first})
	cut()
	if out := <-got; !errors.Is(out.err, context.Canceled) || len(out.texts) != 0 {
		t.Fatalf("cut drain: %q %v", out.texts, out.err)
	}
	acked := p.consume(p.ctx)
	p.reply(delegate.EnvelopeInboxAckResult, p.expect(delegate.EnvelopeInboxAck, 3, delegate.InboxRequest{IDs: []string{"zero"}}), delegate.InboxReply{Complete: true})
	if err := <-acked; err != nil {
		t.Fatal(err)
	}
	got = p.drain(p.ctx)
	p.expect(drain, 2, delegate.InboxRequest{After: first})
	p.reply(drainResult, second, delegate.InboxReply{Items: []delegate.InboxItem{{ID: "one", Text: "b", Offset: 1, Final: true}}, More: true})
	third := p.expect(drain, 4, delegate.InboxRequest{After: second})
	p.reply(drainResult, third, delegate.InboxReply{Complete: true})
	if out := <-got; out.err != nil || !slices.Equal(out.texts, []string{"ab"}) {
		t.Fatalf("resumed drain: %q %v", out.texts, out.err)
	}

	attempt, cut = context.WithCancel(p.ctx)
	defer cut()
	got = p.drain(attempt)
	p.expect(drain, 5, delegate.InboxRequest{})
	cut()
	<-got
	got = p.drain(p.ctx)
	p.reply(drainResult, p.expect(drain, 5, delegate.InboxRequest{}), delegate.InboxReply{Complete: true})
	p.reply(drainResult, p.expect(drain, 6, delegate.InboxRequest{}), delegate.InboxReply{Items: []delegate.InboxItem{{ID: "late", Text: "late", Final: true}}, Complete: true})
	if out := <-got; out.err != nil || !slices.Equal(out.texts, []string{"late"}) {
		t.Fatalf("drain after an empty older selection: %q %v", out.texts, out.err)
	}
}

// A page that does not continue what the runner holds is no text to hand the
// model: the drain fails and the next one starts over.
func TestRunnerInboxRefusesABrokenPage(t *testing.T) {
	t.Parallel()
	whole := delegate.InboxItem{ID: "one", Text: "a", Final: true}
	for name, page := range map[string]delegate.InboxReply{
		"gap":               {Items: []delegate.InboxItem{{ID: "one", Text: "b", Offset: 1, Final: true}}, Complete: true},
		"mixed messages":    {Items: []delegate.InboxItem{{ID: "one", Text: "a"}, {ID: "two", Text: "b", Offset: 1, Final: true}}, Complete: true},
		"unfinished":        {Items: []delegate.InboxItem{{ID: "one", Text: "a"}}, Complete: true},
		"no message":        {More: true},
		"nameless":          {Items: []delegate.InboxItem{{Text: "a", Final: true}}, Complete: true},
		"more and complete": {Items: []delegate.InboxItem{whole}, More: true, Complete: true},
		"neither":           {Items: []delegate.InboxItem{whole}},
		"settlement":        {Items: []delegate.InboxItem{whole}, Complete: true, Unacked: []string{"one"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := newInboxPeer(t, time.Minute)
			p.disp.start()
			got := p.drain(p.ctx)
			p.reply(delegate.EnvelopeInboxDrainResult, p.expect(delegate.EnvelopeInboxDrain, 1, delegate.InboxRequest{}), page)
			if out := <-got; !errors.Is(out.err, store.ErrQueuedMessagesUnreadable) || len(out.texts) != 0 || len(p.inbox.ids) != 0 {
				t.Fatalf("broken page: %q %v, ids %v", out.texts, out.err, p.inbox.ids)
			}
			got = p.drain(p.ctx)
			p.reply(delegate.EnvelopeInboxDrainResult, p.expect(delegate.EnvelopeInboxDrain, 2, delegate.InboxRequest{}), delegate.InboxReply{Items: []delegate.InboxItem{whole}, Complete: true})
			if out := <-got; out.err != nil || !slices.Equal(out.texts, []string{"a"}) {
				t.Fatalf("drain after it: %q %v", out.texts, out.err)
			}
		})
	}
}

// The turn retries an outage within the window the task carries, and ends at
// once on what no retry can read.
func TestRunnerInboxFailuresKeepTheirKind(t *testing.T) {
	t.Parallel()
	for code, want := range map[string]error{"unreadable": store.ErrQueuedMessagesUnreadable, "later_code": store.ErrQueuedMessagesUnreadable, "not_applied": store.ErrQueuedWriteNotApplied, "uncertain": nil} {
		p := newInboxPeer(t, time.Minute)
		p.disp.start()
		got := p.drain(p.ctx)
		p.reply(delegate.EnvelopeInboxDrainResult, p.expect(delegate.EnvelopeInboxDrain, 1, delegate.InboxRequest{}), delegate.InboxReply{Error: code})
		if out := <-got; out.err == nil || want != nil && !errors.Is(out.err, want) || want == nil && errors.Is(out.err, store.ErrQueuedMessagesUnreadable) {
			t.Errorf("%s: %v", code, out.err)
		}
	}
	if window, err := (&runnerInbox{window: 7 * time.Second}).FinalDrainWindow(); window != 7*time.Second || err != nil {
		t.Errorf("window: %s %v", window, err)
	}
}

func TestClawRunnerRefusesAnInvalidInboxConfirmation(t *testing.T) {
	t.Parallel()
	for name, task := range map[string]delegate.IOTask{
		"negative window": {NodeID: "a", Model: "openai/gpt-5", InboxRelayV1: new(-time.Second)},
		"no node":         {Model: "openai/gpt-5", InboxRelayV1: new(time.Second)},
	} {
		env, err := delegate.NewTaskEnvelope(task)
		if err != nil {
			t.Fatal(err)
		}
		var stdin, stdout bytes.Buffer
		if err := delegate.NewEnvelopeWriter(&stdin).Write(env); err != nil {
			t.Fatal(err)
		}
		if err := runClawRunner(t.Context(), &stdin, &stdout, io.Discard); err == nil || !strings.Contains(stdout.String(), "invalid inbox relay confirmation") {
			t.Errorf("%s: %v %s", name, err, stdout.String())
		}
	}
}

// One message the launcher cannot settle does not keep the others from it,
// and only the IDs a retry can settle are kept.
func TestRunnerInboxConsumeTriesEveryID(t *testing.T) {
	t.Parallel()
	p := newInboxPeer(t, time.Minute)
	p.disp.start()
	p.inbox.ids = []string{"retry", "gone", "ok"}
	acked := p.consume(p.ctx)
	for i, step := range []struct {
		id    string
		reply delegate.InboxReply
	}{
		{"retry", delegate.InboxReply{Error: "uncertain", Unacked: []string{"retry"}}},
		{"gone", delegate.InboxReply{Error: "uncertain"}},
		{"ok", delegate.InboxReply{Complete: true}},
	} {
		p.reply(delegate.EnvelopeInboxAckResult, p.expect(delegate.EnvelopeInboxAck, uint64(i+1), delegate.InboxRequest{IDs: []string{step.id}}), step.reply)
	}
	if err := <-acked; err == nil || !slices.Equal(p.inbox.ids, []string{"retry"}) {
		t.Fatalf("settlement: %v, remaining %v", err, p.inbox.ids)
	}
}

// A refused model call closes the runner's other lanes, not the settlement of
// what an earlier call carried. The message only the refused call carried is
// not acknowledged with it.
func TestRunnerInboxSettlesAfterAModelRefusal(t *testing.T) {
	t.Parallel()
	p := newInboxPeer(t, time.Minute)
	p.disp.start()
	p.inbox.ids = []string{"one", "two"}
	const ack, ackResult = delegate.EnvelopeInboxAck, delegate.EnvelopeInboxAckResult
	acked := p.consume(p.ctx)
	for i, id := range []string{"one", "two"} {
		p.reply(ackResult, p.expect(ack, uint64(i+1), delegate.InboxRequest{IDs: []string{id}}), delegate.InboxReply{Error: "uncertain", Unacked: []string{id}})
	}
	if err := <-acked; err == nil {
		t.Fatal("a refused acknowledgement must surface")
	}
	got := p.drain(p.ctx)
	p.reply(delegate.EnvelopeInboxDrainResult, p.expect(delegate.EnvelopeInboxDrain, 3, delegate.InboxRequest{}), delegate.InboxReply{Items: []delegate.InboxItem{{ID: "unread", Text: "unread", Final: true}}, Complete: true})
	if out := <-got; out.err != nil {
		t.Fatal(out.err)
	}

	p.disp.failAllPending(errModelRelay)
	if _, err := p.inbox.Drain(p.ctx); !errors.Is(err, errModelRelay) {
		t.Fatalf("drain after a model refusal: %v", err)
	}
	retried := make(chan error, 1)
	go func() { retried <- p.inbox.RetryAcks(p.ctx) }()
	p.reply(ackResult, p.expect(ack, 5, delegate.InboxRequest{IDs: []string{"one"}}), delegate.InboxReply{Complete: true})
	p.reply(ackResult, p.expect(ack, 6, delegate.InboxRequest{IDs: []string{"two"}}), delegate.InboxReply{Error: "uncertain", Unacked: []string{"two"}})
	if err := <-retried; err == nil || !slices.Equal(p.inbox.ids, []string{"two", "unread"}) {
		t.Fatalf("retry: %v, remaining %v", err, p.inbox.ids)
	}
	// The launcher answers a model call the runner gave up on: another
	// refusal, met while an acknowledgement is in flight.
	go func() { retried <- p.inbox.RetryAcks(p.ctx) }()
	id := p.expect(ack, 7, delegate.InboxRequest{IDs: []string{"two"}})
	if err := p.send.Write(delegate.Envelope{Type: delegate.EnvelopeModelReply, ID: delegate.ModelRequestID(1), Data: json.RawMessage(`{}`)}); err != nil {
		t.Fatal(err)
	}
	p.reply(ackResult, id, delegate.InboxReply{Complete: true})
	if err := <-retried; err != nil || !slices.Equal(p.inbox.ids, []string{"unread"}) {
		t.Fatalf("retry: %v, remaining %v", err, p.inbox.ids)
	}
	if err := p.inbox.RetryAcks(p.ctx); err != nil || !slices.Equal(p.inbox.ids, []string{"unread"}) {
		t.Fatalf("nothing to retry: %v, remaining %v", err, p.inbox.ids)
	}
	// A dead channel settles nothing.
	last := p.consume(p.ctx)
	p.expect(ack, 8, delegate.InboxRequest{IDs: []string{"unread"}})
	p.disp.failAllPending(errors.New("the channel died"))
	if err := <-last; err == nil || p.ctx.Err() != nil {
		t.Fatalf("acknowledgement on a dead channel: %v", err)
	}
}

// The launcher may deliver a page as the end-of-turn window closes: its reply
// is still read, until the node itself stops.
func TestRunnerInboxReadsTheReplyPastItsWindow(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		for _, stopped := range []bool{false, true} {
			p := newInboxPeer(t, time.Minute)
			p.disp.start()
			node, stop := context.WithCancel(p.ctx)
			defer stop()
			p.inbox.Bind(node, "")
			window, closed := context.WithTimeout(node, 50*time.Millisecond)
			defer closed()
			got := p.drain(window)
			id := p.expect(delegate.EnvelopeInboxDrain, 1, delegate.InboxRequest{})
			<-window.Done()
			// The request is sent again on the longer wait.
			if env := <-p.recv; env.ID != id {
				t.Fatalf("got %s, want %s again", env.ID, id)
			}
			if stopped {
				stop()
				if out := <-got; !errors.Is(out.err, context.Canceled) || p.ctx.Err() != nil {
					t.Fatalf("drain of a stopped node: %q %v", out.texts, out.err)
				}
				continue
			}
			p.reply(delegate.EnvelopeInboxDrainResult, id, delegate.InboxReply{Items: []delegate.InboxItem{{ID: "one", Text: "late", Final: true}}, Complete: true})
			if out := <-got; out.err != nil || !slices.Equal(out.texts, []string{"late"}) || !slices.Equal(p.inbox.ids, []string{"one"}) {
				t.Fatalf("late page: %q %v, owed %v", out.texts, out.err, p.inbox.ids)
			}
			// An acknowledgement delivers nothing: its wait ends when it says.
			brief, over := context.WithTimeout(node, 50*time.Millisecond)
			defer over()
			if err := <-p.consume(brief); !errors.Is(err, context.DeadlineExceeded) || p.ctx.Err() != nil {
				t.Fatalf("unanswered acknowledgement: %v", err)
			}
		}
	})
}

// The launcher's budget for a request and its reading back of a delivery whose
// write reported a failure add up to twenty seconds: the reply that names the
// delivered row is still awaited.
func TestRunnerInboxOutwaitsASettledDelivery(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		p := newInboxPeerFor(t, inboxRetry, time.Hour)
		p.disp.start()
		window, closed := context.WithTimeout(p.ctx, time.Millisecond)
		defer closed()
		got := p.drain(window)
		id := p.expect(delegate.EnvelopeInboxDrain, 1, delegate.InboxRequest{})
		time.Sleep(20 * time.Second)
		p.reply(delegate.EnvelopeInboxDrainResult, id, delegate.InboxReply{Items: []delegate.InboxItem{{ID: "one", Text: "settled", Final: true}}, Complete: true})
		if out := <-got; out.err != nil || !slices.Equal(out.texts, []string{"settled"}) {
			t.Fatalf("page of a settled delivery: %q %v", out.texts, out.err)
		}
	})
}

// A row leaves the queue with its first fragment: the end of the window lets
// the runner read the rest of that message, and ask for no other one.
func TestRunnerInboxFinishesAMessagePastItsWindow(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		for _, stopped := range []bool{false, true} {
			p := newInboxPeer(t, time.Minute)
			p.disp.start()
			node, stop := context.WithCancel(p.ctx)
			defer stop()
			p.inbox.Bind(node, "")
			window, closed := context.WithTimeout(node, 50*time.Millisecond)
			defer closed()
			got := p.drain(window)
			first := p.expect(delegate.EnvelopeInboxDrain, 1, delegate.InboxRequest{})
			<-window.Done()
			p.reply(delegate.EnvelopeInboxDrainResult, first, delegate.InboxReply{Items: []delegate.InboxItem{{ID: "one", Text: "be"}}, More: true})
			second := p.expect(delegate.EnvelopeInboxDrain, 2, delegate.InboxRequest{After: first})
			if stopped {
				stop()
				if out := <-got; !errors.Is(out.err, context.Canceled) || len(out.texts) != 0 {
					t.Fatalf("message cut by the node's stop: %q %v", out.texts, out.err)
				}
				continue
			}
			p.reply(delegate.EnvelopeInboxDrainResult, second, delegate.InboxReply{Items: []delegate.InboxItem{{ID: "one", Offset: 2, Text: "gun", Final: true}}, More: true})
			if out := <-got; !errors.Is(out.err, context.DeadlineExceeded) || p.ctx.Err() != nil || p.inbox.seq != 2 || !slices.Equal(out.texts, []string{"begun"}) || !slices.Equal(p.inbox.ids, []string{"one"}) {
				t.Fatalf("message finished past the window: %q %v, owed %v", out.texts, out.err, p.inbox.ids)
			}
		}
	})
}

// A launcher that stops answering costs a failed drain, not the turn.
func TestRunnerInboxGivesUpOnASilentLauncher(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		p := newInboxPeer(t, 10*time.Millisecond)
		p.disp.start()
		got := p.drain(p.ctx)
		for range inboxAttempts {
			p.expect(delegate.EnvelopeInboxDrain, 1, delegate.InboxRequest{})
		}
		out := <-got
		if out.err == nil || p.ctx.Err() != nil || errors.Is(out.err, store.ErrQueuedMessagesUnreadable) || !strings.Contains(out.err.Error(), "did not answer") {
			t.Fatalf("silent launcher: %v", out.err)
		}
		got = p.drain(p.ctx)
		p.expect(delegate.EnvelopeInboxDrain, 1, delegate.InboxRequest{})
		p.reply(delegate.EnvelopeInboxDrainResult, "inbox-drain-1", delegate.InboxReply{Items: []delegate.InboxItem{{ID: "one", Text: "", Final: true}}, Complete: true})
		if out := <-got; out.err != nil || !slices.Equal(out.texts, []string{""}) {
			t.Fatalf("answered at last: %q %v", out.texts, out.err)
		}
	})
}

// The runner resumes a pause; the call that carries the operator's message
// fails, and the runner issues it again itself. The retried request
// presents the message, and the launcher is asked to settle it only then.
func TestClawRunnerRetriedCallCarriesTheMessage(t *testing.T) {
	var mu sync.Mutex
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		mu.Lock()
		bodies = append(bodies, string(body))
		n := len(bodies)
		mu.Unlock()
		if n == 2 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	t.Cleanup(srv.Close)
	t.Setenv("OPENAI_API_KEY", "sk-test")
	t.Setenv("OPENAI_BASE_URL", srv.URL)
	t.Setenv("ITERION_OPENAI_USE_OAUTH", "")
	carried := func() (counts []int) {
		mu.Lock()
		defer mu.Unlock()
		for _, body := range bodies {
			counts = append(counts, strings.Count(body, "operator-witness"))
		}
		return counts
	}

	task, err := delegate.NewTaskEnvelope(delegate.IOTask{
		NodeID: "a", Model: "openai/gpt-test", UserPrompt: "Judge.", InboxRelayV1: new(time.Second),
		ResumeConversation:     json.RawMessage(`[{"role":"user","content":[{"type":"text","text":"Judge."}]},{"role":"assistant","content":[{"type":"tool_use","id":"tu_ask","name":"ask_user","input":{"question":"go?"}}]}]`),
		ResumePendingToolUseID: "tu_ask", ResumeAnswer: "yes",
		Retry: &delegate.IORetryPolicy{MaxAttempts: 2, MaxAttemptsTransient: 2, BackoffBase: time.Millisecond},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	stdin, host := io.Pipe()
	stdout, runner := io.Pipe()
	defer context.AfterFunc(ctx, func() { stdin.Close(); stdout.Close() })()
	go func() { runner.CloseWithError(runClawRunner(ctx, stdin, runner, io.Discard)) }()
	send := delegate.NewEnvelopeWriter(host)
	go func() { _ = send.Write(task) }()

	settled, served := [][]int{}, false
	for reader := delegate.NewEnvelopeReader(stdout); ; {
		env, err := reader.Read()
		if err != nil {
			t.Fatal(err)
		}
		var kind delegate.EnvelopeType
		body := delegate.InboxReply{Complete: true}
		switch env.Type {
		case delegate.EnvelopeInboxDrain:
			if kind = delegate.EnvelopeInboxDrainResult; !served {
				body.Items, served = []delegate.InboxItem{{ID: "msg", Text: "operator-witness", Final: true}}, true
			}
		case delegate.EnvelopeInboxAck:
			kind, settled = delegate.EnvelopeInboxAckResult, append(settled, carried())
		case delegate.EnvelopeResult:
			if want := [][]int{{0, 1, 1}}; !reflect.DeepEqual(settled, want) || !strings.Contains(string(env.Data), `"ok"`) {
				t.Fatalf("message per request at each settlement %v, want %v; result %s", settled, want, env.Data)
			}
			return
		default:
			continue
		}
		reply, err := delegate.InboxEnvelope(kind, env.ID, body)
		if err == nil {
			err = send.Write(reply)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
}
