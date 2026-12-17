// Package gitproxy is the connect-time guard of a git network fetch the
// server runs on a host named by someone else: a team's plugin source, a
// marketplace submission, a run's repository.
//
// A check of the URL before git runs judges one host. git then connects on
// its own, and a remote can make it connect elsewhere: a redirect, or a
// protocol-v2 packfile-uris section that has git fetch a URI the remote
// chose. The guard here routes every connect git makes over http, https,
// ftp or ftps through a loopback CONNECT proxy that admits the single host
// the caller judged, resolves it at connect time through
// pkg/secure/httpdial and dials only the address that guard admits.
//
// ssh is outside its reach: git hands an ssh remote to the ssh client, which
// honours no proxy variable. Callers keep their pre-check for ssh, or refuse
// it.
package gitproxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	gitlib "github.com/iterion-cloud/iterion/pkg/git"
	"github.com/iterion-cloud/iterion/pkg/sandbox/netproxy"
	"github.com/iterion-cloud/iterion/pkg/secure/httpdial"
)

// ErrNumericHost is wrapped by the refusal of a host spelled as numbers that
// is not a canonical IP literal (0x7f.1, 127.1, 2130706433): curl reads such
// a name as the IPv4 address it spells, not as the name a lookup judged.
var ErrNumericHost = errors.New("gitproxy: a host spelled as numbers is read as an IPv4 address")

// CheckHost refuses a host whose every label is decimal digits or 0x-hex
// unless it is a canonical IP literal (a trailing dot makes it a name). A
// DNS name never ends in a numeric label, so the refusal costs no real host.
func CheckHost(host string) error {
	if host == "" || net.ParseIP(host) != nil {
		return nil
	}
	for _, label := range strings.Split(strings.TrimSuffix(host, "."), ".") {
		if !numericLabel(label) {
			return nil
		}
	}
	return fmt.Errorf("%w: %q", ErrNumericHost, host)
}

// numericLabel reports whether label is decimal digits, or 0x followed by
// hex digits.
func numericLabel(label string) bool {
	digits, hex := label, false
	if len(label) >= 2 && label[0] == '0' && (label[1] == 'x' || label[1] == 'X') {
		digits, hex = label[2:], true
	}
	if digits == "" {
		return hex
	}
	for _, r := range digits {
		switch {
		case r >= '0' && r <= '9':
		case hex && (r >= 'a' && r <= 'f' || r >= 'A' && r <= 'F'):
		default:
			return false
		}
	}
	return true
}

// Resolve judges host for a git connect and returns the first address it
// admits (ResolveAll).
func Resolve(ctx context.Context, res httpdial.HostResolver, host string, strict bool) (net.IP, error) {
	ips, err := ResolveAll(ctx, res, host, strict)
	if err != nil {
		return nil, err
	}
	return ips[0], nil
}

// ResolveAll judges host for a git connect: CheckHost and httpdial.CheckHost
// (the refusals made before any lookup, which name the host as given), then
// httpdial.ResolvePublicHostsWith (strict: public unicast only), which
// returns every address of the answer, in its order, once all of them pass.
// A refusal of a name's answer names the host alone, never the address it
// resolved to: the proxy answers a refused connect with this text, and git
// hands it on to whoever named the host. A refusal that the address is not
// public wraps
// httpdial.ErrNotPublic; any other refusal of an answer (an
// IPv4-compatible address, refused at every strictness) does not. A lookup
// failure is reported without the DNS server's or this host's address: it
// says the name does not resolve, or that the lookup failed. A nil res is
// the system resolver.
func ResolveAll(ctx context.Context, res httpdial.HostResolver, host string, strict bool) ([]net.IP, error) {
	if err := CheckHost(host); err != nil {
		return nil, err
	}
	if err := httpdial.CheckHost(host, strict); err != nil {
		return nil, err
	}
	if res == nil {
		res = net.DefaultResolver
	}
	ips, err := httpdial.ResolvePublicHostsWith(ctx, res, host, strict)
	if err == nil {
		return ips, nil
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		if dnsErr.IsNotFound {
			return nil, fmt.Errorf("gitproxy: host %q does not resolve", host)
		}
		return nil, fmt.Errorf("gitproxy: host %q: lookup failed", host)
	}
	if net.ParseIP(host) != nil {
		return nil, err
	}
	if errors.Is(err, httpdial.ErrNotPublic) {
		return nil, fmt.Errorf("gitproxy: host %q is not a public destination: %w", host, httpdial.ErrNotPublic)
	}
	return nil, fmt.Errorf("gitproxy: host %q resolves to no address the guard admits", host)
}

