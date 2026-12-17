// Package gitproxytest holds the test doubles the tests of pkg/secure/gitproxy
// and of its callers share: a resolver answering fixed names with one
// address or several, a resolver failing every lookup, a resolver whose answer changes from one lookup to
// the next, a loopback canary counting the connections it receives, a
// loopback listener resetting every connection, a git smart-HTTP origin that
// can add a packfile-uris section to its fetch responses, an origin that
// asks for credentials, an askpass program, a .netrc and git config the
// process environment carries standing for the server's own credentials,
// a git template directory standing for the server's own, and a reader of
// the IP addresses a text spells.
// Imported by tests only.
package gitproxytest

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/iterion-cloud/iterion/internal/envtrust"
)

// Resolver answers the names it lists, with or without the root dot, and
// fails every other name as DNS would.
type Resolver map[string]string

// LookupIPAddr implements httpdial.HostResolver.
func (r Resolver) LookupIPAddr(_ context.Context, host string) ([]net.IPAddr, error) {
	if ip, ok := r[strings.TrimSuffix(host, ".")]; ok {
		return []net.IPAddr{{IP: net.ParseIP(ip)}}, nil
	}
	return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
}

// Answers answers the names it lists with all their addresses, in order,
// with or without the root dot, and fails every other name as DNS would.
type Answers map[string][]string

// LookupIPAddr implements httpdial.HostResolver.
func (r Answers) LookupIPAddr(_ context.Context, host string) ([]net.IPAddr, error) {
	ips, ok := r[strings.TrimSuffix(host, ".")]
	if !ok {
		return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
	}
	out := make([]net.IPAddr, 0, len(ips))
	for _, ip := range ips {
		out = append(out, net.IPAddr{IP: net.ParseIP(ip)})
	}
	return out, nil
}

// DNSFailure answers every lookup with Err.
type DNSFailure struct{ Err error }

// LookupIPAddr implements httpdial.HostResolver.
func (r DNSFailure) LookupIPAddr(context.Context, string) ([]net.IPAddr, error) {
	return nil, r.Err
}

// Sequence answers the i-th lookup of any name with Answers[i], the last
// answer repeating once the list is spent. It stands for a name whose DNS
// answer changes between a caller's pre-check and the connect.
type Sequence struct {
	Answers []string

	mu sync.Mutex
	n  int
}

// LookupIPAddr implements httpdial.HostResolver.
func (s *Sequence) LookupIPAddr(context.Context, string) ([]net.IPAddr, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a := s.Answers[min(s.n, len(s.Answers)-1)]
	s.n++
	return []net.IPAddr{{IP: net.ParseIP(a)}}, nil
}

// Lookups is the number of lookups answered so far.
func (s *Sequence) Lookups() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.n
}

// TCPCanary is a loopback listener standing for a service of the server's
// own network. It counts the connections it accepts and answers each one an
// FTP-style refusal, so a client of any of curl's protocols gets a reply.
func TCPCanary(t *testing.T) (addr string, conns *atomic.Int32) {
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

// GitOrigin serves the bare repositories under root over git's smart HTTP
// protocol (git http-backend), on https when useTLS is set, with pushes
// enabled. When uri is not empty, every protocol-v2 fetch response carries a
// packfile-uris section naming it, which the client never asked for;
// injected counts the responses that carried it.
func GitOrigin(t *testing.T, root, uri string, useTLS bool) (srv *httptest.Server, injected *atomic.Int32) {
	t.Helper()
	gitPath, err := envtrust.LookPath("git")
	if err != nil {
		t.Skip("git not available")
	}
	backend := &cgi.Handler{
		Path: gitPath,
		Args: []string{"http-backend"},
		Env: []string{
			"GIT_PROJECT_ROOT=" + root,
			"GIT_HTTP_EXPORT_ALL=1",
			"GIT_CONFIG_GLOBAL=/dev/null",
			"GIT_CONFIG_SYSTEM=/dev/null",
			"GIT_CONFIG_COUNT=1",
			"GIT_CONFIG_KEY_0=http.receivepack",
			"GIT_CONFIG_VALUE_0=true",
		},
	}
	injected = new(atomic.Int32)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
	})
	if useTLS {
		srv = httptest.NewTLSServer(handler)
	} else {
		srv = httptest.NewServer(handler)
	}
	t.Cleanup(srv.Close)
	return srv, injected
}

// pktLine frames s as one git pkt-line.
func pktLine(s string) string { return fmt.Sprintf("%04x%s", len(s)+4, s) }

// Port is the port srv listens on.
func Port(t *testing.T, srv *httptest.Server) string {
	t.Helper()
	_, p, err := net.SplitHostPort(srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// ResetServer is a loopback listener that accepts each connection, counts
// it, and resets it (RST) without answering.
func ResetServer(t *testing.T) (addr string, conns *atomic.Int32) {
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
			if tc, ok := c.(*net.TCPConn); ok {
				_ = tc.SetLinger(0)
			}
			_ = c.Close()
		}
	}()
	return l.Addr().String(), conns
}

// IPIn returns the first IP address s spells (an IPv4 or IPv6 literal, with
// or without a port or brackets), or "" when it spells none.
func IPIn(s string) string {
	tokens := strings.FieldsFunc(s, func(r rune) bool {
		return (r < '0' || r > '9') && (r < 'a' || r > 'f') && (r < 'A' || r > 'F') && r != ':' && r != '.'
	})
	for _, raw := range tokens {
		for _, tok := range []string{raw, strings.TrimRight(raw, ".:"), strings.Trim(raw, ".:")} {
			if !strings.ContainsAny(tok, "0123456789") {
				continue
			}
			if _, err := netip.ParseAddr(tok); err == nil {
				return tok
			}
			if ap, err := netip.ParseAddrPort(tok); err == nil {
				return ap.Addr().String()
			}
		}
	}
	return ""
}

