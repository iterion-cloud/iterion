package admin

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/iterion-cloud/iterion/pkg/llmgateway/catalog"
	"github.com/iterion-cloud/iterion/pkg/llmgateway/ledger"
)

// endingFor is how long an end may take in iterion. A younger stop of an end is
// lifted by nobody else.
const endingFor = 2 * time.Minute

// atOnce is how many holders one end writes at the same time: an account may be
// in many teams, and whoever ends it waits.
const atOnce = 8

func each(holders []ledger.HolderID, do func(ledger.HolderID) error) error {
	var g errgroup.Group
	g.SetLimit(atOnce)
	errs := make([]error, len(holders))
	for i, h := range holders {
		g.Go(func() error { errs[i] = do(h); return nil })
	}
	_ = g.Wait()
	return errors.Join(errs...)
}

// Ending refuses every call of holders whose access iterion is about to end:
// members, teams or organizations. end names this one: lower-case letters and
// digits that no other end has. Settle must follow with it, whether they ended or
// not; the reconciliation settles what nobody did.
//
// ctx may carry the transaction of iterion that ends them: the gateway is written
// outside.
func (a *Admin) Ending(ctx context.Context, end string, holders []ledger.HolderID, by string) error {
	now, err := a.Ledger.Clock()
	if err != nil {
		return fmt.Errorf("gateway administration: date an end: %w", err)
	}
	m := ledger.Mark{At: now.UTC().Truncate(time.Millisecond), By: by}
	return each(holders, func(h ledger.HolderID) error {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("gateway administration: close %s: %w", h, err)
		}
		if err := a.Ledger.Stop(outside{ctx}, h, ledger.Ending(end), m); err != nil {
			return fmt.Errorf("gateway administration: close %s: %w", h, err)
		}
		return nil
	})
}

// outside is a context without what it carries: a write to the gateway's database
// is not of iterion's transaction.
type outside struct{ context.Context }

func (outside) Value(any) any { return nil }

// Settle makes the stops of holders say what iterion says of them now, and lifts
// the one of end. The end is empty after a write that ended nothing.
func (a *Admin) Settle(ctx context.Context, end string, holders []ledger.HolderID) error {
	return each(holders, func(h ledger.HolderID) error { return a.settle(ctx, end, h) })
}

// mark is who puts a stop, and when. The stop of an end is not one of them: its
// age decides, so it takes the database's clock and no other.
func (a *Admin) mark(by string) ledger.Mark {
	now, err := a.Ledger.Clock()
	if err != nil { // these do not wait for a clock
		now = time.Now()
	}
	return ledger.Mark{At: now.UTC().Truncate(time.Millisecond), By: by}
}

// settle reads the holder, then iterion, and writes one difference at the revision
// it read, until there is none.
func (a *Admin) settle(ctx context.Context, end string, id ledger.HolderID) error {
	written := false
	for conflicts := 0; conflicts < 10; {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("gateway administration: settle %s: %w", id, err)
		}
		h, err := a.holder(ctx, id)
		if err != nil {
			return err
		}
		all, err := a.ended(ctx, []ledger.Holder{h})
		if err != nil {
			return err
		}
		stop := all[id].stop
		m, there := h.Stops[stop]
		over := a.over(end, h, stop)
		switch {
		case stop != "" && (!written || !there):
			// Before any lift, so the holder is never open in between. One that is
			// there already is written again, once: its revision tells whoever read
			// iterion before this end, and is about to lift it, that they read too
			// early.
			if !there {
				m = a.mark(author(end, h))
			}
			err = a.Ledger.StopAt(ctx, id, h.Rev, stop, m)
			written = err == nil
		case over != "":
			err = a.Ledger.Lift(ctx, id, h.Rev, over)
		default:
			return nil
		}
		if errors.Is(err, ledger.ErrConflict) {
			conflicts++
		} else if err != nil {
			return fmt.Errorf("gateway administration: settle %s: %w", id, err)
		}
	}
	return fmt.Errorf("gateway administration: settle %s: %w", id, ledger.ErrConflict)
}

// over returns one stop of h that goes, if any: what iterion's state put and does
// not ask for any more, the stop of end, or the one of an end that nobody settled.
// It is never StopRemoved: only ReopenMember lifts that one.
func (a *Admin) over(end string, h ledger.Holder, asked ledger.Stop) ledger.Stop {
	now, err := a.Ledger.Clock()
	for s, m := range h.Stops {
		goes := s != asked && (s == ledger.StopAccount || s == ledger.StopInactive)
		if s.IsEnding() {
			goes = s == ledger.Ending(end) || err == nil && now.Sub(m.At) >= endingFor
		}
		if goes {
			return s
		}
	}
	return ""
}

