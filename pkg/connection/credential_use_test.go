package connection_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/connection"
	"github.com/iterion-cloud/iterion/pkg/secrets"
)

// TestAResolutionMovesTheConnectionsLastUsedAt: a resolution that hands the
// credential to a call writes the connection's last_used_at through the
// ledger, without touching UpdatedAt (the record's version); an edit built
// from the read before keeps it.
func TestAResolutionMovesTheConnectionsLastUsedAt(t *testing.T) {
	ctx := context.Background()
	at := time.Date(2026, 12, 8, 13, 0, 0, 0, time.UTC)
	st := connection.NewMemoryStore()
	r := resolver(t, st)
	l := secrets.NewUseLedger(nil, map[secrets.CredentialKind]secrets.UseMarker{secrets.CredentialConnection: connection.ConnectionUseMarker(st)})
	l.SetClock(func() time.Time { return at })
	r.Uses = l
	c := conn("c1", "tenant-a", "main")
	c.GrantedScopes, c.ScopesKnown = []string{"read:issue"}, true
	seed(t, r, st, c)
	before, err := st.Get(ctx, "tenant-a", "c1")
	if err != nil {
		t.Fatal(err)
	}

	if _, _, _, _, err := r.ResolveAction(ctx, "probe.issue.get", "main"); err != nil {
		t.Fatalf("resolve: %v", err)
	}
	got, err := st.Get(ctx, "tenant-a", "c1")
	if err != nil {
		t.Fatal(err)
	}
	if got.LastUsedAt == nil || !got.LastUsedAt.Equal(at) {
		t.Fatalf("last_used_at = %v, want %v", got.LastUsedAt, at)
	}
	if !got.UpdatedAt.Equal(before.UpdatedAt) {
		t.Fatalf("a use moved updated_at from %v to %v: every concurrent edit would now conflict", before.UpdatedAt, got.UpdatedAt)
	}
	before.StatusReason = "renamed"
	if err := st.Update(ctx, before); err != nil {
		t.Fatal(err)
	}
	if got, _ = st.Get(ctx, "tenant-a", "c1"); got.LastUsedAt == nil || !got.LastUsedAt.Equal(at) {
		t.Fatalf("an edit built from an older read moved last_used_at to %v", got.LastUsedAt)
	}
}

// TestAResolutionWithoutARecorderIsRefused: nothing is unsealed for a
// resolver that cannot record the use.
func TestAResolutionWithoutARecorderIsRefused(t *testing.T) {
	st := connection.NewMemoryStore()
	r := resolver(t, st)
	r.Uses = nil
	c := conn("c1", "tenant-a", "main")
	c.GrantedScopes, c.ScopesKnown = []string{"read:issue"}, true
	seed(t, r, st, c)
	if _, _, _, _, err := r.ResolveAction(context.Background(), "probe.issue.get", "main"); !errors.Is(err, secrets.ErrNoUseRecorder) {
		t.Fatalf("resolve without a recorder = %v, want ErrNoUseRecorder", err)
	}
}
