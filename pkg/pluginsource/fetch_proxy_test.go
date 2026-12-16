package pluginsource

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
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/secure/gitproxy"
)

// tcpCanary is a loopback listener standing for a service of the server's
// own network. It counts the connections it accepts and answers each one an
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

// pktLine frames s as one git pkt-line.
func pktLine(s string) string { return fmt.Sprintf("%04x%s", len(s)+4, s) }

// packfileURIOrigin serves a one-commit plugin repository over git's smart
// HTTP protocol, and adds to every protocol-v2 fetch response a
// packfile-uris section naming uri, which the client never asked for. It
// returns the server, the repository path and the count of responses that
// carried the section.
func packfileURIOrigin(t *testing.T, uri string) (*httptest.Server, string, *atomic.Int32) {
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
	var injected atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/git-upload-pack") {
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
	return srv, "/" + filepath.Base(origin), &injected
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
			addr, conns := tcpCanary(t)
			srv, repo, injected := packfileURIOrigin(t, scheme+"://"+addr+"/x.pack")
			f := &Fetcher{CacheDir: t.TempDir(), resolver: fakeResolver{"localhost": "127.0.0.1"}}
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
			f := &Fetcher{CacheDir: t.TempDir(), resolver: fakeResolver{host: "203.0.113.7"}}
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

// dnsFailure answers every lookup with the error a resolver gives, naming
// the DNS server and the pod's own address the way the Go resolver does.
type dnsFailure struct{ err *net.DNSError }

func (r dnsFailure) LookupIPAddr(context.Context, string) ([]net.IPAddr, error) {
	return nil, r.err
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
			f := &Fetcher{CacheDir: t.TempDir(), resolver: dnsFailure{tc.err}}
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
