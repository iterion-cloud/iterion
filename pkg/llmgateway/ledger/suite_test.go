package ledger

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"math/rand/v2"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// rig is a store plus the writes the protocol never makes: the controls use
// them to break it.
type rig interface {
	Store
	// all returns every attempt.
	all(t *testing.T) []Attempt
	// put replaces an attempt's record.
	put(t *testing.T, a Attempt)
	// place records a hold whatever the holder says.
	place(ctx context.Context, h HolderID, a Attempt) (bool, error)
	// replace counts amount in place of a hold, there or not.
	replace(ctx context.Context, h HolderID, id string, hold Hold, amount Micros) (bool, error)
	// force moves an attempt from any state.
	force(ctx context.Context, id string, m Move) (bool, error)
	// drop removes windows, in use or not.
	drop(ctx context.Context, h HolderID, keys []string, cutoff time.Time) error
}

func TestMemory(t *testing.T) {
	runSuite(t, func(*testing.T) rig { return memoryRig{NewMemory()} })
}

type memoryRig struct{ *Memory }

func (m memoryRig) all(*testing.T) []Attempt {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Collect(maps.Values(m.attempts))
}

func (m memoryRig) put(_ *testing.T, a Attempt) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.attempts[a.ID] = a
}

func (m memoryRig) place(_ context.Context, h HolderID, a Attempt) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.Memory.place(m.holders[h], a)
	return true, nil
}

func (m memoryRig) replace(_ context.Context, h HolderID, id string, hold Hold, amount Micros) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.count(h, id, hold, amount)
	return true, nil
}

func (m memoryRig) force(_ context.Context, id string, mv Move) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	a := m.attempts[id]
	a.State, a.Due = mv.To, mv.Due
	m.attempts[id] = a
	return true, nil
}

func (m memoryRig) drop(_ context.Context, id HolderID, keys []string, cutoff time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	h := m.holders[id]
	for _, k := range keys {
		delete(h.Windows, k)
	}
	h.Cutoff = cutoff
	m.holders[id] = h
	return nil
}

// runSuite is the contract of a Store under the ledger's protocol.
func runSuite(t *testing.T, open func(*testing.T) rig) {
	for _, c := range []struct {
		name string
		run  func(*testing.T, rig)
	}{
		{"a call holds its bound, then counts its cost", testLifecycle},
		{"a refusal names every limit that blocks", testRefusal},
		{"an organization bounds the sum of its teams", testOrg},
		{"a busy process refuses before it writes", testBusy},
		{"what a caller does to its attempt leaves the record alone", testOwnRecord},
		{"a record keeps the terms, then the outcome", testTermsAndOutcome},
		{"a holder's standing is what admission judges", testStandings},
		{"a call whose departure is unclear does not leave", testUnclearDeparture},
		{"a call that took too long to hold does not leave", testLateDeparture},
		{"a settlement that arrives after the closing changes nothing", testLateSettlement},
		{"a sweep finishes what others left", testSweep},
		{"a sweep reaches every holder", testManyHolders},
		{"a record outlives its holds", testRetention},
		{"a removed window never reopens", testPrune},
		{"a quota bounds the calls of everybody under its holder", testQuotas},
		{"each time of a quota has a count of its own", testQuotaWindows},
		{"quotas that change during an admission refuse it", testQuotaChangesMeanwhile},
		{"past counts go, and nothing else with them", testQuotaPrune},
		{"a sweep leaves the counts of the last minutes", testQuotaSweep},
		{"a burst does not pass a quota", testQuotaBurst},
		{"a removal never takes a window in use", testPruneRacesAHold},
		{"a top-up never ends the total", testTopUpWindow},
		{"settings apply to the next call", testSettingsDuringABurst},
		{"settings are kept as they were decided", testSettingsKept},
		{"what a caller does to a holder it read changes nothing", testOwnHolder},
		{"any stop refuses, and each is lifted alone", testStops},
		{"a stop decided on what was read finds a conflict", testStopAt},
		{"a holder a stop created stays closed until somebody opens it", testStopCreates},
		{"an edit of what changed since is a conflict", testConflicts},
		{"concurrent edits all count or conflict", testConcurrentEdits},
		{"only a stopped holder without a hold is dropped", testDrop},
		{"holders are listed by prefix, page by page", testHoldersFrom},
		{"concurrent calls never exceed a limit", testConcurrency},
		{"dead and slow pods lose nothing", testChaos},
	} {
		t.Run(c.name, func(t *testing.T) { t.Parallel(); c.run(t, open(t)) })
	}
}

