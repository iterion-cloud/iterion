package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/iterion-cloud/iterion/internal/httpx"
	"github.com/iterion-cloud/iterion/pkg/audit"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/runview"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/blob"
	mongostore "github.com/iterion-cloud/iterion/pkg/store/mongo"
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

// TestHandleDeleteRun_RetryWhoseFinishTheStoreRefusesAnswers500: a DELETE
// retried after a delete that stopped part-way, whose decided finish the
// store refuses (a directory of the run it cannot empty). The run is still
// there and its deletion unfinished: the answer is the server's failure, 500
// with the opaque body — neither the store's message nor a host path — never
// the 404 of a run that does not exist, and no run.deleted audit row is asked.
func TestHandleDeleteRun_RetryWhoseFinishTheStoreRefusesAnswers500(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	rs, err := store.New(root)
	if err != nil {
		t.Fatal(err)
	}
	s := newSweepTestServer()
	s.runs = newTestRunviewService(t, "", runview.WithStore(rs))
	s.auditStore = newAuditProbe()
	storetest.FinishedRun(t, rs, ctx, "r", "wf")
	dir := filepath.Join(rs.Root(), "runs", "r")
	locked := filepath.Join(dir, "zz-locked")
	if err := os.MkdirAll(locked, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(locked, "f"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })
	if err := os.WriteFile(filepath.Join(dir, ".deleted"), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodDelete, "/api/runs/r", nil)
	req.SetPathValue("id", "r")
	w := httptest.NewRecorder()
	s.handleDeleteRun(w, req)
	if _, err := os.Stat(filepath.Join(locked, "f")); err != nil {
		t.Fatalf("fixture premise: the store emptied the directory it was meant to fail on (stat = %v)", err)
	}
	if _, _, err := store.ObserveRun(ctx, rs, "r"); !errors.Is(err, store.ErrRunDeleted) {
		t.Fatalf("fixture premise: the read door answers %v after the refused finish, want %v", err, store.ErrRunDeleted)
	}
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("the retried DELETE whose finish the store refused answered %d %s, want 500: the run is still there", w.Code, w.Body.String())
	}
	body := w.Body.String()
	if !strings.Contains(body, httpx.InternalServerError) || strings.Contains(body, root) || strings.Contains(body, "zz-locked") {
		t.Fatalf("the 500 body = %s, want the public %q without the store's message or a host path", body, httpx.InternalServerError)
	}
	if n := auditInsertsAsked(s); n != 0 {
		t.Fatalf("%d audit insert(s) asked by the refused finish, want none", n)
	}
}

// refusingDeleteStore is the filesystem store whose DeleteRun answers err
// and removes nothing: the read door serves the run, and the store's delete
// answers what a test names.
type refusingDeleteStore struct {
	*store.FilesystemRunStore
	err error
}

func (s *refusingDeleteStore) DeleteRun(context.Context, string) error { return s.err }

