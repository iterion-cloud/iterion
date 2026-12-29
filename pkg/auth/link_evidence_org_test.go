package auth

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/idpbind"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
	"github.com/iterion-cloud/iterion/pkg/auth/orgsso"
	"github.com/iterion-cloud/iterion/pkg/identity"
)

type callbackWrites struct {
	*mfa.MemoryStore
	records, observations, fences atomic.Int64
}

func (s *callbackWrites) RecordLinkEvidence(ctx context.Context, user, id string, prior *mfa.LinkEvidence, next mfa.LinkEvidence) error {
	s.records.Add(1)
	return s.MemoryStore.RecordLinkEvidence(ctx, user, id, prior, next)
}

func (s *callbackWrites) ObserveLinkEvidence(ctx context.Context, user, id string, prior, next mfa.LinkEvidence) (bool, error) {
	s.observations.Add(1)
	return s.MemoryStore.ObserveLinkEvidence(ctx, user, id, prior, next)
}

func (s *callbackWrites) FencePolicy(ctx context.Context, keys []string) error {
	s.fences.Add(1)
	return s.MemoryStore.FencePolicy(ctx, keys)
}

func TestLinkEvidenceOrgCallback(t *testing.T) {
	for _, mode := range []string{"BrowserOrg", "DesktopOrg"} {
		callbackCases(t, mode, true, mode == "DesktopOrg")
	}
}

func TestLinkEvidenceDeploymentCallback(t *testing.T) {
	for _, mode := range []string{"Browser", "Desktop"} {
		callbackCases(t, mode, false, mode == "Desktop")
	}
}