func newLedger(t *testing.T, s Store, opt Options) *Ledger {
	t.Helper()
	if opt.Location == nil {
		opt.Location = time.UTC
	}
	l, err := New(s, opt)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func configure(t *testing.T, s Store, all map[HolderID]Settings) {
	t.Helper()
	found, err := s.Holders(t.Context(), slices.Collect(maps.Keys(all)))
	if err != nil {
		t.Fatal(err)
	}
	for id, v := range all {
		if err := s.Configure(t.Context(), id, found[id].Rev, v); err != nil {
			t.Fatal(err)
		}
	}
}

func stop(t *testing.T, s Store, id HolderID, why Stop) {
	t.Helper()
	if err := s.Stop(t.Context(), id, why, Mark{At: time.Now(), By: "root"}); err != nil {
		t.Fatal(err)
	}
}

func topUp(t *testing.T, s Store, id HolderID, w Window, amount Micros) {
	t.Helper()
	if err := s.TopUp(t.Context(), id, holder(t, s, id).Rev, w, amount); err != nil {
		t.Fatal(err)
	}
}

func holder(t *testing.T, s Store, id HolderID) Holder {
	t.Helper()
	found, err := s.Holders(t.Context(), []HolderID{id})
	if err != nil {
		t.Fatal(err)
	}
	h, ok := found[id]
	if !ok {
		t.Fatalf("no holder %s", id)
	}
	return h
}

// amounts is what id counts since ever.
func amounts(t *testing.T, s Store, id HolderID) (spent, held Micros) {
	t.Helper()
	n := holder(t, s, id).Windows["t"]
	return n.Spent, n.Held
}

func wantAmounts(t *testing.T, s Store, id HolderID, spent, held Micros) {
	t.Helper()
	if gs, gh := amounts(t, s, id); gs != spent || gh != held {
		t.Errorf("%s counts spent=%d held=%d, want spent=%d held=%d", id, gs, gh, spent, held)
	}
}

func sweep(t *testing.T, l *Ledger) Swept {
	t.Helper()
	s, err := l.Sweep(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func admit(t *testing.T, l *Ledger, c Call) Attempt {
	t.Helper()
	a, err := l.Admit(t.Context(), c)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func refusal(t *testing.T, l *Ledger, c Call) []Block {
	t.Helper()
	_, err := l.Admit(t.Context(), c)
	var r *Refusal
	if !errors.As(err, &r) {
		t.Fatalf("Admit = %v, want a refusal", err)
	}
	return r.Blocks
}

func testLifecycle(t *testing.T, s rig) {
	hs := []HolderID{Global, Org("o"), Team("a"), Member("a", "u"), Key("k")}
	configure(t, s, map[HolderID]Settings{Global: {}, hs[1]: {}, hs[2]: {}, hs[3]: {}, hs[4]: {Limits: map[Period]Micros{Day: 200}}})
	l := newLedger(t, s, Options{})
	a := admit(t, l, Call{Holders: hs, Model: "m", Held: 60})
	for _, h := range hs {
		wantAmounts(t, s, h, 0, 60)
	}
	if err := l.Settle(t.Context(), a, Outcome{Amount: 25}); err != nil {
		t.Fatal(err)
	}
	for _, h := range hs {
		wantAmounts(t, s, h, 25, 0)
		for _, w := range a.Windows {
			if n := holder(t, s, h).Windows[w.Key]; n.Spent != 25 || n.Held != 0 || !n.End.Equal(w.End) {
				t.Errorf("%s window %s = %+v, want 25 spent until %s", h, w.Key, n, w.End)
			}
		}
	}
	if holding, err := s.Holding(t.Context(), "", 1); err != nil || len(holding) != 0 {
		t.Errorf("holders with a hold after the settlement: %v, %v", holding, err)
	}
	got, err := s.Attempts(t.Context(), []string{a.ID, "unknown"})
	if err != nil || len(got) != 1 {
		t.Fatalf("Attempts = %v, %v", got, err)
	}
	if r := got[a.ID]; r.State != Closed || r.Amount != 25 || r.Held != 60 || r.Estimated || !r.At.Equal(a.At) {
		t.Errorf("record = %+v", r)
	}
	// A cost above the hold is counted as it is, unless no call can cost it.
	b := admit(t, l, Call{Holders: hs, Model: "m", Held: 10})
	for _, cost := range []Micros{-1, MaxHeld + 1} {
		if err := l.Settle(t.Context(), b, Outcome{Amount: cost}); err == nil || errors.Is(err, ErrClosed) {
			t.Errorf("a cost of %d settled: %v", cost, err)
		}
	}
	wantAmounts(t, s, Global, 25, 10)
	if err := l.Settle(t.Context(), b, Outcome{Amount: 90}); err != nil {
		t.Fatal(err)
	}
	wantAmounts(t, s, Global, 115, 0)

	for name, c := range map[string]Call{
		"without the global holder": {Holders: hs[1:], Held: 1},
		"with a holder twice":       {Holders: append(slices.Clone(hs), hs[1]), Held: 1},
		"with a negative hold":      {Holders: hs, Held: -1},
		"with a hold out of bounds": {Holders: hs, Held: MaxHeld + 1},
		"with too many holders":     {Holders: append(slices.Clone(hs), "a", "b", "c", "d", "e"), Held: 1},
	} {
		if _, err := l.Admit(t.Context(), c); err == nil {
			t.Errorf("a call %s was admitted", name)
		}
	}
	gone, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := l.Admit(gone, Call{Holders: hs, Model: "m", Held: 1}); !errors.Is(err, context.Canceled) {
		t.Errorf("Admit for a client that left = %v", err)
	}
	wantAmounts(t, s, Global, 115, 0)
}

// Teams may be promised more than their organization has.
func testOrg(t *testing.T, s rig) {
	org, a, b, other := Org("o"), Team("a"), Team("b"), Org("other")
	month := func(m Micros) Settings { return Settings{Limits: map[Period]Micros{Month: m}} }
	configure(t, s, map[HolderID]Settings{Global: {}, org: month(100), a: month(80), b: month(80), other: {}})
	l := newLedger(t, s, Options{})
	call := func(o, team HolderID, held Micros) Call {
		return Call{Holders: []HolderID{Global, o, team}, Held: held}
	}
	if err := l.Settle(t.Context(), admit(t, l, call(org, a, 80)), Outcome{Amount: 70}); err != nil {
		t.Fatal(err)
	}
	blocks := refusal(t, l, call(org, b, 31))
	if len(blocks) != 1 || blocks[0].Holder != org || blocks[0].Period != Month || blocks[0].Available() != 30 {
		t.Errorf("blocks = %+v, want the organization's month with 30 available", blocks)
	}
	admit(t, l, call(org, b, 30))
	wantAmounts(t, s, org, 70, 30)
	wantAmounts(t, s, b, 0, 30)
	// Another organization has its own.
	admit(t, l, Call{Holders: []HolderID{Global, other}, Held: 500})
	wantAmounts(t, s, org, 70, 30)
}

func testRefusal(t *testing.T, s rig) {
	team, key := Team("a"), Key("k")
	hs := []HolderID{Global, team, key}
	day := map[Period]Micros{Day: 100}
	configure(t, s, map[HolderID]Settings{Global: {Limits: map[Period]Micros{Month: 1000}}, team: {Limits: day}, key: {Limits: map[Period]Micros{Day: 50, Total: 40}}})
	l := newLedger(t, s, Options{})
	call := func(held Micros) Call { return Call{Holders: hs, Model: "m", Held: held} }

	first := admit(t, l, call(30))
	blocks := refusal(t, l, call(80))
	if len(blocks) != 3 {
		t.Fatalf("blocks = %+v, want the team's day, the key's day and its total", blocks)
	}
	for i, want := range []Block{
		{Holder: team, Period: Day, Limit: 100, ResetsAt: first.Windows[0].End},
		{Holder: key, Period: Day, Limit: 50, ResetsAt: first.Windows[0].End},
		{Holder: key, Period: Total, Limit: 40},
	} {
		want.Reason, want.Required, want.Held = ReasonLimit, 80, 30
		if got := blocks[i]; got.Holder != want.Holder || got.Period != want.Period || got.Reason != want.Reason ||
			got.Limit != want.Limit || got.Required != want.Required || got.Held != want.Held || !got.ResetsAt.Equal(want.ResetsAt) {
			t.Errorf("block %d = %+v, want %+v", i, got, want)
		}
		if blocks[i].Available() != want.Limit-30 {
			t.Errorf("block %d leaves %d, want %d", i, blocks[i].Available(), want.Limit-30)
		}
	}
	wantAmounts(t, s, Global, 0, 30)

	// The limit is reached exactly, never passed; a free call still goes.
	second := admit(t, l, call(10))
	refusal(t, l, call(1))
	free := admit(t, l, call(0))
	for _, a := range []Attempt{first, second, free} {
		if err := l.Settle(t.Context(), a, Outcome{Amount: a.Held}); err != nil {
			t.Fatal(err)
		}
	}
	refusal(t, l, call(1))
	if n := len(s.all(t)); n != 3 {
		t.Errorf("%d records after 3 calls and refusals a read shows: a refused call wrote", n)
	}

	// A top-up opens its own window only, and saying it twice adds nothing.
	for range 2 {
		topUp(t, s, key, first.Windows[3], 5)
	}
	if b := refusal(t, l, call(6)); len(b) != 1 || b[0].Limit != 45 || b[0].Available() != 5 {
		t.Errorf("blocks after a top-up = %+v", b)
	}
	if err := l.Settle(t.Context(), admit(t, l, call(5)), Outcome{Amount: 5}); err != nil {
		t.Fatal(err)
	}
	if err := s.TopUp(t.Context(), Key("nobody"), 0, first.Windows[3], 5); !errors.Is(err, ErrNoHolder) {
		t.Errorf("a top-up of nobody = %v", err)
	}

	for _, c := range []struct {
		name string
		set  Settings
		want Reason
	}{
		{"another model", Settings{Models: []string{"x", "y"}}, ReasonModel},
		{"no money", Settings{Limits: map[Period]Micros{Week: 0}}, ReasonLimit},
	} {
		configure(t, s, map[HolderID]Settings{key: c.set})
		if b := refusal(t, l, call(1)); len(b) != 1 || b[0].Holder != key || b[0].Reason != c.want {
			t.Errorf("%s: blocks = %+v", c.name, b)
		}
	}
	configure(t, s, map[HolderID]Settings{key: {Models: []string{"x", "m"}}})
	admit(t, l, call(1))
	if b := refusal(t, l, Call{Holders: append(slices.Clone(hs), Member("a", "u")), Model: "m", Held: 1}); len(b) != 1 || b[0].Reason != ReasonMissing {
		t.Errorf("blocks of a missing holder = %+v", b)
	}
	for _, bad := range []Settings{
		{Limits: map[Period]Micros{"year": 1}}, {Limits: map[Period]Micros{Day: -1}}, {Limits: map[Period]Micros{Day: MaxLimit + 1}},
		{MemberLimits: map[Period]Micros{"year": 1}}, {MemberLimits: map[Period]Micros{Day: -1}}, {MemberLimits: map[Period]Micros{Day: MaxLimit + 1}},
	} {
		if err := s.Configure(t.Context(), key, holder(t, s, key).Rev, bad); err == nil || errors.Is(err, ErrConflict) {
			t.Errorf("settings %+v were accepted", bad)
		}
	}
}

// testSettingsKept gives a holder every setting, as it is created and as it is
// edited, then none.
func testSettingsKept(t *testing.T, s rig) {
	full := Settings{Limits: map[Period]Micros{Day: 1, Total: 0}, Models: []string{"m"}, MemberKeys: true, MemberLimits: map[Period]Micros{Week: 2, Total: 0},
		Quotas: map[Quota]int64{CallsPerMinute: 0, SearchesPerDay: 9}, MemberQuotas: map[Quota]int64{SearchesPerDay: 4}}
	for i := range reflect.TypeFor[Settings]().NumField() {
		if reflect.ValueOf(full).Field(i).IsZero() {
			t.Fatalf("this test leaves %s out", reflect.TypeFor[Settings]().Field(i).Name)
		}
	}
	for i, want := range []Settings{full, {}, full} {
		configure(t, s, map[HolderID]Settings{Team("t"): want})
		if got := holder(t, s, Team("t")).Settings; !reflect.DeepEqual(got, want) {
			t.Errorf("write %d: %+v, want %+v", i, got, want)
		}
	}
}

// lostDeparture applies the move that lets a call leave, and loses its answer.
type lostDeparture struct{ rig }

func (s lostDeparture) Move(ctx context.Context, id string, m Move, from ...State) (bool, error) {
	ok, err := s.rig.Move(ctx, id, m, from...)
	if m.To == Sent {
		return false, errors.New("the answer was lost")
	}
	return ok, err
}

func TestRecordsAndWindowsOutliveEveryWriteOfACall(t *testing.T) {
	for _, c := range []struct {
		records, windows time.Duration
		ok               bool
	}{
		{0, 0, true}, {90 * time.Minute, 90 * time.Minute, true},
		{time.Hour, 0, false}, {-1, 0, false}, {0, time.Hour, false}, {0, -1, false},
	} {
		l, err := New(NewMemory(), Options{Location: time.UTC, OpenFor: time.Minute, CallFor: 20 * time.Minute, RecordsKept: c.records, WindowsKept: c.windows})
		if (err == nil) != c.ok || (l != nil) != c.ok {
			t.Errorf("records kept %s, windows %s: %v, want accepted %v", c.records, c.windows, err, c.ok)
		}
	}
}

func TestDurationsOutOfBoundsAreRefused(t *testing.T) {
	for _, o := range []Options{{OpenFor: math.MaxInt64}, {CallFor: math.MaxInt64}} {
		o.Location = time.UTC
		if _, err := New(NewMemory(), o); err == nil {
			t.Errorf("open for %s, call for %s: accepted", o.OpenFor, o.CallFor)
		}
	}
	for name, set := range map[string]func(*Options){
		"OpenFor":     func(o *Options) { o.OpenFor = -1 },
		"CallFor":     func(o *Options) { o.CallFor = -1 },
		"RecordsKept": func(o *Options) { o.RecordsKept = -1 },
		"WindowsKept": func(o *Options) { o.WindowsKept = -1 },
		"SweepEvery":  func(o *Options) { o.SweepEvery = -1 },
		"PruneEvery":  func(o *Options) { o.PruneEvery = -1 },
	} {
		o := Options{Location: time.UTC}
		set(&o)
		if _, err := New(NewMemory(), o); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("a negative %s: %v", name, err)
		}
	}
	if _, err := New(NewMemory(), Options{Location: time.UTC, MaxAdmitting: -1}); err == nil || !strings.Contains(err.Error(), "MaxAdmitting") {
		t.Errorf("a negative MaxAdmitting: %v", err)
	}
	if _, err := NewMongo(t.Context(), nil, MongoOptions{AckWithin: 2 * time.Hour}); err == nil || !strings.Contains(err.Error(), "AckWithin") {
		t.Errorf("a write that may take two hours: %v", err)
	}
	for name, o := range map[string]MongoOptions{
		"MaxInFlight":   {MaxInFlight: -1},
		"DegradedAfter": {DegradedAfter: -1}, "ElectionTimeout": {ElectionTimeout: -1}, "AckWithin": {AckWithin: -1},
		"ProbeEvery": {ProbeEvery: -1}, "MaxSkew": {MaxSkew: -1},
	} {
		if _, err := NewMongo(t.Context(), nil, o); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("a negative %s: %v", name, err)
		}
	}
}

func testOwnRecord(t *testing.T, s rig) {
	configure(t, s, map[HolderID]Settings{Global: {}})
	a := admit(t, newLedger(t, s, Options{}), Call{Holders: []HolderID{Global}, Held: 1})
	key, id := a.Windows[0].Key, a.Holders[0]
	a.Windows[0].Key, a.Holders[0] = "other", "other"
	if r := s.all(t)[0]; r.Windows[0].Key != key || r.Holders[0] != id {
		t.Errorf("the record became %+v", r)
	}
}

func testTermsAndOutcome(t *testing.T, s rig) {
	configure(t, s, map[HolderID]Settings{Global: {}})
	l := newLedger(t, s, Options{})
	terms := Terms{Provider: "p", Upstream: "deep/seek", Target: "d1", Input: 600_000, Cached: 60_000, Output: 1_800_000, FailuresUnbilled: true}
	a := admit(t, l, Call{Holders: []HolderID{Global}, Held: 50, Terms: terms})
	if got := s.all(t)[0]; got.Terms != terms || got.Usage != nil {
		t.Errorf("sent record: terms %+v, usage %+v", got.Terms, got.Usage)
	}
	used := Usage{Input: 40, Cached: 10, Output: 7}
	if err := l.Settle(t.Context(), a, Outcome{Amount: 30, Usage: &used, Status: 200}); err != nil {
		t.Fatal(err)
	}
	got := s.all(t)[0]
	if got.Terms != terms || got.Usage == nil || *got.Usage != used || got.Status != 200 || got.Amount != 30 || got.Estimated {
		t.Errorf("closed record = %+v, usage %+v", got, got.Usage)
	}
}

func testStandings(t *testing.T, s rig) {
	configure(t, s, map[HolderID]Settings{Global: {}, Key("k"): {Limits: map[Period]Micros{Day: 100}, Models: []string{"m"}}})
	l := newLedger(t, s, Options{})
	call := Call{Holders: []HolderID{Global, Key("k")}, Model: "m", Held: 40}
	if err := l.Settle(t.Context(), admit(t, l, call), Outcome{Amount: 25}); err != nil {
		t.Fatal(err)
	}
	admit(t, l, call)
	windows := WindowsAt(time.Now(), time.UTC)
	topUp(t, s, Key("k"), windows[0], 10)
	accounts, err := l.Accounts(t.Context(), Key("k"), Key("unknown"))
	if err != nil {
		t.Fatal(err)
	}
	k := accounts[Key("k")]
	if _, ok := accounts[Key("unknown")]; ok || len(k.Windows) != len(windows) || !slices.Equal(k.Models, []string{"m"}) || k.Rev != 2 || !k.Opened() || k.Closed() {
		t.Fatalf("accounts %+v", accounts)
	}
	for i, w := range k.Windows {
		if w.Spent != 25 || w.Held != 40 || w.Limited != (w.Period == Day) || w.Limited && (w.Limit != 110 || w.TopUp != 10 || w.Available() != 45) || w.Window != windows[i].Key {
			t.Errorf("standing %+v", w)
		}
		if w.ResetsAt.IsZero() != (w.Period == Total) {
			t.Errorf("%s resets at %s", w.Period, w.ResetsAt)
		}
	}
	// What it shows as available is what admission grants, to the unit.
	call.Held = 46
	refusal(t, l, call)
	call.Held = 45
	admit(t, l, call)
}

// stuckInsert holds every admission at its first write.
type stuckInsert struct {
	rig
	arrived, leave chan struct{}
}

func (s stuckInsert) Insert(ctx context.Context, a Attempt) error {
	s.arrived <- struct{}{}
	<-s.leave
	return s.rig.Insert(ctx, a)
}

func testBusy(t *testing.T, s rig) {
	configure(t, s, map[HolderID]Settings{Global: {}, Team("off"): {}})
	stop(t, s, Team("off"), StopPaused)
	stuck := stuckInsert{s, make(chan struct{}), make(chan struct{})}
	l := newLedger(t, stuck, Options{MaxAdmitting: 2})
	call := Call{Holders: []HolderID{Global}, Held: 1}
	// A refusal gives its place back.
	for range 3 {
		refusal(t, l, Call{Holders: []HolderID{Global, Team("off")}, Held: 1})
	}
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			if _, err := l.Admit(t.Context(), call); err != nil {
				t.Error(err)
			}
		})
		<-stuck.arrived
	}
	third := make(chan error, 1)
	go func() { _, err := l.Admit(t.Context(), call); third <- err }()
	select {
	case err := <-third:
		if !errors.Is(err, ErrBusy) || !errors.Is(err, ErrUnavailable) {
			t.Errorf("a third call at once = %v, want ErrBusy, an ErrUnavailable", err)
		}
	case <-stuck.arrived:
		t.Error("a third call at once was let in")
		stuck.leave <- struct{}{}
	}
	close(stuck.leave)
	wg.Wait()
	if n := len(s.all(t)); n != 2 {
		t.Errorf("%d records, want the two calls let in", n)
	}
	go func() { <-stuck.arrived }()
	admit(t, l, call)
}

