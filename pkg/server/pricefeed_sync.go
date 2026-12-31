package server

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/iterion-cloud/iterion/internal/envtrust"
	"github.com/iterion-cloud/iterion/pkg/lease"
	"github.com/iterion-cloud/iterion/pkg/pricefeed"
)

// The price feed's elected reconciler (ADR-163 §2/§7): one replica
// refreshes each enabled feed on its own period, under lease; restart is
// normal, the reconciliation is idempotent (each pass re-reads before it
// writes, and Refresh is the one body the manual trigger runs too). A
// feed that has not refreshed successfully inside its freshness window
// is STALE — a first-class state the pass derives, warns about on the
// transition, and never escalates into a refusal.

// priceFeedSyncInterval is the reconciler's pass tick. Feeds carry their
// own periods (1 minute to 30 days); the pass walks every scope's feeds
// and refreshes the DUE ones only, so a slow feed costs a pass one point
// read and a comparison.
const priceFeedSyncInterval = time.Minute

// runElectedPriceFeedSync is the lease campaign around the price-feed
// sweep. The election is inside, not around, so there is no unelected
// entry point to start by mistake (the board-sync precedent).
func (s *Server) runElectedPriceFeedSync(ctx context.Context) {
	health := s.newLeaseHealth()
	err := lease.Run(ctx, s.leases, lease.Spec{
		Name:   leasePriceFeedSync,
		Owner:  s.replicaID,
		TTL:    3 * priceFeedSyncInterval,
		Retry:  priceFeedSyncInterval,
		Info:   s.infof,
		Warn:   s.warnf,
		Health: health,
	}, func(ctx context.Context) { s.priceFeedSyncPasses(ctx, health) })
	if err != nil && ctx.Err() == nil {
		s.warnf("price feed sync: the lease campaign ended: %v", err)
	}
}

// Bound concurrent fetches across all ticks in one elected term. The
// operator can adjust this without changing an individual feed's timeout.
const priceFeedWorkersEnv = "ITERION_PRICE_FEED_WORKERS"

func (s *Server) priceFeedSyncPasses(ctx context.Context, health *lease.Health) {
	ticker := time.NewTicker(priceFeedSyncInterval)
	defer ticker.Stop()
	s.runPriceFeedSweeps(ctx, health, ticker.C)
}

// A slow fetch can span several ticks. The loop owns the in-flight set
// and records each completion in the interval it arrives in. A nil tick
// channel runs one sweep to completion. The lease always joins its workers.
func (s *Server) runPriceFeedSweeps(ctx context.Context, health *lease.Health, ticks <-chan time.Time) {
	limit := 4
	if raw := envtrust.Inherited(priceFeedWorkersEnv); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			limit = n
		} else {
			s.warnf("price feed sync: %s must be a positive integer, using %d", priceFeedWorkersEnv, limit)
		}
	}
	type job struct {
		at          time.Time
		scope, name string
	}
	type result struct {
		next job
		err  error
	}
	done := make(chan result)
	active := make(map[string]bool)
	var workers sync.WaitGroup
	defer workers.Wait()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	// Keep one timer for the next minute of work. Rebuild the queue
	// at each tick. Active feeds own their own next deadline until
	// completion, even if a fetch spans a tick.
	compare := func(a, b job) int { return a.at.Compare(b.at) }
	var pending []job
	pass := new(lease.Pass)
	scan := func() {
		pending = pending[:0]
		s.schedulePriceFeeds(ctx, pass, func(scope string, feed pricefeed.FeedConfig, at time.Time) {
			if active[pricefeed.StateDocID(scope, feed.Name)] {
				return
			}
			if wait := time.Until(at); wait <= 0 || ticks != nil && wait < priceFeedSyncInterval {
				pending = append(pending, job{at, scope, feed.Name})
			}
		})
		slices.SortFunc(pending, compare)
	}
	scan()
	for ctx.Err() == nil {
		tick := ticks
		var wake <-chan time.Time
		if len(pending) > 0 {
			j := pending[0]
			switch wait := time.Until(j.at); {
			case wait > 0:
				wake = time.After(wait)
			case len(active) >= limit:
				// Drain a completion before replacing a due queue.
				tick = nil
			default:
				pending = pending[1:]
				id := pricefeed.StateDocID(j.scope, j.name)
				if active[id] {
					continue
				}
				active[id] = true
				workers.Go(func() {
					at, err := s.refreshDuePriceFeed(ctx, j.scope, j.name)
					select {
					case done <- result{job{at, j.scope, j.name}, err}:
					case <-ctx.Done():
					}
				})
				continue
			}
		} else if ticks == nil && len(active) == 0 {
			health.Observe(pass.Verdict())
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-wake:
		case r := <-done:
			id := pricefeed.StateDocID(r.next.scope, r.next.name)
			delete(active, id)
			if r.err != nil {
				s.warnf("price feed sync: refresh %s: %v", id, r.err)
				pass.FailedUnlessDone(ctx, r.err)
				continue
			}
			pass.SucceededUnlessDone(ctx)
			if wait := time.Until(r.next.at); ticks != nil && !r.next.at.IsZero() && wait < priceFeedSyncInterval {
				i, _ := slices.BinarySearchFunc(pending, r.next, compare)
				pending = slices.Insert(pending, i, r.next)
			}
		case <-tick:
			if health.Observe(pass.Verdict()) {
				return
			}
			pass = new(lease.Pass)
			scan()
		}
	}
}

