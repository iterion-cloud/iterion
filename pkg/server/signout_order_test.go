package server

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/internal/mongotest"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/pat"
)

// signOutStores are the identity, session and token stores a sign-out
// route test runs over: memory, and Mongo when ITERION_TEST_MONGO_URI is
// set.
type signOutStores struct {
	name     string
	users    identity.Store
	sessions auth.SessionStore
	pats     pat.Store
}

func signOutStoreSets(t *testing.T) []signOutStores {
	t.Helper()
	sets := []signOutStores{{name: "memory", users: identity.NewMemoryStore(), sessions: auth.NewMemorySessionStore(), pats: pat.NewMemoryStore()}}
	uri := os.Getenv("ITERION_TEST_MONGO_URI")
	if uri == "" {
		return sets
	}
	ctx, cancel := mongotest.Ctx(t)
	defer cancel()
	client, err := mongo.Connect(options.Client().ApplyURI(uri))
	if err != nil {
		t.Fatal(err)
	}
	db := client.Database("iterion_signout_order_" + bson.NewObjectID().Hex())
	t.Cleanup(func() {
		drop, cancel := mongotest.TeardownCtx()
		defer cancel()
		_ = db.Drop(drop)
		_ = client.Disconnect(drop)
	})
	users := identity.NewMongoStore(db)
	sessions := auth.NewMongoSessionStore(db)
	if err := users.EnsureSchema(ctx); err != nil {
		t.Fatal(err)
	}
	if err := sessions.EnsureSchema(ctx); err != nil {
		t.Fatal(err)
	}
	if err := pat.EnsureSchema(ctx, db); err != nil {
		t.Fatal(err)
	}
	return append(sets, signOutStores{name: "mongo", users: users, sessions: sessions, pats: pat.NewMongoStore(db)})
}

// afterRaise runs the armed hook right after every generation raise that
// lands.
type afterRaise struct {
	auth.SessionStore
	hook atomic.Pointer[func()]
}

func (a *afterRaise) RecordAccountRevocation(ctx context.Context, userID string, at time.Time, floorLinks bool) (int64, error) {
	g, err := a.SessionStore.RecordAccountRevocation(ctx, userID, at, floorLinks)
	if f := a.hook.Load(); err == nil && f != nil {
		(*f)()
	}
	return g, err
}

// duringPATs runs the armed hook on every token revocation, before it
// delegates, and then mints the account a new token, as a session still
// live then would.
type duringPATs struct {
	pat.Store
	mu     sync.Mutex
	hook   func()
	mint   bool
	minted int
}

func (d *duringPATs) RevokeAllByUser(ctx context.Context, userID string, at time.Time) (int64, error) {
	d.mu.Lock()
	hook, mint := d.hook, d.mint
	d.mint = false
	d.mu.Unlock()
	if hook != nil {
		hook()
	}
	n, err := d.Store.RevokeAllByUser(ctx, userID, at)
	if err == nil && mint {
		if cerr := d.Create(ctx, pat.Token{ID: "minted-in-the-window-" + userID, UserID: userID, Name: "window", TokenHash: "hash-window-" + userID, CreatedAt: time.Now().UTC()}); cerr != nil {
			return n, cerr
		}
		d.mu.Lock()
		d.minted++
		d.mu.Unlock()
	}
	return n, err
}

