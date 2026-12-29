package delegate

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"
)

// InboxRequest has no routing fields. Only the launcher selects rows.
type InboxRequest struct {
	After string   `json:"after,omitempty"`
	IDs   []string `json:"ids,omitempty"`
}

type InboxItem struct {
	ID     string `json:"id"`
	Text   string `json:"text"`
	Offset int    `json:"offset"`
	Final  bool   `json:"final"`
}

type InboxReply struct {
	Items    []InboxItem `json:"items,omitempty"`
	More     bool        `json:"more"`
	Complete bool        `json:"complete"`
	Error    string      `json:"error,omitempty"`
	Unacked  []string    `json:"unacked,omitempty"`
}

func InboxEnvelope(kind EnvelopeType, id string, body any) (Envelope, error) {
	data, err := json.Marshal(body)
	if err != nil {
		return Envelope{}, err
	}
	env := Envelope{Type: kind, ID: id, Data: data}
	return env, CheckEnvelopeLine(env)
}

func InboxID(kind EnvelopeType, n uint64) string {
	if kind == EnvelopeInboxAck {
		return fmt.Sprintf("inbox-ack-%d", n)
	}
	return fmt.Sprintf("inbox-drain-%d", n)
}

const EnvelopeCancelGeneration EnvelopeType = "cancel_generation"
const EnvelopeRunnerCapabilities EnvelopeType = "runner_capabilities"
const InboxRelayV1 = "inbox_relay_v1"

// InboxServer answers one crossing's inbox requests on the launcher.
type InboxServer interface {
	// ServeInbox answers one request. [ErrInboxUnanswered] sends no reply:
	// the runner repeats the request. Any other error ends the crossing.
	ServeInbox(context.Context, Envelope) (Envelope, error)
	// InboxOwed reports that a message handed to the runner in full still
	// waits for its settlement. It is safe during ServeInbox.
	InboxOwed() bool
}

// ErrInboxUnanswered leaves a request open. The runner repeats the same ID
// and contents, so nothing is lost and no selection runs twice.
var ErrInboxUnanswered = errors.New("delegate: inbox request left unanswered")

// ErrRunnerEnded is NegotiateInbox's reason when the runner's stream ended or
// broke first, or already holds its result (an older runner refusing a
// preamble). Run reports how: there is nobody left to send a task to.
var ErrRunnerEnded = fmt.Errorf("the runner ended before it announced %s", InboxRelayV1)

type startupFrame struct {
	env Envelope
	err error
}

// NegotiateInbox starts the first read after preambles but before the task,
// and installs server when the runner announces [InboxRelayV1] within wait.
// Otherwise it returns why the crossing has no inbox: a reason, never the
// crossing's failure. Whatever the first read holds, an announcement that
// comes too late or the end of the stream, is left to Run.
func (m *Multiplexer) NegotiateInbox(ctx context.Context, wait time.Duration, server InboxServer) error {
	if wait <= 0 {
		return errors.New("the startup window is disabled")
	}
	first := make(chan startupFrame, 1)
	m.first = first
	go func() { env, err := m.reader.Read(); first <- startupFrame{env, err} }()
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return fmt.Errorf("the runner did not announce %s within %s", InboxRelayV1, wait)
	case f := <-first:
		if f.err != nil || f.env.Type != EnvelopeRunnerCapabilities {
			first <- f
			if f.err != nil || f.env.Type == EnvelopeResult {
				return ErrRunnerEnded
			}
			return fmt.Errorf("the runner started without announcing %s", InboxRelayV1)
		}
		m.first = nil
		var caps []string
		if f.env.ID != "" || json.Unmarshal(f.env.Data, &caps) != nil || !slices.Contains(caps, InboxRelayV1) {
			return fmt.Errorf("the runner does not support %s", InboxRelayV1)
		}
		m.handler.Inbox = server
		return nil
	}
}

const (
	// inboxRequestBudget bounds one request, its time in the queue included.
	inboxRequestBudget = 10 * time.Second
	// InboxSettleGrace lets the runner make its one exit acknowledgement
	// (ten seconds) and report its result after its generation is stopped.
	InboxSettleGrace = 12 * time.Second
)

type inboxJob struct {
	env     Envelope
	expires time.Time
}

// inboxLane serves inbox requests on a worker of their own: a slow store
// holds neither the reader nor a model, tool or approval reply.
type inboxLane struct {
	server InboxServer
	write  func(Envelope) // reports its own failure
	jobs   chan inboxJob

	mu   sync.Mutex
	open map[string]Envelope // accepted and not answered yet, by ID
}

func newInboxLane(server InboxServer, write func(Envelope)) *inboxLane {
	return &inboxLane{server: server, write: write, jobs: make(chan inboxJob, multiplexerPendingCalls), open: make(map[string]Envelope)}
}

// accept queues a request. A repeat of one still open joins it: the pending
// reply answers both.
func (l *inboxLane) accept(env Envelope) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if prev, ok := l.open[env.ID]; ok {
		if prev.Type != env.Type || !bytes.Equal(prev.Data, env.Data) {
			return errors.New("delegate: inbox request changed under its ID")
		}
		return nil
	}
	select {
	case l.jobs <- inboxJob{env, time.Now().Add(inboxRequestBudget)}:
		l.open[env.ID] = env
		return nil
	default:
		return errors.New("delegate: inbox relay queue full")
	}
}

// serve runs until ctx ends or the server refuses a request. Drains stop with generation;
// acknowledgements of completed calls do not.
func (l *inboxLane) serve(ctx, generation context.Context) error {
	for {
		var job inboxJob
		select {
		case <-ctx.Done():
			return nil
		case job = <-l.jobs:
		}
		parent := ctx
		if job.env.Type == EnvelopeInboxDrain {
			parent = generation
		}
		// Cancelled by a timer: a store client may read a context deadline
		// as leave to retry until then.
		op, cancel := context.WithCancel(parent)
		timer := time.AfterFunc(time.Until(job.expires), cancel)
		if !time.Now().Before(job.expires) {
			cancel()
		}
		reply, err := l.server.ServeInbox(op, job.env)
		timer.Stop()
		cancel()
		// Closed before the write: a repeat read from here on is served
		// again, from the server's memory of its reply.
		l.mu.Lock()
		delete(l.open, job.env.ID)
		l.mu.Unlock()
		if errors.Is(err, ErrInboxUnanswered) {
			continue
		}
		if err != nil {
			return err
		}
		l.write(reply)
	}
}
