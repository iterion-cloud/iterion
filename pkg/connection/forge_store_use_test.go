package connection

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/secrets"
)

// TestUseForgeCredentialMovesLastUsedAtAndUpdateKeepsIt: the refresh
// worker's opener records the connection's use, and the worker's write-back
// of a snapshot read before it does not move last_used_at back.
func TestUseForgeCredentialMovesLastUsedAtAndUpdateKeepsIt(t *testing.T) {
	ctx := context.Background()
	at := time.Date(2026, 12, 8, 13, 0, 0, 0, time.UTC)
	sealer, err := secrets.NewAESGCMSealer(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	st := NewMemoryForgeStore()
	conn := ForgeConnection{ID: "fc1", TenantID: "t1", Provider: ProviderGitLab, Kind: KindOAuthApp}
	if conn.SealedPayload, err = SealForgeCredential(sealer, conn.ID, ForgeCredential{AccessToken: "a", RefreshToken: "r"}); err != nil {
		t.Fatal(err)
	}
	if err := st.Create(ctx, conn); err != nil {
		t.Fatal(err)
	}
	l := secrets.NewUseLedger(nil, map[secrets.CredentialKind]secrets.UseMarker{secrets.CredentialForgeConn: ForgeConnUseMarker(st)})
	l.SetClock(func() time.Time { return at })
	cred, err := UseForgeCredential(ctx, l, sealer, conn)
	if err != nil || cred.RefreshToken != "r" {
		t.Fatalf("open = (%+v, %v)", cred, err)
	}
	got, err := st.Get(ctx, "t1", conn.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.LastUsedAt == nil || !got.LastUsedAt.Equal(at) {
		t.Fatalf("last_used_at = %v, want %v", got.LastUsedAt, at)
	}
	if err := st.Update(ctx, conn); err != nil {
		t.Fatal(err)
	}
	if got, _ = st.Get(ctx, "t1", conn.ID); got.LastUsedAt == nil || !got.LastUsedAt.Equal(at) {
		t.Fatalf("a write-back of the older snapshot moved last_used_at to %v", got.LastUsedAt)
	}
}

// The MarkUsed contract, held against both twins: last_used_at alone,
// within the tenant, kept by an Update built from an older read.
func TestForgeStore_MarkUsedContract(t *testing.T) {
	t.Run("memory", func(t *testing.T) { forgeStoreMarkUsedContract(t, NewMemoryForgeStore()) })
	t.Run("mongo", func(t *testing.T) { forgeStoreMarkUsedContract(t, newTestMongoForgeStore(t)) })
}

func forgeStoreMarkUsedContract(t *testing.T, st ForgeStore) {
	t.Helper()
	ctx := context.Background()
	at := time.Date(2026, 12, 8, 14, 0, 0, 0, time.UTC)
	conn := ForgeConnection{ID: "fc-mark", TenantID: "t1", Provider: ProviderGitLab, Kind: KindPAT, SealedPayload: []byte("sealed")}
	if err := st.Create(ctx, conn); err != nil {
		t.Fatal(err)
	}
	if err := st.MarkUsed(ctx, "t2", conn.ID, at); !errors.Is(err, ErrForgeConnectionNotFound) {
		t.Errorf("MarkUsed across tenants = %v, want ErrForgeConnectionNotFound", err)
	}
	if err := st.MarkUsed(ctx, "t1", conn.ID, at); err != nil {
		t.Fatal(err)
	}
	got, err := st.Get(ctx, "t1", conn.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.LastUsedAt == nil || !got.LastUsedAt.Equal(at) || string(got.SealedPayload) != "sealed" {
		t.Fatalf("after MarkUsed: last_used_at=%v payload=%q", got.LastUsedAt, got.SealedPayload)
	}
	if err := st.Update(ctx, conn); err != nil {
		t.Fatal(err)
	}
	if got, _ = st.Get(ctx, "t1", conn.ID); got.LastUsedAt == nil || !got.LastUsedAt.Equal(at) {
		t.Fatalf("an Update built from an older read moved last_used_at to %v", got.LastUsedAt)
	}
}