func testUnclearDeparture(t *testing.T, s rig) {
	configure(t, s, map[HolderID]Settings{Global: {}})
	l := newLedger(t, lostDeparture{s}, Options{})
	if _, err := l.Admit(t.Context(), Call{Holders: []HolderID{Global}, Held: 60}); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("Admit = %v, want ErrUnavailable", err)
	}
	wantAmounts(t, s, Global, 0, 0)
	if a := s.all(t)[0]; a.State != Closed || a.Amount != 0 || a.Estimated {
		t.Errorf("record = %+v, want it closed at zero", a)
	}
}

// slowHold stalls every hold, as a process that was suspended does.
type slowHold struct{ rig }

func (s slowHold) Hold(ctx context.Context, h HolderID, a Attempt) (bool, error) {
	ok, err := s.rig.Hold(ctx, h, a)
	time.Sleep(200 * time.Millisecond)
	return ok, err
}

// No sweep ran meanwhile, so the attempt is still open.
func testLateDeparture(t *testing.T, s rig) {
	configure(t, s, map[HolderID]Settings{Global: {}})
	l := newLedger(t, slowHold{s}, Options{OpenFor: 100 * time.Millisecond})
	if _, err := l.Admit(t.Context(), Call{Holders: []HolderID{Global}, Held: 5}); !errors.Is(err, ErrUnavailable) {
		t.Errorf("a call past its time to hold = %v, want ErrUnavailable", err)
	}
	wantAmounts(t, s, Global, 0, 0)
}

