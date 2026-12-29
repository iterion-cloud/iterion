package model

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/errtrack"
	"github.com/iterion-cloud/iterion/pkg/store"
)

const announceInbox = `printf '%s\n' '{"type":"runner_capabilities","data":["inbox_relay_v1"]}'` + "\n"

// crossInbox runs one scripted runner for a node bound to h's inbox.
func crossInbox(ctx context.Context, h *relayHarness, publish func(store.Event), script string, args ...string) (delegate.Result, string, error) {
	h.t.Helper()
	var logs strings.Builder
	b := loggedTestClawBackend(&logs)
	WithInbox(&StoreInboxBinder{Store: h.store, Publish: publish})(b)
	res, err := b.executeViaSandboxRunner(ctx, delegate.Task{
		NodeID: "a", Model: "openai/gpt-5", WorkDir: h.t.TempDir(), Sandbox: &scriptedSandbox{script: script, args: args},
	})
	return res, logs.String(), err
}

// A runner that dies before it announces anything is reported as it is
// without an inbox: by its exit and its own words.
func TestSandboxInboxKeepsTheDiagnosticsOfAnEarlyExit(t *testing.T) {
	t.Parallel()
	h := newRelayHarness(t)
	_, _, err := crossInbox(h.node, h, func(e store.Event) { t.Errorf("a dead runner is no unbound inbox: %+v", e) },
		"echo 'iterion: no such image' >&2; exit 3")
	if err == nil || !strings.Contains(err.Error(), "no such image") || !strings.Contains(err.Error(), "exit status 3") {
		t.Fatalf("early exit: %v", err)
	}
}

// An older runner answers a preamble it does not know with its result and
// exits: the node fails on that answer, and no task is sent to a closed pipe.
func TestSandboxInboxReportsARunnerThatRefusesItsPreamble(t *testing.T) {
	t.Parallel()
	h := newRelayHarness(t)
	const refusal = `unexpected envelope "workspace_trust" before task`
	_, _, err := crossInbox(h.node, h, func(e store.Event) { t.Errorf("a runner that ended is no unbound inbox: %+v", e) },
		`cat "$1"; exit 1`, resultEnvelopeFile(t, t.TempDir(), delegate.IOResult{Error: refusal}))
	if err == nil || !strings.Contains(err.Error(), refusal) || isDelegateRetryable(err) {
		t.Fatalf("refused preamble: %v", err)
	}
}

// A crossing gets the inbox of its own node under its run's owner, or none: a
// context without an owner, or one that names another node, relays nothing and
// says so once.
func TestSandboxInboxNeedsItsNodeAndOwner(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, node, reason string
		owned              bool
	}{
		{"no owner", "a", "execution owner", false},
		{"another node", "recovery", "differs from task node", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newRelayHarness(t)
			h.enqueue("one", "first")
			ctx := h.node
			if !tc.owned {
				ctx = WithInboxIdentity(h.ctx, h.run, "a")
			}
			var reasons []string
			b := loggedTestClawBackend(new(strings.Builder))
			WithInbox(&StoreInboxBinder{Store: h.store, Publish: func(e store.Event) {
				reason, _ := e.Data["reason"].(string)
				reasons = append(reasons, reason)
			}})(b)
			res, err := b.Execute(ctx, delegate.Task{
				NodeID: tc.node, Model: "openai/gpt-5", WorkDir: t.TempDir(),
				Sandbox: &scriptedSandbox{args: []string{resultEnvelopeFile(t, t.TempDir(), delegate.IOResult{Output: map[string]any{"verdict": "ok"}})}, script: announceInbox + `IFS= read -r task
case "$task" in *inbox_relay_v1*) echo "an inbox crossed" >&2; exit 9;; esac
cat "$1"
`},
			})
			if err != nil || res.Output["verdict"] != "ok" {
				t.Fatalf("crossing: %v %v", res.Output, err)
			}
			if len(reasons) != 1 || !strings.Contains(reasons[0], tc.reason) {
				t.Fatalf("reported: %q", reasons)
			}
			rows, err := h.store.ListQueuedMessages(h.ctx, h.run)
			if err != nil || len(rows) != 1 || rows[0].Status != store.QueuedMessageStatusQueued {
				t.Fatalf("rows: %+v %v", rows, err)
			}
		})
	}
}

