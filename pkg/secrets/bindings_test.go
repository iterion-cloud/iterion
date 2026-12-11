package secrets

import (
	"bytes"
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	iterlog "github.com/iterion-cloud/iterion/pkg/log"
)

func TestIntersectHosts(t *testing.T) {
	cases := []struct {
		name string
		a, b []string
		want []string
	}{
		{"both empty -> unrestricted", nil, nil, nil},
		{"workflow empty, binding restricts", nil, []string{"gitlab.com"}, []string{"gitlab.com"}},
		{"binding empty, workflow restricts", []string{"gitlab.com"}, nil, []string{"gitlab.com"}},
		{"overlap narrows", []string{"gitlab.com", "evil.com"}, []string{"gitlab.com"}, []string{"gitlab.com"}},
		{"disjoint -> deny all, never unrestricted", []string{"a.com"}, []string{"b.com"}, []string{""}},
		{"another case is one host", []string{"forge.example.org"}, []string{"Forge.Example.org"}, []string{"forge.example.org"}},
		{"a wildcard keeps the host it covers", []string{"forge.example.org"}, []string{"*.example.org"}, []string{"forge.example.org"}},
		{"a wildcard covering nothing -> deny all", []string{"forge.example.org"}, []string{"*.other.org"}, []string{""}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := IntersectHosts(c.a, c.b)
			if len(got) == 0 && len(c.want) == 0 {
				return
			}
			if !reflect.DeepEqual(got, c.want) {
				t.Fatalf("IntersectHosts(%v,%v)=%v want %v", c.a, c.b, got, c.want)
			}
		})
	}
}

func TestMemoryBotSecretBindingStore(t *testing.T) {
	ctx := context.Background()
	st := NewMemoryBotSecretBindingStore()
	b := BotSecretBinding{ID: "b1", TenantID: "t1", BotID: "review-pr", SecretID: "s1", SecretNameForWorkflow: "gitlab_token", CreatedAt: time.Now()}
	if err := st.Create(ctx, b); err != nil {
		t.Fatal(err)
	}
	got, err := st.Get(ctx, "b1")
	if err != nil || got.SecretNameForWorkflow != "gitlab_token" {
		t.Fatalf("get: %+v %v", got, err)
	}
	_ = st.Create(ctx, BotSecretBinding{ID: "b2", TenantID: "t1", BotID: "billy", SecretID: "s2", SecretNameForWorkflow: "npm_token", CreatedAt: time.Now()})
	if byBot, _ := st.ListByTenantBot(ctx, "t1", "review-pr"); len(byBot) != 1 || byBot[0].ID != "b1" {
		t.Fatalf("ListByTenantBot: %+v", byBot)
	}
	if all, _ := st.ListByTenant(ctx, "t1"); len(all) != 2 {
		t.Fatalf("ListByTenant: %d", len(all))
	}
	if other, _ := st.ListByTenant(ctx, "nope"); len(other) != 0 {
		t.Fatal("tenant isolation")
	}
}

