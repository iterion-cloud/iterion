package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/lease"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/storetest"
)

// irCopyStore is a run store that records IR copies (an in-memory ledger)
// and holds their objects in a map — the shape of the cloud store for the
// reaper and the DLQ replay.
type irCopyStore struct {
	store.RunStore
	*store.MemIRCopyLedger
	mu        sync.Mutex
	objects   map[string][]byte
	deleteErr error
	deletes   int
	onDelete  func()
	onRead    func(key string)
	adopt     func(after string, limit int) (store.IRCopyAdoption, error)
}

func (s *irCopyStore) AdoptIRCopies(_ context.Context, after string, limit int) (store.IRCopyAdoption, error) {
	return s.adopt(after, limit)
}

func newIRCopyStore(rs store.RunStore) *irCopyStore {
	return &irCopyStore{RunStore: rs, MemIRCopyLedger: store.NewMemIRCopyLedger(), objects: map[string][]byte{}}
}

func (s *irCopyStore) Unwrap() store.RunStore { return s.RunStore }

func (s *irCopyStore) PutIRBlob(_ context.Context, logicalID string, body []byte) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := "ir/" + logicalID + ".json"
	s.objects[key] = body
	return key, nil
}

func (s *irCopyStore) GetIRBlob(_ context.Context, storageKey string) ([]byte, error) {
	if s.onRead != nil {
		s.onRead(storageKey)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	body, ok := s.objects[storageKey]
	if !ok {
		return nil, fmt.Errorf("IR blob %s: %w", storageKey, os.ErrNotExist)
	}
	return body, nil
}

func (s *irCopyStore) IRBlobBackend() string { return "s3" }

func (s *irCopyStore) DeleteIRCopyObject(_ context.Context, c store.IRCopy) error {
	if s.onDelete != nil {
		s.onDelete()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.deletes++
	if s.deleteErr != nil {
		return s.deleteErr
	}
	delete(s.objects, c.StorageKey)
	return nil
}

func (s *irCopyStore) has(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.objects[key]
	return ok
}

// seed writes c's object and records it in the ledger.
func (s *irCopyStore) seed(t *testing.T, c store.IRCopy) {
	t.Helper()
	if err := s.RecordIRCopy(context.Background(), c); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	s.objects[c.StorageKey] = []byte(`{}`)
	s.mu.Unlock()
}

// A pass reclaims the copies past the retention and only them: their
// objects deleted and their records forgotten. A record whose key is not its
// copy's own object is left in place, and a copy whose delete fails keeps
// its claim for a later pass. Red when a pass deletes a copy inside the
// retention, deletes the object a forged record names, or forgets a record
// whose object it could not delete.
func TestReapIRCopies_ReclaimsOnlyTheCopiesPastTheirRetention(t *testing.T) {
	st := newIRCopyStore(nil)
	s := &Server{}
	now := time.Now().UTC().Truncate(time.Millisecond)
	retention := 9 * 24 * time.Hour
	due := storetest.IRCopyFixture("run-a", 1, now.Add(-10*24*time.Hour))
	young := storetest.IRCopyFixture("run-b", 2, now.Add(-8*24*time.Hour))
	program := "run-c-bundle-program-" + strings.Repeat("f", 64)
	forged := storetest.IRCopyFixture("run-c", 3, now.Add(-20*24*time.Hour))
	forged.StorageKey = "ir/" + program + ".json"
	for _, c := range []store.IRCopy{due, young, forged} {
		st.seed(t, c)
	}

	verdict := s.reapIRCopies(context.Background(), st.MemIRCopyLedger, st, now, retention)
	if verdict == lease.VerdictIdle {
		t.Fatalf("a pass that reclaimed a copy reads %v", verdict)
	}
	if st.has(due.StorageKey) {
		t.Error("the copy past its retention is still there")
	}
	if _, ok := st.Copy(due.ID); ok {
		t.Error("the reclaimed copy's record was not forgotten")
	}
	if !st.has(young.StorageKey) {
		t.Error("a copy inside its retention was deleted")
	}
	if c, ok := st.Copy(young.ID); !ok || !c.ReapingAt.IsZero() {
		t.Errorf("a copy inside its retention was claimed: %+v, %v", c, ok)
	}
	if !st.has(forged.StorageKey) {
		t.Error("a record naming the frozen program's key deleted it")
	}
	if c, ok := st.Copy(forged.ID); !ok || c.ReapingAt.IsZero() {
		t.Errorf("the forged record was forgotten or released: %+v, %v", c, ok)
	}

	failing := storetest.IRCopyFixture("run-d", 4, now.Add(-10*24*time.Hour))
	st.seed(t, failing)
	st.deleteErr = errors.New("bucket unreachable")
	s.reapIRCopies(context.Background(), st.MemIRCopyLedger, st, now, retention)
	if c, ok := st.Copy(failing.ID); !ok || c.ReapingAt.IsZero() {
		t.Fatalf("a copy whose delete failed lost its record or its claim: %+v, %v", c, ok)
	}
	st.deleteErr = nil
	s.reapIRCopies(context.Background(), st.MemIRCopyLedger, st, now.Add(time.Minute), retention)
	if !st.has(failing.StorageKey) {
		t.Fatal("a live claim was taken over before it went stale")
	}
	s.reapIRCopies(context.Background(), st.MemIRCopyLedger, st, now.Add(irCopyStaleClaim+time.Minute), retention)
	if st.has(failing.StorageKey) {
		t.Fatal("a stale claim was never taken over: the copy stays")
	}
}

// The retention defaults to the queue window plus a day; the operator's
// override is kept even below the window, with a warning; off stops the
// reaper. Red when the default ignores the window, or an override shorter
// than the window passes silently.
func TestIRCopyReapSettingsFromEnv(t *testing.T) {
	window := 8 * 24 * time.Hour
	env := func(kv map[string]string) func(string) string { return func(k string) string { return kv[k] } }
	var warned []string
	warnf := func(f string, a ...any) { warned = append(warned, fmt.Sprintf(f, a...)) }

	if got := irCopyReapSettingsFromEnv(window, env(nil), warnf); got.off || got.retention != window+24*time.Hour {
		t.Fatalf("default = %+v, want on with retention %s", got, window+24*time.Hour)
	}
	if got := irCopyReapSettingsFromEnv(window, env(map[string]string{"ITERION_IR_COPY_REAPER": "off"}), warnf); !got.off {
		t.Fatal("ITERION_IR_COPY_REAPER=off left the reaper on")
	}
	warned = nil
	got := irCopyReapSettingsFromEnv(window, env(map[string]string{"ITERION_IR_COPY_RETENTION": "48h"}), warnf)
	if got.retention != 48*time.Hour || len(warned) != 1 || !strings.Contains(warned[0], "shorter than the queue window") {
		t.Fatalf("a short override = %+v, warnings %q; want it kept with one warning", got, warned)
	}
	warned = nil
	got = irCopyReapSettingsFromEnv(window, env(map[string]string{"ITERION_IR_COPY_RETENTION": (window + time.Hour).String()}), warnf)
	if len(warned) != 1 || !strings.Contains(warned[0], "re-references") {
		t.Fatalf("a retention under the hold's re-reference cadence = %+v, warnings %q; want one warning", got, warned)
	}
	warned = nil
	got = irCopyReapSettingsFromEnv(window, env(map[string]string{"ITERION_IR_COPY_RETENTION": "soon"}), warnf)
	if got.retention != window+24*time.Hour || len(warned) != 1 {
		t.Fatalf("an unreadable override = %+v, warnings %q; want the default and a warning", got, warned)
	}
}

// A replay re-references the IR copy its message names, so the copy
// outlives the message's new life; a copy the reaper took is refused before
// anything is re-published; a copy written before the ledger is adopted
// when its object exists. Red when a replay of a reclaimed copy is
// re-published (a runner would fail IR_UNLOADABLE), or a replayed copy keeps
// its old reference time.
func TestDLQReplay_ReReferencesTheIRCopyAndRefusesAReclaimedOne(t *testing.T) {
	var st *irCopyStore
	w := newDLQAdminServerWith(t, func(rs store.RunStore) store.RunStore {
		st = newIRCopyStore(rs)
		return st
	})
	old := time.Now().UTC().Add(-8 * 24 * time.Hour).Truncate(time.Millisecond)
	parkWithIR := func(seq uint64, runID string, c store.IRCopy) {
		t.Helper()
		w.park(t, seq, runID, "max deliver exhausted")
		w.q.mu.Lock()
		m := w.q.parked[seq]
		ref, _ := json.Marshal(map[string]any{"storage_key": c.StorageKey, "backend": "s3", "digest": strings.Repeat("1", 64)})
		m.payload = json.RawMessage(fmt.Sprintf(`{"run_id":%q,"schema_version":6,"ir_ref":%s}`, runID, ref))
		w.q.parked[seq] = m
		w.q.mu.Unlock()
	}

	live := storetest.IRCopyFixture("run-live", 1, old)
	st.seed(t, live)
	parkWithIR(21, "run-live", live)
	if code, body := dlqDo(t, w.hs, "POST", "/api/admin/dlq/21/replay", w.admin); code != http.StatusOK {
		t.Fatalf("replay of a live copy: status=%d body=%s", code, body)
	}
	if c, _ := st.Copy(live.ID); !c.ReferencedAt.After(old) {
		t.Fatalf("the replayed copy keeps its old reference %s", c.ReferencedAt)
	}

	claimed := storetest.IRCopyFixture("run-claimed", 2, old)
	st.seed(t, claimed)
	if _, err := st.ClaimDueIRCopies(context.Background(), time.Now(), time.Now(), time.Now(), 10); err != nil {
		t.Fatal(err)
	}
	parkWithIR(22, "run-claimed", claimed)
	code, body := dlqDo(t, w.hs, "POST", "/api/admin/dlq/22/replay", w.admin)
	if code != http.StatusConflict || !strings.Contains(string(body), "resume the run instead") {
		t.Fatalf("replay of a claimed copy: status=%d body=%s, want 409 naming the resume", code, body)
	}

	gone := storetest.IRCopyFixture("run-gone", 3, old)
	parkWithIR(23, "run-gone", gone)
	if code, body := dlqDo(t, w.hs, "POST", "/api/admin/dlq/23/replay", w.admin); code != http.StatusConflict {
		t.Fatalf("replay of a copy with no record and no object: status=%d body=%s, want 409", code, body)
	}

	before := storetest.IRCopyFixture("run-before", 4, old)
	st.mu.Lock()
	st.objects[before.StorageKey] = []byte(`{}`)
	st.mu.Unlock()
	parkWithIR(24, "run-before", before)
	if code, body := dlqDo(t, w.hs, "POST", "/api/admin/dlq/24/replay", w.admin); code != http.StatusOK {
		t.Fatalf("replay of a copy written before the ledger: status=%d body=%s", code, body)
	}
	if c, ok := st.Copy(before.ID); !ok || !c.ReferencedAt.After(old) {
		t.Fatalf("the copy written before the ledger was not adopted: %+v, %v", c, ok)
	}

	republished, _, _ := w.q.snapshot()
	if fmt.Sprint(republished) != fmt.Sprint([]string{"run-live", "run-before"}) {
		t.Fatalf("republished %v, want only the two replays whose copy stands", republished)
	}
}

// A pass whose deletes all fail stops after its first batch, and a pass
// whose term ends stops at the next copy: neither claims and attempts every
// due record. Red when a failing pass drains the whole ledger, or a
// cancelled one keeps deleting.
func TestReapIRCopies_AFailingOrCancelledPassStops(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Millisecond)
	due := func(st *irCopyStore, n int) {
		for i := 0; i < n; i++ {
			st.seed(t, storetest.IRCopyFixture(fmt.Sprintf("run-%03d", i), byte(i), now.Add(-10*24*time.Hour)))
		}
	}
	failing := newIRCopyStore(nil)
	due(failing, 2*irCopyReapBatch+50)
	failing.deleteErr = errors.New("bucket unreachable")
	(&Server{}).reapIRCopies(context.Background(), failing.MemIRCopyLedger, failing, now, 9*24*time.Hour)
	if failing.deletes > irCopyReapBatch {
		t.Fatalf("a pass whose deletes all fail attempted %d copies, more than one batch of %d", failing.deletes, irCopyReapBatch)
	}

	cancelled := newIRCopyStore(nil)
	due(cancelled, 50)
	ctx, cancel := context.WithCancel(context.Background())
	cancelled.onDelete = cancel
	(&Server{}).reapIRCopies(ctx, cancelled.MemIRCopyLedger, cancelled, now, 9*24*time.Hour)
	if cancelled.deletes != 1 {
		t.Fatalf("a pass whose term ended after its first delete attempted %d", cancelled.deletes)
	}
}

// A replay of a copy the ledger does not know records it before it reads the
// object, so no reaper pass can take the copy between the read that proves
// it and the record that keeps it. Red when the object is read first.
func TestDLQReplay_RecordsAnUnknownCopyBeforeReadingIt(t *testing.T) {
	var st *irCopyStore
	w := newDLQAdminServerWith(t, func(rs store.RunStore) store.RunStore {
		st = newIRCopyStore(rs)
		return st
	})
	c := storetest.IRCopyFixture("run-unrecorded", 5, time.Now().Add(-8*24*time.Hour))
	st.mu.Lock()
	st.objects[c.StorageKey] = []byte(`{}`)
	st.mu.Unlock()
	recordedAtRead := false
	st.onRead = func(string) { _, recordedAtRead = st.Copy(c.ID) }
	w.park(t, 31, "run-unrecorded", "max deliver exhausted")
	w.q.mu.Lock()
	m := w.q.parked[31]
	m.payload = json.RawMessage(fmt.Sprintf(`{"run_id":"run-unrecorded","schema_version":6,"ir_ref":{"storage_key":%q,"backend":"s3"}}`, c.StorageKey))
	w.q.parked[31] = m
	w.q.mu.Unlock()
	if code, body := dlqDo(t, w.hs, "POST", "/api/admin/dlq/31/replay", w.admin); code != http.StatusOK {
		t.Fatalf("replay: status=%d body=%s", code, body)
	}
	if !recordedAtRead {
		t.Fatal("the replay read the object before recording the copy: a reaper pass in between takes it")
	}
}

// The adoption route answers one page and the key to resume after, to the
// super-admin alone, and audits a failed page as well as a completed one.
// Red when a member reaches it, the cursor is dropped, or a failure leaves
// no audit row.
func TestIRCopiesAdopt_PagesForTheSuperAdminAndAuditsAFailure(t *testing.T) {
	var st *irCopyStore
	w := newDLQAdminServerWith(t, func(rs store.RunStore) store.RunStore {
		st = newIRCopyStore(rs)
		return st
	})
	var gotAfter string
	st.adopt = func(after string, limit int) (store.IRCopyAdoption, error) {
		gotAfter = after
		if limit <= 0 || limit > irCopyAdoptPage {
			t.Errorf("page limit %d, want 1..%d", limit, irCopyAdoptPage)
		}
		if after == "ir/broken" {
			return store.IRCopyAdoption{Seen: 3, Adopted: 2, Next: "ir/half"}, errors.New("mongo: connection reset")
		}
		return store.IRCopyAdoption{Seen: 4, Adopted: 4, Next: "ir/page-2"}, nil
	}
	if code, _ := dlqDo(t, w.hs, "POST", "/api/admin/ir-copies/adopt", w.user); code != http.StatusForbidden {
		t.Fatalf("a member reached the adoption: status %d", code)
	}
	code, body := dlqDo(t, w.hs, "POST", "/api/admin/ir-copies/adopt?after=ir%2Fpage-1", w.admin)
	var page store.IRCopyAdoption
	if code != http.StatusOK || json.Unmarshal(body, &page) != nil || page.Next != "ir/page-2" || gotAfter != "ir/page-1" {
		t.Fatalf("adopt: status=%d body=%s after=%q; want the page and its next key", code, body, gotAfter)
	}
	waitForAudit(t, w.audit, "ir_copies.adopted")
	if code, body := dlqDo(t, w.hs, "POST", "/api/admin/ir-copies/adopt?after=ir%2Fbroken", w.admin); code != http.StatusBadGateway {
		t.Fatalf("a failed page: status=%d body=%s, want 502", code, body)
	}
	if ev := waitForAudit(t, w.audit, "ir_copies.adopt_failed"); fmt.Sprint(ev.Meta["next"]) != "ir/half" {
		t.Fatalf("the failed page's audit row %+v does not name where to resume", ev.Meta)
	}
}

// A replay reads the copy's object whatever the ledger answers: a record left
// by an earlier replay refused on a missing object, or one whose object went
// with its run, does not let a second replay through. Red when a referenced
// record is taken for proof of its object.
func TestDLQReplay_ASecondReplayOfAMissingCopyIsRefusedToo(t *testing.T) {
	var st *irCopyStore
	w := newDLQAdminServerWith(t, func(rs store.RunStore) store.RunStore {
		st = newIRCopyStore(rs)
		return st
	})
	c := storetest.IRCopyFixture("run-twice", 6, time.Now().Add(-8*24*time.Hour))
	for seq := uint64(41); seq <= 42; seq++ {
		w.park(t, seq, fmt.Sprintf("run-twice-%d", seq), "max deliver exhausted")
		w.q.mu.Lock()
		m := w.q.parked[seq]
		m.payload = json.RawMessage(fmt.Sprintf(`{"run_id":"run-twice-%d","schema_version":6,"ir_ref":{"storage_key":%q,"backend":"s3"}}`, seq, c.StorageKey))
		w.q.parked[seq] = m
		w.q.mu.Unlock()
		if code, body := dlqDo(t, w.hs, "POST", fmt.Sprintf("/api/admin/dlq/%d/replay", seq), w.admin); code != http.StatusConflict {
			t.Fatalf("replay %d of a copy whose object is gone: status=%d body=%s, want 409", seq, code, body)
		}
	}
	if republished, _, _ := w.q.snapshot(); len(republished) != 0 {
		t.Fatalf("republished %v, want nothing: the object is gone", republished)
	}
}

// Records that fail on every pass (a key the delete refuses) do not hold the
// due copies behind them forever: the unclaimed ones come first, so a later
// pass reclaims them. Red when a full batch of failing records ends every
// pass before the copies it could reclaim.
func TestReapIRCopies_FailingRecordsDoNotBlockTheRest(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Millisecond)
	st := newIRCopyStore(nil)
	for i := 0; i < irCopyReapBatch; i++ {
		c := storetest.IRCopyFixture(fmt.Sprintf("run-bad-%03d", i), byte(i), now.Add(-20*24*time.Hour))
		c.StorageKey = "ir/elsewhere.json"
		st.seed(t, c)
	}
	var good []store.IRCopy
	for i := 0; i < 5; i++ {
		c := storetest.IRCopyFixture(fmt.Sprintf("run-good-%d", i), byte(i), now.Add(-10*24*time.Hour))
		st.seed(t, c)
		good = append(good, c)
	}
	s := &Server{}
	for pass := 0; pass < 3; pass++ {
		s.reapIRCopies(context.Background(), st.MemIRCopyLedger, st, now.Add(time.Duration(pass)*time.Hour), 9*24*time.Hour)
	}
	for _, c := range good {
		if st.has(c.StorageKey) {
			t.Fatalf("a due copy behind %d failing records is never reclaimed: %s", irCopyReapBatch, c.ID)
		}
	}
}
