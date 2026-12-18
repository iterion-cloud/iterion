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

// raiseHook runs the armed hook right after every generation raise that
// lands: the instant an SSO sign-in reading its session root then finds
// the raise behind it, and its link as the end left it.
type raiseHook struct {
	SessionStore
	hook atomic.Pointer[func()]
}

func (r *raiseHook) RecordAccountRevocation(ctx context.Context, userID string, at time.Time, floorLinks bool) (int64, error) {
	g, err := r.SessionStore.RecordAccountRevocation(ctx, userID, at, floorLinks)
	if f := r.hook.Load(); err == nil && f != nil {
		(*f)()
	}
	return g, err
}

// standsFor answers whether the session res opened still stands for
// account userID once the end is over: its access token's standing or its
// refresh. A session of another account (an org IdP onboarding a new one)
// is not the account's.
func standsFor(ctx context.Context, svc *Service, res LoginResult, userID string) bool {
	if res.User.ID != userID {
		return false
	}
	svc.WaitRevocationPasses()
	if id, err := svc.signer.Verify(res.AccessToken); err == nil {
		if _, err := svc.CheckStanding(ctx, id); err == nil {
			return true
		}
	}
	_, err := svc.Refresh(ctx, res.RefreshToken, "ua", "ip")
	return err == nil
}

// endFixture is an account with an intruder's SSO link, and a service whose
// session store runs a hook right after each generation raise.
type endFixture struct {
	svc    *Service
	hook   *raiseHook
	userID string
	ext    oidc.ExternalUser
	teamID string
}

