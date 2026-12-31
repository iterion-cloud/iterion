package gittest

import (
	"encoding/base64"
	"encoding/pem"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sync"
	"testing"
)

// Forge is a smart-HTTP forge for tests that drive real git over HTTP: `git
// http-backend` behind net/http/cgi, serving one bare repository at
// /repo.git (fetch and push), requiring `Authorization: Basic
// base64("oauth2:"+token)` for one of the tokens it currently accepts, and
// logging every request it receives. Nothing leaves loopback.
type Forge struct {
	t    testing.TB
	bare string
	srv  *httptest.Server

	caFile string

	mu      sync.Mutex
	tokens  map[string]bool
	refused map[string]bool
	log     []string
}

// NewForge starts a forge whose repository is empty, accepting token. It is
// closed when the test ends.
func NewForge(t testing.TB, token string) *Forge {
	t.Helper()
	return newForge(t, token, false)
}

// NewTLSForge is NewForge served over https, the only http transport the
// runner clones over. Its certificate is written to CAFile, which the test
// points git at (GIT_SSL_CAINFO).
func NewTLSForge(t testing.TB, token string) *Forge {
	t.Helper()
	return newForge(t, token, true)
}

func newForge(t testing.TB, token string, tls bool) *Forge {
	t.Helper()
	root := t.TempDir()
	f := &Forge{t: t, bare: filepath.Join(root, "repo.git"), tokens: map[string]bool{token: true}, refused: map[string]bool{}}
	Run(t, root, "init", "--bare", "--quiet", f.bare)
	Run(t, f.bare, "config", "http.receivepack", "true")
	execPath := Run(t, "", "--exec-path")
	backendPath := filepath.Join(execPath, "git-http-backend")
	if _, err := os.Stat(backendPath); err != nil {
		t.Fatalf("git-http-backend is not installed under git's exec path %s: %v", execPath, err)
	}
	backend := &cgi.Handler{
		Path: backendPath,
		Env: []string{
			"GIT_PROJECT_ROOT=" + root,
			"GIT_HTTP_EXPORT_ALL=1",
			"GIT_CONFIG_NOSYSTEM=1",
			"GIT_CONFIG_GLOBAL=" + os.DevNull,
			"HOME=" + root,
			"PATH=" + os.Getenv("PATH"),
		},
	}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.log = append(f.log, r.Method+" "+r.URL.RequestURI())
		ok := false
		for tok := range f.tokens {
			if r.Header.Get("Authorization") == "Basic "+base64.StdEncoding.EncodeToString([]byte("oauth2:"+tok)) {
				ok = true
			}
		}
		service := r.URL.Query().Get("service")
		if service == "" {
			service = path.Base(r.URL.Path)
		}
		refused := f.refused[service]
		f.mu.Unlock()
		if !ok {
			w.Header().Set("WWW-Authenticate", `Basic realm="forge"`)
			http.Error(w, "bad credentials", http.StatusUnauthorized)
			return
		}
		if refused {
			http.Error(w, "service refused by the test", http.StatusForbidden)
			return
		}
		backend.ServeHTTP(w, r)
	})
	if !tls {
		f.srv = httptest.NewServer(handler)
		t.Cleanup(f.srv.Close)
		return f
	}
	f.srv = httptest.NewTLSServer(handler)
	t.Cleanup(f.srv.Close)
	f.caFile = filepath.Join(root, "ca.pem")
	if err := os.WriteFile(f.caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: f.srv.Certificate().Raw}), 0o600); err != nil {
		t.Fatalf("write the forge's CA file: %v", err)
	}
	return f
}

// CAFile is the PEM file holding a TLS forge's certificate, "" for a plain
// http forge.
func (f *Forge) CAFile() string { return f.caFile }

// Refuse makes the forge answer 403 to every authenticated request for
// service ("git-upload-pack": clone, fetch, ls-remote; "git-receive-pack":
// push) while on is true.
func (f *Forge) Refuse(service string, on bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.refused[service] = on
}

// URL is the repository's clone URL.
func (f *Forge) URL() string { return f.srv.URL + "/repo.git" }

// Bare is the forge's bare repository on disk.
func (f *Forge) Bare() string { return f.bare }

// Accept replaces the set of tokens the forge accepts.
func (f *Forge) Accept(tokens ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tokens = map[string]bool{}
	for _, tok := range tokens {
		f.tokens[tok] = true
	}
}

// Requests returns every request the forge received, "METHOD /path?query".
func (f *Forge) Requests() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.log)
}

// Ref returns the forge's value of ref, "" when it does not exist.
func (f *Forge) Ref(ref string) string {
	out, err := Try(f.bare, "rev-parse", "--verify", "--quiet", ref)
	if err != nil {
		return ""
	}
	return out
}

// Seed pushes one commit on main to the forge directly (not over HTTP) and
// returns it.
func (f *Forge) Seed() string {
	f.t.Helper()
	work := f.t.TempDir()
	Run(f.t, work, "init", "--quiet")
	if err := os.WriteFile(filepath.Join(work, "README"), []byte("seed\n"), 0o600); err != nil {
		f.t.Fatal(err)
	}
	Run(f.t, work, "add", "README")
	Run(f.t, work, "commit", "--quiet", "-m", "seed")
	Run(f.t, work, "push", "--quiet", f.bare, "main")
	return Run(f.t, work, "rev-parse", "HEAD")
}
