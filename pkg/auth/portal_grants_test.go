package auth

import (
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
	"github.com/iterion-cloud/iterion/pkg/auth/orgsso"
	"github.com/iterion-cloud/iterion/pkg/identity"
)

func legacyService(t *testing.T, f *recordFixture) *Service {
	t.Helper()
	s := bootService(t, "", false)
	s.store = grantGuard{Store: f.store}
	s.sessions = f.sessions
	f.sessions.SetClock(f.b.Now)
	s.now = f.b.Now
	s.records.backfill = f.b
	return s
}

func extraGrantWitnesses(t *testing.T) {
	removalWitnesses(t)
	claimWitnesses(t)
	for _, test := range []string{"W167/Grants", "W125/Grants/Slice1", "W41/Grants/Slice1"} {
		t.Run(test, func(t *testing.T) {
			f := newRecordsFixture(t, "a")
			ctx := t.Context()
			f.link(t, "a", f.slug, "", f.now.Add(-time.Hour))
			s := legacyService(t, f)
			root := SessionRoot{ID: "first"}
			if test == "W41/Grants/Slice1" {
				first, err := s.LoginWithExternal(ctx, oidc.ExternalUser{Provider: f.slug, Subject: "a", Email: "a@example.org"}, "ua", "ip")
				checkRecord(t, err)
				id, err := s.signer.Verify(first.AccessToken)
				checkRecord(t, err)
				root = SessionRoot{ID: id.SessionLineage, Generation: id.SessionGeneration}
			} else {
				checkRecord(t, f.sessions.CreateSession(ctx, Session{ID: root.ID, UserID: "a", IssuedAt: f.now.Add(-time.Hour), ExpiresAt: f.now.Add(24 * time.Hour)}))
			}
			made, err := s.LinkExternalToUser(ctx, oidc.ExternalUser{Provider: "google", Subject: "g", Email: "a@example.org"}, "a", root.ID, root.Generation)
			checkRecord(t, err)
			if !made {
				t.Fatal("missing linked identity")
			}
			for _, link := range [][2]string{{f.slug, "a"}, {"google", "g"}} {
				row, err := f.store.GetOIDCLink(ctx, link[0], link[1])
				checkRecord(t, err)
				if !row.Bound() || !row.Provenance.Credential.Anchors.Equal(mfa.Anchors{f.anchor}) {
					t.Fatal("lost authority on first read")
				}
				if test == "W125/Grants/Slice1" && link[0] == "google" && !row.Provenance.Credential.Unproven {
					t.Fatal("session link trusted without a step-up")
				}
			}
		})
	}
	t.Run("W45/Grants/Slice1", func(t *testing.T) {
		f := newRecordsFixture(t, "a", "b", "c")
		f.link(t, "a", f.slug, "", f.now.Add(-time.Hour))
		f.grant(t, "a", "")
		f.grant(t, "b", "a")
		f.grant(t, "c", "b")
		f.load(t, "c")
		for _, user := range []string{"a", "b", "c"} {
			f.expectGrant(t, user, mfa.Anchors{f.anchor})
		}
	})
	t.Run("W148/Grants/Slice1", func(t *testing.T) {
		f := newRecordsFixture(t, "a")
		_, err := f.store.CreateTeam(t.Context(), identity.Team{ID: "T2", Slug: "second", OrgID: "X"})
		checkRecord(t, err)
		f.history.Catalog = append(f.history.Catalog, ProviderFact{ID: "q", TeamID: "T2", Kind: orgsso.KindOIDC})
		provider := (orgsso.OrgSSOProvider{ID: "q"}).OIDCSlug()
		f.link(t, "a", provider, "", f.now.Add(-time.Hour))
		f.grant(t, "a", "")
		checkRecord(t, f.store.UpsertMembership(t.Context(), identity.Membership{TeamID: "T2", UserID: "a", Role: identity.RoleMember, Source: identity.MembershipSourceOIDCSSO}))
		f.load(t, "a")
		team, err := f.store.GetMembership(t.Context(), "a", "T")
		checkRecord(t, err)
		org, err := f.store.GetOrgMembership(t.Context(), "a", "X")
		checkRecord(t, err)
		if len(team.Provenance.Anchors) > 0 || !org.Provenance.Anchors.Equal(mfa.Anchors{mfa.ProviderAnchor("X", provider)}) {
			t.Fatal("wrong cross-team provenance")
		}
	})
	t.Run("W155/Grants/Slice1", func(t *testing.T) {
		f := newRecordsFixture(t, "a")
		f.history.Catalog[0].DefaultRole = identity.RoleMember
		f.grant(t, "a", "")
		f.link(t, "a", f.slug, "L", f.now)
		f.load(t, "a")
		team, err := f.store.GetMembership(t.Context(), "a", "T")
		checkRecord(t, err)
		org, err := f.store.GetOrgMembership(t.Context(), "a", "X")
		checkRecord(t, err)
		if len(team.Provenance.Anchors) > 0 || !org.Provenance.Anchors.Equal(mfa.Anchors{f.anchor}) {
			t.Fatal("team role cap wrongly inherited at org")
		}
	})
	for _, test := range []string{"W85", "W127", "W93", "W177"} {
		t.Run(test+"/Grants/Slice1", func(t *testing.T) {
			f := newRecordsFixture(t, "a", "owner")
			ctx := t.Context()
			f.link(t, "a", "github", "", f.now.Add(-time.Hour))
			f.history.Catalog = append(f.history.Catalog, ProviderFact{ID: "github", TeamID: "T", Kind: orgsso.KindGitHub})
			role := identity.RoleMember
			if test == "W93" || test == "W177" {
				role = identity.RoleAdmin
			}
			granted := identity.Membership{TeamID: "T", UserID: "a", Role: role, Source: identity.MembershipSourceGitHubSSO}
			if test == "W177" {
				granted.InvitedBy = "owner"
			}
			checkRecord(t, f.store.UpsertMembership(ctx, granted))
			checkRecord(t, f.store.UpsertOrgMembership(ctx, identity.OrgMembership{UserID: "a", OrgID: "X", Role: identity.OrgRoleMember}))
			f.b.eager = test == "W127"
			f.load(t, "a")
			team, err := f.store.GetMembership(ctx, "a", "T")
			checkRecord(t, err)
			org, err := f.store.GetOrgMembership(ctx, "a", "X")
			checkRecord(t, err)
			want := mfa.Anchors{mfa.ProviderAnchor("X", "github")}
			if team.Role != role || org.Role != identity.OrgRoleMember || !team.Provenance.Anchors.Equal(want) || !org.Provenance.Anchors.Equal(want) {
				t.Fatal("GitHub source or role lost")
			}
		})
	}
	t.Run("W192/Grants/Slice1", func(t *testing.T) {
		f := newRecordsFixture(t, "a", "b")
		f.history.Catalog = nil
		f.link(t, "a", f.slug, "", f.now.Add(-time.Hour))
		f.grant(t, "a", "")
		f.signIn("a")
		f.grant(t, "b", "a")
		f.load(t, "b")
		f.expectGrant(t, "b", mfa.Anchors{"unknown:" + f.slug})
	})
	for _, test := range []string{"W198", "W206", "W305"} {
		t.Run(test+"/Grants/Slice1", func(t *testing.T) {
			f := newRecordsFixture(t, "a")
			if test == "W206" {
				f.link(t, "a", f.slug, "", f.now.Add(-time.Hour))
			}
			p := &identity.AccountProvenance{}
			if test == "W198" {
				p.SetPassword("original", bootstrapPassword(1, true), f.now)
			}
			hash := "other"
			_, err := f.store.PatchUser(t.Context(), "a", identity.UserPatch{PasswordHash: &hash, Provenance: p})
			checkRecord(t, err)
			claim := f.now
			if test == "W198" {
				claim = time.Time{}
			}
			user, _, err := f.b.LoadProvenance(t.Context(), f.store, "a", claim, false)
			checkRecord(t, err)
			if !user.Provenance.Password.Anchors.Contains(mfa.Mail) || user.Provenance.Password.Designated {
				t.Fatal("legacy password rewrite widened trust")
			}
		})
	}
	for _, test := range []string{"W216", "W225", "W236", "W256", "W261"} {
		t.Run(test+"/Grants/Slice1", func(t *testing.T) {
			f := newRecordsFixture(t, "a")
			f.link(t, "a", f.slug, "L", f.now)
			hash := "base"
			_, err := f.store.PatchUser(t.Context(), "a", identity.UserPatch{PasswordHash: &hash})
			checkRecord(t, err)
			before, a := f.load(t, "a")
			if rec := trustRecord(t, f.history, f.anchor); !rec.Exists() || rec.Stood() || len(before.Provenance.Links) != 1 || a.Protected() {
				t.Fatal("initial provider-off record missing")
			}
			protected := test == "W216" || test == "W225" || test == "W256"
			switch test {
			case "W216", "W225":
				standTrust(t, f.history, f.anchor, f.now)
				if test == "W225" {
					// Recording the same provider for a second account must not
					// erase an existing trust history.
					_, err := f.history.Trust().EnsureOff(t.Context(), mfa.ProviderKey(f.anchor), f.now)
					checkRecord(t, err)
					if !trustRecord(t, f.history, f.anchor).Stood() {
						t.Fatal("recording a provider again erased its trust history")
					}
				}
			case "W256":
				loseTrustHistory(f.history)
				f.history.Catalog = nil
			case "W261":
				f.history.Catalog = nil
			}
			checkRecord(t, f.store.DeleteOIDCLink(t.Context(), f.slug, "a"))
			user, a := f.load(t, "a")
			if len(user.Provenance.Removed) != 1 || len(user.Provenance.Links) != 0 || a.Protected() != protected || a.MailedPassword("P", 2).Anchors.Contains(mfa.Mail) != protected {
				t.Fatal("legacy removal changed protection")
			}
		})
	}
	t.Run("W128/Grants/Slice1", func(t *testing.T) {
		f := newRecordsFixture(t, "a")
		f.link(t, "a", f.slug, "", f.now.Add(-time.Hour))
		f.link(t, "a", "google", "L", f.now)
		_, a := f.load(t, "a")
		g, err := f.store.GetOIDCLink(t.Context(), "google", "a")
		checkRecord(t, err)
		c := g.Provenance.Credential
		if !c.SessionWritten || !c.AccountCap.Equal(mfa.Anchors{f.anchor}) || !c.Anchors.Equal(mfa.Anchors{f.anchor}) || a.Trusts(mfa.ScopeForOrg("Y"), c.Anchors) {
			t.Fatal("migrated session trust widened")
		}
	})
	t.Run("W68/Grants/Slice1", func(t *testing.T) {
		f := newRecordsFixture(t, "a")
		f.link(t, "a", f.slug, "", f.now)
		_, a := f.load(t, "a")
		if len(a.Credentials) != 1 || !a.Credentials[0].Anchors.Equal(mfa.Anchors{f.anchor, mfa.Mail}) || a.Protected() || len(a.MailedPassword("P", 1).Anchors) != 0 {
			t.Fatal("auto-link widened account protection")
		}
	})
	t.Run("W291/Grants/Slice1", func(t *testing.T) {
		s, u := passwordFixture(t, true)
		for range 3 {
			replaceBoundHash(t, s, u, initialPassword)
			var err error
			u, _, err = s.facts(t.Context(), bootUser(t, s))
			checkRecord(t, err)
			if len(u.Provenance.Password.Anchors) != 0 || !u.Provenance.Password.Designated {
				t.Fatal("rebind weakened current password")
			}
		}
	})
}
