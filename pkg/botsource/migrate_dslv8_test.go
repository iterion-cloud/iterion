package botsource_test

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

	"github.com/iterion-cloud/iterion/pkg/botsource"
	"github.com/iterion-cloud/iterion/pkg/dsl/parser"
	"github.com/iterion-cloud/iterion/pkg/internal/mongotest"
	"github.com/iterion-cloud/iterion/pkg/migrate"
	"github.com/iterion-cloud/iterion/pkg/migrate/migratetest"
	"github.com/iterion-cloud/iterion/pkg/migrate/steps/dslv8"
	"github.com/iterion-cloud/iterion/pkg/store"
	mongostore "github.com/iterion-cloud/iterion/pkg/store/mongo"
)

// The runner step that rewrites the stored bot sources toward v8
// (pkg/migrate/steps/dslv8) runs here against the store it rewrites: the
// package CI's mongo-conformance job runs. The ledger is the Mongo twin
// the command opens.

// storedV7Bot is a v7 source as the cloud store holds it: profile 1, a
// language alias and an in-source preset.
const storedV7Bot = `## A v7 bundle stored in the cloud.

vars:
  target: string = "default"

presets:
  staging:
    target: "staging.example.com"

schema out:
  ok: bool

tool gen:
  language: node
  script: "console.log(JSON.stringify({ok: true}))"
  output: out

workflow stored:
  worktree: none
  sandbox: none
  entry: gen
  gen -> done
`

const storedV7Manifest = "name: stored\nschema_version: 1\ncompat:\n  reserved: true\n"

// storedCleanBot is in profile 2 with nothing to rewrite, and a tool
// permission: only its author settles.
const storedCleanBot = `dsl: 2

schema out:
  ok: bool

tool gen:
  command: "echo"
  output: out
  permission: ask

workflow clean:
  worktree: none
  sandbox: none
  entry: gen
  gen -> done
`

type dslv8Locator struct {
	URI string `json:"uri"`
	DB  string `json:"db"`
}

// dslv8Backend provisions one throwaway database per test, opened as
// `iterion migrate epoch` opens it.
type dslv8Backend struct{ uri string }

func newDSLV8Backend(t *testing.T) dslv8Backend {
	t.Helper()
	uri := os.Getenv("ITERION_TEST_MONGO_URI")
	if uri == "" {
		t.Skip("ITERION_TEST_MONGO_URI not set; skipping the Mongo suite of the bot-sources-dsl-v8 step")
	}
	return dslv8Backend{uri: uri}
}

func (b dslv8Backend) New(t *testing.T) migratetest.Env {
	t.Helper()
	nonce := make([]byte, 6)
	_, _ = rand.Read(nonce)
	loc, err := json.Marshal(dslv8Locator{URI: b.uri, DB: "iterion_dslv8_" + hex.EncodeToString(nonce)})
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
	if err := botsource.NewMongoStore(env.Handles.Target().Mongo).EnsureSchema(ctx); err != nil {
		t.Fatal(err)
	}
	return env
}

func (b dslv8Backend) Reopen(ctx context.Context, locator string) (migratetest.Env, func(), error) {
	var loc dslv8Locator
	if err := json.Unmarshal([]byte(locator), &loc); err != nil {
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
	return migratetest.Env{Ledger: mongostore.NewSchemaMigrations(mdb.DB()), Handles: h, Locator: locator}, release, nil
}

func dslv8Runner(t *testing.T, env migratetest.Env, step migrate.Step) *migrate.Runner {
	t.Helper()
	reg, err := migrate.NewRegistry(step)
	if err != nil {
		t.Fatal(err)
	}
	return &migrate.Runner{Registry: reg, Ledger: env.Ledger, Handles: env.Handles, Capabilities: migrate.NewCapabilities(), Actor: "dslv8-test"}
}

func seedRow(t *testing.T, env migratetest.Env, tenant, slug string, files map[string]string) botsource.BotSource {
	t.Helper()
	ctx := store.WithTenant(context.Background(), tenant)
	row, err := botsource.NewMongoStore(env.Handles.Target().Mongo).Create(ctx, botsource.BotSource{TenantID: tenant, Slug: slug, Files: files})
	if err != nil {
		t.Fatalf("seed %s/%s: %v", tenant, slug, err)
	}
	return row
}

func v7Files() map[string]string {
	return map[string]string{"main.bot": storedV7Bot, "manifest.yaml": storedV7Manifest}
}

// stored reads every live row by id.
func stored(t *testing.T, env migratetest.Env) map[string]botsource.BotSource {
	t.Helper()
	rows, err := botsource.ScanRows(context.Background(), env.Handles.Target().Mongo.Collection(botsource.CollectionName))
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]botsource.BotSource{}
	for _, r := range rows {
		out[r.ID] = r
	}
	return out
}

