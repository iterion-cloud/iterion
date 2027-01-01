package store

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"
)

// QueuedMessageStatus is the lifecycle state of a queued operator
// message. Persisted in the per-run user_messages.jsonl as a
// status-transition log; the live status of a message is the last
// status seen for its ID during reload.
type QueuedMessageStatus string

const (
	QueuedMessageStatusQueued    QueuedMessageStatus = "queued"
	QueuedMessageStatusDelivered QueuedMessageStatus = "delivered"
	QueuedMessageStatusConsumed  QueuedMessageStatus = "consumed"
	QueuedMessageStatusCancelled QueuedMessageStatus = "cancelled"
)

// QueuedUserMessage is one operator chat message queued against a
// running agent. The runtime drains pending messages between agent-
// loop iterations (claw) or at the next human pause (claude_code /
// codex). FIFO by QueuedAt.
type QueuedUserMessage struct {
	ID          string              `json:"id" bson:"id"`
	RunID       string              `json:"run_id" bson:"run_id"`
	Text        string              `json:"text" bson:"text"`
	QueuedAt    time.Time           `json:"queued_at" bson:"queued_at"`
	DeliveredAt *time.Time          `json:"delivered_at,omitempty" bson:"delivered_at,omitempty"`
	ConsumedAt  *time.Time          `json:"consumed_at,omitempty" bson:"consumed_at,omitempty"`
	CancelledAt *time.Time          `json:"cancelled_at,omitempty" bson:"cancelled_at,omitempty"`
	Status      QueuedMessageStatus `json:"status" bson:"status"`
	// TenantID mirrors Run.TenantID for cross-tenant access checks.
	TenantID string `json:"tenant_id,omitempty" bson:"tenant_id,omitempty"`
	// NodeID, when set, scopes delivery to a single workflow node: the
	// drain only releases this message while that node is the active
	// executing node, so a supervisor watching one node can't leak a
	// late steering message into the next node. Empty = run-scoped
	// (delivered at the next drain regardless of active node — the
	// behaviour for operator-typed chatbox messages).
	NodeID string `json:"node_id,omitempty" bson:"node_id,omitempty"`
	// SkillRefs is the list of bundle skill names attached to this
	// queued message. Before the engine injects the message into the
	// agent's conversation, each referenced SKILL.md is mirrored into
	// the workspace's .claude/skills/ directory so the LLM can read
	// it on the next turn. Sticky: skills stay mirrored for the rest
	// of the run (the LLM may reference them on later turns); the
	// operator removes a skill via a follow-up message with a
	// different SkillRefs list. Empty for plain-text messages.
	SkillRefs []string `json:"skill_refs,omitempty" bson:"skill_refs,omitempty"`
	// InteractionID, when set, marks this message as the delivery of an
	// async question's answer (ADR-081): it references the answered
	// Kind=async Interaction. Typed provenance — the await-resume path
	// cancels superseded deliveries by this field, never by matching
	// the message text.
	InteractionID string `json:"interaction_id,omitempty" bson:"interaction_id,omitempty"`
}

// ErrQueuedMessageNotFound is returned by UpdateQueuedMessageStatus
// when the target message ID does not exist for the given run.
var ErrQueuedMessageNotFound = errors.New("store: queued message not found")

type inboxOwnerKey struct{}

// WithInboxOwner pins relay transitions to the grant held at invocation start.
// A present but empty grant is invalid, not an unowned operation.
func WithInboxOwner(ctx context.Context, owner RunExecutionAuthority) context.Context {
	return context.WithValue(ctx, inboxOwnerKey{}, owner)
}

// InboxOwner returns the execution fence for a queued message transition.
func InboxOwner(ctx context.Context) (RunExecutionAuthority, bool) {
	a, ok := ctx.Value(inboxOwnerKey{}).(RunExecutionAuthority)
	return a, ok
}

// ErrQueuedMessageStatusConflict is returned by
// UpdateQueuedMessageStatus when the message's current status is not
// in the caller's expectedFrom whitelist (e.g. cancelling an already-
// delivered message).
var ErrQueuedMessageStatusConflict = errors.New("store: queued message status conflict")

