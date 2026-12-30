package secrets

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"

	iterlog "github.com/iterion-cloud/iterion/pkg/log"

	"github.com/iterion-cloud/iterion/pkg/secure/seal/sealtest"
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
	sealer := sealtest.New(t)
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

// A stored lock that serves nothing it was written for is named at
// resolution — the secret id and the entry — never a silent narrowing: an
// entry the host rule refuses, and a lock of github.com alone (which does
// not reach api.github.com). A lock that serves its hosts stays quiet.
func TestResolutionWarnsOnAnEgressLockThatServesNothing(t *testing.T) {
	cases := []struct {
		name  string
		hosts []string
		warn  string
	}{
		{"legacy", []string{"github.com"}, "does not reach api.github.com"},
		{"invalid", []string{"api.example.org", "*.com"}, `"*.com", which matches no host`},
		{"quiet", []string{"github.com", "api.github.com", "forge.svc:443"}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := NewMemoryGenericSecretStore()
			sealer := newSealer(t)
			rec := mkGenericSecret(t, store, sealer, "team", "", "forge_token", "tok-lock-witness-0123456789")
			rec.AllowedHosts = tc.hosts
			if err := store.Update(context.Background(), rec); err != nil {
				t.Fatal(err)
			}
			var buf bytes.Buffer
			got, err := ResolveGeneric(context.Background(), store, "team", "", []string{"forge_token"}, sealer, &recordingUses{}, iterlog.New(iterlog.LevelWarn, &buf))
			if err != nil || len(got) != 1 {
				t.Fatalf("ResolveGeneric = %v, %v; want the secret resolved under its lock", got, err)
			}
			out := buf.String()
			if tc.warn == "" {
				if out != "" {
					t.Fatalf("a lock that serves its hosts warned: %s", out)
				}
				return
			}
			if !strings.Contains(out, tc.warn) || !strings.Contains(out, rec.ID) {
				t.Fatalf("log = %q, want a warning naming the secret id %s and %q", out, rec.ID, tc.warn)
			}
		})
	}
}
