package gitgateway

import (
	"bytes"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/iterion-cloud/iterion/internal/gittest"
)

// fakeForge is a smart-HTTP forge for the gateway's tests: `git
// http-backend` behind net/http/cgi, serving one bare repository at
// /repo.git, requiring `Basic oauth2:<token>` for one of the tokens it
// currently accepts, and logging every request it receives.
type fakeForge struct {
	t    *testing.T
	bare string
	srv  *httptest.Server

	mu     sync.Mutex
	tokens map[string]bool
	log    []string
	// onReceiveAdvert runs once the forge has served a receive-pack
	// advertisement: the window between what a client saw and its push.
	onReceiveAdvert func()
	// skipCAS rewrites every pushed command's old value to the forge's
	// current one, so the forge's own compare-and-swap never refuses and a
	// test sees only the gateway's checks.
	skipCAS bool
}

// httpBackend locates git-http-backend under git's exec path.
func httpBackend(t *testing.T) string {
	t.Helper()
	execPath := gittest.Run(t, "", "--exec-path")
	backend := filepath.Join(execPath, "git-http-backend")
	if _, err := os.Stat(backend); err != nil {
		t.Fatalf("git-http-backend is not installed under git's exec path %s: %v", execPath, err)
	}
	return backend
}

// newFakeForge starts a forge whose repository is empty, accepting token.
func newFakeForge(t *testing.T, token string) *fakeForge {
	t.Helper()
	root := t.TempDir()
	f := &fakeForge{t: t, bare: filepath.Join(root, "repo.git"), tokens: map[string]bool{token: true}}
	gittest.Run(t, root, "init", "--bare", "--quiet", f.bare)
	gittest.Run(t, f.bare, "config", "http.receivepack", "true")
	gittest.Run(t, f.bare, "config", "receive.advertisePushOptions", "true")
	backend := &cgi.Handler{
		Path: httpBackend(t),
		Env: []string{
			"GIT_PROJECT_ROOT=" + root,
			"GIT_HTTP_EXPORT_ALL=1",
			"GIT_CONFIG_NOSYSTEM=1",
			"GIT_CONFIG_GLOBAL=" + os.DevNull,
			"HOME=" + root,
			"PATH=" + os.Getenv("PATH"),
		},
	}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.log = append(f.log, r.Method+" "+r.URL.RequestURI())
		ok := false
		for tok := range f.tokens {
			if r.Header.Get("Authorization") == "Basic "+base64.StdEncoding.EncodeToString([]byte("oauth2:"+tok)) {
				ok = true
			}
		}
		onAdvert, skipCAS := f.onReceiveAdvert, f.skipCAS
		f.mu.Unlock()
		if !ok {
			w.Header().Set("WWW-Authenticate", `Basic realm="forge"`)
			http.Error(w, "bad credentials", http.StatusUnauthorized)
			return
		}
		if skipCAS && r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/git-receive-pack") {
			f.dropCAS(r)
		}
		backend.ServeHTTP(w, r)
		if onAdvert != nil && r.URL.Query().Get("service") == "git-receive-pack" {
			onAdvert()
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

// dropCAS rewrites the old value of every command of the push r carries to
// the forge's current value of its ref.
func (f *fakeForge) dropCAS(r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		f.t.Errorf("read the pushed body: %v", err)
		return
	}
	in := bytes.NewReader(body)
	var out bytes.Buffer
	for first := true; ; first = false {
		payload, flush, err := readPkt(in)
		if err != nil {
			f.t.Errorf("read the pushed commands: %v", err)
			return
		}
		if flush {
			out.WriteString(pktFlush)
			break
		}
		line := string(payload)
		cmd, caps, _ := strings.Cut(strings.TrimSuffix(line, "\n"), "\x00")
		parts := strings.SplitN(cmd, " ", 3)
		current := f.ref(parts[2])
		if current == "" {
			current = strings.Repeat("0", len(parts[0]))
		}
		line = current + " " + parts[1] + " " + parts[2]
		if first {
			line += "\x00" + caps
		}
		pkt, err := encodePkt([]byte(line + "\n"))
		if err != nil {
			f.t.Errorf("re-encode a pushed command: %v", err)
			return
		}
		out.Write(pkt)
	}
	rest, _ := io.ReadAll(in)
	out.Write(rest)
	r.Body = io.NopCloser(&out)
	r.ContentLength = int64(out.Len())
}

func (f *fakeForge) url() string { return f.srv.URL + "/repo.git" }

