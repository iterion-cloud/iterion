package marketplace

import (
	"context"
	"errors"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/secure/gitproxy"
	"github.com/iterion-cloud/iterion/pkg/secure/httpdial"
)

// loopbackCanary counts the TCP connections a loopback listener accepts.
func loopbackCanary(t *testing.T) (port string, conns *atomic.Int32) {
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
			_ = c.Close()
		}
	}()
	_, port, _ = net.SplitHostPort(l.Addr().String())
	return port, conns
}

// A submitter's repository on the server's own network is refused before
// git runs: the loopback service receives no connection.
func TestInspectRemoteSource_RefusesALoopbackOrigin(t *testing.T) {
	t.Setenv(gitproxy.UntrustedCloneAllowPrivateEnv, "")
	port, conns := loopbackCanary(t)
	for _, tc := range []struct {
		src  string
		want error
	}{
		{"https://127.0.0.1:" + port + "/x.git", httpdial.ErrNotPublic},
		{"https://localhost:" + port + "/x.git", httpdial.ErrNotPublic},
		{"https://0x7f.1:" + port + "/x.git", gitproxy.ErrNumericHost},
	} {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		_, err := InspectRemoteSource(ctx, tc.src, "", "")
		cancel()
		if !errors.Is(err, tc.want) {
			t.Errorf("%s: err = %v, want a refusal wrapping %v", tc.src, err, tc.want)
		}
	}
	if n := conns.Load(); n != 0 {
		t.Fatalf("the loopback service received %d connection(s)", n)
	}
}

// A submitter's source is fetched over https only: the ssh forms, which the
// connect-time guard does not cover, are refused before git runs.
func TestInspectRemoteSource_RefusesAnSSHSource(t *testing.T) {
	for _, src := range []string{"ssh://git@example.com/x.git", "git@example.com:x.git"} {
		_, err := InspectRemoteSource(context.Background(), src, "", "")
		if !errors.Is(err, gitproxy.ErrHTTPSOnly) {
			t.Errorf("%s: err = %v, want a refusal wrapping gitproxy.ErrHTTPSOnly", src, err)
		}
	}
}
