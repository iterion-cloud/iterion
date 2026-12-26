package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/backend/modelspecs"
	"github.com/iterion-cloud/iterion/pkg/lease"
	"github.com/iterion-cloud/iterion/pkg/pricefeed"
)

// Force a refresh through the same observation path as a manual sync.
func (s *Server) priceFeedRefresh(ctx context.Context, scopeDocID string, feed pricefeed.FeedConfig) (pricefeed.SyncOutcome, error) {
	return s.prepareFeed(ctx, scopeDocID, feed, s.saveFeedObservation)
}

func (s *Server) priceFeedSyncSweep(ctx context.Context) {
	s.runPriceFeedSweeps(ctx, nil, nil)
}

// Inject the winning write after any preflight reads, immediately before
// the attempted mutation. An unconditional replacement must lose this test.
type competingPriceFeedWrite struct {
	pricefeed.StateStore
	winner *pricefeed.StateRecord
}

func (c competingPriceFeedWrite) Put(ctx context.Context, id string, rec *pricefeed.StateRecord) error {
	if err := c.StateStore.Put(ctx, id, c.winner); err != nil {
		return err
	}
	return c.StateStore.Put(ctx, id, rec)
}

func (c competingPriceFeedWrite) PutIfUnchanged(ctx context.Context, id string, rec, prev *pricefeed.StateRecord) (bool, error) {
	if err := c.StateStore.Put(ctx, id, c.winner); err != nil {
		return false, err
	}
	return c.StateStore.PutIfUnchanged(ctx, id, rec, prev)
}

func (c competingPriceFeedWrite) DeleteIfUnchanged(ctx context.Context, id string, prev *pricefeed.StateRecord) (bool, error) {
	if err := c.StateStore.Put(ctx, id, c.winner); err != nil {
		return false, err
	}
	return c.StateStore.DeleteIfUnchanged(ctx, id, prev)
}

func TestPriceFeedDevModeConflict(t *testing.T) {
	s, _, actor, _ := platformReplicas(t)
	s.cfg.DisableAuth = true
	actor.Credential = auth.CredentialDevMode
	t.Setenv("ITERION_LLM_ENDPOINT_ALLOW_PRIVATE", "1")
	feed := liteLLMStub(t, 1, 2)
	s.priceFeedConfigs = pricefeed.NewMemoryConfigStore()
	putFeedDoc(t, s.priceFeedConfigs, pricefeed.PlatformConfigDocID, feed)
	s.priceFeedStates = competingPriceFeedWrite{pricefeed.NewMemoryStateStore(), &pricefeed.StateRecord{Feed: feed.Name}}
	w := httptest.NewRecorder()
	s.handleSyncPlatformPriceFeeds(w, priceFeedReq(dispatchContext(t, actor), "POST", platformFeedsPath+"/sync", "{}"))
	if w.Code != http.StatusConflict {
		t.Fatalf("manual sync conflict in development mode returned %d, want 409", w.Code)
	}
}

func TestPriceFeedCommandCompletesDespiteConcurrentRefresh(t *testing.T) {
	a, b, actor, _ := platformReplicas(t)
	t.Setenv(priceFeedExecEnv, "1")
	configs := pricefeed.NewMemoryConfigStore()
	states := pricefeed.NewMemoryStateStore()
	a.priceFeedConfigs, b.priceFeedConfigs = configs, configs
	feed := priceFeedFeed(writeTariffScript(t, 1, 2))
	const scope = pricefeed.PlatformConfigDocID
	putFeedDoc(t, configs, scope, feed)
	winner := &pricefeed.StateRecord{Feed: feed.Name, Type: feed.Type, SourceID: feed.SourceID(), RefreshedAt: time.Now().UTC()}
	a.priceFeedStates = competingPriceFeedWrite{states, winner}
	b.priceFeedStates = states
	call := func(s *Server) int {
		w := httptest.NewRecorder()
		s.handleSyncPlatformPriceFeeds(w, priceFeedReq(dispatchContext(t, actor), "POST", platformFeedsPath+"/sync", "{}"))
		return w.Code
	}
	first := call(a)
	stored, err := states.Get(t.Context(), pricefeed.StateDocID(scope, feed.Name))
	second := call(b)
	if first != http.StatusConflict || second != http.StatusOK || err != nil || stored == nil || !stored.RefreshedAt.Equal(winner.RefreshedAt) {
		t.Fatalf("concurrent sync %d, next independent sync %d, state present %t, err %v", first, second, stored != nil, err)
	}
}

