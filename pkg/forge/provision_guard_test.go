package forge

import (
	"context"
	"errors"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/auth"
)

// A fresh runtime installation token is a reversible provider effect. A
// replacement that never became durable can only revoke its own mint.
type runtimeStanding struct {
	ProvisionAuthority
	before, after error
	revoked       int
}

func (a *runtimeStanding) Check(context.Context, Connection, RepoIntegration) error {
	return a.before
}
func (a *runtimeStanding) Write(ctx context.Context, _ Connection, _ RepoIntegration, phase ProvisionPhase, fn func(context.Context) error) error {
	if phase != NarrowRuntime {
		return errors.New("wrong phase")
	}
	if a.after != nil {
		return a.after
	}
	return fn(ctx)
}
func (a *runtimeStanding) RevokeRuntime(_ context.Context, c Connection, token string) error {
	if token != "fresh" || c.ID != "connection" {
		return errors.New("wrong mint")
	}
	a.revoked++
	return nil
}

func TestProvisionRuntimeStanding(t *testing.T) {
	for _, name := range []string{"before", "after", "uncertain"} {
		t.Run(name, func(t *testing.T) {
			o, _, _ := newTestOrch(t)
			a := new(runtimeStanding)
			mints := 0
			o.GitHubAppMinter = func(context.Context, Connection) (RefreshedToken, error) {
				mints++
				return RefreshedToken{AccessToken: "fresh"}, nil
			}
			switch name {
			case "before":
				a.before = auth.ErrSessionRevoked
			case "after":
				a.after = auth.ErrSessionRevoked
			case "uncertain":
				a.after = auth.ErrCredentialNotDurable
			}
			conn := Connection{ID: "connection", Kind: KindGitHubApp, ManagedSecretID: "runtime"}
			o.narrowAfterProvision(t.Context(), &conn, RepoIntegration{}, provisionGuard{a})
			if name == "before" && mints != 0 || name != "before" && mints != 1 {
				t.Fatal("wrong number of mints")
			}
			if name == "after" && a.revoked != 1 || name != "after" && a.revoked != 0 {
				t.Fatal("wrong number of reversals")
			}
		})
	}
}