// ErrQueuedWriteNotApplied marks a queued-message status write that failed
// before it could reach the store: the context, the run lock, the payload
// file or the run's format refused it (filesystem), or its transaction
// aborted before committing (Mongo). The row is unchanged. A write error
// without it may have landed.
var ErrQueuedWriteNotApplied = errors.New("store: queued message write not applied")

// ErrQueuedMessagesUnreadable marks an inbox read that fails the same way
// on every attempt: a row past the reader's line bound (queuedLineBound).
// Retrying cannot cure it. A log whose torn lines exceed the tolerance is
// not marked: the reader takes no lock, so an append in progress can be
// what it reads as torn.
var ErrQueuedMessagesUnreadable = errors.New("store: queued messages unreadable")

// ErrQueuedMessageTooLarge refuses a queued message whose encoded row would
// exceed MaxQueuedMessageEncodedBytes: no inbox reader could read it back.
var ErrQueuedMessageTooLarge = errors.New("store: queued message too large")

// queuedLineBound is the filesystem inbox reader's line bound
// (loadLatestQueuedMessages): the one number both the reader and the
// writer's bound derive from.
const queuedLineBound = maxEventLineSize

// queuedTransitionRoom is what a status transition adds to a row at most:
// its status and the three transition timestamps.
const queuedTransitionRoom = 4096

// MaxQueuedMessageEncodedBytes bounds a queued message's encoded row: the
// reader's line bound less the room a status transition adds, so every row
// the writer accepts stays readable through its whole lifecycle.
const MaxQueuedMessageEncodedBytes = queuedLineBound - queuedTransitionRoom

// notApplied marks err as a write that never reached the store.
func notApplied(err error) error {
	if err == nil || errors.Is(err, ErrQueuedWriteNotApplied) {
		return err
	}
	return fmt.Errorf("%w: %w", ErrQueuedWriteNotApplied, err)
}

// ---------------------------------------------------------------------------
// FilesystemRunStore impl
// ---------------------------------------------------------------------------

func (s *FilesystemRunStore) userMessagesPath(runID string) (string, error) {
	if err := sanitizePathComponent("run ID", runID); err != nil {
		return "", err
	}
	return filepath.Join(s.root, "runs", runID, "user_messages.jsonl"), nil
}

// AppendQueuedMessage adds a new queued message in "queued" status.
// The ID, RunID, Text, and QueuedAt fields must be set by the caller.
// Status is forced to "queued"; all transition timestamps are nil.
func (s *FilesystemRunStore) AppendQueuedMessage(ctx context.Context, runID string, msg QueuedUserMessage) error {
	if err := NormalizeQueuedForAppend(&msg, runID); err != nil {
		return err
	}
	_, unlock, err := s.lockRunMetadataMutation(ctx, runID)
	if err != nil {
		return err
	}
	defer unlock()
	path, err := s.openRunPayloadFile(ctx, runID, "user_messages.jsonl", true)
	if err != nil {
		return err
	}
	defer path.Close()
	if err := appendJSONL(path, msg); err != nil {
		return err
	}
	s.bumpInboxVersion(path.key)
	return nil
}

// AppendQueuedMessageOnce atomically appends msg only when its stable ID has
// never appeared in this run's transition log. It is the crash-safe delivery
// seam for producers such as supervisors: replaying an intent must not
// resurrect a message that was already delivered or consumed.
func (s *FilesystemRunStore) AppendQueuedMessageOnce(ctx context.Context, runID string, msg QueuedUserMessage) (bool, error) {
	if err := NormalizeQueuedForAppend(&msg, runID); err != nil {
		return false, err
	}
	_, unlock, err := s.lockRunMetadataMutation(ctx, runID)
	if err != nil {
		return false, err
	}
	defer unlock()
	path, err := s.openRunPayloadFile(ctx, runID, "user_messages.jsonl", true)
	if err != nil {
		return false, err
	}
	defer path.Close()
	latest, err := loadLatestQueuedMessages(path)
	if err != nil {
		return false, err
	}
	if _, exists := latest[msg.ID]; exists {
		return false, nil
	}
	if err := appendJSONL(path, msg); err != nil {
		return false, err
	}
	s.bumpInboxVersion(path.key)
	return true, nil
}

