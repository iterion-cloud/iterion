package model

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/iterion-cloud/iterion/internal/envtrust"
	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// InboxStartupWindowEnv overrides DefaultInboxStartupWindow, the time a
// sandboxed claw node waits for its runner to announce the inbox relay before
// it sends the task: a Go duration; `0` never waits, and every sandboxed node
// then runs without an inbox. It is the host's tolerance for a slow container
// start, an operator setting: it is read from the process environment only.
const InboxStartupWindowEnv = "ITERION_INBOX_STARTUP_WINDOW"

// DefaultInboxStartupWindow is the wait when InboxStartupWindowEnv is unset.
// A runner that supports the relay ends it with its first write, and could
// not have read the task earlier. One that predates the relay costs each of
// its nodes the whole window.
const DefaultInboxStartupWindow = 5 * time.Second

func inboxStartupWindow() (time.Duration, error) {
	v := envtrust.Inherited(InboxStartupWindowEnv)
	if v == "" {
		return DefaultInboxStartupWindow, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil || d < 0 {
		return 0, fmt.Errorf("%s=%q is not a non-negative Go duration (0 runs sandboxed nodes without an inbox)", InboxStartupWindowEnv, v)
	}
	return d, nil
}

// inboxRelay answers one runner crossing's inbox requests through the hook
// the launcher bound. The multiplexer calls ServeInbox from one worker; only
// owed is read elsewhere.
type inboxRelay struct {
	hook *storeInboxHook
	// warn reports a store failure on the host. The runner gets its code only.
	warn func(error)
	// The selection a drain froze: the rows still to deliver, then the
	// fragments still to serve of the row delivered last.
	pending   []store.QueuedUserMessage
	fragments []delegate.InboxItem
	after     string // the request the next page continues, "" for a new drain
	version   uint64 // the inbox version read before the selection
	versioned bool

	handed  map[string]bool          // IDs handed out in full; true once settled
	history map[string]inboxExchange // the answered requests, by ID
	owed    atomic.Int64             // the handed IDs not settled yet
}
type inboxExchange struct{ request, reply delegate.Envelope }

var errInboxProtocol = errors.New("operator inbox: invalid request or continuation")

// InboxOwed reports a message the runner holds in full and has not settled.
func (r *inboxRelay) InboxOwed() bool { return r.owed.Load() > 0 }

// unsettled counts the messages delivered here and not acknowledged, one the
// runner holds in part included. It is read once the relay has ended.
func (r *inboxRelay) unsettled() int64 {
	n := r.owed.Load()
	if len(r.fragments) > 0 {
		n++
	}
	return n
}

// ServeInbox answers one request, or replays the answer its ID already got.
func (r *inboxRelay) ServeInbox(ctx context.Context, env delegate.Envelope) (delegate.Envelope, error) {
	h := r.hook
	if !h.fenced || h.activeNode == "" {
		return delegate.Envelope{}, store.ErrRunConflict
	}
	op, err := h.operationContext(ctx)
	if ended := ctx.Err(); ended != nil {
		return delegate.Envelope{}, fmt.Errorf("%w: %w", delegate.ErrInboxUnanswered, ended)
	}
	if err != nil {
		return delegate.Envelope{}, err
	}
	ctx = op
	prev, replay := r.history[env.ID]
	var req delegate.InboxRequest
	if replay {
		if prev.request.Type != env.Type || !bytes.Equal(prev.request.Data, env.Data) {
			return delegate.Envelope{}, errInboxProtocol
		}
	} else if req, err = r.request(env); err != nil {
		return delegate.Envelope{}, err
	}
	// The store fences every transition by the execution owner. An answer
	// taken from memory makes none, so its owner is checked here.
	if replay || env.Type == delegate.EnvelopeInboxDrain && len(r.fragments) > 0 {
		if err := r.checkOwner(ctx); errors.Is(err, store.ErrRunConflict) {
			return delegate.Envelope{}, store.ErrRunConflict
		} else if err != nil {
			r.warn(err)
			return delegate.Envelope{}, fmt.Errorf("%w: %w", delegate.ErrInboxUnanswered, err)
		}
	}
	if replay {
		return prev.reply, nil
	}

	var result delegate.InboxReply
	kind := delegate.EnvelopeInboxDrainResult
	if env.Type == delegate.EnvelopeInboxDrain {
		result, err = r.drain(ctx)
	} else {
		kind = delegate.EnvelopeInboxAckResult
		result, err = r.ack(ctx, env.ID, req.IDs)
	}
	if err != nil {
		return delegate.Envelope{}, err
	}
	reply, err := delegate.InboxEnvelope(kind, env.ID, result)
	if err != nil {
		return delegate.Envelope{}, err
	}
	if kind == delegate.EnvelopeInboxDrainResult {
		r.after = ""
		if result.More {
			r.after = env.ID
		}
	}
	if r.history == nil {
		r.history = make(map[string]inboxExchange)
	}
	r.history[env.ID] = inboxExchange{env, reply}
	return reply, nil
}

// request reads a request no answer was given to yet, in the one encoding a
// runner writes. A drain continues the page the last one left open, so none
// runs twice or out of order. The IDs need not follow each other: the runner
// settles a completed call past a drain that was left unanswered.
func (r *inboxRelay) request(env delegate.Envelope) (delegate.InboxRequest, error) {
	var req delegate.InboxRequest
	if env.ID == "" || json.Unmarshal(env.Data, &req) != nil {
		return req, errInboxProtocol
	}
	canonical, err := json.Marshal(req)
	if err != nil || !bytes.Equal(canonical, env.Data) {
		return req, errInboxProtocol
	}
	valid := false
	switch env.Type {
	case delegate.EnvelopeInboxDrain:
		valid = len(req.IDs) == 0 && req.After == r.after
	case delegate.EnvelopeInboxAck:
		valid = req.After == "" && len(req.IDs) > 0
	}
	if !valid {
		return req, errInboxProtocol
	}
	return req, nil
}

// checkOwner refuses an answer no transition vouches for once another
// execution holds the run.
func (r *inboxRelay) checkOwner(ctx context.Context) error {
	_, run, err := store.ObserveRun(ctx, r.hook.store, r.hook.runID)
	if err == nil && !r.hook.owner.Settles(run) {
		return store.ErrRunConflict
	}
	return err
}

func (r *inboxRelay) ack(ctx context.Context, id string, ids []string) (delegate.InboxReply, error) {
	seen := make(map[string]bool)
	var todo []string
	for _, mid := range ids {
		settled, ok := r.handed[mid]
		if !ok || seen[mid] {
			return delegate.InboxReply{}, errInboxProtocol
		}
		seen[mid] = true
		if !settled {
			todo = append(todo, mid)
		}
	}
	if _, err := delegate.InboxEnvelope(delegate.EnvelopeInboxAckResult, id, delegate.InboxReply{Unacked: todo, Error: "uncertain"}); err != nil {
		return delegate.InboxReply{}, err
	}
	h := r.hook
	left, err := store.MarkConsumed(ctx, h.store, h.publish, h.runID, todo)
	if errors.Is(err, store.ErrRunConflict) {
		return delegate.InboxReply{}, err
	}
	for _, mid := range todo {
		r.handed[mid] = true
	}
	for _, mid := range left {
		r.handed[mid] = false
	}
	r.owed.Add(int64(len(left) - len(todo)))
	out := delegate.InboxReply{Unacked: left, Complete: err == nil}
	if err != nil {
		r.warn(err)
		out.Error = "uncertain"
	}
	return out, nil
}

// failure answers a drain the store refused. A run cancelled from outside
// refuses its deliveries before the node's own stop arrives: the relay stays
// up for that stop unless another execution holds the run.
func (r *inboxRelay) failure(ctx context.Context, err error) (delegate.InboxReply, error) {
	r.pending = nil
	if errors.Is(err, store.ErrRunConflict) && errors.Is(r.checkOwner(ctx), store.ErrRunConflict) {
		return delegate.InboxReply{}, err
	}
	r.warn(err)
	code := "uncertain"
	if errors.Is(err, store.ErrQueuedMessagesUnreadable) {
		code = "unreadable"
	} else if errors.Is(err, store.ErrQueuedWriteNotApplied) {
		code = "not_applied"
	}
	return delegate.InboxReply{Error: code}, nil
}

// A page carries one whole row or one fragment. Freeze the selection once;
// a racing winner is skipped without starting another snapshot.
func (r *inboxRelay) drain(ctx context.Context) (delegate.InboxReply, error) {
	h := r.hook
	if r.after == "" {
		var err error
		if r.version, r.versioned, err = h.inboxVersion(ctx); err != nil {
			return r.failure(ctx, err)
		}
		if !r.versioned || !h.versionSeen || r.version != h.lastVersion {
			rows, err := h.store.LoadPendingQueuedMessages(ctx, h.runID)
			if err != nil {
				return r.failure(ctx, err)
			}
			for _, m := range rows {
				if m.NodeID == "" || m.NodeID == h.activeNode {
					r.pending = append(r.pending, m)
				}
			}
		}
	}
	for len(r.fragments) == 0 && len(r.pending) > 0 {
		row := r.pending[0]
		r.pending = r.pending[1:]
		parts, err := inboxFragments(row)
		if err != nil {
			return r.failure(ctx, fmt.Errorf("%w: message %q does not cross the sandbox channel: %w", store.ErrQueuedMessagesUnreadable, row.ID, err))
		}
		delivered, _, err := store.DeliverInboxPage(ctx, h.store, h.publish, h.runID, h.activeNode, []store.QueuedUserMessage{row})
		if err != nil {
			return r.failure(ctx, err)
		}
		if len(delivered) > 0 {
			r.fragments = parts
		}
	}
	if len(r.fragments) == 0 {
		if err := r.checkOwner(ctx); err != nil {
			return r.failure(ctx, err)
		}
	}
	out := delegate.InboxReply{}
	if len(r.fragments) > 0 {
		item := r.fragments[0]
		r.fragments = r.fragments[1:]
		out.Items = []delegate.InboxItem{item}
		if item.Final {
			if r.handed == nil {
				r.handed = make(map[string]bool)
			}
			r.handed[item.ID] = false
			r.owed.Add(1)
		}
	}
	out.More = len(r.pending)+len(r.fragments) > 0
	out.Complete = !out.More
	if out.Complete && r.versioned {
		h.lastVersion, h.versionSeen = r.version, true
	}
	return out, nil
}

// inboxFragments cuts a message into items whose reply fits one line of the
// channel, whatever its escaping costs.
func inboxFragments(m store.QueuedUserMessage) ([]delegate.InboxItem, error) {
	if m.ID == "" || !utf8.ValidString(m.ID) {
		return nil, errInboxProtocol
	}
	ack := delegate.InboxID(delegate.EnvelopeInboxAck, math.MaxUint64)
	if _, err := delegate.InboxEnvelope(delegate.EnvelopeInboxAckResult, ack, delegate.InboxReply{Unacked: []string{m.ID}, Error: "uncertain"}); err != nil {
		return nil, err
	}
	id := delegate.InboxID(delegate.EnvelopeInboxDrain, math.MaxUint64)
	// Offsets count the bytes the runner decodes, so the text is what JSON
	// makes of it: valid UTF-8.
	text := strings.ToValidUTF8(m.Text, string(utf8.RuneError))
	var parts []delegate.InboxItem
	for start := 0; ; {
		end := len(text)
		for {
			item := delegate.InboxItem{ID: m.ID, Text: text[start:end], Offset: start, Final: end == len(text)}
			_, err := delegate.InboxEnvelope(delegate.EnvelopeInboxDrainResult, id, delegate.InboxReply{Items: []delegate.InboxItem{item}})
			if err == nil {
				parts = append(parts, item)
				break
			}
			if !errors.Is(err, delegate.ErrEnvelopeLineTooLong) {
				return nil, err
			}
			end = start + (end-start)/2
			for end > start && !utf8.RuneStart(text[end]) {
				end--
			}
			if end == start {
				return nil, err
			}
		}
		if end == len(text) {
			return parts, nil
		}
		start = end
	}
}