// accept replaces the set of tokens the forge accepts.
func (f *fakeForge) accept(tokens ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tokens = map[string]bool{}
	for _, tok := range tokens {
		f.tokens[tok] = true
	}
}

func (f *fakeForge) requests() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.log)
}

func (f *fakeForge) resetLog() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.log = nil
}

// receivePackPOSTs counts the pushes that reached the forge.
func (f *fakeForge) receivePackPOSTs() int {
	n := 0
	for _, l := range f.requests() {
		if strings.HasPrefix(l, "POST ") && strings.Contains(l, "git-receive-pack") {
			n++
		}
	}
	return n
}

// ref returns the forge's value of ref, "" when it does not exist.
func (f *fakeForge) ref(ref string) string {
	out, err := gittest.Try(f.bare, "rev-parse", "--verify", "--quiet", ref)
	if err != nil {
		return ""
	}
	return out
}

// seed pushes a fresh history to the forge directly (not through a
// gateway): one commit on main, and each extra branch at the same commit.
// It returns the commit.
func (f *fakeForge) seed(branches ...string) string {
	f.t.Helper()
	work := f.t.TempDir()
	gittest.Run(f.t, work, "init", "--quiet")
	writeFile(f.t, filepath.Join(work, "README"), "seed\n")
	gittest.Run(f.t, work, "add", "README")
	gittest.Run(f.t, work, "commit", "--quiet", "-m", "seed")
	gittest.Run(f.t, work, "push", "--quiet", f.bare, "main")
	for _, b := range branches {
		gittest.Run(f.t, work, "push", "--quiet", f.bare, "main:refs/heads/"+b)
	}
	return gittest.Run(f.t, work, "rev-parse", "HEAD")
}

// pushOrphan pushes a commit unrelated to any other history to branch, directly.
func (f *fakeForge) pushOrphan(branch string) string {
	f.t.Helper()
	work := f.t.TempDir()
	gittest.Run(f.t, work, "init", "--quiet")
	writeFile(f.t, filepath.Join(work, "orphan"), branch+"\n")
	gittest.Run(f.t, work, "add", "orphan")
	gittest.Run(f.t, work, "commit", "--quiet", "-m", "orphan")
	gittest.Run(f.t, work, "push", "--quiet", f.bare, "HEAD:refs/heads/"+branch)
	return gittest.Run(f.t, work, "rev-parse", "HEAD")
}

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// harness is a gateway in front of a fake forge, served on loopback.
type harness struct {
	t      *testing.T
	forge  *fakeForge
	gw     *Gateway
	srv    *httptest.Server
	token  atomic.Pointer[string]
	mu     sync.Mutex
	events []Event
}

const forgeToken = "forge-token-one"

func newHarness(t *testing.T, allowance Allowance, defaultBranch string, tweak func(*Config)) *harness {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	h := &harness{t: t, forge: newFakeForge(t, forgeToken)}
	tok := forgeToken
	h.token.Store(&tok)
	cfg := Config{
		RepoURL:       h.forge.url(),
		DefaultBranch: defaultBranch,
		Allowance:     allowance,
		Token:         func() (string, error) { return *h.token.Load(), nil },
		Transport:     &http.Transport{},
		ScratchDir:    t.TempDir(),
		Events: func(e Event) {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.events = append(h.events, e)
		},
	}
	if tweak != nil {
		tweak(&cfg)
	}
	gw, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	h.gw = gw
	h.srv = httptest.NewServer(gw)
	t.Cleanup(h.srv.Close)
	return h
}

func (h *harness) setToken(tok string) { h.token.Store(&tok) }

func (h *harness) gatewayURL() string { return h.srv.URL + RepoPath }

func (h *harness) recorded() []Event {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.events)
}

// clone clones the bound repository through the gateway, with the gateway
// bearer stored in the clone's config the way the sandbox carries it.
func (h *harness) clone() string {
	h.t.Helper()
	dir := filepath.Join(h.t.TempDir(), "clone")
	gittest.Run(h.t, "", "clone", "--quiet", "-c", "http.extraHeader=Authorization: Bearer "+h.gw.Bearer(), h.gatewayURL(), dir)
	return dir
}

// commit writes name with body in dir and commits it, returning the commit.
func commit(t *testing.T, dir, name, body string) string {
	t.Helper()
	writeFile(t, filepath.Join(dir, name), body)
	gittest.Run(t, dir, "add", name)
	gittest.Run(t, dir, "commit", "--quiet", "-m", "change "+name)
	return gittest.Run(t, dir, "rev-parse", "HEAD")
}
