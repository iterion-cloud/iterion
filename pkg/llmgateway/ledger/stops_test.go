package ledger

import (
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func lift(t *testing.T, s Store, id HolderID, why Stop) {
	t.Helper()
	if err := s.Lift(t.Context(), id, holder(t, s, id).Rev, why); err != nil {
		t.Fatal(err)
	}
}

func testOwnHolder(t *testing.T, s rig) {
	key := Key("k")
	set := Settings{Limits: map[Period]Micros{Total: 100}, Models: []string{"m"}}
	configure(t, s, map[HolderID]Settings{Global: {}, key: set})
	l := newLedger(t, s, Options{})
	a := admit(t, l, Call{Holders: []HolderID{Global, key}, Model: "m", Held: 1})
	stop(t, s, key, StopPaused)
	want := holder(t, s, key)
	want.Settings = Settings{Limits: map[Period]Micros{Total: 100}, Models: []string{"m"}} // shared with nobody
	spoil := func(h Holder) {
		h.Limits[Total], h.Models[0] = 0, "x"
		clear(h.Windows)
		clear(h.Stops)
		for _, hold := range h.Holds {
			hold.Windows[0] = "wrong"
		}
		clear(h.Holds)
	}
	set.Limits[Total], set.Models[0] = 0, "x"
	spoil(holder(t, s, key))
	page, err := s.HoldersFrom(t.Context(), "key:", "", 1)
	if err != nil || len(page) != 1 {
		t.Fatalf("%+v, %v", page, err)
	}
	spoil(page[0])
	holding, err := s.Holding(t.Context(), Global, 1)
	if err != nil || len(holding) != 1 || holding[0].ID != key {
		t.Fatalf("%+v, %v", holding, err)
	}
	holding[0].Holds[a.ID].Windows[0] = "wrong"
	if holding, err = s.Holding(t.Context(), Global, 1); err != nil || !reflect.DeepEqual(holding[0].Holds, map[string]Hold{a.ID: a.hold()}) {
		t.Errorf("its holds are now %+v (%v)", holding, err)
	}
	if got := holder(t, s, key); !reflect.DeepEqual(got, want) {
		t.Errorf("the holder is now %+v\nwant %+v", got, want)
	}
}

func testStops(t *testing.T, s rig) {
	every := append(slices.Clone(Stops), Ending("e1"), Ending("e2"))
	key := Key("k")
	configure(t, s, map[HolderID]Settings{Global: {}, key: {Limits: map[Period]Micros{Total: 100}}})
	l := newLedger(t, s, Options{})
	call := Call{Holders: []HolderID{Global, key}, Held: 1}
	refuses := func(want Reason) {
		t.Helper()
		if b := refusal(t, l, call); len(b) != 1 || b[0].Holder != key || b[0].Reason != want {
			t.Errorf("with %v, blocks = %+v, want %s", slices.Sorted(maps.Keys(holder(t, s, key).Stops)), b, want)
		}
	}
	for _, why := range every {
		stop(t, s, key, why)
		want := ReasonClosed
		if why == StopPaused {
			want = ReasonPaused
		}
		refuses(want)
		if m := holder(t, s, key).Stops[why]; m.By != "root" || time.Since(m.At) > time.Minute {
			t.Errorf("%s was put by %+v", why, m)
		}
		lift(t, s, key, why)
		admit(t, l, call)
	}
	// Two events do not hide each other, and lifting one leaves the other.
	for _, why := range every {
		stop(t, s, key, why)
	}
	for i, why := range every {
		if refuses(ReasonClosed); i == len(every)-1 {
			break
		}
		lift(t, s, key, why)
	}
	// What a stop leaves alone: the settings and the amounts.
	if h := holder(t, s, key); h.Limits[Total] != 100 || h.Windows["t"].Held != Micros(len(every)) {
		t.Errorf("the holder after its stops: %+v", h)
	}
	// Settings do not lift a stop.
	configure(t, s, map[HolderID]Settings{key: {}})
	refuses(ReasonClosed)
	for _, bad := range []Stop{"", "holiday", StopUnset, "ending", Ending(""), Ending("a.b"), Ending("$a"), Ending("A")} {
		if err := s.Stop(t.Context(), key, bad, Mark{}); err == nil {
			t.Errorf("the stop %q was put", bad)
		}
		if err := s.Lift(t.Context(), key, holder(t, s, key).Rev, bad); err == nil || errors.Is(err, ErrConflict) {
			t.Errorf("the stop %q was lifted: %v", bad, err)
		}
	}
}

// An organization that never had access is suspended, then active again: it has
// no budget, and must not receive an unlimited one.
func testStopCreates(t *testing.T, s rig) {
	org := Org("o")
	configure(t, s, map[HolderID]Settings{Global: {}})
	l := newLedger(t, s, Options{})
	call := Call{Holders: []HolderID{Global, org}, Held: 1}
	stop(t, s, org, StopInactive)
	if b := refusal(t, l, call); b[0].Reason != ReasonClosed {
		t.Errorf("blocks of a closed holder = %+v", b)
	}
	lift(t, s, org, StopInactive)
	if b := refusal(t, l, call); b[0].Reason != ReasonMissing {
		t.Errorf("blocks of a holder nobody opened = %+v", b)
	}
	accounts, err := l.Accounts(t.Context(), org)
	if err != nil || accounts[org].Opened() || accounts[org].Closed() {
		t.Errorf("the account of a holder nobody opened = %+v, %v", accounts[org], err)
	}
	// Whoever saw no holder does not open one that was closed since.
	if err := s.Configure(t.Context(), org, 0, Settings{}); !errors.Is(err, ErrConflict) {
		t.Errorf("creating a holder that exists = %v", err)
	}
	topUp(t, s, org, WindowsAt(time.Now(), time.UTC)[0], 5)
	refusal(t, l, call)
	configure(t, s, map[HolderID]Settings{org: {Limits: map[Period]Micros{Total: 1}}})
	if err := l.Settle(t.Context(), admit(t, l, call), Outcome{Amount: 1}); err != nil {
		t.Fatal(err)
	}
	if b := refusal(t, l, call); b[0].Reason != ReasonLimit {
		t.Errorf("blocks of an opened holder = %+v", b)
	}
}

func testConflicts(t *testing.T, s rig) {
	key := Key("k")
	configure(t, s, map[HolderID]Settings{Global: {}, key: {}})
	total := WindowsAt(time.Now(), time.UTC)[3]
	edits := map[string]func(rev int64) error{
		"a configuration": func(rev int64) error { return s.Configure(t.Context(), key, rev, Settings{}) },
		"a top-up":        func(rev int64) error { return s.TopUp(t.Context(), key, rev, total, 5) },
		"a lift":          func(rev int64) error { return s.Lift(t.Context(), key, rev, StopRemoved) },
	}
	for name, edit := range edits {
		for by, decide := range map[string]func(){
			"a stop":                   func() { stop(t, s, key, StopRemoved) },
			"the same stop, put again": func() { stop(t, s, key, StopRemoved) },
			"a lift":                   func() { lift(t, s, key, StopRemoved) },
			"settings":                 func() { configure(t, s, map[HolderID]Settings{key: {}}) },
			"a top-up":                 func() { topUp(t, s, key, total, 1) },
		} {
			read := holder(t, s, key)
			decide()
			now := holder(t, s, key)
			if now.Rev <= read.Rev {
				t.Errorf("%s left the revision at %d", by, now.Rev)
			}
			if err := edit(read.Rev); !errors.Is(err, ErrConflict) {
				t.Errorf("%s that did not see %s = %v", name, by, err)
			}
			if after := holder(t, s, key); after.Rev != now.Rev {
				t.Errorf("%s was refused and wrote", name)
			}
			if err := edit(now.Rev); err != nil {
				t.Errorf("%s that saw %s = %v", name, by, err)
			}
		}
		if err := edit(0); err == nil {
			t.Errorf("%s of a holder that exists passed as its creation", name)
		}
	}
	// A call is no decision: a busy holder can be edited.
	l := newLedger(t, s, Options{})
	lift(t, s, key, StopRemoved)
	read := holder(t, s, key)
	admit(t, l, Call{Holders: []HolderID{Global, key}, Held: 1})
	if err := s.Configure(t.Context(), key, read.Rev, Settings{}); err != nil {
		t.Errorf("an edit after a call = %v", err)
	}
}

func testConcurrentEdits(t *testing.T, s rig) {
	key := Key("k")
	configure(t, s, map[HolderID]Settings{key: {}})
	var done atomic.Int64
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			for range 10 {
				found, err := s.Holders(t.Context(), []HolderID{key})
				if err != nil {
					t.Error(err)
					return
				}
				err = s.Configure(t.Context(), key, found[key].Rev, Settings{Models: []string{fmt.Sprint(i)}})
				if err == nil {
					done.Add(1)
				} else if !errors.Is(err, ErrConflict) {
					t.Error(err)
				}
			}
		})
	}
	wg.Go(func() {
		time.Sleep(time.Millisecond)
		if err := s.Stop(t.Context(), key, StopRemoved, Mark{}); err != nil {
			t.Error(err)
		}
	})
	wg.Wait()
	h := holder(t, s, key)
	if h.Rev != 2+done.Load() { // its creation and the stop
		t.Errorf("revision %d after %d edits and a stop", h.Rev, done.Load())
	}
	if _, ok := h.Stops[StopRemoved]; !ok {
		t.Error("an edit in flight erased the stop")
	}
}

