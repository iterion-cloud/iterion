package gitproxy

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	gitlib "github.com/iterion-cloud/iterion/pkg/git"
	"github.com/iterion-cloud/iterion/pkg/secure/gitproxy/gitproxytest"
	"github.com/iterion-cloud/iterion/pkg/secure/httpdial"
)

// clearProxies keeps a test's own connects direct, whatever proxy the test's
// environment names.
func clearProxies(t *testing.T) {
	t.Helper()
	for _, k := range []string{"http_proxy", "HTTP_PROXY", "https_proxy", "HTTPS_PROXY", "ftp_proxy", "FTP_PROXY", "all_proxy", "ALL_PROXY"} {
		t.Setenv(k, "")
	}
}

func TestCheckHost(t *testing.T) {
	for _, h := range []string{"0x7f.1", "127.1", "0177.0.0.1", "2130706433", "0x7f000001", "0X7F.0.0.1", "127.0.0.1.", "1.2.3.4.5"} {
		if err := CheckHost(h); !errors.Is(err, ErrNumericHost) {
			t.Errorf("CheckHost(%q) = %v, want a refusal wrapping ErrNumericHost", h, err)
		}
	}
	for _, h := range []string{"127.0.0.1", "::1", "2001:db8::1", "github.com", "1e100.net", "123.example", "0x.example", "cafe.babe.example", "git.example.com."} {
		if err := CheckHost(h); err != nil {
			t.Errorf("CheckHost(%q) = %v, want nil", h, err)
		}
	}
}

// A lookup failure names neither the DNS server nor this host's address.
func TestResolve_DNSFailureNamesNoAddress(t *testing.T) {
	for _, tc := range []struct {
		err  *net.DNSError
		want string
	}{
		{&net.DNSError{Err: "no such host", Name: "git.gone.test.", Server: "10.96.0.10:53", IsNotFound: true}, "does not resolve"},
		{&net.DNSError{Err: "read udp 10.1.2.3:41000->10.96.0.10:53: i/o timeout", Name: "git.gone.test.", Server: "10.96.0.10:53", IsTimeout: true}, "lookup failed"},
	} {
		for _, strict := range []bool{true, false} {
			_, err := Resolve(context.Background(), gitproxytest.DNSFailure{Err: tc.err}, "git.gone.test", strict)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("strict=%v: err = %v, want it to say %q", strict, err, tc.want)
			}
			for _, addr := range []string{"10.96.0.10", "10.1.2.3"} {
				if strings.Contains(err.Error(), addr) {
					t.Fatalf("strict=%v: err = %q names the address %s", strict, err, addr)
				}
			}
		}
	}
}

// A refusal that the address is not public still wraps httpdial.ErrNotPublic.
func TestResolve_NotPublicStaysRecognisable(t *testing.T) {
	_, err := Resolve(context.Background(), gitproxytest.Resolver{"git.loop.test": "127.0.0.1"}, "git.loop.test", true)
	if !errors.Is(err, httpdial.ErrNotPublic) {
		t.Fatalf("err = %v, want a refusal wrapping httpdial.ErrNotPublic", err)
	}
}

// The proxy's allowlist is the host alone: a host the policy language would
// read as a pattern is refused before any proxy starts.
func TestStart_RefusesAPatternHost(t *testing.T) {
	for _, h := range []string{"*.example.com", "**", "!example.com", "", "10.0.0.0/8", "a b"} {
		if _, stop, err := Start(h, Options{Strict: true}); err == nil {
			stop()
			t.Errorf("Start(%q) started a proxy", h)
		}
	}
}

// A host spelled as numbers is never reached at the address curl reads from
// it: through the proxy, curl names that address, which the allowlist (the
// spelling itself) does not hold. The resolver answers a public address, so
// only the proxy stands between git and the canary.
func TestEnv_KeepsANumericSpellingOffItsAddress(t *testing.T) {
	clearProxies(t)
	addr, conns := gitproxytest.TCPCanary(t)
	_, port, _ := net.SplitHostPort(addr)
	for _, host := range []string{"127.1", "0x7f.1", "2130706433"} {
		endpoint, stop, err := Start(host, Options{Strict: true, Resolver: gitproxytest.Resolver{host: "203.0.113.7"}})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		cmd := exec.CommandContext(ctx, "git", gitlib.NoAutoMaintenance("ls-remote", "http://"+host+":"+port+"/x.git")...)
		cmd.Env = append(os.Environ(), append(append([]string{"GIT_CONFIG_GLOBAL=" + os.DevNull, "GIT_CONFIG_SYSTEM=" + os.DevNull}, untrustedEnv()...), Env(endpoint)...)...)
		out, err := cmd.CombinedOutput()
		cancel()
		stop()
		if err == nil {
			t.Errorf("%s: ls-remote succeeded: %s", host, out)
		}
	}
	if n := conns.Load(); n != 0 {
		t.Fatalf("the canary on the address the spelling reads received %d connection(s)", n)
	}
}