// UpdateQueuedMessageStatus transitions the latest record for msgID
// to the new status. Writes a new line (the JSONL is a transition
// log; the latest line per ID wins). Returns
// ErrQueuedMessageNotFound when the ID does not exist, and
// ErrQueuedMessageStatusConflict when the current status is not one
// of expectedFrom (when expectedFrom is non-empty).
func (s *FilesystemRunStore) UpdateQueuedMessageStatus(ctx context.Context, runID, msgID string, status QueuedMessageStatus, expectedFrom ...QueuedMessageStatus) error {
	if msgID == "" {
		return fmt.Errorf("store: queued message ID required")
	}
	parent, unlock, err := s.lockRunMetadataMutation(ctx, runID)
	if err != nil {
		return notApplied(err)
	}
	defer unlock()
	// Only an execution that holds its run takes a message from the queue.
	// What it took, it may settle after the run's end.
	if owner, fenced := InboxOwner(ctx); fenced && !owner.Matches(parent) && (status == QueuedMessageStatusDelivered || !owner.Settles(parent)) {
		return notApplied(ErrRunConflict)
	}
	path, err := s.openRunPayloadFile(ctx, runID, "user_messages.jsonl", false)
	if err != nil {
		return notApplied(err)
	}
	defer path.Close()
	latest, err := loadLatestQueuedMessages(path)
	if err != nil {
		return notApplied(err)
	}
	cur, ok := latest[msgID]
	if !ok {
		return ErrQueuedMessageNotFound
	}
	if !statusMatches(cur.Status, expectedFrom) {
		return fmt.Errorf("%w: status=%s", ErrQueuedMessageStatusConflict, cur.Status)
	}
	StampQueuedTransition(&cur, status, time.Now().UTC())
	if err := appendJSONL(path, cur); err != nil {
		return err
	}
	s.bumpInboxVersion(path.key)
	return nil
}

func statusMatches(cur QueuedMessageStatus, expectedFrom []QueuedMessageStatus) bool {
	if len(expectedFrom) == 0 {
		return true
	}
	for _, want := range expectedFrom {
		if cur == want {
			return true
		}
	}
	return false
}

// LoadPendingQueuedMessages returns the messages whose current status
// is "queued", ordered FIFO by QueuedAt. Returns an empty slice (no
// error) when the file does not exist (no messages have ever been
// queued for this run).
func (s *FilesystemRunStore) LoadPendingQueuedMessages(ctx context.Context, runID string) ([]QueuedUserMessage, error) {
	return s.readInboxRows(ctx, runID, true)
}

// ListQueuedMessages returns every message recorded for the run, in
// FIFO order by QueuedAt, with their CURRENT (latest) status. Used
// by the studio for initial inbox hydration alongside the snapshot.
func (s *FilesystemRunStore) ListQueuedMessages(ctx context.Context, runID string) ([]QueuedUserMessage, error) {
	return s.readInboxRows(ctx, runID, false)
}

func (s *FilesystemRunStore) readInboxRows(ctx context.Context, runID string, pendingOnly bool) ([]QueuedUserMessage, error) {
	// A detached settlement must not credit a successor's delivery to this grant.
	if owner, fenced := InboxOwner(ctx); fenced {
		parent, unlock, err := s.lockRunMetadataMutation(ctx, runID)
		if err != nil {
			return nil, err
		}
		defer unlock()
		if !owner.Settles(parent) {
			return nil, ErrRunConflict
		}
	}
	path, err := s.openRunPayloadFile(ctx, runID, "user_messages.jsonl", false)
	if err != nil {
		return nil, err
	}
	defer path.Close()
	latest, err := loadLatestQueuedMessages(path)
	if err != nil {
		return nil, err
	}
	out := make([]QueuedUserMessage, 0, len(latest))
	for _, m := range latest {
		if pendingOnly && m.Status != QueuedMessageStatusQueued {
			continue
		}
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].QueuedAt.Before(out[j].QueuedAt)
	})
	return out, nil
}

// ---------------------------------------------------------------------------
// JSONL helpers
// ---------------------------------------------------------------------------

