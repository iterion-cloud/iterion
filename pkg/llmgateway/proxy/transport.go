package proxy

import (
	"context"
	"fmt"
	"net"
	"net/http"

	"github.com/iterion-cloud/iterion/pkg/secure/httpdial"
)

// Transport reaches the providers, at a private address only if allowPrivate is
// set. Its bounds are on what it keeps of one answer before the gateway reads it:
// a provider can send faster than a client reads.
func Transport(allowPrivate bool) *http.Transport {
	t := httpdial.SafeTransport(!allowPrivate)
	if allowPrivate {
		t.DialContext = dialPrivate
	}
	// A model may think for minutes before its first byte; the call's own time
	// bounds it. A compressed stream would arrive in blocks.
	t.ResponseHeaderTimeout = 0
	t.DisableCompression = true
	t.MaxIdleConnsPerHost = 64
	t.MaxResponseHeaderBytes = 64 << 10
	t.HTTP2 = &http.HTTP2Config{MaxReceiveBufferPerStream: 256 << 10}
	return t
}

// dialPrivate reaches any address but where a cloud serves its metadata, since the
// call carries the provider's key. It judges the address a name resolved to, and
// dials that one.
func dialPrivate(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	ip, err := httpdial.ResolvePublicHost(ctx, host, false)
	if err != nil {
		return nil, err
	}
	if httpdial.IsMetadata(ip) || ip.IsMulticast() || ip.IsUnspecified() {
		return nil, fmt.Errorf("proxy: %s is at %s, where no provider is", host, ip)
	}
	return httpdial.PlainDialer().DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
}