// A queued job may outlive its config, and a previous tick can finish
// between the scan and admission. Revalidate both before fetching.
func (s *Server) refreshDuePriceFeed(ctx context.Context, scope, name string) (time.Time, error) {
	current, err := s.priceFeedConfigs.Get(ctx, scope)
	if err != nil || current == nil {
		return time.Time{}, err
	}
	for _, feed := range current.Feeds {
		if feed.Name != name || !feed.Enabled || pricefeed.IsStatic(feed.Type) {
			continue
		}
		id := pricefeed.StateDocID(scope, feed.Name)
		prev, err := s.priceFeedStates.Get(ctx, id)
		if err != nil {
			return time.Time{}, err
		}
		now := time.Now()
		if at, ok := pricefeed.NextAttempt(feed, prev, now); !ok || at.After(now) {
			return at, nil
		}
		var next time.Time
		_, err = s.fetchPriceFeed(ctx, scope, feed, prev, func(ctx context.Context, scope string, o feedObservation) error {
			next, _ = pricefeed.NextAttempt(feed, &o.state, time.Now())
			return s.saveFeedObservation(ctx, scope, o)
		})
		if errors.Is(err, errPlatformCAS) {
			// A manual observation may have won while the tick skipped
			// this active feed. Follow its deadline, even if already due.
			winner, readErr := s.priceFeedStates.Get(ctx, id)
			if readErr != nil || winner.For(feed) == nil {
				return time.Time{}, readErr
			}
			next, _ = pricefeed.NextAttempt(feed, winner, time.Now())
			return next, nil
		}
		// If this fetch itself took a full interval, leave it for
		// the next scan instead of monopolising a worker on overrun.
		if !next.After(time.Now()) {
			return time.Time{}, err
		}
		return next, err
	}
	return time.Time{}, nil
}

// A declaration and a disabled feed still own their names. Leave their
// records alone so a return to the same source can use its fresh prices.
func (s *Server) schedulePriceFeeds(ctx context.Context, pass *lease.Pass, submit func(string, pricefeed.FeedConfig, time.Time)) {
	configs, err := s.priceFeedConfigs.List(ctx)
	if err != nil {
		s.warnf("price feed sync: list configs: %v", err)
		pass.FailedUnlessDone(ctx, err)
		return
	}
	states, listErr := s.priceFeedStates.List(ctx)
	if listErr != nil {
		// An unreadable record must not stop unrelated feeds. Fall back
		// to point reads and never infer orphans from a partial list.
		s.warnf("price feed sync: list states: %v", listErr)
		pass.FailedUnlessDone(ctx, listErr)
	}
	for docID, rec := range configs {
		for _, feed := range rec.Feeds {
			if ctx.Err() != nil {
				return
			}
			id := pricefeed.StateDocID(docID, feed.Name)
			state := states[id]
			delete(states, id)
			if !feed.Enabled || pricefeed.IsStatic(feed.Type) {
				continue
			}
			if listErr != nil {
				state, err = s.priceFeedStates.Get(ctx, id)
				if err != nil {
					s.warnf("price feed sync: read %s: %v", id, err)
					pass.FailedUnlessDone(ctx, err)
					continue
				}
			}
			now := time.Now()
			s.warnPriceFeedTransition(docID, feed, state.For(feed), now)
			if at, ok := pricefeed.NextAttempt(feed, state, now); ok {
				submit(docID, feed, at)
			}
		}
	}
	if listErr == nil {
		for id, state := range states {
			if ctx.Err() != nil {
				return
			}
			if err := s.prunePriceFeedState(ctx, id, state); err != nil {
				s.warnf("price feed sync: remove orphan %s: %v", id, err)
				pass.FailedUnlessDone(ctx, err)
			}
		}
	}
}

