package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// drainFaultStore fails the status write of one message ID. landed applies
// the write before reporting the failure; listFails also fails the re-read.
type drainFaultStore struct {
	RunStore
	failID    string
	status    QueuedMessageStatus
	landed    bool
	listFails bool
	conflict  bool
	// notApplied marks the failure as a write that never ran, while
	// another drainer delivers the row meanwhile.
	notApplied bool
	// rereadAs, when set, is the status the re-read shows for failID;
	// rereadGone hides failID from the re-read.
	rereadAs   QueuedMessageStatus
	rereadGone bool
	rereadID   string
}

var errDrainFault = errors.New("injected status write failure")

func (s *drainFaultStore) UpdateQueuedMessageStatus(ctx context.Context, runID, msgID string, status QueuedMessageStatus, from ...QueuedMessageStatus) error {
	if msgID != s.failID || status != s.status {
		return s.RunStore.UpdateQueuedMessageStatus(ctx, runID, msgID, status, from...)
	}
	s.failID = ""
	s.rereadID = msgID
	if s.conflict {
		return ErrQueuedMessageStatusConflict
	}
	if s.notApplied {
		if err := s.RunStore.UpdateQueuedMessageStatus(ctx, runID, msgID, status, from...); err != nil {
			return err
		}
		return fmt.Errorf("%w: %w", ErrQueuedWriteNotApplied, errDrainFault)
	}
	if s.landed {
		if err := s.RunStore.UpdateQueuedMessageStatus(ctx, runID, msgID, status, from...); err != nil {
			return err
		}
	}
	return errDrainFault
}

func (s *drainFaultStore) ListQueuedMessages(ctx context.Context, runID string) ([]QueuedUserMessage, error) {
	if s.listFails {
		return nil, errors.New("injected re-read failure")
	}
	rows, err := s.RunStore.ListQueuedMessages(ctx, runID)
	if err != nil || s.rereadID == "" {
		return rows, err
	}
	out := rows[:0:0]
	for _, r := range rows {
		if r.ID == s.rereadID {
			if s.rereadGone {
				continue
			}
			if s.rereadAs != "" {
				r.Status = s.rereadAs
			}
		}
		out = append(out, r)
	}
	return out, nil
}

func drainFaultFixture(t *testing.T, ids ...string) (*FilesystemRunStore, string) {
	t.Helper()
	s := tmpStore(t)
	const runID = "run-drain-fault"
	base := time.Now().UTC()
	for i, id := range ids {
		if err := s.AppendQueuedMessage(t.Context(), runID, QueuedUserMessage{ID: id, Text: "t-" + id, QueuedAt: base.Add(time.Duration(i) * time.Millisecond)}); err != nil {
			t.Fatal(err)
		}
	}
	return s, runID
}

func queuedStatus(t *testing.T, s RunStore, runID, id string) QueuedMessageStatus {
	t.Helper()
	rows, err := s.ListQueuedMessages(t.Context(), runID)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if r.ID == id {
			return r.Status
		}
	}
	t.Fatalf("message %s not in the inbox", id)
	return ""
}

