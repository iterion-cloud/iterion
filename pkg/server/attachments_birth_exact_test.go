//go:build iterion_exact

package server

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/storetest"
)

// The tests of this file hold the process-wide exact-births grant: none calls
// t.Parallel (storetest.GrantExactBirths).

// attachmentSignedReadBarrier pauses a signed attachment read once its URL is
// verified: at the second lookup of the store's run value format binding, as
// the store's own verified-URL barrier does. The key type is unexported, so it
// is matched by name.
type attachmentSignedReadBarrier struct {
	context.Context
	lookups  atomic.Int32
	verified chan struct{}
	proceed  chan struct{}
}

func (b *attachmentSignedReadBarrier) Value(key any) any {
	if fmt.Sprintf("%T", key) == "store.runValueFormatKey" && b.lookups.Add(1) == 2 {
		close(b.verified)
		<-b.proceed
	}
	return b.Context.Value(key)
}

// attachmentPresignBarrier pauses a presign at the first Err() call made from
// inside the store's PresignAttachment: after runview's ObserveRun bound the
// request to the run it observed.
type attachmentPresignBarrier struct {
	context.Context
	fired   atomic.Bool
	reached chan struct{}
	proceed chan struct{}
}

func (b *attachmentPresignBarrier) Err() error {
	buf := make([]byte, 16<<10)
	n := runtime.Stack(buf, false)
	if strings.Contains(string(buf[:n]), "(*FilesystemRunStore).PresignAttachment") && b.fired.CompareAndSwap(false, true) {
		close(b.reached)
		<-b.proceed
	}
	return b.Context.Err()
}

// exactAttachmentHTTPBirth births id Exact × Incarnation on st and writes body
// as its attachment "doc". It returns the birth's prepared context.
func exactAttachmentHTTPBirth(t *testing.T, st *store.FilesystemRunStore, id, body string) context.Context {
	t.Helper()
	p, err := store.PrepareRunInvocation(t.Context(), st, store.NewRunInvocation{Spec: store.RunCreateSpec{ID: id, WorkflowName: "wf"}})
	if err != nil {
		t.Fatal(err)
	}
	if p.Run.DataProtocol != store.IncarnationRunData {
		t.Fatalf("fixture: run %s born under data protocol %d, want %d", id, p.Run.DataProtocol, store.IncarnationRunData)
	}
	if err := st.WriteAttachment(p.Context, id, store.AttachmentRecord{Name: "doc", OriginalFilename: "input.txt", MIME: "text/plain"}, strings.NewReader(body)); err != nil {
		t.Fatal(err)
	}
	return p.Context
}

// exactAttachmentHTTPServer is the attachment server over a filesystem store
// whose birth policy births Exact, with run "r" born on it.
func exactAttachmentHTTPServer(t *testing.T) (*Server, *store.FilesystemRunStore, context.Context) {
	t.Helper()
	srv, st := attachmentFormatServer(t)
	storetest.GrantExactBirths(t)
	storetest.SetExactBirthsLedger(t, st, store.ExactBirthsApplied)
	return srv, st, exactAttachmentHTTPBirth(t, st, "r", "birth-a bytes")
}

// deleteAndPruneExactRun deletes the birth bound to ctx and reaps its
// tombstone.
func deleteAndPruneExactRun(t *testing.T, st *store.FilesystemRunStore, ctx context.Context, id string) {
	t.Helper()
	if err := st.DeleteRun(ctx, id); err != nil {
		t.Fatal(err)
	}
	if n, err := st.PruneDeletionMarkers(context.Background(), time.Now().Add(time.Hour)); err != nil || n != 1 {
		t.Fatalf("prune %d %v", n, err)
	}
}