func testLateSettlement(t *testing.T, s rig) {
	configure(t, s, map[HolderID]Settings{Global: {}})
	l := newLedger(t, s, Options{CallFor: time.Millisecond})
	a := admit(t, l, Call{Holders: []HolderID{Global}, Held: 60})
	time.Sleep(20 * time.Millisecond)
	if got := sweep(t, l); got.Estimated != 1 {
		t.Fatalf("sweep = %+v, want the call closed at what it held", got)
	}
	wantAmounts(t, s, Global, 60, 0)
	for range 2 {
		if err := l.Settle(t.Context(), a, Outcome{Amount: 25}); !errors.Is(err, ErrClosed) {
			t.Fatalf("late settlement = %v", err)
		}
	}
	wantAmounts(t, s, Global, 60, 0)
	r := s.all(t)[0]
	if r.Amount != 60 || !r.Estimated || r.Reported == nil || *r.Reported != 25 {
		t.Errorf("record = %+v, want 60 estimated with 25 reported beside", r)
	}
	// With no record left, nothing is kept, and trying again would not help.
	if err := s.Remove(t.Context(), a.ID); err != nil {
		t.Fatal(err)
	}
	if err := l.Settle(t.Context(), a, Outcome{Amount: 25}); err == nil || errors.Is(err, ErrClosed) || errors.Is(err, ErrUnavailable) {
		t.Errorf("a settlement without a record = %v", err)
	}
}

