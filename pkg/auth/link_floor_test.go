package auth

import (
	"context"
	"fmt"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
	"github.com/iterion-cloud/iterion/pkg/identity"
)

// linkSteps runs an armed hook at the n-th link-removal step of an end —
// the n-th DeleteSessionOIDCLinks or ListOIDCLinksByUser (1-based) — before
// the step delegates.
type linkSteps struct {
	identity.Store
	calls, at atomic.Int64
	hook      atomic.Pointer[func()]
}

func (l *linkSteps) step() {
	if n := l.calls.Add(1); n == l.at.Load() {
		if f := l.hook.Swap(nil); f != nil {
			(*f)()
		}
	}
}

func (l *linkSteps) DeleteSessionOIDCLinks(ctx context.Context, userID, lineageID string) (int64, error) {
	l.step()
	return l.Store.DeleteSessionOIDCLinks(ctx, userID, lineageID)
}

func (l *linkSteps) ListOIDCLinksByUser(ctx context.Context, userID string) ([]identity.OIDCLink, error) {
	l.step()
	return l.Store.ListOIDCLinksByUser(ctx, userID)
}

// tokenSteps is a personal access token store holding none whose n-th
// revocation runs an armed hook first.
type tokenSteps struct {
	calls, at atomic.Int64
	hook      atomic.Pointer[func()]
}

func (p *tokenSteps) RevokeAllByUser(context.Context, string, time.Time) (int64, error) {
	if n := p.calls.Add(1); n == p.at.Load() {
		if f := p.hook.Swap(nil); f != nil {
			(*f)()
		}
	}
	return 0, nil
}

// floorFixture is an account whose password an intruder holds, the
// intruder's IdP identity, and a service whose link removals and token
// revocations take hooks.
type floorFixture struct {
	svc    *Service
	links  *linkSteps
	tokens *tokenSteps
	userID string
	email  string
	ext    oidc.ExternalUser
}

const floorPassword = "the-victims-password-1"

func newFloorFixture(t *testing.T, set proofStores, name string) floorFixture {
	t.Helper()
	ctx := context.Background()
	links := &linkSteps{Store: set.users}
	svc, err := NewService(Config{
		Store: links, Sessions: set.sessions, Signer: proofTestSigner(t), SignupMode: SignupInviteOnly,
		RefreshTTL: time.Hour, Mailer: &captureMailer{}, PublicURL: "https://iterion.invalid", EmailChanges: set.changes,
	})
	if err != nil {
		t.Fatal(err)
	}
	nonce := fmt.Sprintf("%s-%d", name, time.Now().UnixNano())
	email := "victim-" + nonce + "@example.org"
	u, _, err := svc.CreateUserAndPersonalTeam(ctx, email, "Victim", floorPassword, true, identity.UserStatusActive)
	if err != nil {
		t.Fatal(err)
	}
	return floorFixture{svc: svc, links: links, tokens: &tokenSteps{}, userID: u.ID, email: email,
		ext: oidc.ExternalUser{Provider: "github", Subject: "intruder-" + nonce, Email: "intruder-" + nonce + "@example.net"}}
}

// session signs the intruder in with the password and answers its access
// token's identity.
func (f floorFixture) session(t *testing.T) Identity {
	t.Helper()
	res, err := f.svc.Login(context.Background(), f.email, floorPassword, "ua", "ip")
	if err != nil {
		t.Fatal(err)
	}
	id, err := f.svc.signer.Verify(res.AccessToken)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// linkFlow is the settings link callback (pkg/server/auth_oidc.go) from
// session s: the session asked, the link written under its lineage and
// generation, the session asked again once the link exists, the link this
// flow wrote removed on a refusal. mid runs between the write and the second
// check. It answers whether the link stands written by this flow.
func (f floorFixture) linkFlow(ctx context.Context, s Identity, mid func()) bool {
	started := Identity{UserID: s.UserID, Credential: CredentialAccessToken, SessionLineage: s.SessionLineage, SessionGeneration: s.SessionGeneration}
	if _, err := f.svc.CheckDerivation(ctx, started, MintSSOLink); err != nil {
		return false
	}
	created, err := f.svc.LinkExternalToUser(ctx, f.ext, s.UserID, s.SessionLineage, s.SessionGeneration)
	if err != nil {
		_ = f.svc.RemoveFlowSSOLink(context.WithoutCancel(ctx), s.UserID, f.ext.Provider, f.ext.Subject, s.SessionLineage)
		return false
	}
	if mid != nil {
		mid()
	}
	if created {
		if _, err := f.svc.CheckDerivation(ctx, started, MintSSOLink); err != nil {
			_ = f.svc.RemoveFlowSSOLink(context.WithoutCancel(ctx), s.UserID, f.ext.Provider, f.ext.Subject, s.SessionLineage)
			return false
		}
	}
	return true
}

// minted collects the intruder's SSO sign-ins of the account.
type minted struct {
	mu      sync.Mutex
	results []LoginResult
	tries   atomic.Int64
}

func (m *minted) signIn(ctx context.Context, f floorFixture) {
	m.tries.Add(1)
	if res, err := f.svc.LoginWithExternal(ctx, f.ext, "ua", "ip"); err == nil && res.User.ID == f.userID {
		m.mu.Lock()
		m.results = append(m.results, res)
		m.mu.Unlock()
	}
}

func (m *minted) standing(ctx context.Context, f floorFixture) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, res := range m.results {
		if standsFor(ctx, f.svc, res, f.userID) {
			n++
		}
	}
	return n
}