func TestPriceFeedViewShowsOriginalWindow(t *testing.T) {
	s, _ := priceFeedFixtureServer(t)
	f := liteLLMStub(t, 1, 2)
	const scope = pricefeed.PlatformConfigDocID
	rec := &pricefeed.ConfigRecord{Feeds: []pricefeed.FeedConfig{f}}
	state := pricefeed.StateRecord{Feed: f.Name, Type: f.Type, SourceID: f.SourceID(), LastError: "offline"}
	read := func() priceFeedView {
		if err := s.priceFeedStates.Put(t.Context(), pricefeed.StateDocID(scope, f.Name), &state); err != nil {
			t.Fatal(err)
		}
		return s.priceFeedViewOf(t.Context(), scope, rec, f)
	}
	if got := read(); got.RefreshedAt != nil || got.FreshFor != 0 {
		t.Error("failed first fetch reported a successful refresh or window")
	}
	state.RefreshedAt = time.Now().Add(-time.Hour)
	state.FreshFor = pricefeed.D(2 * time.Minute)
	if got := read(); got.RefreshedAt == nil || !got.RefreshedAt.Equal(state.RefreshedAt) || got.FreshFor != state.FreshFor {
		t.Error("the view replaced the original observation window with the new interval")
	}
}

// Restore the config between the ownership check and the state CAS.
type returningFeed struct {
	pricefeed.StateStore
	configs pricefeed.ConfigStore
	feed    pricefeed.FeedConfig
	cancel  context.CancelFunc
}

func (r returningFeed) DeleteIfUnchanged(ctx context.Context, id string, prev *pricefeed.StateRecord) (bool, error) {
	if err := r.configs.Put(ctx, pricefeed.PlatformConfigDocID, &pricefeed.ConfigRecord{Feeds: []pricefeed.FeedConfig{r.feed}}); err != nil {
		return false, err
	}
	defer r.cancel()
	return r.StateStore.DeleteIfUnchanged(ctx, id, prev)
}

func TestPriceFeedReaddedDuringCleanup(t *testing.T) {
	s, _ := priceFeedFixtureServer(t)
	feed := liteLLMStub(t, 1, 2)
	const scope = pricefeed.PlatformConfigDocID
	id := pricefeed.StateDocID(scope, feed.Name)
	old := &pricefeed.StateRecord{Feed: feed.Name, Type: feed.Type, SourceID: feed.SourceID(), RefreshedAt: time.Now(), FreshFor: pricefeed.D(time.Hour)}
	if err := s.priceFeedStates.Put(t.Context(), id, old); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s.priceFeedStates = returningFeed{s.priceFeedStates, s.priceFeedConfigs, feed, cancel}
	s.priceFeedSyncSweep(ctx)
	got, err := s.priceFeedStates.Get(t.Context(), id)
	if err != nil || got == nil || !got.RefreshedAt.Equal(old.RefreshedAt) || got.FreshFor != old.FreshFor {
		t.Fatalf("re-added feed lost its original window (exists %t, err %v)", got != nil, err)
	}
}

func TestPriceFeedRefreshRespectsConcurrentWrite(t *testing.T) {
	for _, path := range []string{"success", "failure", "exec-disabled", "manual", "orphan"} {
		t.Run(path, func(t *testing.T) {
			ctx := t.Context()
			t.Setenv("ITERION_LLM_ENDPOINT_ALLOW_PRIVATE", "1")
			live := newPriceFeedLive(t)
			feed := liteLLMStub(t, 0.6, 1.8)
			switch path {
			case "failure":
				feed.Params["url"] = priceFeedDeadSource(t)
			case "exec-disabled":
				t.Setenv(priceFeedExecEnv, "")
				feed = priceFeedFeed("/unused")
			}
			const scope = pricefeed.PlatformConfigDocID
			id := pricefeed.StateDocID(scope, feed.Name)
			if path != "orphan" {
				putFeedDoc(t, live.configs, scope, feed)
			}
			old := pricefeed.StateRecord{Feed: feed.Name, Type: feed.Type, SourceID: feed.SourceID(), RefreshedAt: time.Now().Add(-time.Hour)}
			if err := live.states.Put(ctx, id, &old); err != nil {
				t.Fatal(err)
			}
			winner := old
			winner.RefreshedAt = time.Now().UTC().Truncate(time.Millisecond)
			live.s.priceFeedStates = competingPriceFeedWrite{live.states, &winner}
			switch path {
			case "manual":
				code, _ := live.do(t, "POST", platformFeedsPath+"/sync", live.root, "{}")
				if code != http.StatusConflict {
					t.Fatalf("concurrent state write during manual sync returned %d, want 409", code)
				}
			case "orphan":
				live.s.priceFeedSyncSweep(ctx)
			default:
				out, err := live.s.priceFeedRefresh(ctx, scope, feed)
				want := pricefeed.StateFailing
				if path == "success" {
					want = pricefeed.StateOK
				}
				if err != errPlatformCAS || out.Status != want {
					t.Fatalf("attempt status %q, want %q (err %v)", out.Status, want, err)
				}
			}
			state, err := live.states.Get(ctx, id)
			if err != nil || state == nil || !state.RefreshedAt.Equal(winner.RefreshedAt) {
				t.Fatalf("competing write lost (exists %t, err %v)", state != nil, err)
			}
		})
	}
}

