package webhooks

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"slices"
	"sync"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/readpref"

	"github.com/iterion-cloud/iterion/pkg/internal/mongotest"
)

// onIssueLabelStoreTwins runs one label-memory contract against both twins.
// The Mongo half skips without ITERION_TEST_MONGO_URI (the CI
// mongo-conformance job supplies it).
func onIssueLabelStoreTwins(t *testing.T, run func(*testing.T, IssueLabelStore)) {
	t.Helper()
	t.Run("memory", func(t *testing.T) { run(t, NewMemoryIssueLabelStore()) })

	t.Run("mongo", func(t *testing.T) {
		uri := os.Getenv("ITERION_TEST_MONGO_URI")
		if uri == "" {
			t.Skip("ITERION_TEST_MONGO_URI not set; skipping the Mongo issue-label suite")
		}
		client, err := mongo.Connect(options.Client().ApplyURI(uri))
		if err != nil {
			t.Fatalf("mongo connect: %v", err)
		}
		nonce := make([]byte, 4)
		_, _ = rand.Read(nonce)
		db := client.Database("iterion_webhooks_labels_" + hex.EncodeToString(nonce))
		t.Cleanup(func() {
			drop, dropCancel := mongotest.TeardownCtx()
			defer dropCancel()
			_ = db.Drop(drop)
			_ = client.Disconnect(drop)
		})
		run(t, NewMongoStores(db).IssueLabels)
	})
}

func labelRecord(labels []string, stamped time.Time) IssueLabels {
	return IssueLabels{
		ID:             IssueLabelsKey("t1", "w1", "acme/widgets", "issue:42"),
		TenantID:       "t1",
		WebhookID:      "w1",
		ProjectPath:    "acme/widgets",
		SubjectID:      "issue:42",
		Labels:         NormalizeIssueLabels(labels),
		IssueUpdatedAt: stamped,
		SeenAt:         time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC),
		Seen:           IssueLabelGain{Added: []string{"implement"}, Known: true},
		Change:         IssueLabelGain{IsChange: true, Added: []string{"implement"}, Known: true, Hash: "cafef00d"},
		Second:         IssueLabelSecond{Base: []string{"bug"}, Known: true, Credited: []string{"implement"}, Opened: true},
	}
}