func appendJSONL(path *runPayloadFile, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("store: marshal user_message: %w", err)
	}
	// O_RDWR (not O_WRONLY) so we can inspect the tail. If a prior process was
	// killed mid-write, the file ends with a torn line lacking a trailing
	// newline; appending directly would fuse our record onto it and both lines
	// become unparseable — loadLatestQueuedMessages then skips the fused line,
	// losing a status transition and re-delivering an already-handled message.
	// Insert a separator first, mirroring AppendEvent's torn-tail repair.
	f, err := path.OpenFile(os.O_APPEND|os.O_CREATE|os.O_RDWR, filePerm)
	if err != nil {
		return fmt.Errorf("store: open user_messages: %w", err)
	}
	defer f.Close()
	if info, statErr := f.Stat(); statErr == nil && info.Size() > 0 {
		last := make([]byte, 1)
		if _, err := f.ReadAt(last, info.Size()-1); err != nil {
			return fmt.Errorf("store: inspect user_messages tail: %w", err)
		}
		if last[0] != '\n' {
			if _, err := f.Write([]byte("\n")); err != nil {
				return fmt.Errorf("store: separate torn user_messages tail: %w", err)
			}
		}
	}
	if _, err := f.Write(append(data, '\n')); err != nil {
		return fmt.Errorf("store: write user_message: %w", err)
	}
	if err := f.Sync(); err != nil {
		return fmt.Errorf("store: fsync user_messages: %w", err)
	}
	return path.syncParent()
}

// NormalizeQueuedForAppend mutates msg into the canonical shape for
// AppendQueuedMessage. Validates the required fields, stamps RunID +
// Status=queued, fills QueuedAt when zero, and clears all transition
// timestamps. Shared between FilesystemRunStore and the Mongo store
// so the two paths agree on what "a freshly-queued row" looks like.
func NormalizeQueuedForAppend(msg *QueuedUserMessage, runID string) error {
	if msg.ID == "" {
		return fmt.Errorf("store: queued message ID required")
	}
	if msg.Text == "" {
		return fmt.Errorf("store: queued message text required")
	}
	msg.RunID = runID
	msg.Status = QueuedMessageStatusQueued
	if msg.QueuedAt.IsZero() {
		msg.QueuedAt = time.Now().UTC()
	}
	msg.DeliveredAt = nil
	msg.ConsumedAt = nil
	msg.CancelledAt = nil
	encoded, err := json.Marshal(msg)
	if err != nil {
		return fmt.Errorf("store: encode queued message %s: %w", msg.ID, err)
	}
	if len(encoded) > MaxQueuedMessageEncodedBytes {
		return fmt.Errorf("%w: message %s encodes to %d bytes, over the %d-byte bound", ErrQueuedMessageTooLarge, msg.ID, len(encoded), MaxQueuedMessageEncodedBytes)
	}
	return nil
}

// StampQueuedTransition flips msg.Status and the matching transition
// timestamp. Shared by both stores so the timestamp/field mapping
// stays in lockstep with the status enum.
func StampQueuedTransition(msg *QueuedUserMessage, status QueuedMessageStatus, now time.Time) {
	msg.Status = status
	switch status {
	case QueuedMessageStatusDelivered:
		msg.DeliveredAt = &now
	case QueuedMessageStatusConsumed:
		msg.ConsumedAt = &now
	case QueuedMessageStatusCancelled:
		msg.CancelledAt = &now
	}
}

// QueuedInboxVersioner is implemented by stores that can report a
// monotonically-increasing "something has changed" counter for the
// run's user-message inbox. Hot-path consumers (the agent loop's
// inbox drainer) read the version once per iteration and only re-
// load when it advanced — turning the 50-iteration tool-loop on a
// quiet run from 50 full-file scans into 50 cheap atomic reads.
//
// Stores that don't implement it force a load every iteration, which
// is correct but slower. Cloud (Mongo) stores rely on change-streams
// for liveness and need not implement this.
type QueuedInboxVersioner interface {
	QueuedInboxVersion(runID string) uint64
}

// ScopedQueuedInboxVersioner retains the caller's original run identity and
// reports a refusal instead of converting stale or unreadable data into quiet.
type ScopedQueuedInboxVersioner interface {
	QueuedInboxVersionContext(context.Context, string) (uint64, error)
}