// originRepo builds a bare one-commit repository holding plugin.md under a
// fresh project root and returns the root and the repository's name.
func originRepo(t *testing.T) (root, name string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	work := t.TempDir()
	run := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", gitlib.NoAutoMaintenance(args...)...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null",
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	run(work, "init", "--quiet", "-b", "main")
	if err := os.WriteFile(filepath.Join(work, "plugin.md"), []byte("origin\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run(work, "add", "-A")
	run(work, "commit", "-qm", "init")
	root = t.TempDir()
	run(work, "clone", "--quiet", "--bare", work, filepath.Join(root, "p.git"))
	return root, "p.git"
}

func srvPort(t *testing.T, srv *httptest.Server) string {
	t.Helper()
	_, p, err := net.SplitHostPort(srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// untrustedFixture opens the private-host hatch (the origins are on
// loopback) and stands in GIT_SSL_NO_VERIFY for the publicly trusted
// certificate a real origin carries.
func untrustedFixture(t *testing.T) {
	t.Helper()
	clearProxies(t)
	t.Setenv(UntrustedCloneAllowPrivateEnv, "1")
	t.Setenv("GIT_SSL_NO_VERIFY", "1")
}

// The proxied clone works: an origin named by a host the guard admits is
// cloned through the proxy and checked out, at a named ref and at a commit
// pin. Without this, every refusal below could pass on a clone that never
// works.
func TestCloneUntrusted_ClonesThroughTheProxy(t *testing.T) {
	untrustedFixture(t)
	root, name := originRepo(t)
	srv, _ := gitproxytest.GitOrigin(t, root, "", true)
	src := "https://git.origin.test:" + srvPort(t, srv) + "/" + name
	res := gitproxytest.Resolver{"git.origin.test": "127.0.0.1"}
	cmd := exec.Command("git", gitlib.NoAutoMaintenance("--git-dir", filepath.Join(root, name), "rev-parse", "main")...)
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	// The commit pin's fetch is a second git invocation: the name resolves
	// only through the proxy, so it succeeds only if the proxy reaches it.
	for _, ref := range []string{"main", strings.TrimSpace(string(out))} {
		dest := filepath.Join(t.TempDir(), "repo")
		if err := cloneUntrusted(t.Context(), res, src, ref, dest); err != nil {
			t.Fatalf("clone at %s through the proxy: %v", ref, err)
		}
		if body, err := os.ReadFile(filepath.Join(dest, "plugin.md")); err != nil || string(body) != "origin\n" {
			t.Fatalf("at %s, checkout plugin.md = %q, %v", ref, body, err)
		}
	}
}

// A packfile URI the origin adds to its fetch response names another host:
// git fetches it through the proxy, whose allowlist holds the source's host
// alone, so the other host receives no connection, whatever the scheme. The
// hatch is open, so the allowlist alone stands between the URI and the
// canary. The origin is named localhost, which the system resolver also
// answers, so a clone that skipped the proxy would still reach it and the
// canary would see the connect.
func TestCloneUntrusted_PackfileURIsReachOnlyTheSourceHost(t *testing.T) {
	untrustedFixture(t)
	for _, scheme := range []string{"http", "https", "ftp", "ftps"} {
		t.Run(scheme, func(t *testing.T) {
			addr, conns := gitproxytest.TCPCanary(t)
			root, name := originRepo(t)
			srv, injected := gitproxytest.GitOrigin(t, root, scheme+"://"+addr+"/x.pack", true)
			src := "https://localhost:" + srvPort(t, srv) + "/" + name
			err := cloneUntrusted(t.Context(), gitproxytest.Resolver{"localhost": "127.0.0.1"}, src, "main", filepath.Join(t.TempDir(), "repo"))
			if injected.Load() == 0 {
				t.Fatalf("the origin never served a packfile-uris section (%v): the test proves nothing", err)
			}
			if n := conns.Load(); n != 0 {
				t.Fatalf("the packfile URI's host received %d connection(s)", n)
			}
			if err == nil {
				t.Fatal("the clone succeeded without its packfile")
			}
		})
	}
}

// The untrusted clone follows no redirect. The target sits on the source's
// own host name, so the proxy admits it and the redirect rule alone keeps
// git off it. The origin must be reached, or the test proves nothing.
func TestCloneUntrusted_FollowsNoRedirect(t *testing.T) {
	untrustedFixture(t)
	var reached, asked atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached.Add(1)
		http.Error(w, "target", http.StatusForbidden)
	}))
	t.Cleanup(target.Close)
	targetURL := "http://git.origin.test:" + srvPort(t, target)
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		http.Redirect(w, r, targetURL+r.URL.RequestURI(), http.StatusFound)
	}))
	t.Cleanup(origin.Close)
	src := "https://git.origin.test:" + srvPort(t, origin) + "/x.git"
	err := cloneUntrusted(t.Context(), gitproxytest.Resolver{"git.origin.test": "127.0.0.1"}, src, "", filepath.Join(t.TempDir(), "repo"))
	if err == nil {
		t.Fatal("the clone of a redirecting origin succeeded")
	}
	if asked.Load() == 0 {
		t.Fatalf("the origin was never reached (%v): the redirect went untested", err)
	}
	if n := reached.Load(); n != 0 {
		t.Fatalf("the redirect target received %d request(s)", n)
	}
}

