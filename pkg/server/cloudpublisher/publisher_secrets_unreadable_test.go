package cloudpublisher

import (
	"context"
	"crypto/rand"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/backend/model"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/runview"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// boundTokenWorld is a bot whose binding maps a name to a stored secret,
// beside the team's broader secret of that name. The run was published with
// the team's token whenever the bound secret could not be read — a store
// blip, a replica on an older key ring: the operator's binding replaced in
// silence, its egress narrowing lost (#3857). The resolver ends the name at
// the binding (pkg/secrets), and this is the publisher's half, for a declared
// workflow secret (deploy_token) and for the clone credential the server
// resolves itself (forge_token).
type boundTokenWorld struct {
	p     *Publisher
	gs    *flakyGetSecrets
	wf    *ir.Workflow
	run   *secrets.MemoryRunSecretsStore
	ctx   context.Context
	team  string
	name  string
	clone cloneTarget
}

// boundDeclaredName is the declared workflow secret the declared-name world
// binds: not a clone credential name, which no workflow declares.
const boundDeclaredName = "deploy_token"

// newBoundTokenWorld binds name for the bot. A clone credential name is
// resolved for a read-only run on a GitHub repository, whose workflow
// declares nothing; any other name is declared by the workflow (optional or
// not) and the run names no repository.
func newBoundTokenWorld(t *testing.T, name, boundSecretID string, optional bool) *boundTokenWorld {
	t.Helper()
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	sealer, err := secrets.NewKeyRingSealer(map[string][]byte{"default": key}, "default")
	if err != nil {
		t.Fatal(err)
	}
	mem := secrets.NewMemoryGenericSecretStore()
	put := func(name, value string) string {
		id := secrets.NewGenericSecretID()
		sealed, err := secrets.SealGenericSecret(sealer, id, []byte(value))
		if err != nil {
			t.Fatal(err)
		}
		if err := mem.Create(context.Background(), secrets.GenericSecret{ID: id, ScopeTeamID: "team", Name: name, SealedSecret: sealed, CreatedAt: time.Now().UTC()}); err != nil {
			t.Fatal(err)
		}
		return id
	}
	if boundSecretID == "" {
		boundSecretID = put("org_"+name, "bot-bound-token")
	}
	put(name, "team-broad-pat")
	bindings := secrets.NewMemoryBotSecretBindingStore()
	b := secrets.BotSecretBinding{ID: "b1", TenantID: "team", BotID: "review-pr", SecretID: boundSecretID, SecretNameForWorkflow: name, AllowedHosts: []string{"github.com"}}
	b.CreatedAt = time.Now()
	if err := bindings.Create(context.Background(), b); err != nil {
		t.Fatal(err)
	}
	run := secrets.NewMemoryRunSecretsStore()
	gs := &flakyGetSecrets{GenericSecretStore: mem}
	p := admitRunForgeSecrets(&Publisher{genericSecrets: gs, botBindings: bindings, runSecrets: run, sealer: sealer})
	p.SetCloneCredentialBinder(func(context.Context, CloneCredentialRequest) ([]string, error) {
		return []string{"https://github.com"}, nil
	})
	w := &boundTokenWorld{
		p:    p,
		gs:   gs,
		wf:   &ir.Workflow{Secrets: map[string]*ir.Secret{name: {As: "file", Optional: optional}}},
		run:  run,
		ctx:  store.WithTenant(context.Background(), "team"),
		team: "team",
		name: name,
	}
	if slices.Contains(secrets.CloneCredentialNames, name) {
		w.wf = &ir.Workflow{}
		w.clone = cloneTarget{repoURL: "https://github.com/acme/widgets.git", forgeProvider: "github", gitPush: &store.RunGitPush{Mode: "none"}}
	}
	return w
}

// resolve seals the run's credentials. When it answers no error, sealed
// opens the bundle and answers the token it carries under the world's name
// — its clone credential for a clone credential name, its generic secret
// otherwise — "" when it carries none.
func (w *boundTokenWorld) resolve(t *testing.T) (func() string, error) {
	t.Helper()
	creds, err := w.p.resolveAndSealCredentials(w.ctx, "run-1", "", w.team, "webhook:user", "review-pr", "", w.wf, nil, nil, model.RouteView{Workflow: w.wf}, nil, store.RunTrustDefault, nil, nil, nil, boundaryDerived, w.clone)
	if err != nil {
		return nil, err
	}
	return func() string {
		rec, err := w.run.Get(w.ctx, creds.secretsRef)
		if err != nil {
			t.Fatalf("RunSecrets.Get: %v", err)
		}
		bundle, err := secrets.OpenRunBundle(mustDEKSealer(t, creds.dek), rec.TenantID, "", "run-1", rec.KeyID, rec.SealedBundle)
		if err != nil {
			t.Fatalf("OpenRunBundle: %v", err)
		}
		if w.clone.repoURL != "" {
			if bundle.CloneCredential == nil || bundle.CloneCredential.Name != w.name {
				return ""
			}
			return bundle.CloneCredential.Token
		}
		return bundle.GenericSecrets[w.name]
	}, nil
}

// A bound secret the store cannot read is never replaced by the team's
// secret of the same name: the run is refused — a required name and an
// optional one alike — and refused as a read that may succeed again, not as
// a secret that resolves to nothing (an automatic resume is retried). Once
// the read answers, the run goes with the bound token. Red when the team's
// token is sealed, or when the run goes without its optional name.
func TestResolveAndSealCredentials_AnUnreadableBoundSecretIsNeverReplacedByTheTeams(t *testing.T) {
	for _, tc := range []struct {
		name     string
		secret   string
		optional bool
	}{
		{"a required declared name", boundDeclaredName, false},
		{"an optional declared name", boundDeclaredName, true},
		{"the clone credential of a read-only run", "forge_token", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newBoundTokenWorld(t, tc.secret, "", tc.optional)
			w.gs.failing = true
			_, err := w.resolve(t)
			if err == nil {
				t.Fatal("the run's credentials were sealed although its bound secret could not be read")
			}
			for _, want := range []string{tc.secret, "could not be read"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("refusal %q does not say %q", err, want)
				}
			}
			if errors.Is(err, secrets.ErrRequiredSecretUnresolved) || runview.ResumeNeedsOperator(err) {
				t.Fatalf("refused as a secret that resolves to nothing (%v): the read may succeed again, so an automatic resume must be retried", err)
			}
			w.gs.failing = false
			sealed, err := w.resolve(t)
			if err != nil {
				t.Fatalf("the read answers again and the run is still refused: %v", err)
			}
			if got := sealed(); got != "bot-bound-token" {
				t.Fatalf("%s sealed as %q, want the bound token", tc.secret, got)
			}
		})
	}
}

// A binding whose secret is deleted is no unreadable candidate: the team's
// secret of the name answers, as the precedence documents. Red when the
// refusal widens to dangling bindings.
func TestResolveAndSealCredentials_ADanglingBindingStillFallsThroughToTheTeams(t *testing.T) {
	for _, name := range []string{boundDeclaredName, "forge_token"} {
		t.Run(name, func(t *testing.T) {
			w := newBoundTokenWorld(t, name, "ghost", false)
			sealed, err := w.resolve(t)
			if err != nil {
				t.Fatalf("a dangling binding refused the run: %v", err)
			}
			if got := sealed(); got != "team-broad-pat" {
				t.Fatalf("%s sealed as %q, want the team's secret past the dangling binding", name, got)
			}
		})
	}
}