// TestHandleDeleteRun_AnswersEachStoreFailureItsStatus: the store's answer to
// the delete of a run the read door serves decides the status. A run that is
// not there — another run under the ID since the read, or a stored tenant the
// strict rule refuses — answers 404 naming the run alone, as a missing run's
// does (TestHandleDeleteRun_FilesystemNoRunAnswers404NamingTheRunAlone). A
// held cleanup or a run changed since the read answers 409, an action to
// retry. Any other failure is the server's: 500 with the public body, the
// store's message and its host path left to the log.
func TestHandleDeleteRun_AnswersEachStoreFailureItsStatus(t *testing.T) {
	const hostPath = "/var/lib/iterion/runs/r/run.json"
	for _, c := range []struct {
		name   string
		err    error
		status int
		body   string
	}{
		{"another birth", fmt.Errorf("remove %s: %w", hostPath, store.ErrRunDataIdentityChanged), http.StatusNotFound, `{"error":"run not found: r"}`},
		{"invalid stored tenant", fmt.Errorf("tenant %q: %w", "bad tenant", store.ErrInvalidRunDataIdentity), http.StatusNotFound, `{"error":"run not found: r"}`},
		{"held cleanup", store.ErrRunDeletionHeld, http.StatusConflict, "delete run: "},
		{"changed since the read", store.ErrRunConflict, http.StatusConflict, "delete run: "},
		{"format changed since the read", store.ErrValueFormatChanged, http.StatusConflict, "delete run: "},
		{"removal failed", fmt.Errorf("remove %s: %w", hostPath, fs.ErrPermission), http.StatusInternalServerError, httpx.InternalServerError},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			base, err := store.New(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			storetest.FinishedRun(t, base, ctx, "r", "wf")
			s := newSweepTestServer()
			s.runs = newTestRunviewService(t, "", runview.WithStore(&refusingDeleteStore{FilesystemRunStore: base, err: c.err}))
			s.auditStore = newAuditProbe()
			req := httptest.NewRequest(http.MethodDelete, "/api/runs/r", nil)
			req.SetPathValue("id", "r")
			w := httptest.NewRecorder()
			s.handleDeleteRun(w, req)
			body := w.Body.String()
			if w.Code != c.status || !strings.Contains(body, c.body) {
				t.Fatalf("the DELETE whose store answered %v answered %d %s, want %d with %s", c.err, w.Code, body, c.status, c.body)
			}
			if strings.Contains(body, "bad tenant") || strings.Contains(body, hostPath) {
				t.Fatalf("the DELETE whose store answered %v answered %s, which carries what only the log may hold", c.err, body)
			}
			if n := auditInsertsAsked(s); n != 0 {
				t.Fatalf("%d audit insert(s) asked by a refused DELETE, want none", n)
			}
		})
	}
}

// TestHandleDeleteRun_FilesystemNoRunAnswers404NamingTheRunAlone: on the
// filesystem store, a DELETE whose read door finds no run under the ID
// (store.ErrRunNotFound) or a deleted one (store.ErrRunDeleted, a deletion
// that completed) answers 404 naming the run alone. The store's own error —
// for a missing run, the file it could not open under the store root — goes
// to the log, never into the body, and no run.deleted audit row is asked.
func TestHandleDeleteRun_FilesystemNoRunAnswers404NamingTheRunAlone(t *testing.T) {
	for _, c := range []struct {
		name      string
		stage     func(t *testing.T, rs *store.FilesystemRunStore)
		cause     error
		namesPath bool
	}{
		{"no run under the ID", func(*testing.T, *store.FilesystemRunStore) {}, store.ErrRunNotFound, true},
		{"a deletion that completed", func(t *testing.T, rs *store.FilesystemRunStore) {
			storetest.FinishedRun(t, rs, context.Background(), "r", "wf")
			if err := rs.DeleteRun(context.Background(), "r"); err != nil {
				t.Fatal(err)
			}
		}, store.ErrRunDeleted, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			root := t.TempDir()
			rs, err := store.New(root)
			if err != nil {
				t.Fatal(err)
			}
			c.stage(t, rs)
			if _, _, err := store.ObserveRun(context.Background(), rs, "r"); !errors.Is(err, c.cause) || c.namesPath != strings.Contains(err.Error(), root) {
				t.Fatalf("fixture premise: the read door answers %v, want %v (naming a path under the store root %s: %v)", err, c.cause, root, c.namesPath)
			}
			var logged bytes.Buffer
			s := newSweepTestServer()
			s.logger = iterlog.New(iterlog.LevelDebug, &logged)
			s.runs = newTestRunviewService(t, "", runview.WithStore(rs))
			s.auditStore = newAuditProbe()
			req := httptest.NewRequest(http.MethodDelete, "/api/runs/r", nil)
			req.SetPathValue("id", "r")
			w := httptest.NewRecorder()
			s.handleDeleteRun(w, req)
			body := strings.TrimSpace(w.Body.String())
			if w.Code != http.StatusNotFound || body != `{"error":"run not found: r"}` {
				t.Fatalf("the DELETE of a run the store has not answered %d %s, want 404 {\"error\":\"run not found: r\"}", w.Code, body)
			}
			if out := logged.String(); !strings.Contains(out, c.cause.Error()) || c.namesPath != strings.Contains(out, root) {
				t.Fatalf("the store's cause is not logged; log:\n%s", out)
			}
			if n := auditInsertsAsked(s); n != 0 {
				t.Fatalf("%d audit insert(s) asked by the DELETE of a run the store has not, want none", n)
			}
		})
	}
}