func testDrop(t *testing.T, s rig) {
	key := Key("k")
	configure(t, s, map[HolderID]Settings{Global: {}, key: {}})
	l := newLedger(t, s, Options{})
	drop := func(want bool) {
		t.Helper()
		if gone, err := s.Drop(t.Context(), key); err != nil || gone != want {
			t.Errorf("drop = %v, %v, want %v", gone, err, want)
		}
	}
	drop(false) // open: a call may come
	a := admit(t, l, Call{Holders: []HolderID{Global, key}, Held: 1})
	stop(t, s, key, StopInactive)
	drop(false) // a call runs
	if err := l.Settle(t.Context(), a, Outcome{Amount: 1}); err != nil {
		t.Fatal(err)
	}
	drop(true)
	drop(true) // again, after an answer that was lost
	refusal(t, l, Call{Holders: []HolderID{Global, key}, Held: 1})
}

func testHoldersFrom(t *testing.T, s rig) {
	all := []HolderID{Global, Member("t", "a"), Member("t", "b"), Member("t", "c"), Member("t2", "a"), Team("t"), Team("t2")}
	for _, id := range all {
		configure(t, s, map[HolderID]Settings{id: {Models: []string{"m"}}})
	}
	l := newLedger(t, s, Options{})
	admit(t, l, Call{Holders: []HolderID{Global, Member("t", "b")}, Model: "m", Held: 1})
	for _, limit := range []int{0, -1} {
		if page, err := s.HoldersFrom(t.Context(), "", "", limit); err == nil {
			t.Errorf("a page of %d is %d holders", limit, len(page))
		}
	}
	for prefix, want := range map[string][]HolderID{
		"member:t/": all[1:4], "member:": all[1:5], "team:": all[5:], "team:t": all[5:], "org:": nil, "": all,
	} {
		for _, size := range []int{1, 2, 100} {
			var got []HolderID
			for after := HolderID(""); ; {
				page, err := s.HoldersFrom(t.Context(), prefix, after, size)
				if err != nil {
					t.Fatal(err)
				}
				for _, h := range page {
					if got = append(got, h.ID); h.Rev == 0 || len(h.Models) != 1 || len(h.Holds) > 0 {
						t.Errorf("holder %+v", h)
					}
				}
				if len(page) < size {
					break
				}
				after = page[len(page)-1].ID
			}
			if !slices.Equal(got, want) {
				t.Errorf("%q by %d = %v, want %v", prefix, size, got, want)
			}
		}
	}
}