// The untrusted clone reads none of this host's git config: a URL rewrite
// in the global config that would send the clone to a canary is not
// applied.
func TestCloneUntrusted_IgnoresTheHostsGitConfig(t *testing.T) {
	untrustedFixture(t)
	addr, conns := gitproxytest.TCPCanary(t)
	root, name := originRepo(t)
	srv, _ := gitproxytest.GitOrigin(t, root, "", true)
	src := "https://git.origin.test:" + srvPort(t, srv) + "/" + name
	global := filepath.Join(t.TempDir(), "gitconfig")
	cfg := fmt.Sprintf("[url \"http://%s/\"]\n\tinsteadOf = https://git.origin.test:%s/\n", addr, srvPort(t, srv))
	if err := os.WriteFile(global, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", global)
	if err := cloneUntrusted(t.Context(), gitproxytest.Resolver{"git.origin.test": "127.0.0.1"}, src, "main", filepath.Join(t.TempDir(), "repo")); err != nil {
		t.Fatalf("clone: %v", err)
	}
	if n := conns.Load(); n != 0 {
		t.Fatalf("the host's URL rewrite sent %d connection(s) to the canary", n)
	}
}

// The untrusted clone copies none of this host's git templates: a template
// directory the server's environment names (GIT_TEMPLATE_DIR) puts neither
// its config nor its files into the clone.
func TestCloneUntrusted_CopiesNoHostTemplate(t *testing.T) {
	untrustedFixture(t)
	root, name := originRepo(t)
	srv, _ := gitproxytest.GitOrigin(t, root, "", true)
	src := "https://git.origin.test:" + srvPort(t, srv) + "/" + name
	tpl := gitproxytest.HostTemplate(t)
	t.Setenv("GIT_TEMPLATE_DIR", tpl)
	dest := filepath.Join(t.TempDir(), "repo")
	if err := cloneUntrusted(t.Context(), gitproxytest.Resolver{"git.origin.test": "127.0.0.1"}, src, "main", dest); err != nil {
		t.Fatalf("clone: %v", err)
	}
	gitproxytest.AssertNoHostTemplate(t, filepath.Join(dest, ".git"))
}

// Strict, an origin on loopback is refused before git runs, and the refusal
// names the operator's hatch; an ssh source is refused as not https.
func TestCloneUntrusted_Refusals(t *testing.T) {
	clearProxies(t)
	t.Setenv(UntrustedCloneAllowPrivateEnv, "")
	addr, conns := gitproxytest.TCPCanary(t)
	_, port, _ := net.SplitHostPort(addr)
	err := cloneUntrusted(t.Context(), gitproxytest.Resolver{"git.loop.test": "127.0.0.1"}, "https://git.loop.test:"+port+"/x.git", "", filepath.Join(t.TempDir(), "repo"))
	if !errors.Is(err, httpdial.ErrNotPublic) || !strings.Contains(err.Error(), UntrustedCloneAllowPrivateEnv) {
		t.Fatalf("err = %v, want a refusal wrapping httpdial.ErrNotPublic naming the hatch", err)
	}
	if n := conns.Load(); n != 0 {
		t.Fatalf("the loopback canary received %d connection(s)", n)
	}
	for _, src := range []string{"ssh://git@git.example.com/x.git", "git@git.example.com:x.git", "SSH://git.example.com/x.git"} {
		if err := cloneUntrusted(t.Context(), gitproxytest.Resolver{}, src, "", filepath.Join(t.TempDir(), "repo")); !errors.Is(err, ErrHTTPSOnly) {
			t.Errorf("%s: err = %v, want a refusal wrapping ErrHTTPSOnly", src, err)
		}
	}
}

// A refusal that the address is not public names the host, never the
// address it resolved to: the proxy answers a refused connect with this
// text, and git hands it on to whoever named the host.
func TestResolve_NotPublicNamesNoAddress(t *testing.T) {
	_, err := Resolve(context.Background(), gitproxytest.Resolver{"git.private.test": "10.20.30.40"}, "git.private.test", true)
	if !errors.Is(err, httpdial.ErrNotPublic) {
		t.Fatalf("err = %v, want a refusal wrapping httpdial.ErrNotPublic", err)
	}
	if strings.Contains(err.Error(), "10.20.30.40") {
		t.Fatalf("err = %q names the address the host resolved to", err)
	}
	if !strings.Contains(err.Error(), `"git.private.test"`) {
		t.Fatalf("err = %q does not name the host", err)
	}
}

// A name whose DNS answer is an IPv4-compatible address is refused naming
// the host alone, at every strictness, and without httpdial.ErrNotPublic:
// no hatch lifts that refusal, so none may be named on it.
func TestResolve_IPv4CompatibleAnswerNamesNoAddress(t *testing.T) {
	for _, strict := range []bool{true, false} {
		_, err := Resolve(context.Background(), gitproxytest.Resolver{"git.compat.test": "::127.0.0.1"}, "git.compat.test", strict)
		if err == nil {
			t.Fatalf("strict=%v: an IPv4-compatible answer was admitted", strict)
		}
		if ip := gitproxytest.IPIn(err.Error()); ip != "" {
			t.Fatalf("strict=%v: err = %q names the address %s", strict, err, ip)
		}
		if !strings.Contains(err.Error(), `"git.compat.test"`) {
			t.Fatalf("strict=%v: err = %q does not name the host", strict, err)
		}
		if errors.Is(err, httpdial.ErrNotPublic) {
			t.Fatalf("strict=%v: err = %v wraps httpdial.ErrNotPublic, which a hatch would be named on", strict, err)
		}
	}
}

// The untrusted clone offers none of this host's credentials: a .netrc in
// the server's HOME granting the origin's host a login is not read, and an
// askpass program the server's environment names never runs. The origin
// asks for credentials, so either would be used if it were reachable.
func TestCloneUntrusted_OffersNoHostCredential(t *testing.T) {
	untrustedFixture(t)
	t.Setenv("HOME", gitproxytest.NetrcHome(t, "git.origin.test"))
	program, ran := gitproxytest.AskpassCanary(t)
	t.Setenv("GIT_ASKPASS", program)
	srv, requests, authorized := gitproxytest.ChallengeOrigin(t, true)
	src := "https://git.origin.test:" + srvPort(t, srv) + "/x.git"
	err := cloneUntrusted(t.Context(), gitproxytest.Resolver{"git.origin.test": "127.0.0.1"}, src, "", filepath.Join(t.TempDir(), "repo"))
	if err == nil {
		t.Fatal("the clone of an origin that refuses every request succeeded")
	}
	if requests.Load() == 0 {
		t.Fatalf("the origin was never reached (%v): the test proves nothing", err)
	}
	if n := authorized.Load(); n != 0 {
		t.Fatalf("the origin received %d request(s) carrying a credential of this host", n)
	}
	if _, serr := os.Stat(ran); serr == nil {
		t.Fatal("the askpass program of the server's environment ran")
	}
}

// A credential the server's environment hands git as config (a credential
// helper or an extra header, through GIT_CONFIG_COUNT or
// GIT_CONFIG_PARAMETERS) is never offered to the origin of an untrusted
// clone, and the helper never runs. The origin asks for credentials, so a
// helper would be asked if git read it.
func TestCloneUntrusted_OffersNoAmbientConfigCredential(t *testing.T) {
	for _, c := range gitproxytest.AmbientConfigCredentials() {
		t.Run(c.Name, func(t *testing.T) {
			untrustedFixture(t)
			ran := c.Set(t)
			srv, requests, authorized := gitproxytest.ChallengeOrigin(t, true)
			src := "https://git.origin.test:" + srvPort(t, srv) + "/x.git"
			err := cloneUntrusted(t.Context(), gitproxytest.Resolver{"git.origin.test": "127.0.0.1"}, src, "", filepath.Join(t.TempDir(), "repo"))
			if requests.Load() == 0 {
				t.Fatalf("the origin was never reached (%v): the test proves nothing", err)
			}
			if n := authorized.Load(); n != 0 {
				t.Fatalf("the origin received %d request(s) carrying a credential of this host", n)
			}
			if ran != "" {
				if _, serr := os.Stat(ran); serr == nil {
					t.Fatal("the credential helper of the server's environment ran")
				}
			}
		})
	}
}

// A connect that outlives its context still reports a timeout once its
// error is reduced to carry no address.
func TestAddressFree_ContextDeadlineIsATimeout(t *testing.T) {
	err := &connError{op: "connect to", target: "git.origin.test:443", err: addressFree(fmt.Errorf("dial tcp 203.0.113.7:443: %w", context.DeadlineExceeded))}
	if !err.Timeout() {
		t.Fatalf("%v: Timeout() = false, want true", err)
	}
	if ip := gitproxytest.IPIn(err.Error()); ip != "" {
		t.Fatalf("%v names the address %s", err, ip)
	}
}
