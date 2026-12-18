package auth

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
	"github.com/iterion-cloud/iterion/pkg/auth/orgsso"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
)

func removalFixture(t *testing.T) (*Service, LoginResult, Identity) {
	t.Helper()
	_, fixture := testActs(t)
	users := identity.NewMemoryStore()
	sessions := NewMemorySessionStore()
	acts := NewMemoryCredentialActs(nil, fixture.ring, time.Second, time.Hour)
	records, err := NewRecords(mfa.NewMemoryStore(), fixture.ring.(mfa.KeyRing), acts, Backfill{Sessions: sessions}, mfa.Options{})
	if err != nil {
		t.Fatal(err)
	}
	signer := newTestService(t, SignupOpen).signer
	svc, err := NewService(Config{Store: users, Sessions: sessions, Records: records, Signer: signer, SignupMode: SignupOpen, RefreshTTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	opened, err := svc.Register(t.Context(), "ending@example.test", "only-a-synthetic-fixture", "Fixture", "", "ua", "ip")
	if err != nil {
		t.Fatal(err)
	}
	actor, err := signer.Verify(opened.AccessToken)
	if err != nil {
		t.Fatal(err)
	}
	return svc, opened, actor
}

func TestW2800RetiredLogoutWritesNothing(t *testing.T) {
	svc, result, id := removalFixture(t)
	ctx := t.Context()
	row := func() identity.User {
		u, err := svc.store.GetUser(ctx, id.UserID)
		if err != nil {
			t.Fatal(err)
		}
		return u
	}
	start := row()
	if ok, err := svc.LogoutOf(ctx, result.RefreshToken, "another"); err != nil || ok {
		t.Fatal("mismatched lineage ended")
	}
	if err := svc.Logout(ctx, result.RefreshToken); err != nil {
		t.Fatal(err)
	}
	first := row()
	if first.StandingStamp != start.StandingStamp+1 || first.CredentialVersion != start.CredentialVersion {
		t.Fatal("wrong sign-out stamp")
	}
	for range 2 {
		if err := svc.Logout(ctx, result.RefreshToken); err != nil {
			t.Fatal(err)
		}
	}
	after := row()
	if first.Touch != after.Touch || first.StandingStamp != after.StandingStamp {
		t.Fatal("retired presentation moved account")
	}
	if n := len(svc.records.acts.history.(*memoryHistory).rows); n != 1 {
		t.Fatalf("%d acts for a single ending", n)
	}
}

func TestW2601ReuseRetiresTheLastRemovableLinkOnce(t *testing.T) {
	svc, result, id := removalFixture(t)
	ctx := t.Context()
	session, err := svc.sessionByHash(ctx, HashRefreshToken(result.RefreshToken))
	if err != nil {
		t.Fatal(err)
	}
	if err = svc.Logout(ctx, result.RefreshToken); err != nil {
		t.Fatal(err)
	}
	if err := svc.store.UpsertOIDCLink(ctx, identity.OIDCLink{UserID: id.UserID, Provider: "test", ProviderUserID: "subject", SessionLineage: session.lineage(), CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	before, _ := svc.store.GetUser(ctx, id.UserID)
	for range 2 {
		if err := svc.reuseDetected(ctx, session); !errors.Is(err, ErrSessionRevoked) {
			t.Fatal(err)
		}
	}
	after, err := svc.store.GetUser(ctx, id.UserID)
	if err != nil || after.StandingStamp != before.StandingStamp+1 || after.TokenRevocationFloor != before.TokenRevocationFloor {
		t.Fatal("reuse repeated or raised token floor")
	}
	if links, err := svc.store.ListOIDCLinksByUser(ctx, id.UserID); err != nil || len(links) != 0 {
		t.Fatal("retired lineage still owns a removable link")
	}
}

func TestW2403AccountEndingAndRetry(t *testing.T) {
	svc, _, id := removalFixture(t)
	ctx, err := WithActID(WithIdentity(t.Context(), id), "")
	if err != nil {
		t.Fatal(err)
	}
	before, _ := svc.store.GetUser(ctx, id.UserID)
	for range 2 {
		end, err := svc.EndSessionsAndWhatTheyMinted(ctx, id.UserID, nil)
		if err != nil || !end.Raised {
			t.Fatalf("ending: %+v %v", end, err)
		}
	}
	after, err := svc.store.GetUser(ctx, id.UserID)
	if err != nil || after.StandingStamp != before.StandingStamp+1 || after.TokenRevocationFloor != before.TokenRevocationFloor+1 || after.CredentialVersion != before.CredentialVersion {
		t.Fatal("sign-out everywhere did not move exactly its own floors")
	}
	if _, err := svc.CheckStanding(ctx, id); err == nil {
		t.Fatal("session stands after sign-out everywhere")
	}
}

type uncertainRemoval struct{ credentialtx.Runner }

func (r uncertainRemoval) Run(ctx context.Context, fn func(context.Context) error) error {
	if err := r.Runner.Run(ctx, fn); err != nil {
		return err
	}
	return ErrCredentialNotDurable
}

func TestRemovalOutcomeNeedsEvidenceAndCountsOnlyOnce(t *testing.T) {
	svc, _, id := removalFixture(t)
	a := svc.records.acts
	h := &testHistory{actHistory: a.history, localOnly: true}
	a.history = h
	a.runner = uncertainRemoval{a.runner}
	var log bytes.Buffer
	svc.logger = iterlog.New(iterlog.LevelError, &log)
	count := 0
	svc.SetRemovalCounter(func(kind string) {
		if kind != "sign_out_everywhere" {
			t.Error("wrong kind")
		}
		count++
	})
	ctx, err := WithActID(WithIdentity(t.Context(), id), "")
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		end, err := svc.EndSessionsAndWhatTheyMinted(ctx, id.UserID, nil)
		if !RemovalApplied(err) || !end.Raised {
			t.Fatalf("primary-only ending: %+v %v", end, err)
		}
	}
	if count != 1 || strings.Count(log.String(), "access removal not durable") != 1 || !strings.Contains(log.String(), "account="+id.UserID+" kind=sign_out_everywhere target="+id.UserID+" at=") {
		t.Fatal("missing or duplicate operator signal")
	}
	h.localOnly = false
	if _, err := svc.EndSessionsAndWhatTheyMinted(ctx, id.UserID, nil); err != nil {
		t.Fatal(err)
	}
	h.failRead = true
	if _, err := svc.EndSessionsAndWhatTheyMinted(ctx, id.UserID, nil); !errors.Is(err, ErrCredentialNotDurable) || RemovalApplied(err) {
		t.Fatal("unreadable history was reported as done")
	}
}

func TestW149PasswordlessReuseKeepsOldestProvider(t *testing.T) {
	passwordlessReuse(t, "oidc-org-p")
}

func TestW2601PasswordlessReuseKeepsOldestRequiredLink(t *testing.T) {
	passwordlessReuse(t, "google")
}

func passwordlessReuse(t *testing.T, first string) {
	t.Helper()
	svc, result, actor := removalFixture(t)
	ctx := t.Context()
	session, err := svc.sessionByHash(ctx, HashRefreshToken(result.RefreshToken))
	if err != nil {
		t.Fatal(err)
	}
	empty := ""
	if _, err := svc.store.PatchUser(ctx, actor.UserID, identity.UserPatch{PasswordHash: &empty}); err != nil {
		t.Fatal(err)
	}
	for i, provider := range []string{first, "github"} {
		row := identity.OIDCLink{UserID: actor.UserID, Provider: provider, ProviderUserID: provider, SessionLineage: session.lineage(), CreatedAt: time.Unix(int64(i+1), 0)}
		if err := svc.store.UpsertOIDCLink(ctx, row); err != nil {
			t.Fatal(err)
		}
	}
	before, err := svc.store.GetUser(ctx, actor.UserID)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := svc.reuseDetected(ctx, session); !errors.Is(err, ErrSessionRevoked) {
			t.Fatal(err)
		}
		rows, err := svc.store.ListOIDCLinksByUser(ctx, actor.UserID)
		if err != nil || len(rows) != 1 || rows[0].Provider != first {
			t.Fatal("the first sign-in link was not preserved")
		}
		u, err := svc.store.GetUser(ctx, actor.UserID)
		if err != nil || u.StandingStamp != before.StandingStamp+1 {
			t.Fatal("retained link counted as removable")
		}
	}
}

func TestW190RemovalComputesTheOldGrantBeforeDeletingItsOnlySource(t *testing.T) {
	for _, kind := range []string{"signout", "undo", "reuse"} {
		t.Run(kind, func(t *testing.T) {
			svc, opened, actor := removalFixture(t)
			ctx := WithIdentity(t.Context(), actor)
			u, err := svc.store.GetUser(ctx, actor.UserID)
			if err != nil {
				t.Fatal(err)
			}
			// No login audit row. The provider and its link are the only
			// remaining evidence for the old unannotated personal grant.
			svc.records.backfill.Evidence = &MemoryEvidence{Catalog: []ProviderFact{{ID: "p", TeamID: u.DefaultTeamID, Kind: orgsso.KindOIDC}}}
			slug := (orgsso.OrgSSOProvider{ID: "p"}).OIDCSlug()
			anchor := mfa.ProviderAnchor(u.DefaultOrgID, slug)
			row := identity.OIDCLink{UserID: u.ID, Provider: slug, ProviderUserID: "external", SessionLineage: actor.SessionLineage, CreatedAt: time.Now()}
			if kind == "undo" {
				c := historicLink(row, u.CreatedAt, anchor)
				c.SessionWritten = true
				row.Provenance = row.BindLink(c, time.Now())
				row.Provenance.Flow = "F"
			}
			if err := svc.store.UpsertOIDCLink(ctx, row); err != nil {
				t.Fatal(err)
			}
			// A second, distinct memory store implements the projection
			// used for personal grants, including staged writes and CAS.
			pats := NewMemorySessionStore()
			if err := pats.CreateSession(ctx, Session{ID: "old", UserID: u.ID, IssuedAt: time.Now()}); err != nil {
				t.Fatal(err)
			}
			svc.records.backfill.PATs = pats
			switch kind {
			case "undo":
				w := LinkWrite{Created: true, flow: "F", userID: u.ID, lineage: actor.SessionLineage, ext: oidc.ExternalUser{Provider: slug, Subject: "external"}}
				if err := svc.UndoLinkWrite(ctx, w); err != nil {
					t.Fatal(err)
				}
			case "signout":
				if _, err := svc.EndSessionsAndWhatTheyMinted(ctx, u.ID, nil); err != nil {
					t.Fatal(err)
				}
			case "reuse":
				session, err := svc.sessionByHash(ctx, HashRefreshToken(opened.RefreshToken))
				if err != nil {
					t.Fatal(err)
				}
				if err := svc.reuseDetected(ctx, session); !errors.Is(err, ErrSessionRevoked) {
					t.Fatal(err)
				}
			}
			if _, err := svc.store.GetOIDCLink(ctx, slug, row.ProviderUserID); !errors.Is(err, identity.ErrNotFound) {
				t.Fatalf("surviving link: %v", err)
			}
			records, err := pats.ProofRecords(ctx, u.ID)
			if err != nil || len(records) != 1 || !records[0].valid("pat") || !mfa.ProofAnchors(records[0].Assurance.Proofs).Contains(anchor) {
				t.Fatal("the single historical provider was lost")
			}
		})
	}
}

func TestW281RetiredLineageCannotLink(t *testing.T) {
	for _, kind := range []string{"signout", "password", "reuse"} {
		t.Run(kind, func(t *testing.T) {
			svc, opened, actor := removalFixture(t)
			ctx := t.Context()
			u, err := svc.store.GetUser(ctx, actor.UserID)
			if err != nil {
				t.Fatal(err)
			}
			other, err := svc.Login(ctx, u.Email, "only-a-synthetic-fixture", "ua", "ip")
			if err != nil {
				t.Fatal(err)
			}
			owner, err := svc.signer.Verify(other.AccessToken)
			if err != nil {
				t.Fatal(err)
			}
			adm := WithIdentity(WithAdmission(ctx, u), owner)
			switch kind {
			case "signout":
				if _, err := svc.EndSessionsAndWhatTheyMinted(adm, u.ID, nil); err != nil {
					t.Fatal(err)
				}
			case "password":
				if _, err := svc.ChangePassword(adm, u.ID, "only-a-synthetic-fixture", "second-synthetic-fixture", "ua", "ip"); err != nil {
					t.Fatal(err)
				}
			case "reuse":
				session, err := svc.sessionByHash(ctx, HashRefreshToken(opened.RefreshToken))
				if err != nil {
					t.Fatal(err)
				}
				if err := svc.reuseDetected(ctx, session); !errors.Is(err, ErrSessionRevoked) {
					t.Fatal(err)
				}
			}
			if _, err := svc.CheckStanding(ctx, actor); !errors.Is(err, ErrSessionRevoked) {
				t.Fatalf("old session: %v", err)
			}
			ext := oidc.ExternalUser{Provider: "github", Subject: "external", Email: u.Email}
			if ok, err := svc.LinkExternalToUser(WithIdentity(WithAdmission(ctx, u), actor), ext, u.ID, actor.SessionLineage, actor.SessionGeneration); ok || !errors.Is(err, ErrSessionRevoked) {
				t.Fatalf("stale link: %v", err)
			}
			if _, err := svc.store.GetOIDCLink(ctx, ext.Provider, ext.Subject); !errors.Is(err, identity.ErrNotFound) {
				t.Fatal("old session linked an identity")
			}
		})
	}
}
