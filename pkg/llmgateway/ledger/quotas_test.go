package ledger

import (
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// callAt is an attempt of kind k at t, as Admit makes it after it read h.
func callAt(t time.Time, k Kind, h ...Holder) Attempt {
	a := Attempt{ID: newID(), Kind: k, Model: "m", At: t, Windows: WindowsAt(t, time.UTC), tallies: tallies(k, t, time.UTC), counts: map[HolderID][]tally{}}
	for _, h := range h {
		a.Holders = append(a.Holders, h.ID)
		a.counts[h.ID] = h.counted(a)
	}
	return a
}

func testQuotas(t *testing.T, s rig) {
	l := newLedger(t, s, Options{})
	configure(t, s, map[HolderID]Settings{
		Global:     {},
		Team("t"):  {Quotas: map[Quota]int64{SearchesPerDay: 3}},
		Key("one"): {Quotas: map[Quota]int64{SearchesPerDay: 2}},
		Key("two"): {},
	})
	search := func(key string) Call {
		return Call{Holders: []HolderID{Global, Team("t"), Key(key)}, Model: "web-search", Kind: KindSearch}
	}
	first := admit(t, l, search("one"))
	if first.Kind != KindSearch {
		t.Errorf("the attempt is of kind %q", first.Kind)
	}
	// What a search found, or that it failed, gives nothing back.
	for _, a := range []Attempt{first, admit(t, l, search("one"))} {
		if err := l.Settle(t.Context(), a, Outcome{Status: 502}); err != nil {
			t.Fatal(err)
		}
	}
	b := refusal(t, l, search("one"))
	if len(b) != 1 || b[0].Holder != Key("one") || b[0].Reason != ReasonQuota || b[0].Quota != SearchesPerDay || b[0].Most != 2 || b[0].Made != 2 || !b[0].ResetsAt.After(time.Now()) {
		t.Errorf("blocks = %+v", b)
	}
	// A completion is no search.
	admit(t, l, Call{Holders: []HolderID{Global, Team("t"), Key("one")}, Model: "m"})
	// The team counts the searches of all its keys.
	admit(t, l, search("two"))
	if b := refusal(t, l, search("two")); len(b) != 1 || b[0].Holder != Team("t") || b[0].Made != 3 {
		t.Errorf("blocks = %+v", b)
	}
	// Nobody counts for a quota they do not have.
	for id, want := range map[HolderID]int{Global: 0, Key("two"): 0, Key("one"): 1, Team("t"): 1} {
		if h := holder(t, s, id); len(h.Counts) != want {
			t.Errorf("%s has the counts %+v, want %d", id, h.Counts, want)
		}
	}
	accounts, err := l.Accounts(t.Context(), Team("t"), Global)
	if err != nil {
		t.Fatal(err)
	}
	if p := accounts[Team("t")].Paces; len(p) != 1 || p[0].Quota != SearchesPerDay || p[0].Made != 3 || len(accounts[Global].Paces) != 0 {
		t.Errorf("paces = %+v and %+v", p, accounts[Global].Paces)
	}
	// Zero admits none, and a higher quota admits again at once.
	for most, ok := range map[int64]bool{0: false, 4: true} {
		configure(t, s, map[HolderID]Settings{Team("t"): {Quotas: map[Quota]int64{SearchesPerDay: most}}})
		if _, err := l.Admit(t.Context(), search("two")); (err == nil) != ok {
			t.Errorf("with %d searches a day: %v", most, err)
		}
	}
}

// Each minute has its own count, and each day its own searches.
func testQuotaWindows(t *testing.T, s rig) {
	configure(t, s, map[HolderID]Settings{Global: {Quotas: map[Quota]int64{CallsPerMinute: 2, SearchesPerDay: 3}}})
	noon := time.Date(2027, 3, 1, 12, 0, 59, 999e6, time.UTC)
	take := func(at time.Time, k Kind, want bool) {
		t.Helper()
		if ok, err := s.Hold(t.Context(), Global, callAt(at, k, holder(t, s, Global))); err != nil || ok != want {
			t.Errorf("a call of kind %q at %s = %v, %v, want %v", k, at, ok, err, want)
		}
	}
	take(noon, KindSearch, true)
	take(noon, "", true)
	take(noon, "", false)
	take(noon.Add(time.Millisecond), KindSearch, true)
	take(noon.Add(time.Millisecond), KindSearch, true)
	take(noon.Add(time.Minute), KindSearch, false) // the minute's two, then the day's three
	take(noon.Add(time.Minute+time.Millisecond), KindSearch, false)
	take(noon.Add(time.Minute+time.Millisecond), "", true)
	take(noon.Add(12*time.Hour), KindSearch, true)
}

// A call is judged by the quotas its holder was read with. One that was set since
// does not know it, and one that is gone refuses it: the next call reads them.
func testQuotaChangesMeanwhile(t *testing.T, s rig) {
	configure(t, s, map[HolderID]Settings{Global: {}})
	quotas := Settings{Quotas: map[Quota]int64{SearchesPerDay: 9}}
	for i, next := range []Settings{quotas, {}} {
		late := callAt(time.Now(), KindSearch, holder(t, s, Global))
		configure(t, s, map[HolderID]Settings{Global: next})
		for _, c := range []struct {
			a    Attempt
			want bool
		}{{late, i == 0}, {callAt(time.Now(), KindSearch, holder(t, s, Global)), true}} {
			if ok, err := s.Hold(t.Context(), Global, c.a); err != nil || ok != c.want {
				t.Errorf("with %+v: held = %v, %v, want %v", next, ok, err, c.want)
			}
		}
	}
	if n := holder(t, s, Global).Counts["s"+WindowsAt(time.Now(), time.UTC)[0].Key].N; n != 1 {
		t.Errorf("%d searches are counted, want the one that was held under the quota", n)
	}
}

func testQuotaPrune(t *testing.T, s rig) {
	configure(t, s, map[HolderID]Settings{Global: {Quotas: map[Quota]int64{CallsPerMinute: 1, SearchesPerDay: 1}}, Key("k"): {}})
	now := time.Date(2027, 3, 2, 0, 0, 0, 0, time.UTC) // a minute and a day end
	for _, at := range []time.Time{now.Add(-time.Minute), now} {
		if ok, err := s.Hold(t.Context(), Global, callAt(at, KindSearch, holder(t, s, Global))); err != nil || !ok {
			t.Fatalf("hold = %v, %v", ok, err)
		}
	}
	// The windows stay: the holds are in use, and they ended too recently.
	if n, err := s.Prune(t.Context(), now.AddDate(0, 0, -7), now); err != nil || n != 1 {
		t.Errorf("Prune = %d, %v, want one holder", n, err)
	}
	h := holder(t, s, Global)
	var keys []string
	for k := range h.Counts {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	if want := []string{"cm202703020000", "sd20270302"}; !slices.Equal(keys, want) {
		t.Errorf("the counts %v are left, want %v", keys, want)
	}
	if len(h.Windows) == 0 || !h.Cutoff.IsZero() {
		t.Errorf("the removal of counts touched the amounts: %+v, cutoff %s", h.Windows, h.Cutoff)
	}
	if n, err := s.Prune(t.Context(), now.AddDate(0, 0, -7), now); err != nil || n != 0 {
		t.Errorf("Prune again = %d, %v", n, err)
	}
}

// A sweep leaves the counts of the last minutes: a clock may go back a little.
func testQuotaSweep(t *testing.T, s rig) {
	configure(t, s, map[HolderID]Settings{Global: {Quotas: map[Quota]int64{CallsPerMinute: 1}}})
	recent, old := time.Now().Add(-5*time.Minute), time.Now().Add(-15*time.Minute)
	for _, at := range []time.Time{recent, old} {
		if ok, err := s.Hold(t.Context(), Global, callAt(at, "", holder(t, s, Global))); err != nil || !ok {
			t.Fatalf("hold = %v, %v", ok, err)
		}
	}
	if got := sweep(t, newLedger(t, s, Options{})); got.Pruned != 1 {
		t.Errorf("sweep = %+v, want one holder", got)
	}
	counts := holder(t, s, Global).Counts
	if _, ok := counts[tallies("", recent, time.UTC)[0].key]; !ok || len(counts) != 1 {
		t.Errorf("the counts %+v are left, want that of %s", counts, recent)
	}
}

// Calls at the same time never pass a quota together.
func testQuotaBurst(t *testing.T, s rig) {
	l := newLedger(t, s, Options{})
	configure(t, s, map[HolderID]Settings{Global: {}, Key("k"): {Quotas: map[Quota]int64{SearchesPerDay: 7}}})
	var made atomic.Int64
	var wg sync.WaitGroup
	for range 40 {
		wg.Go(func() {
			_, err := l.Admit(t.Context(), Call{Holders: []HolderID{Global, Key("k")}, Kind: KindSearch, Model: "web-search"})
			var r *Refusal
			switch {
			case err == nil:
				made.Add(1)
			case !errors.As(err, &r):
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if n := holder(t, s, Key("k")).Counts["s"+WindowsAt(time.Now(), time.UTC)[0].Key].N; made.Load() != 7 || n != 7 {
		t.Errorf("%d searches left and %d are counted, want 7", made.Load(), n)
	}
}

func TestQuotasOutOfBoundsAreRefused(t *testing.T) {
	for _, s := range []Settings{
		{Quotas: map[Quota]int64{"calls_hour": 1}}, {Quotas: map[Quota]int64{CallsPerMinute: -1}},
		{Quotas: map[Quota]int64{CallsPerMinute: MaxQuota + 1}}, {MemberQuotas: map[Quota]int64{SearchesPerDay: -1}},
	} {
		if err := s.Validate(); err == nil {
			t.Errorf("%+v is accepted", s)
		}
	}
	if err := (Settings{Quotas: map[Quota]int64{CallsPerMinute: 0, SearchesPerDay: MaxQuota}}).Validate(); err != nil {
		t.Error(err)
	}
}

func TestARefusalSaysItsQuota(t *testing.T) {
	r := &Refusal{Blocks: []Block{{Holder: Key("k"), Reason: ReasonQuota, Quota: CallsPerMinute, Most: 5, Made: 5}}}
	if !strings.Contains(r.Error(), "calls_minute, 5 made of 5") {
		t.Error(r)
	}
}

// Every quota has a tally, or paces would forget it.
func TestEveryQuotaIsCounted(t *testing.T) {
	var got []Quota
	for _, at := range tallies(KindSearch, time.Now(), time.UTC) {
		got = append(got, at.quota)
	}
	if !slices.Equal(got, Quotas) {
		t.Errorf("tallies of %v, want %v", got, Quotas)
	}
}
