package pluginsource

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/internal/envtrust"
	"github.com/iterion-cloud/iterion/pkg/secure/httpdial"
)

// fakeResolver answers the guard's lookup for the names it lists, with or
// without the root dot, and fails every other name as DNS would.
type fakeResolver map[string]string

func (r fakeResolver) LookupIPAddr(_ context.Context, host string) ([]net.IPAddr, error) {
	if ip, ok := r[strings.TrimSuffix(host, ".")]; ok {
		return []net.IPAddr{{IP: net.ParseIP(ip)}}, nil
	}
	return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
}

// strictGuard leaves the private-host hatch closed for the test, whatever the
// operator's environment says.
func strictGuard(t *testing.T) {
	t.Helper()
	t.Setenv(AllowPrivateHostsEnv, "")
}

// noProxy keeps git's HTTP connect on the address the fetch pins: a proxy in
// the test's environment would resolve the name itself.
func noProxy(t *testing.T) {
	t.Helper()
	for _, k := range []string{"http_proxy", "HTTP_PROXY", "https_proxy", "HTTPS_PROXY", "all_proxy", "ALL_PROXY"} {
		t.Setenv(k, "")
	}
}

// countingServer answers every request 404 and counts them.
func countingServer(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

// gitHTTPOrigin serves a one-commit plugin repository, tagged v1.0.0, over
// git's smart HTTP protocol (git http-backend behind net/http/cgi) on
// listenAddr. It returns the server, the path of the repository under its
// root, and the request count.
func gitHTTPOrigin(t *testing.T, listenAddr string) (*httptest.Server, string, *atomic.Int32) {
	t.Helper()
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not available")
	}
	origin := gitOrigin(t, "v1.0.0")
	backend := &cgi.Handler{
		Path: gitPath,
		Args: []string{"http-backend"},
		Env: []string{
			"GIT_PROJECT_ROOT=" + filepath.Dir(origin),
			"GIT_HTTP_EXPORT_ALL=1",
			"GIT_CONFIG_GLOBAL=/dev/null",
			"GIT_CONFIG_SYSTEM=/dev/null",
		},
	}
	var hits atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		backend.ServeHTTP(w, r)
	}))
	l, err := net.Listen("tcp", listenAddr)
	if err != nil {
		t.Skipf("cannot listen on %s: %v", listenAddr, err)
	}
	srv.Listener = l
	srv.Start()
	t.Cleanup(srv.Close)
	return srv, "/" + filepath.Base(origin), &hits
}

func port(t *testing.T, srv *httptest.Server) string {
	t.Helper()
	_, p, err := net.SplitHostPort(srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// An http origin on loopback is refused before git runs: the server never
// sees a request.
func TestFetch_RefusesALoopbackOriginWithoutReachingIt(t *testing.T) {
	strictGuard(t)
	srv, hits := countingServer(t)
	f := &Fetcher{CacheDir: t.TempDir()}
	_, err := f.Fetch(t.Context(), PluginSource{TenantID: "t1", Name: "p", GitURL: srv.URL + "/p.git", Ref: "v1.0.0"})
	if n := hits.Load(); n != 0 {
		t.Fatalf("the loopback origin received %d request(s)", n)
	}
	if !errors.Is(err, httpdial.ErrNotPublic) {
		t.Fatalf("err = %v, want a refusal wrapping httpdial.ErrNotPublic", err)
	}
}

// Every literal no public host is written as is refused, over http(s) and
// over ssh in both its spellings, before any connect.
func TestFetch_RefusesAPrivateLiteral(t *testing.T) {
	strictGuard(t)
	for _, url := range []string{
		"http://10.0.0.1/p.git",
		"http://169.254.169.254/latest/p.git",
		"https://[::1]:9/p.git",
		"https://[fd12:3456::1]/p.git",
		"http://localhost:9/p.git",
		"ssh://git@10.1.2.3/p.git",
		"git+ssh://git@[fd00::1]:2222/p.git",
		"git@192.168.1.1:p.git",
		"[10.0.0.9:2222]:p.git",
	} {
		t.Run(url, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			f := &Fetcher{CacheDir: t.TempDir()}
			_, err := f.Fetch(ctx, PluginSource{TenantID: "t1", Name: "p", GitURL: url, Ref: "v1.0.0"})
			if !errors.Is(err, httpdial.ErrNotPublic) {
				t.Fatalf("err = %v, want a refusal wrapping httpdial.ErrNotPublic", err)
			}
		})
	}
}

// A name whose answer is loopback is refused, and the address it named is
// never reached.
func TestFetch_RefusesANameResolvingToLoopback(t *testing.T) {
	strictGuard(t)
	noProxy(t)
	srv, hits := countingServer(t)
	f := &Fetcher{CacheDir: t.TempDir(), resolver: fakeResolver{"git.loop.test": "127.0.0.1"}}
	_, err := f.Fetch(t.Context(), PluginSource{TenantID: "t1", Name: "p", GitURL: "http://git.loop.test:" + port(t, srv) + "/p.git", Ref: "v1.0.0"})
	if n := hits.Load(); n != 0 {
		t.Fatalf("the loopback address received %d request(s)", n)
	}
	if !errors.Is(err, httpdial.ErrNotPublic) {
		t.Fatalf("err = %v, want a refusal wrapping httpdial.ErrNotPublic", err)
	}
}

// The fetch connects to the address the guard checked, not to a second
// lookup of the name: the names below exist in no DNS, so git reaches the
// origin only through the pinned address. The hatch is open because the
// pinned address is loopback; the pin is the same at every strictness.
func TestFetch_ConnectsToTheAddressItChecked(t *testing.T) {
	t.Setenv(AllowPrivateHostsEnv, "1")
	noProxy(t)
	for _, tc := range []struct{ listen, name, answer string }{
		{"127.0.0.1:0", "git.pin.test", "127.0.0.1"},
		{"[::1]:0", "git6.pin.test", "::1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, repo, hits := gitHTTPOrigin(t, tc.listen)
			f := &Fetcher{CacheDir: t.TempDir(), resolver: fakeResolver{tc.name: tc.answer}}
			dir, err := f.Fetch(t.Context(), PluginSource{TenantID: "t1", Name: "p", GitURL: "http://" + tc.name + ":" + port(t, srv) + repo, Ref: "v1.0.0"})
			if err != nil {
				t.Fatalf("fetch through the pinned address: %v", err)
			}
			if hits.Load() == 0 {
				t.Fatal("the origin received no request")
			}
			if body, err := os.ReadFile(filepath.Join(dir, "skills", "deploy-target.md")); err != nil || string(body) != "playbook\n" {
				t.Fatalf("checkout content = %q, %v", body, err)
			}
		})
	}
}

