package gitgateway

import (
	"bytes"
	"compress/gzip"
	"errors"
	"math/rand/v2"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/iterion-cloud/iterion/internal/gittest"
)

// commitNoise commits n incompressible bytes as dir/name, so that the pack
// carrying it is at least that large, and returns the commit. Each seed gives
// other bytes: a blob the forge already holds is not sent again.
func commitNoise(t *testing.T, dir, name string, n int, seed uint64) string {
	t.Helper()
	noise := make([]byte, n)
	rng := rand.New(rand.NewPCG(5, seed))
	for i := range noise {
		noise[i] = byte(rng.Uint32())
	}
	return commit(t, dir, name, string(noise))
}

// pushSizes records the Content-Length of every receive-pack POST the gateway
// is sent, -1 for a chunked body. Call it before the first request.
func (h *harness) pushSizes() func() []int64 {
	var mu sync.Mutex
	var sizes []int64
	served := h.srv.Config.Handler
	h.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/git-receive-pack") {
			mu.Lock()
			sizes = append(sizes, r.ContentLength)
			mu.Unlock()
		}
		served.ServeHTTP(w, r)
	})
	return func() []int64 {
		mu.Lock()
		defer mu.Unlock()
		out := sizes
		sizes = nil
		return out
	}
}

// A push over http.postBuffer reaches the gateway as two requests: git's
// authentication probe, then the push as a chunked body.
func TestAPushLargerThanGitsPostBufferGoesThrough(t *testing.T) {
	h := newHarness(t, Allowance{Mode: ModeBranches}, "main", nil)
	sizes := h.pushSizes()
	h.forge.seed()
	dir := h.clone()
	gittest.Run(t, dir, "checkout", "--quiet", "-b", "feature")
	for i, step := range []string{"creation", "fast-forward"} {
		h.forge.resetLog()
		pushed := commitNoise(t, dir, step+".bin", 2<<20, uint64(i))
		if out, err := pushTry(dir, "origin", "feature"); err != nil {
			t.Fatalf("%s: a push over http.postBuffer failed: %v\n%s", step, err, out)
		}
		if got := h.forge.ref("refs/heads/feature"); got != pushed {
			t.Fatalf("%s: forge feature = %q, want %s", step, got, pushed)
		}
		if n := h.forge.receivePackPOSTs(); n != 1 {
			t.Fatalf("%s: the forge received %d receive-pack POSTs, want the push alone", step, n)
		}
		if got, want := sizes(), []int64{int64(len(pktFlush)), -1}; !slices.Equal(got, want) {
			t.Fatalf("%s: git sent receive-pack bodies of %v bytes, want the probe then a chunked push %v", step, got, want)
		}
	}
	var pushed int
	for _, e := range h.recorded() {
		if e.Kind != EventPushed || e.Ref != "refs/heads/feature" {
			t.Fatalf("unexpected event %+v", e)
		}
		pushed++
	}
	if pushed != 2 {
		t.Fatalf("recorded %d %s events, want 2", pushed, EventPushed)
	}
}

// The probe opens nothing: a push the gateway refuses stays refused when it is
// large enough to be probed first.
func TestALargePushToTheDefaultBranchIsRefused(t *testing.T) {
	h := newHarness(t, Allowance{Mode: ModeBranches}, "main", nil)
	seeded := h.forge.seed()
	dir := h.clone()
	commitNoise(t, dir, "noise.bin", 2<<20, 0)
	h.forge.resetLog()
	out, err := pushTry(dir, "origin", "main")
	if err == nil {
		t.Fatalf("a large push to the default branch went through:\n%s", out)
	}
	if !strings.Contains(err.Error()+out, "default branch") {
		t.Fatalf("the refusal does not name the default branch: %v\n%s", err, out)
	}
	if got := h.forge.ref("refs/heads/main"); got != seeded {
		t.Fatalf("forge main = %q, want %s", got, seeded)
	}
	if n := h.forge.receivePackPOSTs(); n != 0 {
		t.Fatalf("the forge received %d receive-pack POSTs for a refused push", n)
	}
}

