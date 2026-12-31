package pluginsource

import (
	"errors"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/secure/gitproxy"
	"github.com/iterion-cloud/iterion/pkg/secure/gitproxy/gitproxytest"
)

// packfileURIOrigin serves a one-commit plugin repository over git's smart
// HTTP protocol, and adds to every protocol-v2 fetch response a
// packfile-uris section naming uri, which the client never asked for. It
// returns the server, the repository path and the count of responses that
// carried the section.
func packfileURIOrigin(t *testing.T, uri string) (*httptest.Server, string, *atomic.Int32) {
	t.Helper()
	origin := gitOrigin(t, "v1.0.0")
	srv, injected := gitproxytest.GitOrigin(t, filepath.Dir(origin), uri, false)
	return srv, "/" + filepath.Base(origin), injected
}

// A packfile URI the origin adds to its fetch response names another host:
// git fetches it through the fetch's proxy, whose allowlist holds only the
// source's host, so the other host receives no connection, whatever the
// scheme. The private-host hatch is open (the origin is on loopback), so the
// allowlist alone stands between the URI and the canary. The origin is named
// localhost, which the system resolver also answers, so a fetch that skipped
// the proxy would still reach it and the canary would see the connect.
func TestFetch_PackfileURIsReachOnlyTheSourceHost(t *testing.T) {
	t.Setenv(AllowPrivateHostsEnv, "1")
	noProxy(t)
	for _, scheme := range []string{"http", "https", "ftp", "ftps"} {
		t.Run(scheme, func(t *testing.T) {
			addr, conns := gitproxytest.TCPCanary(t)
			srv, repo, injected := packfileURIOrigin(t, scheme+"://"+addr+"/x.pack")
			f := &Fetcher{CacheDir: t.TempDir(), resolver: gitproxytest.Resolver{"localhost": "127.0.0.1"}}
			_, err := f.Fetch(t.Context(), PluginSource{TenantID: "t1", Name: "p", GitURL: "http://localhost:" + port(t, srv) + repo, Ref: "v1.0.0"})
			if injected.Load() == 0 {
				t.Fatalf("the origin never served a packfile-uris section (%v): the test proves nothing", err)
			}
			if n := conns.Load(); n != 0 {
				t.Fatalf("the packfile URI's host received %d connection(s)", n)
			}
			if err == nil {
				t.Fatal("the fetch succeeded without its packfile")
			}
		})
	}
}

// A host spelled as numbers (curl reads it as an IPv4 address) is refused
// before any connect, even when the lookup the guard makes answers a public
// address: the canary on the address curl would read receives nothing.
func TestFetch_RefusesANumericHostSpelling(t *testing.T) {
	strictGuard(t)
	noProxy(t)
	for _, host := range []string{"0x7f.1", "127.1", "0177.0.0.1", "2130706433", "0x7f000001"} {
		t.Run(host, func(t *testing.T) {
			srv, hits := countingServer(t)
			f := &Fetcher{CacheDir: t.TempDir(), resolver: gitproxytest.Resolver{host: "203.0.113.7"}}
			_, err := f.Fetch(t.Context(), PluginSource{TenantID: "t1", Name: "p", GitURL: "http://" + host + ":" + port(t, srv) + "/p.git", Ref: "v1.0.0"})
			if n := hits.Load(); n != 0 {
				t.Fatalf("the loopback canary received %d request(s)", n)
			}
			if !errors.Is(err, gitproxy.ErrNumericHost) {
				t.Fatalf("err = %v, want a refusal wrapping gitproxy.ErrNumericHost", err)
			}
		})
	}
}

// A lookup failure is reported without an address: neither the DNS server
// nor the server's own address reaches the error a team reads.
func TestFetch_DNSFailureNamesNoAddress(t *testing.T) {
	strictGuard(t)
	for _, tc := range []struct {
		name string
		err  *net.DNSError
		want string
	}{
		{"not found", &net.DNSError{Err: "no such host", Name: "git.gone.test.", Server: "10.96.0.10:53", IsNotFound: true}, "does not resolve"},
		{"transport", &net.DNSError{Err: "read udp 10.1.2.3:41000->10.96.0.10:53: i/o timeout", Name: "git.gone.test.", Server: "10.96.0.10:53", IsTimeout: true}, "lookup failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &Fetcher{CacheDir: t.TempDir(), resolver: gitproxytest.DNSFailure{Err: tc.err}}
			_, err := f.Fetch(t.Context(), PluginSource{TenantID: "t1", Name: "p", GitURL: "https://git.gone.test/p.git", Ref: "v1.0.0"})
			if err == nil {
				t.Fatal("a host that does not resolve was admitted")
			}
			for _, addr := range []string{"10.96.0.10", "10.1.2.3"} {
				if strings.Contains(err.Error(), addr) {
					t.Fatalf("err = %q names the address %s", err, addr)
				}
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %q, want it to say %q", err, tc.want)
			}
		})
	}
}