// Recheck the owner after listing states. A newly configured feed could
// have appeared since the config scan, and a concurrent refresh must win
// over cleanup even if it lands after this read.
func (s *Server) prunePriceFeedState(ctx context.Context, id string, state *pricefeed.StateRecord) error {
	i := strings.LastIndexByte(id, '/')
	if i <= 0 || i == len(id)-1 {
		return nil
	}
	current, err := s.priceFeedConfigs.Get(ctx, id[:i])
	if err != nil {
		return err
	}
	if current != nil {
		for _, feed := range current.Feeds {
			if feed.Name == id[i+1:] {
				return nil
			}
		}
	}
	deleted, err := s.priceFeedStates.DeleteIfUnchanged(ctx, id, state)
	if deleted {
		s.priceFeedTransitionsMu.Lock()
		delete(s.priceFeedTransitions, id)
		s.priceFeedTransitionsMu.Unlock()
		// An owner can come back between the config read and the state
		// deletion. Restore only that exact source and only into a hole.
		// Preserve the original window and never replace a newer fetch.
		// Once deleted, complete this conditional repair even if the
		// term ends. Keep it bounded and joined to the original sweep.
		repair, cancel := context.WithTimeout(context.WithoutCancel(ctx), priceFeedReadTimeout)
		defer cancel()
		current, err = s.priceFeedConfigs.Get(repair, id[:i])
		if err != nil {
			return err
		}
		if current != nil {
			for _, feed := range current.Feeds {
				if feed.Name == id[i+1:] && state.For(feed) != nil {
					_, err = s.priceFeedStates.PutIfUnchanged(repair, id, state, nil)
					return err
				}
			}
		}
	}
	return err
}

// warnPriceFeedTransition says the first-class staleness transitions —
// ok → stale and ok → failing — once each per process per feed: the
// in-memory memo is what bounds the repetition, because the derived
// status re-derives identically on every pass until a refresh lands.
func (s *Server) warnPriceFeedTransition(docID string, feed pricefeed.FeedConfig, state *pricefeed.StateRecord, now time.Time) {
	derived := priceFeedDerivedStatus(state, now)
	if derived == pricefeed.StateOK {
		// Recovered: the next fall warns again — a memo that never clears
		// would silence every staleness after the first for the process's
		// whole life (round 1: ok→stale→ok→stale warned once, not per
		// transition).
		s.priceFeedTransitionsMu.Lock()
		delete(s.priceFeedTransitions, docID+"/"+feed.Name)
		s.priceFeedTransitionsMu.Unlock()
		return
	}
	if derived == pricefeed.StateNever {
		return
	}
	key := docID + "/" + feed.Name
	s.priceFeedTransitionsMu.Lock()
	transition := state.SourceID + "/" + derived
	if s.priceFeedTransitions[key] == transition {
		s.priceFeedTransitionsMu.Unlock()
		return
	}
	s.priceFeedTransitions[key] = transition
	s.priceFeedTransitionsMu.Unlock()
	switch derived {
	case pricefeed.StateStale:
		s.warnf("price feed %s: no successful refresh inside its freshness window — it has stepped down and the operator table answers (ADR-163: staleness, not an error)", feed.Name)
	case pricefeed.StateFailing:
		if state != nil && state.LastError != "" {
			s.warnf("price feed %s: failing — %s; the operator table answers", feed.Name, state.LastError)
		} else {
			s.warnf("price feed %s: failing; the operator table answers", feed.Name)
		}
	}
}
