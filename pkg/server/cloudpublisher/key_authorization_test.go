package cloudpublisher

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/SocialGouv/iterion/pkg/auth"
	"github.com/SocialGouv/iterion/pkg/authz"
	"github.com/SocialGouv/iterion/pkg/backend/model"
	"github.com/SocialGouv/iterion/pkg/dsl/ir"
	"github.com/SocialGouv/iterion/pkg/queue"
	"github.com/SocialGouv/iterion/pkg/runview"
	"github.com/SocialGouv/iterion/pkg/secrets"
	"github.com/SocialGouv/iterion/pkg/store"
	"github.com/SocialGouv/iterion/pkg/usagecap"
)

type keyTestSettings struct {
	settings *authz.Settings
	err      error
}

func (s *keyTestSettings) Get(context.Context) (*authz.Settings, error) { return s.settings, s.err }

func TestKeyAuthorizationSealingPinsRestoreAndFreshSettings(t *testing.T) {
	for _, mode := range []string{"ordinary", "pin", "restore"} {
		t.Run(mode, func(t *testing.T) {
			p, _ := allowlistPublisher(t, secrets.ProviderAnthropic)
			ctx := store.WithTenant(context.Background(), "team1")
			rows, _ := p.apiKeys.ListByTeam(ctx, "team1", "")
			key := rows[0]
			policy := &keyTestSettings{settings: &authz.Settings{Overrides: map[string][]authz.Action{"member": {}}}}
			p.authorizationSettings = policy
			p.authorizationPrincipal = func(context.Context, string, string) (authz.Principal, error) {
				return authz.Principal{UserID: "bob", TenantID: "team1", Role: "member", Member: true}, nil
			}
			var pins map[string]string
			if mode == "pin" {
				pins = map[string]string{"anthropic": key.ID}
			}
			if mode == "restore" {
				recordRefusal(t, p.usageCaps, usagecap.TenantScope("team1"), key.Fingerprint)
			}
			resolve := func(run string) secrets.RunBundle {
				creds, err := p.resolveAndSealCredentials(ctx, run, "", "team1", "bob", "", "", nil, pins, nil, model.RouteView{}, nil, store.RunTrustDefault, nil, nil, nil, boundaryDerived)
				if err != nil {
					t.Fatal(err)
				}
				if creds.secretsRef == "" {
					return secrets.RunBundle{}
				}
				return sealedBundle(t, p, run, creds)
			}
			denied := resolve("denied")
			if len(denied.APIKeys) != 0 || len(denied.PinnedAPIKeys) != 0 {
				t.Fatal("unauthorized key sealed")
			}
			policy.settings = nil // Built-in member use is observed on the next attempt.
			allowed := resolve("allowed")
			if allowed.APIKeys[secrets.ProviderAnthropic] == "" && allowed.PinnedAPIKeys[secrets.ProviderAnthropic] == "" {
				t.Fatal("authorized key missing")
			}
			policy.settings = &authz.Settings{Overrides: map[string][]authz.Action{"member": {}}}
			denied = resolve("revoked")
			if len(denied.APIKeys) != 0 || len(denied.PinnedAPIKeys) != 0 {
				t.Fatal("new attempt reused revoked authorization")
			}
			preview, err := p.PreviewCredentials(ctx, previewSpec("team1", "bob"), nil)
			if err != nil {
				t.Fatal(err)
			}
			for _, c := range preview.Candidates {
				if c.Source == "api_key" && c.Selected {
					t.Fatal("preview offers denied key")
				}
			}
		})
	}
}

func TestKeyAuthorizationUnreadSettingsRefusesAdmission(t *testing.T) {
	p, _ := allowlistPublisher(t, secrets.ProviderAnthropic)
	p.authorizationSettings = &keyTestSettings{err: errors.New("offline")}
	_, err := p.resolveAndSealCredentials(context.Background(), "r", "", "team1", "bob", "", "", nil, nil, nil, model.RouteView{}, nil, store.RunTrustDefault, nil, nil, nil, boundaryDerived)
	if err == nil {
		t.Fatal("unread policy authorized admission")
	}
	_, err = p.PreviewCredentials(context.Background(), previewSpec("team1", "bob"), nil)
	if err == nil {
		t.Fatal("unread policy produced preview")
	}
}

