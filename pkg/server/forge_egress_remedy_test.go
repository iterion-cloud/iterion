package server

import (
	"context"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/forge"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/webhooks"
)

// egressRefusalRow is the Error of the webhook's delivery row that carries
// the forge egress refusal; the test fails when no row does.
func egressRefusalRow(t *testing.T, s *Server, cfg webhooks.Config) string {
	t.Helper()
	rows, err := s.webhookDeliveries.ListByWebhook(store.WithTenant(context.Background(), cfg.TenantID), cfg.TenantID, cfg.ID, 50)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range rows {
		if strings.Contains(d.Error, errForgeEgressRefused.Error()) {
			return d.Error
		}
	}
	t.Fatalf("precondition: no delivery row carries the egress refusal (rows=%+v) — the delivery stopped before the binding", rows)
	return ""
}

// TestHandEnteredRefusalNamesTheScopedEntryToAdd: a hand-entered
// forge_token refused toward an unlisted self-hosted GitLab names, in the
// delivery row, the exact ITERION_WEBHOOK_FORGE_HOSTS entry that admits the
// origin — provider-scoped, port kept — and that entry, once listed, binds
// the secret to the origin.
func TestHandEnteredRefusalNamesTheScopedEntryToAdd(t *testing.T) {
	s := newEgressServer(t)
	forgeSrv := newCredRecorder(t)
	seedGenericSecret(t, s, "sec-hand", "forge_token", "hand-token")
	t.Setenv("ITERION_WEBHOOK_FORGE_HOSTS", "gitlab:gitlab.listed.example")
	cfg := featurlyConfig()
	cfg.ForgeBaseURL = forgeSrv.url()
	deliverGitLabCommand(t, s, cfg, gitlabNoteAt(forgeSrv.url()))
	assertNoCredential(t, forgeSrv, "an unlisted self-hosted forge")

	refusal := egressRefusalRow(t, s, cfg)
	entry := "gitlab:" + forgeSrv.hostPort()
	if !strings.Contains(refusal, "the entry "+entry+" to ITERION_WEBHOOK_FORGE_HOSTS") {
		t.Fatalf("refusal %q does not name the scoped entry %q to add", refusal, entry)
	}

	// The named entry is one the list accepts, and it binds the origin.
	t.Setenv("ITERION_WEBHOOK_FORGE_HOSTS", entry)
	if err := validateOperatorForgeHosts(); err != nil {
		t.Fatalf("the entry the refusal names does not parse: %v", err)
	}
	cred, err := s.forgeCredentialForSecret(context.Background(), "t1", forge.ProviderGitLab, "sec-hand", "hand-token", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := cred.permits(forgeSrv.url(), s.outboundStrict()); err != nil {
		t.Fatalf("the entry %q the refusal names does not admit %s: %v", entry, forgeSrv.url(), err)
	}
}

// TestHandEnteredRefusalNamesNoOtherListedEntry: the entry the refusal
// names is the refused origin's alone — no other entry of the operator's
// list (another customer's forge, of the lane's provider or another)
// reaches the team-readable delivery row.
func TestHandEnteredRefusalNamesNoOtherListedEntry(t *testing.T) {
	s := newEgressServer(t)
	forgeSrv := newCredRecorder(t)
	seedGenericSecret(t, s, "sec-hand", "forge_token", "hand-token")
	t.Setenv("ITERION_WEBHOOK_FORGE_HOSTS", "gitlab:gitlab.customer-b.example:8443,forgejo:git.customer-c.example")
	cfg := featurlyConfig()
	cfg.ForgeBaseURL = forgeSrv.url()
	deliverGitLabCommand(t, s, cfg, gitlabNoteAt(forgeSrv.url()))
	assertNoCredential(t, forgeSrv, "an unlisted self-hosted forge")

	refusal := egressRefusalRow(t, s, cfg)
	if !strings.Contains(refusal, "gitlab:"+forgeSrv.hostPort()) {
		t.Fatalf("precondition: refusal %q does not name the refused origin's entry", refusal)
	}
	for _, other := range []string{"customer-b", "customer-c"} {
		if strings.Contains(refusal, other) {
			t.Fatalf("a team-readable delivery row names another entry of the operator's list (%s): %q", other, refusal)
		}
	}
}

// TestUnlistedPayloadHostRefusalNamesItsScopedEntry: an unpinned GitLab
// delivery whose payload host the operator's list does not admit records
// the entry that would admit it, scoped to the lane's provider, and no
// other entry of the list.
func TestUnlistedPayloadHostRefusalNamesItsScopedEntry(t *testing.T) {
	s := newEgressServer(t)
	forgeSrv := newCredRecorder(t)
	seedGenericSecret(t, s, "sec-hand", "forge_token", "hand-token")
	t.Setenv("ITERION_WEBHOOK_FORGE_HOSTS", "gitlab:gitlab.customer-b.example")
	cfg := featurlyConfig()
	if cfg.ForgeBaseURL != "" {
		t.Fatalf("precondition: the fixture pins %q, the payload host would not be gated by the list", cfg.ForgeBaseURL)
	}
	deliverGitLabCommand(t, s, cfg, gitlabNoteAt(forgeSrv.url()))
	assertNoCredential(t, forgeSrv, "an unlisted payload host")

	got := lastDeliveryError(t, s, cfg)
	if !strings.Contains(got, "not in ITERION_WEBHOOK_FORGE_HOSTS allowlist") {
		t.Fatalf("precondition: delivery error %q is not the payload-host refusal", got)
	}
	if !strings.Contains(got, "the entry gitlab:"+forgeSrv.hostPort()) {
		t.Fatalf("delivery error %q does not name the scoped entry gitlab:%s", got, forgeSrv.hostPort())
	}
	if strings.Contains(got, "customer-b") {
		t.Fatalf("a team-readable delivery row names another entry of the operator's list: %q", got)
	}
}

// TestMergeRefusalOfAHandEnteredSecretNamesTheEntryShape: the merge, which
// cannot know which forge kind a hand-entered secret's repo runs, names the
// refused host in the list's scoped grammar with a provider placeholder and
// its choices — never a bare host the server would refuse to start on.
func TestMergeRefusalOfAHandEnteredSecretNamesTheEntryShape(t *testing.T) {
	s := newForgeTestServer(t)
	t.Setenv("ITERION_WEBHOOK_FORGE_HOSTS", "gitlab:gitlab.customer-b.example")
	seedGenericSecret(t, s, "sec-hand", "forge_token", "hand-token")
	tok, err := s.forgeTokenForRun(context.Background(), &store.Run{
		ID: "run-hand", TenantID: "t1", RepoURL: "https://git.unlisted.example:8443/acme/widgets.git",
		SecretOverrides: map[string]string{"forge_token": "sec-hand"},
	})
	if tok != "" || err == nil {
		t.Fatalf("precondition: the merge opened a hand-entered secret for an unlisted host (err=%v)", err)
	}
	if !strings.Contains(err.Error(), errForgeEgressRefused.Error()) {
		t.Fatalf("precondition: the merge error %q is not the egress refusal", err)
	}
	want := "<provider>:git.unlisted.example:8443 (<provider> one of github, gitlab, forgejo"
	if !strings.Contains(err.Error(), want) {
		t.Fatalf("merge refusal %q does not name the scoped entry shape %q", err, want)
	}
	if strings.Contains(err.Error(), "customer-b") {
		t.Fatalf("the merge refusal names another entry of the operator's list: %q", err)
	}
}
