package botinstall

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/internal/gittest"
	"github.com/iterion-cloud/iterion/pkg/secure/gitproxy"
	"github.com/iterion-cloud/iterion/pkg/secure/gitproxy/gitproxytest"
)

// linkedRemoteOrigin serves, over TLS, a repository holding a bot bundle at
// bot/ and a plugin tree at plug/, with a symbolic link at link (relative
// to the repository root), and returns its https URL. The private-host
// hatch is open (the origin is on loopback) and GIT_SSL_NO_VERIFY stands in
// for the publicly trusted certificate a real origin carries.
func linkedRemoteOrigin(t *testing.T, link string) string {
	t.Helper()
	for _, k := range []string{"http_proxy", "HTTP_PROXY", "https_proxy", "HTTPS_PROXY", "all_proxy", "ALL_PROXY", "no_proxy", "NO_PROXY"} {
		t.Setenv(k, "")
	}
	t.Setenv(gitproxy.UntrustedCloneAllowPrivateEnv, "1")
	t.Setenv("GIT_SSL_NO_VERIFY", "1")
	work := t.TempDir()
	gittest.Run(t, work, "init", "--quiet", "-b", "main")
	writeBundle(t, filepath.Join(work, "bot"), "linkbot", 0)
	if err := os.MkdirAll(filepath.Join(work, "plug", "skills"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "plug", "skills", "a.md"), []byte("skill\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if link != "" {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(work, link)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("../../outside", filepath.Join(work, link)); err != nil {
			t.Fatal(err)
		}
	}
	gittest.Run(t, work, "add", "-A")
	gittest.Run(t, work, "commit", "-qm", "init")
	root := t.TempDir()
	gittest.Run(t, work, "clone", "--quiet", "--bare", work, filepath.Join(root, "p.git"))
	srv, _ := gitproxytest.GitOrigin(t, root, "", true)
	_, port, err := net.SplitHostPort(srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	return "https://localhost:" + port + "/p.git"
}

// A remote-only fetch refuses a source whose packed tree records a
// symbolic link, for the raw tree and for a bot bundle, naming the link; a
// link outside the packed directory does not refuse it, and a source
// without links is fetched (the path works).
func TestFetch_RemoteOnlyRefusesALinkInThePackedTree(t *testing.T) {
	ctx := context.Background()
	fetchers := map[string]func(context.Context, Options) (string, func(), error){"raw": FetchRaw, "bundle": Fetch}
	cases := []struct {
		name, link, path string
		refused          bool
	}{
		{"raw tree, link in it", "plug/skills/b.md", "", true},
		{"bundle, link in it", "bot/skills/b.md", "bot", true},
		{"bundle, link beside it", "plug/skills/b.md", "bot", false},
		{"bundle, no link", "", "bot", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			src := linkedRemoteOrigin(t, c.link)
			fetch := fetchers["raw"]
			if c.path != "" {
				fetch = fetchers["bundle"]
			}
			dir, cleanup, err := fetch(ctx, Options{Source: src, Ref: "main", Path: c.path, RemoteOnly: true})
			if err == nil {
				defer cleanup()
			}
			if c.refused {
				if err == nil || !strings.Contains(err.Error(), "symbolic link") || !strings.Contains(err.Error(), c.link) {
					t.Fatalf("fetch = (%q, %v), want a refusal naming %s", dir, err, c.link)
				}
				return
			}
			if err != nil {
				t.Fatalf("fetch: %v", err)
			}
		})
	}
}
