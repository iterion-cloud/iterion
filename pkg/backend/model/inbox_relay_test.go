package model

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/store"
)

func TestInboxRelayReplayAndTakeover(t *testing.T) {
	t.Parallel()
	s, r, ctx := inboxScopeFixture(t)
	acquire := func() store.RunExecutionAuthority {
		t.Helper()
		_, cur, err := store.ObserveRun(ctx, s, r.ID)
		if err != nil {
			t.Fatal(err)
		}
		a, ok, err := s.AcquireRunExecutionIf(ctx, r.ID, store.RunExecutionExpectation{Version: cur.CASVersion, Epoch: cur.ExecutionEpoch, Status: cur.Status}, store.ExecutionStart)
		if !ok || err != nil {
			t.Fatal(ok, err)
		}
		return a
	}
	grant := acquire()
	events := 0
	binder := &StoreInboxBinder{Store: s, Publish: func(store.Event) { events++ }}
	hook := binder.Bind(WithInboxIdentity(store.WithInboxOwner(ctx, grant), r.ID, "a"), r.ID).(*storeInboxHook)
	relay := &inboxRelay{hook: hook, warn: func(error) {}}
	enqueue := func(id, node, text string, n int) {
		t.Helper()
		if err := s.AppendQueuedMessage(ctx, r.ID, store.QueuedUserMessage{ID: id, NodeID: node, Text: text, QueuedAt: time.Unix(int64(n), 0)}); err != nil {
			t.Fatal(err)
		}
	}
	enqueue("other", "b", "other", 1)
	enqueue("one", "a", "first", 2)
	enqueue("two", "", "second", 3)
	request := func(kind delegate.EnvelopeType, n uint64, req delegate.InboxRequest) delegate.Envelope {
		t.Helper()
		env, err := delegate.InboxEnvelope(kind, delegate.InboxID(kind, n), req)
		if err != nil {
			t.Fatal(err)
		}
		return env
	}
	call := func(req delegate.Envelope) delegate.InboxReply {
		t.Helper()
		response, err := relay.ServeInbox(ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		again, err := relay.ServeInbox(ctx, req)
		if err != nil || !bytes.Equal(response.Data, again.Data) {
			t.Fatal("reply changed on retry", err)
		}
		var result delegate.InboxReply
		if err := json.Unmarshal(response.Data, &result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	first := request(delegate.EnvelopeInboxDrain, 1, delegate.InboxRequest{})
	unnamed := first
	unnamed.ID = ""
	if _, err := relay.ServeInbox(ctx, unnamed); !errors.Is(err, errInboxProtocol) {
		t.Fatal("a request without an ID was served", err)
	}
	if got := call(first); len(got.Items) != 1 || got.Items[0].ID != "one" || !got.More || events != 1 {
		t.Fatal("first page or replay", events)
	}
	enqueue("late", "a", "third", 4)
	bad := request(delegate.EnvelopeInboxDrain, 1, delegate.InboxRequest{After: first.ID})
	if _, err := relay.ServeInbox(ctx, bad); !errors.Is(err, errInboxProtocol) {
		t.Fatal("changed request accepted", err)
	}
	bad = first
	bad.Type = delegate.EnvelopeInboxAck
	if _, err := relay.ServeInbox(ctx, bad); !errors.Is(err, errInboxProtocol) {
		t.Fatal("request of another kind accepted", err)
	}
	if got := call(request(delegate.EnvelopeInboxDrain, 2, delegate.InboxRequest{After: first.ID})); !got.Complete || len(got.Items) != 1 || got.Items[0].ID != "two" || events != 2 {
		t.Fatal("snapshot changed", events)
	}
	ack := func(ids ...string) delegate.Envelope {
		return request(delegate.EnvelopeInboxAck, 3, delegate.InboxRequest{IDs: ids})
	}
	if _, err := relay.ServeInbox(ctx, ack("one", "other")); !errors.Is(err, errInboxProtocol) || events != 2 {
		t.Fatal("mixed ack was not refused atomically", err)
	}
	if got := call(ack("one", "two")); !got.Complete || events != 4 {
		t.Fatal("ack or replay", events)
	}
	rows, err := s.ListQueuedMessages(ctx, r.ID)
	if err != nil || len(rows) != 4 {
		t.Fatal(len(rows), err)
	}
	for _, row := range rows {
		want := store.QueuedMessageStatusQueued
		if row.ID == "one" || row.ID == "two" {
			want = store.QueuedMessageStatusConsumed
		}
		if row.Status != want {
			t.Fatal(row.ID, row.Status)
		}
	}
	acquire()
	if _, err := relay.ServeInbox(context.WithoutCancel(ctx), first); !errors.Is(err, store.ErrRunConflict) {
		t.Fatal("stale cached page served", err)
	}
}

func TestInboxRelayUTF8Frames(t *testing.T) {
	t.Parallel()
	// The leading bytes put a cut at every position inside a rune.
	for _, lead := range []string{"", "a", "ab", "abc"} {
		testInboxFragments(t, lead+strings.Repeat("界<", 500000))
	}
}

func testInboxFragments(t *testing.T, text string) {
	t.Helper()
	parts, err := inboxFragments(store.QueuedUserMessage{ID: "id", Text: text})
	if err != nil || len(parts) < 2 {
		t.Fatal(len(parts), err)
	}
	var full strings.Builder
	for i, item := range parts {
		if item.Offset != full.Len() || item.Final != (i == len(parts)-1) {
			t.Fatal("fragment order")
		}
		frame, err := delegate.InboxEnvelope(delegate.EnvelopeInboxDrainResult, "inbox-drain-1", delegate.InboxReply{Items: []delegate.InboxItem{item}, More: !item.Final, Complete: item.Final})
		if err != nil {
			t.Fatal(err)
		}
		var reply delegate.InboxReply
		if err = json.Unmarshal(frame.Data, &reply); err != nil {
			t.Fatal(err)
		}
		full.WriteString(reply.Items[0].Text)
	}
	if full.String() != text {
		t.Fatal("fragmentation changed UTF-8")
	}
}

// faultyInbox counts the loads of a relay's store, and fails the operations
// a test arms.
type faultyInbox struct {
	*store.FilesystemRunStore
	loads                       int
	loadErr, readErr, updateErr error
}

func (s *faultyInbox) LoadPendingQueuedMessages(ctx context.Context, runID string) ([]store.QueuedUserMessage, error) {
	s.loads++
	if s.loadErr != nil {
		return nil, s.loadErr
	}
	return s.FilesystemRunStore.LoadPendingQueuedMessages(ctx, runID)
}

func (s *faultyInbox) LoadRun(ctx context.Context, id string) (*store.Run, error) {
	if s.readErr != nil {
		return nil, s.readErr
	}
	return s.FilesystemRunStore.LoadRun(ctx, id)
}

func (s *faultyInbox) UpdateQueuedMessageStatus(ctx context.Context, runID, id string, status store.QueuedMessageStatus, expected ...store.QueuedMessageStatus) error {
	if s.updateErr != nil {
		return s.updateErr
	}
	return s.FilesystemRunStore.UpdateQueuedMessageStatus(ctx, runID, id, status, expected...)
}

// relayHarness is one crossing's relay over a filesystem run it owns.
type relayHarness struct {
	t     *testing.T
	ctx   context.Context
	node  context.Context // ctx as node "a" of the run's owner holds it
	run   string
	store *faultyInbox
	relay *inboxRelay
	seq   uint64
	warns []string // what the relay reported on the host
}

func newRelayHarness(t *testing.T) *relayHarness {
	t.Helper()
	s, r, ctx := inboxScopeFixture(t)
	_, cur, err := store.ObserveRun(ctx, s, r.ID)
	if err != nil {
		t.Fatal(err)
	}
	grant, ok, err := s.AcquireRunExecutionIf(ctx, r.ID, store.RunExecutionExpectation{Version: cur.CASVersion, Epoch: cur.ExecutionEpoch, Status: cur.Status}, store.ExecutionStart)
	if !ok || err != nil {
		t.Fatal(ok, err)
	}
	faulty := &faultyInbox{FilesystemRunStore: s}
	node := WithInboxIdentity(store.WithInboxOwner(ctx, grant), r.ID, "a")
	hook, ok := (&StoreInboxBinder{Store: faulty}).Bind(node, r.ID).(*storeInboxHook)
	if !ok {
		t.Fatal("no hook")
	}
	h := &relayHarness{t: t, ctx: ctx, node: node, run: r.ID, store: faulty}
	h.relay = &inboxRelay{hook: hook, warn: func(err error) { h.warns = append(h.warns, err.Error()) }}
	return h
}

// takeover gives the run to another launcher.
func (h *relayHarness) takeover() {
	h.t.Helper()
	_, cur, err := store.ObserveRun(h.ctx, h.store, h.run)
	if err != nil {
		h.t.Fatal(err)
	}
	intent := store.ExecutionStart
	if cur.Status != store.RunStatusRunning {
		intent = store.ExecutionResume
	}
	if _, ok, err := h.store.AcquireRunExecutionIf(h.ctx, h.run, store.RunExecutionExpectation{Version: cur.CASVersion, Epoch: cur.ExecutionEpoch, Status: cur.Status}, intent); !ok || err != nil {
		h.t.Fatal(ok, err)
	}
}

func (h *relayHarness) enqueue(id, text string) {
	h.t.Helper()
	if err := h.store.AppendQueuedMessage(h.ctx, h.run, store.QueuedUserMessage{ID: id, Text: text, QueuedAt: time.Now().UTC()}); err != nil {
		h.t.Fatal(err)
	}
}

func (h *relayHarness) request(kind delegate.EnvelopeType, req delegate.InboxRequest) delegate.Envelope {
	h.t.Helper()
	h.seq++
	env, err := delegate.InboxEnvelope(kind, delegate.InboxID(kind, h.seq), req)
	if err != nil {
		h.t.Fatal(err)
	}
	return env
}

func (h *relayHarness) serve(env delegate.Envelope) delegate.InboxReply {
	h.t.Helper()
	reply, err := h.relay.ServeInbox(h.ctx, env)
	if err != nil {
		h.t.Fatal(err)
	}
	var out delegate.InboxReply
	if err := json.Unmarshal(reply.Data, &out); err != nil {
		h.t.Fatal(err)
	}
	return out
}

// A store that cannot be read is the runner's failed drain or its repeated
// request, never the crossing's error: in process, the turn retries it too.
func TestInboxRelaySurvivesAnUnavailableStore(t *testing.T) {
	t.Parallel()
	h := newRelayHarness(t)
	down := errors.New("no reachable servers")

	h.store.loadErr, h.store.readErr = down, down
	h.enqueue("one", "first")
	if got := h.serve(h.request(delegate.EnvelopeInboxDrain, delegate.InboxRequest{})); got.Error != "uncertain" || got.Complete || got.More {
		t.Fatalf("failed drain: %+v", got)
	}
	h.store.loadErr = nil
	drain := h.request(delegate.EnvelopeInboxDrain, delegate.InboxRequest{})
	if got := h.serve(drain); len(got.Items) != 1 || !got.Complete || !h.relay.InboxOwed() {
		t.Fatalf("drain after the outage: %+v", got)
	}

	// The lost reply is replayed only to the run's owner, so a replay needs
	// the store: without it the request stays open.
	if _, err := h.relay.ServeInbox(h.ctx, drain); !errors.Is(err, delegate.ErrInboxUnanswered) {
		t.Fatalf("replay without its owner check: %v", err)
	}
	h.store.readErr = nil
	if got := h.serve(drain); len(got.Items) != 1 {
		t.Fatalf("replay: %+v", got)
	}

	h.store.updateErr = down
	ack := h.request(delegate.EnvelopeInboxAck, delegate.InboxRequest{IDs: []string{"one"}})
	if got := h.serve(ack); got.Error != "uncertain" || len(got.Unacked) != 1 || !h.relay.InboxOwed() {
		t.Fatalf("failed ack: %+v", got)
	}
	h.store.updateErr = nil
	if got := h.serve(h.request(delegate.EnvelopeInboxAck, delegate.InboxRequest{IDs: []string{"one"}})); !got.Complete || h.relay.InboxOwed() {
		t.Fatalf("ack: %+v owed=%v", got, h.relay.InboxOwed())
	}

	stopped, cancel := context.WithCancel(h.ctx)
	cancel()
	late := h.request(delegate.EnvelopeInboxDrain, delegate.InboxRequest{})
	if _, err := h.relay.ServeInbox(stopped, late); !errors.Is(err, delegate.ErrInboxUnanswered) {
		t.Fatalf("expired request: %v", err)
	}
	if got := h.serve(late); !got.Complete {
		t.Fatalf("its repeat: %+v", got)
	}
	// The drain, the replay's owner check and the acknowledgement: the host
	// names each cause, the replies none.
	if len(h.warns) != 3 || slices.ContainsFunc(h.warns, func(w string) bool { return !strings.Contains(w, down.Error()) }) {
		t.Fatalf("reported: %q", h.warns)
	}
}

// The runner stops retrying a read that fails the same way every time, so the
// reply tells it apart from an outage.
func TestInboxRelayNamesTheKindOfFailure(t *testing.T) {
	t.Parallel()
	for code, err := range map[string]error{
		"unreadable":  store.ErrQueuedMessagesUnreadable,
		"not_applied": store.ErrQueuedWriteNotApplied,
		"uncertain":   errors.New("no reachable servers"),
	} {
		h := newRelayHarness(t)
		h.store.loadErr = fmt.Errorf("load: %w", err)
		if got := h.serve(h.request(delegate.EnvelopeInboxDrain, delegate.InboxRequest{})); got.Error != code || got.Complete {
			t.Errorf("%s: %+v", code, got)
		}
	}
}

// A page that fails gives its selection up: the next drain reads the inbox
// again, and the runner still gets the messages in the order they were sent.
func TestInboxRelaySelectsAgainAfterAFailedPage(t *testing.T) {
	t.Parallel()
	h := newRelayHarness(t)
	for _, id := range []string{"one", "two", "three"} {
		h.enqueue(id, id)
	}
	first := h.request(delegate.EnvelopeInboxDrain, delegate.InboxRequest{})
	got := h.serve(first)
	h.store.updateErr = errors.New("no reachable servers")
	if failed := h.serve(h.request(delegate.EnvelopeInboxDrain, delegate.InboxRequest{After: first.ID})); failed.Error != "uncertain" || failed.More || failed.Complete {
		t.Fatalf("failed page: %+v", failed)
	}
	h.store.updateErr = nil
	order := []string{got.Items[0].ID}
	for after := ""; !got.Complete; {
		page := h.request(delegate.EnvelopeInboxDrain, delegate.InboxRequest{After: after})
		got, after = h.serve(page), page.ID
		for _, item := range got.Items {
			order = append(order, item.ID)
		}
	}
	if !slices.Equal(order, []string{"one", "two", "three"}) {
		t.Fatalf("order: %q", order)
	}
}

// The relay hands out no text it has no execution owner to vouch for.
func TestInboxRelayServesNoUnownedRun(t *testing.T) {
	t.Parallel()
	h := newRelayHarness(t)
	h.enqueue("one", "first")
	h.relay.hook.fenced = false
	if reply, err := h.relay.ServeInbox(h.ctx, h.request(delegate.EnvelopeInboxDrain, delegate.InboxRequest{})); !errors.Is(err, store.ErrRunConflict) {
		t.Fatalf("served without an owner: %s %v", reply.Data, err)
	}
}

// A second acknowledgement of a settled message changes nothing, neither the
// row nor the count of what is still owed.
func TestInboxRelayAcknowledgesOnce(t *testing.T) {
	t.Parallel()
	h := newRelayHarness(t)
	h.enqueue("one", "first")
	h.enqueue("two", "second")
	first := h.request(delegate.EnvelopeInboxDrain, delegate.InboxRequest{})
	h.serve(first)
	h.serve(h.request(delegate.EnvelopeInboxDrain, delegate.InboxRequest{After: first.ID}))
	for range 2 {
		if got := h.serve(h.request(delegate.EnvelopeInboxAck, delegate.InboxRequest{IDs: []string{"one"}})); !got.Complete || !h.relay.InboxOwed() {
			t.Fatalf("ack: %+v owed=%v", got, h.relay.InboxOwed())
		}
	}
}

// The runner settles a completed call past a drain left unanswered, at the end
// of the generation or of its budget, and repeats that drain later. An ID it
// skipped is no reason to end the crossing with the message still owed.
func TestInboxRelaySettlesPastAnUnansweredDrain(t *testing.T) {
	t.Parallel()
	h := newRelayHarness(t)
	h.enqueue("one", "first")
	h.enqueue("two", "second")
	first := h.request(delegate.EnvelopeInboxDrain, delegate.InboxRequest{})
	if got := h.serve(first); len(got.Items) != 1 || !got.More {
		t.Fatalf("first page: %+v", got)
	}

	stopped, cancel := context.WithCancel(h.ctx)
	cancel()
	cut := h.request(delegate.EnvelopeInboxDrain, delegate.InboxRequest{After: first.ID})
	if _, err := h.relay.ServeInbox(stopped, cut); !errors.Is(err, delegate.ErrInboxUnanswered) {
		t.Fatalf("cut drain: %v", err)
	}
	ack := h.request(delegate.EnvelopeInboxAck, delegate.InboxRequest{IDs: []string{"one"}})
	if _, err := h.relay.ServeInbox(stopped, ack); !errors.Is(err, delegate.ErrInboxUnanswered) {
		t.Fatalf("cut acknowledgement: %v", err)
	}
	if got := h.serve(ack); !got.Complete || h.relay.InboxOwed() {
		t.Fatalf("acknowledgement past a cut drain: %+v owed=%v", got, h.relay.InboxOwed())
	}

	restart := h.request(delegate.EnvelopeInboxDrain, delegate.InboxRequest{})
	if _, err := h.relay.ServeInbox(h.ctx, restart); !errors.Is(err, errInboxProtocol) {
		t.Fatalf("a new selection past an open page: %v", err)
	}
	if got := h.serve(cut); len(got.Items) != 1 || got.Items[0].ID != "two" || !got.Complete {
		t.Fatalf("the cut drain repeated: %+v", got)
	}
	if got := h.serve(h.request(delegate.EnvelopeInboxAck, delegate.InboxRequest{IDs: []string{"two"}})); !got.Complete || h.relay.InboxOwed() {
		t.Fatalf("last acknowledgement: %+v", got)
	}
}

// The fragments after the first are served from memory: a launcher that lost
// the run hands out none of them.
func TestInboxRelayFragmentsNeedTheOwner(t *testing.T) {
	t.Parallel()
	h := newRelayHarness(t)
	h.enqueue("one", strings.Repeat("q", delegate.MaxEnvelopeLineBytes+1))
	first := h.request(delegate.EnvelopeInboxDrain, delegate.InboxRequest{})
	if got := h.serve(first); !got.More || got.Items[0].Final || h.relay.InboxOwed() || h.relay.unsettled() != 1 {
		t.Fatalf("first fragment: more=%v owed=%v unsettled=%d", got.More, h.relay.InboxOwed(), h.relay.unsettled())
	}
	h.takeover()
	if _, err := h.relay.ServeInbox(h.ctx, h.request(delegate.EnvelopeInboxDrain, delegate.InboxRequest{After: first.ID})); !errors.Is(err, store.ErrRunConflict) {
		t.Fatalf("fragment served after a takeover: %v", err)
	}
}

// "Empty" lets the runner close its turn, so only the run's owner says it:
// from a load of the inbox as from an unchanged version.
func TestInboxRelayEmptyAnswerNeedsTheOwner(t *testing.T) {
	t.Parallel()
	for _, loaded := range []bool{false, true} {
		h := newRelayHarness(t)
		if loaded {
			h.serve(h.request(delegate.EnvelopeInboxDrain, delegate.InboxRequest{}))
		}
		h.store.readErr = errors.New("no reachable servers")
		if got := h.serve(h.request(delegate.EnvelopeInboxDrain, delegate.InboxRequest{})); got.Error != "uncertain" || got.Complete {
			t.Fatalf("loaded=%v: empty without its owner check: %+v", loaded, got)
		}
		h.store.readErr = nil
		if got := h.serve(h.request(delegate.EnvelopeInboxDrain, delegate.InboxRequest{})); !got.Complete {
			t.Fatalf("loaded=%v: the owner's empty inbox: %+v", loaded, got)
		}
		h.takeover()
		if reply, err := h.relay.ServeInbox(h.ctx, h.request(delegate.EnvelopeInboxDrain, delegate.InboxRequest{})); !errors.Is(err, store.ErrRunConflict) {
			t.Fatalf("loaded=%v: empty after a takeover: %s %v", loaded, reply.Data, err)
		}
	}
}

// A cancel another process records reaches the run before it reaches the node.
// Until the node's own stop, no message is delivered and the relay stays up;
// what a completed call carried is still settled.
func TestInboxRelayOfACancelledRun(t *testing.T) {
	t.Parallel()
	h := newRelayHarness(t)
	h.enqueue("carried", "first")
	h.serve(h.request(delegate.EnvelopeInboxDrain, delegate.InboxRequest{}))
	h.enqueue("late", "second")
	if changed, err := h.store.UpdateRunOutcome(h.ctx, h.run, store.RunStatusCancelled, "cancelled by operator", store.RunOutcomeMeta{Code: store.FailureCancelled}, []store.RunStatus{store.RunStatusRunning}); err != nil || !changed {
		t.Fatal(changed, err)
	}
	if got := h.serve(h.request(delegate.EnvelopeInboxDrain, delegate.InboxRequest{})); got.Error != "not_applied" || len(got.Items) != 0 {
		t.Fatalf("drain of a cancelled run: %+v", got)
	}
	ack := h.request(delegate.EnvelopeInboxAck, delegate.InboxRequest{IDs: []string{"carried"}})
	for range 2 {
		if got := h.serve(ack); !got.Complete || h.relay.InboxOwed() {
			t.Fatalf("acknowledgement in a cancelled run: %+v", got)
		}
	}
	rows, err := h.store.ListQueuedMessages(h.ctx, h.run)
	if err != nil || len(rows) != 2 || rows[0].Status != store.QueuedMessageStatusConsumed || rows[1].Status != store.QueuedMessageStatusQueued {
		t.Fatalf("rows: %+v %v", rows, err)
	}
	h.takeover()
	if _, err := h.relay.ServeInbox(h.ctx, h.request(delegate.EnvelopeInboxDrain, delegate.InboxRequest{})); !errors.Is(err, store.ErrRunConflict) {
		t.Fatalf("drain after the next execution started: %v", err)
	}
}

// An unchanged inbox is not loaded again, and a drain that did not reach the
// end of its selection does not count as having read it.
func TestInboxRelayDoorbell(t *testing.T) {
	t.Parallel()
	h := newRelayHarness(t)
	h.enqueue("one", "first")
	h.enqueue("two", "second")
	// Another node's message is no part of the selection, not even a page.
	if err := h.store.AppendQueuedMessage(h.ctx, h.run, store.QueuedUserMessage{ID: "other", NodeID: "b", Text: "other", QueuedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	page := h.request(delegate.EnvelopeInboxDrain, delegate.InboxRequest{})
	if got := h.serve(page); !got.More || h.relay.hook.versionSeen {
		t.Fatalf("partial read recorded: %+v", got)
	}
	h.serve(h.request(delegate.EnvelopeInboxDrain, delegate.InboxRequest{After: page.ID}))
	// The deliveries rang the bell themselves: one more load, then none.
	for range 4 {
		if got := h.serve(h.request(delegate.EnvelopeInboxDrain, delegate.InboxRequest{})); !got.Complete || len(got.Items) != 0 {
			t.Fatalf("empty drain: %+v", got)
		}
	}
	if h.store.loads != 2 {
		t.Fatalf("%d loads for two versions", h.store.loads)
	}
	h.enqueue("three", "third")
	if got := h.serve(h.request(delegate.EnvelopeInboxDrain, delegate.InboxRequest{})); len(got.Items) != 1 || h.store.loads != 3 {
		t.Fatalf("new message missed: %+v, %d loads", got, h.store.loads)
	}
}

// A text the store accepts crosses, whatever it holds: a row the relay calls
// unreadable ends the turn.
func TestInboxFragmentsAcceptAnyText(t *testing.T) {
	t.Parallel()
	for text, want := range map[string]string{"": "", "a\xffb": "a\uFFFDb"} {
		parts, err := inboxFragments(store.QueuedUserMessage{ID: "id", Text: text})
		if err != nil || len(parts) != 1 || parts[0].Text != want || !parts[0].Final {
			t.Fatalf("%q: %+v %v", text, parts, err)
		}
	}
}