// The intruder's still-live session writes its SSO link again DURING an end
// of what the account minted — after the pass before the raise removed it,
// the link kept ("kept"), or written after the raise and undone once its
// flow's second check refuses ("undo") — and its SSO sign-in runs between
// the raise and the removal after it, or between the write and the undo:
// the link is void (written under a generation below the floor the end
// raised), the sign-in refused, no session of the account stands. Sign out
// everywhere and the grant (the rotation: the intruder signs in with the
// leaked password during the write), memory and Mongo.
func TestALinkWrittenDuringAnEndIsVoid(t *testing.T) {
	for _, set := range proofStoreSets(t) {
		for _, op := range []string{"sign-out-everywhere", "grant"} {
			for _, variant := range []string{"kept", "undo"} {
				t.Run(set.name+"/"+op+"/"+variant, func(t *testing.T) {
					ctx := context.Background()
					f := newFloorFixture(t, set, set.name+"-"+op+"-"+variant)
					var got minted
					var s Identity
					var preChecked bool
					started := func() Identity {
						return Identity{UserID: s.UserID, Credential: CredentialAccessToken, SessionLineage: s.SessionLineage, SessionGeneration: s.SessionGeneration}
					}
					// The hooks are armed at the end's pass before the raise
					// (its token step, after its link removal) and its pass
					// after the raise (the link removal). In the grant, the end
					// that counts is the one after the write: steps 3 and 4.
					preStep, postStep := int64(1), int64(2)
					if op == "grant" {
						preStep, postStep = 3, 4
					}
					pre := func() {
						if variant == "kept" {
							if !f.linkFlow(ctx, s, nil) {
								t.Error("the intruder's link flow before the raise did not write the link: the window was not exercised")
							}
							return
						}
						_, err := f.svc.CheckDerivation(ctx, started(), MintSSOLink)
						preChecked = err == nil
					}
					post := func() {
						if variant == "kept" {
							got.signIn(ctx, f)
							return
						}
						if !preChecked {
							t.Error("the undo flow's check before the raise refused: the window was not exercised")
							return
						}
						if _, err := f.svc.LinkExternalToUser(ctx, f.ext, s.UserID, s.SessionLineage, s.SessionGeneration); err != nil {
							t.Error(err)
							return
						}
						got.signIn(ctx, f)
						if _, err := f.svc.CheckDerivation(ctx, started(), MintSSOLink); err == nil {
							t.Error("the undo flow's second check passed after the raise")
						}
						_ = f.svc.RemoveFlowSSOLink(ctx, s.UserID, f.ext.Provider, f.ext.Subject, s.SessionLineage)
					}
					f.tokens.at.Store(preStep)
					f.tokens.hook.Store(&pre)
					f.links.at.Store(postStep)
					f.links.hook.Store(&post)
					var err error
					switch op {
					case "sign-out-everywhere":
						s = f.session(t)
						if !f.linkFlow(ctx, s, nil) {
							t.Fatal("the intruder's first link")
						}
						_, err = f.svc.EndSessionsAndWhatTheyMinted(ctx, f.userID, f.tokens)
					case "grant":
						_, err = f.svc.GrantUnderRevocation(ctx, f.userID, f.tokens, func(context.Context) error {
							s = f.session(t) // the leaked password, during the write
							return nil
						})
					}
					if err != nil {
						t.Fatal(err)
					}
					if got.tries.Load() == 0 {
						t.Fatal("the SSO sign-in never ran: the window was not exercised")
					}
					if n := got.standing(ctx, f); n != 0 {
						t.Fatalf("%d SSO session(s) of the account minted through a link written during the %s stand", n, op)
					}
				})
			}
		}
	}
}