// QueuedMessageInsertOnceStore is the optional atomic idempotency capability
// for durable message producers. Both built-in stores implement it.
type QueuedMessageInsertOnceStore interface {
	AppendQueuedMessageOnce(ctx context.Context, runID string, msg QueuedUserMessage) (inserted bool, err error)
}

func AsQueuedMessageInsertOnceStore(s RunStore) QueuedMessageInsertOnceStore {
	return capability[QueuedMessageInsertOnceStore](s)
}

// InboxEventFor builds the canonical store.Event payload for one
// inbox status transition. Used by all three event-emission sites
// (the agent-loop drainer, the runtime pauseAtHuman drainer, the
// runview Service API handlers) so the wire shape stays in lockstep.
func InboxEventFor(typ EventType, runID string, msg QueuedUserMessage) Event {
	return Event{
		Type:  typ,
		RunID: runID,
		Data: map[string]any{
			"id":           msg.ID,
			"text":         msg.Text,
			"status":       string(msg.Status),
			"queued_at":    eventInstant(&msg.QueuedAt),
			"delivered_at": eventInstant(msg.DeliveredAt),
			"consumed_at":  eventInstant(msg.ConsumedAt),
			"cancelled_at": eventInstant(msg.CancelledAt),
		},
	}
}

// AppendAndPublish appends an event to the run log and fans the
// PERSISTED copy out to any live subscriber via publish (the
// broker.Publish callback in local mode, nil in cloud mode where the
// change stream surfaces transitions). The persisted-or-drop invariant
// lives here — never publish an event the store refused.
func AppendAndPublish(ctx context.Context, s RunStore, publish func(Event), runID string, evt Event) {
	persisted, err := s.AppendEvent(ctx, runID, evt)
	if err != nil || persisted == nil {
		return
	}
	if publish != nil {
		publish(*persisted)
	}
}

// PublishInboxEvent appends an inbox status-change event to the run
// log and fans it out to any live subscriber.
func PublishInboxEvent(ctx context.Context, s RunStore, publish func(Event), typ EventType, runID string, msg QueuedUserMessage) {
	AppendAndPublish(ctx, s, publish, runID, InboxEventFor(typ, runID, msg))
}

// NewQueuedMessageID returns a short opaque ID for inbox messages.
// Time-prefix gives FIFO-friendly ordering at the filesystem level even
// when wall-clock collides; the random suffix avoids ID reuse within
// the same nanosecond.
func NewQueuedMessageID() string {
	var buf [6]byte
	if _, err := rand.Read(buf[:]); err != nil {
		// rand.Read effectively never fails on Linux; on the off
		// chance, fall back to the timestamp alone — collisions are
		// caught at AppendQueuedMessage (would clobber the FS row).
		return fmt.Sprintf("msg_%d", time.Now().UnixNano())
	}
	return fmt.Sprintf("msg_%d_%s", time.Now().UnixNano(), hex.EncodeToString(buf[:]))
}

// DrainPending moves every "queued" row in runID's inbox to
// "delivered", appending a transition row per message and emitting
// one user_message_delivered event per transition through publish.
// Returns the texts and IDs in FIFO order so a caller can both
// surface them to the LLM (texts) and later mark them consumed (ids).
// The error contract is DrainPendingMessagesForNode's: texts may come
// back together with an error, and those rows are already delivered.
func DrainPending(ctx context.Context, s RunStore, publish func(Event), runID string) (texts []string, ids []string, err error) {
	return DrainPendingForNode(ctx, s, publish, runID, "")
}

// DrainPendingForNode is the node-scoped sibling of DrainPending: only
// run-scoped messages and those tagged for activeNode are drained (see
// DrainPendingMessagesForNode). activeNode=="" reproduces DrainPending.
func DrainPendingForNode(ctx context.Context, s RunStore, publish func(Event), runID, activeNode string) (texts []string, ids []string, err error) {
	msgs, _, err := DrainPendingMessagesForNode(ctx, s, publish, runID, activeNode)
	for _, m := range msgs {
		texts = append(texts, m.Text)
		ids = append(ids, m.ID)
	}
	return texts, ids, err
}