// ChallengeOrigin answers every request 401 with a Basic challenge, on https
// when useTLS is set. requests counts the requests it receives, authorized
// those that carried an Authorization header.
func ChallengeOrigin(t *testing.T, useTLS bool) (srv *httptest.Server, requests, authorized *atomic.Int32) {
	t.Helper()
	requests, authorized = new(atomic.Int32), new(atomic.Int32)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Header.Get("Authorization") != "" {
			authorized.Add(1)
		}
		w.Header().Set("WWW-Authenticate", `Basic realm="origin"`)
		http.Error(w, "authentication required", http.StatusUnauthorized)
	})
	if useTLS {
		srv = httptest.NewTLSServer(handler)
	} else {
		srv = httptest.NewServer(handler)
	}
	t.Cleanup(srv.Close)
	return srv, requests, authorized
}

// AskpassCanary writes a credential prompt program that creates the file
// ran when it runs, and answers a fixed value. It stands for an askpass
// program the server's environment names.
func AskpassCanary(t *testing.T) (program, ran string) {
	t.Helper()
	dir := t.TempDir()
	program = filepath.Join(dir, "askpass.sh")
	ran = filepath.Join(dir, "askpass.ran")
	script := "#!/bin/sh\n: > '" + ran + "'\nprintf 'ambient'\n"
	if err := os.WriteFile(program, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return program, ran
}

// NetrcHome writes a .netrc granting host a login into a new directory and
// returns that directory, to stand for the HOME of the server's user.
func NetrcHome(t *testing.T, host string) string {
	t.Helper()
	home := t.TempDir()
	body := "machine " + host + " login ambient-user password ambient-secret\n"
	if err := os.WriteFile(filepath.Join(home, ".netrc"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return home
}

// AmbientConfigCredential is a credential this host's process environment
// hands every git it starts, as git config: a credential.helper program or
// an http.extraHeader, through GIT_CONFIG_COUNT or GIT_CONFIG_PARAMETERS.
// Set installs it for the test and returns the file the helper program
// creates when it runs ("" for a header, which runs nothing).
type AmbientConfigCredential struct {
	Name string
	Set  func(t *testing.T) (ran string)
}

// AmbientConfigCredentials lists every AmbientConfigCredential: both keys
// through both environment spellings. An origin that receives the header,
// or a challenge the helper answers, counts an Authorization header.
func AmbientConfigCredentials() []AmbientConfigCredential {
	header := "Authorization: Basic YW1iaWVudC11c2VyOmFtYmllbnQtc2VjcmV0"
	count := func(t *testing.T, key, value string) {
		t.Setenv("GIT_CONFIG_COUNT", "1")
		t.Setenv("GIT_CONFIG_KEY_0", key)
		t.Setenv("GIT_CONFIG_VALUE_0", value)
	}
	parameters := func(t *testing.T, key, value string) {
		t.Setenv("GIT_CONFIG_PARAMETERS", "'"+key+"'='"+value+"'")
	}
	var out []AmbientConfigCredential
	for _, spelling := range []struct {
		name string
		set  func(t *testing.T, key, value string)
	}{{"GIT_CONFIG_COUNT", count}, {"GIT_CONFIG_PARAMETERS", parameters}} {
		out = append(out,
			AmbientConfigCredential{spelling.name + "/credential.helper", func(t *testing.T) string {
				helper, ran := credentialHelperCanary(t)
				spelling.set(t, "credential.helper", helper)
				return ran
			}},
			AmbientConfigCredential{spelling.name + "/http.extraHeader", func(t *testing.T) string {
				spelling.set(t, "http.extraHeader", header)
				return ""
			}},
		)
	}
	return out
}

// credentialHelperCanary writes a credential helper that creates the file
// ran when it runs and answers a fixed login, and returns the
// credential.helper value naming it.
func credentialHelperCanary(t *testing.T) (helper, ran string) {
	t.Helper()
	dir := t.TempDir()
	program := filepath.Join(dir, "credential-helper.sh")
	ran = filepath.Join(dir, "credential-helper.ran")
	script := "#!/bin/sh\n: > '" + ran + "'\nprintf 'username=ambient-user\\npassword=ambient-secret\\n'\n"
	if err := os.WriteFile(program, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return "!" + program, ran
}

// HostTemplateKey is the config key HostTemplate's config sets.
const HostTemplateKey = "iteriontest.hosttemplate"

// HostTemplateFile is the file HostTemplate holds besides its config.
const HostTemplateFile = "host-template-marker"

// HostTemplate is a git template directory standing for one of the server's
// own: its config sets HostTemplateKey and it holds HostTemplateFile, so a
// repository created from it carries both in its git directory.
func HostTemplate(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "config"), []byte("[iteriontest]\n\thosttemplate = copied\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, HostTemplateFile), []byte("copied\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

// AssertNoHostTemplate fails t when gitDir carries anything of HostTemplate:
// its config key or its file.
func AssertNoHostTemplate(t *testing.T, gitDir string) {
	t.Helper()
	cfg, err := os.ReadFile(filepath.Join(gitDir, "config"))
	if err != nil {
		t.Fatalf("read the repository's config: %v", err)
	}
	if strings.Contains(string(cfg), "hosttemplate") {
		t.Errorf("the repository's config carries the host template's key %s:\n%s", HostTemplateKey, cfg)
	}
	if _, err := os.Stat(filepath.Join(gitDir, HostTemplateFile)); err == nil {
		t.Errorf("the repository's git directory holds the host template's file %s", HostTemplateFile)
	}
}
