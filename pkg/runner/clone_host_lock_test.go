package runner

import (
	"context"
	"errors"
	"testing"

	"github.com/SocialGouv/iterion/pkg/queue"
	"github.com/SocialGouv/iterion/pkg/secrets"
)

// cloneCredCtxLocked carries forge_token with the sealed host lock hosts.
func cloneCredCtxLocked(hosts ...string) context.Context {
	return secrets.WithCredentials(context.Background(), secrets.Credentials{
		Generic:      map[string]string{"forge_token": cloneCredTestToken},
		GenericHosts: map[string][]string{"forge_token": hosts},
	})
}

// The repository URL comes from the launch (a trigger event, a connector
// payload, a webhook body): a clone credential whose sealed host lock does
// not cover that URL's host is refused before git presents it, on every
// transport, with nothing spent. The control on the same stand-in forge —
// a lock that covers its host — reaches it, so the refused case's zero is a
// measurement.
func TestACloneOutsideTheCredentialHostLockIsRefusedBeforeTheClone(t *testing.T) {
	for _, transport := range []string{"https", "ssh"} {
		t.Run(transport+"/outside the lock: refused", func(t *testing.T) {
			forge := newStandInForge(t)
			r, _ := forgeRunner(t)
			msg := &queue.RunMessage{RunID: cloneGateRunID, RepoURL: forge.url(transport), RepoSHA: "main"}
			_, _, err := r.prepareRepoWorkspace(cloneCredCtxLocked("gitlab.real.example"), cloneCredWorkflow(), msg)
			if !errors.Is(err, ErrCloneHostOutsideCredentialLock) {
				t.Fatalf("prepareRepoWorkspace = %v, want ErrCloneHostOutsideCredentialLock", err)
			}
			if n := forge.attempts(t); n != 0 {
				t.Fatalf("the refused clone reached the forge %d time(s) over %s", n, transport)
			}
		})
		t.Run(transport+"/inside the lock: reaches the forge", func(t *testing.T) {
			forge := newStandInForge(t)
			r, _ := forgeRunner(t)
			msg := &queue.RunMessage{RunID: cloneGateRunID, RepoURL: forge.url(transport), RepoSHA: "main"}
			_, _, err := r.prepareRepoWorkspace(cloneCredCtxLocked("gitlab.real.example", "127.0.0.1"), cloneCredWorkflow(), msg)
			if errors.Is(err, ErrCloneHostOutsideCredentialLock) {
				t.Fatalf("a lock covering the forge's host refused the clone: %v", err)
			}
			if n := forge.attempts(t); n == 0 {
				t.Fatalf("the clone inside the lock never reached the stand-in forge over %s (err = %v)", transport, err)
			}
		})
	}
}