// A link a session wrote before an end — or before links recorded their
// writer — is void once the end raised the floor, even if a removal pass
// missed it; a link written by a session born after the end, an SSO-written
// link, and a link of an account no end touched keep signing in; a password
// change raises the generation and no floor.
func TestTheLinkFloorVoidsOnlyWhatAnEndCovers(t *testing.T) {
	for _, set := range proofStoreSets(t) {
		t.Run(set.name, func(t *testing.T) {
			ctx := context.Background()
			f := newFloorFixture(t, set, set.name+"-floor")
			users := f.links.Store
			write := func(sub, lineage string, gen int64) oidc.ExternalUser {
				ext := oidc.ExternalUser{Provider: "github", Subject: sub + "-" + f.userID, Email: sub + "@example.net"}
				if err := users.UpsertOIDCLink(ctx, identity.OIDCLink{Provider: ext.Provider, ProviderUserID: ext.Subject, UserID: f.userID, Email: ext.Email, CreatedAt: time.Now().UTC(), SessionLineage: lineage, WriterGeneration: gen}); err != nil {
					t.Fatal(err)
				}
				return ext
			}
			signsIn := func(ext oidc.ExternalUser) bool {
				res, err := f.svc.LoginWithExternal(ctx, ext, "ua", "ip")
				return err == nil && res.User.ID == f.userID
			}
			legacy := write("legacy", "old-lineage", 0)
			if !signsIn(legacy) {
				t.Fatal("a session-written link of an account no end touched does not sign in")
			}
			if _, err := f.svc.ChangePassword(ctx, f.userID, floorPassword, "the-new-password-22", "ua", "ip"); err != nil {
				t.Fatal(err)
			}
			if !signsIn(legacy) {
				t.Fatal("a password change voided a session-written link: it raises no floor")
			}
			// The end, its removal passes made to miss every link.
			gen, err := f.svc.sessions.SessionGeneration(ctx, f.userID)
			if err != nil {
				t.Fatal(err)
			}
			current := write("current", "live-lineage", gen)
			sso := write("sso", "", 0)
			if _, err := f.svc.revokeAccountWith(ctx, f.userID, true); err != nil {
				t.Fatal(err)
			}
			for name, ext := range map[string]oidc.ExternalUser{"a link written before links recorded their writer": legacy, "a link written by a session the end covers": current} {
				if signsIn(ext) {
					t.Fatalf("%s still signs in once the end raised the floor", name)
				}
			}
			if !signsIn(sso) {
				t.Fatal("an SSO-written link stopped signing in: it has no floor")
			}
			// The owner signs in again and links an identity from the
			// settings: its session is born after the end.
			res, err := f.svc.Login(ctx, f.email, "the-new-password-22", "ua", "ip")
			if err != nil {
				t.Fatal(err)
			}
			owner, err := f.svc.signer.Verify(res.AccessToken)
			if err != nil {
				t.Fatal(err)
			}
			later := oidc.ExternalUser{Provider: "github", Subject: "later-" + f.userID, Email: "later@example.net"}
			if _, err := f.svc.LinkExternalToUser(ctx, later, f.userID, owner.SessionLineage, owner.SessionGeneration); err != nil {
				t.Fatal(err)
			}
			if !signsIn(later) {
				t.Fatal("a link written by a session born after the end does not sign in")
			}
		})
	}
}