// The pre-check sees a public answer and the proxy's connect-time lookup a
// private one. The refusal reaches the error a team reads (git prints the
// proxy's answer), and it names the host, never the private address.
func TestFetch_ConnectTimeRefusalNamesNoAddress(t *testing.T) {
	strictGuard(t)
	noProxy(t)
	for _, scheme := range []string{"http", "https"} {
		t.Run(scheme, func(t *testing.T) {
			res := &gitproxytest.Sequence{Answers: []string{"203.0.113.7", "10.20.30.40"}}
			f := &Fetcher{CacheDir: t.TempDir(), resolver: res}
			_, err := f.Fetch(t.Context(), PluginSource{TenantID: "t1", Name: "p", GitURL: scheme + "://git.rebind.test/p.git", Ref: "v1.0.0"})
			if err == nil {
				t.Fatal("a host answering a private address at connect time was fetched")
			}
			if n := res.Lookups(); n < 2 {
				t.Fatalf("the resolver answered %d lookup(s): the connect-time lookup never ran (%v)", n, err)
			}
			if strings.Contains(err.Error(), "10.20.30.40") {
				t.Fatalf("err = %q names the address the host resolved to at connect time", err)
			}
			// Over http git prints the proxy's answer: the refusal reaches the team.
			if scheme == "http" && !strings.Contains(err.Error(), `"git.rebind.test" is not a public destination`) {
				t.Fatalf("err = %q, want the proxy's refusal naming the host", err)
			}
		})
	}
}

// A connect that fails toward the public address a name resolves to is
// answered to git with the host and port alone: the address the name
// resolved to reaches no error a team reads. The resolver answers a TEST-NET
// address, which nothing routes.
func TestFetch_FailedConnectNamesNoAddress(t *testing.T) {
	strictGuard(t)
	noProxy(t)
	f := &Fetcher{CacheDir: t.TempDir(), resolver: gitproxytest.Resolver{"git.unreachable.test": "203.0.113.7"}}
	_, err := f.Fetch(t.Context(), PluginSource{TenantID: "t1", Name: "p", GitURL: "http://git.unreachable.test/p.git", Ref: "v1.0.0"})
	if err == nil {
		t.Fatal("a fetch from an unreachable address succeeded")
	}
	if ip := gitproxytest.IPIn(err.Error()); ip != "" {
		t.Fatalf("err = %q names the address %s", err, ip)
	}
}

// A source host that accepts the connect and then resets it: the read error
// the proxy answers git with names no address, neither the source's nor the
// server's own socket.
func TestFetch_ResetConnectionNamesNoAddress(t *testing.T) {
	t.Setenv(AllowPrivateHostsEnv, "1")
	noProxy(t)
	addr, conns := gitproxytest.ResetServer(t)
	_, p, _ := net.SplitHostPort(addr)
	f := &Fetcher{CacheDir: t.TempDir(), resolver: gitproxytest.Resolver{"git.reset.test": "127.0.0.1"}}
	_, err := f.Fetch(t.Context(), PluginSource{TenantID: "t1", Name: "p", GitURL: "http://git.reset.test:" + p + "/p.git", Ref: "v1.0.0"})
	if conns.Load() == 0 {
		t.Fatalf("the source was never reached (%v): the test proves nothing", err)
	}
	if err == nil {
		t.Fatal("a fetch from a source that resets every connection succeeded")
	}
	if ip := gitproxytest.IPIn(err.Error()); ip != "" {
		t.Fatalf("err = %q names the address %s", err, ip)
	}
}

// A fetch without a team credential offers none of this host's: a .netrc in
// the server's HOME granting the source's host a login is not read, an
// askpass program the server's environment names never runs, and neither
// does a credential helper or extra header the environment hands git as
// config. The source asks for credentials, so any of them would be used if
// it were reachable.
func TestFetch_WithoutCredentialOffersNoHostCredential(t *testing.T) {
	t.Setenv(AllowPrivateHostsEnv, "1")
	noProxy(t)
	cases := []struct {
		name  string
		setup func(t *testing.T) (ran string)
	}{
		{"netrc", func(t *testing.T) string {
			t.Setenv("HOME", gitproxytest.NetrcHome(t, "git.origin.test"))
			return ""
		}},
		{"GIT_ASKPASS", func(t *testing.T) string {
			program, ran := gitproxytest.AskpassCanary(t)
			t.Setenv("GIT_ASKPASS", program)
			return ran
		}},
	}
	// A credential the server's environment hands git as config.
	for _, c := range gitproxytest.AmbientConfigCredentials() {
		cases = append(cases, struct {
			name  string
			setup func(t *testing.T) (ran string)
		}{c.Name, c.Set})
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ran := tc.setup(t)
			srv, requests, authorized := gitproxytest.ChallengeOrigin(t, false)
			f := &Fetcher{CacheDir: t.TempDir(), resolver: gitproxytest.Resolver{"git.origin.test": "127.0.0.1"}}
			_, err := f.Fetch(t.Context(), PluginSource{TenantID: "t1", Name: "p", GitURL: "http://git.origin.test:" + port(t, srv) + "/p.git", Ref: "v1.0.0"})
			if requests.Load() == 0 {
				t.Fatalf("the source was never reached (%v): the test proves nothing", err)
			}
			if n := authorized.Load(); n != 0 {
				t.Fatalf("the source received %d request(s) carrying a credential of this host", n)
			}
			if ran != "" {
				if _, serr := os.Stat(ran); serr == nil {
					t.Fatal("the credential program of the server's environment ran")
				}
			}
		})
	}
}
