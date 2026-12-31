package pairorder_test

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/iterion-cloud/iterion/pkg/botsource"
	"github.com/iterion-cloud/iterion/pkg/cloudsched"
	"github.com/iterion-cloud/iterion/pkg/forge"
	"github.com/iterion-cloud/iterion/pkg/internal/mongotest"
	"github.com/iterion-cloud/iterion/pkg/llmroute"
	"github.com/iterion-cloud/iterion/pkg/migrate"
	"github.com/iterion-cloud/iterion/pkg/migrate/migratetest"
	"github.com/iterion-cloud/iterion/pkg/migrate/steps/pairorder"
	"github.com/iterion-cloud/iterion/pkg/platformcfg"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/store"
	mongostore "github.com/iterion-cloud/iterion/pkg/store/mongo"
	"github.com/iterion-cloud/iterion/pkg/trigger"
	"github.com/iterion-cloud/iterion/pkg/webhooks"
)

// The step runs here against the stores it rewrites, each seeded through
// its own writer, and the ledger the command opens (the Mongo twin).

// v7 and clean are fresh policies naming the v7 order and the clean one.
func v7() *llmroute.Policy    { return &llmroute.Policy{PairOrder: slices.Clone(pairorder.V7Order)} }
func clean() *llmroute.Policy { return &llmroute.Policy{PairOrder: slices.Clone(pairorder.CleanOrder)} }

type locator struct {
	URI string `json:"uri"`
	DB  string `json:"db"`
}

// backend provisions one throwaway database per test, opened as `iterion
// migrate epoch` opens it.
type backend struct{ uri string }

func newBackend(t *testing.T) backend {
	t.Helper()
	uri := os.Getenv("ITERION_TEST_MONGO_URI")
	if uri == "" {
		t.Skip("ITERION_TEST_MONGO_URI not set; skipping the Mongo suite of the pair-order step")
	}
	return backend{uri: uri}
}

func (b backend) New(t *testing.T) migratetest.Env {
	t.Helper()
	nonce := make([]byte, 6)
	_, _ = rand.Read(nonce)
	loc, err := json.Marshal(locator{URI: b.uri, DB: "iterion_pairorder_" + hex.EncodeToString(nonce)})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := mongotest.Ctx(t)
	defer cancel()
	env, release, err := b.Reopen(ctx, string(loc))
	if err != nil {
		t.Fatalf("open the migration database: %v", err)
	}
	t.Cleanup(func() {
		drop, cancel := mongotest.TeardownCtx()
		defer cancel()
		if err := env.Handles.Target().Mongo.Drop(drop); err != nil {
			t.Errorf("drop the migration database: %v", err)
		}
		release()
	})
	return env
}

func (b backend) Reopen(ctx context.Context, raw string) (migratetest.Env, func(), error) {
	var loc locator
	if err := json.Unmarshal([]byte(raw), &loc); err != nil {
		return migratetest.Env{}, nil, fmt.Errorf("decode locator: %w", err)
	}
	mdb, err := mongostore.OpenMigrationDatabase(ctx, loc.URI, loc.DB)
	if err != nil {
		return migratetest.Env{}, nil, err
	}
	h, err := migrate.ForMongo(mdb.DB())
	if err != nil {
		return migratetest.Env{}, nil, err
	}
	release := func() {
		closeCtx, cancel := mongotest.TeardownCtx()
		defer cancel()
		_ = mdb.Close(closeCtx)
	}
	return migratetest.Env{Ledger: mongostore.NewSchemaMigrations(mdb.DB()), Handles: h, Locator: raw}, release, nil
}

func runner(t *testing.T, env migratetest.Env, step migrate.Step) *migrate.Runner {
	t.Helper()
	reg, err := migrate.NewRegistry(step)
	if err != nil {
		t.Fatal(err)
	}
	return &migrate.Runner{Registry: reg, Ledger: env.Ledger, Handles: env.Handles, Capabilities: migrate.NewCapabilities(), Actor: "pairorder-test"}
}