// The intruder's link flows and SSO sign-ins racing sign out everywhere —
// free-running workers, and two rate-bounded random streams with the end
// at a random instant — keep no session of the account, on both stores.
func TestLinkFlowsAndSignInsRacingAnEndKeepNoSession(t *testing.T) {
	for _, set := range proofStoreSets(t) {
		for _, mode := range []string{"free-running", "rate-bounded"} {
			t.Run(set.name+"/"+mode, func(t *testing.T) {
				rounds := 10
				if mode == "rate-bounded" {
					rounds = 40
				}
				survivors := 0
				for round := range rounds {
					ctx := context.Background()
					f := newFloorFixture(t, set, fmt.Sprintf("%s-%s-%d", set.name, mode, round))
					s := f.session(t)
					if !f.linkFlow(ctx, s, nil) {
						t.Fatal("the intruder's first link")
					}
					var got minted
					var wg sync.WaitGroup
					stop := make(chan struct{})
					switch mode {
					case "free-running":
						for range 8 {
							wg.Add(2)
							go func() {
								defer wg.Done()
								for {
									select {
									case <-stop:
										return
									default:
										f.linkFlow(ctx, s, nil)
									}
								}
							}()
							go func() {
								defer wg.Done()
								for {
									select {
									case <-stop:
										return
									default:
										got.signIn(ctx, f)
									}
								}
							}()
						}
						time.Sleep(10 * time.Millisecond)
					case "rate-bounded":
						stream := func(fire func()) {
							defer wg.Done()
							deadline := time.Now().Add(300 * time.Millisecond)
							for next := time.Now(); ; {
								next = next.Add(time.Duration(rand.ExpFloat64() / 200 * float64(time.Second)))
								if next.After(deadline) {
									return
								}
								time.Sleep(time.Until(next))
								wg.Add(1)
								go func() {
									defer wg.Done()
									fire()
								}()
							}
						}
						wg.Add(2)
						go stream(func() { f.linkFlow(ctx, s, nil) })
						go stream(func() { got.signIn(ctx, f) })
						time.Sleep(time.Duration(20+rand.IntN(260)) * time.Millisecond)
					}
					if _, err := f.svc.EndSessionsAndWhatTheyMinted(ctx, f.userID, noPATs{}); err != nil {
						t.Fatal(err)
					}
					if mode == "free-running" {
						time.Sleep(10 * time.Millisecond)
						close(stop)
					}
					wg.Wait()
					survivors += got.standing(ctx, f)
				}
				if survivors != 0 {
					t.Fatalf("%d SSO session(s) racing sign out everywhere survived it over %d rounds, want none", survivors, rounds)
				}
			})
		}
	}
}

// cancelAware answers a context already ended as the stores of a real
// database do: its link removals and token revocations fail.
type cancelAware struct {
	identity.Store
	revoked atomic.Int64
}

func (c *cancelAware) DeleteSessionOIDCLinks(ctx context.Context, userID, lineageID string) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	return c.Store.DeleteSessionOIDCLinks(ctx, userID, lineageID)
}

func (c *cancelAware) RevokeAllByUser(ctx context.Context, _ string, _ time.Time) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	c.revoked.Add(1)
	return 0, nil
}