// TestExactSignedAttachmentHTTPRunGoneAfterVerify (ADR-181 P10): a signed read
// verified for a protocol-1 birth, whose run is deleted and its tombstone
// reaped before the open, answers 404; a run born again under the ID in that
// window answers 409. Neither serves a byte.
func TestExactSignedAttachmentHTTPRunGoneAfterVerify(t *testing.T) {
	for _, tc := range []struct {
		state    string
		reborn   bool
		wantCode int
		wantBody string
	}{
		{state: "deleted+pruned", wantCode: http.StatusNotFound, wantBody: "attachment not found"},
		{state: "reborn", reborn: true, wantCode: http.StatusConflict, wantBody: "attachment run was replaced"},
	} {
		t.Run(tc.state, func(t *testing.T) {
			srv, st, ctxA := exactAttachmentHTTPServer(t)
			target := "http://foreign.example" + attachmentHTTPPresign(t, srv, "r")
			if w := attachmentHTTPGet(srv, context.Background(), target, "r"); w.Code != http.StatusOK || w.Body.String() != "birth-a bytes" {
				t.Fatalf("fixture: the signed URL of birth A = %d %q, want 200 and its bytes", w.Code, w.Body.String())
			}
			barrier := &attachmentSignedReadBarrier{Context: context.Background(), verified: make(chan struct{}), proceed: make(chan struct{})}
			done := make(chan *httptest.ResponseRecorder, 1)
			go func() { done <- attachmentHTTPGet(srv, barrier, target, "r") }()
			select {
			case <-barrier.verified:
			case w := <-done:
				t.Fatalf("the signed read ended before its verification barrier: %d %q", w.Code, w.Body.String())
			case <-time.After(10 * time.Second):
				t.Fatal("the signed read did not reach the barrier after its verification")
			}
			deleteAndPruneExactRun(t, st, ctxA, "r")
			if tc.reborn {
				exactAttachmentHTTPBirth(t, st, "r", "birth-b bytes")
			}
			close(barrier.proceed)
			select {
			case w := <-done:
				if w.Code != tc.wantCode || !strings.Contains(w.Body.String(), tc.wantBody) || strings.Contains(w.Body.String(), "bytes") {
					t.Fatalf("a URL verified for birth A, opened after its run was %s = %d %q; want %d %q and no bytes", tc.state, w.Code, strings.TrimSpace(w.Body.String()), tc.wantCode, tc.wantBody)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("the signed read deadlocked")
			}
		})
	}
}

// TestExactPresignAttachmentHTTPRunGoneAfterObserve (ADR-181 P10): a presign
// bound to a protocol-1 birth, whose run is deleted and its tombstone reaped
// before the store signs, answers 404 and mints no URL.
func TestExactPresignAttachmentHTTPRunGoneAfterObserve(t *testing.T) {
	srv, st, ctxA := exactAttachmentHTTPServer(t)
	barrier := &attachmentPresignBarrier{Context: context.Background(), reached: make(chan struct{}), proceed: make(chan struct{})}
	presign := func(ctx context.Context) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, "http://127.0.0.1/api/runs/r/attachments/doc/url", nil).WithContext(ctx)
		r.SetPathValue("id", "r")
		r.SetPathValue("name", "doc")
		w := httptest.NewRecorder()
		srv.handlePresignAttachment(w, r)
		return w
	}
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- presign(barrier) }()
	select {
	case <-barrier.reached:
	case w := <-done:
		t.Fatalf("the presign ended before its barrier: %d %q", w.Code, w.Body.String())
	case <-time.After(10 * time.Second):
		t.Fatal("the presign did not reach the store's PresignAttachment")
	}
	deleteAndPruneExactRun(t, st, ctxA, "r")
	close(barrier.proceed)
	select {
	case w := <-done:
		if w.Code != http.StatusNotFound || !strings.Contains(w.Body.String(), "attachment not found") || strings.Contains(w.Body.String(), "url") {
			t.Fatalf("a presign bound to birth A, signed after its run was deleted and pruned = %d %q; want 404 \"attachment not found\" and no URL", w.Code, strings.TrimSpace(w.Body.String()))
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the presign deadlocked")
	}
}