// author is who asked for end, or for the latest one there.
func author(end string, h ledger.Holder) string {
	if m, there := h.Stops[ledger.Ending(end)]; there {
		return m.By
	}
	var last ledger.Mark
	for s, m := range h.Stops {
		if s.IsEnding() && m.At.After(last.At) {
			last = m
		}
	}
	return last.By
}

// end is what iterion says of a holder.
type end struct {
	// stop is the one the holder deserves, empty for none.
	stop ledger.Stop
	// gone means the team or the organization is no more: nobody can open the
	// access again.
	gone bool
}

// ended reads in iterion what became of these holders. They were read before.
func (a *Admin) ended(ctx context.Context, holders []ledger.Holder) (map[ledger.HolderID]end, error) {
	out := map[ledger.HolderID]end{}
	members := map[string][]string{} // by team
	for _, h := range holders {
		kind, name, _ := strings.Cut(string(h.ID), ":")
		var s Status
		var err error
		switch kind {
		case "org":
			s, err = a.Directory.Org(ctx, name)
		case "team":
			_, s, err = a.Directory.Team(ctx, name)
		case "member":
			team, user, _ := strings.Cut(name, "/")
			members[team] = append(members[team], user)
			continue
		default:
			continue
		}
		if err != nil {
			return nil, err
		}
		if s != Active {
			out[h.ID] = end{stop: ledger.StopInactive, gone: s == Gone}
		}
	}
	for team, users := range members {
		in, err := a.Directory.Members(ctx, team, users)
		if err != nil {
			return nil, err
		}
		s := Active
		if len(in) == 0 { // the team itself, perhaps
			if _, s, err = a.Directory.Team(ctx, team); err != nil {
				return nil, err
			}
		}
		for _, user := range users {
			id := ledger.Member(team, user)
			if active, there := in[user]; !there {
				out[id] = end{stop: ledger.StopRemoved, gone: s == Gone}
			} else if !active {
				out[id] = end{stop: ledger.StopAccount}
			}
		}
	}
	return out, nil
}

// Reconciled counts what a reconciliation changed.
type Reconciled struct {
	// Settled are the holders whose stops did not say what iterion says.
	Settled int
	// KeysOff are keys whose team is not of their organization any more.
	KeysOff int
	// Dropped are the holders of a team or an organization that is no more, and of
	// keys that were never written.
	Dropped int
}

// Orphans remembers, between two reconciliations of one process, the holders of
// keys the catalog does not have.
type Orphans map[ledger.HolderID]time.Time

// orphanFor is how long a holder waits for its key, which is written right
// after it.
const orphanFor = time.Hour

const page = 500

// Reconcile settles every holder, and removes those whose team or organization is
// no more: a purge in progress elsewhere may leave one behind. Something iterion
// fails to answer ends it: an absence is an answer, a failure is none.
func (a *Admin) Reconcile(ctx context.Context, seen Orphans) (Reconciled, error) {
	var done Reconciled
	now, err := a.Ledger.Clock()
	if err != nil {
		return done, err
	}
	for _, prefix := range []string{"org:", "team:", "member:"} {
		if err := a.pages(ctx, prefix, func(holders []ledger.Holder) error {
			ended, err := a.ended(ctx, holders)
			if err != nil {
				return err
			}
			for _, h := range holders {
				e := ended[h.ID]
				if e.gone {
					// Its last call may not be settled: then the next time.
					dropped, err := a.drop(ctx, h.ID)
					if err != nil {
						return err
					}
					if dropped {
						done.Dropped++
					}
					continue
				}
				if _, there := h.Stops[e.stop]; (there || e.stop == "") && a.over("", h, e.stop) == "" {
					continue
				}
				// Read again: the page is a while old by now.
				if err := a.settle(ctx, "", h.ID); err != nil {
					return err
				}
				done.Settled++
			}
			return nil
		}); err != nil {
			return done, err
		}
	}
	// What iterion is told of the models waits for none of the accesses.
	return done, errors.Join(a.reconcileKeys(ctx, now, seen, &done), a.Declare(ctx))
}

func (a *Admin) pages(ctx context.Context, prefix string, each func([]ledger.Holder) error) error {
	for after := ledger.HolderID(""); ; {
		holders, err := a.Ledger.HoldersFrom(ctx, prefix, after, page)
		if err != nil {
			return fmt.Errorf("gateway administration: list the holders: %w", err)
		}
		if err := each(holders); err != nil {
			return err
		}
		if len(holders) < page {
			return nil
		}
		after = holders[len(holders)-1].ID
	}
}

