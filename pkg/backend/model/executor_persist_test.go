package model

import (
	"bytes"
	"reflect"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
)

func TestUnpackSession_AnchoredClawReplay(t *testing.T) {
	t.Parallel()
	const runID, slot, sessionID = "retry", "conversation", "session-1"
	ctx := WithRunID(t.Context(), runID)
	var warnings bytes.Buffer
	e := &ClawExecutor{sessions: newNodeSessionStore(), logger: iterlog.New(iterlog.LevelWarn, &warnings)}
	live := sizedStoredRounds(1, 8)
	e.sessions.save(runID, slot, live)
	e.sessions.keepAnchor(runID, slot, "") // An empty anchor still marks an active attempt.

	// This legacy replay needs both orphan repair and compaction if restored.
	messages := append(sizedStoredRounds(3, 32<<10), toolUseMessage("orphan"))
	blob, err := marshalClawPersistEnvelope(slot, sessionID, "claw:openai", messages)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.UnpackSession(ctx, delegate.BackendClaw, "wrong-id", blob); err == nil || !strings.Contains(err.Error(), "incompatible envelope") {
		t.Fatalf("mismatched session with active anchor: %v", err)
	}
	if err := e.UnpackSession(t.Context(), delegate.BackendClaw, sessionID, blob); err == nil || !strings.Contains(err.Error(), "missing runtime context") {
		t.Fatalf("missing run ID: %v", err)
	}
	if err := e.UnpackSession(ctx, delegate.BackendClaw, sessionID, blob); err != nil {
		t.Fatal(err)
	}
	if warnings.Len() != 0 {
		t.Error("discarded replay emitted warnings")
	}

	// The fingerprint alone exceeds the replay limit, so even compaction
	// cannot bring the envelope under budget. A retry must still succeed.
	oversized, err := marshalClawPersistEnvelope(slot, sessionID, strings.Repeat("x", clawPersistReplayBlobBytes), live)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.UnpackSession(ctx, delegate.BackendClaw, sessionID, oversized); err != nil {
		t.Errorf("discarded replay failed: %v", err)
	}
	if !reflect.DeepEqual(e.sessions.load(runID, slot), live) || e.sessions.anchorOf(runID, slot) == nil {
		t.Fatal("unpack changed the active conversation or lost its anchor")
	}

	e.sessions.dropAnchor(runID, slot)
	warnings.Reset()
	if err := e.UnpackSession(ctx, delegate.BackendClaw, sessionID, oversized); err == nil || !strings.Contains(err.Error(), "constrain replay") {
		t.Fatalf("unanchored oversized replay: %v", err)
	}
	if err := e.UnpackSession(ctx, delegate.BackendClaw, sessionID, blob); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(warnings.String(), "repaired claw session slot") || !strings.Contains(warnings.String(), "compacted oversized inbound claw replay") {
		t.Error("restored replay should report both repair and compaction")
	}
	got := e.sessions.load(runID, slot)
	if len(got) == 0 || reflect.DeepEqual(got, live) || validateToolPairs(got) != nil {
		t.Error("expected a restored conversation with valid tool pairs")
	}
}
