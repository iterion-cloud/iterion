package pluginsource

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"sync/atomic"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/secure/gitproxy/gitproxytest"
)

// A fetch never follows a redirect: the read credential was checked against
// the source's own origin, and git answers a redirected auth challenge with
// it. The redirect target records every request it receives; it must
// receive none. The source is named through the resolver seam and admitted
// by the private-host hatch (both servers are on loopback), and it must be
// reached: a fetch the host guard refused would prove nothing here. The
// target sits on the source's own host name, so the fetch's proxy admits it
// and the redirect rule alone keeps git off it.
func TestFetch_DoesNotFollowARedirectToAnotherOrigin(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	t.Setenv(AllowPrivateHostsEnv, "1")
	noProxy(t)
	var reached, asked atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached.Add(1)
		w.Header().Set("WWW-Authenticate", `Basic realm="target"`)
		http.Error(w, "auth", http.StatusUnauthorized)
	}))
	defer target.Close()
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		http.Redirect(w, r, "http://git.redirect.test:"+port(t, target)+r.URL.RequestURI(), http.StatusFound)
	}))
	defer source.Close()

	f := &Fetcher{
		CacheDir:      t.TempDir(),
		CredentialFor: func(context.Context, PluginSource) (string, error) { return "read-token", nil },
		resolver:      gitproxytest.Resolver{"git.redirect.test": "127.0.0.1"},
	}
	_, err := f.Fetch(t.Context(), PluginSource{TenantID: "t1", Name: "p", GitURL: "http://git.redirect.test:" + port(t, source) + "/p.git", Ref: "v1.0.0", SecretID: "sec"})
	if err == nil {
		t.Fatal("the fetch of a redirecting source succeeded")
	}
	if asked.Load() == 0 {
		t.Fatalf("the source was never reached (%v): the redirect went untested", err)
	}
	if n := reached.Load(); n != 0 {
		t.Fatalf("the redirect target received %d request(s): git followed the source's redirect", n)
	}
}
