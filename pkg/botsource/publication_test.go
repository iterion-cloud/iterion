package botsource

import (
	"context"
	"errors"
	"testing"

	"go.mongodb.org/mongo-driver/v2/mongo"

	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
	"github.com/iterion-cloud/iterion/pkg/store"
)

func TestBotPublicationStore(t *testing.T) {
	t.Run("memory", func(t *testing.T) {
		publicationContract(t, NewMemoryStore(), credentialtx.SharedMemory())
	})
	t.Run("mongo", func(t *testing.T) {
		st, _, _, _ := newMongoStoreForTest(t)
		publicationContract(t, st, credentialtx.NewMongo(st.coll.Database()))
	})
}

func publicationContract(t *testing.T, st Store, tx credentialtx.Runner) {
	t.Helper()
	ctx := store.WithTenant(t.Context(), "names")
	for _, tenant := range []string{"names", "other"} {
		for _, slug := range []string{"same-name", "same_name", "something"} {
			err := st.RunLocal(ctx, func(attempt context.Context) error {
				return InPublication(attempt, st, tenant, slug, func(p Publication) error {
					_, err := p.Create(validSource(tenant, slug))
					return err
				})
			})
			if err != nil {
				t.Fatalf("local publication failed (%T)", err)
			}
		}
	}
	matches, err := st.LaunchSpellings(ctx, "same-name")
	if err != nil || len(matches) != 2 || matches[0].TenantID != "names" || matches[1].TenantID != "names" || matches[0].Slug == matches[1].Slug {
		t.Fatal("launch spellings crossed targets")
	}
	if _, err := st.LaunchSpellings(t.Context(), "same-name"); !errors.Is(err, ErrTenantMissing) {
		t.Fatal("launch spellings without tenant")
	}
	if _, err := st.LaunchSpellings(ctx, "same.*"); err == nil {
		t.Fatal("launch spellings accepted an invalid name")
	}
	ctx = store.WithTenant(ctx, "team")
	publish := func(fn func(Publication) error) error {
		return tx.Run(ctx, func(attempt context.Context) error {
			return InPublication(attempt, st, "team", "demo", fn)
		})
	}
	if err := InPublication(ctx, st, "team", "demo", func(Publication) error { return nil }); !errors.Is(err, ErrPublication) {
		t.Fatal("publication accepted admission context")
	}
	next := validSource("team", "demo")
	for _, change := range []string{"slug", "tenant", "version"} {
		row := next
		switch change {
		case "slug":
			row.Slug = "renamed"
		case "tenant":
			row.TenantID = "elsewhere"
		case "version":
			row.Version = 1
		}
		err := publish(func(p Publication) error {
			_, err := p.Create(row)
			return err
		})
		if !errors.Is(err, ErrPublication) {
			t.Fatalf("creation accepted a different %s (%T)", change, err)
		}
	}
	original := next.Files[MainBotFile]
	var published BotSource
	var saved Publication
	if err := publish(func(p Publication) error {
		saved = p
		var err error
		published, err = p.Create(next)
		return err
	}); err != nil {
		t.Fatalf("create failed (%T)", err)
	}
	if saved.active() {
		t.Fatal("publication still active after commit")
	}
	if _, err := saved.Create(next); !errors.Is(err, ErrPublication) {
		t.Fatal("publication still active after commit")
	}
	next.Files[MainBotFile] = "changed"
	published.Files[MainBotFile] = "changed"
	check := func() {
		t.Helper()
		live, err := st.Get(ctx, published.ID)
		if err != nil || live.Files[MainBotFile] != original || live.Version != 1 {
			t.Fatal("live row mutated outside a publication")
		}
		history, err := st.GetByVersion(ctx, "team", published.ID, 1)
		if err != nil || history.Files[MainBotFile] != original {
			t.Fatal("version history mutated outside a publication")
		}
		live.Files[MainBotFile], history.Files[MainBotFile] = "", ""
		if _, err = st.GetByVersion(ctx, "team", published.ID, 2); !errors.Is(err, ErrNotFound) {
			t.Fatal("aborted history was published")
		}
	}
	check()
	rows, err := st.ListByTenant(ctx, "team")
	if err != nil || len(rows) != 1 {
		t.Fatal("tenant lookup failed")
	}
	rows[0].Files[MainBotFile] = ""
	check()
	byName, err := st.GetBySlug(ctx, "team", "demo")
	if err != nil {
		t.Fatal("slug lookup failed")
	}
	atVersion, err := st.GetVersionAtOrBefore(ctx, "team", published.ID, 1)
	if err != nil {
		t.Fatal("snapshot lookup failed")
	}
	byName.Files[MainBotFile], atVersion.Files[MainBotFile] = "", ""
	check()
	abort := errors.New("abort after staging")
	for _, action := range []string{"update", "delete"} {
		err := publish(func(p Publication) error {
			if action == "delete" {
				if err := p.Delete(published); err != nil {
					return err
				}
			} else if _, err := p.Update(published); err != nil {
				return err
			}
			return abort
		})
		if !errors.Is(err, abort) {
			t.Fatalf("failed to stage %s (%T)", action, err)
		}
		check()
	}
	for _, change := range []string{"slug", "tenant", "id", "version", "stale"} {
		row := published
		want := ErrPublication
		switch change {
		case "slug":
			row.Slug = "another"
		case "tenant":
			row.TenantID = "elsewhere"
		case "id":
			row.ID = ""
		case "version":
			row.Version = 0
		case "stale":
			row.Version++
			want = ErrVersionConflict
		}
		err := publish(func(p Publication) error { return p.Delete(row) })
		if !errors.Is(err, want) {
			t.Fatalf("invalid %s accepted (%T)", change, err)
		}
		check()
	}
	if err := publish(func(p Publication) error {
		current, err := p.Update(published)
		if err != nil {
			return err
		}
		return p.Delete(current)
	}); err != nil {
		t.Fatalf("valid replacement or delete failed (%T)", err)
	}
	if _, err = st.Get(ctx, published.ID); !errors.Is(err, ErrNotFound) {
		t.Fatal("delete did not commit")
	}
	if history, err := st.GetByVersion(ctx, "team", published.ID, 2); err != nil || history.Files[MainBotFile] != "changed" {
		t.Fatal("publication omitted its version snapshot")
	}
}