func newEndFixture(t *testing.T, set proofStores, name, path string, sessionWritten bool) endFixture {
	t.Helper()
	ctx := context.Background()
	hook := &raiseHook{SessionStore: set.sessions}
	svc, err := NewService(Config{
		Store: set.users, Sessions: hook, Signer: proofTestSigner(t), SignupMode: SignupInviteOnly,
		RefreshTTL: time.Hour, Mailer: &captureMailer{}, PublicURL: "https://iterion.invalid", EmailChanges: set.changes,
	})
	if err != nil {
		t.Fatal(err)
	}
	orgs := orgsso.NewMemoryStore()
	svc.orgSSO = orgs
	nonce := fmt.Sprintf("%s-%d", name, time.Now().UnixNano())
	team, err := set.users.CreateTeam(ctx, identity.Team{ID: "team-" + nonce, Name: "Acme", Slug: "acme-" + nonce})
	if err != nil {
		t.Fatal(err)
	}
	if err := orgs.Create(ctx, orgsso.OrgSSOProvider{ID: "prov1", TenantID: team.ID, Kind: orgsso.KindOIDC, Enabled: true, IssuerURL: "https://sso.acme.example", ClientID: "iterion", DefaultRole: identity.RoleMember, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	u, _, err := svc.CreateUserAndPersonalTeam(ctx, "victim-"+nonce+"@example.org", "Victim", "the-right-password-1", true, identity.UserStatusActive)
	if err != nil {
		t.Fatal(err)
	}
	ext := oidc.ExternalUser{Provider: "github", Subject: "intruder-" + nonce, Email: "intruder-" + nonce + "@example.net"}
	if path == "org" {
		ext.Provider = "oidc-org-prov1"
	}
	link := identity.OIDCLink{Provider: ext.Provider, ProviderUserID: ext.Subject, UserID: u.ID, Email: ext.Email, CreatedAt: time.Now().UTC()}
	if sessionWritten {
		link.SessionLineage = "intruder-lineage-" + nonce
	}
	if err := set.users.UpsertOIDCLink(ctx, link); err != nil {
		t.Fatal(err)
	}
	return endFixture{svc: svc, hook: hook, userID: u.ID, ext: ext, teamID: team.ID}
}

// signIn runs the intruder's SSO sign-in along path; a desktop sign-in is
// redeemed by redeem, after the end.
func (f endFixture) signIn(ctx context.Context, path string) (LoginResult, func() (LoginResult, error), error) {
	switch path {
	case "org":
		res, err := f.svc.LoginWithExternalForOrg(ctx, f.ext, f.teamID, "prov1", "ua", "ip")
		return res, nil, err
	case "desktop":
		d, err := f.svc.LoginWithExternalDesktop(ctx, f.ext, "ua", "ip")
		if err != nil {
			return LoginResult{}, nil, err
		}
		return LoginResult{}, func() (LoginResult, error) { return f.svc.RedeemDesktopLogin(ctx, d, "ua", "ip") }, nil
	}
	res, err := f.svc.LoginWithExternal(ctx, f.ext, "ua", "ip")
	return res, nil, err
}

// relink writes the intruder's link again, as a session of the intruder
// still live then would (LinkExternalToUser).
func (f endFixture) relink(ctx context.Context, users identity.Store) error {
	return users.UpsertOIDCLink(ctx, identity.OIDCLink{Provider: f.ext.Provider, ProviderUserID: f.ext.Subject, UserID: f.userID, Email: f.ext.Email, CreatedAt: time.Now().UTC(), SessionLineage: "intruder-relink"})
}

// endOps are the ends of what an account minted that remove SSO links:
// the grant (every link, before its write and after it — the intruder,
// signed in during the write, links its identity again) and sign out
// everywhere (the session-written links).
var endOps = []struct {
	name           string
	sessionWritten bool
	run            func(ctx context.Context, f endFixture, users identity.Store) error
}{
	{"grant", false, func(ctx context.Context, f endFixture, users identity.Store) error {
		_, err := f.svc.GrantUnderRevocation(ctx, f.userID, noPATs{}, func(ctx context.Context) error { return f.relink(ctx, users) })
		return err
	}},
	{"sign-out-everywhere", true, func(ctx context.Context, f endFixture, _ identity.Store) error {
		_, err := f.svc.EndSessionsAndWhatTheyMinted(ctx, f.userID, noPATs{})
		return err
	}},
}

// An SSO sign-in of the intruder run right after each generation raise of
// an end — its session root reads the raise behind it, its link as the end
// left it — keeps no session of the account: web, org and desktop, on both
// stores, for the grant and for sign out everywhere. The links end before
// the raise, so the sign-in finds its link gone.
func TestAnSSOSignInRightAfterTheRaiseKeepsNoSession(t *testing.T) {
	for _, set := range proofStoreSets(t) {
		for _, op := range endOps {
			for _, path := range []string{"web", "org", "desktop"} {
				t.Run(set.name+"/"+op.name+"/"+path, func(t *testing.T) {
					ctx := context.Background()
					f := newEndFixture(t, set, set.name+"-"+op.name+"-"+path, path, op.sessionWritten)
					var mu sync.Mutex
					var minted []LoginResult
					var redeem []func() (LoginResult, error)
					var raises int
					hook := func() {
						res, later, err := f.signIn(ctx, path)
						mu.Lock()
						defer mu.Unlock()
						raises++
						switch {
						case err == nil && later != nil:
							redeem = append(redeem, later)
						case err == nil:
							minted = append(minted, res)
						case !errors.Is(err, ErrSSOLinkRemoved) && !errors.Is(err, ErrSessionRevoked) && !errors.Is(err, ErrSignupClosed) && !errors.Is(err, ErrLinkRequiresConsent):
							t.Errorf("the sign-in right after a raise: %v, want it refused", err)
						}
					}
					f.hook.hook.Store(&hook)
					if err := op.run(ctx, f, set.users); err != nil {
						t.Fatal(err)
					}
					f.hook.hook.Store(nil)
					if raises == 0 {
						t.Fatal("the end raised no generation: the hook never ran")
					}
					for _, r := range redeem {
						if res, err := r(); err == nil {
							minted = append(minted, res)
						}
					}
					for _, res := range minted {
						if standsFor(ctx, f.svc, res, f.userID) {
							t.Fatalf("an SSO sign-in right after the %s's raise keeps a session of the account", op.name)
						}
					}
				})
			}
		}
	}
}

// A stream of the intruder's SSO sign-ins racing an end keeps no session
// of the account, over rounds, on both stores.
func TestSSOSignInsRacingAnEndKeepNoSession(t *testing.T) {
	for _, set := range proofStoreSets(t) {
		for _, op := range endOps {
			t.Run(set.name+"/"+op.name, func(t *testing.T) {
				rounds := 20
				if set.name == "mongo" {
					rounds = 10
				}
				survivors := 0
				for round := range rounds {
					ctx := context.Background()
					f := newEndFixture(t, set, fmt.Sprintf("%s-race-%s-%d", set.name, op.name, round), "web", op.sessionWritten)
					var mu sync.Mutex
					var minted []LoginResult
					stop := make(chan struct{})
					var wg sync.WaitGroup
					for range 8 {
						wg.Add(1)
						go func() {
							defer wg.Done()
							for {
								select {
								case <-stop:
									return
								default:
								}
								if res, err := f.svc.LoginWithExternal(ctx, f.ext, "ua", "ip"); err == nil {
									mu.Lock()
									minted = append(minted, res)
									mu.Unlock()
								}
							}
						}()
					}
					time.Sleep(5 * time.Millisecond)
					if err := op.run(ctx, f, set.users); err != nil {
						t.Fatal(err)
					}
					time.Sleep(5 * time.Millisecond)
					close(stop)
					wg.Wait()
					for _, res := range minted {
						if standsFor(ctx, f.svc, res, f.userID) {
							survivors++
						}
					}
				}
				if survivors != 0 {
					t.Fatalf("%d SSO sessions racing the %s survived it over %d rounds, want none", survivors, op.name, rounds)
				}
			})
		}
	}
}

// mintingPATs holds the account's live personal access tokens; a session
// still live before the raise mints one right after the first revocation.
type mintingPATs struct {
	mu    sync.Mutex
	live  int64
	calls int
}

func (p *mintingPATs) RevokeAllByUser(context.Context, string, time.Time) (int64, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := p.live
	p.live = 0
	p.calls++
	if p.calls == 1 {
		p.live = 1
	}
	return n, nil
}

// A personal access token a session minted between the first revocation of
// the tokens and the raise does not outlive the end: the tokens end again
// after the raise.
func TestATokenMintedBeforeTheRaiseDoesNotOutliveTheEnd(t *testing.T) {
	ctx := context.Background()
	svc := newTestService(t, SignupOpen)
	r, err := svc.Register(ctx, "minted@example.org", "the-right-password-1", "", "", "ua", "ip")
	if err != nil {
		t.Fatal(err)
	}
	pats := &mintingPATs{live: 2}
	ended, err := svc.EndSessionsAndWhatTheyMinted(ctx, r.User.ID, pats)
	if err != nil || !ended.Raised {
		t.Fatalf("the end: %+v %v", ended, err)
	}
	if pats.live != 0 {
		t.Fatalf("%d personal access token(s) live after the end, want none: one minted before the raise outlives it", pats.live)
	}
	if ended.PATs != 3 {
		t.Fatalf("the end counts %d tokens revoked, want 3 (2 before the raise, 1 after)", ended.PATs)
	}
}

// failingLinks fails every SSO link listing and session-link removal.
type failingLinks struct{ identity.Store }

func (failingLinks) ListOIDCLinksByUser(context.Context, string) ([]identity.OIDCLink, error) {
	return nil, errors.New("links store down")
}

func (failingLinks) DeleteSessionOIDCLinks(context.Context, string, string) (int64, error) {
	return 0, errors.New("links store down")
}

// A link store that does not answer does not keep the sessions alive: the
// raise runs, the failure is returned, and MintedEnd says the raise landed.
func TestAnEndWhoseLinkStepFailsStillEndsTheSessions(t *testing.T) {
	ctx := context.Background()
	users := identity.NewMemoryStore()
	svc, err := NewService(Config{Store: users, Sessions: NewMemorySessionStore(), Signer: proofTestSigner(t), SignupMode: SignupOpen, RefreshTTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	r, err := svc.Register(ctx, "down@example.org", "the-right-password-1", "", "", "ua", "ip")
	if err != nil {
		t.Fatal(err)
	}
	svc.store = failingLinks{Store: users}
	ended, err := svc.EndSessionsAndWhatTheyMinted(ctx, r.User.ID, nil)
	if err == nil || !ended.Raised {
		t.Fatalf("an end whose link step fails: %+v %v, want the raise landed and the failure returned", ended, err)
	}
	svc.store = users
	if _, err := svc.Refresh(ctx, r.RefreshToken, "ua", "ip"); err == nil {
		t.Fatal("a session outlived an end whose link step failed")
	}
}

// blipSessions fails every generation raise during a window opened by
// open: a session store that blips.
type blipSessions struct {
	SessionStore
	until atomic.Int64
	fails atomic.Int64
}

func (b *blipSessions) open(d time.Duration) { b.until.Store(time.Now().Add(d).UnixNano()) }

func (b *blipSessions) RecordAccountRevocation(ctx context.Context, userID string, at time.Time, floorLinks bool) (int64, error) {
	if time.Now().UnixNano() < b.until.Load() {
		b.fails.Add(1)
		return 0, errors.New("a transient store failure")
	}
	return b.SessionStore.RecordAccountRevocation(ctx, userID, at, floorLinks)
}

// The pass after a landed grant waits between its attempts: a session
// store that blips for 50ms from the grant's write does not fail the grant,
// on both stores.
func TestThePassAfterTheGrantOutlastsABlip(t *testing.T) {
	for _, set := range proofStoreSets(t) {
		t.Run(set.name, func(t *testing.T) {
			ctx := context.Background()
			sessions := &blipSessions{SessionStore: set.sessions}
			svc, err := NewService(Config{Store: set.users, Sessions: sessions, Signer: proofTestSigner(t), SignupMode: SignupOpen, RefreshTTL: time.Hour, EmailChanges: set.changes})
			if err != nil {
				t.Fatal(err)
			}
			u, _, err := svc.CreateUserAndPersonalTeam(ctx, fmt.Sprintf("blip-%d@example.org", time.Now().UnixNano()), "Blip", "the-right-password-1", false, identity.UserStatusActive)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := svc.GrantUnderRevocation(ctx, u.ID, noPATs{}, func(context.Context) error {
				sessions.open(50 * time.Millisecond)
				return nil
			}); err != nil {
				t.Fatalf("a grant whose pass after met a 50ms blip: %v, want it outlasted", err)
			}
			if sessions.fails.Load() == 0 {
				t.Fatal("the blip failed no raise: the test did not put the pass after inside it")
			}
		})
	}
}

// A refresh-token reuse of a row written before lineages ends the account's
// sessions and the links they wrote, the links first: the intruder's SSO
// sign-in right after its raise keeps no session (memory: the row is
// rewritten in place to predate lineages).
func TestALegacyReuseEndsTheLinksBeforeTheRaise(t *testing.T) {
	ctx := context.Background()
	mem := NewMemorySessionStore()
	set := proofStores{name: "memory", users: identity.NewMemoryStore(), sessions: mem, changes: NewMemoryEmailChangeStore()}
	f := newEndFixture(t, set, "legacy-reuse", "web", true)
	login, err := f.svc.Login(ctx, mustEmail(t, set.users, f.userID), "the-right-password-1", "ua", "ip")
	if err != nil {
		t.Fatal(err)
	}
	_, releaseView, viewErr := mem.view(context.Background())
	checkRecord(t, viewErr)
	found := false
	for id, sess := range mem.byID {
		if sess.TokenHash == HashRefreshToken(login.RefreshToken) {
			at := time.Now().UTC()
			sess.RevokedAt = &at
			sess.LineageID = ""
			mem.byID[id] = sess
			found = true
		}
	}
	releaseView()
	if !found {
		t.Fatal("the presented session's row was not found")
	}
	var minted []LoginResult
	hook := func() {
		if res, err := f.svc.LoginWithExternal(ctx, f.ext, "ua", "ip"); err == nil {
			minted = append(minted, res)
		}
	}
	f.hook.hook.Store(&hook)
	if _, err := f.svc.Refresh(ctx, login.RefreshToken, "ua", "ip"); !errors.Is(err, ErrSessionRevoked) {
		t.Fatalf("the reuse: %v, want ErrSessionRevoked", err)
	}
	f.hook.hook.Store(nil)
	for _, res := range minted {
		if standsFor(ctx, f.svc, res, f.userID) {
			t.Fatal("an SSO sign-in right after the reuse's raise keeps a session of the account")
		}
	}
	if links, err := set.users.ListOIDCLinksByUser(ctx, f.userID); err != nil || len(links) != 0 {
		t.Fatalf("links after the reuse: %v (%v), want none", links, err)
	}
}

func mustEmail(t *testing.T, users identity.Store, id string) string {
	t.Helper()
	u, err := users.GetUser(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return u.Email
}

// signInAroundCommit runs the armed hook right before a password change's
// commit (a write conditioned on the hash it verified), and the armed blip
// right after it lands.
type signInAroundCommit struct {
	identity.Store
	before atomic.Pointer[func()]
	after  atomic.Pointer[func()]
}

func (w *signInAroundCommit) PatchUser(ctx context.Context, id string, p identity.UserPatch) (identity.User, error) {
	if p.PasswordHash == nil || p.IfPasswordHash == nil {
		return w.Store.PatchUser(ctx, id, p)
	}
	if f := w.before.Swap(nil); f != nil {
		(*f)()
	}
	u, err := w.Store.PatchUser(ctx, id, p)
	if f := w.after.Swap(nil); err == nil && f != nil {
		(*f)()
	}
	return u, err
}

// A password change whose raise after the commit meets a 50ms session-store
// blip waits it out: the change opens its session, and the old-password
// sign-in made during it does not stand. Both stores.
func TestAPasswordChangeOutlastsABlipAfterItsCommit(t *testing.T) {
	const old, changed = "the-old-password-11", "the-new-password-22"
	for _, set := range proofStoreSets(t) {
		t.Run(set.name, func(t *testing.T) {
			ctx := context.Background()
			sessions := &blipSessions{SessionStore: set.sessions}
			users := &signInAroundCommit{Store: set.users}
			svc, err := NewService(Config{Store: users, Sessions: sessions, Signer: proofTestSigner(t), SignupMode: SignupOpen, RefreshTTL: time.Hour, EmailChanges: set.changes})
			if err != nil {
				t.Fatal(err)
			}
			u, _, err := svc.CreateUserAndPersonalTeam(ctx, fmt.Sprintf("change-%d@example.org", time.Now().UnixNano()), "Change", old, false, identity.UserStatusActive)
			if err != nil {
				t.Fatal(err)
			}
			var intruder LoginResult
			var intruderErr error
			signIn := func() { intruder, intruderErr = svc.Login(ctx, u.Email, old, "ua", "ip") }
			blip := func() { sessions.open(50 * time.Millisecond) }
			users.before.Store(&signIn)
			users.after.Store(&blip)
			if _, err := svc.ChangePassword(ctx, u.ID, old, changed, "ua", "ip"); err != nil {
				t.Fatalf("a password change whose raise met a 50ms blip: %v, want it outlasted", err)
			}
			if intruderErr != nil || sessions.fails.Load() == 0 {
				t.Fatalf("the old-password sign-in during the change: %v, %d raises refused by the blip: the window was not exercised", intruderErr, sessions.fails.Load())
			}
			if standsFor(ctx, svc, intruder, u.ID) {
				t.Fatal("the old-password sign-in made during the change still stands")
			}
		})
	}
}