func TestKeyAuthorizationOwnershipGrantAndMembership(t *testing.T) {
	ctx := store.WithTenant(context.Background(), "team1")
	base := secrets.NewMemoryApiKeyStore()
	if err := base.Create(ctx, secrets.ApiKey{ID: "k", ScopeTeamID: "team1", CreatedBy: "alice"}); err != nil {
		t.Fatal(err)
	}
	access := authz.Access{OwnerID: "alice", Grants: []authz.Grant{{UserID: "bob", Actions: []authz.Action{authz.KeyUse}}}}
	if _, err := base.UpdateAccess(ctx, "k", 1, access, "alice"); err != nil {
		t.Fatal(err)
	}
	policy, _ := (authz.Settings{Overrides: map[string][]authz.Action{"member": {}}}).Apply(authz.KeyPolicy())
	principal := authz.Principal{UserID: "bob", TenantID: "team1", Role: "member", Member: true}
	view := authorizedAPIKeys{ApiKeyStore: base, policy: policy, owner: "bob", team: "team1", principal: func(context.Context, string, string) (authz.Principal, error) { return principal, nil }}
	if _, err := view.Get(ctx, "k"); err != nil {
		t.Fatal("grant did not authorize", err)
	}
	principal.Member = false
	if _, err := view.Get(ctx, "k"); !errors.Is(err, secrets.ErrApiKeyNotFound) {
		t.Fatalf("departed member accessed: %v", err)
	}
	principal = authz.Principal{UserID: "alice", TenantID: "team1", Member: true, Role: "viewer"}
	if _, err := view.Get(ctx, "k"); err != nil {
		t.Fatal("owner denied", err)
	}
	principal.TenantID = "foreign"
	if _, err := view.Get(ctx, "k"); !errors.Is(err, secrets.ErrApiKeyNotFound) {
		t.Fatal("foreign principal accessed")
	}
}

// Different admission contexts share one Publisher, including its locks and
// detached-task tracking, but never share their authorization view.
func TestKeyAuthorizationConcurrentAdmissions(t *testing.T) {
	p, _ := allowlistPublisher(t, secrets.ProviderAnthropic)
	ctx := store.WithTenant(context.Background(), "team1")
	rows, _ := p.apiKeys.ListByTeam(ctx, "team1", "")
	if _, err := p.apiKeys.UpdateAccess(ctx, rows[0].ID, 1, authz.Access{OwnerID: "alice"}, "alice"); err != nil {
		t.Fatal(err)
	}
	p.authorizationSettings = &keyTestSettings{settings: &authz.Settings{Overrides: map[string][]authz.Action{"member": {}}}}
	p.authorizationPrincipal = func(_ context.Context, team, user string) (authz.Principal, error) {
		return authz.Principal{UserID: user, TenantID: team, Role: "member", Member: true}, nil
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			user := "alice"
			if i%2 == 1 {
				user = "bob"
			}
			run := fmt.Sprintf("concurrent-%d", i)
			creds, err := p.resolveAndSealCredentials(ctx, run, "", "team1", user, "", "", nil, nil, nil, model.RouteView{}, nil, store.RunTrustDefault, nil, nil, nil, boundaryDerived)
			if err != nil {
				t.Errorf("resolve: %v", err)
				return
			}
			present := false
			if creds.secretsRef != "" {
				bundle := sealedBundle(t, p, run, creds)
				present = bundle.APIKeys[secrets.ProviderAnthropic] != ""
			}
			if present != (user == "alice") {
				t.Errorf("crossed concurrent authorization for %s", user)
			}
			preview, err := p.PreviewCredentials(ctx, previewSpec("team1", user), nil)
			if err != nil {
				t.Errorf("preview: %v", err)
				return
			}
			selected := false
			for _, c := range preview.Candidates {
				selected = selected || (c.Source == "api_key" && c.Selected)
			}
			if selected != (user == "alice") {
				t.Errorf("crossed concurrent preview for %s", user)
			}
		}(i)
	}
	wg.Wait()
}

