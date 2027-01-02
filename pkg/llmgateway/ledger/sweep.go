package ledger

import (
	"context"
	"errors"
	"maps"
	"math/rand/v2"
	"slices"
	"time"
)

// sweepBatch bounds the records one sweep reads per state. The next sweep
// takes the rest.
const sweepBatch = 1000

// holderPage bounds the holders one read returns: however many there are, each
// read ends in the time a store gives it. MaxHolders bounds the size of their
// holds.
const holderPage = 100

// Swept counts what a sweep did.
type Swept struct {
	Unsent    int // attempts closed at zero: their call can no longer leave
	Estimated int // attempts closed at what was held: nobody settled them
	Settled   int // holds replaced by their attempt's amount
	Orphans   int // holds dropped because their attempt's record is gone
	Removed   int // records past their retention
	Pruned    int // holders whose windows past theirs went
}

// Sweep finishes what others left: it closes attempts past their time, settles
// every hold whose attempt is closed, and removes what is past its retention.
// Every replica runs it; its writes are conditional.
//
// Without an agreed clock it only settles holds, which depends on no time.
func (l *Ledger) Sweep(ctx context.Context) (Swept, error) {
	var s Swept
	now, clockErr := l.store.Clock()
	errs := []error{clockErr}
	if clockErr == nil {
		errs = append(errs,
			l.closeDue(ctx, now, Open, &s.Unsent),
			l.closeDue(ctx, now, Sent, &s.Estimated))
	}
	held, err := l.settleHolds(ctx, &s)
	errs = append(errs, err)
	if clockErr == nil && err == nil {
		errs = append(errs, l.removeDue(ctx, now, held, &s), l.prune(ctx, now, &s))
	}
	if s.Estimated > 0 {
		l.opt.Log.Warn("ledger: %d calls were never settled; they count what was held", s.Estimated)
	}
	if s.Orphans > 0 {
		l.opt.Log.Error("ledger: %d holds had no attempt record; they were dropped", s.Orphans)
	}
	return s, errors.Join(errs...)
}

func (l *Ledger) closeDue(ctx context.Context, now time.Time, state State, n *int) error {
	due, err := l.store.Due(ctx, state, now, sweepBatch)
	errs := []error{err}
	for _, a := range due {
		amount := Micros(0)
		if state == Sent {
			amount = a.Held
		}
		ok, err := l.close(ctx, a, Outcome{Amount: amount, Estimated: state == Sent}, state)
		if ok {
			*n++
		}
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// settleHolds walks the holds themselves: whoever placed one, and however
// late, its attempt's record decides it. It returns the attempts that had a
// hold when the walk began.
func (l *Ledger) settleHolds(ctx context.Context, s *Swept) (map[string]bool, error) {
	held := map[string]bool{}
	var errs []error
	var after HolderID
	for ctx.Err() == nil {
		page, err := l.store.Holding(ctx, after, holderPage)
		if err != nil {
			return nil, errors.Join(append(errs, err)...)
		}
		errs = append(errs, l.settlePage(ctx, page, held, s))
		if len(page) < holderPage {
			break
		}
		after = page[len(page)-1].ID
	}
	return held, errors.Join(append(errs, ctx.Err())...)
}

// settlePage settles the closed attempts that holders hold, and adds every
// attempt it saw to held.
func (l *Ledger) settlePage(ctx context.Context, holders []Holder, held map[string]bool, s *Swept) error {
	seen := map[string]bool{}
	for _, h := range holders {
		for id := range h.Holds {
			seen[id], held[id] = true, true
		}
	}
	if len(seen) == 0 {
		return nil
	}
	// The records are read after the holds. A record is inserted before its
	// holds, so one missing here was removed, once nothing held it.
	records, err := l.store.Attempts(ctx, slices.Collect(maps.Keys(seen)))
	if err != nil {
		return err
	}
	var errs []error
	for _, h := range holders {
		for id, hold := range h.Holds {
			a, found := records[id]
			if found && a.State != Closed {
				continue
			}
			ok, err := l.store.Settle(ctx, h.ID, id, hold, a.Amount)
			errs = append(errs, err)
			switch {
			case !ok:
			case found:
				s.Settled++
			default:
				s.Orphans++
			}
		}
	}
	return errors.Join(errs...)
}

func (l *Ledger) removeDue(ctx context.Context, now time.Time, held map[string]bool, s *Swept) error {
	due, err := l.store.Due(ctx, Closed, now, sweepBatch)
	errs := []error{err}
	for _, a := range due {
		if held[a.ID] {
			continue
		}
		if err := l.store.Remove(ctx, a.ID); err != nil {
			errs = append(errs, err)
			continue
		}
		s.Removed++
	}
	return errors.Join(errs...)
}

func (l *Ledger) prune(ctx context.Context, now time.Time, s *Swept) error {
	l.mu.Lock()
	due := l.pruned.IsZero() || now.Sub(l.pruned) >= l.opt.PruneEvery || now.Before(l.pruned)
	if due {
		l.pruned = now
	}
	l.mu.Unlock()
	if !due {
		return nil
	}
	n, err := l.store.Prune(ctx, now.Add(-l.opt.WindowsKept), now.Add(-countsKept))
	s.Pruned = n
	return err
}

// Run sweeps until ctx ends, at a pace replicas do not share.
func (l *Ledger) Run(ctx context.Context) {
	for {
		wait := l.opt.SweepEvery/2 + rand.N(l.opt.SweepEvery)
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		if _, err := l.Sweep(ctx); err != nil && ctx.Err() == nil {
			l.opt.Log.Warn("ledger: sweep: %v", err)
		}
	}
}