func testSweep(t *testing.T, s rig) {
	hs := []HolderID{Global, Key("k")}
	configure(t, s, map[HolderID]Settings{Global: {}, hs[1]: {}})
	l := newLedger(t, s, Options{})
	now := time.Now()
	leave := func(id string, state State, due time.Time, on ...HolderID) Attempt {
		a := Attempt{ID: id, State: state, At: now, Due: due, Holders: hs, Windows: WindowsAt(now, time.UTC), Held: 10}
		if state == Closed {
			a.Amount = 3
		}
		s.put(t, a)
		for _, h := range on {
			if ok, err := s.Hold(t.Context(), h, a); err != nil || !ok {
				t.Fatalf("hold = %v, %v", ok, err)
			}
			if ok, err := s.Hold(t.Context(), h, a); err != nil || ok {
				t.Fatalf("a second hold for the same attempt = %v, %v", ok, err)
			}
		}
		return a
	}
	past, future := now.Add(-time.Minute), now.Add(time.Minute)
	leave("aopen", Open, past, Global)
	leave("asent", Sent, past, hs...)
	leave("aclosed", Closed, future, hs[1])
	leave("ayoung", Open, future, Global)
	leave("arunning", Sent, future, hs...)
	if got, want := sweep(t, l), (Swept{Unsent: 1, Estimated: 1, Settled: 1}); got != want {
		t.Errorf("sweep = %+v, want %+v", got, want)
	}
	wantAmounts(t, s, Global, 10, 20)
	wantAmounts(t, s, hs[1], 13, 10)
	if got := sweep(t, l); got != (Swept{}) {
		t.Errorf("a second sweep did something: %+v", got)
	}

	// A hold that lands after its attempt was closed and swept lasts one sweep.
	late := leave("alate", Closed, future)
	if ok, err := s.Hold(t.Context(), Global, late); err != nil || !ok {
		t.Fatalf("late hold = %v, %v", ok, err)
	}
	// So does one whose record is gone.
	gone := late
	gone.ID = "agone"
	if ok, err := s.Hold(t.Context(), Global, gone); err != nil || !ok {
		t.Fatalf("orphan hold = %v, %v", ok, err)
	}
	if got, want := sweep(t, l), (Swept{Settled: 1, Orphans: 1}); got != want {
		t.Errorf("sweep = %+v, want %+v", got, want)
	}
	wantAmounts(t, s, Global, 13, 20)
}

// A sweep reads the holders in pages, and settles and prunes them all.
func testManyHolders(t *testing.T, s rig) {
	const n = 2*holderPage + 1
	l := newLedger(t, s, Options{})
	on := time.Now().AddDate(0, 0, -20)
	a := Attempt{ID: "a1", State: Closed, At: on, Due: time.Now().Add(time.Hour), Windows: WindowsAt(on, time.UTC), Held: 5, Amount: 3}
	for i := range n {
		a.Holders = append(a.Holders, Key(fmt.Sprintf("%04d", i)))
	}
	s.put(t, a)
	each := func(do func(HolderID) error) {
		t.Helper()
		var wg sync.WaitGroup
		errs := make([]error, n)
		for part := range 16 {
			wg.Go(func() {
				for i := part; i < n; i += 16 {
					errs[i] = do(a.Holders[i])
				}
			})
		}
		wg.Wait()
		if err := errors.Join(errs...); err != nil {
			t.Fatal(err)
		}
	}
	each(func(h HolderID) error { return s.Configure(t.Context(), h, 0, Settings{}) })
	each(func(h HolderID) error {
		if ok, err := s.Hold(t.Context(), h, a); err != nil || !ok {
			return fmt.Errorf("hold on %s = %v, %w", h, ok, err)
		}
		return nil
	})
	page, err := s.Holding(t.Context(), a.Holders[6], 3)
	if err != nil || len(page) != 3 {
		t.Fatalf("a page of three = %d holders, %v", len(page), err)
	}
	for i, h := range page {
		if h.ID != a.Holders[7+i] || len(h.Holds) != 1 {
			t.Errorf("holder %d after %s = %s with %d holds", i, a.Holders[6], h.ID, len(h.Holds))
		}
	}
	got := sweep(t, l)
	if want := (Swept{Settled: n, Pruned: n}); got != want {
		t.Errorf("sweep = %+v, want %+v", got, want)
	}
	each(func(h HolderID) error {
		found, err := s.Holders(t.Context(), []HolderID{h})
		w := found[h].Windows
		if _, day := w[a.Windows[0].Key]; err == nil && (day || w["t"].Spent != 3 || w["t"].Held != 0) {
			return fmt.Errorf("%s counts %+v", h, w)
		}
		return err
	})
}

