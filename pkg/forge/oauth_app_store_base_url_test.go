package forge

import (
	"context"
	"errors"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/connection"
)

// The store is the last gate before the row: Create and Update refuse a
// base ParseForgeBaseURL refuses, whatever route sent it.
func TestMemoryOAuthAppStore_RefusesAnUnsafeBase(t *testing.T) {
	ctx := context.Background()
	for _, base := range []string{
		"https://user:pw@gitlab.example.com",
		"https://gitlab.example.com/?x=1",
		"https://gitlab.example.com/?",
		"https://gitlab.example.com/#",
	} {
		t.Run(base, func(t *testing.T) {
			st := NewMemoryOAuthAppStore()
			err := st.Create(ctx, ForgeOAuthApp{ID: "a1", TenantID: "t1", Provider: ProviderGitLab, ForgeBaseURL: base, ClientID: "cid"})
			if !errors.Is(err, connection.ErrInvalidForgeBaseURL) {
				t.Fatalf("Create: err=%v, want connection.ErrInvalidForgeBaseURL", err)
			}
			if apps, _ := st.ListByTenant(ctx, "t1"); len(apps) != 0 {
				t.Fatalf("Create stored %d app(s) on a refused base", len(apps))
			}
			ok := ForgeOAuthApp{ID: "a2", TenantID: "t1", Provider: ProviderGitLab, ForgeBaseURL: "https://gitlab.example.com", ClientID: "cid"}
			if err := st.Create(ctx, ok); err != nil {
				t.Fatal(err)
			}
			ok.ForgeBaseURL = base
			if err := st.Update(ctx, ok); !errors.Is(err, connection.ErrInvalidForgeBaseURL) {
				t.Fatalf("Update: err=%v, want connection.ErrInvalidForgeBaseURL", err)
			}
			got, err := st.Get(ctx, "a2")
			if err != nil {
				t.Fatal(err)
			}
			if got.ForgeBaseURL != "https://gitlab.example.com" {
				t.Fatalf("Update rewrote the base to %q on a refusal", got.ForgeBaseURL)
			}
		})
	}
}