// A remembered set reads back as it was remembered, under its own key only;
// an issue nothing was remembered for answers ErrNotFound, so no caller
// mistakes "never seen" for "carries no label".
func TestIssueLabelStore_RemembersASetAndDistinguishesTheUnseen(t *testing.T) {
	onIssueLabelStoreTwins(t, func(t *testing.T, st IssueLabelStore) {
		ctx := context.Background()
		if _, err := st.Get(ctx, IssueLabelsKey("t1", "w1", "acme/widgets", "issue:42")); !errors.Is(err, ErrNotFound) {
			t.Fatalf("an issue nothing was remembered for: %v, want ErrNotFound", err)
		}
		stamped := time.Date(2026, 12, 18, 10, 15, 22, 0, time.UTC)
		if ok, err := rememberRead(ctx, st, labelRecord([]string{"implement", "bug"}, stamped)); err != nil || !ok {
			t.Fatalf("Remember: accepted=%v err=%v, want true and nil", ok, err)
		}
		got, err := st.Get(ctx, IssueLabelsKey("t1", "w1", "acme/widgets", "issue:42"))
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		if !slices.Equal(got.Labels, []string{"bug", "implement"}) {
			t.Fatalf("labels = %v, want the set sorted", got.Labels)
		}
		if got.TenantID != "t1" || got.WebhookID != "w1" || got.ProjectPath != "acme/widgets" || got.SubjectID != "issue:42" {
			t.Fatalf("identity = %+v", got)
		}
		// What each side gained round-trips with the set.
		if !slices.Equal(got.Seen.Added, []string{"implement"}) || !got.Seen.Known || got.Seen.IsChange {
			t.Fatalf("the last event's gain = %+v, want [implement], known, not a change", got.Seen)
		}
		if got.Change.Hash != "cafef00d" || !got.Change.IsChange || !got.Change.Known || !slices.Equal(got.Change.Added, []string{"implement"}) {
			t.Fatalf("the remembered change = %+v, want a known change of [implement] with its body hash", got.Change)
		}
		if s := got.Second; !slices.Equal(s.Base, []string{"bug"}) || !s.Known || !slices.Equal(s.Credited, []string{"implement"}) || s.Gone != nil || !s.Opened {
			t.Fatalf("the second = %+v, want started on [bug], known, [implement] credited, nothing gone, the opening's", s)
		}
		// What a caller holds is its own: changing it moves nothing remembered.
		got.Second.Base[0], got.Second.Credited[0], got.Labels[0] = "x", "x", "x"
		if again, err := st.Get(ctx, IssueLabelsKey("t1", "w1", "acme/widgets", "issue:42")); err != nil ||
			!slices.Equal(again.Second.Base, []string{"bug"}) || !slices.Equal(again.Second.Credited, []string{"implement"}) || !slices.Equal(again.Labels, []string{"bug", "implement"}) {
			t.Fatalf("after the caller changed its copy: %+v (%v), want the record as remembered", again, err)
		}
		// An update carries what the event gained: a first write inserts the
		// whole record, only a later one exercises the targeted update.
		gains := labelRecord([]string{"implement", "bug"}, stamped)
		gains.Seen = IssueLabelGain{Added: []string{"bug"}, Known: true}
		gains.Change = IssueLabelGain{IsChange: true, Added: []string{"implement", "bug"}, Known: true, Hash: "deadbeef"}
		gains.Second = IssueLabelSecond{Base: []string{"bug"}, Known: true, Credited: []string{"bug", "implement"}, Gone: []string{"docs"}}
		if ok, err := rememberRead(ctx, st, gains); err != nil || !ok {
			t.Fatalf("Remember a later event: accepted=%v err=%v, want true and nil", ok, err)
		}
		got, err = st.Get(ctx, IssueLabelsKey("t1", "w1", "acme/widgets", "issue:42"))
		if err != nil {
			t.Fatalf("Get after an update: %v", err)
		}
		if !slices.Equal(got.Labels, []string{"bug", "implement"}) || !slices.Equal(got.Seen.Added, []string{"bug"}) ||
			got.Change.Hash != "deadbeef" || !slices.Equal(got.Change.Added, []string{"implement", "bug"}) || !got.Change.Known {
			t.Fatalf("after an update: labels=%v seen=%+v change=%+v, want the later event's set and gains", got.Labels, got.Seen, got.Change)
		}
		if s := got.Second; !slices.Equal(s.Credited, []string{"bug", "implement"}) || !slices.Equal(s.Gone, []string{"docs"}) || s.Opened {
			t.Fatalf("the second after an update = %+v, want the later event's: [bug implement] credited, [docs] gone, not the opening's", s)
		}
		// The same issue under another webhook is another memory.
		if ok, err := rememberRead(ctx, st, labelRecord([]string{"implement"}, stamped)); err != nil || !ok {
			t.Fatalf("second Remember: %v %v", ok, err)
		}
		other := labelRecord([]string{"docs"}, stamped)
		other.WebhookID, other.ID = "w2", IssueLabelsKey("t1", "w2", "acme/widgets", "issue:42")
		if ok, err := rememberRead(ctx, st, other); err != nil || !ok {
			t.Fatalf("Remember under w2: %v %v", ok, err)
		}
		if got, err = st.Get(ctx, IssueLabelsKey("t1", "w1", "acme/widgets", "issue:42")); err != nil || !slices.Equal(got.Labels, []string{"implement"}) {
			t.Fatalf("w1's memory = %v (%v), want untouched by w2's", got.Labels, err)
		}
	})
}

// rememberRead writes rec as the label memory's caller does: at the
// revision it reads, and again over a record another writer moved since.
func rememberRead(ctx context.Context, st IssueLabelStore, rec IssueLabels) (bool, error) {
	for range 16 {
		cur, err := st.Get(ctx, rec.ID)
		switch {
		case errors.Is(err, ErrNotFound):
			rec.Rev = 0
		case err != nil:
			return false, err
		default:
			rec.Rev = cur.Rev
		}
		ok, err := st.Remember(ctx, rec)
		if !errors.Is(err, ErrIssueLabelsMoved) {
			return ok, err
		}
	}
	return false, ErrIssueLabelsMoved
}