func callbackCases(t *testing.T, mode string, org, desktop bool) {
	t.Helper()
	for _, path := range []string{"ExistingLink", "NewAccount", "AutoLink"} {
		t.Run(mode+"/"+path, func(t *testing.T) {
			ctx := t.Context()
			var f *observeFixture
			var rec mfa.ProviderTrust
			var owner string
			ext := oidc.ExternalUser{Provider: "sso", Subject: "subject", Email: "callback@example.org"}
			key := mfa.DeploymentKey(ext.Provider)
			if org {
				fixture := newOrgLinkFixture(t, ext.Email)
				f, rec, owner = fixture.observeFixture, fixture.flag(t), fixture.u.ID
				ext.Provider, key = fixture.slug, fixture.org
				if path != "ExistingLink" {
					ext.Subject = "fresh-subject"
				}
				if path == "AutoLink" {
					// The fixture's flagged link protects its owner, on whose
					// account no auto-link is written: this one lands on an
					// account that holds a password alone.
					ext.Email = "auto-link@example.org"
					registered, err := f.a.Register(ctx, ext.Email, "synthetic fixture only", "U", "", "ua", "ip")
					checkRecord(t, err)
					owner = registered.User.ID
					f.row.AutoLinkOnEmail = true
					checkRecord(t, f.rows.Update(ctx, f.row))
					domains := orgsso.NewMemoryDomainStore()
					now := time.Now().UTC()
					checkRecord(t, domains.Create(ctx, orgsso.VerifiedDomain{ID: "verified", TenantID: f.row.TenantID, Domain: "example.org", VerifiedAt: &now, CreatedAt: now}))
					f.a.domains = domains
				}
			} else {
				f = newObserveFixture(t)
				binding := observedBinding(t, observeIssuer, observeIssuer+"/jwks")
				f.a.SetDeploymentBindings(map[string]idpbind.Binding{ext.Provider: binding.Config()})
				rec = flagDeployment(t, f, binding)
				switch path {
				case "ExistingLink":
					owner = idpTrustUser(t, f, ext.Email).ID
					ext.Subject = "subject-" + owner
				case "AutoLink":
					registered, err := f.a.Register(ctx, ext.Email, "synthetic fixture only", "U", "", "ua", "ip")
					checkRecord(t, err)
					owner = registered.User.ID
					f.a.trustedAutoLinkProviders = map[string]struct{}{ext.Provider: {}}
				}
			}
			if path == "NewAccount" {
				owner, ext.Email = "", "new-callback@example.org"
				if _, err := f.a.store.GetUserByEmail(ctx, ext.Email); !errors.Is(err, identity.ErrNotFound) {
					t.Fatalf("expected absent user, got %v", err)
				}
			}
			if path != "ExistingLink" {
				if _, err := f.a.store.GetOIDCLink(ctx, ext.Provider, ext.Subject); !errors.Is(err, identity.ErrNotFound) {
					t.Fatalf("expected absent link, got %v", err)
				}
			}
			ext.Proof = &oidc.IDProof{
				Subject: ext.Subject, Issuer: rec.Binding.Issuer, Binding: rec.Binding, ExchangeHTTPS: true,
				Key:        oidc.VerifiedKey{Alg: "PS384", RSABits: 3072, JWKSURL: rec.Binding.JWKS},
				Generation: oidc.TrustGeneration{Key: string(key), Epoch: rec.Epoch},
			}
			start := f.a.now().UTC().Truncate(time.Millisecond)
			now := start
			f.a.now = func() time.Time { return now }
			writes := &callbackWrites{MemoryStore: f.a.records.store.(*mfa.MemoryStore)}
			f.a.records.store = writes
			// touches is what a returning sign-in alone adds to the account's
			// conflict counter.
			var touches int64
			for i, method := range []string{"fido", "fido", "pwd"} {
				var before identity.User
				var timeline mfa.Timeline
				if i > 0 {
					var err error
					before, err = f.a.store.GetUser(ctx, owner)
					checkRecord(t, err)
					timeline, err = writes.ReadTimeline(ctx, owner)
					checkRecord(t, err)
				}
				runs, fences := f.runner.runs.Load(), writes.fences.Load()
				now = start.Add(time.Duration(i) * time.Second)
				ext.Proof.AMR = []string{method}
				var user string
				if desktop {
					var d DesktopLogin
					var err error
					if org {
						d, err = f.a.LoginWithExternalForOrgDesktop(ctx, ext, f.row.TenantID, f.row.ID, "ua", "ip")
					} else {
						d, err = f.a.LoginWithExternalDesktop(ctx, ext, "ua", "ip")
					}
					checkRecord(t, err)
					user = d.UserID
					if d.Primary == nil || d.Primary.IdP == nil || d.Primary.IdP.TrustKey != key || !slices.Equal(d.Primary.IdP.AMR, ext.Proof.AMR) {
						t.Fatalf("callback %d: missing evidence on deferred proof", i)
					}
				} else {
					var login LoginResult
					var err error
					if org {
						login, err = f.a.LoginWithExternalForOrg(ctx, ext, f.row.TenantID, f.row.ID, "ua", "ip")
					} else {
						login, err = f.a.LoginWithExternal(ctx, ext, "ua", "ip")
					}
					checkRecord(t, err)
					user = login.User.ID
				}
				// Account creation and auto-linking have their own transactions.
				// On returning logins, only org membership has a baseline act.
				wantRecords, wantObservations := int64(1), int64(0)
				if i > 0 {
					wantObservations = 1
					var wantRuns, wantFences int64
					if org {
						wantRuns++
					} // grantMembership
					if i == 2 {
						wantRecords++
						wantRuns++
						wantFences++
					}
					if got := f.runner.runs.Load() - runs; got != wantRuns {
						t.Fatalf("callback %d: transactions=%d, want %d", i, got, wantRuns)
					}
					if got := writes.fences.Load() - fences; got != wantFences {
						t.Fatalf("callback %d: policy fences=%d, want %d", i, got, wantFences)
					}
					after, err := f.a.store.GetUser(ctx, owner)
					checkRecord(t, err)
					// A replacement conflicts with every credential act on the
					// account; a watermark advance with none.
					if i == 1 {
						touches = after.Touch - before.Touch
					} else if got := after.Touch - before.Touch; got != touches+1 {
						t.Fatalf("the replacement touched the account %d times beside the sign-in's %d, want once", got-touches, touches)
					}
					if i == 1 {
						current, err := writes.ReadTimeline(ctx, owner)
						checkRecord(t, err)
						if before.CredentialVersion != after.CredentialVersion || !reflect.DeepEqual(timeline, current) {
							t.Fatal("watermark advance changed the credential version or timeline")
						}
					}
				}
				if writes.records.Load() != wantRecords || writes.observations.Load() != wantObservations {
					t.Fatalf("callback %d: cumulative records=%d observations=%d, want %d and %d", i, writes.records.Load(), writes.observations.Load(), wantRecords, wantObservations)
				}
				if i == 0 && path == "NewAccount" {
					u, err := f.a.store.GetUserByEmail(ctx, ext.Email)
					checkRecord(t, err)
					owner = u.ID
				}
				link, err := f.a.store.GetOIDCLink(ctx, ext.Provider, ext.Subject)
				checkRecord(t, err)
				if owner == "" || user != owner || link.UserID != owner {
					t.Fatalf("callback %d: login and link must belong to the expected account", i)
				}
				row, ok := loadHint(t, f, identity.User{ID: owner}, identity.LinkCredentialID(ext.Provider, ext.Subject))
				first := start
				if i == 2 {
					first = now
				}
				if !ok || row.Evidence.TrustKey != key || row.Evidence.Epoch != rec.Epoch || !slices.Equal(row.Evidence.AMR, ext.Proof.AMR) || !row.Evidence.VerifiedAt.Equal(now) || !row.FirstSeen.Equal(first) {
					t.Fatalf("callback %d: wrong persisted evidence", i)
				}
			}
		})
	}
}