// POST /api/me/sessions/revoke-all, the real route, on both stores: the
// intruder's SSO sign-in through a link its session wrote — run right after
// the route's generation raise, and during each of its token revocations —
// keeps no session (its access token is refused, GET /api/auth/me
// included), no link is left, and a token minted by a session still live
// before the raise does not outlive the route.
func TestSignOutEverywhereLeavesNoSSOSessionNorToken(t *testing.T) {
	for _, set := range signOutStoreSets(t) {
		for _, at := range []string{"after-the-raise", "during-the-token-step", "relinked-in-the-window"} {
			t.Run(set.name+"/"+at, func(t *testing.T) {
				ctx := context.Background()
				key := make([]byte, 32)
				if _, err := rand.Read(key); err != nil {
					t.Fatal(err)
				}
				signer, err := auth.NewJWTSigner(base64.RawStdEncoding.EncodeToString(key), 15*time.Minute)
				if err != nil {
					t.Fatal(err)
				}
				sessions := &afterRaise{SessionStore: set.sessions}
				svc, err := auth.NewService(auth.Config{Store: set.users, Sessions: sessions, Signer: signer, SignupMode: auth.SignupInviteOnly, RefreshTTL: time.Hour})
				if err != nil {
					t.Fatal(err)
				}
				nonce := bson.NewObjectID().Hex()
				email, pw := "victim-"+nonce+"@example.org", "victims-password-1"
				if _, _, err := svc.CreateUserAndPersonalTeam(ctx, email, "Victim", pw, true, identity.UserStatusActive); err != nil {
					t.Fatal(err)
				}
				// The intruder's stolen session links its IdP identity.
				in, err := svc.Login(ctx, email, pw, "ua", "ip")
				if err != nil {
					t.Fatal(err)
				}
				iid, err := signer.Verify(in.AccessToken)
				if err != nil {
					t.Fatal(err)
				}
				gh := oidc.ExternalUser{Provider: "github", Subject: "intruder-" + nonce, Email: "intruder-" + nonce + "@example.net", Name: "Intruder"}
				if _, err := svc.LinkExternalToUser(ctx, gh, in.User.ID, iid.SessionLineage, iid.SessionGeneration); err != nil {
					t.Fatal(err)
				}
				var mu sync.Mutex
				var minted []auth.LoginResult
				var relinked atomic.Bool
				signIn := func() {
					if res, err := svc.LoginWithExternal(ctx, gh, "ua", "ip"); err == nil {
						mu.Lock()
						minted = append(minted, res)
						mu.Unlock()
					}
				}
				pats := &duringPATs{Store: set.pats, mint: true}
				switch at {
				case "after-the-raise":
					sessions.hook.Store(&signIn)
				case "during-the-token-step":
					pats.hook = signIn
				case "relinked-in-the-window":
					// The intruder's still-live session writes its link again
					// in the token step of the pass before the raise, as its
					// link callback does (the session asked first), and its
					// SSO sign-in runs right after the raise.
					pats.hook = func() {
						started := auth.Identity{UserID: iid.UserID, Credential: auth.CredentialAccessToken, SessionLineage: iid.SessionLineage, SessionGeneration: iid.SessionGeneration}
						if _, err := svc.CheckDerivation(ctx, started, auth.MintSSOLink); err != nil {
							return
						}
						if _, err := svc.LinkExternalToUser(ctx, gh, in.User.ID, iid.SessionLineage, iid.SessionGeneration); err != nil {
							t.Error(err)
						}
						relinked.Store(true)
					}
					sessions.hook.Store(&signIn)
				}
				s := New(Config{AuthService: svc, AuthSigner: signer, PATs: pats}, iterlog.Nop())
				srv := httptest.NewServer(s.Handler())
				defer srv.Close()
				victim, err := svc.Login(ctx, email, pw, "ua", "ip")
				if err != nil {
					t.Fatal(err)
				}
				req, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/me/sessions/revoke-all", nil)
				req.Header.Set("Authorization", "Bearer "+victim.AccessToken)
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				body, _ := io.ReadAll(resp.Body)
				resp.Body.Close()
				sessions.hook.Store(nil)
				if resp.StatusCode != http.StatusNoContent {
					t.Fatalf("POST /api/me/sessions/revoke-all answered %d %s, want 204", resp.StatusCode, strings.TrimSpace(string(body)))
				}
				svc.WaitRevocationPasses()
				for _, res := range minted {
					if res.User.ID != in.User.ID {
						continue
					}
					sid, err := signer.Verify(res.AccessToken)
					if err != nil {
						t.Fatal(err)
					}
					if _, err := svc.CheckStanding(ctx, sid); err == nil {
						t.Fatal("an SSO session minted during sign out everywhere still stands")
					}
					me, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/auth/me", nil)
					me.Header.Set("Authorization", "Bearer "+res.AccessToken)
					mresp, err := http.DefaultClient.Do(me)
					if err != nil {
						t.Fatal(err)
					}
					mresp.Body.Close()
					if mresp.StatusCode == http.StatusOK {
						t.Fatal("GET /api/auth/me answers 200 to an SSO session minted during sign out everywhere")
					}
				}
				if links, err := svc.ListSSOLinks(ctx, in.User.ID); err != nil || len(links) != 0 {
					t.Fatalf("links after sign out everywhere: %v (%v), want none", links, err)
				}
				tokens, err := set.pats.ListByUser(ctx, in.User.ID)
				if err != nil {
					t.Fatal(err)
				}
				if at == "relinked-in-the-window" && !relinked.Load() {
					t.Fatal("the intruder's session did not write its link in the window: the test did not reach it")
				}
				if pats.minted == 0 {
					t.Fatal("no token was minted in the window: the test did not reach it")
				}
				for _, tok := range tokens {
					if tok.RevokedAt == nil {
						t.Fatalf("token %s outlives sign out everywhere", tok.ID)
					}
				}
			})
		}
	}
}