// A write names the revision its event was judged against: a record
// another delivery wrote since is not overwritten, and says so — neither
// accepted nor refused as older. Its writer reads it again.
//
// Mutations: drop the revision from the memory twin's check, or from the
// Mongo filter → red on "a write judged against an older revision".
func TestIssueLabelStore_ARecordThatMovedIsNotOverwritten(t *testing.T) {
	t0 := time.Date(2026, 12, 18, 10, 15, 22, 0, time.UTC)
	onIssueLabelStoreTwins(t, func(t *testing.T, st IssueLabelStore) {
		ctx := context.Background()
		key := IssueLabelsKey("t1", "w1", "acme/widgets", "issue:42")
		if ok, err := st.Remember(ctx, labelRecord([]string{"implement"}, t0)); err != nil || !ok {
			t.Fatalf("the first write: %v %v", ok, err)
		}
		read, err := st.Get(ctx, key)
		if err != nil || read.Rev == 0 {
			t.Fatalf("the record read: %+v (%v), want a revision", read, err)
		}
		winner := labelRecord([]string{"bug"}, t0)
		winner.Rev = read.Rev
		if ok, err := st.Remember(ctx, winner); err != nil || !ok {
			t.Fatalf("a write at the revision read: %v %v", ok, err)
		}
		loser := labelRecord([]string{"docs"}, t0.Add(time.Second))
		loser.Rev = read.Rev
		if ok, err := st.Remember(ctx, loser); ok || !errors.Is(err, ErrIssueLabelsMoved) {
			t.Fatalf("a write judged against an older revision: accepted=%v err=%v, want ErrIssueLabelsMoved", ok, err)
		}
		first := labelRecord([]string{"docs"}, t0.Add(time.Second))
		if ok, err := st.Remember(ctx, first); ok || !errors.Is(err, ErrIssueLabelsMoved) {
			t.Fatalf("a first write over a record that exists: accepted=%v err=%v, want ErrIssueLabelsMoved", ok, err)
		}
		if got, err := st.Get(ctx, key); err != nil || !slices.Equal(got.Labels, []string{"bug"}) || got.Rev != read.Rev+1 {
			t.Fatalf("the record: labels %v rev %d (%v), want the winner's [bug] at revision %d", got.Labels, got.Rev, err, read.Rev+1)
		}
		older := labelRecord([]string{"docs"}, t0.Add(-time.Second))
		older.Rev = read.Rev + 1
		if ok, err := st.Remember(ctx, older); ok || err != nil {
			t.Fatalf("an older event at the current revision: accepted=%v err=%v, want false and nil", ok, err)
		}
	})
}

// The Mongo twin reads the primary whatever the client prefers: under a
// preference for a secondary, a record read behind the primary would be
// judged at a revision already gone, and the revision read after a refused
// write would take a record that moved for one holding a newer event. A
// single-node replica set has no secondary, so a read that follows the
// client's preference finds no server at all.
//
// Mutations: open the collection with the client's preference → red on
// "the first write" or "the record read" (no server).
func TestIssueLabelStore_TheMongoTwinReadsThePrimary(t *testing.T) {
	uri := os.Getenv("ITERION_TEST_MONGO_URI")
	if uri == "" {
		t.Skip("ITERION_TEST_MONGO_URI not set; skipping the Mongo issue-label suite")
	}
	client, err := mongo.Connect(options.Client().ApplyURI(uri).SetReadPreference(readpref.Secondary()).SetServerSelectionTimeout(3 * time.Second))
	if err != nil {
		t.Fatalf("mongo connect: %v", err)
	}
	nonce := make([]byte, 4)
	_, _ = rand.Read(nonce)
	db := client.Database("iterion_webhooks_labels_" + hex.EncodeToString(nonce))
	t.Cleanup(func() {
		drop, dropCancel := mongotest.TeardownCtx()
		defer dropCancel()
		_ = db.Drop(drop)
		_ = client.Disconnect(drop)
	})
	st := NewMongoStores(db).IssueLabels
	ctx := context.Background()
	t0 := time.Date(2026, 12, 18, 10, 15, 22, 0, time.UTC)
	if ok, err := st.Remember(ctx, labelRecord([]string{"implement"}, t0)); err != nil || !ok {
		t.Fatalf("the first write: %v %v", ok, err)
	}
	read, err := st.Get(ctx, IssueLabelsKey("t1", "w1", "acme/widgets", "issue:42"))
	if err != nil {
		t.Fatalf("the record read: %v", err)
	}
	stale := labelRecord([]string{"docs"}, t0.Add(time.Second))
	stale.Rev = read.Rev - 1
	if ok, err := st.Remember(ctx, stale); ok || !errors.Is(err, ErrIssueLabelsMoved) {
		t.Fatalf("a write judged against an older revision: accepted=%v err=%v, want ErrIssueLabelsMoved", ok, err)
	}
	next := labelRecord([]string{"bug"}, t0.Add(time.Second))
	next.Rev = read.Rev
	if ok, err := st.Remember(ctx, next); err != nil || !ok {
		t.Fatalf("a write at the revision read: %v %v", ok, err)
	}
}

