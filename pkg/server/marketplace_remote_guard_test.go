package server

import (
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/marketplace"
	"github.com/iterion-cloud/iterion/pkg/secure/gitproxy"
)

// mpLoopbackCanary counts the TCP connections a loopback listener accepts:
// a service of the server's own network.
func mpLoopbackCanary(t *testing.T) (port string, conns *atomic.Int32) {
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

// mpClearProxies keeps the server's connects direct, whatever proxy the
// test's environment names, so a connect the guard let through would reach
// the canary.
func mpClearProxies(t *testing.T) {
	t.Helper()
	for _, k := range []string{"http_proxy", "HTTP_PROXY", "https_proxy", "HTTPS_PROXY", "all_proxy", "ALL_PROXY"} {
		t.Setenv(k, "")
	}
	t.Setenv(gitproxy.UntrustedCloneAllowPrivateEnv, "")
}

// A cloud submitter's repository on the server's own network is refused
// before git runs: the submit answers 400 and the loopback service receives
// no connection.
func TestMarketplace_CloudSubmitRefusesALoopbackRepository(t *testing.T) {
	mpClearProxies(t)
	port, conns := mpLoopbackCanary(t)
	srv := newCloudMarketplaceServer(t)
	srv.marketplaceInspect = nil // production: chosen by mode
	user := &auth.Identity{UserID: "u-plain", TeamID: "orgX"}
	rec := doAs(t, srv, user, http.MethodPost, "/api/v1/marketplace/submit",
		`{"repo_url":"https://127.0.0.1:`+port+`/x.git","scope":"public"}`)
	if n := conns.Load(); n != 0 {
		t.Fatalf("the loopback service received %d connection(s)", n)
	}
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "not a public destination") {
		t.Fatalf("submit = %d %s, want 400 refusing a non-public destination", rec.Code, rec.Body.String())
	}
}

// The cloud download re-clones a stored entry's RepoURL through the same
// guard: an entry naming the server's own network is never reached.
func TestMarketplace_CloudDownloadRefusesALoopbackRepository(t *testing.T) {
	mpClearProxies(t)
	port, conns := mpLoopbackCanary(t)
	srv := newCloudMarketplaceServer(t)
	user := &auth.Identity{UserID: "u-plain", TeamID: "orgX"}
	if err := srv.marketplace.Upsert(t.Context(), marketplace.Entry{
		Slug:        "guardplug-" + port,
		Kind:        marketplace.KindPlugin,
		Name:        "guardplug",
		RepoURL:     "https://127.0.0.1:" + port + "/x.git",
		Source:      marketplace.SourceGit,
		Status:      marketplace.StatusPending,
		Scope:       marketplace.ScopePublic,
		SubmittedBy: "u-plain",
	}); err != nil {
		t.Fatal(err)
	}
	rec := doAs(t, srv, user, http.MethodGet, "/api/v1/marketplace/bots/guardplug-"+port+"/download", "")
	if rec.Code == http.StatusOK {
		t.Fatalf("download = 200, want a refusal: %s", rec.Body.String())
	}
	if n := conns.Load(); n != 0 {
		t.Fatalf("the loopback service received %d connection(s)", n)
	}
}