// seedSeats writes, through each seat's own store, one document of every
// seat naming the v7 pair order, and beside them documents the step does
// not rewrite: a team routing policy, a subscription and a webhook config
// naming no codex pair, and a launch intent already done naming the v7
// order.
func seedSeats(t *testing.T, db *mongo.Database) {
	t.Helper()
	ctx := context.Background()
	must := func(what string, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("seed %s: %v", what, err)
		}
	}
	must("the platform level", platformcfg.NewMongoPlatformCredentials(db).Put(ctx, platformcfg.PlatformCredentials{Routing: v7(), UpdatedBy: "admin"}))
	_, err := platformcfg.NewMongoScoped[platformcfg.RoutingPolicyRecord](db, platformcfg.ColRoutingPolicies, platformcfg.OrgRoutingPolicyID("org-a")).
		PutIfUnchanged(ctx, platformcfg.RoutingPolicyRecord{Policy: v7(), UpdatedBy: "u1"}, time.Time{})
	must("the org level", err)
	_, err = platformcfg.NewMongoScoped[platformcfg.RoutingPolicyRecord](db, platformcfg.ColRoutingPolicies, platformcfg.TeamRoutingPolicyID("team-b")).
		PutIfUnchanged(ctx, platformcfg.RoutingPolicyRecord{Policy: clean(), UpdatedBy: "u2"}, time.Time{})
	must("a team level", err)
	subs := trigger.NewMongoSubscriptionStore(db)
	must("a subscription", subs.Create(ctx, trigger.Subscription{ID: "sub-1", TenantID: "team-a", BotID: "bot", Routing: v7(), Version: 4, UpdatedAt: pairorder.T0}))
	must("a clean subscription", subs.Create(ctx, trigger.Subscription{ID: "sub-2", TenantID: "team-a", BotID: "bot", Routing: clean(), Version: 2, UpdatedAt: pairorder.T0}))
	must("an approval", forge.NewMongoProvisionApprovalStore(db).Create(ctx, forge.ProvisionApproval{
		ID: "ap-1", OrgID: "org-a", TenantID: "team-a", ConnectionID: "conn", RepoFullName: "o/r", Routing: v7(), RoutingSet: true,
		Expected: &forge.ProvisionExpectation{IntegrationID: "ri-1", Version: 1, WebhookID: "wh-1", WebhookVersion: 1}, CreatedAt: pairorder.T0,
	}))
	must("an integration", forge.NewMongoRepoIntegrationStore(db).Create(ctx, forge.RepoIntegration{
		ID: "ri-1", TenantID: "team-a", ConnectionID: "conn", RepoFullName: "o/r", WebhookID: "wh-1", Version: 1, Routing: v7(), UpdatedAt: pairorder.T0,
	}))
	sched := cloudsched.NewMongoStore(db)
	sb := cloudsched.ScheduledBot{ID: "sched-1", TenantID: "team-a", BotID: "bot", Cron: "0 * * * *", Routing: v7(), NextFireAt: pairorder.T0, UpdatedAt: pairorder.T0}
	must("a schedule", sched.Create(ctx, sb))
	must("a pending intent", sched.PutIntent(ctx, sb))
	done := sb
	done.NextFireAt = pairorder.T0.Add(-time.Hour)
	must("an intent", sched.PutIntent(ctx, done))
	claimed, err := sched.ClaimScheduleIntents(ctx, "sched-1", pairorder.T0.Add(-time.Hour), 10)
	if err != nil || len(claimed) != 2 {
		t.Fatalf("claim the intents: %v %v", claimed, err)
	}
	for _, in := range claimed {
		if strings.HasSuffix(in.ID, "T08:30:00Z") {
			must("a done intent", sched.FinishIntent(ctx, in, false, pairorder.T0))
		}
	}
	hooks := webhooks.NewMongoStores(db).Configs
	must("a webhook config", hooks.Create(ctx, webhooks.Config{ID: "wh-1", TenantID: "team-a", Name: "hook", Version: 1, Routing: v7(), UpdatedAt: pairorder.T0}))
	must("a clean webhook config", hooks.Create(ctx, webhooks.Config{ID: "wh-2", TenantID: "team-a", Name: "hook-2", Version: 3, Routing: clean(), UpdatedAt: pairorder.T0}))
}

// collections are those the step reads and writes.
var collections = []string{
	"platform_settings", platformcfg.ColRoutingPolicies, trigger.SubscriptionsCollectionName, forge.ProvisionApprovalsCollectionName,
	forge.RepoIntegrationsCollectionName, cloudsched.Collection, "schedule_launch_intents", "webhook_configs",
}

// dump is every document of the seat collections, by collection then id.
func dump(t *testing.T, db *mongo.Database) string {
	t.Helper()
	var b strings.Builder
	for _, c := range collections {
		cur, err := db.Collection(c).Find(context.Background(), bson.D{}, options.Find().SetSort(bson.D{{Key: "_id", Value: 1}}))
		if err != nil {
			t.Fatal(err)
		}
		var docs []bson.Raw
		if err := cur.All(context.Background(), &docs); err != nil {
			t.Fatal(err)
		}
		for _, d := range docs {
			fmt.Fprintf(&b, "%s %s\n", c, d.String())
		}
	}
	return b.String()
}

// order reads the pair order of one document at path.
func order(t *testing.T, db *mongo.Database, collection, id, path string) []string {
	t.Helper()
	raw, err := db.Collection(collection).FindOne(context.Background(), bson.D{{Key: "_id", Value: id}}).Raw()
	if err != nil {
		t.Fatalf("read %s %s: %v", collection, id, err)
	}
	var out []string
	if err := raw.Lookup(append(strings.Split(path, "."), "pair_order")...).Unmarshal(&out); err != nil {
		t.Fatalf("read %s %s pair order: %v", collection, id, err)
	}
	return out
}

