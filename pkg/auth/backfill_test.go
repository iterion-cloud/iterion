package auth

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/orgsso"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/migrate"
)

func TestProvenance(t *testing.T) {
	bootstrapWitnesses(t)
	portalWitnesses(t)
	passwordWitnesses(t)
	grantWitnesses(t)
	lineageWitnesses(t)
	roleWitnesses(t)
}

type recordFixture struct {
	store        *identity.MemoryStore
	sessions     *MemorySessionStore
	history      *MemoryEvidence
	now          time.Time
	b            Backfill
	slug, anchor string
}

func checkRecord(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func newRecordsFixture(t *testing.T, ids ...string) *recordFixture {
	t.Helper()
	f := &recordFixture{store: identity.NewMemoryStore(), sessions: NewMemorySessionStore(), now: time.Unix(1780000000, 0).UTC()}
	f.slug = (orgsso.OrgSSOProvider{ID: "p"}).OIDCSlug()
	f.anchor = mfa.ProviderAnchor("X", f.slug)
	f.history = &MemoryEvidence{Catalog: []ProviderFact{{ID: "p", TeamID: "T", Kind: orgsso.KindOIDC, DefaultRole: identity.RoleAdmin}}}
	factors := mfa.NewMemoryStore()
	f.b = Backfill{Evidence: f.history, Sessions: f.sessions, Hints: factors.LinkEvidence, Now: func() time.Time { return f.now },
		Held: func(ctx context.Context, id string, _ func(time.Time, []string) bool) ([]mfa.Credential, error) {
			return mfa.HeldCredentials(ctx, factors, id)
		}}
	for _, id := range ids {
		_, err := f.store.CreateUser(t.Context(), identity.User{ID: id, Email: id + "@example.org", CreatedAt: f.now.Add(-time.Hour), Status: identity.UserStatusActive})
		checkRecord(t, err)
	}
	_, err := f.store.CreateTeam(t.Context(), identity.Team{ID: "T", Slug: "team", OrgID: "X"})
	checkRecord(t, err)
	return f
}

func (f *recordFixture) load(t *testing.T, id string) (identity.User, mfa.Account) {
	t.Helper()
	u, a, err := f.b.LoadProvenance(t.Context(), f.store, id, time.Time{}, false)
	checkRecord(t, err)
	return u, a
}
func (f *recordFixture) link(t *testing.T, user, slug, session string, at time.Time) {
	t.Helper()
	checkRecord(t, f.store.UpsertOIDCLink(t.Context(), identity.OIDCLink{
		Provider: slug, ProviderUserID: user, UserID: user, SessionLineage: session, CreatedAt: at,
	}))
}

func (f *recordFixture) signIn(id string) {
	r := AuditFact{Actor: id, Action: "auth.login.succeeded"}
	r.Meta.Provider = f.slug
	f.history.Trail = append(f.history.Trail, r)
}

func (f *recordFixture) grant(t *testing.T, id, actor string) {
	t.Helper()
	checkRecord(t, f.store.UpsertMembership(t.Context(), identity.Membership{
		UserID: id, InvitedBy: actor, TeamID: "T", Role: identity.RoleAdmin,
	}))
	checkRecord(t, f.store.UpsertOrgMembership(t.Context(), identity.OrgMembership{
		UserID: id, OrgID: "X", Role: identity.OrgRoleAdmin,
	}))
}

func (f *recordFixture) expectGrant(t *testing.T, id string, want mfa.Anchors) {
	t.Helper()
	row, err := f.store.GetMembership(t.Context(), id, "T")
	checkRecord(t, err)
	org, err := f.store.GetOrgMembership(t.Context(), id, "X")
	checkRecord(t, err)
	for _, grant := range []*identity.GrantProvenance{row.Provenance, org.Provenance} {
		if !grantBound(grant, "admin") || !grant.Anchors.Equal(want) {
			t.Fatal("incorrect grant provenance")
		}
	}
}
func grantWitnesses(t *testing.T) {
	t.Run("W142/Grants/Slice1", func(t *testing.T) {
		f := newRecordsFixture(t, "a")
		f.link(t, "a", f.slug, "", f.now.Add(-time.Hour))
		f.grant(t, "a", "")
		f.load(t, "a")
		f.expectGrant(t, "a", mfa.Anchors{f.anchor})
	})
	for _, test := range []struct {
		id         string
		historical bool
	}{{"W143", false}, {"W191", true}} {
		t.Run(test.id+"/Grants/Slice1", func(t *testing.T) {
			f := newRecordsFixture(t, "a")
			f.link(t, "a", "github", "", f.now.Add(-time.Hour))
			if test.historical {
				event := AuditFact{Action: "org_sso.deleted", Tenant: "X"}
				event.Meta.Kind = "github"
				f.history.Trail = []AuditFact{event}
			} else {
				f.history.Catalog = append(f.history.Catalog, ProviderFact{ID: "g", TeamID: "T", Kind: orgsso.KindGitHub})
			}
			checkRecord(t, f.store.UpsertOrgMembership(t.Context(), identity.OrgMembership{UserID: "a", OrgID: "X", Role: identity.OrgRoleAdmin}))
			f.load(t, "a")
			row, err := f.store.GetOrgMembership(t.Context(), "a", "X")
			checkRecord(t, err)
			if row.Provenance == nil || !row.Provenance.Anchors.Equal(mfa.Anchors{mfa.ProviderAnchor("X", "github")}) {
				t.Fatal("GitHub source forgotten")
			}
		})
	}
	t.Run("W157/Grants/Slice1", func(t *testing.T) {
		for _, audit := range []bool{false, true} {
			f := newRecordsFixture(t, "a", "b")
			f.signIn("a")
			actor := "a"
			if audit {
				actor = ""
				f.history.Trail = append(f.history.Trail, AuditFact{Actor: "a", Target: "b", Tenant: "T", Action: "member.role_changed"})
			}
			f.grant(t, "b", actor)
			f.load(t, "b")
			f.expectGrant(t, "b", mfa.Anchors{f.anchor})
		}
	})
	t.Run("W178/Grants/Slice1", func(t *testing.T) {
		for _, first := range []string{"b", "c"} {
			for _, cycle := range []bool{true, false} {
				f := newRecordsFixture(t, "a", "b", "c")
				f.signIn("a")
				if cycle {
					f.grant(t, "a", "c")
				}
				f.grant(t, "b", "a")
				f.grant(t, "c", "b")
				f.load(t, first)
				f.load(t, "c")
				f.expectGrant(t, "c", mfa.Anchors{f.anchor})
				_, _, changed, err := f.b.apply(t.Context(), f.store, "c", time.Time{}, false)
				checkRecord(t, err)
				if changed {
					t.Fatal("second visit modified a grant")
				}
			}
		}
	})
	t.Run("W201/Grants/Slice1", func(t *testing.T) {
		f := newRecordsFixture(t, "a", "b")
		f.grant(t, "b", "")
		f.load(t, "b")
		row, err := f.store.GetMembership(t.Context(), "b", "T")
		checkRecord(t, err)
		row.Provenance = identity.NewGrantProvenance("member", f.now, mfa.Anchors{"existing"})
		checkRecord(t, f.store.UpsertMembership(t.Context(), row))
		f.signIn("a")
		f.history.Trail = append(f.history.Trail, AuditFact{Actor: "a", Target: "b", Tenant: "T", Action: "member.role_changed"})
		f.load(t, "b")
		updated, err := f.store.GetMembership(t.Context(), "b", "T")
		checkRecord(t, err)
		if !updated.Provenance.Anchors.Equal(mfa.Anchors{mfa.Mail, f.anchor, "existing"}) {
			t.Fatal("older role rewrite washed grant evidence")
		}
		if err = f.store.AnnotateMembership(t.Context(), row, row.Provenance); !errors.Is(err, identity.ErrProvenanceChanged) {
			t.Fatal("stale annotation accepted")
		}
	})
}

func lineageWitnesses(t *testing.T) {
	t.Run("W141/Grants", func(t *testing.T) {
		f := newRecordsFixture(t, "a")
		f.link(t, "a", f.slug, "", f.now.Add(-time.Hour))
		ctx := t.Context()
		checkRecord(t, f.sessions.CreateSession(ctx, Session{ID: "s", UserID: "a", IssuedAt: f.now.Add(-time.Hour)}))
		checkRecord(t, f.store.CreateInvitation(ctx, identity.Invitation{ID: "i", TeamID: "T", InvitedBy: "a", Role: identity.RoleAdmin}))
		f.load(t, "a")
		checkRecord(t, f.store.DeleteOIDCLink(ctx, f.slug, "a"))
		f.load(t, "a")
		inv, err := f.store.GetInvitation(ctx, "i")
		checkRecord(t, err)
		records, err := f.sessions.ProofRecords(ctx, "a")
		checkRecord(t, err)
		if inv.Provenance == nil || !inv.Provenance.Anchors.Contains(f.anchor) || len(records) != 1 || !records[0].valid("session") {
			t.Fatal("first read incomplete")
		}
		proof := records[0].Assurance.Proofs[0]
		if !proof.At.IsZero() || proof.Level != mfa.AAL1 || !proof.Anchors.Contains(f.anchor) {
			t.Fatal("lineage stand-in was refreshed")
		}
	})
	for _, tc := range []struct {
		id    string
		eager bool
	}{{"W147", true}, {"W174", false}} {
		t.Run(tc.id+"/Grants", func(t *testing.T) {
			f := newRecordsFixture(t, "a")
			f.b.eager = tc.eager
			f.signIn("a")
			f.link(t, "a", "google", "L", f.now)
			_, a := f.load(t, "a")
			if len(a.Credentials) != 1 || !a.Credentials[0].Anchors.Contains(f.anchor) || len(a.AccountTrust()) != 0 || a.Credentials[0].AccountCap == nil {
				t.Fatal("historical sign-in widened trust")
			}
		})
	}
	t.Run("W175/Grants", func(t *testing.T) {
		f := newRecordsFixture(t, "a")
		f.link(t, "a", "google", "", f.now)
		_, a := f.load(t, "a")
		a.Marked = true
		if !a.RecoveryPending() {
			t.Fatal("auto-link not treated as mail")
		}
	})
	t.Run("W200/Grants/Slice1", func(t *testing.T) {
		f := newRecordsFixture(t, "a")
		f.link(t, "a", f.slug, "", f.now.Add(-time.Hour))
		f.load(t, "a")
		checkRecord(t, f.store.DeleteOIDCLink(t.Context(), f.slug, "a"))
		f.link(t, "a", "google", "", f.now)
		checkRecord(t, f.sessions.CreateSession(t.Context(), Session{ID: "s", UserID: "a", IssuedAt: f.now.Add(-time.Hour)}))
		f.load(t, "a")
		records, err := f.sessions.ProofRecords(t.Context(), "a")
		checkRecord(t, err)
		if !mfa.ProofAnchors(records[0].Assurance.Proofs).Equal(mfa.Anchors{mfa.Mail, f.anchor}) {
			t.Fatal("late record lost first read")
		}
		old := records[0]
		successor := ProofRecord{ID: "next", UserID: "a", Lineage: "s", IssuedAt: f.now}
		changes := planProofs(f.sessions, "session", []ProofRecord{successor, old}, nil, f.now, f.now)
		if len(changes) != 1 || !reflect.DeepEqual(changes[0].assurance, *old.Assurance) {
			t.Fatal("successor lost lineage")
		}
	})
	t.Run("W202/Grants", func(t *testing.T) {
		f := newRecordsFixture(t, "a")
		for _, kind := range []string{"session", "pat"} {
			cutoff := f.now.Add(-migrate.ClockSkew)
			for _, at := range []time.Time{cutoff.Add(-time.Millisecond), cutoff, f.now, time.Time{}} {
				rows := []ProofRecord{{ID: "record", UserID: "a", IssuedAt: at, CreatedAt: at}}
				changes := planProofs(nil, kind, rows, nil, f.now, f.now)
				if len(changes) != 1 {
					t.Fatal("record not annotated")
				}
				a := changes[0].assurance
				pat := kind == "pat"
				want := mfa.Full
				if !at.Before(cutoff) || at.IsZero() {
					want = mfa.Restricted
					if pat {
						want = mfa.Refused
					}
				}
				d := mfa.Evaluate(mfa.Request{AccountID: "a", Root: "record", Use: mfa.Check, Scope: mfa.AccountScope(), Carried: a, PAT: pat, Now: f.now})
				if d.Outcome != want {
					t.Fatalf("claim comparison for %s gave %v want %v", kind, d.Outcome, want)
				}
			}
		}
	})
	t.Run("W204/Grants", func(t *testing.T) {
		f := newRecordsFixture(t, "a")
		f.history.Catalog = nil
		f.link(t, "a", f.slug, "", f.now.Add(-time.Hour))
		_, a := f.load(t, "a")
		if len(a.AccountTrust()) > 0 || a.Trusts(mfa.ScopeForOrg("X"), a.Credentials[0].Anchors) {
			t.Fatal("deleted provider trusted")
		}
	})
	t.Run("W217/Grants", func(t *testing.T) {
		f := newRecordsFixture(t, "a")
		p := &identity.AccountProvenance{}
		p.SetPassword("previous", bootstrapPassword(1, true), f.now)
		after := "replacement"
		_, err := f.store.PatchUser(t.Context(), "a", identity.UserPatch{PasswordHash: &after, Provenance: p})
		checkRecord(t, err)
		f.link(t, "a", "google", "L", f.now)
		u, a := f.load(t, "a")
		if !u.Provenance.PasswordStamp.Matches("password", after) || u.Provenance.Password.Designated || !slices.ContainsFunc(a.Credentials, func(c mfa.Credential) bool { return c.Method == mfa.KindLink && c.Anchors.Contains(mfa.Mail) }) {
			t.Fatal("mismatched hash did not reach new link")
		}
	})
	t.Run("W269/Grants", func(t *testing.T) {
		for _, history := range []bool{true, false} {
			f := newRecordsFixture(t, "a")
			f.link(t, "a", f.slug, "", f.now.Add(-time.Hour))
			f.load(t, "a")
			checkRecord(t, f.store.DeleteOIDCLink(t.Context(), f.slug, "a"))
			f.history.Catalog = nil
			if !history {
				loseTrustHistory(f.history)
			}
			u, a := f.load(t, "a")
			if a.Sticky == history || len(u.Provenance.Removed) != 1 {
				t.Fatal("provider-off or lost-history interpretation wrong")
			}
		}
	})
}
func roleWitnesses(t *testing.T) {
	for _, tc := range []struct {
		id                                    string
		before, flag, snapshot, revoked, want bool
	}{
		{"W229", false, true, false, false, false},
		{"W237", false, true, true, false, true},
		{"W502", false, true, true, true, false},
		{"W603", true, true, false, false, true},
		{"W803", true, true, true, true, false},
	} {
		t.Run(tc.id+"/Grants", func(t *testing.T) {
			f := newRecordsFixture(t, "a")
			patch := identity.UserPatch{IsSuperAdmin: &tc.flag}
			if tc.revoked {
				p := &identity.AccountProvenance{}
				p.SetPlatformRole(false, f.now)
				patch.Provenance = p
			}
			_, err := f.store.PatchUser(t.Context(), "a", patch)
			checkRecord(t, err)
			claim := f.now
			if tc.before {
				claim = time.Time{}
			}
			u, _, err := f.b.LoadProvenance(t.Context(), f.store, "a", claim, tc.snapshot)
			checkRecord(t, err)
			if u.IsSuperAdmin != tc.want {
				t.Fatal("platform flag bypassed claim or writer")
			}
		})
	}
}

// A rejected last CAS must roll the entire account migration back.
type conflictRecords struct{ *identity.MemoryStore }

var errConflictRecords = errors.New("injected stale evidence")

func (conflictRecords) AnnotateInvitation(context.Context, identity.Invitation, *identity.GrantProvenance) error {
	return errConflictRecords
}

func TestBackfillAtomic(t *testing.T) {
	f := newRecordsFixture(t, "a")
	f.link(t, "a", f.slug, "", f.now)
	checkRecord(t, f.store.CreateInvitation(t.Context(), identity.Invitation{ID: "inv", InvitedBy: "a", TeamID: "T", Role: identity.RoleMember}))
	_, _, err := f.b.LoadProvenance(t.Context(), conflictRecords{f.store}, "a", time.Time{}, false)
	if !errors.Is(err, errConflictRecords) {
		t.Fatal("missing failure")
	}
	u, err := f.store.GetUser(t.Context(), "a")
	checkRecord(t, err)
	link, err := f.store.GetOIDCLink(t.Context(), f.slug, "a")
	checkRecord(t, err)
	if u.Provenance != nil || link.Provenance != nil || trustRecord(t, f.history, f.anchor).Exists() {
		t.Fatal("partial migration published")
	}
}