// `labels: []` is a set — the issue carries no label — and is remembered as
// one: the next event that shows a label has one to add.
func TestIssueLabelStore_AnEmptySetIsRemembered(t *testing.T) {
	onIssueLabelStoreTwins(t, func(t *testing.T, st IssueLabelStore) {
		ctx := context.Background()
		stamped := time.Date(2026, 12, 18, 10, 15, 22, 0, time.UTC)
		if ok, err := rememberRead(ctx, st, labelRecord([]string{}, stamped)); err != nil || !ok {
			t.Fatalf("Remember an empty set: %v %v", ok, err)
		}
		got, err := st.Get(ctx, IssueLabelsKey("t1", "w1", "acme/widgets", "issue:42"))
		if err != nil || len(got.Labels) != 0 {
			t.Fatalf("an empty set read back as labels=%v (%v), want a remembered empty set", got.Labels, err)
		}
	})
}

// A newer event replaces the memory; an older one — a late or replayed
// delivery carrying the issue as it was — is refused and moves nothing.
// Equal stamps are not ordered: the second wins, as the first did.
func TestIssueLabelStore_OnlyANewerEventMovesTheMemory(t *testing.T) {
	t0 := time.Date(2026, 12, 18, 10, 15, 22, 0, time.UTC)
	t1 := t0.Add(time.Second)
	t2 := t1.Add(time.Second)
	onIssueLabelStoreTwins(t, func(t *testing.T, st IssueLabelStore) {
		ctx := context.Background()
		key := IssueLabelsKey("t1", "w1", "acme/widgets", "issue:42")
		if ok, err := rememberRead(ctx, st, labelRecord([]string{"implement"}, t0)); err != nil || !ok {
			t.Fatalf("first: %v %v", ok, err)
		}
		if ok, err := rememberRead(ctx, st, labelRecord([]string{}, t1)); err != nil || !ok {
			t.Fatalf("newer: %v %v", ok, err)
		}
		if ok, err := rememberRead(ctx, st, labelRecord([]string{"implement"}, t0)); err != nil || ok {
			t.Fatalf("older: accepted=%v err=%v, want false and nil — a replay never moves the memory backwards", ok, err)
		}
		if got, err := st.Get(ctx, key); err != nil || len(got.Labels) != 0 {
			t.Fatalf("after the older event: labels=%v (%v), want the newer empty set", got.Labels, err)
		}
		if ok, err := rememberRead(ctx, st, labelRecord([]string{"docs"}, t1)); err != nil || !ok {
			t.Fatalf("equal stamp: accepted=%v err=%v, want true — equal stamps keep the arrival order", ok, err)
		}
		if ok, err := rememberRead(ctx, st, labelRecord([]string{"bug"}, t2)); err != nil || !ok {
			t.Fatalf("newer again: %v %v", ok, err)
		}
		if got, err := st.Get(ctx, key); err != nil || !slices.Equal(got.Labels, []string{"bug"}) {
			t.Fatalf("labels = %v (%v), want [bug]", got.Labels, err)
		}
	})
}

// A stamp orders only against another stamp: an event without one is
// remembered whatever is held, and a memory without one is replaced by
// any event — never read as "newer" or "older".
func TestIssueLabelStore_AnEventWithoutAStampOrdersAgainstNothing(t *testing.T) {
	stamped := time.Date(2026, 12, 18, 10, 15, 22, 0, time.UTC)
	onIssueLabelStoreTwins(t, func(t *testing.T, st IssueLabelStore) {
		ctx := context.Background()
		key := IssueLabelsKey("t1", "w1", "acme/widgets", "issue:42")
		if ok, err := rememberRead(ctx, st, labelRecord([]string{"implement"}, stamped)); err != nil || !ok {
			t.Fatalf("stamped: %v %v", ok, err)
		}
		if ok, err := rememberRead(ctx, st, labelRecord([]string{"docs"}, time.Time{})); err != nil || !ok {
			t.Fatalf("unstamped over stamped: accepted=%v err=%v, want true", ok, err)
		}
		if ok, err := rememberRead(ctx, st, labelRecord([]string{"bug"}, stamped)); err != nil || !ok {
			t.Fatalf("stamped over unstamped: accepted=%v err=%v, want true", ok, err)
		}
		if got, err := st.Get(ctx, key); err != nil || !slices.Equal(got.Labels, []string{"bug"}) {
			t.Fatalf("labels = %v (%v), want [bug]", got.Labels, err)
		}
	})
}