// state is each row's version and content digest.
func state(t *testing.T, env migratetest.Env) map[string]string {
	t.Helper()
	out := map[string]string{}
	for id, r := range stored(t, env) {
		out[id] = fmt.Sprintf("v%d %s", r.Version, botsource.Digest(r.Files))
	}
	return out
}

func inProfile2(row botsource.BotSource) bool {
	for rel, content := range row.Files {
		if strings.HasSuffix(rel, ".bot") && parser.ReadPreamble(content).Profile != 2 {
			return false
		}
	}
	return true
}

// The census reads every tenant's rows and the history and writes none of
// them; the apply rewrites the rows to rewrite through the store's
// versioned writer — a new version, its snapshot, the history kept — and
// leaves the others as they are; verify then counts none. A second pass is
// the same state: its census counts none and its apply is a recorded
// no-op that writes no row.
func TestDSLV8StepRewritesTheStoredSourcesOnMongo(t *testing.T) {
	env := newDSLV8Backend(t).New(t)
	ctx := context.Background()
	every := seedRow(t, env, "team-a", "every", v7Files())
	every.Files = map[string]string{"main.bot": storedV7Bot + "\n## edited once\n", "manifest.yaml": storedV7Manifest}
	every, err := botsource.NewMongoStore(env.Handles.Target().Mongo).Update(store.WithTenant(ctx, "team-a"), every)
	if err != nil {
		t.Fatal(err)
	}
	native := seedRow(t, env, botsource.PlatformTenantID, "native", v7Files())
	clean := seedRow(t, env, "team-b", "clean", map[string]string{"main.bot": storedCleanBot, "manifest.yaml": "name: clean\nschema_version: 1\n"})
	loose := seedRow(t, env, "team-b", "loose", map[string]string{"main.bot": storedV7Bot})
	seedRuns(t, env)
	before := state(t, env)
	r := dslv8Runner(t, env, &dslv8.Step{})

	reps, err := r.Census(ctx, nil)
	if err != nil {
		t.Fatalf("census: %v", err)
	}
	if reps[0].Count != 2 || reps[0].Outcome != migrate.OutcomeCensused {
		t.Fatalf("census = %+v, want 2 rows to rewrite", reps[0])
	}
	notes := strings.Join(reps[0].Notes, "\n")
	for _, want := range []string{
		"rewrite team-a/every (" + every.ID + " v2): main.bot [",
		"rewrite platform:/native (" + native.ID + " v1): main.bot [",
		"held team-b/loose (" + loose.ID + " v1): ",
		"left team-b/clean (" + clean.ID + " v1): [tool.permission] remedy: ",
		"at 1 place(s): main.bot:9 node gen ",
		"strands team-a/every (" + every.ID + " v2): " + strandsOfEvery(censusLeadText, "answer or resume them before --apply"),
		"history team-a/every (" + every.ID + "): v1, v2 hold a .bot in profile 1",
	} {
		if !strings.Contains(notes, want) {
			t.Errorf("the census report lacks %q:\n%s", want, notes)
		}
	}
	if got := state(t, env); fmt.Sprint(got) != fmt.Sprint(before) {
		t.Fatalf("the census wrote rows:\n got %v\nwant %v", got, before)
	}
	for _, unnamed := range []string{"run-deleted", "run-running", "run-finished", "run-failed", "run-queued", "run-unhashed", "run-other-tenant"} {
		if strings.Contains(notes, unnamed) {
			t.Errorf("the census names %s, a run no rewrite strands:\n%s", unnamed, notes)
		}
	}
	if !strings.HasSuffix(reps[0].Notes[0], "; 6 run(s) of a source to rewrite resume only forced once it is") {
		t.Errorf("summary = %q, want the six stranded runs counted", reps[0].Notes[0])
	}

	reps, err = r.Apply(ctx, nil, migrate.ApplyOptions{})
	if err != nil || reps[0].Outcome != migrate.OutcomeApplied || reps[0].Count != 2 {
		t.Fatalf("apply: %+v %v, want 2 rows rewritten", reps, err)
	}
	if want := "strands team-a/every (" + every.ID + " v2): " + strandsOfEvery(appliedLeadText, "answer or resume them (iterion remote runs resume <run id>), adding --force where the resume is refused because the workflow source changed"); len(reps[0].Notes) != 2 ||
		!strings.HasPrefix(reps[0].Notes[0], "2 source(s) rewritten") || !strings.Contains(reps[0].Notes[0], "unless the resume is forced (iterion remote runs resume <run id> --force)") ||
		!strings.HasSuffix(reps[0].Notes[0], "6 such run(s) are named below") || reps[0].Notes[1] != want {
		t.Fatalf("the apply's notes:\n%s\nwant the count line, then the six runs the rewrite of team-a/every strands:\n%s", strings.Join(reps[0].Notes, "\n"), want)
	}
	rows := stored(t, env)
	st := botsource.NewMongoStore(env.Handles.Target().Mongo)
	for _, w := range []botsource.BotSource{every, native} {
		got := rows[w.ID]
		if got.Version != w.Version+1 || got.UpdatedBy != dslv8.UpdatedBy || !inProfile2(got) ||
			!strings.Contains(got.Files["main.bot"], "language: js\n") || got.Files["presets/staging.md"] == "" ||
			strings.Contains(got.Files["manifest.yaml"], "compat") || !strings.Contains(got.Files["manifest.yaml"], "requires:") {
			t.Fatalf("%s/%s after the apply = v%d by %q:\n%v", w.TenantID, w.Slug, got.Version, got.UpdatedBy, got.Files)
		}
		tctx := store.WithTenant(ctx, w.TenantID)
		snap, err := st.GetByVersion(tctx, w.TenantID, w.ID, got.Version)
		if err != nil || botsource.Digest(snap.Files) != botsource.Digest(got.Files) {
			t.Fatalf("%s: the rewrite left no snapshot of its version (%v)", w.Slug, err)
		}
		old, err := st.GetByVersion(tctx, w.TenantID, w.ID, w.Version)
		if err != nil || botsource.Digest(old.Files) != botsource.Digest(w.Files) {
			t.Fatalf("%s: the history before the rewrite changed (%v)", w.Slug, err)
		}
	}
	for _, w := range []botsource.BotSource{clean, loose} {
		if got := rows[w.ID]; got.Version != w.Version || botsource.Digest(got.Files) != botsource.Digest(w.Files) {
			t.Fatalf("%s was written: v%d", w.Slug, got.Version)
		}
	}
	if reps, err := r.Verify(ctx, nil); err != nil || reps[0].Outcome != migrate.OutcomeVerified || reps[0].Count != 0 {
		t.Fatalf("verify after the apply: %+v %v, want verified at 0", reps, err)
	}

	applied := state(t, env)
	reps, err = r.Census(ctx, nil)
	if err != nil || reps[0].Count != 0 || reps[0].State != migrate.StateApplied {
		t.Fatalf("second census: %+v %v, want 0 to rewrite on the applied step", reps, err)
	}
	if strings.Contains(strings.Join(reps[0].Notes, "\n"), "\nrewrite ") {
		t.Fatalf("the second census still plans a rewrite:\n%s", strings.Join(reps[0].Notes, "\n"))
	}
	reps, err = r.Apply(ctx, nil, migrate.ApplyOptions{})
	if err != nil || reps[0].Outcome != migrate.OutcomeNoop {
		t.Fatalf("second apply: %+v %v, want a recorded no-op", reps, err)
	}
	if got := state(t, env); fmt.Sprint(got) != fmt.Sprint(applied) {
		t.Fatalf("the second pass wrote rows:\n got %v\nwant %v", got, applied)
	}
}

