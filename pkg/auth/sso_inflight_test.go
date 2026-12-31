package auth

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
	"github.com/iterion-cloud/iterion/pkg/auth/orgsso"
	"github.com/iterion-cloud/iterion/pkg/identity"
)

// noPATs is a personal access token store holding none.
type noPATs struct{}

func (noPATs) RevokeAllByUser(context.Context, string, time.Time) (int64, error) { return 0, nil }

// grantOnLinkRead runs grant once, right after the first read of the armed
// SSO link — an SSO sign-in in flight, past its link read, when the
// reconcile's grant ends the account's links and raises its generation.
type grantOnLinkRead struct {
	identity.Store
	grant atomic.Pointer[func()]
}

func (w *grantOnLinkRead) GetOIDCLink(ctx context.Context, provider, subject string) (identity.OIDCLink, error) {
	l, err := w.Store.GetOIDCLink(ctx, provider, subject)
	if f := w.grant.Swap(nil); err == nil && f != nil {
		(*f)()
	}
	return l, err
}

// An SSO sign-in in flight when GrantUnderRevocation ends the account's
// links and raises its generation (review S1) keeps no session — web, org
// and desktop, on both stores: the sign-in reads its session root before
// it reads the link again, so it is refused (the link gone) or mints under
// a root the raise covers.
func TestAnSSOSignInInFlightDoesNotSurviveTheGrant(t *testing.T) {
	for _, set := range proofStoreSets(t) {
		for _, path := range []string{"web", "org", "desktop"} {
			t.Run(set.name+"/"+path, func(t *testing.T) {
				ctx := context.Background()
				w := &grantOnLinkRead{Store: set.users}
				svc, err := NewService(Config{
					Store: w, Sessions: set.sessions, Signer: proofTestSigner(t), SignupMode: SignupOpen,
					RefreshTTL: time.Hour, Mailer: &captureMailer{}, PublicURL: "https://iterion.invalid", EmailChanges: set.changes,
				})
				if err != nil {
					t.Fatal(err)
				}
				orgs := orgsso.NewMemoryStore()
				svc.orgSSO = orgs
				team, err := set.users.CreateTeam(ctx, identity.Team{ID: fmt.Sprintf("team-%s-%s", set.name, path), Name: "Acme", Slug: "acme-" + path})
				if err != nil {
					t.Fatal(err)
				}
				if err := orgs.Create(ctx, orgsso.OrgSSOProvider{ID: "prov1", TenantID: team.ID, Kind: orgsso.KindOIDC, Enabled: true, IssuerURL: "https://sso.acme.example", ClientID: "iterion", DefaultRole: identity.RoleMember, CreatedAt: time.Now()}); err != nil {
					t.Fatal(err)
				}
				r, err := svc.Register(ctx, "linked-"+path+"@example.org", "the-right-password-1", "", "", "ua", "ip")
				if err != nil {
					t.Fatal(err)
				}
				ext := oidc.ExternalUser{Provider: "github", Subject: "gh-" + path, Email: "someone-" + path + "@example.net"}
				if path == "org" {
					ext.Provider = "oidc-org-prov1"
				}
				if err := set.users.UpsertOIDCLink(ctx, identity.OIDCLink{Provider: ext.Provider, ProviderUserID: ext.Subject, UserID: r.User.ID, Email: ext.Email, CreatedAt: time.Now().UTC()}); err != nil {
					t.Fatal(err)
				}
				grant := func() {
					if _, err := svc.GrantUnderRevocation(ctx, r.User.ID, noPATs{}, func(context.Context) error { return nil }); err != nil {
						t.Error(err)
					}
				}
				w.grant.Store(&grant)
				var res LoginResult
				switch path {
				case "web":
					res, err = svc.LoginWithExternal(ctx, ext, "ua", "ip")
				case "org":
					res, err = svc.LoginWithExternalForOrg(ctx, ext, team.ID, "prov1", "ua", "ip")
				case "desktop":
					var d DesktopLogin
					d, err = svc.LoginWithExternalDesktop(ctx, ext, "ua", "ip")
					if err == nil {
						res, err = svc.RedeemDesktopLogin(ctx, d, "ua", "ip")
					}
				}
				if err == nil {
					if _, rerr := svc.Refresh(ctx, res.RefreshToken, "ua", "ip"); rerr == nil {
						t.Fatal("an SSO sign-in in flight during the grant kept a session that refreshes")
					}
				} else if !errors.Is(err, ErrSSOLinkRemoved) && !errors.Is(err, ErrSessionRevoked) {
					t.Fatalf("the sign-in in flight: %v, want it refused (link removed) or its session revoked", err)
				}
			})
		}
	}
}

// A stream of org SSO sign-ins — each also writing a membership, which
// widens the window — racing GrantUnderRevocation (review S5) keeps no
// session, over several rounds.
func TestSSOSignInsRacingTheGrantKeepNoSession(t *testing.T) {
	ctx := context.Background()
	svc, teamID := orgServiceFixture(t, identity.RoleMember)
	for round := 0; round < 20; round++ {
		u, _, err := svc.CreateUserAndPersonalTeam(ctx, fmt.Sprintf("raced-%d@example.org", round), "Raced", "the-right-password-1", false, identity.UserStatusActive)
		if err != nil {
			t.Fatal(err)
		}
		ext := oidc.ExternalUser{Provider: "oidc-org-prov1", Subject: fmt.Sprintf("kc-%d", round), Email: u.Email}
		if err := svc.store.UpsertOIDCLink(ctx, identity.OIDCLink{Provider: ext.Provider, ProviderUserID: ext.Subject, UserID: u.ID, Email: u.Email, CreatedAt: time.Now().UTC()}); err != nil {
			t.Fatal(err)
		}
		var mu sync.Mutex
		var tokens []string
		stop := make(chan struct{})
		var wg sync.WaitGroup
		for range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					select {
					case <-stop:
						return
					default:
					}
					if res, err := svc.LoginWithExternalForOrg(ctx, ext, teamID, "prov1", "ua", "ip"); err == nil {
						mu.Lock()
						tokens = append(tokens, res.RefreshToken)
						mu.Unlock()
					}
				}
			}()
		}
		time.Sleep(2 * time.Millisecond)
		if _, err := svc.GrantUnderRevocation(ctx, u.ID, noPATs{}, func(context.Context) error { return nil }); err != nil {
			t.Fatal(err)
		}
		close(stop)
		wg.Wait()
		for _, tok := range tokens {
			if _, err := svc.Refresh(ctx, tok, "ua", "ip"); err == nil {
				t.Fatalf("round %d: an SSO sign-in racing the grant kept a session that refreshes", round)
			}
		}
	}
}
