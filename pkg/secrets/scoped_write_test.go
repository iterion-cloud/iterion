package secrets

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
	"github.com/iterion-cloud/iterion/pkg/store"
)

func TestGenericEditPreservesWriteConditions(t *testing.T) {
	type editor interface {
		GenericSecretStore
		UpdateIfFingerprint(context.Context, GenericSecret, string) error
	}
	check := func(t *testing.T, st editor) {
		t.Helper()
		ctx := store.WithTenant(t.Context(), "a")
		other := store.WithTenant(t.Context(), "b")
		row := GenericSecret{ID: "one", Name: "old", ScopeTeamID: "a", Fingerprint: "first", AllowedHosts: []string{"example.test"}}
		if err := st.Create(ctx, row); err != nil {
			t.Fatal(err)
		}
		at := time.Unix(100, 0).UTC()
		if err := st.MarkUsed(ctx, row.ID, at); err != nil {
			t.Fatal(err)
		}
		// The edit still clears omitted optional fields and takes the
		// tenant from the store context, not the incoming document.
		row.Name, row.Fingerprint, row.AllowedHosts, row.TenantID = "new", "second", nil, "ignored"
		if err := st.UpdateIfFingerprint(ctx, row, "first"); err != nil {
			t.Fatal(err)
		}
		row.Name = "refused"
		if err := st.UpdateIfFingerprint(ctx, row, "first"); !errors.Is(err, ErrGenericSecretConflict) {
			t.Fatalf("stale edit: %v", err)
		}
		if err := st.UpdateIfFingerprint(other, row, "second"); !errors.Is(err, ErrGenericSecretNotFound) {
			t.Fatalf("wrong tenant: %v", err)
		}
		if err := st.MarkUsed(other, row.ID, at.Add(time.Hour)); err != nil && !errors.Is(err, ErrGenericSecretNotFound) {
			t.Fatal(err)
		}
		got, err := st.Get(ctx, row.ID)
		if err != nil || got.Name != "new" || got.TenantID != "a" || len(got.AllowedHosts) != 0 || got.LastUsedAt == nil || !got.LastUsedAt.Equal(at) {
			t.Fatalf("edit or unrelated touch changed the wrong fields (err %v)", err)
		}
		if err := st.Delete(ctx, row.ID); err != nil {
			t.Fatal(err)
		}
		if err := st.UpdateIfFingerprint(ctx, row, "second"); !errors.Is(err, ErrGenericSecretNotFound) {
			t.Fatalf("deleted record: %v", err)
		}
	}
	t.Run("memory", func(t *testing.T) { check(t, NewMemoryGenericSecretStore()) })
	t.Run("mongo", func(t *testing.T) {
		keys, _ := mongoKeyStore(t)
		check(t, NewMongoGenericSecretStore(keys.coll.Database()))
	})
}

func TestStoredWriteMemory(t *testing.T) {
	storedWriteContract(t, t.Context(), NewMemoryApiKeyStore(), NewMemoryGenericSecretStore(), credentialtx.SharedMemory().Run)
}

func TestStoredWriteMongo(t *testing.T) {
	keys, ctx := mongoKeyStore(t)
	db := keys.coll.Database()
	generic := NewMongoGenericSecretStore(db)
	if err := keys.EnsureSchema(ctx); err != nil {
		t.Fatal(err)
	}
	if err := generic.EnsureSchema(ctx); err != nil {
		t.Fatal(err)
	}
	storedWriteContract(t, ctx, keys, generic, credentialtx.NewMongo(db).Run)
}

