package mfa

import (
	"context"
	"crypto/rand"
	"errors"
	"os"
	"reflect"
	"slices"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
	"github.com/iterion-cloud/iterion/pkg/internal/mongotest"
)

func TestMemoryPolicyStore(t *testing.T) {
	tx := credentialtx.NewMemory()
	shared := NewMemoryStore(tx)
	runPolicyStore(t, shared, shared, tx)
}

func TestMongoPolicyStore(t *testing.T) {
	uri := os.Getenv("ITERION_TEST_MONGO_URI")
	if uri == "" {
		t.Skip("requires disposable Mongo replica set")
	}
	ctx, cancel := mongotest.Ctx(t)
	defer cancel()
	client, err := mongo.Connect(options.Client().ApplyURI(uri))
	if err != nil {
		t.Fatal("could not connect to test database")
	}
	db := client.Database("iterion_policy_" + rand.Text())
	t.Cleanup(func() {
		teardown, done := mongotest.TeardownCtx()
		defer done()
		if err := db.Drop(teardown); err != nil {
			t.Error("could not drop policy fixture")
		}
		if err := client.Disconnect(teardown); err != nil {
			t.Error("could not close test client")
		}
	})
	a, b := NewMongoStore(db), NewMongoStore(db)
	for _, store := range []*MongoStore{a, b} {
		if err := store.EnsureSchema(ctx); err != nil {
			t.Fatal("policy schema setup failed")
		}
	}
	runPolicyStore(t, a, b, credentialtx.NewMongo(db))
	for key, want := range map[string]int64{"team:gone": 0, "org:gone": 0, "team:other": 1, "revisions": 1, "policy-edit": 1} {
		if n, err := b.policyFences.CountDocuments(ctx, bson.M{"_id": key}); err != nil || n != want {
			t.Fatalf("wrong fence count for %s", key)
		}
	}
}

