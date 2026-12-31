package runner

import (
	"context"
	"errors"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/queue"
	"github.com/iterion-cloud/iterion/pkg/secrets"
)

// cloneCredCtxLocked carries a forge_token clone credential bound to the
// exact origins.
func cloneCredCtxLocked(origins ...string) context.Context {
	return secrets.WithCredentials(context.Background(), secrets.Credentials{
		Clone: &secrets.CloneCredential{Name: "forge_token", Token: cloneCredTestToken, Origins: origins},
	})
}

// The repository URL comes from the launch (a trigger event, a connector
// payload, a webhook body): a clone credential whose bound origins do not
// include that URL's origin is refused before git presents it, with nothing
// spent — over ssh too, which has no origin a credential is presented to.
// The control on the same stand-in forge — an origin that covers it —
// reaches it, so the refused case's zero is a measurement.
func TestACloneOutsideTheCredentialHostLockIsRefusedBeforeTheClone(t *testing.T) {
	for _, transport := range []string{"https", "ssh"} {
		t.Run(transport+"/outside the origins: refused", func(t *testing.T) {
			forge := newStandInForge(t)
			r, _ := forgeRunner(t)
			msg := &queue.RunMessage{RunID: cloneGateRunID, RepoURL: forge.url(transport), RepoSHA: "main"}
			_, _, err := r.prepareRepoWorkspace(cloneCredCtxLocked("https://gitlab.real.example"), msg)
			if !errors.Is(err, ErrCloneHostOutsideCredentialLock) {
				t.Fatalf("prepareRepoWorkspace = %v, want ErrCloneHostOutsideCredentialLock", err)
			}
			if n := forge.attempts(t); n != 0 {
				t.Fatalf("the refused clone reached the forge %d time(s) over %s", n, transport)
			}
		})
	}
	t.Run("https/inside the origins: reaches the forge", func(t *testing.T) {
		forge := newStandInForge(t)
		r, _ := forgeRunner(t)
		msg := &queue.RunMessage{RunID: cloneGateRunID, RepoURL: forge.url("https"), RepoSHA: "main"}
		// The origin names the forge's exact host:port: the rule is
		// equality, so a bare 127.0.0.1 would not cover it.
		_, _, err := r.prepareRepoWorkspace(cloneCredCtxLocked("https://gitlab.real.example", "https://"+forge.ln.Addr().String()), msg)
		if errors.Is(err, ErrCloneHostOutsideCredentialLock) {
			t.Fatalf("an origin covering the forge refused the clone: %v", err)
		}
		if n := forge.attempts(t); n == 0 {
			t.Fatalf("the clone inside the origins never reached the stand-in forge (err = %v)", err)
		}
	})
}

// The origins are matched by exact scheme://host[:port] equality, the rule
// the server bound them by — never a parent domain, never port-blind: an
// origin https://git.example refuses a subdomain of it, another port of it
// and an ssh remote, before git runs, and admits git.example itself on its
// default port.
func TestTheCloneHostLockIsAnExactHostPortMatch(t *testing.T) {
	ctx := cloneCredCtxLocked("https://git.example")
	for _, repoURL := range []string{"https://x.git.example/o/r.git", "https://git.example:8443/o/r.git", "git@git.example:o/r.git"} {
		if err := refuseCloneOutsideCredentialHosts(ctx, repoURL); !errors.Is(err, ErrCloneHostOutsideCredentialLock) {
			t.Errorf("origin https://git.example, clone %s: err = %v, want ErrCloneHostOutsideCredentialLock", repoURL, err)
		}
	}
	for _, repoURL := range []string{"https://git.example/o/r.git", "https://GIT.example.:443/o/r.git"} {
		if err := refuseCloneOutsideCredentialHosts(ctx, repoURL); err != nil {
			t.Errorf("origin https://git.example, clone %s: err = %v, want admitted", repoURL, err)
		}
	}
}
