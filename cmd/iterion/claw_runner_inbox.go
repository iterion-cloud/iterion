package main

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/backend/model"
	"github.com/iterion-cloud/iterion/pkg/store"
)

const (
	// inboxRetry is the wait before a request is sent again.
	inboxRetry = 6 * time.Second
	// inboxAttempts bounds one wait. It outlasts the launcher's budget for a
	// request and the settlement of a write that failed; past it the turn
	// goes on, and the next request of the kind repeats this one.
	inboxAttempts = 5
	// inboxLateReply is the wait for a drain's reply once the end-of-turn
	// window is over: the launcher may have delivered the page by then. Its
	// budget for a request is ten seconds, and reading back a delivery whose
	// write reported a failure takes up to ten more.
	inboxLateReply = 22 * time.Second
)

// runnerInbox belongs to one generation loop. The task confirms activation;
// neither the task nor a request supplies a store address or a run ID.
type runnerInbox struct {
	dispatcher *proxyDispatcher
	window     time.Duration
	retry      time.Duration
	node       context.Context // ends with the node, not with a drain's window
	seq        uint64
	ids        []string // delivered here and not settled yet
	refused    int      // the leading ids an earlier Consume failed to settle

	// A request whose wait ended before its reply stays open. The next one
	// of its kind repeats it, so the launcher joins or replays its work: a
	// new drain would lose the page already delivered.
	openDrain, openAck *delegate.Envelope
	// The drain in progress: the page to continue after, and the message
	// whose fragments are being joined.
	after, partialID string
	partial          strings.Builder
}

func (h *runnerInbox) Bind(ctx context.Context, _ string) model.InboxHook {
	h.node = ctx
	return h
}
func (h *runnerInbox) FinalDrainWindow() (time.Duration, error) { return h.window, nil }

// exchange sends req, or the request left open by an earlier wait, and returns
// the reply with its ID. A reply that names a failure is no error here. The
// end of a drain's window stops neither a request already sent nor the rest
// of a message begun: its row is delivered, and no other drain selects it.
func (h *runnerInbox) exchange(ctx context.Context, open **delegate.Envelope, kind, result delegate.EnvelopeType, req delegate.InboxRequest) (delegate.InboxReply, string, error) {
	if err := ctx.Err(); err != nil && h.partialID == "" {
		return delegate.InboxReply{}, "", err
	}
	if *open == nil {
		env, err := delegate.InboxEnvelope(kind, delegate.InboxID(kind, h.seq+1), req)
		if err != nil {
			return delegate.InboxReply{}, "", err
		}
		h.seq++
		*open = &env
	}
	env := **open
	reply, err := h.await(ctx, env)
	if err != nil && kind == delegate.EnvelopeInboxDrain && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		late, cancel := context.WithTimeout(h.node, inboxLateReply)
		defer cancel()
		reply, err = h.await(late, env)
	}
	if err != nil {
		return delegate.InboxReply{}, "", err
	}
	*open = nil
	var out delegate.InboxReply
	if reply.Type != result || json.Unmarshal(reply.Data, &out) != nil || out.Complete && (out.More || out.Error != "") {
		return delegate.InboxReply{}, "", store.ErrQueuedMessagesUnreadable
	}
	return out, env.ID, nil
}

// await sends env until its reply comes or ctx ends.
func (h *runnerInbox) await(ctx context.Context, env delegate.Envelope) (delegate.Envelope, error) {
	for range inboxAttempts {
		wait, cancel := context.WithTimeout(ctx, h.retry)
		reply, err := h.dispatcher.call(wait, env)
		cancel()
		if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
			continue
		}
		return reply, err
	}
	return delegate.Envelope{}, errors.New("runner: the launcher did not answer the inbox request")
}

// inboxReplyError rebuilds the store failure a reply's code names.
func inboxReplyError(code string) error {
	switch code {
	case "":
		return nil
	case "not_applied":
		return store.ErrQueuedWriteNotApplied
	case "uncertain":
		return errors.New("runner: the launcher could not read or settle the operator inbox (its log names the cause)")
	default:
		return store.ErrQueuedMessagesUnreadable
	}
}

// Drain follows the launcher's pages to the end of the selection it froze.
// It returns the whole messages it read, also with an error. A drain cut
// before a reply resumes at the next call: the launcher may have delivered
// its page already.
func (h *runnerInbox) Drain(ctx context.Context) ([]string, error) {
	var texts []string
	resumed := h.openDrain != nil || h.after != ""
	for {
		page, id, err := h.exchange(ctx, &h.openDrain, delegate.EnvelopeInboxDrain, delegate.EnvelopeInboxDrainResult, delegate.InboxRequest{After: h.after})
		if err != nil {
			return texts, err
		}
		h.after = id
		if err = inboxReplyError(page.Error); err == nil {
			err = h.readPage(page, &texts)
		}
		if err == nil && page.More {
			continue
		}
		h.after, h.partialID = "", ""
		h.partial.Reset()
		if err == nil && resumed && len(texts) == 0 {
			// The end of an older selection does not prove the inbox empty.
			resumed = false
			continue
		}
		return texts, err
	}
}

func (h *runnerInbox) readPage(page delegate.InboxReply, texts *[]string) error {
	if page.Complete == page.More || page.More && len(page.Items) == 0 || len(page.Unacked) > 0 {
		return store.ErrQueuedMessagesUnreadable
	}
	for _, item := range page.Items {
		if item.ID == "" || h.partialID != "" && h.partialID != item.ID || item.Offset != h.partial.Len() || !item.Final && item.Text == "" {
			return store.ErrQueuedMessagesUnreadable
		}
		h.partialID = item.ID
		h.partial.WriteString(item.Text)
		if item.Final {
			*texts = append(*texts, h.partial.String())
			h.ids = append(h.ids, item.ID)
			h.partialID = ""
			h.partial.Reset()
		}
	}
	if page.Complete && h.partialID != "" {
		return store.ErrQueuedMessagesUnreadable
	}
	return nil
}

// Consume acknowledges every delivered message, one per request so a reply
// always fits. The IDs the launcher could not settle stay for the next call;
// an ID it says no retry can settle is reported and dropped.
func (h *runnerInbox) Consume(ctx context.Context) error {
	h.refused = len(h.ids)
	return h.RetryAcks(ctx)
}

// RetryAcks is Consume without the messages drained since the last one.
func (h *runnerInbox) RetryAcks(ctx context.Context) error {
	due, later := h.ids[:h.refused], h.ids[h.refused:]
	var unacked []string
	var errs []error
	for len(due) > 0 {
		cut := h.openAck != nil
		reply, _, err := h.exchange(ctx, &h.openAck, delegate.EnvelopeInboxAck, delegate.EnvelopeInboxAckResult, delegate.InboxRequest{IDs: due[:1]})
		if err != nil {
			errs = append(errs, err)
			break
		}
		if err := inboxReplyError(reply.Error); err != nil {
			if cut && slices.Contains(reply.Unacked, due[0]) {
				// The outcome of the attempt an earlier wait gave up on.
				// This call still has its own to make.
				continue
			}
			errs = append(errs, err)
			if slices.Contains(reply.Unacked, due[0]) {
				unacked = append(unacked, due[0])
			}
		}
		due = due[1:]
	}
	// A cut request names the first ID due: it stays first.
	h.refused = len(due) + len(unacked)
	h.ids = slices.Concat(due, unacked, later)
	return errors.Join(errs...)
}