// ParseHTTP reads an http(s) remote URL for the guard: the host is the one
// the guard judges and the proxy admits, lower-cased and without its
// trailing dot, an IP literal in its canonical form (curl names the proxy
// an IPv6 literal that way, whatever its spelling in the URL), and the
// returned URL carries exactly that host, so curl names the proxy the host
// that was judged. A non-ASCII host is refused
// (curl would connect to its punycode form, which no one judged), and so is
// an IPv6 zone.
func ParseHTTP(raw string) (*url.URL, string, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, "", err
	}
	host := u.Hostname()
	if host == "" {
		return nil, "", fmt.Errorf("gitproxy: %q names no host", raw)
	}
	for _, r := range host {
		if r > 0x7e || r == '%' {
			return nil, "", fmt.Errorf("gitproxy: host %q must be ASCII (punycode for an internationalised name) and carry no zone", host)
		}
	}
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	if ip, err := netip.ParseAddr(host); err == nil {
		host = ip.String()
	}
	switch {
	case u.Port() != "":
		u.Host = net.JoinHostPort(host, u.Port())
	case strings.Contains(host, ":"):
		u.Host = "[" + host + "]"
	default:
		u.Host = host
	}
	return u, host, nil
}

// Options configures the proxy Start serves.
type Options struct {
	// Strict admits only a public unicast address at connect time
	// (httpdial.ResolvePublicHost). False is an operator's escape hatch for
	// a forge on a private network: the dial then takes the addresses the
	// name resolves to, whatever their range.
	Strict bool
	// Resolver answers the connect-time lookup. Nil is the system resolver.
	Resolver httpdial.HostResolver
}

// Start serves a loopback CONNECT proxy whose allowlist holds host alone and
// whose every dial goes to an address ResolveAll admits for the requested
// host, judged at the moment of the connect: a DNS answer that changes
// after the caller's pre-check meets the same guard again. The addresses
// are tried in the answer's order until one connects (a dual-stack name
// whose first address is unreachable from this host still connects), and a
// dial that connects to none reports the first address's failure, as
// net.Dialer does for a name. A request for any
// other host, a redirect target or a packfile URI included, is refused
// 403. The proxy requires the token its endpoint carries, so no other
// process rides its allowlist. host must be a DNS name or an IP literal
// (no wildcard, no rule syntax).
func Start(host string, opts Options) (endpoint string, shutdown func(), err error) {
	if !plainHost(host) {
		return "", nil, fmt.Errorf("gitproxy: %q is not a host name or an IP literal", host)
	}
	policy, err := netproxy.Compile(netproxy.ModeAllowlist, []string{host})
	if err != nil {
		return "", nil, fmt.Errorf("gitproxy: compile policy for %q: %w", host, err)
	}
	token, err := netproxy.NewToken()
	if err != nil {
		return "", nil, fmt.Errorf("gitproxy: mint token: %w", err)
	}
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	proxy, err := netproxy.New(netproxy.Options{
		Policy: policy,
		Token:  token,
		Dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
			h, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			ips, err := ResolveAll(ctx, opts.Resolver, h, opts.Strict)
			if err != nil {
				return nil, err
			}
			var first error
			for _, ip := range ips {
				conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
				if err == nil {
					return &addressFreeConn{Conn: conn, target: addr}, nil
				}
				if first == nil {
					first = err
				}
				if ctx.Err() != nil {
					break
				}
			}
			return nil, &connError{op: "connect to", target: addr, err: addressFree(first)}
		},
	})
	if err != nil {
		return "", nil, fmt.Errorf("gitproxy: %w", err)
	}
	if err := proxy.Start("127.0.0.1:0"); err != nil {
		return "", nil, fmt.Errorf("gitproxy: %w", err)
	}
	shutdown = func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = proxy.Shutdown(ctx)
	}
	return proxy.Endpoint("127.0.0.1"), shutdown, nil
}

// connError is a failed connect, read or write of the proxy's upstream
// connection, naming the target as the caller named it (host and port) and
// the system error alone. The proxy answers a plain-http request whose
// upstream fails with this text, and git prints it to whoever named the
// host: neither the address the name resolved to nor this host's own socket
// address may reach it.
type connError struct {
	op     string
	target string
	err    error
}

func (e *connError) Error() string {
	return "gitproxy: " + e.op + " " + e.target + ": " + e.err.Error()
}

func (e *connError) Unwrap() error { return e.err }

// Timeout reports whether the failure was a timeout, as the error it
// replaces did.
func (e *connError) Timeout() bool { return errors.Is(e.err, os.ErrDeadlineExceeded) }

