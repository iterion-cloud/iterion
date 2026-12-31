package server

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/runview"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// refusedRunIDs are run IDs the filesystem store refuses for their form
// (store.ErrInvalidRunID): a traversal, a control character, and an ID longer
// than a file name may be.
var refusedRunIDs = map[string]string{
	"traversal":         "a..b",
	"control character": "x\x01",
	"300 bytes":         strings.Repeat("x", 300),
}

// refusedIDDeadline bounds the answer to a refused ID: the store refuses it
// before it opens a file, never after a lock retried on a name the OS refuses.
const refusedIDDeadline = time.Second

type refusedRunIDReply struct {
	status  int
	body    string
	elapsed time.Duration
}

// sendRefusedRunID sends method path to base with token as bearer (none when
// empty) and expectedBirth as the expectation header (none when empty).
func sendRefusedRunID(t *testing.T, base, method, path, token, expectedBirth string) refusedRunIDReply {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, base+path, nil)
	if err != nil {
		t.Fatalf("new request %s %s: %v", method, path, err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if expectedBirth != "" {
		req.Header.Set(expectedBirthHeader, expectedBirth)
	}
	start := time.Now()
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %.80s: %v", method, path, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	return refusedRunIDReply{status: resp.StatusCode, body: string(raw), elapsed: time.Since(start)}
}

// wantRefusedRunID404 holds every run route to the answer a GET of a run the
// store refuses for its ID gives: 404 within refusedIDDeadline, never a
// server failure.
func wantRefusedRunID404(t *testing.T, label string, got refusedRunIDReply) {
	t.Helper()
	if got.elapsed > refusedIDDeadline {
		t.Errorf("%s answered %d after %s, want an answer within %s", label, got.status, got.elapsed, refusedIDDeadline)
		return
	}
	if got.status != http.StatusNotFound {
		t.Errorf("%s = %d %s, want 404", label, got.status, got.body)
	}
}

// TestEveryRunRouteAnswersARefusedRunIDNotFound: on the production chain, a
// run ID the store refuses for its form answers 404 on every run-wildcard
// route — every GET and every mutating route, the sockets included — within
// a second: the auth-on chain answers at its run scope (scopeRunByID), the
// local chain (DisableAuth) in each handler, through one helper
// (writeRefusedRunID). None answers 500, none waits on a lock retried on a
// name the OS refuses.
func TestEveryRunRouteAnswersARefusedRunIDNotFound(t *testing.T) {
	t.Run("auth off", func(t *testing.T) {
		fx := newGateFixture(t, true)
		routes := classRoutes(fx.srv, "RUNID")
		if len(routes) < 70 {
			t.Fatalf("only %d run-wildcard routes found", len(routes))
		}
		for name, id := range refusedRunIDs {
			for _, rt := range routes {
				path := strings.ReplaceAll(rt[1], "RUNID", url.PathEscape(id))
				wantRefusedRunID404(t, "auth off "+name+": "+rt[0]+" "+rt[1], sendRefusedRunID(t, fx.hs.URL, rt[0], path, "", ""))
			}
		}
	})
	t.Run("auth on", func(t *testing.T) {
		srv, _ := newRunScopeServer(t)
		ts := fullStack(t, srv)
		token := liveBearer(t, srv, caller("u-member-a", "tenant-A"))
		routes := classRoutes(srv, "RUNID")
		if len(routes) < 70 {
			t.Fatalf("only %d run-wildcard routes found", len(routes))
		}
		for name, id := range refusedRunIDs {
			for _, rt := range routes {
				path := strings.ReplaceAll(rt[1], "RUNID", url.PathEscape(id))
				wantRefusedRunID404(t, "auth on "+name+": "+rt[0]+" "+rt[1], sendRefusedRunID(t, ts.URL, rt[0], path, token, ""))
			}
		}
	})
}

// TestRunOriginGateAnswersARefusedRunIDNotFound: a request that names an
// expected birth for a run ID the store refuses for its form answers the 404
// the same request answers without the expectation — never the gate's 503
// scope_unavailable, a server failure a client retries.
func TestRunOriginGateAnswersARefusedRunIDNotFound(t *testing.T) {
	fx := newGateFixture(t, true)
	for name, id := range refusedRunIDs {
		for _, method := range []string{http.MethodGet, http.MethodDelete} {
			path := "/api/runs/" + url.PathEscape(id)
			without := sendRefusedRunID(t, fx.hs.URL, method, path, "", "")
			with := sendRefusedRunID(t, fx.hs.URL, method, path, "", "AAAAAAAAAAAAAAAAAAAAAAAAAA")
			label := name + ": " + method + " /api/runs/{id}"
			wantRefusedRunID404(t, label+" without an expected birth", without)
			wantRefusedRunID404(t, label+" with an expected birth", with)
			if with.status != without.status || with.body != without.body {
				t.Errorf("%s: with an expected birth %d %s, without %d %s; want the same answer", label, with.status, with.body, without.status, without.body)
			}
		}
	}
}

// formBlindStore is the filesystem store seen through the run store interface
// alone: it refuses no run ID by its form ahead of its reads
// (store.CheckRunID answers nil), as a store with no RunIDChecker does, while
// its reads still refuse such an ID (store.ErrInvalidRunID).
type formBlindStore struct{ store.RunStore }

// TestRunOriginGateAnswersARefusedReadNotFound: on a store that refuses no
// run ID by its form ahead of its reads, the gate meets the refusal on the
// read it makes to check an expected birth (CaptureRunOrigin): it answers the
// 404 of a run that does not exist, never the 503 scope_unavailable of a scope
// it could not check, a server failure a client retries.
func TestRunOriginGateAnswersARefusedReadNotFound(t *testing.T) {
	workDir := t.TempDir()
	storeDir := filepath.Join(workDir, ".iterion")
	srv := New(Config{WorkDir: workDir, StoreDir: storeDir, SkipProjectRegistration: true, DisableAuth: true}, iterlog.New(iterlog.LevelError, os.Stderr))
	if srv.runs == nil {
		t.Fatal("run console service not wired")
	}
	native, err := store.New(storeDir)
	if err != nil {
		t.Fatal(err)
	}
	blind := formBlindStore{RunStore: native}
	srv.runs.Stop(t.Context())
	srv.runs = newTestRunviewService(t, storeDir, runview.WithRecoveryPassive(), runview.WithStore(blind))
	hs := httptest.NewServer(srv.Handler())
	t.Cleanup(func() {
		hs.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	})
	for name, id := range refusedRunIDs {
		if err := store.CheckRunID(blind, id); err != nil {
			t.Fatalf("fixture premise: the form-blind store refuses %s ahead of its reads: %v", name, err)
		}
		for _, method := range []string{http.MethodGet, http.MethodDelete} {
			got := sendRefusedRunID(t, hs.URL, method, "/api/runs/"+url.PathEscape(id), "", "AAAAAAAAAAAAAAAAAAAAAAAAAA")
			wantRefusedRunID404(t, name+": "+method+" /api/runs/{id} with an expected birth on a form-blind store", got)
			if strings.Contains(got.body, errCodeScopeUnavailable) {
				t.Errorf("%s: %s with an expected birth answered %s", name, method, got.body)
			}
		}
	}
}
