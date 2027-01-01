package admin

import (
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/iterion-cloud/iterion/pkg/llmgateway/catalog"
	"github.com/iterion-cloud/iterion/pkg/llmgateway/ledger"
	"github.com/iterion-cloud/iterion/pkg/llmgateway/usage"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/pricefeed"
	"github.com/iterion-cloud/iterion/pkg/secure/seal"
)

// Each user of scripts/llm-gateway-roles.js can do its work and not the other's.
// scripts/tests/llm-gateway-roles.sh runs it against a MongoDB that asks who
// is there.
func TestEachMongoRoleIsEnoughAndNoMore(t *testing.T) {
	uris := [2]string{os.Getenv("ITERION_TEST_LLM_GATEWAY_MONGO_URI"), os.Getenv("ITERION_TEST_LLM_GATEWAY_ADMIN_MONGO_URI")}
	if uris[0] == "" || uris[1] == "" {
		t.Skip("run by scripts/tests/llm-gateway-roles.sh")
	}
	ctx := t.Context()
	const name = "iterion_llm_gateway"
	var dbs [2]*mongo.Database
	for i, uri := range uris {
		client, err := mongo.Connect(options.Client().ApplyURI(uri))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = client.Disconnect(ctx) }()
		dbs[i] = client.Database(name)
	}
	must := func(what string, err error) {
		t.Helper()
		if err != nil {
			t.Errorf("%s: %v", what, err)
		}
	}
	refused := func(what string, err error) {
		t.Helper()
		var e mongo.ServerError
		if !errors.As(err, &e) || !e.HasErrorCode(13) {
			t.Errorf("%s: %v, want it unauthorized", what, err)
		}
	}
	start := func(who string, store *ledger.Mongo) *ledger.Ledger {
		t.Helper()
		must(who+" keeps the time zone", store.KeepZone(ctx, time.UTC))
		if m := store.Status().Mode; m != ledger.ModeMajority {
			t.Fatalf("%s cannot probe the set: %s", who, m)
		}
		led, err := ledger.New(store, ledger.Options{Location: time.UTC, CallFor: time.Minute})
		if err != nil {
			t.Fatal(err)
		}
		return led
	}

	// The gateway starts first, on an empty database.
	store, err := ledger.NewMongo(ctx, dbs[0], ledger.MongoOptions{})
	if err != nil {
		t.Fatal("the gateway opens the ledger: ", err)
	}
	led := start("the gateway", store)
	served, err := catalog.NewMongo(ctx, dbs[0], catalog.MongoOptions{})
	if err != nil {
		t.Fatal(err)
	}

	a, _, err := open(ctx, dbs[1], time.UTC, false, iterlog.Nop())
	if err != nil {
		t.Fatal("the administration opens the gateway: ", err)
	}
	a.Feeds = pricefeed.NewMemoryConfigStore() // of iterion's own database
	a.Directory = &directory{orgs: map[string]bool{"o1": true}, teams: map[string]team{"t1": {"o1", true}}, members: map[string]bool{"t1/u1": true}}
	for _, h := range []ledger.HolderID{ledger.Global, ledger.Org("o1"), ledger.Team("t1")} {
		must("a budget", a.Ledger.Configure(ctx, h, 0, ledger.Settings{Limits: map[ledger.Period]ledger.Micros{ledger.Day: 100}}))
	}
	now, err := a.Ledger.Clock()
	must("the clock", err)
	must("a top-up", a.Books.TopUp(ctx, ledger.Org("o1"), 1, ledger.Day, ledger.WindowsAt(now, time.UTC)[0].Key, 5))
	k, secret, err := a.CreateKey(ctx, NewKey{Request: "r1", Team: "t1", Member: "u1"}, "root")
	must("a key", err)
	sealer, err := seal.NewKeyRingFromConfig(strings.Repeat("AAAA", 10)+"AAA=", "", "")
	if err != nil {
		t.Fatal(err)
	}
	p := catalog.Provider{ID: "scripted", Name: "Scripted", BaseURL: "https://llm.example.org", Enabled: true}
	must("seal", p.Seal(sealer, "k"))
	must("a provider", a.Catalog.PutProvider(ctx, p))
	p.Rev = 1
	must("a provider again", a.Catalog.PutProvider(ctx, p))
	proof := catalog.Certification{Model: "m", Token: "one", Digest: strings.Repeat("0", 96), State: catalog.CertificationRuns, Lease: time.Now().UTC(), Started: time.Now().UTC()}
	for rev := range int64(2) { // created, then changed
		model := catalog.Model{Name: "m", Rev: rev, Targets: []catalog.Target{{Provider: "scripted", Upstream: "m", Window: 10, MaxOutput: 1, Output: catalog.MaxTokens}}}
		must("a model", a.Catalog.PutModel(ctx, model))
		must("a rate", a.Catalog.PutRate(ctx, catalog.Rate{Rev: rev, USD: 1_000_000, At: time.Now().UTC()}))
		proof.Rev = rev
		must("a certification", a.Catalog.PutCertification(ctx, proof))
	}
	_, err = a.Shelf(ctx)
	must("the administration reads the catalog", err)

	sum, _ := catalog.SecretDigest(secret)
	_, err = served.KeyByDigest(ctx, sum)
	must("the gateway reads the key", err)
	_, err = served.Provider(ctx, "scripted")
	must("the gateway reads the provider", err)
	at, err := led.Admit(ctx, ledger.Call{Holders: k.Holders(), Model: "m", Held: 3})
	must("the gateway admits a call", err)
	must("the gateway settles it", led.Settle(ctx, at, ledger.Outcome{Amount: 2}))
	_, err = led.Sweep(ctx)
	must("the gateway sweeps", err)
	proof.Rev, proof.Done, proof.Spent = 2, 1, 1
	must("a certification that spent", a.Catalog.PutCertification(ctx, proof))
	must("the administration counts the calls", a.Count(ctx))
	must("the administration counts them with a clock that is wrong", a.Usage.Count(ctx, now.Add(72*time.Hour)))
	must("the administration counts them again", a.Count(ctx))
	day := usage.DayOf(now, time.UTC)
	used, err := a.Usage.Report(ctx, usage.Query{From: day, To: usage.DayOf(now.Add(time.Hour), time.UTC), Most: 1})
	must("the administration reads what was used", err)
	if used.Total.Amount != 2 {
		t.Errorf("the usage: %+v", used.Total)
	}
	if trials, err := a.Usage.Trials(ctx, day, usage.DayOf(now.Add(time.Hour), time.UTC)); err != nil || len(trials) != 1 {
		t.Errorf("the certifications: %+v, %v", trials, err)
	}
	digest := strings.Repeat("0", 96)
	must("the gateway suspends a target", served.Suspend(ctx, catalog.Suspension{ID: digest, Model: "m", Attempt: at.ID, At: time.Now().UTC()}))

	// What only the administration may do.
	refused("the gateway issues a key", served.PutKey(ctx, catalog.Key{ID: "k9", Team: "t1", Org: "o1", Name: "k", Last4: "abcd", Created: time.Now().UTC(), Digests: []catalog.Digest{{Sum: digest}}}))
	refused("the gateway disables a key", served.StopKey(ctx, k.ID, ledger.Mark{At: time.Now().UTC()}, false))
	refused("the gateway changes a provider", served.PutProvider(ctx, p))
	refused("the gateway puts a target back", served.Unsuspend(ctx, catalog.Suspension{ID: digest, Attempt: at.ID, Writes: 1}))
	refused("the gateway changes the rate", served.PutRate(ctx, catalog.Rate{Rev: 2, USD: 1_500_000, At: time.Now().UTC()}))
	refused("the gateway changes a model", served.PutModel(ctx, catalog.Model{Name: "m9", Targets: []catalog.Target{{Provider: "scripted", Upstream: "m", Window: 10, MaxOutput: 1, Output: catalog.MaxTokens}}}))
	refused("the gateway writes a certification", served.PutCertification(ctx, catalog.Certification{Model: "m9", Token: "one", Digest: digest, State: catalog.CertificationPassed, Lease: time.Now().UTC(), Started: time.Now().UTC()}))
	for i, who := range []string{"the gateway", "the administration"} {
		refused(who+" reads another database", dbs[i].Client().Database("iterion").Collection("users").FindOne(ctx, bson.M{}).Err())
	}

	must("the administration puts it back", a.Catalog.Unsuspend(ctx, catalog.Suspension{ID: digest, Attempt: at.ID, Writes: 1}))
	_, err = a.Catalog.Suspensions(ctx)
	must("the administration reads the suspensions", err)
	// A call the gateway left behind, and the purge of its organization.
	_, err = led.Admit(ctx, ledger.Call{Holders: k.Holders(), Model: "m", Held: 3})
	must("one more call", err)
	must("a departure", a.Ending(ctx, "e1", one(ledger.Member("t1", "u1")), "root"))
	must("its end", a.Settle(ctx, "e1", one(ledger.Member("t1", "u1"))))
	_, err = a.Reconcile(ctx, Orphans{})
	must("the reconciliation", err)
	if err := a.PurgeOrg(ctx, "o1", []string{"t1"}); !errors.Is(err, ErrHeld) {
		t.Errorf("a purge during a call answered %v", err)
	}
	must("the purge's keys", a.Catalog.DropKeys(ctx, "o1"))
	left, err := a.Ledger.HoldersFrom(ctx, "", "", 10)
	must("the budgets left", err)
	if len(left) == 0 {
		t.Error("nothing is left of a call in progress")
	}
	// Last: a ledger takes a write that fails for a majority it lost. The gateway
	// writes the holders there are, limits included, to count in them (decision 9).
	refused("the gateway creates a holder", store.Configure(ctx, ledger.Org("o2"), 0, ledger.Settings{}))
}