// A delivery write that failed is settled by re-reading its row, and every
// row this drain marked delivered is returned, error or not.
func TestDrainPendingSettlesAFailedDeliveryWrite(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		fault     drainFaultStore
		wantIDs   []string
		wantErr   bool
		secondRow QueuedMessageStatus
		thirdRow  QueuedMessageStatus
	}{
		// The commit landed while the client saw an error: the row is
		// delivered, so it is handed on with the rest.
		{"landed", drainFaultStore{landed: true}, []string{"m1", "m2", "m3"}, false, QueuedMessageStatusDelivered, QueuedMessageStatusDelivered},
		// The write never reached the store: the drain stops, returns what
		// it already delivered, and leaves the rest queued.
		{"lost", drainFaultStore{}, []string{"m1"}, true, QueuedMessageStatusQueued, QueuedMessageStatusQueued},
		// Neither the write nor the re-read can be confirmed.
		{"unconfirmed", drainFaultStore{landed: true, listFails: true}, []string{"m1"}, true, QueuedMessageStatusDelivered, QueuedMessageStatusQueued},
		// Another writer moved the row first: skipped, not an error.
		{"conflict", drainFaultStore{conflict: true}, []string{"m1", "m3"}, false, QueuedMessageStatusQueued, QueuedMessageStatusDelivered},
		// The write never ran while another drainer delivered the row: the
		// re-read's "delivered" is not ours, so the drain stops instead of
		// handing it on a second time.
		{"not-applied", drainFaultStore{notApplied: true}, []string{"m1"}, true, QueuedMessageStatusDelivered, QueuedMessageStatusQueued},
		// The re-read shows the row settled by another writer: an operator
		// cancel or another node's consumption is not handed on.
		{"reread-cancelled", drainFaultStore{rereadAs: QueuedMessageStatusCancelled}, []string{"m1", "m3"}, false, QueuedMessageStatusQueued, QueuedMessageStatusDelivered},
		{"reread-consumed", drainFaultStore{rereadAs: QueuedMessageStatusConsumed}, []string{"m1", "m3"}, false, QueuedMessageStatusQueued, QueuedMessageStatusDelivered},
		// The row vanished from the inbox: the drain says so.
		{"reread-gone", drainFaultStore{rereadGone: true}, []string{"m1"}, true, QueuedMessageStatusQueued, QueuedMessageStatusQueued},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s, runID := drainFaultFixture(t, "m1", "m2", "m3")
			fault := tc.fault
			fault.RunStore, fault.failID, fault.status = s, "m2", QueuedMessageStatusDelivered
			msgs, ids, err := DrainPendingMessagesForNode(t.Context(), &fault, nil, runID, "")
			if (err != nil) != tc.wantErr || (err != nil && !errors.Is(err, errDrainFault)) {
				t.Fatalf("err = %v, want error=%t naming the write failure", err, tc.wantErr)
			}
			if !slices.Equal(ids, tc.wantIDs) || len(msgs) != len(ids) {
				t.Fatalf("drained %v (%d messages), want %v", ids, len(msgs), tc.wantIDs)
			}
			if got := queuedStatus(t, s, runID, "m2"); got != tc.secondRow {
				t.Fatalf("m2 is %s, want %s", got, tc.secondRow)
			}
			if got := queuedStatus(t, s, runID, "m3"); got != tc.thirdRow {
				t.Fatalf("m3 is %s, want %s", got, tc.thirdRow)
			}
			texts, tids, terr := DrainPendingForNode(t.Context(), s, nil, runID, "")
			if terr != nil {
				t.Fatal(terr)
			}
			for _, id := range tids {
				if slices.Contains(ids, id) {
					t.Fatalf("message %s delivered twice (%v)", id, texts)
				}
			}
		})
	}
}

// DrainPendingForNode keeps the messages a failing drain already delivered.
func TestDrainPendingForNodeReturnsPartialDelivery(t *testing.T) {
	t.Parallel()
	s, runID := drainFaultFixture(t, "m1", "m2")
	fault := &drainFaultStore{RunStore: s, failID: "m2", status: QueuedMessageStatusDelivered}
	texts, ids, err := DrainPendingForNode(t.Context(), fault, nil, runID, "")
	if !errors.Is(err, errDrainFault) || !slices.Equal(ids, []string{"m1"}) || !slices.Equal(texts, []string{"t-m1"}) {
		t.Fatalf("texts=%v ids=%v err=%v, want m1 delivered and the failure", texts, ids, err)
	}
}

// MarkConsumed reports a failed acknowledgement and returns its ID for a
// later attempt; the rows it acknowledged are consumed.
func TestMarkConsumedReturnsUnacknowledgedIDs(t *testing.T) {
	t.Parallel()
	s, runID := drainFaultFixture(t, "m1", "m2")
	if _, _, err := DrainPendingForNode(t.Context(), s, nil, runID, ""); err != nil {
		t.Fatal(err)
	}
	fault := &drainFaultStore{RunStore: s, failID: "m1", status: QueuedMessageStatusConsumed}
	unacked, err := MarkConsumed(t.Context(), fault, nil, runID, []string{"m1", "m2", "gone"})
	if !errors.Is(err, errDrainFault) || !errors.Is(err, ErrQueuedMessageNotFound) || !slices.Equal(unacked, []string{"m1"}) {
		t.Fatalf("unacked=%v err=%v, want m1 kept and both failures reported", unacked, err)
	}
	if got := queuedStatus(t, s, runID, "m1"); got != QueuedMessageStatusDelivered {
		t.Fatalf("m1 is %s, want delivered", got)
	}
	if got := queuedStatus(t, s, runID, "m2"); got != QueuedMessageStatusConsumed {
		t.Fatalf("m2 is %s, want consumed", got)
	}
}

