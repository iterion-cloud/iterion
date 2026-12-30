package proxy

import (
	"context"
	"errors"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/secure/httpdial"
)

// What a provider can make this process keep is bounded where the driver of the
// protocol keeps it.
func TestTheTransportKeepsLittle(t *testing.T) {
	tr := Transport(false)
	if tr.MaxResponseHeaderBytes == 0 || tr.MaxResponseHeaderBytes > 1<<20 {
		t.Errorf("the headers of an answer may take %d bytes", tr.MaxResponseHeaderBytes)
	}
	if tr.HTTP2 == nil || tr.HTTP2.MaxReceiveBufferPerStream == 0 || tr.HTTP2.MaxReceiveBufferPerStream > 1<<20 {
		t.Errorf("an unread stream may take %+v", tr.HTTP2)
	}
	if tr.Proxy != nil || !tr.DisableCompression || tr.ResponseHeaderTimeout != 0 {
		t.Error("the transport follows a proxy, compresses, or gives up on a model that thinks")
	}
}

// A provider in the same network is reached, and never what a cloud serves on the
// link, whatever name leads there.
func TestTheTransportNeverReachesTheLink(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	dial := func(private bool, addr string) error {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		c, err := Transport(private).DialContext(ctx, "tcp", addr)
		if err == nil {
			_ = c.Close()
		}
		return err
	}
	if err := dial(true, l.Addr().String()); err != nil {
		t.Errorf("a private provider: %v", err)
	}
	if err := dial(false, l.Addr().String()); !errors.Is(err, httpdial.ErrNotPublic) {
		t.Errorf("a private provider nobody allowed: %v", err)
	}
	for _, addr := range []string{"169.254.169.254:80", "[::ffff:169.254.169.254]:80", "[fe80::1]:80", "[fd00:ec2::254]:80", "[64:ff9b::a9fe:a9fe]:80", "100.100.100.200:80", "192.0.0.192:80", "[fd00:42::42]:80", "224.0.0.1:80", "0.0.0.0:80", "[::]:80"} {
		if err := dial(true, addr); err == nil || !strings.Contains(err.Error(), "where no provider is") {
			t.Errorf("%s: %v", addr, err)
		}
	}
}