func storedWriteContract(t *testing.T, ctx context.Context, keys ApiKeyStore, generic GenericSecretStore, run func(context.Context, func(context.Context) error) error) {
	t.Helper()
	const team = "a"
	tenant := store.WithTenant(ctx, team)
	write := func(fn func(StoredWrite) error) error {
		return run(store.WithTenant(ctx, "b"), func(tx context.Context) error { return InStoredWrite(tx, keys, generic, team, "u", fn) })
	}
	key := ApiKey{ID: "first", ScopeTeamID: team, ScopeUserID: "u", Name: "first", Provider: ProviderAnthropic, IsDefault: true, Fingerprint: "first", CreatedAt: time.Now().UTC().Truncate(time.Millisecond)}
	rec := GenericSecret{ID: "rec", ScopeTeamID: team, ScopeUserID: "u", Name: "first", AllowedHosts: []string{"example.test"}, CreatedAt: key.CreatedAt}
	if err := InStoredWrite(ctx, keys, generic, team, "u", func(StoredWrite) error { return nil }); !errors.Is(err, ErrStoredWrite) {
		t.Fatal("unbound write accepted")
	}
	if err := write(func(w StoredWrite) error {
		if err := w.CreateKey(key); err != nil {
			return err
		}
		return w.CreateGeneric(rec)
	}); err != nil {
		t.Fatal("create failed")
	}
	read := func() (ApiKey, GenericSecret) {
		t.Helper()
		k, err := keys.Get(tenant, key.ID)
		if err != nil || k.TenantID != team {
			t.Fatal("key lost or misplaced")
		}
		r, err := generic.Get(tenant, rec.ID)
		if err != nil || r.TenantID != team {
			t.Fatal("generic lost or misplaced")
		}
		return k, r
	}
	key, rec = read()
	other := key
	other.ID = "second"
	abort := errors.New("stop")
	if err := write(func(w StoredWrite) error {
		if err := w.CreateKey(other); err != nil {
			return err
		}
		if err := w.DeleteGeneric(rec); err != nil {
			return err
		}
		return abort
	}); !errors.Is(err, abort) {
		t.Fatal("missing abort")
	}
	if _, err := keys.Get(tenant, other.ID); !errors.Is(err, ErrApiKeyNotFound) {
		t.Fatal("create survived abort")
	}
	if k, r := read(); !reflect.DeepEqual(k, key) || !reflect.DeepEqual(r, rec) {
		t.Fatal("rollback lost original row or default")
	}

	t.Run("W2602/HarmlessTouches", func(t *testing.T) {
		at := key.CreatedAt.Add(time.Minute)
		if err := keys.MarkFingerprintUsed(tenant, key.Fingerprint, at); err != nil {
			t.Fatal("key telemetry failed")
		}
		if err := generic.MarkUsed(tenant, rec.ID, at); err != nil {
			t.Fatal("generic telemetry failed")
		}
		k, r := read()
		if k.LastUsedAt == nil || r.LastUsedAt == nil || !k.LastUsedAt.Equal(at) || !r.LastUsedAt.Equal(at) {
			t.Fatal("missing use stamp")
		}
		k.LastUsedAt, r.LastUsedAt = nil, nil
		if !reflect.DeepEqual(k, key) || !reflect.DeepEqual(r, rec) {
			t.Fatal("telemetry changed a protected field")
		}
		after := rec
		after.Name = "renamed"
		if err := write(func(w StoredWrite) error {
			if _, err := w.PatchKey(key, ApiKeyPatch{Name: &after.Name}); err != nil {
				return err
			}
			return w.UpdateGeneric(rec, after)
		}); err != nil {
			t.Fatal("use stamp blocked credential edit")
		}
		k, r = read()
		if k.Name != after.Name || r.Name != after.Name || k.LastUsedAt == nil || r.LastUsedAt == nil || !k.LastUsedAt.Equal(at) || !r.LastUsedAt.Equal(at) {
			t.Fatal("credential edit lost use stamp")
		}
	})
	if err := write(func(w StoredWrite) error { return w.DeleteKey(key) }); !errors.Is(err, ErrApiKeyChanged) {
		t.Fatal("stale key accepted")
	}
	if err := write(func(w StoredWrite) error { return w.DeleteGeneric(rec) }); !errors.Is(err, ErrGenericSecretConflict) {
		t.Fatal("stale generic accepted")
	}
	key, rec = read()
	foreign := rec
	foreign.ScopeUserID = "another"
	if err := write(func(w StoredWrite) error { return w.UpdateGeneric(rec, foreign) }); !errors.Is(err, ErrStoredWrite) {
		t.Fatal("owner movement accepted")
	}
	if err := run(ctx, func(tx context.Context) error {
		return InStoredWrite(tx, keys, generic, team, "another", func(w StoredWrite) error { return w.DeleteKey(key) })
	}); !errors.Is(err, ErrApiKeyChanged) {
		t.Fatal("foreign key accepted")
	}
	if err := run(ctx, func(tx context.Context) error {
		return InStoredWrite(tx, keys, generic, team, "another", func(w StoredWrite) error { return w.DeleteGeneric(rec) })
	}); !errors.Is(err, ErrGenericSecretConflict) {
		t.Fatal("foreign generic accepted")
	}
	if err := write(func(w StoredWrite) error { return w.CreateKey(other) }); err != nil {
		t.Fatal("promotion failed")
	}
	key, rec = read()
	if key.IsDefault {
		t.Fatal("old default survived promotion")
	}
	if err := write(func(w StoredWrite) error {
		if err := w.DeleteKey(key); err != nil {
			return err
		}
		return w.DeleteGeneric(rec)
	}); err != nil {
		t.Fatal("delete failed")
	}
	if _, err := keys.Get(tenant, key.ID); !errors.Is(err, ErrApiKeyNotFound) {
		t.Fatal("key survived delete")
	}
	if _, err := generic.Get(tenant, rec.ID); !errors.Is(err, ErrGenericSecretNotFound) {
		t.Fatal("generic survived delete")
	}
}
