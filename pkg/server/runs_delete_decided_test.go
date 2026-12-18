package server

import (
	"context"
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/audit"
	"github.com/iterion-cloud/iterion/pkg/runview"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/storetest"
)

// auditProbe records every audit row the server inserts and hands each one
// to the test as it lands.
type auditProbe struct {
	*audit.MemoryStore
	mu     sync.Mutex
	events []audit.Event
	landed chan audit.Event
}

func newAuditProbe() *auditProbe {
	return &auditProbe{MemoryStore: audit.NewMemoryStore(), landed: make(chan audit.Event, 16)}
}

func (p *auditProbe) Insert(ctx context.Context, e audit.Event) error {
	p.mu.Lock()
	p.events = append(p.events, e)
	p.mu.Unlock()
	p.landed <- e
	return p.MemoryStore.Insert(ctx, e)
}

func (p *auditProbe) recorded() []audit.Event {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]audit.Event(nil), p.events...)
}

// auditInsertsAsked is how many audit inserts the server was asked so far.
// Each ask registers its background worker before the handler returns
// (auditInsert), so the count is a fact the server wrote, never a wait for
// a row that may never come.
func auditInsertsAsked(s *Server) int {
	s.bgMu.Lock()
	defer s.bgMu.Unlock()
	n := 0
	for _, w := range s.bgWorkers {
		if w.name == "server.goSafe:audit-insert" {
			n++
		}
	}
	return n
}

// TestHandleDeleteRun_RetryFinishesAStoppedDeletion_RepeatRecordsNothing: a
// DELETE retried after a delete that stopped part-way finishes the deletion
// and answers as a finished delete (204, one run.deleted audit row). A repeat
// DELETE of the fully deleted run answers 404 (ErrRunDeleted), removes
// nothing and asks for no audit row.
func TestHandleDeleteRun_RetryFinishesAStoppedDeletion_RepeatRecordsNothing(t *testing.T) {
	ctx := context.Background()
	rs, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := newSweepTestServer()
	s.runs = newTestRunviewService(t, "", runview.WithStore(rs))
	probe := newAuditProbe()
	s.auditStore = probe
	del := func(id string) int {
		t.Helper()
		req := httptest.NewRequest(http.MethodDelete, "/api/runs/"+id, nil)
		req.SetPathValue("id", id)
		w := httptest.NewRecorder()
		s.handleDeleteRun(w, req)
		return w.Code
	}

	storetest.FinishedRun(t, rs, ctx, "r", "wf")
	dir := filepath.Join(rs.Root(), "runs", "r")
	marker := filepath.Join(dir, ".deleted")
	// A deletion that wrote its marker and lost its process before emptying
	// the directory: the read door answers ErrRunDeleted to the retry.
	if err := os.WriteFile(marker, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	if code := del("r"); code != http.StatusNoContent {
		t.Fatalf("the retried DELETE of a stopped deletion answered %d, want 204 as a finished delete", code)
	}
	select {
	case e := <-probe.landed:
		if e.Action != "run.deleted" || e.Target != "run" || e.TargetID != "r" {
			t.Fatalf("the audit row of the finishing retry = %+v, want run.deleted on run r", e)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the finishing retry recorded no run.deleted audit row")
	}
	if _, err := os.Stat(filepath.Join(dir, "run.json")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the retried DELETE did not finish the deletion: stat run.json = %v", err)
	}
	written, err := os.ReadFile(marker)
	if err != nil {
		t.Fatal(err)
	}

	if code := del("r"); code != http.StatusNotFound {
		t.Fatalf("a repeat DELETE of the fully deleted run answered %d, want 404", code)
	}
	if n := auditInsertsAsked(s); n != 1 {
		t.Fatalf("%d audit insert(s) asked in all, want the finishing retry's alone: the repeat DELETE records nothing", n)
	}
	if n := len(probe.recorded()); n != 1 {
		t.Fatalf("%d audit row(s) recorded in all, want the finishing retry's alone", n)
	}
	if after, err := os.ReadFile(marker); err != nil || string(after) != string(written) {
		t.Fatalf("the repeat DELETE rewrote the tombstone (%q -> %q, %v)", written, after, err)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 || entries[0].Name() != ".deleted" {
		t.Fatalf("the tombstone's entries after the repeat DELETE = %v (%v), want the marker alone", entries, err)
	}
}
