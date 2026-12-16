package gitproxy

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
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

	gitlib "github.com/iterion-cloud/iterion/pkg/git"
	"github.com/iterion-cloud/iterion/pkg/secure/httpdial"
)

// fakeResolver answers the names it lists, with or without the root dot,
// and fails every other name as DNS would.
type fakeResolver map[string]string

func (r fakeResolver) LookupIPAddr(_ context.Context, host string) ([]net.IPAddr, error) {
	if ip, ok := r[strings.TrimSuffix(host, ".")]; ok {
		return []net.IPAddr{{IP: net.ParseIP(ip)}}, nil
	}
	return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
}

// clearProxies keeps a test's own connects direct, whatever proxy the test's
// environment names.
func clearProxies(t *testing.T) {
	t.Helper()
	for _, k := range []string{"http_proxy", "HTTP_PROXY", "https_proxy", "HTTPS_PROXY", "ftp_proxy", "FTP_PROXY", "all_proxy", "ALL_PROXY"} {
		t.Setenv(k, "")
	}
}

// tcpCanary is a loopback listener standing for a service of the server's
// own network. It counts the connections it accepts and answers each an
// FTP-style refusal, so a client of any of curl's protocols gets a reply.
func tcpCanary(t *testing.T) (addr string, conns *atomic.Int32) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	conns = new(atomic.Int32)
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			conns.Add(1)
			go func(c net.Conn) {
				defer c.Close()
				_, _ = fmt.Fprintf(c, "530 canary\r\n")
				_, _ = bufio.NewReader(c).ReadString('\n')
			}(c)
		}
	}()
	return l.Addr().String(), conns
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

// dnsFailure answers every lookup with err.
type dnsFailure struct{ err error }

func (r dnsFailure) LookupIPAddr(context.Context, string) ([]net.IPAddr, error) {
	return nil, r.err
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
			_, err := Resolve(context.Background(), dnsFailure{tc.err}, "git.gone.test", strict)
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
	_, err := Resolve(context.Background(), fakeResolver{"git.loop.test": "127.0.0.1"}, "git.loop.test", true)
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
	addr, conns := tcpCanary(t)
	_, port, _ := net.SplitHostPort(addr)
	for _, host := range []string{"127.1", "0x7f.1", "2130706433"} {
		endpoint, stop, err := Start(host, Options{Strict: true, Resolver: fakeResolver{host: "203.0.113.7"}})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		cmd := exec.CommandContext(ctx, "git", gitlib.NoAutoMaintenance("ls-remote", "http://"+host+":"+port+"/x.git")...)
		cmd.Env = append(os.Environ(), append(untrustedEnv(), Env(endpoint)...)...)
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

// pktLine frames s as one git pkt-line.
func pktLine(s string) string { return fmt.Sprintf("%04x%s", len(s)+4, s) }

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

// tlsOrigin serves the repositories under root over git's smart HTTP
// protocol on https. When uri is not empty, every protocol-v2 fetch response
// carries a packfile-uris section naming it, which the client never asked
// for; injected counts those responses.
func tlsOrigin(t *testing.T, root, uri string) (srv *httptest.Server, injected *atomic.Int32) {
	t.Helper()
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not available")
	}
	backend := &cgi.Handler{
		Path: gitPath,
		Args: []string{"http-backend"},
		Env:  []string{"GIT_PROJECT_ROOT=" + root, "GIT_HTTP_EXPORT_ALL=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null"},
	}
	injected = new(atomic.Int32)
	srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if uri == "" || r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/git-upload-pack") {
			backend.ServeHTTP(w, r)
			return
		}
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		rec := httptest.NewRecorder()
		backend.ServeHTTP(rec, r)
		out := rec.Body.Bytes()
		marker := []byte(pktLine("packfile\n"))
		if i := bytes.Index(out, marker); i >= 0 && bytes.Contains(body, []byte("command=fetch")) {
			section := pktLine("packfile-uris\n") + pktLine(strings.Repeat("0", 40)+" "+uri+"\n") + "0001"
			out = append(append(append([]byte{}, out[:i]...), section...), out[i:]...)
			injected.Add(1)
		}
		for k, v := range rec.Header() {
			w.Header()[k] = v
		}
		w.Header().Del("Content-Length")
		w.WriteHeader(rec.Code)
		_, _ = w.Write(out)
	}))
	t.Cleanup(srv.Close)
	return srv, injected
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
	srv, _ := tlsOrigin(t, root, "")
	src := "https://git.origin.test:" + srvPort(t, srv) + "/" + name
	res := fakeResolver{"git.origin.test": "127.0.0.1"}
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
			addr, conns := tcpCanary(t)
			root, name := originRepo(t)
			srv, injected := tlsOrigin(t, root, scheme+"://"+addr+"/x.pack")
			src := "https://localhost:" + srvPort(t, srv) + "/" + name
			err := cloneUntrusted(t.Context(), fakeResolver{"localhost": "127.0.0.1"}, src, "main", filepath.Join(t.TempDir(), "repo"))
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
	err := cloneUntrusted(t.Context(), fakeResolver{"git.origin.test": "127.0.0.1"}, src, "", filepath.Join(t.TempDir(), "repo"))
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
	addr, conns := tcpCanary(t)
	root, name := originRepo(t)
	srv, _ := tlsOrigin(t, root, "")
	src := "https://git.origin.test:" + srvPort(t, srv) + "/" + name
	global := filepath.Join(t.TempDir(), "gitconfig")
	cfg := fmt.Sprintf("[url \"http://%s/\"]\n\tinsteadOf = https://git.origin.test:%s/\n", addr, srvPort(t, srv))
	if err := os.WriteFile(global, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", global)
	if err := cloneUntrusted(t.Context(), fakeResolver{"git.origin.test": "127.0.0.1"}, src, "main", filepath.Join(t.TempDir(), "repo")); err != nil {
		t.Fatalf("clone: %v", err)
	}
	if n := conns.Load(); n != 0 {
		t.Fatalf("the host's URL rewrite sent %d connection(s) to the canary", n)
	}
}

// Strict, an origin on loopback is refused before git runs, and the refusal
// names the operator's hatch; an ssh source is refused as not https.
func TestCloneUntrusted_Refusals(t *testing.T) {
	clearProxies(t)
	t.Setenv(UntrustedCloneAllowPrivateEnv, "")
	addr, conns := tcpCanary(t)
	_, port, _ := net.SplitHostPort(addr)
	err := cloneUntrusted(t.Context(), fakeResolver{"git.loop.test": "127.0.0.1"}, "https://git.loop.test:"+port+"/x.git", "", filepath.Join(t.TempDir(), "repo"))
	if !errors.Is(err, httpdial.ErrNotPublic) || !strings.Contains(err.Error(), UntrustedCloneAllowPrivateEnv) {
		t.Fatalf("err = %v, want a refusal wrapping httpdial.ErrNotPublic naming the hatch", err)
	}
	if n := conns.Load(); n != 0 {
		t.Fatalf("the loopback canary received %d connection(s)", n)
	}
	for _, src := range []string{"ssh://git@git.example.com/x.git", "git@git.example.com:x.git", "SSH://git.example.com/x.git"} {
		if err := cloneUntrusted(t.Context(), fakeResolver{}, src, "", filepath.Join(t.TempDir(), "repo")); !errors.Is(err, ErrHTTPSOnly) {
			t.Errorf("%s: err = %v, want a refusal wrapping ErrHTTPSOnly", src, err)
		}
	}
}