func testRetention(t *testing.T, s rig) {
	configure(t, s, map[HolderID]Settings{Global: {}})
	l := newLedger(t, s, Options{})
	now := time.Now()
	old := Attempt{ID: "aold", State: Closed, At: now.AddDate(0, 0, -91), Due: now.Add(-time.Hour), Holders: []HolderID{Global}, Windows: WindowsAt(now, time.UTC), Held: 10, Amount: 7}
	held, recent := old, old
	held.ID, recent.ID, recent.Due = "aheld", "arecent", now.Add(time.Hour)
	for _, a := range []Attempt{old, held, recent} {
		s.put(t, a)
	}
	if ok, err := s.Hold(t.Context(), Global, held); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if err := s.Remove(t.Context(), admit(t, l, Call{Holders: []HolderID{Global}}).ID); err != nil {
		t.Fatal(err)
	}
	if got, want := sweep(t, l), (Swept{Settled: 1, Removed: 1}); got != want {
		t.Errorf("sweep = %+v, want %+v: a record goes once nothing holds it", got, want)
	}
	if got, want := sweep(t, l), (Swept{Removed: 1}); got != want {
		t.Errorf("next sweep = %+v, want %+v", got, want)
	}
	if left := s.all(t); len(left) != 2 {
		t.Errorf("%d records left, want the recent one and the one whose call runs", len(left))
	}
	wantAmounts(t, s, Global, 7, 0)
}

func testPrune(t *testing.T, s rig) {
	configure(t, s, map[HolderID]Settings{Global: {Limits: map[Period]Micros{Day: 100}}})
	l := newLedger(t, s, Options{})
	now := time.Now()
	at := func(days int) Attempt {
		on := now.AddDate(0, 0, -days)
		return Attempt{ID: fmt.Sprintf("a%d", days), State: Closed, At: on, Due: now.Add(time.Hour), Holders: []HolderID{Global}, Windows: WindowsAt(on, time.UTC), Held: 100, Amount: 100}
	}
	days := []int{50, 45, 3}
	for _, d := range days {
		a := at(d)
		s.put(t, a)
		if ok, err := s.Hold(t.Context(), Global, a); err != nil || !ok {
			t.Fatalf("hold %d days ago = %v, %v", d, ok, err)
		}
	}
	// A window that still holds something stays, and so does its amount.
	if n, err := s.Prune(t.Context(), now.AddDate(0, 0, -7), now.AddDate(0, 0, -7)); err != nil || n != 0 {
		t.Fatalf("pruned %d holders whose windows are in use, %v", n, err)
	}
	got := sweep(t, l)
	if got.Settled != 3 || got.Pruned != 1 {
		t.Fatalf("sweep = %+v, want three holds settled and the old days, weeks and months removed", got)
	}
	h := holder(t, s, Global)
	for _, d := range days {
		w := at(d).Windows[0]
		if _, kept := h.Windows[w.Key]; kept != (d == 3) {
			t.Errorf("the day %d days ago is kept: %v", d, kept)
		}
	}
	if n := h.Windows["t"]; n.Spent != 300 {
		t.Errorf("the total is %d after the removal, want 300", n.Spent)
	}
	// The spent day is gone, and a clock that went back cannot spend it again.
	for _, d := range []int{50, 46, 45} {
		a := at(d)
		a.ID += "again"
		if ok, err := s.Hold(t.Context(), Global, a); err != nil || ok {
			t.Errorf("a hold on a removed window, %d days ago = %v, %v", d, ok, err)
		}
		if b := h.blocks(a); len(b) != 1 || b[0].Reason != ReasonWindowGone {
			t.Errorf("blocks %d days ago = %+v", d, b)
		}
	}
	// A recent window is not behind the cutoff.
	a := at(4)
	if ok, err := s.Hold(t.Context(), Global, a); err != nil || !ok {
		t.Errorf("a hold four days ago = %v, %v", ok, err)
	}
}

func testTopUpWindow(t *testing.T, s rig) {
	key := Key("k")
	configure(t, s, map[HolderID]Settings{Global: {}, key: {Limits: map[Period]Micros{Total: 100, Month: 100}}})
	l := newLedger(t, s, Options{})
	call := func(held Micros) Call { return Call{Holders: []HolderID{Global, key}, Held: held} }
	if err := l.Settle(t.Context(), admit(t, l, call(100)), Outcome{Amount: 100}); err != nil {
		t.Fatal(err)
	}
	old := time.Now().AddDate(0, 0, -8)
	for _, w := range []Window{
		{Period: Total, Key: "t", End: old}, {Period: Day, Key: "t", End: old}, {Period: Month, Key: "m202612"},
		{Period: Total, Key: "m202612"}, {Period: "year", Key: "y2026", End: old}, {},
	} {
		if err := s.TopUp(t.Context(), key, holder(t, s, key).Rev, w, 0); err == nil || errors.Is(err, ErrConflict) {
			t.Errorf("a top-up of %+v was taken", w)
		}
	}
	sweep(t, l)
	if len(refusal(t, l, call(1))) != 2 {
		t.Error("the total and the month no longer both refuse")
	}
	for _, p := range []Period{Total, Month} {
		for _, w := range WindowsAt(time.Now(), time.UTC) {
			if w.Period != p {
				continue
			}
			if err := l.TopUp(t.Context(), key, holder(t, s, key).Rev, p, w.Key+"0", 30); !errors.Is(err, ErrWindowOver) {
				t.Errorf("a top-up of another %s = %v", p, err)
			}
			if err := l.TopUp(t.Context(), key, holder(t, s, key).Rev, p, w.Key, 30); err != nil {
				t.Fatal(err)
			}
		}
	}
	admit(t, l, call(30))
	refusal(t, l, call(1))
	if err := l.TopUp(t.Context(), key, holder(t, s, key).Rev, "year", "y2026", 1); err == nil {
		t.Error("a top-up of an unknown period was taken")
	}
	if err := l.TopUp(t.Context(), Key("unknown"), 0, Total, "t", 1); !errors.Is(err, ErrNoHolder) {
		t.Errorf("a top-up of an unknown holder = %v", err)
	}
}

// A hold may enter a window between the reading that finds it empty and the
// write that removes it.
func testPruneRacesAHold(t *testing.T, s rig) {
	before := time.Now().AddDate(0, 0, -7)
	kept, removed, lost := raceARemoval(t, s, "real", func(HolderID) error {
		_, err := s.Prune(t.Context(), before, before)
		return err
	})
	t.Logf("the hold came first %d times, the removal %d", kept, removed)
	if lost {
		t.Error("the window of a hold was removed")
	}
	if kept == 0 || removed == 0 {
		t.Errorf("one order never happened: hold first %d times, removal first %d", kept, removed)
	}
	// The control removes what it read, whatever happened since.
	if _, _, lost = raceARemoval(t, s, "control", func(id HolderID) error {
		found, err := s.Holders(t.Context(), []HolderID{id})
		if err != nil {
			return err
		}
		keys, cutoff := found[id].prunable(before)
		time.Sleep(time.Millisecond)
		return s.drop(t.Context(), id, keys, cutoff)
	}); !lost {
		t.Error("the control that reads then removes lost no hold: the race is not exercised")
	}
}