func TestOnlyALoneFlushIsAProbe(t *testing.T) {
	h := newHarness(t, Allowance{Mode: ModeBranches}, "main", nil)
	h.forge.seed()
	h.forge.resetLog()
	command := string(pkts(t, zero+" "+oidA+" refs/heads/feature\x00report-status\n", pktFlush))
	for _, tc := range []struct {
		name, body string
		status     int
	}{
		{"the probe", pktFlush, http.StatusOK},
		{"an empty body", "", http.StatusBadRequest},
		{"a truncated flush", "000", http.StatusBadRequest},
		{"a second flush", pktFlush + pktFlush, http.StatusBadRequest},
		{"one byte after the flush", pktFlush + "P", http.StatusBadRequest},
		{"a command after the flush", pktFlush + command, http.StatusBadRequest},
		{"shallow lines and no command", string(pkts(t, "shallow "+oidB+"\n", pktFlush)), http.StatusBadRequest},
	} {
		status, resp := h.postRaw(t, []byte(tc.body), nil)
		if status != tc.status {
			t.Errorf("%s answered %d %q, want %d", tc.name, status, resp, tc.status)
		}
		if tc.status == http.StatusOK && resp != "" {
			t.Errorf("%s answered the body %q, want none", tc.name, resp)
		}
	}
	if reqs := h.forge.requests(); len(reqs) != 0 {
		t.Fatalf("the forge was asked %v for requests that name no command", reqs)
	}
	if ev := h.recorded(); len(ev) != 0 {
		t.Fatalf("recorded %+v for requests that name no command", ev)
	}
}

func TestAGzipEncodedProbeIsDecoded(t *testing.T) {
	h := newHarness(t, Allowance{Mode: ModeBranches}, "main", nil)
	for body, want := range map[string]int{pktFlush: http.StatusOK, pktFlush + "P": http.StatusBadRequest} {
		var gz bytes.Buffer
		zw := gzip.NewWriter(&gz)
		_, _ = zw.Write([]byte(body))
		_ = zw.Close()
		if status, resp := h.postRaw(t, gz.Bytes(), map[string]string{"Content-Encoding": "gzip"}); status != want {
			t.Errorf("a gzip-encoded %q answered %d %q, want %d", body, status, resp, want)
		}
	}
}

// Looking for the end of the body after the flush may pass the push bound:
// that is an oversize push, refused and recorded as one.
func TestABodyPassingTheBoundRightAfterTheFlushIsOversize(t *testing.T) {
	h := newHarness(t, Allowance{Mode: ModeBranches}, "main", func(c *Config) { c.MaxPack = int64(len(pktFlush)) })
	if status, resp := h.postRaw(t, []byte(pktFlush), nil); status != http.StatusOK {
		t.Errorf("a probe of exactly the bound answered %d %q, want 200", status, resp)
	}
	if status, resp := h.postRaw(t, []byte(pktFlush+"P"), nil); status != http.StatusRequestEntityTooLarge {
		t.Errorf("a body one byte over the bound answered %d %q, want 413", status, resp)
	}
	if ev := h.recorded(); len(ev) != 1 || ev[0].Kind != EventRefused {
		t.Errorf("recorded %+v, want the one oversize refusal", ev)
	}
}

func TestAProbeWithoutAUsableForgeTokenAnswers503(t *testing.T) {
	h := newHarness(t, Allowance{Mode: ModeBranches}, "main", nil)
	h.setToken("")
	if status, resp := h.postRaw(t, []byte(pktFlush), nil); status != http.StatusServiceUnavailable {
		t.Errorf("a probe from a run without a forge token answered %d %q, want 503", status, resp)
	}
	if reqs := h.forge.requests(); len(reqs) != 0 {
		t.Errorf("the forge was asked %v for a probe", reqs)
	}
}

func TestAProbeIsAnsweredOnlyToAPushingRunHoldingTheBearer(t *testing.T) {
	h := newHarness(t, Allowance{Mode: ModeBranches}, "main", nil)
	if status, resp := h.postRaw(t, []byte(pktFlush), map[string]string{"Authorization": "Bearer other"}); status != http.StatusUnauthorized {
		t.Errorf("a probe with another bearer answered %d %q, want 401", status, resp)
	}
	none := newHarness(t, Allowance{Mode: ModeNone}, "main", nil)
	if status, resp := none.postRaw(t, []byte(pktFlush), nil); status != http.StatusForbidden {
		t.Errorf("a probe from a run that may not push answered %d %q, want 403", status, resp)
	}
}

// failingReader fails with something other than the end of the body.
type failingReader struct{}

func (failingReader) Read([]byte) (int, error) { return 0, errors.New("connection reset") }

func TestABodyThatFailsAfterTheFlushIsNoProbe(t *testing.T) {
	if isProbe(errNoCommand, failingReader{}) {
		t.Fatal("a body cut by a read failure was taken for git's probe")
	}
	if isProbe(errPushCert, strings.NewReader("")) {
		t.Fatal("another refusal was taken for git's probe")
	}
}