// The leads of the census's strands line and of the apply's.
const (
	censusLeadText  = "launched from the source as it stands are refused on resume once it is rewritten (the workflow source changed) unless the resume is forced"
	appliedLeadText = "read once it was rewritten: each that runs the workflow of the source before the rewrite (launched from it, or forked from a run that was) is refused on resume (the workflow source changed) unless the resume is forced, and one launched from the rewritten source resumes as it is"
)

// strandsOfEvery is what a strands line says of the runs seedRuns strands
// under team-a/every, with the lead and the advice for the two that wait on
// an answer or a resume: the census's or the apply's.
func strandsOfEvery(lead, advice string) string {
	return "6 run(s) " + lead +
		" — waiting on an answer or a resume: run-paused (paused_waiting_human), run-resumable (failed_resumable); " + advice +
		" — stopped: run-cancelled (cancelled), run-cancelled-pr (cancelled, pr_closed), run-cancelled-prose (cancelled, pr_closed), run-operator (paused_operator)"
}

// seedRuns writes run documents as the run store writes them (store.Run
// and its bson tags) into the database's runs collection: a run of
// team-a/every in each status the engine resumes (store.RunStatus.
// IsResumable), each of which a rewrite strands — a cancel with no reason,
// one whose pull request closed and one that says so by its message alone,
// as a run cancelled before the reason was typed does — and runs it does
// not: deleted, still running, finished, failed, queued, without a
// workflow hash (they resume on any source), of a same-slug bot of another
// tenant.
func seedRuns(t *testing.T, env migratetest.Env) {
	t.Helper()
	deleted := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	runs := []store.Run{
		{ID: "run-paused", Status: store.RunStatusPausedWaitingHuman},
		{ID: "run-resumable", Status: store.RunStatusFailedResumable},
		{ID: "run-operator", Status: store.RunStatusPausedOperator},
		{ID: "run-cancelled", Status: store.RunStatusCancelled},
		{ID: "run-cancelled-pr", Status: store.RunStatusCancelled, EndReason: store.RunEndReasonPRClosed, Error: store.RunEndReasonPRClosed.Message()},
		{ID: "run-cancelled-prose", Status: store.RunStatusCancelled, Error: store.RunEndReasonPRClosed.Message() + " (was running: review in progress)"},
		{ID: "run-finished", Status: store.RunStatusFinished},
		{ID: "run-failed", Status: store.RunStatusFailed},
		{ID: "run-queued", Status: store.RunStatusQueued},
		{ID: "run-deleted", Status: store.RunStatusPausedWaitingHuman, DeletedAt: &deleted},
		{ID: "run-running", Status: store.RunStatusRunning},
		{ID: "run-unhashed", Status: store.RunStatusPausedWaitingHuman},
		{ID: "run-other-tenant", Status: store.RunStatusPausedWaitingHuman},
	}
	for _, st := range store.AllRunStatuses {
		if !slices.ContainsFunc(runs, func(r store.Run) bool { return r.Status == st }) {
			t.Fatalf("seedRuns seeds no %s run", st)
		}
	}
	for _, r := range runs {
		tenant := "team-a"
		if r.ID == "run-other-tenant" {
			tenant = "team-z"
		}
		insertRun(t, env, r, tenant, "every")
		if r.ID == "run-unhashed" {
			if _, err := env.Handles.Target().Mongo.Collection("runs").UpdateOne(context.Background(), bson.M{"_id": r.ID}, bson.M{"$unset": bson.M{"workflow_hash": ""}}); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// insertRun writes r as the run store writes it (store.Run and its bson
// tags) into the database's runs collection: a run launched, under a
// workflow hash, from the stored bot tenant/slug.
func insertRun(t *testing.T, env migratetest.Env, r store.Run, tenant, slug string) {
	t.Helper()
	r.WorkflowName, r.BotID, r.BotSourceTenant, r.TenantID, r.WorkflowHash = "stored", slug, tenant, tenant, "sha256:launched"
	doc, err := bson.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.Handles.Target().Mongo.Collection("runs").InsertOne(context.Background(), bson.Raw(doc)); err != nil {
		t.Fatalf("seed run %s: %v", r.ID, err)
	}
}

// authorEdits appends line to the main.bot of the live row id, through the
// store, as its author would.
func authorEdits(t *testing.T, env migratetest.Env, id, line string) {
	t.Helper()
	live := stored(t, env)[id]
	live.Files = map[string]string{"main.bot": live.Files["main.bot"] + line, "manifest.yaml": live.Files["manifest.yaml"]}
	if _, err := botsource.NewMongoStore(env.Handles.Target().Mongo).Update(store.WithTenant(context.Background(), live.TenantID), live); err != nil {
		t.Fatalf("the author's edit of %s: %v", id, err)
	}
}

// editsFirst is the store an author edits a row of under the apply: the
// first write the step makes finds the row moved on.
type editsFirst struct {
	botsource.Store
	edit func(ctx context.Context, id string)
	done bool
}

func (e *editsFirst) Update(ctx context.Context, s botsource.BotSource) (botsource.BotSource, error) {
	if !e.done {
		e.done = true
		e.edit(ctx, s.ID)
	}
	return e.Store.Update(ctx, s)
}

// An author's edit that lands between the apply's read and its write is
// never overwritten: the store's if-match refuses the write, the apply
// fails naming it and stays resumable, and --resume reads the edited row
// and rewrites it, the author's edit kept.
func TestDSLV8StepNeverOverwritesAConcurrentEditOnMongo(t *testing.T) {
	env := newDSLV8Backend(t).New(t)
	ctx := context.Background()
	row := seedRow(t, env, "team-a", "edited", v7Files())
	const edit = "## the author's edit, made under the apply\n"
	author := func(ctx context.Context, id string) {
		live := stored(t, env)[id]
		live.Files = map[string]string{"main.bot": live.Files["main.bot"] + edit, "manifest.yaml": live.Files["manifest.yaml"]}
		if _, err := botsource.NewMongoStore(env.Handles.Target().Mongo).Update(ctx, live); err != nil {
			t.Fatalf("the author's edit: %v", err)
		}
	}
	racing := &dslv8.Step{Store: func(dst migrate.Target) botsource.Store {
		return &editsFirst{Store: botsource.NewMongoStore(dst.Mongo), edit: author}
	}}
	if _, err := dslv8Runner(t, env, racing).Census(ctx, nil); err != nil {
		t.Fatal(err)
	}
	_, err := dslv8Runner(t, env, racing).Apply(ctx, nil, migrate.ApplyOptions{})
	if !errors.Is(err, botsource.ErrVersionConflict) || !strings.Contains(err.Error(), "--resume") {
		t.Fatalf("apply over an author's edit: err = %v, want the version conflict reported", err)
	}
	got := stored(t, env)[row.ID]
	if got.Version != 2 || !strings.HasSuffix(got.Files["main.bot"], edit) || inProfile2(got) {
		t.Fatalf("after the refused write the row is v%d:\n%s\nwant the author's edit as written", got.Version, got.Files["main.bot"])
	}
	e, ok, err := env.Ledger.Entry(ctx, dslv8.StepID)
	if err != nil || !ok || e.State != migrate.StateApplying {
		t.Fatalf("ledger after the refused write: %+v %v %v, want applying", e, ok, err)
	}

	reps, err := dslv8Runner(t, env, &dslv8.Step{}).Apply(ctx, nil, migrate.ApplyOptions{Resume: true})
	if err != nil || reps[0].Outcome != migrate.OutcomeApplied || reps[0].Count != 1 {
		t.Fatalf("resume: %+v %v, want the edited row rewritten", reps, err)
	}
	got = stored(t, env)[row.ID]
	if got.Version != 3 || !inProfile2(got) || !strings.HasSuffix(got.Files["main.bot"], edit) {
		t.Fatalf("after the resume the row is v%d:\n%s\nwant the edited version rewritten", got.Version, got.Files["main.bot"])
	}
}

// An apply that rewrites some sources and then fails on another still
// says, in its report, that the runs of the ones it rewrote resume only
// forced: once a source is rewritten, no later census names its runs.
func TestDSLV8AFailedApplyNamesWhatItRewroteOnMongo(t *testing.T) {
	env := newDSLV8Backend(t).New(t)
	ctx := context.Background()
	seedRow(t, env, "team-a", "first", v7Files())
	seedRow(t, env, "team-a", "second", v7Files())
	author := func(ctx context.Context, id string) {
		live := stored(t, env)[id]
		live.Files = map[string]string{"main.bot": live.Files["main.bot"] + "## the author's edit\n", "manifest.yaml": live.Files["manifest.yaml"]}
		if _, err := botsource.NewMongoStore(env.Handles.Target().Mongo).Update(ctx, live); err != nil {
			t.Fatalf("the author's edit: %v", err)
		}
	}
	racing := &dslv8.Step{Store: func(dst migrate.Target) botsource.Store {
		return &editsFirst{Store: botsource.NewMongoStore(dst.Mongo), edit: author}
	}}
	if _, err := dslv8Runner(t, env, racing).Census(ctx, nil); err != nil {
		t.Fatal(err)
	}
	reps, err := dslv8Runner(t, env, racing).Apply(ctx, nil, migrate.ApplyOptions{})
	if !errors.Is(err, botsource.ErrVersionConflict) {
		t.Fatalf("apply over an author's edit: err = %v, want the version conflict reported", err)
	}
	rewritten := 0
	for _, r := range stored(t, env) {
		if inProfile2(r) {
			rewritten++
		}
	}
	if rewritten != 1 {
		t.Fatalf("%d row(s) rewritten by the failed apply, want the one not edited", rewritten)
	}
	if notes := strings.Join(reps[0].Notes, "\n"); reps[0].Outcome != migrate.OutcomeFailed || !strings.Contains(notes, "1 source(s) rewritten") {
		t.Fatalf("the failed apply's report = %+v, want it to name the source it rewrote", reps[0])
	}
}

// editsBeforeApply is the step an author edits a row under once the
// runner has compared the census fingerprint with the store and before
// the step reads the store itself.
type editsBeforeApply struct {
	*dslv8.Step
	edit func(ctx context.Context)
	done bool
}

func (e *editsBeforeApply) ApplyCensused(ctx context.Context, dst migrate.Target, expected int64, fingerprint string) (int64, error) {
	if !e.done {
		e.done = true
		e.edit(ctx)
	}
	return e.Step.ApplyCensused(ctx, dst, expected, fingerprint)
}

// The apply writes only what the census that authorised it read: an
// author's edit to the source it rewrites that lands after the runner's
// fingerprint check and before the step's own read is refused as a moved
// snapshot, nothing is written, and the step returns to censused with no
// apply record: a --resume still runs under the census the edit moved, and
// --census, which reads the edit, then --apply rewrite it.
func TestDSLV8ApplyWritesOnlyWhatItsCensusReadOnMongo(t *testing.T) {
	env := newDSLV8Backend(t).New(t)
	ctx := context.Background()
	row := seedRow(t, env, "team-a", "edited", v7Files())
	const edit = "## the author's edit, made after the census\n"
	step := &editsBeforeApply{Step: &dslv8.Step{}, edit: func(ctx context.Context) {
		live := stored(t, env)[row.ID]
		live.Files = map[string]string{"main.bot": live.Files["main.bot"] + edit, "manifest.yaml": live.Files["manifest.yaml"]}
		if _, err := botsource.NewMongoStore(env.Handles.Target().Mongo).Update(store.WithTenant(ctx, live.TenantID), live); err != nil {
			t.Fatalf("the author's edit: %v", err)
		}
	}}
	if _, err := dslv8Runner(t, env, step).Census(ctx, nil); err != nil {
		t.Fatal(err)
	}
	_, err := dslv8Runner(t, env, step).Apply(ctx, nil, migrate.ApplyOptions{})
	if !errors.Is(err, migrate.ErrSnapshotMoved) || !strings.Contains(err.Error(), "run --census, then --apply") {
		t.Fatalf("apply over an edit no census read: err = %v, want the moved snapshot refused, saying run --census, then --apply", err)
	}
	got := stored(t, env)[row.ID]
	if got.Version != 2 || !strings.HasSuffix(got.Files["main.bot"], edit) || inProfile2(got) {
		t.Fatalf("after the refused apply the row is v%d by %q:\n%s\nwant the author's edit as written", got.Version, got.UpdatedBy, got.Files["main.bot"])
	}
	e, ok, err := env.Ledger.Entry(ctx, dslv8.StepID)
	if err != nil || !ok || e.State != migrate.StateCensused || e.Apply != nil {
		t.Fatalf("ledger after the refused apply: %+v %v %v, want censused with no apply record", e, ok, err)
	}
	if _, err := dslv8Runner(t, env, &dslv8.Step{}).Apply(ctx, nil, migrate.ApplyOptions{Resume: true}); !errors.Is(err, migrate.ErrSnapshotMoved) {
		t.Fatalf("resume of the censused step: err = %v, want the census the edit moved refused", err)
	}

	if reps, err := dslv8Runner(t, env, &dslv8.Step{}).Census(ctx, nil); err != nil || reps[0].Count != 1 || reps[0].State != migrate.StateCensused {
		t.Fatalf("census after the refused apply: %+v %v, want the edited row to rewrite", reps, err)
	}
	reps, err := dslv8Runner(t, env, &dslv8.Step{}).Apply(ctx, nil, migrate.ApplyOptions{})
	if err != nil || reps[0].Outcome != migrate.OutcomeApplied || reps[0].Count != 1 {
		t.Fatalf("apply after the new census: %+v %v, want the edited row rewritten", reps, err)
	}
	got = stored(t, env)[row.ID]
	if got.Version != 3 || !inProfile2(got) || !strings.HasSuffix(got.Files["main.bot"], edit) {
		t.Fatalf("after the new census and apply the row is v%d:\n%s\nwant the edited version rewritten", got.Version, got.Files["main.bot"])
	}
}

// The apply names, once it has written, the runs of the sources it wrote
// that the rewrite strands — a run that parked after the census, which no
// later census names once its source is rewritten, and a fork created after
// the write, which keeps its parent's workflow hash, included — and no run
// of a source it did not write.
func TestDSLV8ApplyNamesTheRunsItStrandsOnMongo(t *testing.T) {
	env := newDSLV8Backend(t).New(t)
	ctx := context.Background()
	every := seedRow(t, env, "team-a", "every", v7Files())
	loose := seedRow(t, env, "team-b", "loose", map[string]string{"main.bot": storedV7Bot})
	r := dslv8Runner(t, env, &dslv8.Step{})
	reps, err := r.Census(ctx, nil)
	if err != nil || reps[0].Count != 1 {
		t.Fatalf("census: %+v %v, want one row to rewrite", reps, err)
	}
	if notes := strings.Join(reps[0].Notes, "\n"); strings.Contains(notes, "strands ") || !strings.Contains(notes, "held team-b/loose ("+loose.ID+" v1)") {
		t.Fatalf("the census before any run parked:\n%s\nwant no strands line and the loose row held", notes)
	}
	parked := time.Now().UTC().Truncate(time.Millisecond)
	insertRun(t, env, store.Run{ID: "run-parked-after-census", Status: store.RunStatusPausedWaitingHuman, CreatedAt: parked}, "team-a", "every")
	insertRun(t, env, store.Run{ID: "run-of-the-held-row", Status: store.RunStatusPausedWaitingHuman, CreatedAt: parked}, "team-b", "loose")
	insertRun(t, env, store.Run{ID: "run-forked-after-the-write", Status: store.RunStatusPausedWaitingHuman, CreatedAt: parked.Add(time.Hour)}, "team-a", "every")

	reps, err = r.Apply(ctx, nil, migrate.ApplyOptions{})
	if err != nil || reps[0].Outcome != migrate.OutcomeApplied || reps[0].Count != 1 {
		t.Fatalf("apply: %+v %v, want the one row rewritten", reps, err)
	}
	notes := reps[0].Notes
	want := "strands team-a/every (" + every.ID + " v1): 2 run(s) read once it was rewritten: each that runs the workflow of the source before the rewrite (launched from it, or forked from a run that was) is refused on resume (the workflow source changed) unless the resume is forced, and one launched from the rewritten source resumes as it is" +
		" — waiting on an answer or a resume: run-forked-after-the-write (paused_waiting_human), run-parked-after-census (paused_waiting_human); answer or resume them (iterion remote runs resume <run id>), adding --force where the resume is refused because the workflow source changed"
	if len(notes) != 2 || !strings.HasSuffix(notes[0], "2 such run(s) are named below") || notes[1] != want {
		t.Fatalf("the apply's notes:\n%s\nwant the count line, then:\n%s", strings.Join(notes, "\n"), want)
	}
	if joined := strings.Join(notes, "\n"); strings.Contains(joined, "run-of-the-held-row") || strings.Contains(joined, loose.ID) {
		t.Fatalf("the apply names a run of the row it held:\n%s", joined)
	}
}

// A --resume is held to the rows it rewrites: an author's edit that lands
// between the resume's census and the step's own read, to a source the
// step leaves as it is, does not refuse it, and the source it rewrites is
// written; the same edit to the source it rewrites is refused as a moved
// snapshot, the step stays applying, and the next --resume, whose census
// reads the edit, rewrites it.
func TestDSLV8ResumeIsHeldToTheRowsItRewritesOnMongo(t *testing.T) {
	for _, c := range []struct {
		name       string
		editPinned bool
	}{
		{"an edit to a source left as it is", false},
		{"an edit to the source rewritten", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			env := newDSLV8Backend(t).New(t)
			ctx := context.Background()
			pinned := seedRow(t, env, "team-a", "pinned", v7Files())
			clean := seedRow(t, env, "team-b", "clean", map[string]string{"main.bot": storedCleanBot, "manifest.yaml": "name: clean\nschema_version: 1\n"})
			// An author's edit between the first apply's read and its write
			// leaves the step applying, nothing written.
			racing := &dslv8.Step{Store: func(dst migrate.Target) botsource.Store {
				return &editsFirst{Store: botsource.NewMongoStore(dst.Mongo), edit: func(_ context.Context, id string) { authorEdits(t, env, id, "## edited under the apply\n") }}
			}}
			if _, err := dslv8Runner(t, env, racing).Census(ctx, nil); err != nil {
				t.Fatal(err)
			}
			if _, err := dslv8Runner(t, env, racing).Apply(ctx, nil, migrate.ApplyOptions{}); !errors.Is(err, botsource.ErrVersionConflict) {
				t.Fatalf("apply over an author's edit: err = %v, want the version conflict reported", err)
			}
			if e, ok, err := env.Ledger.Entry(ctx, dslv8.StepID); err != nil || !ok || e.State != migrate.StateApplying {
				t.Fatalf("ledger after the refused write: %+v %v %v, want applying", e, ok, err)
			}
			edited := clean.ID
			if c.editPinned {
				edited = pinned.ID
			}
			const resumeEdit = "## edited under the resume\n"
			step := &editsBeforeApply{Step: &dslv8.Step{}, edit: func(context.Context) { authorEdits(t, env, edited, resumeEdit) }}
			reps, err := dslv8Runner(t, env, step).Apply(ctx, nil, migrate.ApplyOptions{Resume: true})
			if !c.editPinned {
				if err != nil || reps[0].Outcome != migrate.OutcomeApplied || reps[0].Count != 1 {
					t.Fatalf("resume over an edit to a source left as it is: %+v %v, want the pinned source rewritten", reps, err)
				}
				if got := stored(t, env)[pinned.ID]; got.Version != 3 || !inProfile2(got) {
					t.Fatalf("the pinned source after the resume is v%d:\n%s\nwant rewritten", got.Version, got.Files["main.bot"])
				}
				if got := stored(t, env)[clean.ID]; got.Version != 2 || !strings.HasSuffix(got.Files["main.bot"], resumeEdit) {
					t.Fatalf("the clean source after the resume is v%d:\n%s\nwant the author's edit as written", got.Version, got.Files["main.bot"])
				}
				return
			}
			if !errors.Is(err, migrate.ErrSnapshotMoved) {
				t.Fatalf("resume over an edit to the source it rewrites: err = %v, want the moved snapshot refused", err)
			}
			if e, ok, err := env.Ledger.Entry(ctx, dslv8.StepID); err != nil || !ok || e.State != migrate.StateApplying {
				t.Fatalf("ledger after the refused resume: %+v %v %v, want applying", e, ok, err)
			}
			if got := stored(t, env)[pinned.ID]; got.Version != 3 || inProfile2(got) || !strings.HasSuffix(got.Files["main.bot"], resumeEdit) {
				t.Fatalf("the pinned source after the refused resume is v%d:\n%s\nwant the author's edits as written", got.Version, got.Files["main.bot"])
			}
			reps, err = dslv8Runner(t, env, &dslv8.Step{}).Apply(ctx, nil, migrate.ApplyOptions{Resume: true})
			if err != nil || reps[0].Outcome != migrate.OutcomeApplied || reps[0].Count != 1 {
				t.Fatalf("resume after the refused one: %+v %v, want the edited source rewritten", reps, err)
			}
			if got := stored(t, env)[pinned.ID]; got.Version != 4 || !inProfile2(got) || !strings.HasSuffix(got.Files["main.bot"], resumeEdit) {
				t.Fatalf("the pinned source after the resume is v%d:\n%s\nwant the edited version rewritten", got.Version, got.Files["main.bot"])
			}
		})
	}
}

// pausesAfter is the store whose n-th write is the apply's last before the
// kill.
type pausesAfter struct {
	botsource.Store
	n      int
	paused func()
}

func (p *pausesAfter) Update(ctx context.Context, s botsource.BotSource) (botsource.BotSource, error) {
	out, err := p.Store.Update(ctx, s)
	if err == nil {
		p.n--
		if p.n == 0 {
			p.paused()
		}
	}
	return out, err
}

var dslv8Kill = migratetest.StepKill{
	Step: func(env migratetest.Env, paused func()) migrate.Step {
		return &dslv8.Step{Store: func(dst migrate.Target) botsource.Store {
			st := botsource.NewMongoStore(dst.Mongo)
			if paused == nil {
				return st
			}
			return &pausesAfter{Store: st, n: 2, paused: paused}
		}}
	},
	Seed: func(t *testing.T, env migratetest.Env) {
		for i, tenant := range []string{"team-a", "team-b", "team-c", botsource.PlatformTenantID} {
			seedRow(t, env, tenant, fmt.Sprintf("bot-%d", i), v7Files())
		}
	},
	AtKill: func(t *testing.T, env migratetest.Env) {
		rewritten := 0
		for _, r := range stored(t, env) {
			if inProfile2(r) {
				rewritten++
			}
		}
		if rewritten != 2 {
			t.Fatalf("%d rows rewritten at the kill, want the 2 written before it", rewritten)
		}
	},
	Resumed: 2,
	Converged: func(t *testing.T, env migratetest.Env) {
		for _, r := range stored(t, env) {
			if r.Version != 2 || !inProfile2(r) {
				t.Fatalf("%s/%s is v%d after the resume, want rewritten once, in profile 2:\n%s", r.TenantID, r.Slug, r.Version, r.Files["main.bot"])
			}
		}
	},
}

// A SIGKILL in the middle of the apply leaves rows rewritten in part; the
// resume rewrites the others once, and a further apply writes nothing.
func TestDSLV8StepKillMidApplyThenResumeOnMongo(t *testing.T) {
	migratetest.KillStepMidApply(t, newDSLV8Backend(t), "TestDSLV8StepKillHelperProcess", dslv8Kill)
}

// TestDSLV8StepKillHelperProcess is the child the kill witness re-runs.
func TestDSLV8StepKillHelperProcess(t *testing.T) {
	migratetest.HelperProcessStep(t, newDSLV8Backend(t), dslv8Kill)
}
