package ledger

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// psa is a primary-secondary-arbiter set and a harness that breaks it:
// scripts/tests/llm-gateway-psa.sh (`task test:mongo:psa:llm-gateway`). The
// harness does what a file in the shared directory asks for, then says so with
// another.
type psa struct {
	uri, dir string
	n        int
}

func openPSA(t *testing.T, uriVar string) *psa {
	p := &psa{uri: os.Getenv(uriVar), dir: os.Getenv("ITERION_TEST_MONGO_PSA_HARNESS")}
	if p.uri == "" || p.dir == "" {
		t.Skipf("ITERION_TEST_MONGO_PSA_HARNESS and %s not set; skipping the ledger's failures of a PSA set", uriVar)
	}
	return p
}

func (p *psa) do(t *testing.T, action string) {
	t.Helper()
	p.n++
	ask := filepath.Join(p.dir, fmt.Sprintf("want-%d", p.n))
	if err := os.WriteFile(ask+".tmp", []byte(action), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(ask+".tmp", ask); err != nil {
		t.Fatal(err)
	}
	done := filepath.Join(p.dir, fmt.Sprintf("done-%d", p.n))
	eventually(t, time.Minute, action, func() bool { _, err := os.Stat(done); return err == nil })
	t.Logf("%s: %s", time.Now().Format("15:04:05.0"), action)
}

func eventually(t *testing.T, within time.Duration, what string, ok func() bool) {
	t.Helper()
	start := time.Now()
	for !ok() {
		if time.Since(start) > within {
			t.Fatalf("not within %s: %s", within, what)
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Logf("%s: %s, after %s", time.Now().Format("15:04:05.0"), what, time.Since(start).Round(100*time.Millisecond))
}

// traffic is a flow of calls through one ledger, and what became of each.
type traffic struct {
	m    *Mongo
	l    *Ledger
	stop func()

	mu    sync.Mutex
	cost  map[string]Micros // of every call that left
	last  time.Time         // when one last did
	fault error             // an error no replica-set failure explains
}

func startTraffic(t *testing.T, m *Mongo) *traffic {
	t.Helper()
	l := newLedger(t, m, Options{OpenFor: 5 * time.Second, CallFor: 5 * time.Second, SweepEvery: time.Second})
	f := &traffic{m: m, l: l, cost: map[string]Micros{}}
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Go(func() { l.Run(ctx) })
	for range 8 {
		wg.Go(func() {
			for ctx.Err() == nil {
				a, err := l.Admit(context.Background(), Call{Holders: []HolderID{Global, Key("k")}, Held: Micros(1 + rand.IntN(100))})
				if err != nil {
					if !errors.Is(err, ErrUnavailable) {
						f.mu.Lock()
						f.fault = err
						f.mu.Unlock()
					}
					time.Sleep(20 * time.Millisecond)
					continue
				}
				cost := rand.N(a.Held + 1)
				f.mu.Lock()
				f.cost[a.ID], f.last = cost, time.Now()
				f.mu.Unlock()
				_ = l.Settle(context.Background(), a, Outcome{Amount: cost})
			}
		})
	}
	f.stop = sync.OnceFunc(func() { cancel(); wg.Wait() })
	t.Cleanup(f.stop)
	return f
}

func (f *traffic) sent() (int, time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.cost), f.last
}

func (f *traffic) flows(t *testing.T, when string) {
	t.Helper()
	before, _ := f.sent()
	eventually(t, 30*time.Second, "calls leave "+when, func() bool { n, _ := f.sent(); return n > before+50 })
}

// check stops the traffic, lets the sweep finish, and compares every call that
// left with its record, then the holders with the records.
func (f *traffic) check(t *testing.T) {
	t.Helper()
	f.stop()
	if f.fault != nil {
		t.Errorf("a call failed with %v, want ErrUnavailable", f.fault)
	}
	var all []Attempt
	eventually(t, time.Minute, "every attempt closed, every hold settled", func() bool {
		_, _ = f.l.Sweep(context.Background())
		var err error
		if all, err = find[Attempt](context.Background(), f.m, f.m.attempts, map[string]any{}); err != nil {
			return false
		}
		for _, a := range all {
			if a.State != Closed {
				return false
			}
		}
		holding, err := f.m.Holding(context.Background(), "", 1)
		return err == nil && len(holding) == 0
	})
	var counted, billed Micros
	estimated, unsure := 0, 0
	for _, a := range all {
		counted += a.Amount
		cost, left := f.cost[a.ID]
		if !left {
			if a.Amount != 0 && !a.Estimated {
				t.Errorf("a call that never left counts %d", a.Amount)
			}
			// Its departure was recorded and the answer lost: the caller did not
			// send it, the sweep cannot know.
			if a.Estimated {
				unsure++
			}
			continue
		}
		delete(f.cost, a.ID)
		billed += cost
		switch {
		case a.Estimated && a.Amount == a.Held:
			estimated++
		case a.Amount != cost:
			t.Errorf("a call that cost %d counts %d", cost, a.Amount)
		}
	}
	if len(f.cost) > 0 {
		t.Errorf("%d calls left and have no record", len(f.cost))
	}
	for _, h := range []HolderID{Global, Key("k")} {
		if spent, held := amounts(t, f.m, h); spent != counted || held != 0 || spent < billed {
			t.Errorf("%s counts spent=%d held=%d; the records say %d and the bill %d", h, spent, held, counted, billed)
		}
	}
	t.Logf("%d attempts, billed %d, counted %d; counted at what was held: %d that left, %d that did not", len(all), billed, counted, estimated, unsure)
}

func fixed(d time.Duration) func(context.Context) (time.Duration, error) {
	return func(context.Context) (time.Duration, error) { return d, nil }
}

func modeIs(want Mode, stores ...*Mongo) func() bool {
	return func() bool {
		for _, m := range stores {
			if m.Status().Mode != want {
				return false
			}
		}
		return true
	}
}

// One failure at a time: the secondary, then the primary. No amount is lost,
// and the ledger admits calls again by itself.
func TestLedgerOnPSA(t *testing.T) {
	p := openPSA(t, "ITERION_TEST_MONGO_PSA_URI")
	for _, c := range []struct{ name, breaks, repairs string }{
		{"the secondary is lost", "kill-secondary", "start-secondary"},
		{"the primary is lost", "kill-primary", "start-primary"},
	} {
		t.Run(c.name, func(t *testing.T) {
			db := mongoDatabase(t, p.uri)
			m := openMongo(t, db, MongoOptions{})
			strict := openMongo(t, db, MongoOptions{Strict: true})
			// A set whose election timeout was raised after the store opened.
			var opened atomic.Bool
			raised := openMongo(t, db, MongoOptions{electionTimeout: func(ctx context.Context) (time.Duration, error) {
				if opened.Swap(true) {
					return fixed(20 * time.Second)(ctx)
				}
				return fixed(10 * time.Second)(ctx)
			}})
			configure(t, m, map[HolderID]Settings{Global: {}, Key("k"): {}})
			f := startTraffic(t, m)
			f.flows(t, "at first")

			p.do(t, c.breaks)
			eventually(t, 30*time.Second, "calls are refused", modeIs(ModeRefusing, m))
			refusing := m.Status().Since
			eventually(t, time.Minute, "the primary is trusted alone", modeIs(ModeDegraded, m))
			trusted := m.Status().Since
			if wait := trusted.Sub(refusing); wait < 15*time.Second {
				t.Errorf("the primary was trusted alone after %s", wait)
			}
			f.flows(t, "on the primary alone")
			for name, m := range map[string]*Mongo{"strict": strict, "raised timeout": raised} {
				l := newLedger(t, m, Options{})
				if _, err := l.Admit(t.Context(), Call{Holders: []HolderID{Global, Key("k")}, Held: 1}); !errors.Is(err, ErrUnavailable) {
					t.Errorf("%s: a ledger without a majority: %v, mode %s", name, err, m.Status().Mode)
				}
			}

			p.do(t, c.repairs)
			eventually(t, time.Minute, "the majority is back", modeIs(ModeMajority, m, strict, raised))
			f.flows(t, "after the repair")
			f.check(t)
		})
	}
}

// The primary dies while it alone counts the calls, and comes back alone. What
// it acknowledged was in its journal, and its new term waits like any other.
func TestLedgerWhenThePrimaryTrustedAloneRestarts(t *testing.T) {
	p := openPSA(t, "ITERION_TEST_MONGO_PSA_URI")
	p.do(t, "await-primary")
	m := openMongo(t, mongoDatabase(t, p.uri), MongoOptions{})
	configure(t, m, map[HolderID]Settings{Global: {}, Key("k"): {}})
	f := startTraffic(t, m)
	f.flows(t, "at first")

	p.do(t, "kill-secondary")
	eventually(t, time.Minute, "the primary is trusted alone", modeIs(ModeDegraded, m))
	f.flows(t, "on the primary alone")
	p.do(t, "kill-primary")
	eventually(t, 30*time.Second, "calls are refused", modeIs(ModeRefusing, m))
	p.do(t, "start-primary")
	back := time.Now()
	eventually(t, 2*time.Minute, "the primary is trusted alone again", modeIs(ModeDegraded, m))
	if wait := time.Since(back); wait < 15*time.Second {
		t.Errorf("the primary was trusted alone %s after its restart", wait)
	}
	f.flows(t, "on the primary alone")

	p.do(t, "start-secondary")
	eventually(t, time.Minute, "the majority is back", modeIs(ModeMajority, m))
	f.flows(t, "after the repair")
	f.check(t)
}

// This process is cut off together with the primary: it sees a primary that
// still answers while the others elect another, and never trusts it. A store
// that waits less than the election timeout does, and its amounts are lost.
func TestLedgerBesideAnIsolatedPrimary(t *testing.T) {
	p := openPSA(t, "ITERION_TEST_MONGO_PSA_ISOLATED_URI")
	m := openMongo(t, mongoDatabase(t, p.uri), MongoOptions{})
	hasty := openMongo(t, mongoDatabase(t, p.uri), MongoOptions{electionTimeout: fixed(0), DegradedAfter: time.Second, AckWithin: time.Second, ProbeEvery: time.Second})
	for _, s := range []*Mongo{m, hasty} {
		configure(t, s, map[HolderID]Settings{Global: {}, Key("k"): {}})
	}
	f := startTraffic(t, m)
	f.flows(t, "at first")
	control := newLedger(t, hasty, Options{})
	call := Call{Holders: []HolderID{Global, Key("k")}, Held: 1}
	eventually(t, 30*time.Second, "the control admits a call", func() bool {
		_, err := control.Admit(t.Context(), call)
		return err == nil
	})

	p.do(t, "isolate-primary")
	cut := time.Now()
	var trusted []Attempt
	for time.Since(cut) < 25*time.Second {
		if a, err := control.Admit(t.Context(), call); err == nil && hasty.Status().Mode == ModeDegraded {
			trusted = append(trusted, a)
		}
		if m.Status().Mode == ModeDegraded {
			t.Fatalf("the isolated primary was trusted alone %s after the cut", time.Since(cut))
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, last := f.sent(); last.Sub(cut) > 3*time.Second {
		t.Errorf("a call left %s after the cut", last.Sub(cut))
	}
	p.do(t, "rejoin-primary")
	eventually(t, 2*time.Minute, "the majority is back", modeIs(ModeMajority, m, hasty))
	f.check(t)

	if len(trusted) == 0 {
		t.Fatal("the control never trusted the isolated primary: the wait is not exercised")
	}
	lost := 0
	for _, a := range trusted {
		found, err := hasty.Attempts(t.Context(), []string{a.ID})
		if err != nil {
			t.Fatal(err)
		}
		if len(found) == 0 {
			lost++
		}
	}
	t.Logf("the control admitted %d calls on the isolated primary; the records of %d are gone", len(trusted), lost)
	if lost == 0 {
		t.Error("the control lost nothing: the rollback is not exercised")
	}
}