// Two replicas remember two events of one issue at once, in either order
// of arrival: the memory ends on the newer event's set, whichever replica
// wrote last. (Whether the older event's own write was accepted depends on
// the interleaving — inserted then replaced, or refused — and is not the
// contract; the final set is.)
func TestIssueLabelStore_TwoReplicasEndOnTheNewerEvent(t *testing.T) {
	t0 := time.Date(2026, 12, 18, 10, 15, 22, 0, time.UTC)
	t1 := t0.Add(time.Second)
	onIssueLabelStoreTwins(t, func(t *testing.T, st IssueLabelStore) {
		newer := labelRecord([]string{}, t1)
		older := labelRecord([]string{"implement"}, t0)
		for name, order := range map[string][2]IssueLabels{"newer first": {newer, older}, "older first": {older, newer}} {
			t.Run(name, func(t *testing.T) {
				ctx := context.Background()
				key := IssueLabelsKey("t1", "w1", "acme/widgets", "issue:"+name)
				start := make(chan struct{})
				var wg sync.WaitGroup
				for _, rec := range order {
					rec.ID, rec.SubjectID = key, "issue:"+name
					wg.Add(1)
					go func(rec IssueLabels) {
						defer wg.Done()
						<-start
						if _, err := rememberRead(ctx, st, rec); err != nil {
							t.Errorf("Remember: %v", err)
						}
					}(rec)
				}
				close(start)
				wg.Wait()
				got, err := st.Get(ctx, key)
				if err != nil || len(got.Labels) != 0 {
					t.Fatalf("labels = %v (%v), want the newer event's empty set", got.Labels, err)
				}
			})
		}
	})
}

func TestIssueLabelsKeyPartsCannotBeForgedByASeparator(t *testing.T) {
	a := IssueLabelsKey("t1", "w1", "acme/widgets", "issue:42")
	for _, other := range [][4]string{
		{"t1", "w1", "acme", "widgets|3:iss"}, // a project path split across two parts
		{"t1|2:w1", "", "acme/widgets", "issue:42"},
		{"t1", "w1|12:acme/widget", "s", "issue:42"},
	} {
		if got := IssueLabelsKey(other[0], other[1], other[2], other[3]); got == a {
			t.Errorf("key of %v forges the key of t1/w1/acme/widgets/issue:42", other)
		}
	}
	if IssueLabelsKey("t1", "w1", "acme/widgets", "issue:42") != a {
		t.Fatal("the key of one issue is not stable")
	}
}

func TestAddedIssueLabels(t *testing.T) {
	for _, tc := range []struct {
		name            string
		current, before []string
		want            []string
	}{
		{"a first label", []string{"implement"}, []string{}, []string{"implement"}},
		{"an unrelated label joins a trigger that stayed", []string{"implement", "docs"}, []string{"implement"}, []string{"docs"}},
		{"a removed label adds nothing", []string{}, []string{"implement"}, nil},
		{"two at once keep the issue's order", []string{"docs", "implement", "bug"}, []string{"bug"}, []string{"docs", "implement"}},
		{"names compare exactly", []string{"Implement"}, []string{"implement"}, []string{"Implement"}},
	} {
		if got := AddedIssueLabels(tc.current, tc.before); !slices.Equal(got, tc.want) {
			t.Errorf("%s: added = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestNormalizeIssueLabels(t *testing.T) {
	if got := NormalizeIssueLabels([]string{" bug ", "implement", "", "bug"}); !slices.Equal(got, []string{"bug", "implement"}) {
		t.Fatalf("normalized = %v, want [bug implement]", got)
	}
	if NormalizeIssueLabels(nil) != nil {
		t.Fatal("an absent set stays nil")
	}
	if got := NormalizeIssueLabels([]string{}); got == nil || len(got) != 0 {
		t.Fatalf("an empty set stays an empty set, got %v", got)
	}
}

func TestIssueLabelsStale(t *testing.T) {
	t0 := time.Date(2026, 12, 18, 10, 15, 22, 0, time.UTC)
	t1 := t0.Add(time.Second)
	// The same instant, stamped in two zones, is the same instant.
	paris := time.Date(2026, 12, 18, 11, 15, 22, 0, time.FixedZone("CET", 3600))
	for _, tc := range []struct {
		name             string
		incoming, stored time.Time
		want             bool
	}{
		{"older", t0, t1, true},
		{"newer", t1, t0, false},
		{"equal", t0, t0, false},
		{"same instant, another zone", paris, t0, false},
		{"incoming without a stamp", time.Time{}, t1, false},
		{"stored without a stamp", t0, time.Time{}, false},
	} {
		if got := IssueLabelsStale(tc.incoming, tc.stored); got != tc.want {
			t.Errorf("%s: stale = %v, want %v", tc.name, got, tc.want)
		}
	}
}
