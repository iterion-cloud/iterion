package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/botsource"
	"github.com/iterion-cloud/iterion/pkg/dispatcher/native"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/marketplace"
	"github.com/iterion-cloud/iterion/pkg/modelprefs"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/trigger"
)

// newLocalStudioServer boots the server the local studio builds
// (pkg/cli/studio.go, which the desktop build runs): DisableAuth and no
// auth service — so no identity directory — with the stores the studio
// wires, minus its dispatcher and connector plane. One run is seeded,
// stamped with the synthetic "dev" tenant every dev-mode launch carries
// (requireAuth's store.WithIdentity). The handler is wrapped so a panic
// in any handler is recorded before the connection is dropped.
func newLocalStudioServer(t *testing.T) (*Server, *httptest.Server, *panicRecorder) {
	t.Helper()
	work := t.TempDir()
	tracker, err := native.NewStore(filepath.Join(t.TempDir(), "native-tracker"))
	if err != nil {
		t.Fatalf("native tracker store: %v", err)
	}
	market, err := marketplace.NewJSONStore(t.TempDir())
	if err != nil {
		t.Fatalf("marketplace store: %v", err)
	}
	localSecrets, err := secrets.NewLocalLayeredStore(t.TempDir(), t.TempDir())
	if err != nil {
		t.Fatalf("local secrets store: %v", err)
	}
	sealer, err := secrets.NewAESGCMSealer(bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatalf("sealer: %v", err)
	}
	cfg := Config{
		DisableAuth:             true,
		SkipProjectRegistration: true,
		WorkDir:                 work,
		NativeTrackerStore:      tracker,
		TriggerStore:            trigger.NewMemorySubscriptionStore(),
		ModelPrefs:              modelprefs.NewFileStore(t.TempDir()),
		Marketplace:             market,
		BotSources:              botsource.NewMemoryStore(),
		GenericSecrets:          localSecrets,
		Sealer:                  sealer,
	}
	s := New(cfg, iterlog.New(iterlog.LevelError, nil))
	if s.authStore() != nil {
		t.Fatalf("local studio server has an identity store; the scenario needs none")
	}
	st, err := store.New(store.ResolveStoreDir(work, ""))
	if err != nil {
		t.Fatalf("seed store: %v", err)
	}
	at := time.Now().UTC().Add(-time.Minute)
	if err := st.SaveRun(context.Background(), &store.Run{
		ID:           "run-dev",
		Name:         "run dev",
		WorkflowName: "wf-dev",
		Status:       store.RunStatus("finished"),
		TenantID:     "dev",
		CreatedAt:    at,
		UpdatedAt:    at,
	}); err != nil {
		t.Fatalf("seed run: %v", err)
	}
	rec := &panicRecorder{next: s.handler}
	hs := httptest.NewServer(rec)
	t.Cleanup(hs.Close)
	return s, hs, rec
}

// panicRecorder records every panic a handler raises, then aborts the
// response the way net/http does for a panicking handler.
type panicRecorder struct {
	next   http.Handler
	mu     sync.Mutex
	panics []string
}

func (p *panicRecorder) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	defer func() {
		if v := recover(); v != nil {
			if v == http.ErrAbortHandler {
				panic(v)
			}
			p.mu.Lock()
			p.panics = append(p.panics, fmt.Sprintf("%s %s: %v", r.Method, r.URL.RequestURI(), v))
			p.mu.Unlock()
			panic(http.ErrAbortHandler)
		}
	}()
	p.next.ServeHTTP(w, r)
}

func (p *panicRecorder) recorded() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.panics...)
}

func devModeGet(t *testing.T, hs *httptest.Server, path string) (int, []byte) {
	t.Helper()
	resp, err := http.Get(hs.URL + path)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return resp.StatusCode, body
}