// DrainPendingMessages is the richer sibling of DrainPending that
// returns the full QueuedUserMessage records — including the
// SkillRefs slice — so the runtime can mirror attached skills before
// injecting the message text into the agent's conversation. The
// second return value is the (ordered) IDs in the same order as
// the first slice; callers that don't need it can ignore it.
//
// All transitions to "delivered" are atomic per-row; the error
// contract is DrainPendingMessagesForNode's. FIFO by QueuedAt.
func DrainPendingMessages(ctx context.Context, s RunStore, publish func(Event), runID string) ([]QueuedUserMessage, []string, error) {
	return DrainPendingMessagesForNode(ctx, s, publish, runID, "")
}

// matchesNode reports whether this message may be delivered while
// activeNode is the executing node. A run-scoped message (NodeID=="")
// matches any node. When activeNode=="" (the drain doesn't know which
// node is active) every message matches — run-scoped fallback.
func (m QueuedUserMessage) matchesNode(activeNode string) bool {
	return activeNode == "" || m.NodeID == "" || m.NodeID == activeNode
}

// DrainPendingMessagesForNode is the node-scoped variant of
// DrainPendingMessages: only messages whose NodeID is empty (run-scoped)
// or equal to activeNode are transitioned queued→delivered; messages
// tagged for a different node stay queued until that node is active.
// activeNode=="" reproduces DrainPendingMessages exactly (run-scoped).
// FIFO by QueuedAt.
//
// A row another writer moved first (ErrQueuedMessageStatusConflict) is
// skipped. A write that never reached the store (ErrQueuedWriteNotApplied)
// stops the drain with an error: the row is unchanged, and adopting what a
// re-read shows would hand on a row another drainer delivered. Any other
// transition error is settled by re-reading the row (settleQueuedDelivery),
// because such a write can land while its caller sees an error: a row now
// "delivered" is returned, so delivery is at least once rather than lost;
// a row still "queued", gone, or unreadable stops the drain with an error.
// That error comes back WITH the messages this call already delivered:
// their rows are "delivered", so the caller must hand them on. The rows
// left behind stay "queued" for the next drain, with one exception: a row
// whose write may have landed and whose re-read failed is left as the
// write made it, possibly "delivered" and not returned.
func DrainPendingMessagesForNode(ctx context.Context, s RunStore, publish func(Event), runID, activeNode string) ([]QueuedUserMessage, []string, error) {
	pending, err := s.LoadPendingQueuedMessages(ctx, runID)
	if err != nil {
		return nil, nil, fmt.Errorf("store: load the queued messages of run %s: %w", runID, err)
	}
	return DeliverInboxPage(ctx, s, publish, runID, activeNode, pending)
}

// DeliverInboxPage applies the normal conditional transitions to a page of
// the launcher's pending snapshot, never to rows supplied by a runner.
func DeliverInboxPage(ctx context.Context, s RunStore, publish func(Event), runID, activeNode string, pending []QueuedUserMessage) ([]QueuedUserMessage, []string, error) {
	if len(pending) == 0 {
		return nil, nil, nil
	}
	msgs := make([]QueuedUserMessage, 0, len(pending))
	ids := make([]string, 0, len(pending))
	for _, m := range pending {
		if !m.matchesNode(activeNode) {
			continue
		}
		if err := s.UpdateQueuedMessageStatus(ctx, runID, m.ID, QueuedMessageStatusDelivered, QueuedMessageStatusQueued); err != nil {
			if errors.Is(err, ErrQueuedMessageStatusConflict) {
				continue
			}
			if errors.Is(err, ErrQueuedWriteNotApplied) {
				return msgs, ids, fmt.Errorf("store: deliver queued message %s of run %s: %w", m.ID, runID, err)
			}
			// The settle, and the event of a row it confirms, run outside
			// the caller's deadline: a write that landed after that
			// deadline is still confirmed and announced.
			sctx, cancel := settleContext(ctx)
			delivered, settleErr := settleQueuedDelivery(sctx, s, runID, m.ID, err)
			if settleErr != nil || !delivered {
				cancel()
				if settleErr != nil {
					return msgs, ids, settleErr
				}
				continue
			}
			StampQueuedTransition(&m, QueuedMessageStatusDelivered, time.Now().UTC())
			msgs = append(msgs, m)
			ids = append(ids, m.ID)
			PublishInboxEvent(sctx, s, publish, EventUserMessageDelivered, runID, m)
			cancel()
			continue
		}
		StampQueuedTransition(&m, QueuedMessageStatusDelivered, time.Now().UTC())
		msgs = append(msgs, m)
		ids = append(ids, m.ID)
		PublishInboxEvent(ctx, s, publish, EventUserMessageDelivered, runID, m)
	}
	return msgs, ids, nil
}