// The list describes a due feed. A successful manual refresh lands
// after the list, before the queued job gets a worker. It is not due now.
type stalePriceFeedList struct {
	pricefeed.StateStore
}

func (l stalePriceFeedList) List(context.Context) (map[string]*pricefeed.StateRecord, error) {
	return nil, nil
}

func TestPriceFeedQueuedRefreshRechecksDue(t *testing.T) {
	s, _ := priceFeedFixtureServer(t)
	const scope = pricefeed.PlatformConfigDocID
	f := liteLLMStub(t, 1, 2)
	putFeedDoc(t, s.priceFeedConfigs, scope, f)
	out, err := s.priceFeedRefresh(t.Context(), scope, f)
	if err != nil || out.Status != pricefeed.StateOK {
		t.Fatalf("seed refresh: %s (%v)", out.Status, err)
	}
	s.priceFeedStates = stalePriceFeedList{s.priceFeedStates}
	s.priceFeedSyncSweep(t.Context())
	state, err := s.priceFeedStates.Get(t.Context(), pricefeed.StateDocID(scope, f.Name))
	if err != nil || state == nil || !state.RefreshedAt.Equal(out.RefreshedAt) {
		t.Fatalf("queued refresh repeated a completed fetch (present %t, err %v)", state != nil, err)
	}
}

type delayedFeedConfigs struct{ pricefeed.ConfigStore }

func (d delayedFeedConfigs) Get(ctx context.Context, id string) (*pricefeed.ConfigRecord, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(time.Second):
		return d.ConfigStore.Get(ctx, id)
	}
}

type delayedFeedSource struct{}

func (delayedFeedSource) ValidateParams(map[string]string) error { return nil }

func (delayedFeedSource) Fetch(ctx context.Context, _ map[string]string) (map[string]modelspecs.Spec, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(35 * time.Second):
		return map[string]modelspecs.Spec{"m": {InputCostPerM: 1}}, nil
	}
}

// An attempt a second after the tick is not yet due on the next tick.
// Waiting for another whole tick would let fresh prices lapse on success.
func TestPriceFeedSyncBetweenTicks(t *testing.T) {
	const typ = "test-delayed-price-feed"
	pricefeed.RegisterSource(typ, delayedFeedSource{})
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		s := &Server{
			priceFeedConfigs:     delayedFeedConfigs{pricefeed.NewMemoryConfigStore()},
			priceFeedStates:      pricefeed.NewMemoryStateStore(),
			priceFeedTransitions: map[string]string{},
		}
		feed := pricefeed.FeedConfig{Name: "short", Type: typ, Enabled: true, Interval: pricefeed.D(time.Minute), Timeout: pricefeed.D(50 * time.Second)}
		putFeedDoc(t, s.priceFeedConfigs, pricefeed.PlatformConfigDocID, feed)
		go s.priceFeedSyncPasses(ctx, nil)
		// Observe every second as the fetch starts one second later
		// each interval, until a publication crosses a tick.
		start := time.Now()
		for elapsed := 121*time.Second + 500*time.Millisecond; elapsed < 27*time.Minute; elapsed += time.Second {
			time.Sleep(time.Until(start.Add(elapsed)))
			synctest.Wait()
			st, err := s.priceFeedStates.Get(ctx, "platform/short")
			if err != nil || st == nil || !st.Fresh(time.Now()) {
				t.Fatalf("successful refreshes let the previous price expire at %s (exists %t, err %v)", elapsed, st != nil, err)
			}
		}
	})
}