// TestAdminRuns_DevModeListsRunsWithoutADirectory pins the platform runs
// view on a server without an identity directory: the page lists every
// run with its team id and names nothing, since no directory holds the
// synthetic dev tenant.
func TestAdminRuns_DevModeListsRunsWithoutADirectory(t *testing.T) {
	t.Parallel()
	_, hs, _ := newLocalStudioServer(t)
	for _, query := range []string{"", "?team_id=dev"} {
		code, body := devModeGet(t, hs, "/api/admin/runs"+query)
		if code != http.StatusOK {
			t.Fatalf("GET /api/admin/runs%s = %d, want 200 (body %s)", query, code, body)
		}
		var page adminRunsResponse
		if err := json.Unmarshal(body, &page); err != nil {
			t.Fatalf("decode %s: %v (body %s)", query, err, body)
		}
		if len(page.Runs) != 1 {
			t.Fatalf("GET /api/admin/runs%s rows = %+v, want run-dev alone", query, page.Runs)
		}
		row := page.Runs[0]
		if row.ID != "run-dev" || row.TeamID != "dev" || row.TeamName != "" || row.OrgID != "" || row.OrgName != "" {
			t.Fatalf("GET /api/admin/runs%s row = %+v, want run-dev under team dev with no names", query, row)
		}
	}
}

// TestAdminRuns_DevModeOrgFilterIsRefused pins the org filter on the same
// server: resolving an org's teams needs the directory, so the answer is
// a server-side refusal (its cause, "identity store unavailable", logged
// under the request id) — never a 404 claiming the org does not exist,
// nor the unfiltered page.
func TestAdminRuns_DevModeOrgFilterIsRefused(t *testing.T) {
	t.Parallel()
	_, hs, _ := newLocalStudioServer(t)
	code, body := devModeGet(t, hs, "/api/admin/runs?org_id=org-alpha")
	var refusal struct {
		Error     string `json:"error"`
		RequestID string `json:"request_id"`
	}
	if err := json.Unmarshal(body, &refusal); err != nil {
		t.Fatalf("decode refusal: %v (body %s)", err, body)
	}
	if code != http.StatusInternalServerError || refusal.Error != "internal server error" || refusal.RequestID == "" {
		t.Fatalf("GET /api/admin/runs?org_id=org-alpha = %d %s, want the 500 refusal with its request id", code, body)
	}
}

// devModeProbeWildcard matches one path wildcard of a mux pattern.
var devModeProbeWildcard = regexp.MustCompile(`\{([A-Za-z_]+)(\.\.\.)?\}`)

// devModeProbeFloor is the number of GET routes that must answer for the
// sweep to judge anything: 96 mounted on 2026-12-23.
const devModeProbeFloor = 80

// TestDevModeGETRoutesAnswerWithoutPanicking sweeps every GET /api route
// the local studio server lists (s.mux.Routes()) and requires each to
// answer, body included, without a handler panic: a handler that
// dereferences the absent identity directory, or any other unwired
// dependency, panics. Wildcards naming an id take the seeded run's id,
// every other one a placeholder, so a route that refuses the placeholder
// is judged up to that refusal. Out of its reach: other methods, query
// parameters, routes registered on the raw ServeMux, and a panic that
// needs seeded data beyond the one run.
func TestDevModeGETRoutesAnswerWithoutPanicking(t *testing.T) {
	t.Parallel()
	s, hs, rec := newLocalStudioServer(t)
	client := &http.Client{Timeout: 30 * time.Second}
	answered := 0
	for _, r := range s.mux.Routes() {
		if !strings.HasPrefix(r.Pattern, "/api/") || (r.Method != http.MethodGet && r.Method != "") {
			continue
		}
		path := devModeProbeWildcard.ReplaceAllStringFunc(r.Pattern, func(m string) string {
			if strings.Contains(strings.ToLower(m), "id") {
				return "run-dev"
			}
			return "x"
		})
		resp, err := client.Get(hs.URL + path)
		if err != nil {
			t.Errorf("GET %s (route %q): no answer: %v", path, r.Pattern, err)
			continue
		}
		_, readErr := io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		if readErr != nil {
			t.Errorf("GET %s (route %q): answer cut short: %v", path, r.Pattern, readErr)
			continue
		}
		answered++
	}
	for _, p := range rec.recorded() {
		t.Errorf("handler panicked: %s", p)
	}
	if answered < devModeProbeFloor {
		t.Fatalf("%d GET route(s) answered, want at least %d — the sweep judges too little", answered, devModeProbeFloor)
	}
}