// TestHandleDeleteRun_FilesystemMalformedIDAnswers404AsGetDoes: on the
// filesystem store with auth off, a DELETE of an ID the store refuses for its
// form — a traversal, a separator, the parent directory, a control
// character, more bytes than a file name may hold — answers the 404 a GET of
// the same ID answers, naming the run alone, never the 500 of a server
// failure: no run is stored under such an ID. The store's refusal goes to
// the log, and no audit row is asked.
func TestHandleDeleteRun_FilesystemMalformedIDAnswers404AsGetDoes(t *testing.T) {
	for name, id := range map[string]string{
		"traversal":         "a..b",
		"backslash":         `a\b`,
		"slash":             "a/b",
		"the parent":        ".",
		"control character": "x\x01",
		"300 bytes":         strings.Repeat("x", 300),
	} {
		t.Run(name, func(t *testing.T) {
			rs, err := store.New(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			var logged bytes.Buffer
			s := newSweepTestServer()
			s.logger = iterlog.New(iterlog.LevelDebug, &logged)
			s.runs = newTestRunviewService(t, "", runview.WithStore(rs))
			s.auditStore = newAuditProbe()
			req := httptest.NewRequest(http.MethodDelete, "/api/runs/x", nil)
			req.SetPathValue("id", id)
			w := httptest.NewRecorder()
			s.handleDeleteRun(w, req)
			get := httptest.NewRequest(http.MethodGet, "/api/runs/x", nil)
			get.SetPathValue("id", id)
			gw := httptest.NewRecorder()
			s.handleGetRun(gw, get)
			if gw.Code != http.StatusNotFound {
				t.Fatalf("fixture premise: the GET of %.20q answered %d, want 404", id, gw.Code)
			}
			var body struct {
				Error string `json:"error"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
				t.Fatalf("the DELETE of %.20q answered %d %s: %v", id, w.Code, w.Body.String(), err)
			}
			if w.Code != http.StatusNotFound || body.Error != "run not found: "+id {
				t.Fatalf("the DELETE of %.20q answered %d %s, want the GET's 404, naming the run alone", id, w.Code, w.Body.String())
			}
			_, _, refusal := store.ObserveRun(context.Background(), rs, id)
			if !errors.Is(refusal, store.ErrInvalidRunID) {
				t.Fatalf("fixture premise: the read door on %.20q answers %v, want %v", id, refusal, store.ErrInvalidRunID)
			}
			if !strings.Contains(logged.String(), refusal.Error()) {
				t.Fatalf("the store's refusal %q is not logged; log:\n%s", refusal, logged.String())
			}
			if n := auditInsertsAsked(s); n != 0 {
				t.Fatalf("%d audit insert(s) asked by the DELETE of a malformed ID, want none", n)
			}
		})
	}
}

// decidedStoppedBlob is the Mongo store's blob with its attachment sweep
// refused while armed: a delete that meets the refusal stops after its
// tombstone transaction.
type decidedStoppedBlob struct {
	wsOriginExactBlob
	refusing atomic.Bool
}

func (b *decidedStoppedBlob) RunObjectsForFormat(int) (blob.RunObjects, error) { return b, nil }

func (b *decidedStoppedBlob) RunObjectsForScope(store.IncarnationDataScope) (blob.RunObjects, error) {
	return b, nil
}

func (b *decidedStoppedBlob) ArtifactsForScope(store.IncarnationDataScope) (blob.ArtifactObjects, error) {
	return b, nil
}

func (b *decidedStoppedBlob) DeleteRunAttachments(ctx context.Context, runID string) error {
	if b.refusing.CompareAndSwap(true, false) {
		return errors.New("decidedStoppedBlob: the attachment sweep was refused")
	}
	return b.wsOriginExactBlob.DeleteRunAttachments(ctx, runID)
}

// decidedHookMongoStore is the Mongo store with a hook inside the window
// between the read door's refusal and the service's next delete — the decided
// delete, or a DeleteRun it must not make — counting each.
type decidedHookMongoStore struct {
	*mongostore.Store
	window  storetest.DeleteWindow
	decided int
	deletes int
}

func (s *decidedHookMongoStore) DeleteDecidedRun(ctx context.Context, id string) (bool, error) {
	s.decided++
	s.window.Enter()
	return s.Store.DeleteDecidedRun(ctx, id)
}

func (s *decidedHookMongoStore) DeleteRun(ctx context.Context, id string) error {
	s.deletes++
	s.window.Enter()
	return s.Store.DeleteRun(ctx, id)
}

// decidedMongoFixture serves DELETE /api/runs/{id} on the server's dev-mode
// path (DisableAuth: the synthetic dev tenant, no bearer) over the native
// Mongo store, with one finished run r. The bearer path stops a run the read
// door refuses with ErrRunDeleted at its run-scope middleware (scopeRunByID
// answers 404 before any handler), so a retried DELETE of a stopped deletion
// reaches handleDeleteRun there on no path: these rows are the HTTP mapping
// as the handler's caller meets it, and the service rows beside them
// (pkg/runview, TestDeleteRunCtx_Mongo…) hold the delete itself.
type decidedMongoFixture struct {
	srv     *Server
	hs      *httptest.Server
	ms      *mongostore.Store
	ctx     context.Context
	probe   *auditProbe
	askedFn func() int
}

// newDecidedMongoFixture builds the fixture on the blob backend blobs, the
// runview service holding wrap's answer for the store (nil wrap: the store
// itself).
func newDecidedMongoFixture(t *testing.T, blobs blob.Client, wrap func(*mongostore.Store) store.RunStore) *decidedMongoFixture {
	t.Helper()
	uri := os.Getenv("ITERION_TEST_MONGO_URI")
	if uri == "" {
		t.Skip("ITERION_TEST_MONGO_URI not set; the retried DELETE on the Mongo store is unverified")
	}
	ctx := store.WithIdentity(t.Context(), "dev", "dev")
	ms, err := mongostore.New(ctx, mongostore.Config{URI: uri, Database: "runs_delete_decided_" + bson.NewObjectID().Hex(), Blob: blobs, RunFilesScratchDir: filepath.Join(t.TempDir(), "scratch")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		c, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		_ = ms.DB().Drop(c)
		_ = ms.Close(c)
	})
	probe := newAuditProbe()
	workDir := t.TempDir()
	srv := New(Config{WorkDir: workDir, StoreDir: filepath.Join(workDir, ".iterion"), SkipProjectRegistration: true, DisableAuth: true, Audit: probe}, iterlog.New(iterlog.LevelError, os.Stderr))
	srv.runs.Stop(t.Context())
	var held store.RunStore = ms
	if wrap != nil {
		held = wrap(ms)
	}
	srv.runs = newTestRunviewService(t, t.TempDir(), runview.WithRecoveryPassive(), runview.WithStore(held))
	hs := httptest.NewServer(srv.Handler())
	t.Cleanup(func() {
		hs.Close()
		c, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(c)
	})
	storetest.FinishedRun(t, ms, ctx, "r", "wf")
	return &decidedMongoFixture{srv: srv, hs: hs, ms: ms, ctx: ctx, probe: probe, askedFn: func() int { return auditInsertsAsked(srv) }}
}

// deleteRun sends DELETE /api/runs/r through the route and answers its code.
func (fx *decidedMongoFixture) deleteRun(t *testing.T) int {
	t.Helper()
	code, body := llmDo(t, fx.hs, "DELETE", "/api/runs/r", "", "")
	if code != http.StatusNoContent && code != http.StatusNotFound && code != http.StatusConflict && code != http.StatusInternalServerError {
		t.Fatalf("DELETE /api/runs/r answered %d %s, want 204, 404, 409 or 500", code, body)
	}
	return code
}

// requireNoAuditRowBeyond fails unless exactly want audit inserts were asked
// since the fixture's count was taken.
func (fx *decidedMongoFixture) requireAuditInserts(t *testing.T, before, want int, what string) {
	t.Helper()
	if n := fx.askedFn() - before; n != want {
		t.Fatalf("%d audit insert(s) asked %s, want %d", n, what, want)
	}
}

// TestHandleDeleteRun_MongoRetryFinishesAStoppedDeletion_RepeatRecordsNothing
// is the Mongo twin of the filesystem row above. A DELETE whose attachment
// sweep the blob backend refused stops after its tombstone transaction. The
// retried DELETE finishes the deletion through the store's decided-only
// delete and answers 204 with one run.deleted audit row; the run's events
// are gone. A repeat DELETE of the fully deleted run answers 404 and asks
// for no audit row. The mongo-conformance job runs this package with the URI.
func TestHandleDeleteRun_MongoRetryFinishesAStoppedDeletion_RepeatRecordsNothing(t *testing.T) {
	blobs := &decidedStoppedBlob{}
	fx := newDecidedMongoFixture(t, blobs, nil)

	blobs.refusing.Store(true)
	if code := fx.deleteRun(t); code != http.StatusInternalServerError {
		t.Fatalf("the DELETE whose attachment sweep the blob backend refused answered %d, want 500: the store failed the removal of a run that exists", code)
	}
	if _, _, err := store.ObserveRun(fx.ctx, fx.ms, "r"); !errors.Is(err, store.ErrRunDeleted) {
		t.Fatalf("fixture premise: the read door answers %v on the stopped deletion, want %v", err, store.ErrRunDeleted)
	}
	fx.requireAuditInserts(t, 0, 0, "by the DELETE that stopped part-way")
	before := fx.askedFn()

	if code := fx.deleteRun(t); code != http.StatusNoContent {
		t.Fatalf("the retried DELETE of a stopped deletion answered %d, want 204 as a finished delete", code)
	}
	select {
	case e := <-fx.probe.landed:
		if e.Action != "run.deleted" || e.Target != "run" || e.TargetID != "r" {
			t.Fatalf("the audit row of the finishing retry = %+v, want run.deleted on run r", e)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the finishing retry recorded no run.deleted audit row")
	}
	if n, err := fx.ms.DB().Collection("events").CountDocuments(fx.ctx, bson.M{"run_id": "r"}); err != nil || n != 0 {
		t.Fatalf("the retried DELETE left %d event(s) of the run (%v), want none", n, err)
	}

	if code := fx.deleteRun(t); code != http.StatusNotFound {
		t.Fatalf("a repeat DELETE of the fully deleted run answered %d, want 404", code)
	}
	fx.requireAuditInserts(t, before, 1, "in all by the two retries: the repeat DELETE records nothing")
}

// TestHandleDeleteRun_MongoRemovesNoSuccessorBornAfterTheDoorsRefusal: the
// door refuses a deleted run, and before the service's next step the prune
// reaps the tombstone and a running run is born under the ID. The DELETE
// makes no DeleteRun call — the store delete under the request's context
// would remove the successor — and is refused with 404 (ErrRunNotFound): the
// successor keeps its record, its status and its event. Its own delete is
// refused by the lifecycle guard, as any running run's is.
func TestHandleDeleteRun_MongoRemovesNoSuccessorBornAfterTheDoorsRefusal(t *testing.T) {
	var hooked *decidedHookMongoStore
	fx := newDecidedMongoFixture(t, wsOriginExactBlob{}, func(ms *mongostore.Store) store.RunStore {
		hooked = &decidedHookMongoStore{Store: ms}
		return hooked
	})
	if err := fx.ms.DeleteRun(fx.ctx, "r"); err != nil {
		t.Fatal(err)
	}
	hooked.window.Arm(func() {
		if reaped, err := fx.ms.PruneDeletionMarkers(fx.ctx, time.Now().Add(time.Hour)); err != nil || reaped != 1 {
			t.Fatalf("fixture: PruneDeletionMarkers = (%d, %v), want the one tombstone reaped", reaped, err)
		}
		if _, err := fx.ms.CreateRun(fx.ctx, "r", storetest.SuccessorWorkflow, nil); err != nil {
			t.Fatalf("fixture: the birth under the reaped ID = %v", err)
		}
		if err := fx.ms.UpdateRunStatus(fx.ctx, "r", store.RunStatusRunning, ""); err != nil {
			t.Fatal(err)
		}
		if _, err := fx.ms.AppendEvent(fx.ctx, "r", store.Event{Type: store.EventNodeStarted, Timestamp: time.Now().UTC()}); err != nil {
			t.Fatal(err)
		}
	})

	if code := fx.deleteRun(t); code != http.StatusNotFound {
		t.Fatalf("the DELETE over a successor born after the door's refusal answered %d, want 404", code)
	}
	if hooked.deletes != 0 {
		t.Fatalf("the service made %d DeleteRun call(s) after the door's refusal", hooked.deletes)
	}
	if hooked.decided != 1 {
		t.Fatalf("the service made %d decided delete(s), want 1", hooked.decided)
	}
	r, err := fx.ms.LoadRun(fx.ctx, "r")
	if err != nil {
		t.Fatalf("the successor does not load after the refused DELETE: %v", err)
	}
	if r.WorkflowName != storetest.SuccessorWorkflow || r.Status != store.RunStatusRunning {
		t.Fatalf("run r is %q %s after the refused DELETE, want the running successor", r.WorkflowName, r.Status)
	}
	if events, err := fx.ms.LoadEvents(fx.ctx, "r"); err != nil || len(events) != 1 {
		t.Fatalf("the successor's events after the refused DELETE = %d, %v; want 1, nil", len(events), err)
	}

	if code := fx.deleteRun(t); code != http.StatusConflict {
		t.Fatalf("the DELETE of the running successor answered %d, want 409", code)
	}
}

// deleteRunExpecting sends DELETE /api/runs/r carrying the birth the request
// expects, and answers its code and body.
func (fx *decidedMongoFixture) deleteRunExpecting(t *testing.T, birth string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodDelete, fx.hs.URL+"/api/runs/r", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Iterion-Expected-Birth", birth)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("DELETE /api/runs/r: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(body)
}

// TestHandleDeleteRun_MongoHeldCleanupAnswers409: the cleanup of a stopped
// deletion is in another call's hands — the claim a decided delete holds
// while it sweeps stands on the pending tombstone. The DELETE sweeps
// nothing, answers 409 (store.ErrRunDeletionHeld; a request checked on the
// run's birth by its own rule, run_origin_lost) and asks for no audit row:
// the deletion is an action to retry, not a run that does not exist. The
// tombstone, its claim and the run's unswept records stand as they were.
func TestHandleDeleteRun_MongoHeldCleanupAnswers409(t *testing.T) {
	blobs := &decidedStoppedBlob{}
	fx := newDecidedMongoFixture(t, blobs, nil)
	live, err := fx.ms.LoadRun(fx.ctx, "r")
	if err != nil {
		t.Fatal(err)
	}
	birth := live.BirthID
	blobs.refusing.Store(true)
	if code := fx.deleteRun(t); code != http.StatusInternalServerError {
		t.Fatalf("the DELETE whose attachment sweep the blob backend refused answered %d, want 500: the store failed the removal of a run that exists", code)
	}
	runs := fx.ms.DB().Collection("runs")
	events := fx.ms.DB().Collection("events")
	// The claim of a call still sweeping the cleanup, as the Mongo store
	// records it on the pending tombstone.
	heldAt := time.Now().UTC().Truncate(time.Millisecond)
	if _, err := runs.UpdateOne(fx.ctx, bson.M{"_id": "r"}, bson.M{"$set": bson.M{"value_cleanup_claimed_at": heldAt, "value_cleanup_renewed_at": heldAt}}); err != nil {
		t.Fatal(err)
	}
	before, err := events.CountDocuments(fx.ctx, bson.M{"run_id": "r"})
	if err != nil || before == 0 {
		t.Fatalf("fixture: the stopped deletion keeps %d event(s) of the run (%v), want at least one", before, err)
	}

	if code := fx.deleteRun(t); code != http.StatusConflict {
		t.Fatalf("the DELETE of a stopped deletion whose cleanup another call holds answered %d, want 409", code)
	}
	if code, body := fx.deleteRunExpecting(t, birth); code != http.StatusConflict || !strings.Contains(body, wsErrRunOriginLost) {
		t.Fatalf("the DELETE checked on the run's birth, the cleanup being held, answered %d %s, want 409 %s", code, body, wsErrRunOriginLost)
	}
	fx.requireAuditInserts(t, 0, 0, "in all: a held cleanup records no deletion")
	raw, err := runs.FindOne(fx.ctx, bson.M{"_id": "r"}).Raw()
	if err != nil {
		t.Fatal(err)
	}
	if pending, ok := raw.Lookup("value_cleanup_pending").BooleanOK(); !ok || !pending {
		t.Fatalf("the DELETE that met the held cleanup records value_cleanup_pending = %v, want the cleanup still pending", raw.Lookup("value_cleanup_pending"))
	}
	for field, want := range map[string]time.Time{"value_cleanup_claimed_at": heldAt, "value_cleanup_renewed_at": heldAt} {
		if got, ok := raw.Lookup(field).TimeOK(); !ok || !got.Equal(heldAt) {
			t.Fatalf("the DELETE that met the held cleanup left %s = %v, want the holder's %s", field, raw.Lookup(field), want)
		}
	}
	if after, err := events.CountDocuments(fx.ctx, bson.M{"run_id": "r"}); err != nil || after != before {
		t.Fatalf("the DELETE that met the held cleanup left %d of the run's %d event(s) (%v), want all", after, before, err)
	}
}

// TestHandleDeleteRun_MongoBoundDeleteUnderAHeldCleanupAnswers409: the read
// door serves the run live, and before the service's bound DeleteRun another
// delete plants the tombstone and stops part-way, and a decided retry claims
// its cleanup and is still sweeping it. The DELETE sweeps nothing and answers
// 409 (store.ErrRunDeletionHeld), never the 204 of a finished deletion, and
// asks for no audit row: the tombstone stays pending under the holder's
// claim, beside the run's events.
func TestHandleDeleteRun_MongoBoundDeleteUnderAHeldCleanupAnswers409(t *testing.T) {
	blobs := &decidedStoppedBlob{}
	var hooked *decidedHookMongoStore
	fx := newDecidedMongoFixture(t, blobs, func(ms *mongostore.Store) store.RunStore {
		hooked = &decidedHookMongoStore{Store: ms}
		return hooked
	})
	runs := fx.ms.DB().Collection("runs")
	events := fx.ms.DB().Collection("events")
	before, err := events.CountDocuments(fx.ctx, bson.M{"run_id": "r"})
	if err != nil || before == 0 {
		t.Fatalf("fixture: run r has %d event(s) (%v), want at least one", before, err)
	}
	heldAt := time.Now().UTC().Truncate(time.Millisecond)
	// The hook runs on the handler's goroutine: it records its failure for
	// the test to report.
	var fixtureErr error
	hooked.window.Arm(func() {
		blobs.refusing.Store(true)
		if err := fx.ms.DeleteRun(fx.ctx, "r"); err == nil {
			fixtureErr = errors.New("the delete meant to stop part-way completed")
			return
		}
		_, fixtureErr = runs.UpdateOne(fx.ctx, bson.M{"_id": "r"}, bson.M{"$set": bson.M{"value_cleanup_claimed_at": heldAt, "value_cleanup_renewed_at": heldAt}})
	})

	code := fx.deleteRun(t)
	if fixtureErr != nil {
		t.Fatalf("fixture: %v", fixtureErr)
	}
	if hooked.deletes != 1 || hooked.decided != 0 {
		t.Fatalf("fixture: the service made %d DeleteRun and %d decided delete call(s), want the bound DeleteRun alone", hooked.deletes, hooked.decided)
	}
	if code != http.StatusConflict {
		t.Fatalf("the bound DELETE whose cleanup another call holds answered %d, want 409: the deletion is not finished", code)
	}
	fx.requireAuditInserts(t, 0, 0, "in all: a held cleanup records no deletion")
	raw, err := runs.FindOne(fx.ctx, bson.M{"_id": "r"}).Raw()
	if err != nil {
		t.Fatal(err)
	}
	if pending, ok := raw.Lookup("value_cleanup_pending").BooleanOK(); !ok || !pending {
		t.Fatalf("the DELETE that met the held cleanup records value_cleanup_pending = %v, want the cleanup still pending", raw.Lookup("value_cleanup_pending"))
	}
	if got, ok := raw.Lookup("value_cleanup_claimed_at").TimeOK(); !ok || !got.Equal(heldAt) {
		t.Fatalf("the DELETE that met the held cleanup left value_cleanup_claimed_at = %v, want the holder's %s", raw.Lookup("value_cleanup_claimed_at"), heldAt)
	}
	if after, err := events.CountDocuments(fx.ctx, bson.M{"run_id": "r"}); err != nil || after != before {
		t.Fatalf("the DELETE that met the held cleanup left %d of the run's %d event(s) (%v), want all", after, before, err)
	}
}