// Two views of one deployment share CAS revisions and the sequence. Use
// the same store-clock instant throughout, including the resumed read.
// Ordering by date alone would lose revisions made in one millisecond.
func runPolicyStore(t *testing.T, a, b PolicyStore, tx credentialtx.Runner) {
	t.Helper()
	ctx := t.Context()
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	platform, org, team, other := PlatformScope(), ScopeForOrg("gone"), ScopeForTeam("gone", "gone"), ScopeForTeam("", "other")
	makeRev := func(s Scope, n int64) Revision {
		required := true
		return Revision{Key: s.PolicyKey(), Scope: s, Revision: n, At: at, Actor: "actor", Act: "act", Fields: []string{"roles"}, Policy: PolicySpec{
			Roles:     map[string]RoleRule{"team:admin": {Required: &required, Minimum: AAL2}},
			Primaries: []Kind{}, Methods: []Kind{KindTOTP}, Categories: map[Category]CategoryRule{Members: {MaxAgeSeconds: ptr(int64(30))}},
		}}
	}
	read := func(keys []string, since int64) Snapshot {
		t.Helper()
		snap, err := b.PolicySnapshot(ctx, keys, since)
		if err != nil {
			t.Fatal("policy snapshot failed")
		}
		return snap
	}
	commit := func(store PolicyStore, r Revision) error {
		return tx.Run(ctx, func(c context.Context) error {
			if err := store.FencePolicy(c, []string{r.Key, "policy-edit", r.Key}); err != nil {
				return err
			}
			return store.CommitPolicy(c, r)
		})
	}
	timeline := func(store PolicyStore, id string) Timeline {
		t.Helper()
		row, err := store.ReadTimeline(ctx, id)
		if err != nil {
			t.Fatal("timeline read failed")
		}
		return row
	}
	save := func(store PolicyStore, row Timeline) error {
		return tx.Run(ctx, func(c context.Context) error { return store.SaveTimeline(c, row) })
	}
	first := makeRev(platform, 1)
	for _, err := range []error{
		a.CommitPolicy(ctx, first), a.FencePolicy(ctx, []string{first.Key}), a.SaveTimeline(ctx, Timeline{UserID: "fixture"}), a.EraseTimeline(ctx, "fixture"),
	} {
		if !errors.Is(err, ErrTransactionRequired) {
			t.Fatal("published outside a credential transaction")
		}
	}
	abort := errors.New("abort after preparing both writes")
	if err := tx.Run(ctx, func(c context.Context) error {
		if err := a.CommitPolicy(c, first); err != nil {
			return err
		}
		if err := b.SaveTimeline(c, Timeline{UserID: "aborted", Through: 1}); err != nil {
			return err
		}
		return abort
	}); !errors.Is(err, abort) {
		t.Fatal("could not exercise the rollback")
	}
	if len(read(nil, 0).Changes) != 0 || timeline(b, "aborted").Version != 0 {
		t.Fatal("partial transaction escaped")
	}
	if err := commit(a, first); err != nil {
		t.Fatal("first revision failed")
	}
	if err := commit(b, first); !errors.Is(err, credentialtx.ErrConflict) {
		t.Fatal("second first writer accepted")
	}
	if err := commit(b, makeRev(platform, 3)); !errors.Is(err, credentialtx.ErrConflict) {
		t.Fatal("skipped revision")
	}
	for _, scope := range []Scope{org, team, other} {
		if err := commit(b, makeRev(scope, 1)); err != nil {
			t.Fatal("tenant revision failed")
		}
	}
	if err := commit(a, makeRev(platform, 2)); err != nil {
		t.Fatal("second revision failed")
	}
	all := read(nil, 0)
	if len(all.Current) != 4 || len(all.Changes) != 5 || all.Current["platform"].Revision != 2 {
		t.Fatal("wrong per-scope history")
	}
	for i, row := range all.Changes {
		if row.Sequence != int64(i+1) || !row.At.Equal(at) || row.Policy.Primaries == nil || row.Policy.Classes != nil {
			t.Fatal("order, time or list presence lost")
		}
	}
	selected := read([]string{org.PolicyKey(), platform.PolicyKey()}, 1)
	if len(selected.Current) != 2 || len(selected.Changes) != 2 || selected.Changes[0].Sequence != 2 || selected.Changes[1].Sequence != 5 {
		t.Fatal("resumed same-date filtered history missed changes")
	}
	if got := read(nil, -1); len(got.Current) != 4 || len(got.Changes) != 0 {
		t.Fatal("requested current policies only")
	}
	if got := read([]string{}, 0); len(got.Current) != 0 || len(got.Changes) != 0 {
		t.Fatal("empty key selection included policies")
	}
	// Check deep copies of both the writer's buffers and an earlier read.
	first.Policy.Methods[0] = KindRecovery
	*all.Changes[0].Policy.Categories[Members].MaxAgeSeconds = 0
	*all.Current["platform"].Policy.Roles["team:admin"].Required = false
	snapshot := read(nil, 0)
	if snapshot.Changes[0].Policy.Methods[0] != KindTOTP || *snapshot.Changes[0].Policy.Categories[Members].MaxAgeSeconds != 30 || !*snapshot.Current["platform"].Policy.Roles["team:admin"].Required {
		t.Fatal("snapshot or write aliased live policy state")
	}
	pending := func(key string, lease time.Time) Notice {
		return Notice{Warning: Warning{Scope: key, Deadline: at.Add(time.Hour), Minimum: AAL2}, LeaseUntil: lease}
	}
	later := at.Add(time.Minute)
	main := Timeline{UserID: "z", Through: 5, Levels: []Deadline{{Key: team.PolicyKey(), Due: later}, {Key: "platform", Due: later}},
		Exemption: ExemptionView{Revision: 1, ExpiresAt: later, Reason: "fixture"}, ExemptedBy: "actor", ExemptionAct: "operation",
		Awards:   []Award{{Setter: org.PolicyKey(), At: other.PolicyKey()}, {Setter: "platform", At: team.PolicyKey()}, {Setter: "platform", At: other.PolicyKey(), Met: []Level{AAL2}}},
		Warnings: []Notice{pending(team.PolicyKey(), at), pending(other.PolicyKey(), later)}, NextNotice: at,
		Ended: []Award{{Setter: org.PolicyKey(), At: other.PolicyKey(), Until: at}, {Setter: "platform", At: team.PolicyKey(), Until: at},
			{Setter: "platform", At: other.PolicyKey(), Until: at, Met: []Level{AAL1, AAL2}}},
	}
	if err := save(a, main); err != nil {
		t.Fatal("timeline insert")
	}
	if err := save(b, main); !errors.Is(err, credentialtx.ErrConflict) {
		t.Fatal("duplicate initial timeline accepted")
	}
	main.Levels[0].Key = "replaced"
	before := timeline(b, "z")
	if before.Version != 1 || before.Levels[0].Key != team.PolicyKey() || before.Exemption.Reason != "fixture" || len(before.Ended) != 3 || !before.Ended[0].Until.Equal(at) ||
		!slices.Equal(before.Ended[2].Met, []Level{AAL1, AAL2}) || !slices.Equal(before.Awards[2].Met, []Level{AAL2}) || before.Ended[0].Met != nil {
		t.Fatal("timeline round trip")
	}
	// A read must not alias the passed holds, nor the minima a hold met, in
	// storage.
	aliased := timeline(b, "z")
	aliased.Ended[0].At = "aliased"
	aliased.Ended[2].Met[0] = "aliased"
	aliased.Awards[2].Met[0] = "aliased"
	if again := timeline(b, "z"); again.Ended[0].At == "aliased" || again.Ended[2].Met[0] == "aliased" || again.Awards[2].Met[0] == "aliased" {
		t.Fatal("a timeline read aliased the stored passed holds")
	}
	// Rows whose only reference to a purged scope is a passed hold's setter
	// (es) or landing (ea).
	onlyEnded := map[string][]Award{
		"es": {{Setter: org.PolicyKey(), At: other.PolicyKey(), Until: at}, {Setter: "platform", At: other.PolicyKey(), Until: at}},
		"ea": {{Setter: "platform", At: team.PolicyKey(), Until: at}, {Setter: "platform", At: other.PolicyKey(), Until: at}},
	}
	for id, ended := range onlyEnded {
		if err := save(a, Timeline{UserID: id, Awards: []Award{{Setter: "platform", At: other.PolicyKey()}}, Ended: ended}); err != nil {
			t.Fatal("passed-hold row insert")
		}
	}
	if err := save(b, before); err != nil {
		t.Fatal("second timeline writer")
	}
	if err := save(a, before); !errors.Is(err, credentialtx.ErrConflict) {
		t.Fatal("stale timeline writer")
	}
	before = timeline(a, "z")
	for _, row := range []Timeline{
		{UserID: "a", Warnings: []Notice{pending(org.PolicyKey(), later)}, NextNotice: later},
		{UserID: "b", Warnings: []Notice{pending(other.PolicyKey(), later)}, NextNotice: later},
	} {
		if err := save(a, row); err != nil {
			t.Fatal("pending notice insert")
		}
	}
	due := func(now time.Time, limit int, want ...string) {
		t.Helper()
		got, err := b.DueWarnings(ctx, now, limit)
		if err != nil || !slices.Equal(got, want) {
			t.Fatalf("wrong notice order or limit (returned %d expected %d)", len(got), len(want))
		}
	}
	due(at, 0, "z")
	due(later, 2, "z", "a")
	due(later, 0, "z", "a", "b")
	keys := []string{team.PolicyKey(), org.PolicyKey()}
	if err := tx.Run(ctx, func(c context.Context) error {
		if err := a.PurgePolicies(c, keys); err != nil {
			return err
		}
		return abort
	}); !errors.Is(err, abort) {
		t.Fatal("purge rollback failed")
	}
	if len(read(nil, 0).Changes) != 5 || !reflect.DeepEqual(before, timeline(b, "z")) {
		t.Fatal("rolled-back purge removed state")
	}
	for range 2 {
		if err := b.PurgePolicies(ctx, keys); err != nil {
			t.Fatal("purge failed")
		}
	}
	after := timeline(a, "z")
	if after.Version != before.Version+1 || len(after.Levels) != 1 || after.Levels[0].Key != "platform" || len(after.Awards) != 1 ||
		after.Awards[0].At != other.PolicyKey() || after.Awards[0].Setter != "platform" || after.Exemption.Reason != "fixture" ||
		len(after.Warnings) != 1 || !after.NextNotice.Equal(later) ||
		len(after.Ended) != 1 || after.Ended[0].At != other.PolicyKey() || after.Ended[0].Setter != "platform" ||
		!slices.Equal(after.Ended[0].Met, []Level{AAL1, AAL2}) {
		t.Fatal("purge affected unrelated state or left deleted scope")
	}
	for id := range onlyEnded {
		row := timeline(a, id)
		if row.Version != 2 || len(row.Ended) != 1 || row.Ended[0].Setter != "platform" || row.Ended[0].At != other.PolicyKey() || len(row.Awards) != 1 {
			t.Fatalf("purge left a deleted scope in the passed holds of %s (version %d, %d passed holds)", id, row.Version, len(row.Ended))
		}
	}
	if err := save(a, before); !errors.Is(err, credentialtx.ErrConflict) {
		t.Fatal("stale save restored purged scope")
	}
	if !timeline(a, "a").NextNotice.IsZero() || timeline(a, "b").Version != 1 {
		t.Fatal("stale notice or unrelated version advanced")
	}
	due(at, 0)
	due(later, 0, "b", "z")
	if err := commit(a, makeRev(other, 2)); err != nil {
		t.Fatal("unrelated continuation after purge")
	}
	got := read(nil, 0)
	if len(got.Current) != 2 || len(got.Changes) != 4 || got.Changes[3].Sequence != 6 {
		t.Fatal("purge damaged the sequence")
	}
	for _, r := range got.Changes {
		if slices.Contains(keys, r.Key) {
			t.Fatal("purged revision retained")
		}
	}
	for range 2 {
		if err := tx.Run(ctx, func(c context.Context) error { return b.EraseTimeline(c, "z") }); err != nil {
			t.Fatal("erasure failed")
		}
	}
	if !reflect.DeepEqual(timeline(a, "z"), Timeline{UserID: "z"}) || len(read(nil, 0).Changes) != 4 {
		t.Fatal("erasure retained private state or lost policy history")
	}
	if err := save(a, after); !errors.Is(err, credentialtx.ErrConflict) {
		t.Fatal("stale write restored erased timeline")
	}
	due(later, 0, "b")
}
