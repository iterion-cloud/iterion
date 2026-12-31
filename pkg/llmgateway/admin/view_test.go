package admin

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/llmgateway/catalog"
	"github.com/iterion-cloud/iterion/pkg/llmgateway/ledger"
)

// A budget says whether it lets a call leave, and why not in the words of its
// administrators: neither the id of an end under way, nor that a stop came before
// the budget was opened.
func TestTheStateOfABudget(t *testing.T) {
	at := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	for name, c := range map[string]struct {
		rev   int64
		stops []ledger.Stop
		state string
		says  string
	}{
		"nobody opened it":          {0, nil, StateUnopened, ""},
		"open":                      {3, nil, StateOpen, ""},
		"paused":                    {3, []ledger.Stop{ledger.StopPaused}, StatePaused, "paused"},
		"paused before it was open": {3, []ledger.Stop{ledger.StopPaused, ledger.StopUnset}, StateUnopened, "paused"},
		"only unset":                {3, []ledger.Stop{ledger.StopUnset}, StateUnopened, ""},
		"left":                      {3, []ledger.Stop{ledger.StopRemoved, ledger.StopPaused}, StateClosed, "paused removed"},
		"ends":                      {3, []ledger.Stop{ledger.Ending("a1"), ledger.Ending("a2")}, StateClosed, "ending ending"},
	} {
		h := ledger.Holder{ID: ledger.Team("t"), Rev: c.rev, Stops: map[ledger.Stop]ledger.Mark{}}
		for _, s := range c.stops {
			h.Stops[s] = ledger.Mark{At: at, By: "ann"}
		}
		v := BudgetOf(ledger.Account{Holder: h})
		var says []string
		for _, s := range v.Stops {
			says = append(says, s.Stop)
			if s.By != "ann" || !s.At.Equal(at) {
				t.Errorf("%s: %+v", name, s)
			}
		}
		if v.State != c.state || strings.Join(says, " ") != c.says || Audited(h)["state"] != c.state {
			t.Errorf("%s: %s because of %v, want %s because of %s", name, v.State, says, c.state, c.says)
		}
	}
}

func TestTheWindowsOfABudget(t *testing.T) {
	r := newRig(t)
	id := ledger.Org("o1")
	r.must(r.Decide(t.Context(), id, 1, func(s *ledger.Settings) {
		s.Limits, s.Models = map[ledger.Period]ledger.Micros{ledger.Day: 0, ledger.Total: 50}, []string{"m"}
	}))
	found, err := r.Books.Accounts(t.Context(), id)
	r.must(err)
	v := BudgetOf(found[id])
	if len(v.Limits) != 2 || len(v.Models) != 1 || len(v.Windows) != 4 {
		t.Fatalf("%+v", v)
	}
	for _, w := range v.Windows {
		limited, ends := w.Period == ledger.Day || w.Period == ledger.Total, w.Period != ledger.Total
		// A limit of zero is one: it admits only free calls.
		if (w.Limit != nil) != limited || (w.Available != nil) != limited || (w.ResetsAt != nil) != ends || w.Window == "" {
			t.Errorf("%+v", w)
		}
	}
	// What has nothing is an empty list, which a client reads without a check.
	raw, err := json.Marshal(BudgetOf(ledger.Account{}))
	r.must(err)
	if strings.Contains(string(raw), "null") {
		t.Errorf("%s", raw)
	}
}

// A key's view has its state and when its former secret ends, and no digest.
func TestTheViewOfAKey(t *testing.T) {
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	mark := &ledger.Mark{At: now, By: "ann"}
	live, over := now.Add(time.Hour), now.Add(-time.Hour)
	digests := func(former ...time.Time) []catalog.Digest {
		all := []catalog.Digest{{Sum: "sum-of-the-latest"}}
		for _, until := range former {
			all = append(all, catalog.Digest{Sum: "sum-of-a-former", Until: until})
		}
		return all
	}
	for name, c := range map[string]struct {
		k      catalog.Key
		state  string
		former bool
	}{
		"active":             {catalog.Key{Digests: digests()}, KeyActive, false},
		"rotated":            {catalog.Key{Digests: digests(live)}, KeyActive, true},
		"rotated long ago":   {catalog.Key{Digests: digests(over)}, KeyActive, false},
		"ends later":         {catalog.Key{Digests: digests(), Expires: live}, KeyActive, false},
		"ends now":           {catalog.Key{Digests: digests(), Expires: now}, KeyExpired, false},
		"off":                {catalog.Key{Digests: digests(), Disabled: mark, Expires: over}, KeyDisabled, false},
		"revoked":            {catalog.Key{Digests: digests(), Disabled: mark, Revoked: mark}, KeyRevoked, false},
		"a key with nothing": {catalog.Key{}, KeyActive, false},
	} {
		c.k.ID, c.k.Last4, c.k.Created = "k1", "wxyz", now
		v := KeyOf(c.k, ledger.Account{}, now)
		if v.State != c.state || (v.FormerUntil != nil) != c.former || (v.ExpiresAt != nil) != !c.k.Expires.IsZero() || v.ID != "k1" || v.Last4 != "wxyz" {
			t.Errorf("%s: %+v", name, v)
		}
		audited := KeyAudited(c.k, now)
		raw, err := json.Marshal([]any{v, audited})
		if err != nil || strings.Contains(string(raw), "sum-of") || audited["state"] != c.state {
			t.Errorf("%s: %s, %v", name, raw, err)
		}
	}
}