func testStopAt(t *testing.T, s rig) {
	ctx, key := t.Context(), Key("k")
	mark := Mark{At: time.Now().UTC().Truncate(time.Millisecond), By: "root"}
	conflict := func(rev int64) {
		t.Helper()
		before := holder(t, s, key)
		if err := s.StopAt(ctx, key, rev, StopRemoved, mark); !errors.Is(err, ErrConflict) {
			t.Errorf("at %d of %d: %v", rev, before.Rev, err)
		}
		if after := holder(t, s, key); !reflect.DeepEqual(after, before) {
			t.Errorf("at %d it changed %+v into %+v", rev, before, after)
		}
	}
	if err := s.StopAt(ctx, key, 3, StopRemoved, mark); !errors.Is(err, ErrConflict) {
		t.Errorf("a holder that does not exist: %v", err)
	}
	if err := s.StopAt(ctx, key, 0, StopRemoved, mark); err != nil {
		t.Fatal(err)
	}
	if h := holder(t, s, key); h.Rev != 1 || h.Stops[StopRemoved] != mark || len(h.Stops) != 2 || h.Opened() {
		t.Errorf("created %+v", h)
	}
	conflict(0)
	conflict(2)
	for i, why := range []Stop{StopRemoved, StopPaused, Ending("e1")} { // the first again
		if err := s.StopAt(ctx, key, int64(i+1), why, mark); err != nil {
			t.Fatal(err)
		}
	}
	if h := holder(t, s, key); h.Rev != 4 || len(h.Stops) != 4 {
		t.Errorf("after three more: %+v", h)
	}
	if err := s.StopAt(ctx, key, 4, "holiday", mark); err == nil || errors.Is(err, ErrConflict) {
		t.Errorf("an unknown stop: %v", err)
	}
}
