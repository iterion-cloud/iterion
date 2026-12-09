package secrets

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
)

// A bot-secret binding whose allowed_hosts carries an entry that is no host
// pattern is refused by Validate — the one check every binding write runs —
// naming the entry; an explicit wildcard is a valid narrowing.
func TestBotSecretBindingValidateRefusesAnInvalidAllowedHost(t *testing.T) {
	b := BotSecretBinding{SecretID: "sec-1", SecretNameForWorkflow: "forge_token", AllowedHosts: []string{"gitlab.example.com", "*"}}
	err := b.Validate()
	if err == nil || !strings.Contains(err.Error(), `"*"`) {
		t.Fatalf("Validate with a bare * = %v, want a refusal naming it", err)
	}
	b.AllowedHosts = []string{"gitlab.example.com", "*.gitlab.example.com"}
	if err := b.Validate(); err != nil {
		t.Fatalf("Validate with an explicit wildcard: %v", err)
	}
}

// The local file store refuses an allowed_hosts entry that is no host
// pattern on each of its three writes (create, upsert, update) — the CLI's
// `iterion secret set --hosts` reaches the store with no route in front —
// and keeps what it held.
func TestFileStoreRefusesAnInvalidAllowedHost(t *testing.T) {
	sealer := newTestSealer(t)
	st, err := NewFileGenericSecretStore(filepath.Join(t.TempDir(), "secrets.json"))
	if err != nil {
		t.Fatalf("NewFileGenericSecretStore: %v", err)
	}
	ctx := context.Background()

	t.Run("create", func(t *testing.T) {
		err := st.Create(ctx, sealedRec(t, sealer, "CREATED", "tok_created_0123456789", "*.com"))
		if err == nil || !strings.Contains(err.Error(), "*.com") {
			t.Fatalf("Create with *.com = %v, want a refusal naming it", err)
		}
		if _, ok := st.GetByName("CREATED"); ok {
			t.Fatal("a refused Create stored the record")
		}
	})
	t.Run("upsert", func(t *testing.T) {
		_, _, err := st.UpsertByName(sealer, "UPSERTED", "tok_upserted_0123456789", []string{"api.example.org:443"}, true)
		if err == nil || !strings.Contains(err.Error(), "api.example.org:443") {
			t.Fatalf("UpsertByName with a port = %v, want a refusal naming it", err)
		}
		if _, ok := st.GetByName("UPSERTED"); ok {
			t.Fatal("a refused UpsertByName stored the record")
		}
	})
	t.Run("update", func(t *testing.T) {
		rec, _, err := st.UpsertByName(sealer, "UPDATED", "tok_updated_0123456789", []string{"*.example.org"}, true)
		if err != nil {
			t.Fatalf("UpsertByName with *.example.org: %v", err)
		}
		rec.AllowedHosts = []string{"api.*.example.org"}
		if err := st.Update(ctx, rec); err == nil || !strings.Contains(err.Error(), "api.*.example.org") {
			t.Fatalf("Update with an interior wildcard = %v, want a refusal naming it", err)
		}
		got, _ := st.GetByName("UPDATED")
		if len(got.AllowedHosts) != 1 || got.AllowedHosts[0] != "*.example.org" {
			t.Fatalf("a refused Update changed the stored hosts: %v", got.AllowedHosts)
		}
	})
}
