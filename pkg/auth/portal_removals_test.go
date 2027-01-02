package auth

import (
	"errors"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
	"github.com/iterion-cloud/iterion/pkg/identity"
)

func removalWitnesses(t *testing.T) {
	t.Run("W58/Grants", func(t *testing.T) {
		s, u := passwordFixture(t, false)
		ctx := t.Context()
		before := signInForAct(t, s, u, initialPassword)
		ext := oidc.ExternalUser{Provider: "google", Subject: "g", Email: u.Email}
		write, err := s.ConnectExternal(ctx, ext, u.ID, before.SessionLineage, before.SessionGeneration)
		checkRecord(t, err)
		if !write.Created {
			t.Fatal("link missing")
		}
		old, ok, err := s.sessions.LiveLineageSession(ctx, u.ID, before.SessionLineage)
		if err != nil || !ok {
			t.Fatal("missing starting lineage")
		}
		armBoot(t, s)
		after := completeEnrollment(t, s, before)
		checkRecord(t, s.endLineage(ctx, old, true))
		checkRecord(t, s.UndoLinkWrite(ctx, write))
		moved, err := s.store.GetOIDCLink(ctx, ext.Provider, ext.Subject)
		checkRecord(t, err)
		if moved.SessionLineage != after.SessionLineage || !moved.Bound() {
			t.Fatal("replacement lost moved link")
		}
		ext.Subject = "g2"
		if _, err = s.ConnectExternal(ctx, ext, u.ID, before.SessionLineage, before.SessionGeneration); err == nil {
			t.Fatal("late callback from prior root accepted")
		}
		checkRecord(t, s.endLineage(ctx, old, true))
		if _, err = s.store.GetOIDCLink(ctx, "google", "g"); err != nil {
			t.Fatal("reuse of previous lineage erased transferred link")
		}
		current, ok, err := s.sessions.LiveLineageSession(ctx, u.ID, after.SessionLineage)
		if err != nil || !ok {
			t.Fatal("missing transferred lineage")
		}
		checkRecord(t, s.endLineage(ctx, current, true))
		if _, err = s.store.GetOIDCLink(ctx, "google", "g"); !errors.Is(err, identity.ErrNotFound) {
			t.Fatal("reuse of current lineage left link")
		}
	})
	t.Run("W281/Grants", func(t *testing.T) {
		for _, kind := range []string{"logout", "password", "reuse"} {
			s, u := unmanagedPasswordFixture(t, false)
			ctx := t.Context()
			old := signInForAct(t, s, u, initialPassword)
			session, ok, err := s.sessions.LiveLineageSession(ctx, u.ID, old.SessionLineage)
			if err != nil || !ok {
				t.Fatal("missing initial lineage")
			}
			switch kind {
			case "logout":
				_, err = s.EndSessionsAndWhatTheyMinted(WithIdentity(ctx, old), u.ID, nil)
			case "password":
				_, err = s.ChangePassword(WithIdentity(ctx, old), u.ID, initialPassword, replacementPassword, "ua", "ip")
			case "reuse":
				err = s.endLineage(ctx, session, true)
			}
			checkRecord(t, err)
			expectEnded(t, s, old)
			if _, err = s.ConnectExternal(ctx, oidc.ExternalUser{Provider: "google", Subject: "g", Email: u.Email}, u.ID, old.SessionLineage, old.SessionGeneration); err == nil {
				t.Fatalf("%s allowed late link", kind)
			}
		}
	})
	t.Run("W83/Grants/Slice1", func(t *testing.T) {
		s, u := passwordFixture(t, false)
		ctx := t.Context()
		id := signInForAct(t, s, u, initialPassword)
		ext := oidc.ExternalUser{Provider: "google", Subject: "g", Email: u.Email}
		w, err := s.ConnectExternal(ctx, ext, u.ID, id.SessionLineage, id.SessionGeneration)
		checkRecord(t, err)
		checkRecord(t, s.UndoLinkWrite(ctx, w))
		checkRecord(t, s.UndoLinkWrite(ctx, w))
		if len(bootUser(t, s).Provenance.Removed) != 1 {
			t.Fatal("undo did not retain exactly one link record")
		}
	})
}