// A sign out everywhere whose caller is gone (its request context ended)
// still removes the links and revokes the tokens: the end runs detached
// from the caller's cancellation.
func TestAnEndOutlivesItsCallersCancellation(t *testing.T) {
	ctx := context.Background()
	users := identity.NewMemoryStore()
	aware := &cancelAware{Store: users}
	svc, err := NewService(Config{Store: aware, Sessions: NewMemorySessionStore(), Signer: proofTestSigner(t), SignupMode: SignupInviteOnly, RefreshTTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	u, _, err := svc.CreateUserAndPersonalTeam(ctx, "gone@example.org", "Gone", floorPassword, false, identity.UserStatusActive)
	if err != nil {
		t.Fatal(err)
	}
	if err := users.UpsertOIDCLink(ctx, identity.OIDCLink{Provider: "github", ProviderUserID: "gone", UserID: u.ID, CreatedAt: time.Now().UTC(), SessionLineage: "l", WriterGeneration: 0}); err != nil {
		t.Fatal(err)
	}
	gone, cancel := context.WithCancel(ctx)
	cancel()
	ended, err := svc.EndSessionsAndWhatTheyMinted(gone, u.ID, aware)
	if err != nil || !ended.Raised || ended.SSOLinks != 1 || aware.revoked.Load() != 2 {
		t.Fatalf("an end whose caller is gone: %+v %v, %d token passes; want the raise, the link removed and both token passes", ended, err, aware.revoked.Load())
	}
}

// failingEmailChanges fails its next DeleteByUser: the step of a raise
// that follows its record.
type failingEmailChanges struct {
	EmailChangeStore
	fail atomic.Bool
}

func (f *failingEmailChanges) DeleteByUser(ctx context.Context, userID string) (int64, error) {
	if f.fail.Swap(false) {
		return 0, fmt.Errorf("an email change store failure")
	}
	return f.EmailChangeStore.DeleteByUser(ctx, userID)
}

// A raise whose record landed and whose follow-up failed is a raise: the
// end says so, and the pass after it runs — a link the intruder's session
// wrote between the pass before and the raise is removed.
func TestAnEndRunsThePassAfterARaiseWhoseFollowUpFailed(t *testing.T) {
	set := proofStores{name: "memory", users: identity.NewMemoryStore(), sessions: NewMemorySessionStore(), changes: NewMemoryEmailChangeStore()}
	changes := &failingEmailChanges{EmailChangeStore: set.changes}
	set.changes = changes
	f := newFloorFixture(t, set, "follow-up")
	ctx := context.Background()
	s := f.session(t)
	relink := func() {
		if !f.linkFlow(ctx, s, nil) {
			t.Error("the intruder's link flow before the raise did not write the link")
		}
		changes.fail.Store(true)
	}
	f.tokens.at.Store(1)
	f.tokens.hook.Store(&relink)
	ended, err := f.svc.EndSessionsAndWhatTheyMinted(ctx, f.userID, f.tokens)
	if err == nil || !ended.Raised {
		t.Fatalf("an end whose raise's follow-up failed: %+v %v, want the raise reported landed and the failure returned", ended, err)
	}
	if links, err := set.users.ListOIDCLinksByUser(ctx, f.userID); err != nil || len(links) != 0 {
		t.Fatalf("links after the end: %v (%v), want the pass after the raise to remove the one written before it", links, err)
	}
}

// An account with no password whose every link a session wrote keeps its
// OLDEST link as its sign-in method — the rule the removal pass follows —
// so the floor never locks it out: through an end, its oldest link signs in
// (before the removal pass, and after it kept that link), while a newer one
// — the intruder's — is refused. Both stores.
func TestTheFloorKeepsAnSSOOnlyAccountsSignIn(t *testing.T) {
	for _, set := range proofStoreSets(t) {
		t.Run(set.name, func(t *testing.T) {
			ctx := context.Background()
			f := newFloorFixture(t, set, set.name+"-sso-only")
			users := f.links.Store
			none := ""
			if _, err := users.PatchUser(ctx, f.userID, identity.UserPatch{PasswordHash: &none}); err != nil {
				t.Fatal(err)
			}
			write := func(sub string, at time.Time) oidc.ExternalUser {
				ext := oidc.ExternalUser{Provider: "github", Subject: sub + "-" + f.userID, Email: sub + "@example.net"}
				if err := users.UpsertOIDCLink(ctx, identity.OIDCLink{Provider: ext.Provider, ProviderUserID: ext.Subject, UserID: f.userID, Email: ext.Email, CreatedAt: at, SessionLineage: sub + "-lineage"}); err != nil {
					t.Fatal(err)
				}
				return ext
			}
			now := time.Now().UTC().Truncate(time.Millisecond)
			owner := write("owner", now.Add(-time.Hour))
			intruder := write("intruder", now)
			signsIn := func(ext oidc.ExternalUser) bool {
				res, err := f.svc.LoginWithExternal(ctx, ext, "ua", "ip")
				return err == nil && res.User.ID == f.userID
			}
			if _, err := f.svc.revokeAccountWith(ctx, f.userID, true); err != nil {
				t.Fatal(err)
			}
			if signsIn(intruder) {
				t.Fatal("the intruder's newer link signs in once the floor rose")
			}
			if !signsIn(owner) {
				t.Fatal("the SSO-only account's oldest link stopped signing in: the floor locked it out")
			}
			if _, err := f.svc.RemoveSessionSSOLinks(ctx, f.userID); err != nil {
				t.Fatal(err)
			}
			if !signsIn(owner) {
				t.Fatal("the link the removal kept does not sign in")
			}
		})
	}
}

// blippingTokens fails its token revocations during a window opened by
// its first call after the raise: a store that blips under the pass after.
type blippingTokens struct {
	calls atomic.Int64
	until atomic.Int64
	fails atomic.Int64
}

func (b *blippingTokens) RevokeAllByUser(context.Context, string, time.Time) (int64, error) {
	if b.calls.Add(1) == 2 {
		b.until.Store(time.Now().Add(50 * time.Millisecond).UnixNano())
	}
	if time.Now().UnixNano() < b.until.Load() {
		b.fails.Add(1)
		return 0, fmt.Errorf("a transient token store failure")
	}
	return 0, nil
}

// The pass after the raise outlasts a 50ms blip of the token store: tried
// again after a pause, it answers no error.
func TestThePassAfterTheRaiseOutlastsABlip(t *testing.T) {
	set := proofStoreSets(t)[0]
	f := newFloorFixture(t, set, "after-blip")
	tokens := &blippingTokens{}
	if _, err := f.svc.EndSessionsAndWhatTheyMinted(context.Background(), f.userID, tokens); err != nil {
		t.Fatalf("an end whose pass after met a 50ms blip: %v, want it outlasted", err)
	}
	if tokens.fails.Load() == 0 {
		t.Fatal("the blip failed no revocation: the test did not put the pass after inside it")
	}
}
