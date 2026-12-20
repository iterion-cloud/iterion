package auth

import (
	"errors"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
	"github.com/iterion-cloud/iterion/pkg/identity"
)

func linkFixture(t *testing.T, s *Service, id Identity, ext oidc.ExternalUser) LinkWrite {
	t.Helper()
	ctx := t.Context()
	if s.StepUpArmed() {
		p := pendingAccountLink(t, s, id, ext.Provider)
		var err error
		ctx, err = s.ResumeLink(ctx, p)
		checkRecord(t, err)
	}
	w, err := s.ConnectExternal(ctx, ext, id.UserID, id.SessionLineage, id.SessionGeneration)
	if err != nil || !w.Created {
		t.Fatalf("link: %v", err)
	}
	return w
}

func TestRecordedLinkUndo(t *testing.T) {
	a, b, _, u := memoryActPods(t)
	ctx := t.Context()
	id := signInForAct(t, a, u, challengeFixturePassword)
	ext := oidc.ExternalUser{Provider: "github", Subject: "one", Email: u.Email}
	// The database committed the row but the callback never saw success.
	a.records.acts.runner = &dispatchAcknowledgement{Runner: a.records.acts.runner, at: 1}
	lost, err := a.ConnectExternal(ctx, ext, id.UserID, id.SessionLineage, id.SessionGeneration)
	if !errors.Is(err, ErrCredentialNotDurable) {
		t.Fatalf("expected unknown write, got %v", err)
	}
	if _, err = b.store.GetOIDCLink(ctx, ext.Provider, ext.Subject); err != nil {
		t.Fatal("commit did not land")
	}
	checkRecord(t, a.UndoLinkWrite(ctx, lost))
	if _, err = b.store.GetOIDCLink(ctx, ext.Provider, ext.Subject); !errors.Is(err, identity.ErrNotFound) {
		t.Fatal("lost response left a live link")
	}
	after, err := b.store.GetUser(ctx, u.ID)
	checkRecord(t, err)
	if len(after.Provenance.Removed) != 1 || len(after.Provenance.Links) != 0 {
		t.Fatal("undo discarded the link's contribution")
	}
	replacement := linkFixture(t, b, id, ext)
	checkRecord(t, a.UndoLinkWrite(ctx, lost))
	row, err := a.store.GetOIDCLink(ctx, ext.Provider, ext.Subject)
	if err != nil || !row.Bound() || row.Provenance.Flow != replacement.flow {
		t.Fatal("undo consumed the replacement")
	}
}

func TestRecordedLinkRelink_W260(t *testing.T) {
	a, b, admin, u := memoryActPods(t)
	ctx := t.Context()
	id := signInForAct(t, a, u, challengeFixturePassword)
	ext := oidc.ExternalUser{Provider: "github", Subject: "one", Email: u.Email}
	w := linkFixture(t, a, id, ext)
	checkRecord(t, b.UndoLinkWrite(ctx, w))
	u, err := b.store.GetUser(ctx, u.ID)
	checkRecord(t, err)
	reset, err := b.ResetAccount(ctx, admin, u)
	checkRecord(t, err)
	change, err := a.ChangePasswordPending(ctx, u.Email, reset.Temporary, replacementPassword, "ua", "ip")
	checkRecord(t, err)
	if change.Restricted {
		t.Fatal("designated owner was restricted")
	}
	askReset(t, a, u)
	change, err = a.ConfirmPasswordReset(ctx, "synthetic", "mail-recovery-new", "ua", "ip")
	checkRecord(t, err)
	id, err = a.signer.Verify(change.AccessToken)
	checkRecord(t, err)
	if !change.Restricted || a.MayProveRemovedLink(ctx, id, "google") || !a.MayProveRemovedLink(ctx, id, ext.Provider) {
		t.Fatal("wrong relink scope")
	}
	other := ext
	other.Subject = "different"
	if _, err = a.ConnectExternal(ctx, other, id.UserID, id.SessionLineage, id.SessionGeneration); !errors.Is(err, ErrRestricted) {
		t.Fatalf("different subject: %v", err)
	}
	linkFixture(t, a, id, ext)
}

func TestRecordedLinkUnlink_W2101_W2009(t *testing.T) {
	parallelUnlink(t, memoryActPods)
}

func parallelUnlink(t *testing.T, pods atomicPods) {
	for _, expire := range []bool{false, true} {
		name := "W2101"
		if expire {
			name = "W2009"
		}
		t.Run(name, func(t *testing.T) {
			a, b, _, _ := pods(t)
			ctx := t.Context()
			first := oidc.ExternalUser{Provider: "google", Subject: "one", Email: "oidc-only@example.org"}
			second := oidc.ExternalUser{Provider: "github", Subject: "two", Email: first.Email}
			b.trustedAutoLinkProviders = map[string]struct{}{"github": {}}
			login := func(s *Service, ext oidc.ExternalUser) Identity {
				session, err := s.LoginWithExternal(ctx, ext, "ua", "ip")
				checkRecord(t, err)
				id, err := s.signer.Verify(session.AccessToken)
				checkRecord(t, err)
				return id
			}
			google, github := login(a, first), login(b, second)
			if google.UserID != github.UserID {
				t.Fatal("different accounts")
			}
			betweenAdmissionAndWrite(t, a, func() {
				if expire {
					a.now = func() time.Time { return github.ExpiresAt }
					return
				}
				checkRecord(t, b.UnlinkExternal(WithIdentity(ctx, google), google.UserID, second.Provider, second.Subject))
			})
			err := a.UnlinkExternal(WithIdentity(ctx, github), github.UserID, first.Provider, first.Subject)
			if err == nil {
				t.Fatal("unlink removed last method or used an expired bearer")
			}
			links, err := a.ListSSOLinks(ctx, google.UserID)
			checkRecord(t, err)
			if expire && len(links) != 2 || !expire && (len(links) != 1 || links[0].Provider != first.Provider) {
				t.Fatal("wrong identities survived")
			}
			if login(b, first).UserID != google.UserID {
				t.Fatal("original identity lost")
			}
		})
	}
}

func TestRecordedLinkRootTransfer_W2005(t *testing.T) {
	a, b, _, u := memoryActPods(t)
	ctx := t.Context()
	id, session, finish := heldEnrollment(t, a, u)
	ext := oidc.ExternalUser{Provider: "github", Subject: "one", Email: u.Email}
	linkFixture(t, b, id, ext)
	result, err := finish()
	checkRecord(t, err)
	if result.Session == nil {
		t.Fatal("no successor")
	}
	successor, err := b.signer.Verify(result.Session.AccessToken)
	checkRecord(t, err)
	if _, err = b.Refresh(ctx, session.RefreshToken, "ua", "ip"); err == nil {
		t.Fatal("retired credential refreshed")
	}
	row, err := b.store.GetOIDCLink(ctx, ext.Provider, ext.Subject)
	if err != nil || row.SessionLineage == id.SessionLineage || row.SessionLineage != successor.SessionLineage || row.WriterGeneration != successor.SessionGeneration {
		t.Fatal("link did not follow replacement root")
	}
	_, v, err := a.StandingFor(ctx, successor, mfa.ReadOwnProfile)
	if err != nil || v.Restricted() {
		t.Fatalf("new lineage did not stand: %v", err)
	}
}