func (a *Admin) reconcileKeys(ctx context.Context, now time.Time, seen Orphans, done *Reconciled) error {
	orgs := map[string]string{}
	named := map[ledger.HolderID]bool{}
	for after := ""; ; {
		keys, err := a.Catalog.Keys(ctx, catalog.Owner{}, after, page)
		if err != nil {
			return err
		}
		for _, k := range keys {
			named[ledger.Key(k.ID)] = true
			org, known := orgs[k.Team]
			if !known {
				if org, _, err = a.Directory.Team(ctx, k.Team); err != nil {
					return err
				}
				orgs[k.Team] = org
			}
			if org == k.Org || k.Disabled != nil || k.Revoked != nil {
				continue
			}
			if err := a.Catalog.StopKey(ctx, k.ID, a.mark("reconciliation"), false); err != nil {
				return err
			}
			done.KeysOff++
		}
		if len(keys) < page {
			break
		}
		after = keys[len(keys)-1].ID
	}
	// The keys were read first: a holder that has none now is older than its key
	// would be, or in the middle of a creation.
	waiting := map[ledger.HolderID]bool{}
	err := a.pages(ctx, "key:", func(holders []ledger.Holder) error {
		for _, h := range holders {
			if named[h.ID] {
				continue
			}
			first, before := seen[h.ID]
			if !before {
				first = now
				seen[h.ID] = now
			}
			if now.Sub(first) < orphanFor {
				waiting[h.ID] = true
				continue
			}
			gone, err := a.drop(ctx, h.ID)
			if err != nil {
				return err
			}
			if gone {
				done.Dropped++
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	for id := range seen {
		if !waiting[id] {
			delete(seen, id)
		}
	}
	return nil
}

func (a *Admin) drop(ctx context.Context, id ledger.HolderID) (bool, error) {
	if err := a.Ledger.Stop(ctx, id, ledger.StopInactive, a.mark("")); err != nil {
		return false, fmt.Errorf("gateway administration: close %s: %w", id, err)
	}
	gone, err := a.Ledger.Drop(ctx, id)
	if err != nil {
		return false, fmt.Errorf("gateway administration: drop %s: %w", id, err)
	}
	return gone, nil
}

// ErrHeld means a call of the organization is not settled yet.
var ErrHeld = errors.New("gateway administration: a call of the organization is not settled yet")

// PurgeOrg removes the keys and the holders of an organization that ended a day
// ago or more, with those of its teams. It can stop anywhere and be made again.
// The records of its calls go with their age.
func (a *Admin) PurgeOrg(ctx context.Context, org string, teams []string) error {
	// A gateway that is off settles nothing, and one call it left would keep the
	// organization for ever.
	if _, err := a.Books.Sweep(ctx); err != nil {
		return fmt.Errorf("gateway administration: settle the calls that are over: %w", err)
	}
	all := map[string]bool{}
	for _, t := range teams {
		all[t] = true
	}
	var held []string
	drop := func(id ledger.HolderID) error {
		gone, err := a.drop(ctx, id)
		if err == nil && !gone {
			held = append(held, string(id))
		}
		return err
	}
	for after := ""; ; {
		keys, err := a.Catalog.Keys(ctx, catalog.Owner{Org: org}, after, page)
		if err != nil {
			return err
		}
		for _, k := range keys {
			if err := drop(ledger.Key(k.ID)); err != nil {
				return err
			}
			if _, known := all[k.Team]; known {
				continue
			}
			// A team that was deleted before, or that lives in another organization.
			now, _, err := a.Directory.Team(ctx, k.Team)
			if err != nil {
				return err
			}
			all[k.Team] = now == "" || now == org
		}
		if len(keys) < page {
			break
		}
		after = keys[len(keys)-1].ID
	}
	for t, its := range all {
		if !its {
			continue
		}
		if err := a.pages(ctx, string(ledger.Member(t, "")), func(holders []ledger.Holder) error {
			for _, h := range holders {
				if err := drop(h.ID); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return err
		}
		if err := drop(ledger.Team(t)); err != nil {
			return err
		}
	}
	if err := drop(ledger.Org(org)); err != nil {
		return err
	}
	if len(held) > 0 {
		return fmt.Errorf("%w: %s", ErrHeld, strings.Join(held[:min(5, len(held))], ", "))
	}
	return a.Catalog.DropKeys(ctx, org)
}