// Temporary is false: a failed connect, read or write is not retried.
func (e *connError) Temporary() bool { return false }

// errConnFailed stands for a failure that carries no system error.
var errConnFailed = errors.New("connection failed")

// addressFree reduces a network error to the part that carries no address:
// the system error (connection refused, reset, network unreachable), a
// deadline, a closed connection or the context's end.
func addressFree(err error) error {
	var errno syscall.Errno
	switch {
	case errors.As(err, &errno):
		return errno
	case errors.Is(err, os.ErrDeadlineExceeded):
		return os.ErrDeadlineExceeded
	case errors.Is(err, net.ErrClosed):
		return net.ErrClosed
	case errors.Is(err, context.Canceled):
		return context.Canceled
	case errors.Is(err, context.DeadlineExceeded):
		// A connect that outlives its context reports a timeout, as the
		// error it replaces did.
		return os.ErrDeadlineExceeded
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return os.ErrDeadlineExceeded
	}
	return errConnFailed
}

// addressFreeConn is an upstream connection whose Read and Write errors are
// connErrors. io.EOF stays io.EOF: it is the end of the stream, not a
// failure.
type addressFreeConn struct {
	net.Conn
	target string
}

func (c *addressFreeConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	if err != nil && err != io.EOF {
		err = &connError{op: "read from", target: c.target, err: addressFree(err)}
	}
	return n, err
}

func (c *addressFreeConn) Write(b []byte) (int, error) {
	n, err := c.Conn.Write(b)
	if err != nil {
		err = &connError{op: "write to", target: c.target, err: addressFree(err)}
	}
	return n, err
}

// plainHost reports whether host is an IP literal or a name of letters,
// digits, hyphens, underscores and dots: nothing the allowlist would read as
// a pattern.
func plainHost(host string) bool {
	if net.ParseIP(host) != nil {
		return true
	}
	if host == "" {
		return false
	}
	for _, r := range host {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
		default:
			return false
		}
	}
	return true
}

// HostIsolation returns the environment entries that keep a git subprocess,
// and every helper it forks, off this host's own git configuration and
// credentials, and a cleanup that removes the HOME it creates. HOME (and
// XDG_CONFIG_HOME under it) is a new empty directory, so no .netrc or git
// config of the server's user is read through it; no git config of this
// host applies, neither the global or system file nor config handed through
// the environment (GIT_CONFIG_COUNT and GIT_CONFIG_PARAMETERS, see
// gitlib.NoHostConfigEnv): no credential helper, extra header, proxy or URL
// rewrite of the host; no terminal prompt is opened; and GIT_ASKPASS and
// SSH_ASKPASS are set empty, which git reads as "no askpass program"
// without falling back to core.askPass, so no askpass program the server's
// environment names runs. The ssh client is not covered: OpenSSH reads its
// user config and keys from the home directory of the user's passwd entry,
// not from HOME, so an ssh remote still meets the server user's ssh setup;
// a caller that reaches a host someone else names keeps to http(s). A
// caller that supplies its own credential appends its GIT_ASKPASS or its
// GIT_CONFIG_COUNT list after these entries, numbered from 0. Appended
// after the inherited environment, they win.
func HostIsolation() (env []string, cleanup func(), err error) {
	home, err := os.MkdirTemp("", "iterion-git-home-")
	if err != nil {
		return nil, nil, fmt.Errorf("gitproxy: create an empty HOME for git: %w", err)
	}
	env = append([]string{
		"HOME=" + home,
		"XDG_CONFIG_HOME=" + filepath.Join(home, ".config"),
		"GIT_TERMINAL_PROMPT=0",
		"GIT_ASKPASS=",
		"SSH_ASKPASS=",
	}, gitlib.NoHostConfigEnv()...)
	return env, func() { _ = os.RemoveAll(home) }, nil
}

// Env is the environment that routes a git subprocess, and every helper it
// forks (git-remote-https, git http-fetch), through the proxy at endpoint:
// the http, https, ftp and catch-all proxy variables in both spellings (git
// reads the lowercase ones first, curl either), and NO_PROXY cleared so no
// inherited exclusion lets a host past the proxy. Appended after the
// inherited environment, these entries win.
func Env(endpoint string) []string {
	var env []string
	for _, k := range []string{"https_proxy", "http_proxy", "ftp_proxy", "all_proxy"} {
		env = append(env, k+"="+endpoint, strings.ToUpper(k)+"="+endpoint)
	}
	return append(env, "NO_PROXY=", "no_proxy=")
}