// raceARemoval starts a hold and a removal together, many times, until a hold
// loses its window. Whichever came first starts later in the next round, so
// both orders happen, however slow the store is.
func raceARemoval(t *testing.T, s rig, name string, remove func(HolderID) error) (kept, removed int, lost bool) {
	t.Helper()
	const first = 50 * time.Microsecond
	on := time.Now().AddDate(0, 0, -20)
	a := Attempt{State: Closed, At: on, Windows: WindowsAt(on, time.UTC), Held: 5}
	var wait, step time.Duration = 0, first // wait delays the hold, or the removal when negative
	last := false
	for round := range 200 {
		id := Key(fmt.Sprintf("%s%d", name, round))
		configure(t, s, map[HolderID]Settings{id: {}})
		topUp(t, s, id, a.Windows[0], 1)
		a.ID = fmt.Sprintf("%s%d", name, round)
		var held bool
		var holdErr, removeErr error
		var wg sync.WaitGroup
		wg.Go(func() { time.Sleep(-wait); removeErr = remove(id) })
		wg.Go(func() { time.Sleep(wait); held, holdErr = s.Hold(t.Context(), id, a) })
		wg.Wait()
		if err := errors.Join(holdErr, removeErr); err != nil {
			t.Fatal(err)
		}
		if held && holder(t, s, id).Windows[a.Windows[0].Key].Held != a.Held {
			return kept, removed, true
		}
		if held == last {
			step *= 2
		} else {
			step = first
		}
		last = held
		if !held {
			removed++
			wait -= step
			continue
		}
		kept++
		wait += step
		// The next rounds look at their own holder only.
		if _, err := s.Settle(t.Context(), id, a.ID, a.hold(), 0); err != nil {
			t.Fatal(err)
		}
	}
	return kept, removed, false
}

func testSettingsDuringABurst(t *testing.T, s rig) {
	key := Key("k")
	hs := []HolderID{Global, key}
	configure(t, s, map[HolderID]Settings{Global: {}, key: {}})
	l := newLedger(t, s, Options{})
	for name, decide := range map[string]func(){
		"a pause":         func() { stop(t, s, key, StopPaused) },
		"a departure":     func() { stop(t, s, key, StopRemoved) },
		"a lowered limit": func() { configure(t, s, map[HolderID]Settings{key: {Limits: map[Period]Micros{Total: 1}}}) },
	} {
		configure(t, s, map[HolderID]Settings{key: {}})
		for why := range holder(t, s, key).Stops {
			if err := s.Lift(t.Context(), key, holder(t, s, key).Rev, why); err != nil {
				t.Fatal(err)
			}
		}
		var applied atomic.Bool
		var late, before atomic.Int64
		var wg sync.WaitGroup
		stop := make(chan struct{})
		for range 16 {
			wg.Go(func() {
				for {
					select {
					case <-stop:
						return
					default:
					}
					after := applied.Load()
					a, err := l.Admit(t.Context(), Call{Holders: hs, Held: 5})
					if err != nil {
						continue
					}
					if after {
						late.Add(1)
					} else {
						before.Add(1)
					}
					_ = l.Settle(t.Context(), a, Outcome{Amount: 5})
				}
			})
		}
		for before.Load() < 20 {
			time.Sleep(time.Millisecond)
		}
		decide()
		applied.Store(true)
		time.Sleep(100 * time.Millisecond)
		close(stop)
		wg.Wait()
		if late.Load() > 0 {
			t.Errorf("%s: %d calls that began after it were admitted", name, late.Load())
		}
	}
}

func testConcurrency(t *testing.T, s rig) {
	const limit = 1000
	race := func(s Store, id HolderID) Micros {
		configure(t, s, map[HolderID]Settings{Global: {}, id: {Limits: map[Period]Micros{Total: limit}}})
		l := newLedger(t, s, Options{})
		var wg sync.WaitGroup
		for range 32 {
			wg.Go(func() {
				for range 10 {
					_, _ = l.Admit(t.Context(), Call{Holders: []HolderID{Global, id}, Held: 7})
				}
			})
		}
		wg.Wait()
		_, held := amounts(t, s, id)
		return held
	}
	if held := race(s, Key("k")); held != limit/7*7 {
		t.Errorf("concurrent calls hold %d, want the %d that fit under %d", held, limit/7*7, limit)
	}
	for i := range 50 {
		if race(readThenWrite{s}, Key(fmt.Sprintf("control%d", i))) > limit {
			return
		}
	}
	t.Error("the control that reads then writes never passed the limit: the race is not exercised")
}

// readThenWrite is the control of the conditional hold.
type readThenWrite struct{ rig }

func (s readThenWrite) Hold(ctx context.Context, h HolderID, a Attempt) (bool, error) {
	found, err := s.Holders(ctx, []HolderID{h})
	if err != nil || len(found[h].blocks(a)) > 0 {
		return false, err
	}
	time.Sleep(time.Millisecond)
	return s.place(ctx, h, a)
}

// The controls of the settlement protocol, each without one of its guards.
type (
	noFence     struct{ rig } // a call leaves even if its attempt was closed
	noWalk      struct{ rig } // sweeps ignore the holds
	blindSettle struct{ rig } // a settlement counts even if the hold is gone
)

func (s noFence) Move(ctx context.Context, id string, m Move, from ...State) (bool, error) {
	if m.To == Sent {
		return s.force(ctx, id, m)
	}
	return s.rig.Move(ctx, id, m, from...)
}

func (s noWalk) Holding(context.Context, HolderID, int) ([]Holder, error) { return nil, nil }

func (s blindSettle) Settle(ctx context.Context, h HolderID, id string, hold Hold, amount Micros) (bool, error) {
	return s.replace(ctx, h, id, hold, amount)
}

func testChaos(t *testing.T, s rig) {
	// A limit that is reached hides most of the settlements, so one run has none.
	for name, limit := range map[string]Micros{"unlimited": MaxLimit, "limited": 2000} {
		// On a store slower than the deadlines, every call is late and nothing
		// is tested: the run starts again at half the pace.
		for pace := time.Duration(1); ; pace *= 2 {
			got := chaos(t, s, fmt.Sprint(name, pace), limit, 1500*time.Millisecond, pace, 30*time.Second)
			// The controls share the global holder, so only these runs look at it.
			var all Micros
			for _, a := range s.all(t) {
				all += a.Amount
			}
			wantAmounts(t, s, Global, all, 0)
			t.Logf("%s, pace 1/%d: %+v", name, pace, got)
			if got.over+got.uncounted+got.wrong+got.stuck > 0 {
				t.Errorf("%s: the protocol broke: %+v", name, got)
			}
			if got.sent > 0 && got.dead > 0 && (got.full > 0) == (name == "limited") {
				break
			}
			if pace == 16 {
				t.Errorf("%s: no run reached what it tests: %+v", name, got)
				break
			}
		}
	}
	for _, c := range []struct {
		name   string
		store  rig
		broken func(damage) bool
	}{
		{"no fence", noFence{s}, func(d damage) bool { return d.wrong > 0 }},
		{"no walk", noWalk{s}, func(d damage) bool { return d.stuck > 0 }},
		{"blind settlement", blindSettle{s}, func(d damage) bool { return d.wrong > 0 }},
	} {
		var got damage
		for i := range 12 {
			if got = chaos(t, c.store, fmt.Sprintf("%s %d", c.name, i), MaxLimit, 500*time.Millisecond, 1<<(i/3), 3*time.Second); c.broken(got) {
				break
			}
		}
		if !c.broken(got) {
			t.Errorf("control %q did not break: %+v", c.name, got)
		}
	}
}

