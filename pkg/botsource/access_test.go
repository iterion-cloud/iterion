package botsource

import (
	"context"
	"errors"
	"testing"

	"github.com/SocialGouv/iterion/pkg/authz"
	"github.com/SocialGouv/iterion/pkg/store"
)

func accessStoreSuite(t *testing.T, st Store) {
	t.Helper()
	ctx := store.WithTenant(context.Background(), "team-1")
	t.Run("normalized aliases have one identity", func(t *testing.T) {
		_, err := st.Create(ctx, validSource("team-1", "canonical_name"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.Create(ctx, validSource("team-1", "canonical-name")); !errors.Is(err, ErrSlugConflict) {
			t.Fatalf("canonical collision admitted: %v", err)
		}
	})

	seed := validSource("team-1", "owned")
	seed.CreatedBy = "alice"
	seed.Access = authz.Access{OwnerID: "spoofed"}
	first, err := st.Create(ctx, seed)
	if err != nil {
		t.Fatal(err)
	}
	if first.Access.OwnerID != "alice" {
		t.Fatal("create trusted caller-supplied ownership")
	}
	policy := authz.Access{OwnerID: "bob", Grants: []authz.Grant{{UserID: "carol", Actions: []authz.Action{authz.BotUpdate}}}}
	shared, err := st.UpdateAccess(ctx, first.ID, first.Version, policy, "alice")
	if err != nil {
		t.Fatal(err)
	}
	if shared.Version != first.Version+1 || shared.CreatedBy != "alice" || shared.Access.OwnerID != "bob" {
		t.Fatalf("wrong access update: %+v", shared)
	}
	policy.Grants[0].Actions[0] = authz.BotShare
	shared.Access.Grants[0].Actions[0] = authz.BotShare
	live, err := st.Get(ctx, first.ID)
	if err != nil {
		t.Fatal(err)
	}
	if live.Access.Grants[0].Actions[0] != authz.BotUpdate {
		t.Fatal("access slices alias store")
	}
	if _, err := st.UpdateAccess(ctx, first.ID, first.Version, authz.Access{OwnerID: "alice"}, "alice"); !errors.Is(err, ErrVersionConflict) {
		t.Fatalf("stale access accepted: %v", err)
	}
	if _, err := st.Update(ctx, first); !errors.Is(err, ErrVersionConflict) {
		t.Fatalf("content write crossed revoked access: %v", err)
	}
	// A rewind takes old content, but its owner/ACL must NEVER be restored.
	first.Version = live.Version
	first.Files = map[string]string{MainBotFile: miniBot, "note.md": "restored content"}
	restored, err := st.Update(ctx, first)
	if err != nil {
		t.Fatal(err)
	}
	if restored.Access.OwnerID != "bob" || len(restored.Access.Grants) != 1 {
		t.Fatal("content update restored historical ownership")
	}
	foreign := store.WithTenant(ctx, "team-2")
	if _, err := st.UpdateAccess(foreign, first.ID, restored.Version, authz.Access{OwnerID: "mallory"}, "mallory"); err == nil {
		t.Fatal("foreign access update admitted")
	}
	listed, err := st.ListByTenant(ctx, "team-1")
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, row := range listed {
		if row.ID == first.ID {
			found = true
			if len(row.Access.Grants) != 1 {
				t.Fatal("listing lost access grants")
			}
			row.Access.Grants[0].Actions[0] = authz.BotShare
		}
	}
	if !found {
		t.Fatal("listing omitted the owned bot")
	}
	live, _ = st.Get(ctx, first.ID)
	if live.Access.Grants[0].Actions[0] != authz.BotUpdate {
		t.Fatal("listing aliases access")
	}
	if err := st.Delete(ctx, first.ID, live.Version); err != nil {
		t.Fatal(err)
	}
	next, err := st.Create(ctx, seed)
	if err != nil {
		t.Fatal(err)
	}
	if next.ID == first.ID || len(next.Access.Grants) != 0 {
		t.Fatal("recreated object inherited grants")
	}
	if _, err := st.UpdateAccess(ctx, first.ID, live.Version, authz.Access{OwnerID: "alice"}, "alice"); err == nil {
		t.Fatal("access update revived deleted bot")
	}
}

func TestMemoryObjectAccess(t *testing.T) { accessStoreSuite(t, NewMemoryStore()) }
func TestMongoObjectAccess(t *testing.T) {
	st, _, _, _ := newMongoStoreForTest(t)
	accessStoreSuite(t, st)
}

func TestMemoryAccessSnapshotIsDetached(t *testing.T) {
	st := NewMemoryStore()
	ctx := store.WithTenant(context.Background(), "team-1")
	seed := validSource("team-1", "snapshot")
	seed.CreatedBy = "alice"
	bs, err := st.Create(ctx, seed)
	if err != nil {
		t.Fatal(err)
	}
	bs, err = st.UpdateAccess(ctx, bs.ID, bs.Version, authz.Access{OwnerID: "alice", Grants: []authz.Grant{{UserID: "bob", Actions: []authz.Action{authz.BotSourceRead}}}}, "alice")
	if err != nil {
		t.Fatal(err)
	}
	snap, err := st.GetVersionAtOrBefore(ctx, "team-1", bs.ID, bs.Version)
	if err != nil {
		t.Fatal(err)
	}
	snap.Access.Grants[0].Actions[0] = authz.BotUpdate
	live, err := st.Get(ctx, bs.ID)
	if err != nil {
		t.Fatal(err)
	}
	if live.Access.Grants[0].Actions[0] != authz.BotSourceRead {
		t.Fatal("historical read changed live access without a write")
	}
}

func TestMemoryContentCannotMoveAccess(t *testing.T) {
	st := NewMemoryStore()
	ctx := store.WithTenant(context.Background(), "team-1")
	seed := validSource("team-1", "isolated")
	seed.CreatedBy = "alice"
	bs, err := st.Create(ctx, seed)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Update(store.WithTenant(ctx, "team-2"), bs); !errors.Is(err, ErrNotFound) {
		t.Fatalf("foreign context updated unchanged tenant row: %v", err)
	}
	bs.TenantID = "team-2"
	if _, err := st.Update(store.WithTenant(ctx, "team-2"), bs); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-tenant content update moved object access: %v", err)
	}
}