// settleQueuedDelivery reads back the row whose queued→delivered
// transition failed with cause. delivered reports a row now "delivered":
// the write landed, or a concurrent drainer delivered it, and the two
// cannot be told apart, so the caller hands it on. A row another writer
// settled ("consumed", "cancelled") is skipped. A row still "queued",
// absent, or unreadable is an error naming cause.
func settleQueuedDelivery(ctx context.Context, s RunStore, runID, msgID string, cause error) (delivered bool, err error) {
	failed := fmt.Errorf("store: deliver queued message %s of run %s: %w", msgID, runID, cause)
	rows, err := s.ListQueuedMessages(ctx, runID)
	if err != nil {
		return false, errors.Join(failed, fmt.Errorf("store: re-read queued message %s of run %s: %w", msgID, runID, err))
	}
	for _, row := range rows {
		if row.ID != msgID {
			continue
		}
		switch row.Status {
		case QueuedMessageStatusDelivered:
			return true, nil
		case QueuedMessageStatusQueued:
			return false, fmt.Errorf("%w (the row is still queued)", failed)
		default:
			return false, nil
		}
	}
	return false, fmt.Errorf("%w (the row is no longer in the inbox)", failed)
}

// settleReadTimeout bounds the settle of a failed delivery write, which
// runs outside the caller's deadline (settleContext).
const settleReadTimeout = 10 * time.Second

// settleContext keeps ctx's values but not its deadline or cancellation,
// bounded by settleReadTimeout: a write that landed and reported its error
// once the caller's deadline passed is confirmed and announced rather than
// left delivered, unreturned and unannounced.
func settleContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), settleReadTimeout)
}

// MarkConsumed transitions every id in ids from "delivered" to
// "consumed" and emits a user_message_consumed event per transition.
// The transition is conditional on "delivered", so acknowledging a row
// twice — a retry after a write that landed while reporting an error —
// writes no second transition and emits no second event: a row already
// "consumed" or "cancelled" is settled silently (settleQueuedConsume).
// It returns the IDs whose transition failed and may succeed on a later
// call, with every failure joined; an ID the store no longer holds
// (ErrQueuedMessageNotFound), or one still "queued", is reported but not
// returned for retry: no later acknowledgement can move it.
func MarkConsumed(ctx context.Context, s RunStore, publish func(Event), runID string, ids []string) (unacked []string, err error) {
	now := time.Now().UTC()
	var errs []error
	for _, id := range ids {
		if err := s.UpdateQueuedMessageStatus(ctx, runID, id, QueuedMessageStatusConsumed, QueuedMessageStatusDelivered); err != nil {
			if errors.Is(err, ErrQueuedMessageStatusConflict) {
				retry, settleErr := settleQueuedConsume(ctx, s, runID, id, err)
				if settleErr != nil {
					errs = append(errs, settleErr)
					if retry {
						unacked = append(unacked, id)
					}
				}
				continue
			}
			errs = append(errs, fmt.Errorf("store: mark queued message %s of run %s consumed: %w", id, runID, err))
			if !errors.Is(err, ErrQueuedMessageNotFound) {
				unacked = append(unacked, id)
			}
			continue
		}
		msg := QueuedUserMessage{ID: id}
		StampQueuedTransition(&msg, QueuedMessageStatusConsumed, now)
		PublishInboxEvent(ctx, s, publish, EventUserMessageConsumed, runID, msg)
	}
	return unacked, errors.Join(errs...)
}