// A read from another collection can establish the snapshot used for a
// subsequent removal. An absent fallback is particularly important here.
// A platform insertion after the snapshot must make the team transaction
// conflict before it can delete the row, even across launch spellings.
func TestBotPublicationMongoFence(t *testing.T) {
	st, ctx, team, _ := newMongoStoreForTest(t)
	tx := credentialtx.NewMongo(st.coll.Database())
	create := func(tenant, slug string) (out BotSource, err error) {
		err = tx.Run(ctx, func(attempt context.Context) error {
			return InPublication(attempt, st, tenant, slug, func(p Publication) error {
				var err error
				out, err = p.Create(validSource(tenant, slug))
				return err
			})
		})
		return out, err
	}
	target, err := create("team-1", "demo_bot")
	if err != nil {
		t.Fatalf("cannot create initial bot (%T)", err)
	}
	var inserted, admitted bool
	err = tx.Run(team, func(attempt context.Context) error {
		if _, err := st.Get(attempt, target.ID); err != nil {
			return err
		}
		if _, err := create(PlatformTenantID, "demo-bot"); err != nil {
			return err
		}
		inserted = true
		return InPublication(attempt, st, target.TenantID, target.Slug, func(p Publication) error {
			admitted = true
			return p.Delete(target)
		})
	})
	var write mongo.ServerError
	conflicted := errors.Is(err, credentialtx.ErrConflict) || errors.As(err, &write) && write.HasErrorCode(112)
	if !inserted || admitted || !conflicted {
		t.Fatalf("stale snapshot did not conflict with the inserted fallback (%T)", err)
	}
	if _, err := st.Get(team, target.ID); err != nil {
		t.Fatal("stale removal committed")
	}
}