// TestLinkEvidenceRehomedProvider: an org provider's link keeps the anchor it
// was bound with, in no org or under one its team has left (`iterion migrate
// orgs`, and its reverse then another run). The connector fences the record of
// the org the team has now: the link signs in and stores nothing.
func TestLinkEvidenceRehomedProvider(t *testing.T) {
	for _, mode := range []string{"Browser", "Desktop"} {
		for _, from := range []string{"NoOrg", "FormerOrg"} {
			t.Run(mode+"/"+from, func(t *testing.T) {
				ctx := t.Context()
				f := newObserveFixture(t)
				slug, now := f.row.OIDCSlug(), time.Now().UTC()
				f.evidence.Catalog = []ProviderFact{{ID: f.row.ID, TeamID: f.row.TenantID, Kind: orgsso.KindOIDC}}
				team, err := f.a.store.CreateTeam(ctx, identity.Team{ID: f.row.TenantID, Name: "Team", Slug: "team-1", CreatedAt: now})
				checkRecord(t, err)
				join := func(org string) mfa.ProviderKey {
					_, err := f.a.store.CreateOrg(ctx, identity.Org{ID: org, Name: org, Slug: org, CreatedAt: now})
					checkRecord(t, err)
					_, err = f.a.store.PatchTeam(ctx, team.ID, identity.TeamPatch{OrgID: &org})
					checkRecord(t, err)
					return mfa.OrgKey(org, slug)
				}
				bound := mfa.ProviderKey("unknown:" + slug)
				if from == "FormerOrg" {
					bound = join("org-former")
				}
				registered, err := f.a.Register(ctx, "rehomed@example.org", "synthetic fixture only", "U", "", "ua", "ip")
				checkRecord(t, err)
				u, link := registered.User, identity.LinkCredentialID(slug, "subject")
				checkRecord(t, f.a.store.UpsertOIDCLink(ctx, identity.OIDCLink{UserID: u.ID, Provider: slug, ProviderUserID: "subject", CreatedAt: now}))
				_, _, err = f.a.facts(ctx, u)
				checkRecord(t, err)

				f.org = join("org-current")
				if lt, ok := f.linkTrust(t, u, link); !ok || lt.Key != bound {
					t.Fatalf("the link's trust %+v (present %t), want the anchor it was bound with, %s", lt, ok, bound)
				}
				rec := orgLinkFixture{f, u, link, slug}.flag(t)
				ext := oidc.ExternalUser{Provider: slug, Subject: "subject", Email: u.Email, Proof: &oidc.IDProof{
					Subject: "subject", Issuer: rec.Binding.Issuer, Binding: rec.Binding, AMR: []string{"fido"}, ExchangeHTTPS: true,
					Key:        oidc.VerifiedKey{Alg: "PS384", RSABits: 3072, JWKSURL: rec.Binding.JWKS},
					Generation: oidc.TrustGeneration{Key: string(f.org), Epoch: rec.Epoch},
				}}
				if mode == "Desktop" {
					d, err := f.a.LoginWithExternalForOrgDesktop(ctx, ext, f.row.TenantID, f.row.ID, "ua", "ip")
					checkRecord(t, err)
					if d.UserID != u.ID || d.Primary == nil || d.Primary.FactorID != link || d.Primary.IdP != nil {
						t.Fatalf("the deferred proof %+v, want the plain link", d.Primary)
					}
				} else {
					login, err := f.a.LoginWithExternalForOrg(ctx, ext, f.row.TenantID, f.row.ID, "ua", "ip")
					checkRecord(t, err)
					if login.User.ID != u.ID || login.AccessToken == "" {
						t.Fatal("the link opened no session")
					}
				}
				if row, ok := loadHint(t, f, u, link); ok {
					t.Fatalf("evidence stored under a record the link does not name: %+v", row)
				}
			})
		}
	}
}
