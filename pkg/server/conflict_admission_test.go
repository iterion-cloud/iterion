package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/internal/gittest"
	"github.com/iterion-cloud/iterion/internal/httpx"
	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/identity"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/runtime"
	"github.com/iterion-cloud/iterion/pkg/runview"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// conflictRouteRequests are the three routes that list a run's merge
// conflicts and answer with a listing.
var conflictRouteRequests = []struct{ method, path, body string }{
	{http.MethodGet, "/api/runs/run-1/merge/conflicts", ""},
	{http.MethodPost, "/api/runs/run-1/merge/conflicts/resolve", `{"path":"a.txt","content":"x\n"}`},
	{http.MethodPost, "/api/runs/run-1/merge/conflicts/resolve-with-agent", `{}`},
}

// serveConflictRoute serves one conflict route request against the
// server's mux.
func serveConflictRoute(t *testing.T, srv *Server, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, req)
	return rec
}

// gateFree reports whether nothing holds any of g's ceiling.
func gateFree(g *conflictAdmissionGate) bool {
	if !g.sem.TryAcquire(g.capacity) {
		return false
	}
	g.sem.Release(g.capacity)
	return true
}

// Every route that lists a run's merge conflicts takes its weight of the
// listings' own ceiling: while the ceiling is held, each is refused 503 +
// Retry-After with its stable code, at once.
func TestConflictListingAdmission_RefusesPastTheCeiling(t *testing.T) {
	t.Setenv(EnvConflictAdmissionMaxMB, "1") // a listing heavier than the ceiling is charged all of it
	srv := newAdmissionTestServer(t)
	g := srv.conflictAdmission
	if g == nil {
		t.Fatal("the gate is nil — the env ceiling did not resolve")
	}
	// Another organization holds all but less than one share of the ceiling.
	occupied := g.capacity - g.share + 1
	if !g.sem.TryAcquire(occupied) {
		t.Fatal("occupy the gate")
	}
	defer g.sem.Release(occupied)
	for _, rq := range conflictRouteRequests {
		start := time.Now()
		rec := serveConflictRoute(t, srv, rq.method, rq.path, rq.body)
		if rec.Code != http.StatusServiceUnavailable {
			t.Errorf("%s %s past the ceiling = %d %s, want 503", rq.method, rq.path, rec.Code, rec.Body.String())
			continue
		}
		if rec.Header().Get("Retry-After") == "" {
			t.Errorf("%s %s: the 503 carries no Retry-After", rq.method, rq.path)
		}
		var body struct {
			Error     string `json:"error"`
			ErrorCode string `json:"error_code"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body.ErrorCode != conflictListingCode || body.Error != httpx.InternalServerError {
			t.Errorf("%s %s: the refusal body = %q, want the stable %s code and the public 5xx text %q", rq.method, rq.path, rec.Body.String(), conflictListingCode, httpx.InternalServerError)
		}
		if el := time.Since(start); el > time.Second {
			t.Errorf("%s %s: refused after %s, want at once", rq.method, rq.path, el)
		}
	}
}

// The twin: on an unheld gate the same requests go through to the run
// (unknown here), never refused by the ceiling, and give it all back.
func TestConflictListingAdmission_ServesUnderTheCeiling(t *testing.T) {
	t.Setenv(EnvConflictAdmissionMaxMB, "1")
	srv := newAdmissionTestServer(t)
	for _, rq := range conflictRouteRequests {
		rec := serveConflictRoute(t, srv, rq.method, rq.path, rq.body)
		if rec.Code == http.StatusServiceUnavailable || strings.Contains(rec.Body.String(), conflictListingCode) {
			t.Errorf("%s %s on an unheld gate = %d %s, want it served", rq.method, rq.path, rec.Code, rec.Body.String())
		}
		if !gateFree(srv.conflictAdmission) {
			t.Fatalf("%s %s kept a share of the ceiling after its response", rq.method, rq.path)
		}
	}
}

// A conflict bound that is no whole number of MiB up to its cap answers 500
// with its stable code, before any listing — the weight it sets cannot be
// computed — and the server log names the variable.
func TestConflictListingAdmission_MalformedBoundNamesItsVariable(t *testing.T) {
	for _, v := range []string{"lots", "1500000000000"} {
		t.Run(v, func(t *testing.T) {
			t.Setenv(runtime.EnvConflictMaxTotalMB, v)
			var logged bytes.Buffer
			workDir := t.TempDir()
			srv := New(Config{
				WorkDir:                 workDir,
				StoreDir:                workDir + "/.iterion",
				SkipProjectRegistration: true,
			}, iterlog.New(iterlog.LevelError, &logged))
			for _, rq := range conflictRouteRequests {
				logged.Reset()
				rec := serveConflictRoute(t, srv, rq.method, rq.path, rq.body)
				if rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), conflictBoundsCode) {
					t.Errorf("%s %s with a malformed bound = %d %s, want 500 with %s", rq.method, rq.path, rec.Code, rec.Body.String(), conflictBoundsCode)
				}
				if !strings.Contains(logged.String(), runtime.EnvConflictMaxTotalMB) {
					t.Errorf("%s %s: the server log %q does not name %s", rq.method, rq.path, logged.String(), runtime.EnvConflictMaxTotalMB)
				}
			}
		})
	}
}

// The default ceiling is an eighth of the Go memory limit — 115 MiB on
// the chart's default 1Gi server (a 921 MiB limit), 230 MiB on a 2Gi one,
// 256 MiB with no limit — and a team's share is half of it: under the
// default bounds one listing, and the agent's first phase, fit one team's
// share at 1Gi, so a team holding its share leaves room for another's
// listing. The write deadline is 15s a MiB: the operator doc's numbers.
func TestConflictListingAdmission_DefaultsFitAnOrgShare(t *testing.T) {
	for _, env := range []string{EnvConflictAdmissionMaxMB, EnvConflictOrgSharePercent, EnvConflictWriteTimeout, runtime.EnvConflictMaxFileMB, runtime.EnvConflictMaxTotalMB, runview.EnvConflictAgentPromptMB} {
		t.Setenv(env, "")
	}
	listing, err := runview.MergeConflictsWeight(1)
	if err != nil {
		t.Fatal(err)
	}
	agent, err := runview.MergeConflictsAgentWeight()
	if err != nil {
		t.Fatal(err)
	}
	const gib = int64(1) << 30
	for _, c := range []struct {
		limit, ceilingMiB int64
	}{{gib * 9 / 10, 115}, {2 * gib * 9 / 10, 230}, {math.MaxInt64, 256}} {
		ceiling := conflictCeiling(c.limit)
		share := ceiling / 100 * defaultConflictOrgSharePercent
		t.Logf("limit %d MiB: ceiling %d MiB, organization share %.1f MiB; listing %.1f MiB, agent's first phase %.1f MiB", c.limit>>20, ceiling>>20, float64(share)/(1<<20), float64(listing)/(1<<20), float64(agent)/(1<<20))
		if ceiling>>20 != c.ceilingMiB {
			t.Errorf("a %d-byte memory limit derives a %d MiB ceiling, want %d", c.limit, ceiling>>20, c.ceilingMiB)
		}
		if listing > share || agent > share || ceiling-share < listing {
			t.Errorf("a %d MiB ceiling (share %d): a %d-byte listing or a %d-byte agent does not fit a share, or a held share leaves no listing room", ceiling>>20, share, listing, agent)
		}
	}
	_, timeout := conflictAdmissionFromEnv()
	if listing>>20 < 44 || listing>>20 > 48 || timeout != 15*time.Second {
		t.Fatalf("listing %d MiB, deadline %s: want about 45 MiB and 15s, as the doc states", listing>>20, timeout)
	}
}

// conflictedRunRepo is a repository whose index records each of names as
// unmerged (stages 1-3), each worktree file size bytes of plain text.
func conflictedRunRepo(t *testing.T, names []string, content []byte) string {
	t.Helper()
	dir := t.TempDir()
	gittest.Run(t, dir, "init", "-q", "-b", "main")
	blobFile := filepath.Join(t.TempDir(), "blob")
	if err := os.WriteFile(blobFile, []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	blob := strings.TrimSpace(gittest.Run(t, dir, "hash-object", "-w", blobFile))
	var info bytes.Buffer
	for _, n := range names {
		for _, st := range []string{"1", "2", "3"} {
			fmt.Fprintf(&info, "100644 %s %s\t%s\n", blob, st, n)
		}
	}
	cmd := gittest.Cmd(dir, "update-index", "--index-info")
	cmd.Stdin = &info
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("update-index: %v %s", err, out)
	}
	for _, n := range names {
		if err := os.WriteFile(filepath.Join(dir, n), content, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// seedConflictedRun records runID as a finished local run conflicted on
// repoDir, its pending message msg.
func seedConflictedRun(t *testing.T, storeDir, repoDir, runID, msg string) {
	t.Helper()
	st, err := store.New(storeDir)
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	ctx := context.Background()
	if _, err := st.CreateRun(ctx, runID, "wf", nil); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	r, err := st.LoadRun(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	r.Worktree, r.RepoRoot, r.WorkDir = true, repoDir, repoDir
	r.Status = store.RunStatusFinished
	r.MergeStatus = store.MergeStatusConflicted
	r.PendingMergeMessage, r.PendingMergeInto = msg, "main"
	if err := st.SaveRun(ctx, r); err != nil {
		t.Fatal(err)
	}
}

// stalledConflictsGET sends GET /merge/conflicts on a socket with a tiny
// receive buffer and never reads the answer.
func stalledConflictsGET(t *testing.T, addr, runID string, team ...string) net.Conn {
	t.Helper()
	d := net.Dialer{Control: func(network, address string, c syscall.RawConn) error {
		var serr error
		if err := c.Control(func(fd uintptr) {
			serr = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_RCVBUF, 4096)
		}); err != nil {
			return err
		}
		return serr
	}}
	conn, err := d.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	header := ""
	if len(team) > 0 && team[0] != "" {
		header = teamHeader + ": " + team[0] + "\r\n"
	}
	fmt.Fprintf(conn, "GET /api/runs/%s/merge/conflicts HTTP/1.1\r\nHost: %s\r\n%s\r\n", runID, addr, header)
	return conn
}

// stalledListingServer is a server over real TCP (its full handler chain)
// with a conflicted run whose listing is about 21 MiB of JSON.
func stalledListingServer(t *testing.T) (srv *Server, hs *httptest.Server, runID string) {
	t.Helper()
	t.Setenv(runtime.EnvConflictMaxFileMB, "8")
	t.Setenv(runtime.EnvConflictMaxTotalMB, "32")
	workDir := t.TempDir()
	srv = New(Config{
		WorkDir:                 workDir,
		StoreDir:                workDir + "/.iterion",
		SkipProjectRegistration: true,
		DisableAuth:             true,
	}, iterlog.New(iterlog.LevelError, os.Stderr))
	if srv.runs == nil || srv.conflictAdmission == nil || srv.readAdmission == nil {
		t.Fatal("runs or a gate not wired")
	}
	repo := conflictedRunRepo(t, []string{"a.txt", "b.txt", "c.txt"}, bytes.Repeat([]byte("abcdefghijklmno\n"), 7<<20/16))
	runID = "run-stall"
	seedConflictedRun(t, srv.cfg.StoreDir, repo, runID, "")
	hs = httptest.NewServer(srv.handler)
	t.Cleanup(hs.Close)
	return srv, hs, runID
}

// parseStatus posts a DSL source of about n bytes to /api/parse and returns
// the status.
func parseStatus(t *testing.T, url string, n int) int {
	t.Helper()
	src := "agent a:\n  model: \"x/y\"\n\nworkflow main:\n  a -> done\n"
	src += strings.Repeat("\n", max(0, n-len(src)))
	body, _ := json.Marshal(map[string]string{"source": src})
	resp, err := http.Post(url+"/api/parse", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode
}

// Clients that request listings and never read them hold the listings'
// ceiling only: every DSL reading of the replica is still served. The four
// such clients the listings' ceiling admits at once would hold 358 MiB of
// the DSL readings' 512 if a listing took its weight there, leaving no room
// for a 400 KiB source (200 MiB of it).
func TestConflictListingAdmission_StalledClientsLeaveDSLReadsServed(t *testing.T) {
	srv, hs, runID := stalledListingServer(t)
	addr := strings.TrimPrefix(hs.URL, "http://")
	for range 4 {
		stalledConflictsGET(t, addr, runID)
	}
	deadline := time.Now().Add(10 * time.Second)
	for gateFree(srv.conflictAdmission) {
		if time.Now().After(deadline) {
			t.Fatal("the stalled listings never held the listings' ceiling")
		}
		time.Sleep(20 * time.Millisecond)
	}
	time.Sleep(500 * time.Millisecond)
	for _, n := range []int{400 << 10, 2 << 10} {
		if code := parseStatus(t, hs.URL, n); code != http.StatusOK {
			t.Fatalf("parse(%d bytes) beside four stalled listings = %d, want 200", n, code)
		}
	}
}

// A client that requests a listing and never reads it holds, while its
// response is written, the body only — no more than the listing's 32 MiB
// of files JSON and its pending fields, never the weight it was admitted
// for (about 90 MiB) — and only until the write deadline: past it, the
// ceiling is whole again.
func TestConflictListingAdmission_AStalledClientReleasesAtTheWriteDeadline(t *testing.T) {
	t.Setenv(EnvConflictWriteTimeout, "2s")
	srv, hs, runID := stalledListingServer(t)
	g := srv.conflictAdmission
	stalledConflictsGET(t, strings.TrimPrefix(hs.URL, "http://"), runID)
	held := time.Now().Add(10 * time.Second)
	for gateFree(g) {
		if time.Now().After(held) {
			t.Fatal("the stalled listing never held the listings' ceiling")
		}
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(500 * time.Millisecond)
	if rest := g.capacity - 34<<20; !g.sem.TryAcquire(rest) {
		t.Fatal("the stalled listing holds more than its body while its response is written")
	} else {
		g.sem.Release(rest)
	}
	since := time.Now()
	for !gateFree(srv.conflictAdmission) {
		if time.Since(since) > 5*time.Second {
			t.Fatalf("the stalled listing still holds the ceiling %s after its 2s write deadline", time.Since(since).Round(time.Millisecond))
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// discardWriter is a ResponseWriter that keeps nothing of the body.
type discardWriter struct {
	h    http.Header
	code int
	n    int64
}

func (d *discardWriter) Header() http.Header         { return d.h }
func (d *discardWriter) WriteHeader(code int)        { d.code = code }
func (d *discardWriter) Write(p []byte) (int, error) { d.n += int64(len(p)); return len(p), nil }

// One listing near its bound, its files written in '<' (six bytes each in
// the JSON) and its pending message the longest a merge records, allocates
// — from the run's record to the last byte of its response — less than the
// weight its route admits (runview.MergeConflictsWeight) besides what
// loading the run record alone allocates: what it allocates, freed or not
// (MemStats.TotalAlloc), bounds what it holds at once.
func TestConflictListing_AllocatesWithinItsWeight(t *testing.T) {
	t.Setenv(runtime.EnvConflictMaxFileMB, "1")
	t.Setenv(runtime.EnvConflictMaxTotalMB, "4")
	srv := newAdmissionTestServer(t)
	region := "<<<<<<< HEAD\n" + strings.Repeat(strings.Repeat("<", 255)+"\n", 1200) + "=======\nx\n>>>>>>> feature\n"
	repo := conflictedRunRepo(t, []string{"a.txt", "b.txt", "c.txt"}, []byte(region))
	runID := "run-weight"
	seedConflictedRun(t, srv.cfg.StoreDir, repo, runID, strings.Repeat("<", runtime.MaxSquashMessageBytes))
	weight, err := runview.MergeConflictsWeight(1)
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.New(srv.cfg.StoreDir)
	if err != nil {
		t.Fatal(err)
	}
	var before, after goruntime.MemStats
	goruntime.GC()
	goruntime.ReadMemStats(&before)
	if _, err := st.LoadRun(context.Background(), runID); err != nil {
		t.Fatal(err)
	}
	goruntime.ReadMemStats(&after)
	load := after.TotalAlloc - before.TotalAlloc
	w := &discardWriter{h: http.Header{}}
	req := httptest.NewRequest(http.MethodGet, "/api/runs/"+runID+"/merge/conflicts", nil)
	goruntime.GC()
	goruntime.ReadMemStats(&before)
	srv.mux.ServeHTTP(w, req)
	goruntime.ReadMemStats(&after)
	if w.code != 0 && w.code != http.StatusOK || w.n < 3<<20 {
		t.Fatalf("the listing answered %d with %d bytes, want a near-bound listing", w.code, w.n)
	}
	alloc := after.TotalAlloc - before.TotalAlloc
	t.Logf("served %d bytes; allocated %d (%.1f MiB), the record's load %d; weight %d (%.1f MiB)", w.n, alloc, float64(alloc)/(1<<20), load, weight, float64(weight)/(1<<20))
	if alloc-load > uint64(weight) {
		t.Fatalf("the listing allocated %d bytes besides the record's load, past the %d its route admits", alloc-load, weight)
	}
}

// A merge request whose commit message is longer than a merge records is
// refused 400 with its stable code, before any claim: the run is left as
// found.
func TestMergeRun_RefusesACommitMessageOverItsBound(t *testing.T) {
	srv, hs := newTestServer(t)
	repo := setupConflictingRepo(t)
	runID := "run-long-message"
	seedConflictRun(t, srv, repo, runID)
	body, _ := json.Marshal(map[string]string{"commit_message": strings.Repeat("m", runtime.MaxSquashMessageBytes+1)})
	resp, err := http.Post(hs.URL+"/api/runs/"+runID+"/merge", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(string(got), mergeRequestOverBoundCode) {
		t.Fatalf("POST /merge with a message over the bound = %d %s, want 400 with %s", resp.StatusCode, got, mergeRequestOverBoundCode)
	}
	if r := loadRun(t, srv, runID); r.MergeStatus != "" || r.PendingMergeMessage != "" {
		t.Fatalf("the refused merge left merge_status %q and a %d-byte pending message, want the run as found", r.MergeStatus, len(r.PendingMergeMessage))
	}
}

// The ceiling and the write deadline are read at server start: 0 removes
// either, and a value that is no count (no Go duration) keeps the default,
// said on stderr.
func TestConflictAdmissionFromEnv_ZeroRemovesAndInvalidKeepsTheDefault(t *testing.T) {
	t.Setenv(EnvConflictAdmissionMaxMB, "0")
	t.Setenv(EnvConflictWriteTimeout, "0")
	if g, d := conflictAdmissionFromEnv(); g != nil || d != 0 {
		t.Fatalf("0 and 0: gate %v, deadline %s; want no gate and no deadline", g, d)
	}
	stderr := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stderr = w
	t.Setenv(EnvConflictAdmissionMaxMB, "lots")
	t.Setenv(EnvConflictWriteTimeout, "soon")
	g, d := conflictAdmissionFromEnv()
	os.Stderr = stderr
	_ = w.Close()
	said, _ := io.ReadAll(r)
	if g == nil || g.capacity != defaultConflictAdmissionMaxMB<<20 || d != defaultConflictWriteTimeout {
		t.Fatalf("invalid values: gate %+v, deadline %s; want the defaults", g, d)
	}
	for _, env := range []string{EnvConflictAdmissionMaxMB, EnvConflictWriteTimeout} {
		if !strings.Contains(string(said), env) {
			t.Errorf("stderr %q does not name %s", said, env)
		}
	}
}

// A client that leaves while the resolver agent waits on its model ends the
// call: the request's share of the ceiling comes back, the model never
// answering.
func TestConflictListingAdmission_AnAgentCallEndsWhenItsClientLeaves(t *testing.T) {
	hang := make(chan struct{})
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		select {
		case <-hang:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(model.Close)
	t.Cleanup(func() { close(hang) })
	t.Setenv("OPENAI_BASE_URL", model.URL)
	t.Setenv("OPENAI_API_KEY", "test-key")
	workDir := t.TempDir()
	srv := New(Config{
		WorkDir:                 workDir,
		StoreDir:                workDir + "/.iterion",
		SkipProjectRegistration: true,
		DisableAuth:             true,
	}, iterlog.New(iterlog.LevelError, os.Stderr))
	repo := conflictedRunRepo(t, []string{"a.txt"}, []byte("<<<<<<< HEAD\nx\n=======\ny\n>>>>>>> feature\n"))
	runID := "run-agent-leaves"
	seedConflictedRun(t, srv.cfg.StoreDir, repo, runID, "")
	hs := httptest.NewServer(srv.handler)
	t.Cleanup(hs.Close)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, hs.URL+"/api/runs/"+runID+"/merge/conflicts/resolve-with-agent", strings.NewReader(`{"model":"openai/gpt-5.5"}`))
		req.Header.Set("Content-Type", "application/json")
		if resp, err := http.DefaultClient.Do(req); err == nil {
			resp.Body.Close()
		}
	}()
	held := time.Now().Add(10 * time.Second)
	for gateFree(srv.conflictAdmission) {
		if time.Now().After(held) {
			t.Fatal("the agent call never held the listings' ceiling")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done
	since := time.Now()
	for !gateFree(srv.conflictAdmission) {
		if time.Since(since) > 5*time.Second {
			t.Fatal("the agent call still holds the ceiling 5s after its client left")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// teamHeader and orgHeader name, in the tests below, the team and the
// organization a request acts in: the route's scope re-anchors the caller's
// identity on the run's team and its organization
// (TestConflictShareKey_IsTheRunsOrganization), which the test wrapper
// stands in for.
const (
	teamHeader = "X-Test-Team"
	orgHeader  = "X-Test-Org"
)

// asTeam serves h with the identity of the team and the organization the
// request's teamHeader and orgHeader name.
func asTeam(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := auth.WithIdentity(r.Context(), auth.Identity{UserID: "u-" + r.Header.Get(teamHeader), TeamID: r.Header.Get(teamHeader), OrgID: r.Header.Get(orgHeader)})
		h.ServeHTTP(w, r.WithContext(ctx))
	})
}

// An organization whose requests hold its share of the ceiling is refused
// 429 + Retry-After with its own code, at once — from any of its teams;
// another organization's request is still admitted.
func TestConflictListingAdmission_RefusesAnOrgPastItsShare(t *testing.T) {
	t.Setenv(EnvConflictAdmissionMaxMB, "512")
	srv := newAdmissionTestServer(t)
	g := srv.conflictAdmission
	if !g.reserve("org:org-a", g.share) || !g.sem.TryAcquire(g.share) {
		t.Fatal("hold org-a's share")
	}
	defer func() { g.sem.Release(g.share); g.unreserve("org:org-a", g.share) }()
	h := asTeam(srv.mux)
	for _, rq := range conflictRouteRequests {
		serve := func(team, org string) *httptest.ResponseRecorder {
			req := httptest.NewRequest(rq.method, rq.path, strings.NewReader(rq.body))
			req.Header.Set(teamHeader, team)
			req.Header.Set(orgHeader, org)
			if rq.body != "" {
				req.Header.Set("Content-Type", "application/json")
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			return rec
		}
		for _, team := range []string{"team-a1", "team-a2"} {
			rec := serve(team, "org-a")
			if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" || !strings.Contains(rec.Body.String(), conflictOrgShareCode) || !strings.Contains(rec.Body.String(), EnvConflictOrgSharePercent) {
				t.Errorf("%s %s from %s of an organization holding its share = %d %q (Retry-After %q), want 429 %s naming %s", rq.method, rq.path, team, rec.Code, rec.Body.String(), rec.Header().Get("Retry-After"), conflictOrgShareCode, EnvConflictOrgSharePercent)
			}
		}
		if rec := serve("team-b", "org-b"); rec.Code == http.StatusTooManyRequests || rec.Code == http.StatusServiceUnavailable {
			t.Errorf("%s %s from another organization = %d %q, want it admitted", rq.method, rq.path, rec.Code, rec.Body.String())
		}
	}
}

// stalledConflictsGETAs is stalledConflictsGET in the name of a team of an
// organization; it reports the status line's code once the head arrives
// (0 when none does within wait).
func stalledConflictsGETAs(t *testing.T, addr, runID, team, org string, wait time.Duration) (net.Conn, int) {
	t.Helper()
	d := net.Dialer{Control: func(network, address string, c syscall.RawConn) error {
		var serr error
		if err := c.Control(func(fd uintptr) {
			serr = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_RCVBUF, 4096)
		}); err != nil {
			return err
		}
		return serr
	}}
	conn, err := d.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	fmt.Fprintf(conn, "GET /api/runs/%s/merge/conflicts HTTP/1.1\r\nHost: %s\r\n%s: %s\r\n%s: %s\r\n\r\n", runID, addr, teamHeader, team, orgHeader, org)
	_ = conn.SetReadDeadline(time.Now().Add(wait))
	head := make([]byte, 16)
	n, _ := io.ReadFull(conn, head)
	_ = conn.SetReadDeadline(time.Time{})
	var code int
	if n == len(head) {
		_, _ = fmt.Sscanf(string(head), "HTTP/1.1 %d", &code)
	}
	return conn, code
}

// Over real TCP, an organization whose four teams flood the listing route
// with requests they never read holds no more than one organization's
// share: the teams are the organization's to create, its share is not, and
// another organization's listings are served throughout — on a 1Gi
// server's ceiling (115 MiB, a share of 57.5), where four teams keyed apart
// would fill it whole.
func TestConflictListingAdmission_AnOrgsTeamsLeaveAnotherOrgServed(t *testing.T) {
	t.Setenv(EnvConflictAdmissionMaxMB, "115")
	t.Setenv(EnvConflictWriteTimeout, "15s")
	workDir := t.TempDir()
	srv := New(Config{
		WorkDir:                 workDir,
		StoreDir:                workDir + "/.iterion",
		SkipProjectRegistration: true,
		DisableAuth:             true,
	}, iterlog.New(iterlog.LevelError, os.Stderr))
	g := srv.conflictAdmission
	listing, err := runview.MergeConflictsWeight(1)
	if err != nil {
		t.Fatal(err)
	}
	// Each attacker listing's body fills what its share leaves beside a
	// listing being admitted: the shape that keeps the most of a share.
	per := int(g.share-listing-(400<<10)) / 3
	line := strings.Repeat("abcdefghijklmnopqrstuvwxyz012345", 32)[:1023] + "\n"
	content := []byte(strings.Repeat(line, per/len(line)))
	const teams = 4
	for i := range teams {
		seedConflictedRun(t, srv.cfg.StoreDir, conflictedRunRepo(t, []string{"a.txt", "b.txt", "c.txt"}, content), fmt.Sprintf("run-a%d", i), "")
	}
	seedConflictedRun(t, srv.cfg.StoreDir, conflictedRunRepo(t, []string{"v.txt"}, []byte("<<<<<<< HEAD\nours\n=======\ntheirs\n>>>>>>> x\n")), "run-victim", "")
	hs := httptest.NewServer(asTeam(srv.mux))
	t.Cleanup(hs.Close)
	addr := strings.TrimPrefix(hs.URL, "http://")
	stop := make(chan struct{})
	done := make(chan struct{})
	var mu sync.Mutex
	admitted := 0
	go func() {
		defer close(done)
		for {
			for i := range teams {
				select {
				case <-stop:
					return
				default:
				}
				if _, code := stalledConflictsGETAs(t, addr, fmt.Sprintf("run-a%d", i), fmt.Sprintf("team-a%d", i), "org-attacker", 2*time.Second); code == http.StatusOK {
					mu.Lock()
					admitted++
					mu.Unlock()
				}
			}
			time.Sleep(100 * time.Millisecond)
		}
	}()
	time.Sleep(2 * time.Second)
	var ok, refused int
	for range 16 {
		req, _ := http.NewRequest(http.MethodGet, hs.URL+"/api/runs/run-victim/merge/conflicts", nil)
		req.Header.Set(teamHeader, "team-victim")
		req.Header.Set(orgHeader, "org-victim")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			ok++
		} else {
			refused++
			t.Logf("victim refused %d", resp.StatusCode)
		}
		time.Sleep(250 * time.Millisecond)
	}
	close(stop)
	<-done
	mu.Lock()
	t.Logf("the attacker organization's %d teams had %d stalled listings admitted; the victim organization: %d x 200, %d refused", teams, admitted, ok, refused)
	mu.Unlock()
	if admitted == 0 {
		t.Fatal("no attacker listing was admitted: the flood never held the ceiling")
	}
	if refused > 0 {
		t.Fatalf("another organization was refused %d of %d listings beside one organization's four stalling teams", refused, ok+refused)
	}
}

// The share is keyed on the organization of the run a request acts on, as
// the route's scope re-anchors the caller: a member whose credential names
// another organization, an org admin reading through the org lineage and an
// org member through the org-shared axis all act in the run's organization,
// and two teams of one organization share one key — teams are
// self-service, organizations are not.
func TestConflictShareKey_IsTheRunsOrganization(t *testing.T) {
	srv, _ := newRunScopeServer(t)
	ctx := context.Background()
	shared := identity.RunVisibilityOrg
	if _, err := srv.authStore().PatchTeam(ctx, "tenant-A", identity.TeamPatch{RunVisibility: &shared}); err != nil {
		t.Fatal(err)
	}
	if _, err := srv.authStore().CreateUser(ctx, identity.User{ID: "u-orgmember", Email: "u-orgmember@x", Status: identity.UserStatusActive}); err != nil {
		t.Fatal(err)
	}
	if err := srv.authStore().UpsertOrgMembership(ctx, identity.OrgMembership{UserID: "u-orgmember", OrgID: "org-1", Role: identity.OrgRoleMember}); err != nil {
		t.Fatal(err)
	}
	foreign := caller("u-member-a", "tenant-A")
	foreign.OrgID = "org-other"
	for _, tc := range []struct {
		name string
		id   auth.Identity
		via  string
	}{
		{"member", caller("u-member-a", "tenant-A"), "membership"},
		{"member whose credential names another organization", foreign, "membership"},
		{"org admin", caller("u-orgadmin", ""), "org-admin-lineage"},
		{"org member through the org-shared axis", caller("u-orgmember", ""), "org-shared"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, got, _ := scoped(t, srv, http.MethodGet, "/api/runs/run-1/merge/conflicts", tc.id)
			if code != http.StatusOK || got.Via != tc.via {
				t.Fatalf("scope = %d via %q, want 200 via %s", code, got.Via, tc.via)
			}
			if key := conflictShareKey(got); key != "org:org-1" {
				t.Fatalf("share key = %q, want the run's organization org:org-1", key)
			}
		})
	}
	a, okA, errA := identityInTeamOn(srv.authStore(), ctx, caller("u-both", "tenant-A"), "tenant-A", true)
	b, okB, errB := identityInTeamOn(srv.authStore(), ctx, caller("u-both", "tenant-B"), "tenant-B", true)
	if errA != nil || errB != nil || !okA || !okB {
		t.Fatalf("re-scope: %v %v %t %t", errA, errB, okA, okB)
	}
	if ka, kb := conflictShareKey(a), conflictShareKey(b); ka != kb || ka != "org:org-1" {
		t.Fatalf("two teams of org-1 key %q and %q, want one org:org-1", ka, kb)
	}
}

// A run whose team has no organization — an operator migration's leftover:
// a tenant cannot create one — keys on the caller's own organization, or on
// the team when the caller's credential names none.
func TestConflictShareKey_AnOrphanTeamKeysOnTheCallersOrganization(t *testing.T) {
	srv, _ := newRunScopeServer(t)
	ctx := context.Background()
	if _, err := srv.authStore().CreateTeam(ctx, identity.Team{ID: "t-orphan", Slug: "orphan", Name: "Orphan"}); err != nil {
		t.Fatal(err)
	}
	if err := srv.authStore().UpsertMembership(ctx, identity.Membership{UserID: "u-member-a", TeamID: "t-orphan", Role: identity.RoleMember}); err != nil {
		t.Fatal(err)
	}
	for credOrg, want := range map[string]string{"": "team:t-orphan", "org-x": "org:org-x"} {
		id := caller("u-member-a", "t-orphan")
		id.OrgID = credOrg
		got, ok, err := identityInTeamOn(srv.authStore(), ctx, id, "t-orphan", true)
		if err != nil || !ok {
			t.Fatalf("re-scope on the orphan team: %v %t", err, ok)
		}
		if k := conflictShareKey(got); k != want {
			t.Errorf("a caller whose credential names %q keys %q on a team with no organization, want %q", credOrg, k, want)
		}
	}
}

// The ceiling is charged a request's whole weight, whatever the share: a
// share smaller than a listing clamps the organization's ledger only, so
// the ceiling still admits no more listings than it can hold — never one
// per organization.
func TestConflictListingAdmission_ChargesTheCeilingTheWholeWeight(t *testing.T) {
	for _, percent := range []string{"10", "2"} {
		t.Run(percent+"%", func(t *testing.T) {
			t.Setenv(EnvConflictAdmissionMaxMB, "115")
			t.Setenv(EnvConflictOrgSharePercent, percent)
			srv := newAdmissionTestServer(t)
			g := srv.conflictAdmission
			weight, err := runview.MergeConflictsWeight(1)
			if err != nil {
				t.Fatal(err)
			}
			if weight <= g.share {
				t.Fatalf("fixture: a %d-byte listing fits a %d-byte share", weight, g.share)
			}
			var held []*conflictAdmission
			for i := range 40 {
				req := httptest.NewRequest(http.MethodGet, "/api/runs/run-1/merge/conflicts", nil)
				req = req.WithContext(auth.WithIdentity(req.Context(), auth.Identity{TeamID: fmt.Sprintf("t%d", i), OrgID: fmt.Sprintf("o%d", i)}))
				a, ok := srv.admitConflictListing(httptest.NewRecorder(), req, false)
				if ok {
					held = append(held, a)
				}
			}
			defer func() {
				for _, a := range held {
					a.release()
				}
				if !gateFree(g) {
					t.Fatal("the gate is not whole after every release")
				}
			}()
			var charged int64
			for _, a := range held {
				charged += a.held
			}
			if want := g.capacity / weight; int64(len(held)) != want || charged > g.capacity {
				t.Fatalf("share %s%%: %d listings of %d bytes admitted (%d bytes charged) on a %d-byte ceiling, want %d", percent, len(held), weight, charged, g.capacity, want)
			}
		})
	}
}

// A listing whose client stops reading ends with its connection reset:
// the kernel drops the response's unsent tail, which a plain close would
// leave queued — in socket memory outside the gate and the Go memory limit
// — for as long as the client keeps the connection open. Two shapes: a 3
// MiB listing whose write misses its deadline, and a 200 KiB one the kernel
// takes whole, whose send queue then stops draining. Served by the
// server's own http.Server (its ConnContext), over real TCP.
func TestConflictListing_AStalledClientIsReset(t *testing.T) {
	line := strings.Repeat("abcdefghijklmnopqrstuvwxyz012345", 32)[:1023] + "\n"
	for _, c := range []struct {
		name string
		size int
	}{{"write past its deadline", 3 << 20}, {"queue that stops draining", 200 << 10}} {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv(EnvConflictWriteTimeout, "1s")
			t.Setenv(EnvConflictAdmissionMaxMB, "512")
			workDir := t.TempDir()
			srv := New(Config{
				WorkDir:                 workDir,
				StoreDir:                workDir + "/.iterion",
				SkipProjectRegistration: true,
				DisableAuth:             true,
			}, iterlog.New(iterlog.LevelError, os.Stderr))
			seedConflictedRun(t, srv.cfg.StoreDir, conflictedRunRepo(t, []string{"a.txt"}, []byte(strings.Repeat(line, c.size/len(line)))), "run-p", "")
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			go func() { _ = srv.server.Serve(ln) }()
			t.Cleanup(func() { _ = srv.server.Close() })
			addr := ln.Addr().String()
			var conns []net.Conn
			for i := range 3 {
				conn, code := stalledConflictsGETAs(t, addr, "run-p", fmt.Sprintf("t%d", i), fmt.Sprintf("o%d", i), 10*time.Second)
				if code != http.StatusOK {
					t.Fatalf("stalled listing %d = %d, want its 200 head", i, code)
				}
				conns = append(conns, conn)
			}
			free := time.Now().Add(20 * time.Second)
			for !gateFree(srv.conflictAdmission) {
				if time.Now().After(free) {
					t.Fatal("the stalled listings still hold the gate past their write deadline")
				}
				time.Sleep(50 * time.Millisecond)
			}
			// Past net/http's close of a failed connection (it waits half
			// a second after shutting its write side down).
			time.Sleep(2 * time.Second)
			for i, conn := range conns {
				_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
				n, err := io.Copy(io.Discard, conn)
				if !errors.Is(err, syscall.ECONNRESET) {
					t.Errorf("listing %d: drained %d more bytes then %v, want the connection reset", i, n, err)
				}
				if n > 64<<10 {
					t.Errorf("listing %d: %d bytes still reached the client after the server gave its write up — the tail stayed queued", i, n)
				}
			}
		})
	}
}

// A refused request is answered without the failure logger: under a flood of
// refusals, each gate logs one throttled line, never one error per request.
func TestAdmissionRefusals_LogOneThrottledLine(t *testing.T) {
	t.Setenv(EnvConflictAdmissionMaxMB, "1")
	t.Setenv(EnvReadAdmissionMaxBytes, "8")
	t.Setenv(EnvReadAdmissionWait, "0")
	var logged bytes.Buffer
	workDir := t.TempDir()
	srv := New(Config{
		WorkDir:                 workDir,
		StoreDir:                workDir + "/.iterion",
		SkipProjectRegistration: true,
	}, iterlog.New(iterlog.LevelDebug, &logged))
	g := srv.conflictAdmission
	if !g.sem.TryAcquire(g.capacity) || !srv.readAdmission.sem.TryAcquire(srv.readAdmission.capacity) {
		t.Fatal("hold both gates")
	}
	logged.Reset()
	for range 20 {
		if rec := serveConflictRoute(t, srv, http.MethodGet, "/api/runs/run-1/merge/conflicts", ""); rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("a listing past the ceiling = %d, want 503", rec.Code)
		}
		if rec := serveConflictRoute(t, srv, http.MethodPost, "/api/parse", `{"source":"agent a:\n  model: \"x/y\"\n"}`); rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("a reading past the ceiling = %d, want 503", rec.Code)
		}
	}
	out := logged.String()
	if n := strings.Count(out, "request failed"); n != 0 {
		t.Fatalf("40 refusals logged %d request failures:\n%s", n, out)
	}
	if a, b := strings.Count(out, "refusing merge conflict listings"), strings.Count(out, "refusing DSL readings"); a != 1 || b != 1 {
		t.Fatalf("the gates logged %d and %d refusal lines, want one each:\n%s", a, b, out)
	}
}

// A client reading a listing slower than the write deadline allows for the
// whole body, but faster than a MiB per deadline, receives it whole: the
// deadline bounds each slice and each MiB of the drained send queue, not the
// response — and the connection reset kept for a stalled client never cuts
// it.
func TestConflictListing_ASlowClientReadsItWhole(t *testing.T) {
	t.Setenv(EnvConflictWriteTimeout, "1s")
	t.Setenv(runtime.EnvConflictMaxFileMB, "8")
	t.Setenv(runtime.EnvConflictMaxTotalMB, "16")
	workDir := t.TempDir()
	srv := New(Config{
		WorkDir:                 workDir,
		StoreDir:                workDir + "/.iterion",
		SkipProjectRegistration: true,
		DisableAuth:             true,
	}, iterlog.New(iterlog.LevelError, os.Stderr))
	seedConflictedRun(t, srv.cfg.StoreDir, conflictedRunRepo(t, []string{"a.txt"}, bytes.Repeat([]byte("abcdefghijklmno\n"), 6<<20/16)), "run-slow", "")
	// The server's own http.Server: its connections reset on a stalled
	// write and wait for their send queue to drain, which a slow reader
	// must pass.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.server.Serve(ln) }()
	t.Cleanup(func() { _ = srv.server.Close() })
	addr := ln.Addr().String()
	d := net.Dialer{Control: func(network, address string, c syscall.RawConn) error {
		var serr error
		if err := c.Control(func(fd uintptr) {
			serr = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_RCVBUF, 64<<10)
		}); err != nil {
			return err
		}
		return serr
	}}
	conn, err := d.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	fmt.Fprintf(conn, "GET /api/runs/run-slow/merge/conflicts HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n\r\n", addr)
	start := time.Now()
	var got bytes.Buffer
	buf := make([]byte, 64<<10)
	for {
		_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
		n, err := conn.Read(buf)
		got.Write(buf[:n])
		if err != nil {
			break
		}
		time.Sleep(40 * time.Millisecond) // about 1.6 MiB/s
	}
	resp, err := http.ReadResponse(bufio.NewReader(&got), nil)
	if err != nil {
		t.Fatalf("read the response: %v (%d bytes)", err, got.Len())
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil || int64(len(body)) != resp.ContentLength || !json.Valid(body) {
		t.Fatalf("after %s the client holds %d of %d bytes (%v): the write was cut", time.Since(start).Round(time.Millisecond), len(body), resp.ContentLength, err)
	}
	t.Logf("%d bytes read whole in %s", len(body), time.Since(start).Round(time.Millisecond))
}

// A run whose recorded pending message is over the bound a merge records is
// refused 409 with its code by the listing and the hand resolution — the
// resolution before it stages anything.
func TestConflictRoutes_RefuseAnOverBoundPendingMerge409(t *testing.T) {
	workDir := t.TempDir()
	srv := New(Config{
		WorkDir:                 workDir,
		StoreDir:                workDir + "/.iterion",
		SkipProjectRegistration: true,
		DisableAuth:             true,
	}, iterlog.New(iterlog.LevelError, os.Stderr))
	repo := conflictedRunRepo(t, []string{"a.txt"}, []byte("plain\n"))
	seedConflictedRun(t, srv.cfg.StoreDir, repo, "run-p", strings.Repeat("m", runtime.MaxSquashMessageBytes+1))
	before := gittest.Run(t, repo, "ls-files", "-u")
	for _, rq := range []struct{ method, path, body string }{
		{http.MethodGet, "/api/runs/run-p/merge/conflicts", ""},
		{http.MethodPost, "/api/runs/run-p/merge/conflicts/resolve", `{"path":"a.txt","content":"x\n"}`},
	} {
		rec := serveConflictRoute(t, srv, rq.method, rq.path, rq.body)
		if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), conflictPendingCode) {
			t.Errorf("%s %s with an over-bound pending message = %d %q, want 409 %s", rq.method, rq.path, rec.Code, rec.Body.String(), conflictPendingCode)
		}
	}
	if after := gittest.Run(t, repo, "ls-files", "-u"); after != before {
		t.Fatalf("the refused resolution staged a.txt:\n%s", after)
	}
}
