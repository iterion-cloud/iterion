package usage

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	mrand "math/rand/v2"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	_ "time/tzdata"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/iterion-cloud/iterion/pkg/internal/mongotest"
	"github.com/iterion-cloud/iterion/pkg/llmgateway/ledger"
)

const kept = 90 * 24 * time.Hour

var paris = func() *time.Location {
	loc, err := time.LoadLocation("Europe/Paris")
	if err != nil {
		panic(err)
	}
	return loc
}()

// rig is a store with the ledger that it counts.
type rig struct {
	Store
	records ledger.Store
}

// eachStore runs test on the store of a deployment and on the one that says what
// it must do.
func eachStore(t *testing.T, test func(t *testing.T, r rig)) {
	t.Run("memory", func(t *testing.T) {
		records := ledger.NewMemory()
		test(t, rig{NewMemory(records, kept, paris), records})
	})
	t.Run("mongo", func(t *testing.T) { test(t, mongoRig(t)) })
}

func mongoRig(t *testing.T) rig {
	t.Helper()
	uri := os.Getenv("ITERION_TEST_MONGO_URI")
	if uri == "" {
		t.Skip("ITERION_TEST_MONGO_URI not set; skipping the Mongo usage suite")
	}
	client, err := mongo.Connect(options.Client().ApplyURI(uri))
	if err != nil {
		t.Fatal(err)
	}
	var nonce [4]byte
	_, _ = rand.Read(nonce[:])
	db := client.Database("iterion_llmgateway_usage_" + hex.EncodeToString(nonce[:]))
	t.Cleanup(func() {
		ctx, cancel := mongotest.TeardownCtx()
		defer cancel()
		_ = db.Drop(ctx)
		_ = client.Disconnect(ctx)
	})
	records, err := ledger.NewMongo(t.Context(), db, ledger.MongoOptions{AckWithin: 30 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	m, err := NewMongo(t.Context(), db, MongoOptions{Kept: kept, Zone: paris, ReadWithin: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	return rig{m, records}
}

var attempts int

// closed is the record of a call that ended, admitted at at.
func closed(at time.Time, o ledger.Outcome, holders ...ledger.HolderID) ledger.Attempt {
	attempts++
	at = at.UTC().Truncate(time.Millisecond)
	return ledger.Attempt{
		ID: fmt.Sprintf("a%d", attempts), State: ledger.Closed, At: at, Due: at.Add(kept),
		Holders: append([]ledger.HolderID{ledger.Global}, holders...), Windows: ledger.WindowsAt(at, paris),
		Model: "deepseek", Held: 1000, Terms: ledger.Terms{Provider: "scaleway"},
		Amount: o.Amount, Estimated: o.Estimated, Usage: o.Usage, Status: o.Status,
	}
}

func (r rig) put(t *testing.T, all ...ledger.Attempt) {
	t.Helper()
	for _, a := range all {
		if err := r.records.Insert(t.Context(), a); err != nil {
			t.Fatal(err)
		}
	}
}

func (r rig) count(t *testing.T, now time.Time) {
	t.Helper()
	if err := r.Count(t.Context(), now); err != nil {
		t.Fatal(err)
	}
}

func (r rig) report(t *testing.T, q Query) Report {
	t.Helper()
	got, err := r.Report(t.Context(), q)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func date(s string) time.Time {
	at, err := time.ParseInLocation("2006-01-02 15:04", s, paris)
	if err != nil {
		panic(err)
	}
	return at
}

func used(amount ledger.Micros, input, cached, output int) ledger.Outcome {
	return ledger.Outcome{Amount: amount, Usage: &ledger.Usage{Input: input, Cached: cached, Output: output}, Status: 200}
}

func adaKey(k string) []ledger.HolderID {
	return []ledger.HolderID{ledger.Org("o1"), ledger.Team("t1"), ledger.Member("t1", "ada"), ledger.Key(k)}
}

func TestAReportAddsUpTheCallsThatReachedAProvider(t *testing.T) {
	eachStore(t, func(t *testing.T, r rig) {
		now := date("2026-12-31 18:00")
		bot := []ledger.HolderID{ledger.Org("o1"), ledger.Team("t1"), ledger.Key("bot")}
		late := closed(now, ledger.Outcome{Amount: 1000, Estimated: true}, bot...)
		reported := ledger.Micros(40)
		late.Reported = &reported
		running := closed(now, ledger.Outcome{}, bot...)
		running.State, running.Due = ledger.Sent, now.Add(time.Minute)
		other := closed(now, used(7, 1, 0, 1), ledger.Org("o2"), ledger.Team("t2"), ledger.Member("t2", "ada"), ledger.Key("k9"))
		other.Model, other.Terms.Provider = "qwen", "other"
		r.put(t,
			closed(now, used(100, 1000, 600, 50), adaKey("k1")...),
			closed(now, used(0, 10, 0, 0), adaKey("k1")...), // a free model
			closed(now.AddDate(0, 0, -1), used(30, 200, 0, 5), adaKey("k2")...),
			closed(now, ledger.Outcome{Status: 503}, adaKey("k1")...),                                // failed, free
			closed(now, ledger.Outcome{Amount: 1000, Estimated: true, Status: 200}, adaKey("k1")...), // cut in the middle
			late, running, other,
			closed(now, ledger.Outcome{}, adaKey("k1")...), // refused, or never left
		)
		r.count(t, now)
		q := Query{From: "2026-12-01", To: "2026-12-31", Most: 10}

		q.By = []Dimension{ByKey}
		got := r.report(t, q)
		if !got.Counted.Equal(now) {
			t.Errorf("counted %s, want %s", got.Counted, now)
		}
		got.Counted = time.Time{}
		t1 := Cell{Org: "o1", Team: "t1"}
		k1, k2, b, k9 := t1, t1, t1, Cell{Org: "o2", Team: "t2", Member: "ada", Key: "k9"}
		k1.Member, k1.Key, k2.Member, k2.Key, b.Key = "ada", "k1", "ada", "k2", "bot"
		want := Report{
			By: []Dimension{ByOrg, ByTeam, ByMember, ByKey},
			Lines: []Line{
				{k1, Sums{Calls: 4, Failed: 1, Input: 1010, Cached: 600, Output: 50, Amount: 1100, Estimated: 1, EstimatedAmount: 1000}},
				{b, Sums{Calls: 1, Amount: 1000, Estimated: 1, EstimatedAmount: 1000, Corrected: -960}},
				{k2, Sums{Calls: 1, Input: 200, Output: 5, Amount: 30}},
				{k9, Sums{Calls: 1, Input: 1, Output: 1, Amount: 7}},
			},
			Total: Sums{Calls: 7, Failed: 1, Input: 1211, Cached: 600, Output: 56, Amount: 2137, Estimated: 2, EstimatedAmount: 2000, Corrected: -960},
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("by key:\n got %+v\nwant %+v", got, want)
		}

		for name, c := range map[string]struct {
			q     Query
			lines []Cell
			spent ledger.Micros
			more  int
		}{
			"a day":               {Query{From: "2026-12-30", To: "2026-12-30", By: []Dimension{ByDay}, Most: 10}, []Cell{{Day: "2026-12-30"}}, 30, 0},
			"no day":              {Query{From: "2026-12-01", To: "2026-12-29", By: []Dimension{ByDay}, Most: 10}, nil, 0, 0},
			"by day":              {Query{From: "2026-12-30", To: "2026-12-31", By: []Dimension{ByDay}, Most: 10}, []Cell{{Day: "2026-12-31"}, {Day: "2026-12-30"}}, 2137, 0},
			"the dearest":         {Query{From: "2026-12-30", To: "2026-12-31", By: []Dimension{ByDay}, Most: 1}, []Cell{{Day: "2026-12-31"}}, 2137, 1},
			"an organization":     {Query{From: "2026-12-30", To: "2026-12-31", Org: "o2", By: []Dimension{ByModel}, Most: 10}, []Cell{{Model: "qwen"}}, 7, 0},
			"a team":              {Query{From: "2026-12-30", To: "2026-12-31", Team: "t1", By: []Dimension{ByMember}, Most: 10}, []Cell{{Org: "o1", Team: "t1", Member: "ada"}, {Org: "o1", Team: "t1"}}, 2130, 0},
			"a member":            {Query{From: "2026-12-30", To: "2026-12-31", Team: "t1", Member: "ada", By: []Dimension{ByProvider}, Most: 10}, []Cell{{Provider: "scaleway"}}, 1130, 0},
			"the same name twice": {Query{From: "2026-12-30", To: "2026-12-31", By: []Dimension{ByMember, ByModel}, Most: 1}, []Cell{{Org: "o1", Team: "t1", Member: "ada", Model: "deepseek"}}, 2137, 2},
		} {
			got := r.report(t, c.q)
			var lines []Cell
			for _, l := range got.Lines {
				lines = append(lines, l.Cell)
			}
			if !slices.Equal(lines, c.lines) || got.Total.Amount != c.spent || got.More != c.more {
				t.Errorf("%s: %+v, %d and %d more; want %+v, %d and %d more", name, lines, got.Total.Amount, got.More, c.lines, c.spent, c.more)
			}
		}
	})
}

// The database and this package say the same rule in two languages.
func TestTheDatabaseCountsWhatThePackageCounts(t *testing.T) {
	m := mongoRig(t)
	records := ledger.NewMemory()
	ref := rig{NewMemory(records, kept, paris), records}
	now := date("2026-10-26 02:30") // the clocks went back the day before
	pick := func(of ...string) string { return of[mrand.IntN(len(of))] }
	for range 1500 {
		o := ledger.Outcome{Amount: ledger.Micros(mrand.IntN(5)), Status: []int{0, 200, 429, 503}[mrand.IntN(4)], Estimated: mrand.IntN(3) == 0}
		if mrand.IntN(2) == 0 {
			o.Usage = &ledger.Usage{Input: mrand.IntN(9), Cached: mrand.IntN(3), Output: mrand.IntN(9)}
		}
		var holders []ledger.HolderID
		team := pick("t1", "t2", "é/2")
		for _, h := range []ledger.HolderID{ledger.Org(pick("o1", "o2")), ledger.Team(team), ledger.Member(team, pick("ada", "b/ob", "")), ledger.Key(pick("k1", "k2", "k:3"))} {
			if mrand.IntN(5) > 0 {
				holders = append(holders, h)
			}
		}
		if mrand.IntN(10) == 0 { // no call has two of a kind, and the two must agree all the same
			holders = append(holders, ledger.Org(pick("", "o3")), ledger.Key("k4"))
		}
		a := closed(now.Add(-time.Duration(mrand.Int64N(int64(8*24*time.Hour)))), o, holders...)
		a.Model, a.Terms.Provider = pick("m1", "m2", ""), pick("p1", "p2", "")
		if mrand.IntN(4) == 0 {
			v := ledger.Micros(mrand.IntN(9))
			a.Reported = &v
		}
		if mrand.IntN(20) == 0 {
			a.State = ledger.Sent
		}
		m.put(t, a)
		ref.put(t, a)
	}
	m.count(t, now)
	ref.count(t, now)
	for range 200 {
		q := Query{From: pick("2026-10-18", "2026-10-22"), To: pick("2026-10-25", "2026-10-26"), Most: 1 + mrand.IntN(2000)}
		if mrand.IntN(3) == 0 {
			q.Org = pick("o1", "o2")
		}
		if mrand.IntN(3) == 0 {
			q.Team = pick("t1", "é/2")
			if mrand.IntN(2) == 0 {
				q.Member = pick("ada", "2/ada")
			}
		}
		for _, d := range Dimensions {
			if mrand.IntN(3) == 0 {
				q.By = append(q.By, d)
			}
		}
		got, want := m.report(t, q), ref.report(t, q)
		got.Counted, want.Counted = time.Time{}, time.Time{}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%+v:\n the database says %+v\n the package %+v", q, got, want)
		}
	}
}

func TestTheUsageIsWhatTheBudgetsCounted(t *testing.T) {
	eachStore(t, func(t *testing.T, r rig) {
		l, err := ledger.New(r.records, ledger.Options{Location: paris, RecordsKept: kept})
		if err != nil {
			t.Fatal(err)
		}
		holders := append([]ledger.HolderID{ledger.Global}, adaKey("k1")...)
		for _, h := range holders {
			if err := r.records.Configure(t.Context(), h, 0, ledger.Settings{Limits: map[ledger.Period]ledger.Micros{ledger.Total: 10_000}}); err != nil {
				t.Fatal(err)
			}
		}
		call := func(o ledger.Outcome) ledger.Attempt {
			a, err := l.Admit(t.Context(), ledger.Call{Holders: holders, Model: "deepseek", Held: 1000, Terms: ledger.Terms{Provider: "scaleway"}})
			if err != nil {
				t.Fatal(err)
			}
			if o != (ledger.Outcome{}) {
				if err := l.Settle(t.Context(), a, o); err != nil {
					t.Fatal(err)
				}
			}
			return a
		}
		call(used(123, 10, 2, 3))
		a := call(ledger.Outcome{Amount: 1000, Estimated: true})
		call(ledger.Outcome{Status: 500})
		call(ledger.Outcome{Amount: 7}) // a cost, and nothing else
		call(ledger.Outcome{})          // still running
		if err := l.Settle(t.Context(), a, used(77, 5, 0, 5)); !errors.Is(err, ledger.ErrClosed) {
			t.Fatalf("a second settlement: %v, want ErrClosed", err)
		}
		now, err := l.Now()
		if err != nil {
			t.Fatal(err)
		}
		r.count(t, now)
		got := r.report(t, Query{From: DayOf(now.Add(-24*time.Hour), paris), To: DayOf(now, paris), Most: 1}).Total
		h, err := r.records.Holders(t.Context(), []ledger.HolderID{ledger.Key("k1")})
		if err != nil {
			t.Fatal(err)
		}
		if spent := h[ledger.Key("k1")].Windows["t"].Spent; got.Amount != spent || spent != 1130 {
			t.Errorf("the usage says %d, the budget %d, want 1130", got.Amount, spent)
		}
		if got.Calls != 4 || got.Failed != 1 || got.Corrected != 77-1000 {
			t.Errorf("%+v: want 4 calls, one failed, corrected by %d", got, 77-1000)
		}
	})
}

func (r rig) spent(t *testing.T, from, to string) ledger.Micros {
	t.Helper()
	return r.report(t, Query{From: from, To: to, Most: 1}).Total.Amount
}

func TestACountTakesWhatChangedAndForgetsNothing(t *testing.T) {
	eachStore(t, func(t *testing.T, r rig) {
		now := date("2026-10-01 12:00")
		old := closed(now.AddDate(0, 0, -89), used(1, 1, 0, 0), adaKey("k1")...)
		partly := closed(now.AddDate(0, 0, -90).Add(time.Hour), used(2, 1, 0, 0), adaKey("k1")...)
		r.put(t, old, partly)
		// The first count takes every day whose records are all there.
		r.count(t, now)
		if got := r.spent(t, "2026-07-01", "2026-10-01"); got != 0 {
			t.Errorf("a day whose records have begun to go counts %d", got)
		}
		whole := closed(now.AddDate(0, 0, -88), used(4, 1, 0, 0), adaKey("k1")...)
		r.put(t, whole)
		r.count(t, now)
		if got := r.spent(t, "2026-07-01", "2026-10-01"); got != 0 {
			t.Errorf("a day long counted is counted again: %d", got)
		}
	})
	eachStore(t, func(t *testing.T, r rig) {
		now := date("2026-10-01 12:00")
		a := closed(now.AddDate(0, 0, -88), used(4, 1, 0, 0), adaKey("k1")...)
		today := closed(now, used(10, 1, 0, 0), adaKey("k1")...)
		r.put(t, a, today)
		r.count(t, now)
		r.count(t, now)
		if got := r.spent(t, "2026-07-01", "2026-10-01"); got != 14 {
			t.Fatalf("counted twice: %d, want 14", got)
		}
		// The cost of a call comes three days after it, and nothing counted for ten days.
		if ok, err := r.records.Report(t.Context(), today.ID, 3); !ok || err != nil {
			t.Fatal(ok, err)
		}
		r.put(t, closed(now.Add(time.Minute), used(100, 1, 0, 0), adaKey("k1")...), closed(now.AddDate(0, 0, 5), used(1000, 1, 0, 0), adaKey("k2")...))
		// The ledger removes the records of the first day.
		if err := r.records.Remove(t.Context(), a.ID); err != nil {
			t.Fatal(err)
		}
		r.count(t, now.AddDate(0, 0, 10))
		if got := r.report(t, Query{From: "2026-07-01", To: "2026-10-31", Most: 1}).Total; got.Amount != 1114 || got.Corrected != -7 {
			t.Errorf("after ten days without a count: %d corrected by %d, want 1114 and -7", got.Amount, got.Corrected)
		}
		r.count(t, now.AddDate(1, 9, 0))
		if got := r.spent(t, "2026-07-01", "2026-10-31"); got != 1114 {
			t.Errorf("after 21 months: %d, want 1114", got)
		}
		r.count(t, now.AddDate(0, KeptMonths, 3))
		if got := r.spent(t, "2026-07-01", "2026-10-31"); got != 1000 {
			t.Errorf("a day outlived its time: %d, want 1000", got)
		}
	})
}

// Calls take days, or everything stopped while they were under way: their days are
// counted all the same once the ledger closes them.
func TestACallThatEndsDaysLaterIsCounted(t *testing.T) {
	eachStore(t, func(t *testing.T, r rig) {
		began := date("2026-10-01 12:00")
		sent := func(at, due time.Time) ledger.Attempt {
			a := closed(at, ledger.Outcome{}, adaKey("k1")...)
			a.State, a.Due = ledger.Sent, due
			return a
		}
		// The one that began first is not the one that is to end first.
		first, second := sent(began, began.AddDate(0, 0, 20)), sent(began.AddDate(0, 0, 1), began.AddDate(0, 0, 2))
		r.put(t, second, first, closed(began, used(1, 1, 0, 0), adaKey("k1")...))
		all := Query{From: "2026-10-01", To: "2026-10-31", Most: 1}
		for _, c := range []struct{ now, counted time.Time }{
			{began.Add(time.Hour), began.Add(time.Hour)},
			{began.AddDate(0, 0, 10), began.AddDate(0, 0, 2)},
			{began.AddDate(0, 0, 10), began.AddDate(0, 0, 2)},
		} {
			r.count(t, c.now)
			if got := r.report(t, all); got.Total.Amount != 1 || !got.Counted.Equal(c.counted) {
				t.Errorf("at %s, before they end: %d, counted %s, want %s", c.now, got.Total.Amount, got.Counted, c.counted)
			}
		}
		for _, a := range []ledger.Attempt{first, second} {
			end := ledger.Move{To: ledger.Closed, Due: a.At.Add(kept), Outcome: ledger.Outcome{Amount: 1000, Estimated: true}}
			if ok, err := r.records.Move(t.Context(), a.ID, end, ledger.Sent); !ok || err != nil {
				t.Fatal(ok, err)
			}
		}
		now := began.AddDate(0, 0, 11)
		r.count(t, now)
		if got := r.report(t, all); got.Total.Amount != 2001 || !got.Counted.Equal(now) {
			t.Errorf("once they ended: %d, counted %s", got.Total.Amount, got.Counted)
		}
	})
}

// A count of many days that is cut keeps the days it ended, and the next one goes on
// from there: it does not start again for ever.
func TestACountThatIsCutGoesOnFromWhereItWas(t *testing.T) {
	r := mongoRig(t)
	m := r.Store.(*Mongo)
	now := date("2026-10-31 12:00")
	for ago := range 60 {
		r.put(t, closed(now.AddDate(0, 0, -ago), used(1, 1, 0, 0), adaKey("k1")...))
	}
	// The database cannot add up the calls of one day.
	bad := closed(date("2026-10-11 12:00"), used(1, 1, 0, 0), adaKey("k1")...)
	r.put(t, bad)
	usage := func(input any) {
		t.Helper()
		if _, err := m.records.UpdateOne(t.Context(), bson.M{"_id": bad.ID}, bson.M{"$set": bson.M{"usage.input": input}}); err != nil {
			t.Fatal(err)
		}
	}
	usage("many")
	if err := r.Count(t.Context(), now); err == nil || !strings.Contains(err.Error(), "2026-10-11") {
		t.Fatalf("%v, want the day that failed", err)
	}
	got := r.report(t, Query{From: "2026-08-01", To: "2026-10-31", Most: 1})
	if got.Total.Amount != 39 || !got.Counted.Equal(date("2026-10-11 00:00")) {
		t.Errorf("until the day that failed: %d, counted %s", got.Total.Amount, got.Counted)
	}
	// The records of the days that were counted go meanwhile.
	if _, err := m.records.DeleteMany(t.Context(), bson.M{"at": bson.M{"$lt": date("2026-10-08 00:00")}}); err != nil {
		t.Fatal(err)
	}
	usage(1)
	r.count(t, now)
	if got := r.report(t, Query{From: "2026-08-01", To: "2026-10-31", Most: 1}); got.Total.Amount != 61 || !got.Counted.Equal(now) {
		t.Errorf("at the end: %d, counted %s, want 61", got.Total.Amount, got.Counted)
	}
}

func TestACountNeverGoesBack(t *testing.T) {
	eachStore(t, func(t *testing.T, r rig) {
		now := date("2026-10-01 12:00")
		r.count(t, now)
		r.count(t, now.Add(-time.Hour)) // a server that was slow
		if got := r.report(t, Query{From: "2026-10-01", To: "2026-10-01", Most: 1}).Counted; !got.Equal(now) {
			t.Errorf("counted %s, want %s", got, now)
		}
	})
}

// The clocks were a month ahead for a while: a count of then keeps no call of now from
// being counted.
func TestACountOfAWrongClockIsForgotten(t *testing.T) {
	eachStore(t, func(t *testing.T, r rig) {
		now := date("2026-10-01 12:00")
		r.put(t, closed(now.AddDate(0, 0, -20), used(1, 1, 0, 0), adaKey("k1")...))
		r.count(t, now.AddDate(0, 1, 0))
		r.put(t, closed(now, used(10, 1, 0, 0), adaKey("k1")...))
		for range 2 {
			r.count(t, now.Add(time.Minute))
			got := r.report(t, Query{From: "2026-09-01", To: "2026-10-01", Most: 1})
			if got.Total.Amount != 11 || !got.Counted.Equal(now.Add(time.Minute)) {
				t.Errorf("%d, counted %s", got.Total.Amount, got.Counted)
			}
		}
	})
}

func TestCountsAtTheSameTimeAgree(t *testing.T) {
	eachStore(t, func(t *testing.T, r rig) {
		now := date("2026-10-01 12:00")
		for i := range 300 {
			r.put(t, closed(now.Add(-time.Duration(i)*20*time.Minute), used(1, 1, 0, 0), adaKey(fmt.Sprintf("k%d", i%20))...))
		}
		var all sync.WaitGroup
		for range 4 {
			all.Go(func() {
				if err := r.Count(t.Context(), now); err != nil {
					t.Error(err)
				}
			})
		}
		cut, stop := context.WithCancel(t.Context())
		all.Go(func() { _ = r.Count(cut, now); stop() })
		stop()
		all.Wait()
		if got := r.spent(t, "2026-09-01", "2026-10-01"); got != 300 {
			t.Errorf("%d, want 300", got)
		}
	})
}

func TestADayIsTheOneOfTheBudgets(t *testing.T) {
	eachStore(t, func(t *testing.T, r rig) {
		for at, amount := range map[string]ledger.Micros{
			"2026-10-24 23:59": 1, "2026-10-25 00:00": 10, "2026-10-25 23:59": 100, "2026-10-26 00:00": 1000,
		} {
			r.put(t, closed(date(at), used(amount, 1, 0, 0), adaKey("k1")...))
		}
		// Twice the same hour, the night the clocks go back.
		r.put(t, closed(time.Date(2026, 10, 25, 0, 30, 0, 0, time.UTC), used(20, 1, 0, 0), adaKey("k1")...),
			closed(time.Date(2026, 10, 25, 1, 30, 0, 0, time.UTC), used(20, 1, 0, 0), adaKey("k1")...))
		r.count(t, date("2026-10-26 08:00"))
		if got := r.spent(t, "2026-10-25", "2026-10-25"); got != 150 {
			t.Errorf("the day of 25 hours: %d, want 150", got)
		}
	})
}

func TestTheDaysToCountAgain(t *testing.T) {
	now := date("2026-12-31 00:10")
	for name, c := range map[string]struct {
		last time.Time
		want string
	}{
		"never counted":        {time.Time{}, "2026-10-04"},
		"five minutes ago":     {now.Add(-5 * time.Minute), "2026-12-28"},
		"yesterday":            {now.Add(-15 * time.Minute), "2026-12-27"},
		"a server that slept":  {now.AddDate(0, 0, -30), "2026-11-28"},
		"longer than a record": {now.AddDate(0, 0, -200), "2026-10-04"},
	} {
		if got := first(c.last, now, kept, paris); got != c.want {
			t.Errorf("%s: %s, want %s", name, got, c.want)
		}
	}
}

func TestADayIsKeptForWholeMonths(t *testing.T) {
	for now, want := range map[string]string{
		"2026-10-15 12:00": "2024-09-15",
		"2027-01-01 00:00": "2024-12-01",
		"2027-03-31 12:00": "2025-02-28",
		"2028-03-29 12:00": "2026-02-28",
		"2026-03-31 12:00": "2024-02-29",
		"2026-03-28 12:00": "2024-02-28",
	} {
		if got := oldest(date(now), paris); got != want {
			t.Errorf("on %s: from %s, want %s", now, got, want)
		}
	}
}

func TestAQueryThatNothingAnswersIsRefused(t *testing.T) {
	eachStore(t, func(t *testing.T, r rig) {
		ok := Query{From: "2026-01-01", To: "2027-01-01", Most: 1} // 366 days
		if _, err := r.Report(t.Context(), ok); err != nil {
			t.Fatal(err)
		}
		for name, spoil := range map[string]func(*Query){
			"no day":           func(q *Query) { q.From = "" },
			"another day":      func(q *Query) { q.To = "31/12/2026" },
			"backwards":        func(q *Query) { q.To = "2025-12-31" },
			"too long":         func(q *Query) { q.To = "2027-01-02" },
			"a lonely member":  func(q *Query) { q.Member = "ada" },
			"unknown":          func(q *Query) { q.By = []Dimension{"secret"} },
			"a page of no row": func(q *Query) { q.Most = 0 },
		} {
			q := ok
			spoil(&q)
			if _, err := r.Report(t.Context(), q); !errors.Is(err, ErrQuery) {
				t.Errorf("%s: %v, want ErrQuery", name, err)
			}
		}
	})
}

func TestTheCertificationsAreKeptBesideTheBudgets(t *testing.T) {
	eachStore(t, func(t *testing.T, r rig) {
		a := Trial{ID: "b", Model: "m", Provider: "p", Day: "2026-10-02", Calls: 4, Spent: 9}
		b := Trial{ID: "a", Model: "m", Provider: "p", Day: "2026-10-02", Calls: 1, Spent: 2, Over: true}
		c := Trial{ID: "c", Model: "m", Provider: "p", Day: "2026-10-01", Calls: 1, Spent: 1, Over: true}
		for _, tr := range []Trial{a, b, c} {
			if err := r.PutTrial(t.Context(), tr); err != nil {
				t.Fatal(err)
			}
		}
		a.Calls, a.Spent, a.Over = 57, 100, true
		if err := r.PutTrial(t.Context(), a); err != nil {
			t.Fatal(err)
		}
		// What a slow server read a while ago changes nothing.
		early, half := a, Trial{ID: "d", Model: "m", Provider: "p", Day: "2026-10-03", Calls: 30, Spent: 60}
		early.Calls, early.Spent, early.Over = 57, 99, false
		less := half
		less.Calls, less.Spent = 29, 58
		for _, tr := range []Trial{early, half, less} {
			if err := r.PutTrial(t.Context(), tr); err != nil {
				t.Fatal(err)
			}
		}
		if got, err := r.Trials(t.Context(), "2026-10-03", "2026-10-03"); err != nil || !slices.Equal(got, []Trial{half}) {
			t.Errorf("an earlier state replaced a later one: %+v, %v", got, err)
		}
		if got, err := r.Trials(t.Context(), "2026-10-01", "2026-10-02"); err != nil || !slices.Equal(got, []Trial{c, b, a}) {
			t.Errorf("%+v, %v", got, err)
		}
		if got, err := r.Trials(t.Context(), "2026-10-02", "2026-10-02"); err != nil || !slices.Equal(got, []Trial{b, a}) {
			t.Errorf("from the second day: %+v, %v", got, err)
		}
		r.count(t, date("2026-10-02 12:00").AddDate(0, KeptMonths, 0))
		if got, err := r.Trials(t.Context(), "2026-10-01", "2026-10-31"); err != nil || !slices.Equal(got, []Trial{b, a, half}) {
			t.Errorf("after %d months: %+v, %v", KeptMonths, got, err)
		}
	})
}