func TestKeyCredentialDelegateLaunchResume(t *testing.T) {
	p, _ := allowlistPublisher(t, secrets.ProviderAnthropic)
	ctx := store.WithIdentity(context.Background(), "team1", "webhook:fixture")
	ctx = auth.WithIdentity(ctx, auth.Identity{UserID: "webhook:fixture", TeamID: "team1", Kind: auth.KindWebhook})
	keys, _ := p.apiKeys.ListByTeam(ctx, "team1", "")
	if _, err := p.apiKeys.UpdateAccess(ctx, keys[0].ID, 1, authz.Access{OwnerID: "alice"}, "alice"); err != nil {
		t.Fatal(err)
	}
	personal := secrets.ApiKey{ID: "alice-personal", ScopeTeamID: "team1", ScopeUserID: "alice", Provider: secrets.ProviderZAI}
	personal.SealedSecret, _ = secrets.SealAPIKey(p.sealer, personal.ID, []byte("synthetic-personal-fixture"))
	if err := p.apiKeys.Create(ctx, personal); err != nil {
		t.Fatal(err)
	}
	p.authorizationSettings = &keyTestSettings{settings: &authz.Settings{Overrides: map[string][]authz.Action{"member": {}}}}
	member := true
	p.authorizationPrincipal = func(c context.Context, team, user string) (authz.Principal, error) {
		id, _ := auth.FromContext(c)
		if id.UserID != user || id.IsSynthetic() {
			return authz.Principal{}, nil
		}
		return authz.Principal{UserID: user, TenantID: team, Role: "member", Member: member && user == "alice"}, nil
	}
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	p.store = st
	var messages []*queue.RunMessage
	p.publishRun = func(_ context.Context, m *queue.RunMessage) error { messages = append(messages, m); return nil }
	spec := runview.LaunchSpec{Source: "workflow automation:\n  start -> done\n", FilePath: "automation.bot", CredentialUserID: "alice"}
	wf := &ir.Workflow{Name: "automation"}
	if _, err := p.SubmitLaunch(ctx, "delegated", spec, wf, &runview.CompiledSource{Hash: "fixture"}); err != nil {
		t.Fatal(err)
	}
	run, err := st.LoadRun(ctx, "delegated")
	if err != nil {
		t.Fatal(err)
	}
	if run.CredentialUserID != "alice" || run.OwnerID != "webhook:fixture" {
		t.Fatal("delegation changed run ownership or was not persisted")
	}
	if len(messages) != 1 {
		t.Fatal("launch not published")
	}
	first := messages[0]
	bundle := sealedBundle(t, p, "delegated", credResolution{secretsRef: first.SecretsRef, dek: first.BundleDEK})
	if bundle.APIKeys[secrets.ProviderAnthropic] == "" {
		t.Fatal("delegated team key not sealed")
	}
	if bundle.APIKeys[secrets.ProviderZAI] != "" {
		t.Fatal("delegation opened the human's personal key")
	}
	member = false // A resumed automation must recheck its human delegate's standing.
	if err := st.UpdateRunStatus(ctx, "delegated", store.RunStatusFailedResumable, "retry"); err != nil {
		t.Fatal(err)
	}
	if err := p.SubmitResume(ctx, runview.ResumeSpec{RunID: "delegated", Source: spec.Source}, wf, &runview.CompiledSource{Hash: "fixture"}); err != nil {
		t.Fatal(err)
	}
	if len(messages) != 2 {
		t.Fatal("resume not published")
	}
	second := messages[1]
	if second.SecretsRef != "" {
		b := sealedBundle(t, p, "delegated", credResolution{secretsRef: second.SecretsRef, dek: second.BundleDEK})
		if len(b.APIKeys) != 0 || len(b.PinnedAPIKeys) != 0 {
			t.Fatal("resume retained revoked delegation")
		}
	}
}

// A warm answer continues the already funded live holder. It is intentionally
// outside fresh credential admission; only a cold publication seals anew.
func TestKeyWarmContinuationKeepsExistingAdmission(t *testing.T) {
	g := newWarmPublisherRig(t, true)
	g.p.authorizationSettings = &keyTestSettings{err: errors.New("fresh policy is unavailable")}
	g.fake.answer = func(queue.WarmCommand) (queue.WarmReply, error) {
		return queue.WarmReply{Outcome: queue.WarmContinued}, nil
	}
	if err := g.resume(t, runview.ResumeSpec{ReceiptID: "key-warm-receipt"}); err != nil {
		t.Fatal(err)
	}
	if len(g.published) != 0 {
		t.Fatal("warm continuation published a new admission")
	}
	if kinds := g.fake.kinds(); len(kinds) != 1 || kinds[0] != queue.WarmAnswer {
		t.Fatal("warm holder did not receive its answer")
	}
}