// settleQueuedConsume reads back the row whose delivered → consumed
// transition met a status conflict. A row already "consumed" (an earlier
// acknowledgement landed) or "cancelled" is settled: nil error, nothing to
// retry, no event. A row still "queued" or no longer in the inbox is an
// error a retry cannot fix; a failed re-read is an error worth retrying.
func settleQueuedConsume(ctx context.Context, s RunStore, runID, msgID string, cause error) (retry bool, err error) {
	failed := fmt.Errorf("store: mark queued message %s of run %s consumed: %w", msgID, runID, cause)
	rows, err := s.ListQueuedMessages(ctx, runID)
	if err != nil {
		return true, errors.Join(failed, fmt.Errorf("store: re-read queued message %s of run %s: %w", msgID, runID, err))
	}
	for _, row := range rows {
		if row.ID != msgID {
			continue
		}
		switch row.Status {
		case QueuedMessageStatusConsumed, QueuedMessageStatusCancelled:
			return false, nil
		default:
			return false, fmt.Errorf("%w (the row is %s)", failed, row.Status)
		}
	}
	return false, fmt.Errorf("%w (the row is no longer in the inbox)", failed)
}

// QueuedInboxVersion returns the run's inbox revision counter. It
// advances whenever a queued-message row is appended — by THIS process
// (the in-memory counter) OR by another process (the append-only file's
// size, picked up via a cheap stat). The cross-process component is
// essential: a supervisor steering a run from a separate process (see
// pkg/supervise) appends to user_messages.jsonl through its own store
// handle, which can't bump this handle's in-memory counter — without the
// file-size term the engine's inbox drainer would fast-skip and never
// deliver the message. The file is append-only (rows are only added,
// status transitions append too), so its size is monotonic and a safe
// doorbell. Returning 0 for an unseen run is correct: any future write
// advances it.
func (s *FilesystemRunStore) QueuedInboxVersion(runID string) uint64 {
	v, _ := s.QueuedInboxVersionContext(context.Background(), runID)
	return v
}

// QueuedInboxVersionContext keys the process-local counter and the cross-handle
// file-size doorbell by the same selected physical inbox as the append paths.
func (s *FilesystemRunStore) QueuedInboxVersionContext(ctx context.Context, runID string) (uint64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	path, err := s.openRunPayloadFile(ctx, runID, "user_messages.jsonl", false)
	if err != nil {
		return 0, err
	}
	defer path.Close()
	v := s.inboxVersion[path.key]
	info, err := path.Stat()
	if os.IsNotExist(err) {
		return v, nil
	}
	if err != nil {
		return 0, err
	}
	return v + uint64(info.Size()), nil
}

// bumpInboxVersion is called by the write paths while holding s.mu.
func (s *FilesystemRunStore) bumpInboxVersion(path string) {
	s.inboxVersion[path]++
}

// loadLatestQueuedMessages folds the JSONL log into a "latest status
// per ID" map. Order within the file is the authoritative tie-breaker
// for same-ID rows.
func loadLatestQueuedMessages(path *runPayloadFile) (map[string]QueuedUserMessage, error) {
	f, err := path.Open()
	if err != nil {
		if os.IsNotExist(err) {
			return map[string]QueuedUserMessage{}, nil
		}
		return nil, fmt.Errorf("store: open user_messages: %w", err)
	}
	defer f.Close()
	out := map[string]QueuedUserMessage{}
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), queuedLineBound)
	var skipped, valid int
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}
		var m QueuedUserMessage
		if err := json.Unmarshal(line, &m); err != nil {
			// Tolerate a torn line — a crash/OOM/ENOSPC mid-append
			// leaves a partial JSON record — the same way LoadEvents
			// does, instead of bricking every inbox read
			// (LoadPendingQueuedMessages / ListQueuedMessages /
			// UpdateQueuedMessageStatus) for the rest of the run's
			// life. Wholesale corruption still fails loudly below.
			skipped++
			continue
		}
		valid++
		out[m.ID] = m
	}
	if err := scanner.Err(); err != nil {
		if errors.Is(err, bufio.ErrTooLong) {
			return nil, fmt.Errorf("%w: scan user_messages: a row exceeds %d bytes: %w", ErrQueuedMessagesUnreadable, queuedLineBound, err)
		}
		return nil, fmt.Errorf("store: scan user_messages: %w", err)
	}
	if eventsCorruptionExceeded(skipped, valid) {
		return nil, fmt.Errorf("%w: user_messages skipped=%d valid=%d", ErrEventsCorrupted, skipped, valid)
	}
	return out, nil
}
