package pluginsource

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"sync/atomic"
	"testing"
)

// A fetch never follows a redirect: the read credential was checked against
// the source's own origin, and git answers a redirected auth challenge with
// it. The redirect target records every request it receives; it must
// receive none.
func TestFetch_DoesNotFollowARedirectToAnotherOrigin(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	var reached atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached.Add(1)
		w.Header().Set("WWW-Authenticate", `Basic realm="target"`)
		http.Error(w, "auth", http.StatusUnauthorized)
	}))
	defer target.Close()
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+r.URL.RequestURI(), http.StatusFound)
	}))
	defer source.Close()

	f := &Fetcher{
		CacheDir:      t.TempDir(),
		CredentialFor: func(context.Context, PluginSource) (string, error) { return "read-token", nil },
	}
	_, err := f.Fetch(t.Context(), PluginSource{TenantID: "t1", Name: "p", GitURL: source.URL + "/p.git", Ref: "v1.0.0", SecretID: "sec"})
	if err == nil {
		t.Fatal("the fetch of a redirecting source succeeded")
	}
	if n := reached.Load(); n != 0 {
		t.Fatalf("the redirect target received %d request(s): git followed the source's redirect", n)
	}
}
