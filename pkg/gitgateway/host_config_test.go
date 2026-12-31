package gitgateway

import (
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"

	gitlib "github.com/iterion-cloud/iterion/pkg/git"
)

// The gateway's git copies no host template into the mirror it creates: a
// template directory the runner's environment names (GIT_TEMPLATE_DIR)
// leaves nothing in the bare mirror; a plain `git init --bare` under the
// same environment copies it (the control).
func TestGatewayGit_CopiesNoHostTemplate(t *testing.T) {
	tmpl := t.TempDir()
	if err := os.MkdirAll(filepath.Join(tmpl, "info"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmpl, "info", "iterion-host-template"), []byte("host\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_TEMPLATE_DIR", tmpl)
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)

	control := filepath.Join(t.TempDir(), "control.git")
	if out, err := exec.Command("git", gitlib.NoAutoMaintenance("init", "--bare", "--quiet", control)...).CombinedOutput(); err != nil {
		t.Fatalf("control init: %v: %s", err, out)
	}
	if _, err := os.Stat(filepath.Join(control, "info", "iterion-host-template")); err != nil {
		t.Fatalf("control: a plain init did not copy the host template (%v): the probe proves nothing", err)
	}

	g := &Gateway{repoURL: "https://forge.example/o/r.git"}
	mirror := filepath.Join(t.TempDir(), "mirror.git")
	if err := g.ensureMirror(context.Background(), mirror, false); err != nil {
		t.Fatalf("ensureMirror: %v", err)
	}
	if _, err := os.Stat(filepath.Join(mirror, "info", "iterion-host-template")); err == nil {
		t.Fatal("the gateway's mirror carries the host's template")
	}
}

// The gateway's git takes nothing from the runner user's home: the
// credentials a .netrc there names, which a plain git presents to the host
// after its 401 (the control), never reach the host.
func TestGatewayGit_TakesNoCredentialFromTheHostHome(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		mu.Lock()
		seen = append(seen, req.Header.Get("Authorization"))
		mu.Unlock()
		w.Header().Set("WWW-Authenticate", `Basic realm="forge"`)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("NO_PROXY", "127.0.0.1,localhost")
	t.Setenv("no_proxy", "127.0.0.1,localhost")
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, ".netrc"), []byte("machine 127.0.0.1\nlogin hostuser\npassword hostpass\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_TERMINAL_PROMPT", "0")
	netrcAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("hostuser:hostpass"))
	presented := func() (bool, int) {
		mu.Lock()
		defer mu.Unlock()
		for _, a := range seen {
			if a == netrcAuth {
				return true, len(seen)
			}
		}
		return false, len(seen)
	}
	remote := srv.URL + "/o/r.git"

	_ = exec.Command("git", gitlib.NoAutoMaintenance("ls-remote", remote)...).Run()
	if ok, _ := presented(); !ok {
		t.Fatalf("control: a plain git did not present the home's .netrc credentials (saw %q): the probe proves nothing", seen)
	}
	mu.Lock()
	seen = nil
	mu.Unlock()

	g := &Gateway{repoURL: remote}
	if _, err := g.runGit(context.Background(), nil, nil, "", "ls-remote", remote); err != nil {
		t.Fatalf("runGit: %v", err)
	}
	ok, requests := presented()
	if requests == 0 {
		t.Fatal("the gateway's git reached no request to the host: the assertion below would be vacuous")
	}
	if ok {
		t.Fatal("the gateway's git presented the credentials of the runner user's .netrc")
	}
}