// A status write the filesystem store refuses before writing (here, an ended
// context) says it never ran.
func TestFilesystemQueuedWriteRefusedBeforeWritingIsMarked(t *testing.T) {
	t.Parallel()
	s, runID := drainFaultFixture(t, "m1")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	err := s.UpdateQueuedMessageStatus(ctx, runID, "m1", QueuedMessageStatusDelivered, QueuedMessageStatusQueued)
	if !errors.Is(err, ErrQueuedWriteNotApplied) {
		t.Fatalf("want a write marked not applied, got %v", err)
	}
	if got := queuedStatus(t, s, runID, "m1"); got != QueuedMessageStatusQueued {
		t.Fatalf("m1 is %s, want queued", got)
	}
}

// A message whose encoded row no reader could read back is refused at the
// writer, on both append paths: 2 MiB of '<' encodes to about 12 MiB, each
// '<' escaped to \u003c.
func TestQueuedMessagePastTheReaderBoundIsRefusedAtTheWriter(t *testing.T) {
	t.Parallel()
	s, runID := drainFaultFixture(t, "m1")
	huge := QueuedUserMessage{ID: "huge", Text: strings.Repeat("<", 2<<20)}
	if err := s.AppendQueuedMessage(t.Context(), runID, huge); !errors.Is(err, ErrQueuedMessageTooLarge) {
		t.Fatalf("AppendQueuedMessage: want ErrQueuedMessageTooLarge, got %v", err)
	}
	if _, err := s.AppendQueuedMessageOnce(t.Context(), runID, huge); !errors.Is(err, ErrQueuedMessageTooLarge) {
		t.Fatalf("AppendQueuedMessageOnce: want ErrQueuedMessageTooLarge, got %v", err)
	}
	pending, err := s.LoadPendingQueuedMessages(t.Context(), runID)
	if err != nil || len(pending) != 1 {
		t.Fatalf("the inbox must stay readable with its one row: %d %v", len(pending), err)
	}
}

// A row already past the reader's line bound reads as a deterministic
// failure, not as an empty inbox nor a transient error.
func TestQueuedLogPastTheLineBoundIsUnreadable(t *testing.T) {
	t.Parallel()
	s, runID := drainFaultFixture(t, "m1")
	path, err := s.userMessagesPath(runID)
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	line := fmt.Sprintf(`{"id":"poison","run_id":%q,"status":"queued","text":%q}`+"\n", runID, strings.Repeat("x", maxEventLineSize))
	if _, err := f.WriteString(line); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if filepath.Base(path) != "user_messages.jsonl" {
		t.Fatalf("unexpected inbox path %s", path)
	}
	if _, err := s.LoadPendingQueuedMessages(t.Context(), runID); !errors.Is(err, ErrQueuedMessagesUnreadable) {
		t.Fatalf("want ErrQueuedMessagesUnreadable, got %v", err)
	}
}

// landsThenOutlives applies the delivery write, then reports its failure
// only once the caller's deadline has passed: a commit that landed but
// outlasted the attempt.
type landsThenOutlives struct {
	RunStore
	id string
}

func (s *landsThenOutlives) UpdateQueuedMessageStatus(ctx context.Context, runID, msgID string, status QueuedMessageStatus, from ...QueuedMessageStatus) error {
	if msgID != s.id || status != QueuedMessageStatusDelivered {
		return s.RunStore.UpdateQueuedMessageStatus(ctx, runID, msgID, status, from...)
	}
	s.id = ""
	if err := s.RunStore.UpdateQueuedMessageStatus(context.WithoutCancel(ctx), runID, msgID, status, from...); err != nil {
		return err
	}
	<-ctx.Done()
	return errors.New("commit outcome unknown: timed out")
}