// The census reads every seat, counts each document naming a rewritten
// pair but a done intent, and writes none; the apply
// rewrites them as their own stores read them back — the version bumped
// where they carry one, so an editor holding the document as it was
// conflicts — and leaves the others; verify then counts none. A second
// pass is the same state: its census counts none and its apply is a
// recorded no-op.
func TestThePairOrderStepRewritesEverySeatOnMongo(t *testing.T) {
	env := newBackend(t).New(t)
	db := env.Handles.Target().Mongo
	ctx := context.Background()
	seedSeats(t, db)
	before := dump(t, db)
	r := runner(t, env, &pairorder.Step{})

	reps, err := r.Census(ctx, nil)
	if err != nil || reps[0].Count != 8 || reps[0].Outcome != migrate.OutcomeCensused {
		t.Fatalf("census = %+v %v, want the eight seats' documents", reps, err)
	}
	notes := strings.Join(reps[0].Notes, "\n")
	for _, at := range []string{
		"platform_settings/platform_credentials", "llm_routing_policies org:org-a", "trigger_subscriptions sub-1 (tenant team-a)",
		"forge_provision_approvals ap-1 (tenant team-a)", "repo_integrations ri-1 (tenant team-a)", "scheduled_bots sched-1 (tenant team-a)",
		"schedule_launch_intents sched-1:2026-12-01T09:30:00Z (tenant team-a)", "webhook_configs wh-1 (tenant team-a)",
	} {
		if want := "rewrite " + at + ": [" + strings.Join(pairorder.V7Order, ", ") + "] → [" + strings.Join(pairorder.V7Rewritten, ", ") + "]"; !strings.Contains(notes, want) {
			t.Errorf("the census lacks %q:\n%s", want, notes)
		}
	}
	if want := "approval forge_provision_approvals ap-1 (tenant team-a): the apply rewrites its integration ri-1 (reviewed at version 1) and its webhook config wh-1 (reviewed at version 1)"; !strings.Contains(notes, want) {
		t.Errorf("the census lacks %q:\n%s", want, notes)
	}
	for _, unwanted := range []string{"rewrite llm_routing_policies team:team-b", "rewrite trigger_subscriptions sub-2", "rewrite webhook_configs wh-2", "T08:30:00Z"} {
		if strings.Contains(notes, unwanted) {
			t.Errorf("the census names %q:\n%s", unwanted, notes)
		}
	}
	if got := dump(t, db); got != before {
		t.Fatalf("the census wrote:\n%s\nwant\n%s", got, before)
	}

	orgLevel := platformcfg.NewMongoScoped[platformcfg.RoutingPolicyRecord](db, platformcfg.ColRoutingPolicies, platformcfg.OrgRoutingPolicyID("org-a"))
	held, err := orgLevel.Get(ctx)
	if err != nil {
		t.Fatal(err)
	}
	reps, err = r.Apply(ctx, nil, migrate.ApplyOptions{})
	if err != nil || reps[0].Outcome != migrate.OutcomeApplied || reps[0].Count != 8 {
		t.Fatalf("apply = %+v %v, want the eight rewritten", reps, err)
	}
	if n := strings.Join(reps[0].Notes, "\n"); !strings.Contains(n, "8 pair order(s) rewritten") {
		t.Errorf("the apply's notes = %q", n)
	}

	creds, err := platformcfg.NewMongoPlatformCredentials(db).Get(ctx)
	if err != nil || !slices.Equal(creds.Routing.PairOrder, pairorder.V7Rewritten) || creds.UpdatedBy != pairorder.UpdatedBy {
		t.Errorf("the platform level after the apply: %+v %v", creds, err)
	}
	rec, err := orgLevel.Get(ctx)
	if err != nil || !slices.Equal(rec.Policy.PairOrder, pairorder.V7Rewritten) || rec.UpdatedBy != pairorder.UpdatedBy || rec.UpdatedAt.Equal(held.UpdatedAt) {
		t.Errorf("the org level after the apply: %+v %v", rec, err)
	}
	if ok, err := orgLevel.PutIfUnchanged(ctx, platformcfg.RoutingPolicyRecord{Policy: v7()}, held.UpdatedAt); ok || err != nil {
		t.Errorf("an org-level editor holding the record as it was wrote over the rewrite: %v %v", ok, err)
	}
	subs := trigger.NewMongoSubscriptionStore(db)
	sub, err := subs.Get(ctx, "sub-1")
	if err != nil || !slices.Equal(sub.Routing.PairOrder, pairorder.V7Rewritten) || sub.Version != 5 || sub.UpdatedAt.Equal(pairorder.T0) {
		t.Errorf("the subscription after the apply: v%d %v at %s (%v)", sub.Version, sub.Routing, sub.UpdatedAt, err)
	}
	stale := sub
	stale.Version, stale.Routing = 4, v7()
	if err := subs.Update(ctx, stale); !errors.Is(err, trigger.ErrSubscriptionConflict) {
		t.Errorf("a subscription editor holding v4 wrote over the rewrite: %v", err)
	}
	ap, err := forge.NewMongoProvisionApprovalStore(db).Get(ctx, "ap-1")
	if err != nil || !slices.Equal(ap.Routing.PairOrder, pairorder.V7Rewritten) || !ap.RoutingSet {
		t.Errorf("the approval after the apply: %+v %v", ap.Routing, err)
	}
	integrations := forge.NewMongoRepoIntegrationStore(db)
	ri, err := integrations.GetProvision(ctx, "ri-1")
	if err != nil || !slices.Equal(ri.Routing.PairOrder, pairorder.V7Rewritten) || ri.Version != 2 {
		t.Errorf("the integration after the apply: v%d %v (%v)", ri.Version, ri.Routing, err)
	}
	staleRI := ri
	staleRI.Version, staleRI.Routing = 1, v7()
	if err := integrations.Update(ctx, staleRI); !errors.Is(err, forge.ErrIntegrationConflict) {
		t.Errorf("an integration editor holding v1 wrote over the rewrite: %v", err)
	}
	sched := cloudsched.NewMongoStore(db)
	if sb, err := sched.Get(ctx, "sched-1"); err != nil || !slices.Equal(sb.Routing.PairOrder, pairorder.V7Rewritten) || sb.UpdatedAt.Equal(pairorder.T0) {
		t.Errorf("the schedule after the apply: %v at %s (%v)", sb.Routing, sb.UpdatedAt, err)
	}
	pending, err := sched.ClaimScheduleIntents(ctx, "sched-1", pairorder.T0.Add(time.Hour), 10)
	if err != nil || len(pending) != 1 || !slices.Equal(pending[0].Schedule.Routing.PairOrder, pairorder.V7Rewritten) {
		t.Errorf("the pending intent after the apply: %+v %v", pending, err)
	}
	if got := order(t, db, "schedule_launch_intents", "sched-1:2026-12-01T08:30:00Z", "schedule.routing"); !slices.Equal(got, pairorder.V7Order) {
		t.Errorf("the done intent was rewritten: %v", got)
	}
	hooks := webhooks.NewMongoStores(db).Configs
	cfg, err := hooks.Get(ctx, "wh-1")
	if err != nil || !slices.Equal(cfg.Routing.PairOrder, pairorder.V7Rewritten) || cfg.Version != 2 {
		t.Errorf("the webhook config after the apply: v%d %v (%v)", cfg.Version, cfg.Routing, err)
	}
	staleCfg := cfg
	staleCfg.Version, staleCfg.Routing = 1, v7()
	if err := hooks.Update(ctx, staleCfg); !errors.Is(err, webhooks.ErrConflict) {
		t.Errorf("a webhook editor holding v1 wrote over the rewrite: %v", err)
	}
	for _, kept := range [][3]string{{"webhook_configs", "wh-2", "routing"}, {trigger.SubscriptionsCollectionName, "sub-2", "routing"}, {platformcfg.ColRoutingPolicies, "team:team-b", "policy"}} {
		if got := order(t, db, kept[0], kept[1], kept[2]); !slices.Equal(got, pairorder.CleanOrder) {
			t.Errorf("%s %s was written: %v", kept[0], kept[1], got)
		}
	}
	if reps, err := r.Verify(ctx, nil); err != nil || reps[0].Count != 0 || reps[0].Outcome != migrate.OutcomeVerified {
		t.Fatalf("verify after the apply = %+v %v, want verified at 0", reps, err)
	}
}