// damage is what a run of chaos found.
type damage struct {
	sent, full, late, dead int // calls sent, refused by a limit, too slow, on a dead pod
	over                   int // a limit was passed
	uncounted              int // the bill was above what was counted
	wrong                  int // holders that differ from their records
	stuck                  int // holders that still hold something
}

var errDead = errors.New("the pod is dead")

// pod is the store seen by one replica during one call. At any write the
// replica may die, stall past every deadline, or lose the answer.
type pod struct {
	rig
	pace time.Duration
	dead atomic.Bool
}

const (
	chaosOpen  = 200 * time.Millisecond
	chaosCall  = 250 * time.Millisecond
	chaosStall = 700 * time.Millisecond
)

func (p *pod) write(do func() (bool, error)) (bool, error) {
	trouble := func() error {
		switch n := rand.IntN(200); {
		case n < 2:
			p.dead.Store(true)
		case n < 4:
			time.Sleep(p.pace * chaosStall)
		case n < 6:
			return errors.New("the answer was lost")
		}
		return nil
	}
	_ = trouble()
	if p.dead.Load() {
		return false, errDead
	}
	ok, err := do()
	if lost := trouble(); lost != nil || p.dead.Load() {
		return false, errors.Join(errDead, lost)
	}
	return ok, err
}

func (p *pod) Insert(ctx context.Context, a Attempt) error {
	_, err := p.write(func() (bool, error) { return true, p.rig.Insert(ctx, a) })
	return err
}

func (p *pod) Hold(ctx context.Context, h HolderID, a Attempt) (bool, error) {
	return p.write(func() (bool, error) { return p.rig.Hold(ctx, h, a) })
}

func (p *pod) Move(ctx context.Context, id string, m Move, from ...State) (bool, error) {
	return p.write(func() (bool, error) { return p.rig.Move(ctx, id, m, from...) })
}

func (p *pod) Settle(ctx context.Context, h HolderID, id string, hold Hold, amount Micros) (bool, error) {
	return p.write(func() (bool, error) { return p.rig.Settle(ctx, h, id, hold, amount) })
}

// chaos runs calls through failing pods while two replicas sweep, then lets
// the sweeps finish, for drain at most, and compares every holder with the
// records. run names the holders, so one store serves several runs; pace
// multiplies every delay.
func chaos(t *testing.T, s rig, run string, limit Micros, long, pace, drain time.Duration) damage {
	t.Helper()
	name := func(id string) string { return run + id }
	team := Team(name("t"))
	configure(t, s, map[HolderID]Settings{Global: {}, team: {Limits: map[Period]Micros{Total: limit}}})
	keys := make([]HolderID, 20)
	for i := range keys {
		keys[i] = Key(name(fmt.Sprint(i)))
		configure(t, s, map[HolderID]Settings{keys[i]: {}})
	}
	opt := Options{OpenFor: pace * chaosOpen, CallFor: pace * chaosCall}
	var d damage
	var mu sync.Mutex
	var billed atomic.Int64
	var calls, others sync.WaitGroup
	stop := make(chan struct{})
	every := func(pause time.Duration, do func()) {
		others.Go(func() {
			for {
				select {
				case <-stop:
					return
				case <-time.After(pause):
					do()
				}
			}
		})
	}
	for range 2 {
		l := newLedger(t, s, opt)
		every(20*time.Millisecond, func() { _, _ = l.Sweep(context.Background()) })
	}
	every(2*time.Millisecond, func() {
		// The bill is read first: what it holds that the holder does not count
		// is a real gap.
		bill := billed.Load()
		found, err := s.Holders(context.Background(), []HolderID{team})
		if err != nil {
			return
		}
		n := found[team].Windows["t"]
		mu.Lock()
		defer mu.Unlock()
		if n.Spent+n.Held > limit {
			d.over++
		}
		if bill > int64(n.Spent+n.Held) {
			d.uncounted++
		}
	})
	end := time.Now().Add(pace * long)
	for range 32 {
		calls.Go(func() {
			for time.Now().Before(end) {
				p := &pod{rig: s, pace: pace}
				l := newLedger(t, p, opt)
				a, err := l.Admit(context.Background(), Call{Holders: []HolderID{Global, team, keys[rand.IntN(len(keys))]}, Held: Micros(1 + rand.IntN(100))})
				var full *Refusal
				mu.Lock()
				switch {
				case err == nil:
					d.sent++
				case errors.Is(err, errDead):
					d.dead++
				case errors.As(err, &full):
					d.full++
				default:
					d.late++
				}
				mu.Unlock()
				if err != nil {
					continue
				}
				cost := rand.N(a.Held + 1)
				billed.Add(int64(cost))
				_ = l.Settle(context.Background(), a, Outcome{Amount: cost})
			}
		})
	}
	calls.Wait()
	close(stop)
	others.Wait()

	l := newLedger(t, s, opt)
	records := map[HolderID]Micros{}
	for deadline := time.Now().Add(drain); ; time.Sleep(20 * time.Millisecond) {
		_, _ = l.Sweep(context.Background())
		pending := 0
		clear(records)
		for _, a := range s.all(t) {
			if a.State != Closed {
				pending++
			}
			for _, h := range a.Holders {
				records[h] += a.Amount
			}
		}
		holding, err := s.Holding(context.Background(), "", 1)
		if err == nil && pending+len(holding) == 0 {
			break
		}
		if time.Now().After(deadline) {
			d.stuck++
			break
		}
	}
	for _, h := range append(keys, team) {
		spent, held := amounts(t, s, h)
		if spent != records[h] {
			d.wrong++
		}
		if held != 0 {
			d.stuck++
		}
	}
	if spent, _ := amounts(t, s, team); billed.Load() > int64(spent) {
		d.uncounted++
	}
	return d
}