type heldAckStore struct {
	*faultyInbox
	held chan struct{}
}

func (s *heldAckStore) UpdateQueuedMessageStatus(ctx context.Context, runID, id string, status store.QueuedMessageStatus, expected ...store.QueuedMessageStatus) error {
	if status == store.QueuedMessageStatusConsumed {
		<-s.held
	}
	return s.faultyInbox.UpdateQueuedMessageStatus(ctx, runID, id, status, expected...)
}

// A store that holds a settlement whatever its context says keeps the relay,
// never the runner: its process ends with the settlement's grace.
func TestSandboxInboxEndsTheRunnerUnderAHeldStore(t *testing.T) {
	t.Parallel()
	h := newRelayHarness(t)
	h.enqueue("one", "first")
	st := &heldAckStore{faultyInbox: h.store, held: make(chan struct{})}
	release := sync.OnceFunc(func() { close(st.held) })
	defer release()
	cause := errors.New("the operator's cancel")
	ctx, cancel := context.WithCancelCause(h.node)
	defer cancel(nil)
	beat := filepath.Join(t.TempDir(), "beat")
	var logs strings.Builder
	b := loggedTestClawBackend(&logs)
	WithInbox(&StoreInboxBinder{Store: st, Publish: func(store.Event) {}})(b)
	done := make(chan error, 1)
	go func() {
		_, err := b.executeViaSandboxRunner(ctx, delegate.Task{
			NodeID: "a", Model: "openai/gpt-5", WorkDir: t.TempDir(),
			// The runner ignores its stop and works on.
			Sandbox: &scriptedSandbox{args: []string{beat}, script: announceInbox + awaitTaskEnvelope +
				`printf '%s\n' '{"type":"inbox_drain","id":"inbox-drain-1","data":{}}'
IFS= read -r _
printf '%s\n' '{"type":"inbox_ack","id":"inbox-ack-2","data":{"ids":["one"]}}'
while :; do printf . >> "$1"; sleep 0.1; done
`},
		})
		done <- err
	}()
	waitForFile(h.node, beat)
	cancel(cause)
	awaitStill(t, beat, delegate.InboxSettleGrace+clawPipeDrainGrace+10*time.Second)
	select {
	case err := <-done:
		t.Fatalf("the crossing returned under a held store: %v", err)
	default:
	}
	release()
	if err := <-done; !errors.Is(err, cause) {
		t.Fatalf("stopped crossing: %v", err)
	}
}

// Once the runner gave its result, nothing it left unsettled keeps it: one that
// lingers ends with the node, as without an inbox.
func TestSandboxInboxEndsALingeringRunner(t *testing.T) {
	t.Parallel()
	h := newRelayHarness(t)
	h.enqueue("one", "first")
	ctx, cancel := context.WithCancel(h.node)
	defer cancel()
	beat := filepath.Join(t.TempDir(), "beat")
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _, _ = crossInbox(ctx, h, func(store.Event) {}, announceInbox+awaitTaskEnvelope+
			`printf '%s\n' '{"type":"inbox_drain","id":"inbox-drain-1","data":{}}'
IFS= read -r _
cat "$1"
while IFS= read -r _; do :; done
while :; do printf . >> "$2"; sleep 0.1; done
`, resultEnvelopeFile(t, t.TempDir(), delegate.IOResult{Output: map[string]any{"verdict": "ok"}}), beat)
	}()
	waitForFile(h.node, beat)
	cancel()
	awaitStill(t, beat, delegate.InboxSettleGrace/2)
	<-done
}