// A write that landed and reports its error after the caller's deadline is
// still confirmed by the re-read, and its row handed on.
func TestDrainPendingSettlesAWriteThatOutlivedTheDeadline(t *testing.T) {
	t.Parallel()
	s, runID := drainFaultFixture(t, "m1")
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	_, ids, err := DrainPendingMessagesForNode(ctx, &landsThenOutlives{RunStore: s, id: "m1"}, nil, runID, "")
	if err != nil || !slices.Equal(ids, []string{"m1"}) {
		t.Fatalf("drained %v err %v, want m1 confirmed and handed on", ids, err)
	}
}

// The writer's bound is the reader's: a row encoded exactly at the bound is
// accepted and stays readable through a status transition, one byte more
// is refused.
func TestQueuedMessageBoundIsTheReadersBound(t *testing.T) {
	t.Parallel()
	s, runID := drainFaultFixture(t)
	sized := func(id string, encoded int) QueuedUserMessage {
		t.Helper()
		msg := QueuedUserMessage{ID: id, Text: "x", QueuedAt: time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC)}
		probe := msg
		if err := NormalizeQueuedForAppend(&probe, runID); err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(probe)
		if err != nil {
			t.Fatal(err)
		}
		msg.Text = strings.Repeat("x", 1+encoded-len(raw))
		return msg
	}
	if err := s.AppendQueuedMessage(t.Context(), runID, sized("past", MaxQueuedMessageEncodedBytes+1)); !errors.Is(err, ErrQueuedMessageTooLarge) {
		t.Fatalf("one byte past the bound: want ErrQueuedMessageTooLarge, got %v", err)
	}
	if err := s.AppendQueuedMessage(t.Context(), runID, sized("at", MaxQueuedMessageEncodedBytes)); err != nil {
		t.Fatalf("a row at the bound is refused: %v", err)
	}
	msgs, _, err := DrainPendingMessagesForNode(t.Context(), s, nil, runID, "")
	if err != nil || len(msgs) != 1 {
		t.Fatalf("a row at the bound does not read back: %d %v", len(msgs), err)
	}
	if _, err := MarkConsumed(t.Context(), s, nil, runID, []string{"at"}); err != nil {
		t.Fatal(err)
	}
	if got := queuedStatus(t, s, runID, "at"); got != QueuedMessageStatusConsumed {
		t.Fatalf("the row at the bound is %s after its transitions, want consumed", got)
	}
}

// A row the settle confirms after the caller's deadline is announced too:
// its user_message_delivered event reaches the run's log and the publisher.
func TestDrainPendingAnnouncesARowSettledAfterTheDeadline(t *testing.T) {
	t.Parallel()
	s := tmpStore(t)
	const runID = "run-late-settle-event"
	if _, err := s.CreateRun(t.Context(), runID, "wf", nil); err != nil {
		t.Fatal(err)
	}
	if err := s.AppendQueuedMessage(t.Context(), runID, QueuedUserMessage{ID: "m1", Text: "t-m1", QueuedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	var published []string
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	_, ids, err := DrainPendingMessagesForNode(ctx, &landsThenOutlives{RunStore: s, id: "m1"}, func(e Event) {
		if e.Type == EventUserMessageDelivered {
			published = append(published, fmt.Sprint(e.Data["id"]))
		}
	}, runID, "")
	if err != nil || !slices.Equal(ids, []string{"m1"}) {
		t.Fatalf("drained %v err %v, want m1", ids, err)
	}
	events, err := s.LoadEvents(t.Context(), runID)
	if err != nil {
		t.Fatal(err)
	}
	var logged []string
	for _, e := range events {
		if e.Type == EventUserMessageDelivered {
			logged = append(logged, fmt.Sprint(e.Data["id"]))
		}
	}
	if !slices.Equal(published, []string{"m1"}) || !slices.Equal(logged, []string{"m1"}) {
		t.Fatalf("published %v, logged %v: want the late-settled m1 announced once", published, logged)
	}
}
