// Package gitproxytest holds the test doubles the tests of pkg/secure/gitproxy
// and of its callers share: a resolver answering fixed names, a resolver
// failing every lookup, a resolver whose answer changes from one lookup to
// the next, and a loopback canary counting the connections it receives.
// Imported by tests only.
package gitproxytest

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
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