// A secret's OWN egress lock (GenericSecret.AllowedHosts — the managed
// forge-token case) must be enforced through every resolution tier, and a
// binding may only narrow it further, never broaden it.
func TestResolveGenericWithBindings_SecretOwnEgressLock(t *testing.T) {
	ctx := context.Background()
	sealer := newSealer(t)
	secStore := NewMemoryGenericSecretStore()
	bindStore := NewMemoryBotSecretBindingStore()

	// A managed forge token pinned to github.com, bound via a Tier-0 override.
	id := NewGenericSecretID()
	sealed, err := SealGenericSecret(sealer, id, []byte("ghs_tok"))
	if err != nil {
		t.Fatal(err)
	}
	if err := secStore.Create(ctx, GenericSecret{
		ID: id, ScopeTeamID: "team", Name: "forge_token",
		SealedSecret: sealed, AllowedHosts: []string{"github.com"},
		CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}

	// (a) Tier-0 override carries no binding hosts, but the secret's own lock
	// must still apply so the token can't egress off github.com.
	got, err := ResolveGenericWithBindings(ctx, secStore, bindStore, "team", "", "billy",
		[]string{"forge_token"}, map[string]string{"forge_token": id}, sealer, &recordingUses{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	r := got["forge_token"]
	if r.SourceScope != "webhook-override" {
		t.Fatalf("want override tier, got %q", r.SourceScope)
	}
	if len(r.AllowedHosts) != 1 || r.AllowedHosts[0] != "github.com" {
		t.Fatalf("secret self-lock not enforced through override: %v", r.AllowedHosts)
	}

	// (b) A binding narrows further: a host disjoint from the lock denies
	// every host (secrethost.DenyAll). An empty result would read as "any
	// host" downstream and erase the lock.
	if err := bindStore.Create(ctx, BotSecretBinding{
		ID: "b1", TenantID: "team", BotID: "billy", SecretID: id,
		SecretNameForWorkflow: "forge_token", AllowedHosts: []string{"evil.com"},
		CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	got, _ = ResolveGenericWithBindings(ctx, secStore, bindStore, "team", "", "billy",
		[]string{"forge_token"}, nil, sealer, &recordingUses{}, nil)
	if hosts := got["forge_token"].AllowedHosts; !reflect.DeepEqual(hosts, []string{""}) {
		t.Fatalf("binding must narrow to deny-all (github.com ∩ evil.com = ∅), got %q", hosts)
	}
}

func TestResolveGenericWithBindings_TierOrdering(t *testing.T) {
	ctx := context.Background()
	sealer := newSealer(t)
	secStore := NewMemoryGenericSecretStore()
	bindStore := NewMemoryBotSecretBindingStore()

	mkGenericSecret(t, secStore, sealer, "team", "", "gitlab_token", "team-val")
	orgCred := mkGenericSecret(t, secStore, sealer, "team", "", "org_gitlab_cred", "binding-val")
	if err := bindStore.Create(ctx, BotSecretBinding{
		ID: "b1", TenantID: "team", BotID: "review-pr",
		SecretID: orgCred.ID, SecretNameForWorkflow: "gitlab_token",
		AllowedHosts: []string{"gitlab.com"}, CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}

	// (a) unattended actor (no user secrets) → binding beats team-scoped.
	got, err := ResolveGenericWithBindings(ctx, secStore, bindStore, "team", "", "review-pr", []string{"gitlab_token"}, nil, sealer, &recordingUses{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	r := got["gitlab_token"]
	if string(r.Plaintext) != "binding-val" || r.SourceScope != "binding" {
		t.Fatalf("binding tier: %+v", r)
	}
	if len(r.AllowedHosts) != 1 || r.AllowedHosts[0] != "gitlab.com" {
		t.Fatalf("binding AllowedHosts not carried: %v", r.AllowedHosts)
	}

	// (b) no bot id → binding skipped, team-scoped wins.
	got, _ = ResolveGenericWithBindings(ctx, secStore, bindStore, "team", "", "", []string{"gitlab_token"}, nil, sealer, &recordingUses{}, nil)
	if string(got["gitlab_token"].Plaintext) != "team-val" || got["gitlab_token"].SourceScope != "team" {
		t.Fatalf("no-bot tier: %+v", got["gitlab_token"])
	}

	// (c) a personal user secret of the same name beats the binding.
	mkGenericSecret(t, secStore, sealer, "team", "alice", "gitlab_token", "user-val")
	got, _ = ResolveGenericWithBindings(ctx, secStore, bindStore, "team", "alice", "review-pr", []string{"gitlab_token"}, nil, sealer, &recordingUses{}, nil)
	if string(got["gitlab_token"].Plaintext) != "user-val" || got["gitlab_token"].SourceScope != "user" {
		t.Fatalf("user tier: %+v", got["gitlab_token"])
	}

	// (d) a webhook's override of the name beats the personal secret: the
	// full order is override > user > binding > team.
	pinned := mkGenericSecret(t, secStore, sealer, "team", "", "pinned_token", "override-val")
	got, _ = ResolveGenericWithBindings(ctx, secStore, bindStore, "team", "alice", "review-pr", []string{"gitlab_token"}, map[string]string{"gitlab_token": pinned.ID}, sealer, &recordingUses{}, nil)
	if string(got["gitlab_token"].Plaintext) != "override-val" || got["gitlab_token"].SourceScope != "webhook-override" {
		t.Fatalf("override tier: %+v", got["gitlab_token"])
	}
}

func TestResolveGenericWithBindings_WebhookOverride(t *testing.T) {
	ctx := context.Background()
	sealer := newSealer(t)
	secStore := NewMemoryGenericSecretStore()
	bindStore := NewMemoryBotSecretBindingStore()

	// Org binding maps gitlab_token -> the default org credential.
	def := mkGenericSecret(t, secStore, sealer, "team", "", "org_default_token", "binding-val")
	if err := bindStore.Create(ctx, BotSecretBinding{
		ID: "b1", TenantID: "team", BotID: "review-pr",
		SecretID: def.ID, SecretNameForWorkflow: "gitlab_token", CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	// A second org secret a webhook can pin instead.
	alt := mkGenericSecret(t, secStore, sealer, "team", "", "alt_token", "override-val")

	// (a) with an override, Tier 0 (webhook-override) wins over the binding.
	got, err := ResolveGenericWithBindings(ctx, secStore, bindStore, "team", "", "review-pr",
		[]string{"gitlab_token"}, map[string]string{"gitlab_token": alt.ID}, sealer, &recordingUses{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if r := got["gitlab_token"]; string(r.Plaintext) != "override-val" || r.SourceScope != "webhook-override" {
		t.Fatalf("override should win over binding: %+v", r)
	}

	// (b) a dangling override id is ignored → falls back to the binding.
	got, _ = ResolveGenericWithBindings(ctx, secStore, bindStore, "team", "", "review-pr",
		[]string{"gitlab_token"}, map[string]string{"gitlab_token": "nonexistent"}, sealer, &recordingUses{}, nil)
	if string(got["gitlab_token"].Plaintext) != "binding-val" {
		t.Fatalf("dangling override should fall back to binding: %+v", got["gitlab_token"])
	}
}

func TestResolveGenericWithBindings_DanglingBindingSkipped(t *testing.T) {
	ctx := context.Background()
	sealer := newSealer(t)
	secStore := NewMemoryGenericSecretStore()
	bindStore := NewMemoryBotSecretBindingStore()
	mkGenericSecret(t, secStore, sealer, "team", "", "gitlab_token", "team-val")
	// binding points at a secret that doesn't exist → must fall through, not error.
	_ = bindStore.Create(ctx, BotSecretBinding{ID: "b1", TenantID: "team", BotID: "review-pr",
		SecretID: "ghost", SecretNameForWorkflow: "gitlab_token", CreatedAt: time.Now()})
	var buf bytes.Buffer
	logger := iterlog.New(iterlog.LevelWarn, &buf)
	got, err := ResolveGenericWithBindings(ctx, secStore, bindStore, "team", "", "review-pr", []string{"gitlab_token"}, nil, sealer, &recordingUses{}, logger)
	if err != nil {
		t.Fatalf("dangling binding should not error: %v", err)
	}
	if string(got["gitlab_token"].Plaintext) != "team-val" || got["gitlab_token"].SourceScope != "team" {
		t.Fatalf("dangling binding should fall through to team: %+v", got["gitlab_token"])
	}
	// The dangling binding is non-fatal but must be observable: warn naming
	// the workflow-secret name so an operator can grep the drop.
	if out := buf.String(); !strings.Contains(out, "gitlab_token") || !strings.Contains(out, "dangles") {
		t.Fatalf("dangling binding must warn (naming the secret), got: %q", out)
	}
}

// getFailing is a secret store whose Get of the ids it names fails with err:
// a store that could not answer, not an absent secret.
type getFailing struct {
	GenericSecretStore
	ids map[string]bool
	err error
}

func (s *getFailing) Get(ctx context.Context, id string) (GenericSecret, error) {
	if s.ids[id] {
		return GenericSecret{}, s.err
	}
	return s.GenericSecretStore.Get(ctx, id)
}

// The resolver tells a candidate it could not read from one that is absent:
// a binding or an override whose Get fails other than with
// ErrGenericSecretNotFound, and a sealed value that does not unseal, are
// reported per name; a dangling binding (the secret deleted) is not; and no
// lower tier stands in for a candidate that could not be read (#3857). Red
// when a read error is reported as nothing, a deleted secret as unreadable,
// or the team's secret of a name resolved past an unreadable candidate.
func TestResolveGenericWithBindingsReport_UnreadableIsNotAbsent(t *testing.T) {
	ctx := context.Background()
	sealer := newSealer(t)
	mem := NewMemoryGenericSecretStore()
	bindStore := NewMemoryBotSecretBindingStore()
	bound := mkGenericSecret(t, mem, sealer, "team", "", "org_forge", "bound-val")
	pinned := mkGenericSecret(t, mem, sealer, "team", "", "org_pin", "pinned-val")
	stranger := mkGenericSecret(t, mem, newSealer(t), "team", "", "org_other_ring", "other-ring-val")
	mkGenericSecret(t, mem, sealer, "team", "", "fallback", "team-val")
	for _, b := range []BotSecretBinding{
		{ID: "b1", TenantID: "team", BotID: "bot", SecretID: bound.ID, SecretNameForWorkflow: "forge_token"},
		{ID: "b2", TenantID: "team", BotID: "bot", SecretID: "ghost", SecretNameForWorkflow: "deleted_token"},
		{ID: "b3", TenantID: "team", BotID: "bot", SecretID: stranger.ID, SecretNameForWorkflow: "sealed_token"},
		{ID: "b4", TenantID: "team", BotID: "bot", SecretID: bound.ID, SecretNameForWorkflow: "fallback"},
	} {
		b.CreatedAt = time.Now()
		if err := bindStore.Create(ctx, b); err != nil {
			t.Fatal(err)
		}
	}
	blip := errors.New("server selection error: context deadline exceeded")
	store := &getFailing{GenericSecretStore: mem, ids: map[string]bool{bound.ID: true, pinned.ID: true}, err: blip}
	names := []string{"forge_token", "deleted_token", "sealed_token", "pinned_token", "fallback"}
	got, unreadable, err := ResolveGenericWithBindingsReport(ctx, store, bindStore, "team", "", "bot", names,
		map[string]string{"pinned_token": pinned.ID}, sealer, &recordingUses{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"forge_token", "pinned_token"} {
		if _, ok := got[name]; ok {
			t.Fatalf("%s resolved %+v, want nothing", name, got[name])
		}
		if !errors.Is(unreadable[name], blip) {
			t.Fatalf("%s: unreadable %v, want the store's error", name, unreadable[name])
		}
	}
	if _, ok := got["sealed_token"]; ok || unreadable["sealed_token"] == nil {
		t.Fatalf("sealed_token: resolved=%v unreadable=%v, want reported as not unsealing", ok, unreadable["sealed_token"])
	}
	if e, ok := unreadable["deleted_token"]; ok {
		t.Fatalf("deleted_token reported unreadable (%v), want absent: its secret is gone", e)
	}
	if r, ok := got["fallback"]; ok {
		t.Fatalf("fallback resolved %+v from %s, want nothing: the team's secret does not stand in for a bound secret that could not be read", r, r.SourceScope)
	}
	if !errors.Is(unreadable["fallback"], blip) {
		t.Fatalf("fallback: unreadable %v, want the store's error on the bound secret", unreadable["fallback"])
	}
}

// A candidate that cannot be read ends a name at its tier: no tier below it
// answers that name, and the report holds that candidate's error — the one
// that stopped the name, when several could not be read. A tier above it
// answers as before. A candidate that is definitely absent, or not
// bindable, still falls through. Red when a lower tier stands in for an
// unreadable user secret or override, or when a dangling binding no longer
// falls through.
func TestResolveGenericWithBindings_AnUnreadableCandidateEndsTheNameAtItsTier(t *testing.T) {
	ctx := context.Background()
	sealer := newSealer(t)
	mem := NewMemoryGenericSecretStore()
	bindStore := NewMemoryBotSecretBindingStore()
	bound := mkGenericSecret(t, mem, sealer, "team", "", "bound", "bound-val")
	pinned := mkGenericSecret(t, mem, sealer, "team", "", "pinned", "pinned-val")
	stranger := mkGenericSecret(t, mem, newSealer(t), "team", "", "other_ring", "other-ring-val")
	healthy := mkGenericSecret(t, mem, sealer, "team", "", "healthy", "healthy-val")
	for name, val := range map[string]string{"user_tok": "u", "pin_tok": "p", "sealed_pin": "s", "sealed_user": "u2", "sealed_bound": "b", "deleted_token": "d"} {
		mkGenericSecret(t, mem, sealer, "team", "", name, val)
	}
	for _, b := range []BotSecretBinding{
		{ID: "b-user", TenantID: "team", BotID: "bot", SecretID: bound.ID, SecretNameForWorkflow: "user_tok"},
		{ID: "b-pin", TenantID: "team", BotID: "bot", SecretID: healthy.ID, SecretNameForWorkflow: "pin_tok"},
		{ID: "b-sealed-pin", TenantID: "team", BotID: "bot", SecretID: healthy.ID, SecretNameForWorkflow: "sealed_pin"},
		{ID: "b-sealed-user", TenantID: "team", BotID: "bot", SecretID: healthy.ID, SecretNameForWorkflow: "sealed_user"},
		{ID: "b-sealed-bound", TenantID: "team", BotID: "bot", SecretID: stranger.ID, SecretNameForWorkflow: "sealed_bound"},
		{ID: "b-deleted", TenantID: "team", BotID: "bot", SecretID: "ghost", SecretNameForWorkflow: "deleted_token"},
	} {
		b.CreatedAt = time.Now()
		if err := bindStore.Create(ctx, b); err != nil {
			t.Fatal(err)
		}
	}
	// The user's own secrets, sealed on the run's ring and on another one.
	mkGenericSecret(t, mem, sealer, "team", "dev", "user_tok", "dev-val")
	mkGenericSecret(t, mem, newSealer(t), "team", "dev", "sealed_user", "dev-other-ring")

	blip := errors.New("server selection error: context deadline exceeded")
	store := &getFailing{GenericSecretStore: mem, ids: map[string]bool{bound.ID: true, pinned.ID: true}, err: blip}
	names := []string{"user_tok", "pin_tok", "sealed_pin", "sealed_user", "sealed_bound", "deleted_token"}
	got, unreadable, err := ResolveGenericWithBindingsReport(ctx, store, bindStore, "team", "dev", "bot", names,
		map[string]string{"pin_tok": pinned.ID, "sealed_pin": stranger.ID}, sealer, &recordingUses{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if r := got["user_tok"]; string(r.Plaintext) != "dev-val" || r.SourceScope != "user" {
		t.Fatalf("user_tok: %+v, want the user's secret — a tier above an unreadable binding answers", got["user_tok"])
	}
	if _, ok := unreadable["user_tok"]; ok {
		t.Fatalf("user_tok reported unreadable (%v) although it resolved from the user tier", unreadable["user_tok"])
	}
	if r, ok := got["pin_tok"]; ok {
		t.Fatalf("pin_tok resolved %q from %s past a pin that could not be read, want nothing", r.Plaintext, r.SourceScope)
	}
	if !errors.Is(unreadable["pin_tok"], blip) {
		t.Fatalf("pin_tok: unreadable %v, want the pin's read error — the candidate that stopped the name", unreadable["pin_tok"])
	}
	if r, ok := got["sealed_pin"]; ok {
		t.Fatalf("sealed_pin resolved %q from %s past a pin that does not unseal, want nothing", r.Plaintext, r.SourceScope)
	}
	if _, ok := unreadable["sealed_pin"]; !ok {
		t.Fatal("sealed_pin resolved nothing and is not reported: a pin that does not unseal is not an absent one")
	}
	if r, ok := got["sealed_user"]; ok {
		t.Fatalf("sealed_user resolved %q from %s past the user's own secret that does not unseal, want nothing", r.Plaintext, r.SourceScope)
	}
	if _, ok := unreadable["sealed_user"]; !ok {
		t.Fatal("sealed_user resolved nothing and is not reported")
	}
	if r, ok := got["sealed_bound"]; ok {
		t.Fatalf("sealed_bound resolved %q from %s past a bound secret that does not unseal, want nothing", r.Plaintext, r.SourceScope)
	}
	if _, ok := unreadable["sealed_bound"]; !ok {
		t.Fatal("sealed_bound resolved nothing and is not reported")
	}
	if r := got["deleted_token"]; string(r.Plaintext) != "d" || r.SourceScope != "team" {
		t.Fatalf("deleted_token: %+v, want the team's secret past the dangling binding", got["deleted_token"])
	}
	if e, ok := unreadable["deleted_token"]; ok {
		t.Fatalf("deleted_token reported unreadable (%v), want absent: its secret is gone", e)
	}
}

// getFailingPerId fails the Get of each listed secret with the error it names.
type getFailingPerId struct {
	GenericSecretStore
	errs map[string]error
}

func (s *getFailingPerId) Get(ctx context.Context, id string) (GenericSecret, error) {
	if err, ok := s.errs[id]; ok {
		return GenericSecret{}, err
	}
	return s.GenericSecretStore.Get(ctx, id)
}

// Of several candidates of one name that could not be read, the report holds
// the one of the highest tier — the one that stopped the name — so a refusal
// names the binding or pin the operator chose, not a tier that would not
// have answered anyway. Red when the report holds a lower tier's error, or
// keeps one for a name a higher tier answered.
func TestResolveGenericWithBindingsReport_HoldsTheCandidateThatStoppedTheName(t *testing.T) {
	ctx := context.Background()
	sealer := newSealer(t)
	mem := NewMemoryGenericSecretStore()
	bindStore := NewMemoryBotSecretBindingStore()
	bound := mkGenericSecret(t, mem, sealer, "team", "", "bound", "bound-val")
	pinned := mkGenericSecret(t, mem, sealer, "team", "", "pinned", "pinned-val")
	mkGenericSecret(t, mem, sealer, "team", "", "user_tok", "team-val")
	for _, b := range []BotSecretBinding{
		{ID: "b-both", TenantID: "team", BotID: "bot", SecretID: bound.ID, SecretNameForWorkflow: "both_tok"},
		{ID: "b-user", TenantID: "team", BotID: "bot", SecretID: bound.ID, SecretNameForWorkflow: "user_tok"},
	} {
		b.CreatedAt = time.Now()
		if err := bindStore.Create(ctx, b); err != nil {
			t.Fatal(err)
		}
	}
	mkGenericSecret(t, mem, sealer, "team", "dev", "user_tok", "dev-val")
	pinErr := errors.New("pin: server selection error")
	bindingErr := errors.New("binding: server selection error")
	store := &getFailingPerId{GenericSecretStore: mem, errs: map[string]error{pinned.ID: pinErr, bound.ID: bindingErr}}
	got, unreadable, err := ResolveGenericWithBindingsReport(ctx, store, bindStore, "team", "dev", "bot",
		[]string{"both_tok", "user_tok"}, map[string]string{"both_tok": pinned.ID}, sealer, &recordingUses{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if r, ok := got["both_tok"]; ok {
		t.Fatalf("both_tok resolved %+v past a pin and a binding that could not be read, want nothing", r)
	}
	if !errors.Is(unreadable["both_tok"], pinErr) || errors.Is(unreadable["both_tok"], bindingErr) {
		t.Fatalf("both_tok reported %v, want the pin's error alone: the pin is the tier that stopped the name", unreadable["both_tok"])
	}
	if r := got["user_tok"]; string(r.Plaintext) != "dev-val" || r.SourceScope != "user" {
		t.Fatalf("user_tok: %+v, want the user's secret past an unreadable binding below it", got["user_tok"])
	}
	if e, ok := unreadable["user_tok"]; ok {
		t.Fatalf("user_tok reported %v although the user tier answered it", e)
	}
}