// A manual refresh finishes while a scheduled fetch is still running.
// Its deadline can fall before the first tick after the lost CAS.
func TestPriceFeedSyncTracksWinnerAcrossTick(t *testing.T) {
	const typ = "test-price-feed-winner"
	pricefeed.RegisterSource(typ, delayedFeedSource{})
	for _, manual := range []time.Duration{4 * time.Second, 32 * time.Second} {
		t.Run(manual.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				s := &Server{
					priceFeedConfigs:     pricefeed.NewMemoryConfigStore(),
					priceFeedStates:      pricefeed.NewMemoryStateStore(),
					priceFeedTransitions: map[string]string{},
				}
				feed := pricefeed.FeedConfig{Name: "short", Type: typ, Enabled: true, Interval: pricefeed.D(time.Minute), Timeout: pricefeed.D(50 * time.Second)}
				putFeedDoc(t, s.priceFeedConfigs, pricefeed.PlatformConfigDocID, feed)
				start := time.Now()
				prev := start.Add(-30 * time.Second)
				st := &pricefeed.StateRecord{Feed: feed.Name, Type: typ, SourceID: feed.SourceID(), LastAttempt: prev, RefreshedAt: prev, FreshFor: feed.FreshFor()}
				if err := s.priceFeedStates.Put(ctx, "platform/short", st); err != nil {
					t.Fatal(err)
				}
				// Scheduled refresh starts at 30s and completes at 65s.
				go s.priceFeedSyncPasses(ctx, nil)
				// The manual observation lands at 39s, after 35s or 7s of work.
				time.Sleep(time.Until(start.Add(39 * time.Second)))
				st.LastAttempt, st.RefreshedAt = start.Add(manual), start.Add(manual)
				st.Entries = map[string]modelspecs.Spec{"m": {InputCostPerM: 2}}
				if err := s.priceFeedStates.Put(ctx, "platform/short", st); err != nil {
					t.Fatal(err)
				}
				time.Sleep(time.Until(start.Add(manual + 121*time.Second)))
				synctest.Wait()
				got, err := s.priceFeedStates.Get(ctx, "platform/short")
				if err != nil || got == nil || !got.Fresh(time.Now()) {
					t.Fatalf("missed winner's next attempt (exists %t, err %v)", got != nil, err)
				}
			})
		})
	}
}

type unreachableFeedConfigs struct{ pricefeed.ConfigStore }

func (unreachableFeedConfigs) List(context.Context) (map[string]*pricefeed.ConfigRecord, error) {
	return nil, context.DeadlineExceeded
}

func TestPriceFeedSyncHandsOver(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		s := &Server{priceFeedConfigs: unreachableFeedConfigs{}}
		done := make(chan struct{})
		go func() {
			defer close(done)
			s.priceFeedSyncPasses(ctx, &lease.Health{Passes: 1})
		}()
		time.Sleep(61 * time.Second)
		synctest.Wait()
		select {
		case <-done:
		default:
			t.Fatal("term still running after requested handover")
		}
	})
}

// The second tick must be able to start a new source even if the first
// tick's fetch is still blocked. Joining a pool at every tick fails here.
func TestPriceFeedSyncAcrossTicks(t *testing.T) {
	s, _ := priceFeedFixtureServer(t)
	t.Setenv(priceFeedWorkersEnv, "2")
	ctx, cancel := context.WithCancel(t.Context())
	started := make(chan string, 8)
	slow := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		started <- r.URL.Path
		<-r.Context().Done()
	}))
	defer slow.Close()
	feed := func(name string) pricefeed.FeedConfig {
		return pricefeed.FeedConfig{Name: name, Type: pricefeed.TypeLiteLLM, Enabled: true, Interval: pricefeed.D(time.Minute), Timeout: pricefeed.D(time.Minute), Params: map[string]string{"url": slow.URL + "/" + name}}
	}
	const scope = pricefeed.PlatformConfigDocID
	putFeedDoc(t, s.priceFeedConfigs, scope, feed("slow"))
	ticks := make(chan time.Time)
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.runPriceFeedSweeps(ctx, nil, ticks)
	}()
	defer func() { cancel(); <-done }()
	expect := func(want string) {
		t.Helper()
		select {
		case got := <-started:
			if got != want {
				t.Fatalf("started %q, want %q", got, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("blocked waiting for %s", want)
		}
	}
	tick := func() {
		t.Helper()
		select {
		case ticks <- time.Now():
		case <-time.After(5 * time.Second):
			t.Fatal("blocked waiting for next tick")
		}
	}
	expect("/slow")
	putFeedDoc(t, s.priceFeedConfigs, scope, feed("slow"), feed("next"))
	tick()
	expect("/next")
	putFeedDoc(t, s.priceFeedConfigs, scope, feed("slow"), feed("next"), feed("third"))
	tick()
	select {
	case got := <-started:
		t.Fatalf("worker limit exceeded or feed overlapped: %q", got)
	case ticks <- time.Now():
		t.Fatal("the third job was not held at the worker limit")
	case <-time.After(100 * time.Millisecond):
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("term did not join workers on cancellation")
	}
}
