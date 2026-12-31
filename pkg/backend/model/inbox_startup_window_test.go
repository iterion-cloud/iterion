package model

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// A runner that never announced the relay ends with the node, at once and
// for the node's own cause.
func TestSandboxInboxStopsAnOldRunnerWithTheNode(t *testing.T) {
	t.Setenv(InboxStartupWindowEnv, "20ms")
	h := newRelayHarness(t)
	h.enqueue("one", "first")
	cause := errors.New("the node's deadline")
	started := filepath.Join(t.TempDir(), "started")
	ctx, cancel := context.WithCancelCause(h.node)
	defer cancel(nil)
	var unbound []string
	go func() {
		waitForFile(h.node, started)
		cancel(cause)
	}()
	begin := time.Now()
	_, _, err := crossInbox(ctx, h, func(e store.Event) {
		if e.Type == store.EventInboxUnbound {
			reason, _ := e.Data["reason"].(string)
			unbound = append(unbound, reason)
		}
	}, awaitTaskEnvelope+`: > "$1"; exec sleep 60`, started)
	if !errors.Is(err, cause) {
		t.Fatalf("the node's cause is lost: %v", err)
	}
	if elapsed := time.Since(begin); elapsed > inboxExitAckTimeout {
		t.Fatalf("an old runner held the stopped node for %s", elapsed)
	}
	if len(unbound) != 1 || !strings.Contains(unbound[0], "within 20ms") {
		t.Fatalf("unbound: %q", unbound)
	}
	rows, err := h.store.ListQueuedMessages(h.ctx, h.run)
	if err != nil || len(rows) != 1 || rows[0].Status != store.QueuedMessageStatusQueued {
		t.Fatalf("rows: %+v %v", rows, err)
	}
}

// With no message to settle, the runner ends with its node, whether or not it
// relays an inbox: a launcher tool that ignores the cancel holds the
// launcher's return, not the work in the container.
func TestSandboxInboxEndsTheRunnerUnderAHeldTool(t *testing.T) {
	t.Setenv(InboxStartupWindowEnv, "2s")
	for name, announce := range map[string]string{"older runner": "", "nothing owed": announceInbox} {
		t.Run(name, func(t *testing.T) {
			h := newRelayHarness(t)
			held := make(chan struct{})
			release := sync.OnceFunc(func() { close(held) })
			defer release()
			cause := errors.New("the operator's cancel")
			ctx, cancel := context.WithCancelCause(h.node)
			defer cancel(nil)
			beat := filepath.Join(t.TempDir(), "beat")
			var logs strings.Builder
			b := loggedTestClawBackend(&logs)
			unbound := 0
			WithInbox(&StoreInboxBinder{Store: h.store, Publish: func(store.Event) { unbound++ }})(b)
			done, entered := make(chan error, 1), make(chan struct{})
			go func() {
				_, err := b.executeViaSandboxRunner(ctx, delegate.Task{
					NodeID: "a", Model: "openai/gpt-5", WorkDir: t.TempDir(),
					Sandbox: &scriptedSandbox{args: []string{beat}, script: announce + awaitTaskEnvelope +
						`printf '%s\n' '{"type":"tool_call","id":"call-1","data":{"name":"mcp__board__slow","input":{}}}'
while :; do printf . >> "$1"; sleep 0.1; done
`},
					ToolDefs: []delegate.ToolDef{{
						Name: "mcp__board__slow", InputSchema: json.RawMessage(`{"type":"object"}`),
						Execute: func(context.Context, json.RawMessage) (string, error) {
							close(entered)
							<-held
							return "settled", nil
						},
					}},
				})
				done <- err
			}()
			select {
			case <-entered:
			case err := <-done:
				t.Fatalf("the crossing ended before its tool ran: %v", err)
			}
			waitForFile(h.node, beat)
			cancel(cause)
			awaitStill(t, beat, delegate.InboxSettleGrace/2)
			select {
			case err := <-done:
				t.Fatalf("the crossing returned under a held tool: %v", err)
			default:
			}
			release()
			if err := <-done; !errors.Is(err, cause) {
				t.Fatalf("stopped crossing: %v", err)
			}
			if relayed := announce != ""; relayed == (unbound != 0) {
				t.Fatalf("relayed=%v, reported unbound %d times", relayed, unbound)
			}
		})
	}
}

// A runner that announces the relay after the window reads a task without it:
// the mode of a crossing does not change once it began.
func TestSandboxInboxLateAnnouncementChangesNothing(t *testing.T) {
	t.Setenv(InboxStartupWindowEnv, "20ms")
	h := newRelayHarness(t)
	h.enqueue("one", "first")
	unbound := 0
	res, _, err := crossInbox(h.node, h, func(e store.Event) {
		if e.Type == store.EventInboxUnbound {
			unbound++
		}
	}, "sleep 0.3\n"+announceInbox+`IFS= read -r task
case "$task" in *inbox_relay_v1*) echo "confirmed late" >&2; exit 9;; esac
cat "$1"
`, resultEnvelopeFile(t, t.TempDir(), delegate.IOResult{Output: map[string]any{"verdict": "ok"}}))
	if err != nil || res.Output["verdict"] != "ok" || unbound != 1 {
		t.Fatalf("late runner: %v unbound=%d err=%v", res.Output, unbound, err)
	}
	rows, err := h.store.ListQueuedMessages(h.ctx, h.run)
	if err != nil || len(rows) != 1 || rows[0].Status != store.QueuedMessageStatusQueued {
		t.Fatalf("rows: %+v %v", rows, err)
	}
}

// The runner drains under the window the operator set on the host.
func TestSandboxInboxCarriesTheFinalDrainWindow(t *testing.T) {
	t.Setenv(InboxFinalDrainWindowEnv, "7s")
	h := newRelayHarness(t)
	res, _, err := crossInbox(h.node, h, func(e store.Event) { t.Errorf("unexpected %+v", e) }, announceInbox+`IFS= read -r task
case "$task" in *'"inbox_relay_v1":7000000000'*) cat "$1";; esac
`, resultEnvelopeFile(t, t.TempDir(), delegate.IOResult{Output: map[string]any{"verdict": "ok"}}))
	if err != nil || res.Output["verdict"] != "ok" {
		t.Fatalf("window: %v %v", res.Output, err)
	}
}

func TestInboxStartupWindow(t *testing.T) {
	for value, want := range map[string]time.Duration{"": DefaultInboxStartupWindow, "0": 0, "250ms": 250 * time.Millisecond, "5": -1, "-1s": -1} {
		t.Setenv(InboxStartupWindowEnv, value)
		got, err := inboxStartupWindow()
		if (want < 0) != (err != nil) || err == nil && got != want {
			t.Errorf("%q: %s %v", value, got, err)
		}
	}
}