// A second pass changes nothing: once applied, the census counts none and
// the apply is a recorded no-op that writes no document.
func TestASecondPairOrderPassChangesNothingOnMongo(t *testing.T) {
	env := newBackend(t).New(t)
	db := env.Handles.Target().Mongo
	ctx := context.Background()
	seedSeats(t, db)
	r := runner(t, env, &pairorder.Step{})
	if _, err := r.Census(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Apply(ctx, nil, migrate.ApplyOptions{}); err != nil {
		t.Fatal(err)
	}
	applied := dump(t, db)
	reps, err := r.Census(ctx, nil)
	if err != nil || reps[0].Count != 0 || reps[0].State != migrate.StateApplied {
		t.Fatalf("second census = %+v %v, want 0 on the applied step", reps, err)
	}
	reps, err = r.Apply(ctx, nil, migrate.ApplyOptions{})
	if err != nil || reps[0].Outcome != migrate.OutcomeNoop {
		t.Fatalf("second apply = %+v %v, want a recorded no-op", reps, err)
	}
	if got := dump(t, db); got != applied {
		t.Fatalf("the second pass wrote:\n%s\nwant\n%s", got, applied)
	}
}

// Two applies that read the store before either writes — an apply and a
// --resume beside it — write each document once: every write is fenced on
// the document as it was read, so the second finds each one moved and
// writes none.
func TestTwoPairOrderAppliesFromOneReadWriteOnceOnMongo(t *testing.T) {
	env := newBackend(t).New(t)
	db := env.Handles.Target().Mongo
	seedSeats(t, db)
	once := newBackend(t).New(t)
	seedSeats(t, once.Handles.Target().Mongo)
	if _, err := (&pairorder.Step{}).Apply(context.Background(), once.Handles.Target(), 8); err != nil {
		t.Fatal(err)
	}
	first, second, err := pairorder.WriteTwiceFromOneRead(context.Background(), env.Handles.Target())
	if first != 8 || second != 0 || !errors.Is(err, pairorder.ErrMoved) {
		t.Fatalf("two writes from one read = %d then %d (%v), want 8 then none, each document moved", first, second, err)
	}
	if got, want := written(t, db), written(t, once.Handles.Target().Mongo); got != want {
		t.Fatalf("two writes from one read left\n%s\none apply leaves\n%s", got, want)
	}
}

// written is what an apply writes of every seat document: its version and
// its pair order, by seat then id — never the instants it stamps.
func written(t *testing.T, db *mongo.Database) string {
	t.Helper()
	var b strings.Builder
	for _, s := range pairorder.Seats() {
		cur, err := db.Collection(s.Collection).Find(context.Background(), bson.D{}, options.Find().SetSort(bson.D{{Key: "_id", Value: 1}}))
		if err != nil {
			t.Fatal(err)
		}
		var docs []bson.Raw
		if err := cur.All(context.Background(), &docs); err != nil {
			t.Fatal(err)
		}
		for _, d := range docs {
			fmt.Fprintf(&b, "%s %s version=%s order=%s\n", s.Collection, d.Lookup("_id"), d.Lookup("version"), d.Lookup(append(strings.Split(s.Path, "."), "pair_order")...))
		}
	}
	return b.String()
}

// An edit landing between the apply's read and its write is never
// overwritten: the apply writes the others, fails naming it and stays
// resumable, and --resume reads the edited document and rewrites what the
// edit left, the edit kept.
func TestAConcurrentPairOrderEditIsKeptOnMongo(t *testing.T) {
	env := newBackend(t).New(t)
	db := env.Handles.Target().Mongo
	ctx := context.Background()
	seedSeats(t, db)
	integrations := forge.NewMongoRepoIntegrationStore(db)
	edited := []string{"codex+openai_key", "claw+anthropic_key"}
	step := pairorder.WithBeforeWrite(func(collection, id string) {
		if collection != forge.RepoIntegrationsCollectionName {
			return
		}
		ri, err := integrations.GetProvision(ctx, id)
		if err != nil {
			t.Errorf("read the integration to edit: %v", err)
			return
		}
		ri.Routing = &llmroute.Policy{PairOrder: slices.Clone(edited)}
		if err := integrations.Update(ctx, ri); err != nil {
			t.Errorf("the edit: %v", err)
		}
	})
	r := runner(t, env, step)
	if _, err := r.Census(ctx, nil); err != nil {
		t.Fatal(err)
	}
	_, err := r.Apply(ctx, nil, migrate.ApplyOptions{})
	if !errors.Is(err, pairorder.ErrMoved) || !strings.Contains(err.Error(), "repo_integrations ri-1 (tenant team-a) was written or deleted since this apply read it") {
		t.Fatalf("apply under an edit = %v, want the edited integration named", err)
	}
	if got := order(t, db, forge.RepoIntegrationsCollectionName, "ri-1", "routing"); !slices.Equal(got, edited) {
		t.Fatalf("the edit was overwritten: %v", got)
	}
	if got := order(t, db, "webhook_configs", "wh-1", "routing"); !slices.Equal(got, pairorder.V7Rewritten) {
		t.Fatalf("the documents beside the edited one were not written: %v", got)
	}
	reps, err := runner(t, env, &pairorder.Step{}).Apply(ctx, nil, migrate.ApplyOptions{Resume: true})
	if err != nil || reps[0].Outcome != migrate.OutcomeApplied || reps[0].Count != 1 {
		t.Fatalf("resume = %+v %v, want the edited integration rewritten", reps, err)
	}
	if got := order(t, db, forge.RepoIntegrationsCollectionName, "ri-1", "routing"); !slices.Equal(got, []string{"claw+openai_key", "claw+anthropic_key"}) {
		t.Fatalf("after the resume: %v, want the edit rewritten", got)
	}
}

// A webhook config a forge webhook migration sealed is never written, and
// Verify counts it: the apply rewrites the integration beside it and ends
// incomplete, the sealed config as it was, and a --resume writes nothing
// and ends the same.
func TestASealedWebhookConfigKeepsThePairOrderStepApplyingOnMongo(t *testing.T) {
	env := newBackend(t).New(t)
	db := env.Handles.Target().Mongo
	ctx := context.Background()
	if err := forge.NewMongoRepoIntegrationStore(db).Create(ctx, forge.RepoIntegration{
		ID: "ri-1", TenantID: "team-a", ConnectionID: "conn", RepoFullName: "o/r", WebhookID: "wh-old", CandidateWebhookID: "wh-new", Version: 3, Routing: v7(), UpdatedAt: pairorder.T0,
	}); err != nil {
		t.Fatal(err)
	}
	hooks := webhooks.NewMongoStores(db).Configs
	if err := hooks.Create(ctx, webhooks.Config{ID: "wh-old", TenantID: "team-a", Name: "old", Version: 5, ProvisionFrozen: true, ProvisionIntegrationID: "ri-1", Routing: v7(), UpdatedAt: pairorder.T0}); err != nil {
		t.Fatal(err)
	}
	sealedAsSeeded := func(when string) {
		t.Helper()
		if old, err := hooks.Get(ctx, "wh-old"); err != nil || !old.ProvisionFrozen || !slices.Equal(old.Routing.PairOrder, pairorder.V7Order) || old.Version != 5 {
			t.Fatalf("the sealed webhook config %s: frozen %v v%d %v (%v)", when, old.ProvisionFrozen, old.Version, old.Routing, err)
		}
	}
	r := runner(t, env, &pairorder.Step{})
	reps, err := r.Census(ctx, nil)
	if err != nil || reps[0].Count != 1 {
		t.Fatalf("census = %+v %v, want the integration alone", reps, err)
	}
	want := "sealed webhook_configs wh-old (tenant team-a): [" + strings.Join(pairorder.V7Order, ", ") + "] is left as it is: provision_frozen is set by a forge webhook migration (repo integration ri-1) and no writer unsets it"
	if notes := strings.Join(reps[0].Notes, "\n"); !strings.Contains(notes, want) {
		t.Errorf("the census lacks %q:\n%s", want, notes)
	}
	if _, err := r.Apply(ctx, nil, migrate.ApplyOptions{}); !errors.Is(err, migrate.ErrIncomplete) {
		t.Fatalf("apply = %v, want it incomplete on the sealed config", err)
	}
	if got := order(t, db, forge.RepoIntegrationsCollectionName, "ri-1", "routing"); !slices.Equal(got, pairorder.V7Rewritten) {
		t.Errorf("the integration after the apply: %v", got)
	}
	sealedAsSeeded("after the apply")
	vr, err := r.Verify(ctx, nil)
	if !errors.Is(err, migrate.ErrNotDone) || vr[0].Count != 1 || vr[0].State != migrate.StateApplying {
		t.Fatalf("verify = %+v %v, want the sealed config counted on an applying step", vr, err)
	}
	if _, err := runner(t, env, &pairorder.Step{}).Apply(ctx, nil, migrate.ApplyOptions{Resume: true}); !errors.Is(err, migrate.ErrIncomplete) {
		t.Fatalf("resume = %v, want it incomplete on the sealed config", err)
	}
	sealedAsSeeded("after the resume")
}

// A schedule tick between the census and the apply, which claims the next
// slot and stamps updated_at without touching the routing, leaves the
// apply authorised: it rewrites the schedule, and the ticker claims the
// slot after.
func TestAScheduleTickBetweenCensusAndApplyKeepsTheApplyOnMongo(t *testing.T) {
	env := newBackend(t).New(t)
	db := env.Handles.Target().Mongo
	ctx := context.Background()
	sched := cloudsched.NewMongoStore(db)
	if err := sched.Create(ctx, cloudsched.ScheduledBot{ID: "sched-1", TenantID: "team-a", BotID: "bot", Cron: "* * * * *", Routing: v7(), NextFireAt: pairorder.T0, UpdatedAt: pairorder.T0}); err != nil {
		t.Fatal(err)
	}
	r := runner(t, env, &pairorder.Step{})
	if reps, err := r.Census(ctx, nil); err != nil || reps[0].Count != 1 {
		t.Fatalf("census = %+v %v", reps, err)
	}
	if ok, err := sched.ClaimTick(ctx, "sched-1", pairorder.T0, pairorder.T0.Add(time.Minute), pairorder.T0.Add(time.Second)); err != nil || !ok {
		t.Fatalf("the tick = %v %v", ok, err)
	}
	reps, err := r.Apply(ctx, nil, migrate.ApplyOptions{})
	if err != nil || reps[0].Outcome != migrate.OutcomeApplied || reps[0].Count != 1 {
		t.Fatalf("apply after a tick = %+v %v, want the schedule rewritten", reps, err)
	}
	sb, err := sched.Get(ctx, "sched-1")
	if err != nil || !slices.Equal(sb.Routing.PairOrder, pairorder.V7Rewritten) || !sb.NextFireAt.Equal(pairorder.T0.Add(time.Minute)) {
		t.Fatalf("the schedule after the apply: %v next %s (%v)", sb.Routing, sb.NextFireAt, err)
	}
	if ok, err := sched.ClaimTick(ctx, "sched-1", pairorder.T0.Add(time.Minute), pairorder.T0.Add(2*time.Minute), pairorder.T0.Add(time.Minute+time.Second)); err != nil || !ok {
		t.Fatalf("the tick after the apply = %v %v", ok, err)
	}
}

// A schedule editor commits against nothing (cloudsched's Update reads,
// patches and replaces by _id): one that read the schedule before the
// apply writes the codex pair back. Verify counts it, and on the applied
// step a census then an apply rewrite it, the editor's patch kept.
func TestAnUnfencedEditorWritingTheCodexPairBackIsRewrittenAgainOnMongo(t *testing.T) {
	env := newBackend(t).New(t)
	db := env.Handles.Target().Mongo
	ctx := context.Background()
	sched := cloudsched.NewMongoStore(db)
	if err := sched.Create(ctx, cloudsched.ScheduledBot{ID: "sched-1", TenantID: "team-a", BotID: "bot", Cron: "0 * * * *", Routing: v7(), NextFireAt: pairorder.T0, UpdatedAt: pairorder.T0}); err != nil {
		t.Fatal(err)
	}
	editor, err := sched.Get(ctx, "sched-1")
	if err != nil {
		t.Fatal(err)
	}
	r := runner(t, env, &pairorder.Step{})
	if _, err := r.Census(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if reps, err := r.Apply(ctx, nil, migrate.ApplyOptions{}); err != nil || reps[0].Outcome != migrate.OutcomeApplied {
		t.Fatalf("apply = %+v %v", reps, err)
	}
	editor.Cron = "5 * * * *"
	if _, err := db.Collection(cloudsched.Collection).ReplaceOne(ctx, bson.D{{Key: "_id", Value: "sched-1"}}, editor); err != nil {
		t.Fatal(err)
	}
	if got := order(t, db, cloudsched.Collection, "sched-1", "routing"); !slices.Equal(got, pairorder.V7Order) {
		t.Fatalf("the editor's write: %v", got)
	}
	if vr, err := r.Verify(ctx, nil); !errors.Is(err, migrate.ErrNotDone) || vr[0].Count != 1 {
		t.Fatalf("verify = %+v %v, want the schedule counted", vr, err)
	}
	if reps, err := r.Census(ctx, nil); err != nil || reps[0].Count != 1 {
		t.Fatalf("census = %+v %v", reps, err)
	}
	if reps, err := r.Apply(ctx, nil, migrate.ApplyOptions{}); err != nil || reps[0].Outcome != migrate.OutcomeApplied || reps[0].Count != 1 {
		t.Fatalf("apply = %+v %v, want the schedule rewritten again", reps, err)
	}
	sb, err := sched.Get(ctx, "sched-1")
	if err != nil || !slices.Equal(sb.Routing.PairOrder, pairorder.V7Rewritten) || sb.Cron != "5 * * * *" {
		t.Fatalf("the schedule after the second apply: %v %q (%v)", sb.Routing, sb.Cron, err)
	}
}

// The report reads the stores beside the seats as their own types store
// them: a bot source's manifest, the runs that may run again, the
// credential owners.
func TestThePairOrderCensusReportsWhatItLeavesOnMongo(t *testing.T) {
	env := newBackend(t).New(t)
	db := env.Handles.Target().Mongo
	ctx := context.Background()
	insert := func(collection string, v any) {
		t.Helper()
		doc, err := bson.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Collection(collection).InsertOne(ctx, bson.Raw(doc)); err != nil {
			t.Fatalf("insert into %s: %v", collection, err)
		}
	}
	insert(botsource.CollectionName, botsource.BotSource{ID: "b1", TenantID: "team-a", Slug: "codexy", Version: 2,
		Files: map[string]string{"manifest.yaml": "name: codexy\nrouting:\n  pair_order: [codex+chatgpt_forfait, claw+openai_compatible_key]\n"}})
	insert(botsource.CollectionName, botsource.BotSource{ID: "b2", TenantID: "team-b", Slug: "broken", Version: 1,
		Files: map[string]string{"manifest.yaml": "name: broken\nno_such_key: true\n"}})
	frozen := func(id string, st store.RunStatus, deleted bool) store.Run {
		r := store.Run{ID: id, TenantID: "team-a", Status: st, LLMRoutePolicy: &store.RunLLMRoutePolicy{PairOrder: []string{"claude_code+claude_forfait", "codex+chatgpt_forfait"}}}
		if deleted {
			r.DeletedAt = &pairorder.T0
		}
		return r
	}
	for _, r := range []store.Run{
		frozen("run-paused", store.RunStatusPausedWaitingHuman, false),
		frozen("run-parked", store.RunStatusFailedResumable, false),
		frozen("run-finished", store.RunStatusFinished, false),
		frozen("run-deleted", store.RunStatusRunning, true),
		{ID: "run-clean", TenantID: "team-a", Status: store.RunStatusRunning, LLMRoutePolicy: &store.RunLLMRoutePolicy{PairOrder: slices.Clone(pairorder.CleanOrder)}},
	} {
		insert("runs", r)
	}
	insert(secrets.OAuthCollectionName, secrets.OAuthRecord{ID: "o1", UserID: secrets.OrgOwnerKey("team-a"), Kind: secrets.OAuthKindCodex})
	insert(secrets.OAuthCollectionName, secrets.OAuthRecord{ID: "o2", UserID: secrets.OrgOwnerKey("team-c"), Kind: secrets.OAuthKindCodex})
	insert(secrets.OAuthCollectionName, secrets.OAuthRecord{ID: "o3", UserID: secrets.OrgOwnerKey("team-d"), Kind: secrets.OAuthKindClaudeCode})
	insert(secrets.ApiKeysCollectionName, secrets.ApiKey{ID: "k1", TenantID: "team-a", ScopeTeamID: "team-a", Provider: secrets.ProviderOpenAI})
	insert(secrets.ApiKeysCollectionName, secrets.ApiKey{ID: "k2", TenantID: "team-d", ScopeTeamID: "team-d", Provider: secrets.ProviderOpenAI})
	insert(secrets.ApiKeysCollectionName, secrets.ApiKey{ID: "k3", TenantID: "team-c", ScopeTeamID: "team-c", Provider: secrets.ProviderAnthropic})

	reps, err := runner(t, env, &pairorder.Step{}).Census(ctx, nil)
	if err != nil || reps[0].Count != 0 {
		t.Fatalf("census = %+v %v", reps, err)
	}
	notes := strings.Join(reps[0].Notes, "\n")
	for _, want := range []string{
		"manifest team-a/codexy (b1 v2) manifest.yaml: pair_order names [codex+chatgpt_forfait]",
		"undecodable team-b/broken (b2 v1) manifest.yaml: ",
		"run run-parked (failed_resumable, tenant team-a): it froze [codex+chatgpt_forfait]",
		"run run-paused (paused_waiting_human, tenant team-a): it froze [codex+chatgpt_forfait]",
		"key-and-forfait team team-a: holds an OpenAI key and a ChatGPT forfait",
	} {
		if !strings.Contains(notes, want) {
			t.Errorf("the census lacks %q:\n%s", want, notes)
		}
	}
	for _, unwanted := range []string{"run-finished", "run-deleted", "run-clean", "team team-c", "team team-d"} {
		if strings.Contains(notes, unwanted) {
			t.Errorf("the census names %q:\n%s", unwanted, notes)
		}
	}
}

// pausing is the kill witness's step: it pauses after two writes.
var pausing = migratetest.StepKill{
	Step: func(_ migratetest.Env, paused func()) migrate.Step {
		if paused == nil {
			return &pairorder.Step{}
		}
		return pairorder.PausingAfter(2, paused)
	},
	Seed: func(t *testing.T, env migratetest.Env) { seedSeats(t, env.Handles.Target().Mongo) },
	AtKill: func(t *testing.T, env migratetest.Env) {
		if n := strings.Count(dump(t, env.Handles.Target().Mongo), "claw+chatgpt_forfait"); n != 2 {
			t.Fatalf("%d documents rewritten at the kill, want the 2 written before it", n)
		}
	},
	Resumed: 6,
	Converged: func(t *testing.T, env migratetest.Env) {
		db := env.Handles.Target().Mongo
		if n := strings.Count(dump(t, db), "claw+chatgpt_forfait"); n != 8 {
			t.Fatalf("%d documents rewritten after the resume, want the 8", n)
		}
		if ri, err := forge.NewMongoRepoIntegrationStore(db).GetProvision(context.Background(), "ri-1"); err != nil || ri.Version != 2 {
			t.Fatalf("the integration is v%d after the resume (%v), want rewritten once", ri.Version, err)
		}
	},
}

// A SIGKILL in the middle of the apply leaves documents rewritten in part;
// the resume rewrites the others once, and a further apply writes nothing.
func TestThePairOrderStepKillMidApplyThenResumeOnMongo(t *testing.T) {
	migratetest.KillStepMidApply(t, newBackend(t), "TestThePairOrderStepKillHelperProcess", pausing)
}

// TestThePairOrderStepKillHelperProcess is the child the kill witness
// re-runs.
func TestThePairOrderStepKillHelperProcess(t *testing.T) {
	migratetest.HelperProcessStep(t, newBackend(t), pausing)
}