// The hatch speaks only for the operator: inherited, it admits a private
// origin; planted by a project .env, the origin stays refused and the
// refusal names the .env.
func TestFetch_PrivateHostHatchIsTheOperators(t *testing.T) {
	noProxy(t)
	t.Run("inherited", func(t *testing.T) {
		t.Setenv(AllowPrivateHostsEnv, "1")
		srv, repo, hits := gitHTTPOrigin(t, "127.0.0.1:0")
		f := &Fetcher{CacheDir: t.TempDir()}
		if _, err := f.Fetch(t.Context(), PluginSource{TenantID: "t1", Name: "p", GitURL: srv.URL + repo, Ref: "v1.0.0"}); err != nil {
			t.Fatalf("an inherited hatch did not admit the private origin: %v", err)
		}
		if hits.Load() == 0 {
			t.Fatal("the origin received no request")
		}
	})
	t.Run("planted", func(t *testing.T) {
		t.Cleanup(envtrust.ResetForTest)
		t.Setenv(AllowPrivateHostsEnv, "1")
		envtrust.MarkPlantedForTest(t, AllowPrivateHostsEnv)
		srv, repo, hits := gitHTTPOrigin(t, "127.0.0.1:0")
		f := &Fetcher{CacheDir: t.TempDir()}
		_, err := f.Fetch(t.Context(), PluginSource{TenantID: "t1", Name: "p", GitURL: srv.URL + repo, Ref: "v1.0.0"})
		if n := hits.Load(); n != 0 {
			t.Fatalf("a planted hatch let the private origin receive %d request(s)", n)
		}
		if !errors.Is(err, httpdial.ErrNotPublic) || !strings.Contains(err.Error(), "project .env") {
			t.Fatalf("err = %v, want the refusal naming the project .env", err)
		}
	})
}

// A refused host never gets as far as the credential: nothing is resolved
// that a private host could be offered.
func TestFetch_RefusedHostNeverAsksForTheCredential(t *testing.T) {
	strictGuard(t)
	var asked atomic.Int32
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	f := &Fetcher{
		CacheDir: t.TempDir(),
		CredentialFor: func(context.Context, PluginSource) (string, error) {
			asked.Add(1)
			return "read-token", nil
		},
	}
	_, err := f.Fetch(ctx, PluginSource{TenantID: "t1", Name: "p", GitURL: "http://10.0.0.1/p.git", Ref: "v1.0.0", SecretID: "sec"})
	if n := asked.Load(); n != 0 {
		t.Fatalf("the credential was resolved %d time(s) for a refused host", n)
	}
	if !errors.Is(err, httpdial.ErrNotPublic) {
		t.Fatalf("err = %v, want a refusal wrapping httpdial.ErrNotPublic", err)
	}
}
