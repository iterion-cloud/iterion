package admin

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"slices"
	"testing"
	"time"
	_ "time/tzdata"

	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
	"github.com/iterion-cloud/iterion/pkg/internal/mongotest"
	"github.com/iterion-cloud/iterion/pkg/llmgateway/ledger"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/platformcfg"
	"github.com/iterion-cloud/iterion/pkg/pricefeed"
)

func database(t *testing.T, uri, prefix string) *mongo.Database {
	t.Helper()
	client, err := mongo.Connect(options.Client().ApplyURI(uri))
	if err != nil {
		t.Fatal(err)
	}
	var nonce [4]byte
	_, _ = rand.Read(nonce[:])
	db := client.Database(prefix + hex.EncodeToString(nonce[:]))
	t.Cleanup(func() {
		ctx, cancel := mongotest.TeardownCtx()
		defer cancel()
		_ = db.Drop(ctx)
		_ = client.Disconnect(ctx)
	})
	return db
}

// The whole way, on two databases of MongoDB under two clients: a member leaves
// their team in a transaction of iterion, and their key stops with it.
func TestMongoAMemberWhoLeavesLosesTheirKey(t *testing.T) {
	uri := os.Getenv("ITERION_TEST_MONGO_URI")
	if uri == "" {
		t.Skip("ITERION_TEST_MONGO_URI not set; skipping the Mongo administration suite")
	}
	ctx := t.Context()
	iterion, gateway := database(t, uri, "iterion_gwadmin_"), database(t, uri, "iterion_llmgateway_")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	users := identity.NewMongoStore(iterion)
	must(users.EnsureSchema(ctx))
	now := time.Now().UTC().Truncate(time.Millisecond)
	_, err := users.CreateOrg(ctx, identity.Org{ID: "o1", Name: "O", Slug: "o1", Status: identity.TeamStatusActive, CreatedAt: now})
	must(err)
	_, err = users.CreateTeam(ctx, identity.Team{ID: "t1", OrgID: "o1", Name: "T", Slug: "t1", Status: identity.TeamStatusActive, CreatedAt: now})
	must(err)
	_, err = users.CreateUser(ctx, identity.User{ID: "u1", Email: "u1@example.org", Status: identity.UserStatusActive, CreatedAt: now})
	must(err)
	must(users.UpsertMembership(ctx, identity.Membership{UserID: "u1", TeamID: "t1", Role: identity.RoleMember, JoinedAt: now}))

	signer, err := auth.NewJWTSigner(hex.EncodeToString(make([]byte, 64)), time.Hour)
	must(err)
	svc, err := auth.NewService(auth.Config{Store: users, Sessions: auth.NewMemorySessionStore(), Signer: signer, SignupMode: auth.SignupInviteOnly})
	must(err)
	mark := platformcfg.LLMGatewayMark{Store: platformcfg.NewMongoLLMGateway(iterion)}
	l, err := NewLink(LinkOptions{URI: uri, DB: gateway.Name(), Zone: "Europe/Paris", Sealer: aSealer(t), Directory: Identities{Store: users}, Installation: mark, Feeds: pricefeed.NewMongoConfigStore(iterion), Log: iterlog.Nop()})
	must(err)
	run, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); l.Run(run) }()
	t.Cleanup(func() { stop(); <-done })
	svc.SetGateway(l)

	<-l.ready
	if there, err := mark.Installed(ctx); err != nil || !there {
		t.Fatalf("iterion does not remember the gateway: %v", err)
	}
	a := l.admin
	for _, h := range []ledger.HolderID{ledger.Global, ledger.Org("o1"), ledger.Team("t1")} {
		must(a.Ledger.Configure(ctx, h, 0, ledger.Settings{}))
	}
	k, _, err := a.CreateKey(ctx, NewKey{Request: "r1", Team: "t1", Member: "u1"}, "root")
	must(err)
	call := func() string {
		t.Helper()
		at, err := a.Books.Admit(ctx, ledger.Call{Holders: k.Holders(), Model: "m", Held: 1})
		var refused *ledger.Refusal
		if errors.As(err, &refused) {
			return "refused"
		}
		must(err)
		must(a.Books.Settle(ctx, at, ledger.Outcome{}))
		return "admitted"
	}
	leave := func(end error) string {
		t.Helper()
		during := ""
		err := credentialtx.NewMongo(iterion).Run(ctx, func(tx context.Context) error {
			if err := svc.Store().DeleteMembership(tx, "u1", "t1"); err != nil {
				return err
			}
			during = call()
			return end
		})
		if !errors.Is(err, end) {
			t.Fatalf("the transaction answered %v, want %v", err, end)
		}
		return during
	}
	got := []string{call(), leave(errors.New("aborted")), call(), leave(nil), call()}
	if want := []string{"admitted", "refused", "admitted", "refused", "refused"}; !slices.Equal(got, want) {
		t.Fatalf("before, during and after a departure given up, then one made: %v, want %v", got, want)
	}
	h, err := a.holder(ctx, ledger.Member("t1", "u1"))
	must(err)
	if _, removed := h.Stops[ledger.StopRemoved]; !removed || len(h.Stops) != 1 {
		t.Fatalf("the member's stops: %+v", h.Stops)
	}
	must(l.PurgeOrg(ctx, "o1", []string{"t1"}))
	left, err := a.Ledger.HoldersFrom(ctx, "", "", 10)
	must(err)
	if len(left) != 1 || left[0].ID != ledger.Global {
		t.Fatalf("the purge left %+v", left)
	}
}