// awaitStill waits until the runner that writes beat every 100 ms is gone.
func awaitStill(t *testing.T, beat string, within time.Duration) {
	t.Helper()
	limit := time.Now().Add(within)
	for last := int64(-1); ; time.Sleep(time.Second) {
		info, err := os.Stat(beat)
		if err != nil {
			t.Fatal(err)
		}
		if info.Size() == last {
			return
		}
		if last = info.Size(); time.Now().After(limit) {
			t.Fatal("the runner outlived its node")
		}
	}
}

func waitForFile(ctx context.Context, path string) {
	for ctx.Err() == nil {
		if matches, _ := filepath.Glob(path); len(matches) > 0 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// A message that no completed call carried is reported whatever ended the
// node: here a runner that leaves its last drain's message aside.
func TestSandboxInboxReportsAnUncarriedMessage(t *testing.T) {
	t.Parallel()
	for _, acked := range []bool{false, true} {
		h := newRelayHarness(t)
		h.enqueue("one", "first")
		ack := ""
		if acked {
			ack = `printf '%s\n' '{"type":"inbox_ack","id":"inbox-ack-2","data":{"ids":["one"]}}'
IFS= read -r _
`
		}
		res, logs, err := crossInbox(h.node, h, nil, announceInbox+awaitTaskEnvelope+
			`printf '%s\n' '{"type":"inbox_drain","id":"inbox-drain-1","data":{}}'
IFS= read -r _
`+ack+`cat "$1"
`, resultEnvelopeFile(t, t.TempDir(), delegate.IOResult{Output: map[string]any{"verdict": "ok"}}))
		if err != nil || res.Output["verdict"] != "ok" {
			t.Fatalf("acked=%v: %v %v\n%s", acked, res.Output, err, logs)
		}
		if strings.Contains(logs, "1 operator message(s) delivered and not acknowledged") == acked {
			t.Errorf("acked=%v: %q", acked, logs)
		}
	}
}

// The runner's answer to its stop is read whole: a finished result stands, a
// failure keeps the node's cause, and an undecided effect stays undecided.
func TestSandboxInboxReadsTheAnswerToAStop(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		result delegate.IOResult
	}{
		{"finished", delegate.IOResult{Output: map[string]any{"verdict": "ok"}}},
		{"failed", delegate.IOResult{Error: "context canceled"}},
		{"undecided", delegate.IOResult{Error: "context canceled", AmbiguousEffect: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newRelayHarness(t)
			h.enqueue("one", "first")
			cause := errors.New("the operator's cancel")
			ctx, cancel := context.WithCancelCause(h.node)
			defer cancel(nil)
			dir := t.TempDir()
			read := filepath.Join(dir, "read")
			go func() {
				waitForFile(h.node, read)
				cancel(cause)
			}()
			// The runner drains one message, answers the stop, and takes a
			// moment to exit.
			res, logs, err := crossInbox(ctx, h, nil, announceInbox+awaitTaskEnvelope+
				`printf '%s\n' '{"type":"inbox_drain","id":"inbox-drain-1","data":{}}'
IFS= read -r _
: > "$1"
IFS= read -r stop
case "$stop" in *cancel_generation*) cat "$2"; sleep 0.3;; esac
`, read, resultEnvelopeFile(t, dir, tc.result))
			switch tc.name {
			case "finished":
				if err != nil || res.Output["verdict"] != "ok" {
					t.Fatalf("a finished result was dropped: %v %v", res.Output, err)
				}
			default:
				if !errors.Is(err, cause) || errtrack.IsAmbiguousEffect(err) != tc.result.AmbiguousEffect {
					t.Fatalf("answer: %v", err)
				}
			}
			if !strings.Contains(logs, "1 operator message(s) delivered and not acknowledged") {
				t.Errorf("the open delivery is unreported: %q", logs)
			}
		})
	}
}
