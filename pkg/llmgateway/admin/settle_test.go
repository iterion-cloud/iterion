package admin

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/llmgateway/catalog"
	"github.com/iterion-cloud/iterion/pkg/llmgateway/ledger"
)

// has checks the stops of a holder.
func (r *rig) has(id ledger.HolderID, want ...ledger.Stop) {
	r.Helper()
	got := slices.Sorted(maps.Keys(r.read(id).Stops))
	slices.Sort(want)
	if !slices.Equal(got, want) {
		r.Errorf("%s is stopped by %v, want %v", id, got, want)
	}
}

// Each end closes the access before iterion writes it, and says why after.
func TestWhatEndsInIterionClosesTheAccess(t *testing.T) {
	member := ledger.Member("t1", "u1")
	for name, c := range map[string]struct {
		holder    ledger.HolderID
		end, undo func(d *directory)
		why       ledger.Stop
		back      bool // undoing it opens the access again
	}{
		"a member leaves a team": {
			holder: member, why: ledger.StopRemoved,
			end: func(d *directory) { delete(d.members, "t1/u1") }, undo: func(d *directory) { d.members["t1/u1"] = true },
		},
		"an account is disabled": {
			holder: member, why: ledger.StopAccount, back: true,
			end: func(d *directory) { d.members["t1/u1"] = false }, undo: func(d *directory) { d.members["t1/u1"] = true },
		},
		"a team is suspended": {
			holder: ledger.Team("t1"), why: ledger.StopInactive, back: true,
			end: func(d *directory) { d.teams["t1"] = team{"o1", false} }, undo: func(d *directory) { d.teams["t1"] = team{"o1", true} },
		},
		"a team is deleted": {
			holder: ledger.Team("t1"), why: ledger.StopInactive, back: true,
			end: func(d *directory) { delete(d.teams, "t1") }, undo: func(d *directory) { d.teams["t1"] = team{"o1", true} },
		},
		"an organization is suspended": {
			holder: ledger.Org("o1"), why: ledger.StopInactive, back: true,
			end: func(d *directory) { d.orgs["o1"] = false }, undo: func(d *directory) { d.orgs["o1"] = true },
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			_, secret := r.issue(NewKey{Request: "r1", Team: "t1", Member: "u1"})
			wants := func(passes bool, when string) {
				t.Helper()
				if r.passes(secret) != passes {
					t.Errorf("%s, the key passes: %v", when, !passes)
				}
			}
			r.must(r.Ending(t.Context(), "e1", one(c.holder), "root"))
			r.has(c.holder, ledger.Ending("e1"))
			wants(false, "before iterion writes")

			// Refused or lost in iterion: the access is as it was.
			r.must(r.Settle(t.Context(), "e1", one(c.holder)))
			r.has(c.holder)
			wants(true, "after an end that was refused")

			r.must(r.Ending(t.Context(), "e1", one(c.holder), "root"))
			c.end(r.dir)
			r.must(r.Settle(t.Context(), "e1", one(c.holder)))
			r.has(c.holder, c.why)
			if m := r.read(c.holder).Stops[c.why]; m.By != "root" || time.Since(m.At) > time.Minute {
				t.Errorf("it was closed by %+v", m)
			}
			wants(false, "after the end")
			// Settled again, it still says who ended it and when.
			first := r.read(c.holder)
			r.must(r.Settle(t.Context(), "e1", one(c.holder)))
			if again := r.read(c.holder); again.Stops[c.why] != first.Stops[c.why] || again.Rev == first.Rev {
				t.Errorf("settled again: %+v, then %+v", first, again)
			}

			c.undo(r.dir)
			r.must(r.Settle(t.Context(), "e1", one(c.holder)))
			if wants(c.back, "after the return"); c.back {
				r.has(c.holder)
			} else {
				r.has(c.holder, c.why)
			}
		})
	}
}

// refusing fails to close one holder.
type refusing struct {
	ledger.Store
	who ledger.HolderID
	why error
}

func (f refusing) Stop(ctx context.Context, id ledger.HolderID, s ledger.Stop, m ledger.Mark) error {
	if id == f.who {
		return f.why
	}
	return f.Store.Stop(ctx, id, s, m)
}

func TestAnAccountIsClosedInEveryTeam(t *testing.T) {
	r := newRig(t)
	var holders []ledger.HolderID
	for i := range 3 * atOnce {
		team := fmt.Sprint("m", i)
		r.dir.members[team+"/u1"] = true
		holders = append(holders, ledger.Member(team, "u1"))
	}
	r.must(r.Ending(t.Context(), "e1", holders, "root"))
	for _, h := range holders {
		r.has(h, ledger.Ending("e1"), ledger.StopUnset)
	}
	for m := range r.dir.members {
		r.dir.members[m] = false
	}
	r.must(r.Settle(t.Context(), "e1", holders))
	for _, h := range holders {
		r.has(h, ledger.StopAccount, ledger.StopUnset)
	}
	// One that cannot be closed is an end that cannot be made.
	r.Ledger = refusing{r.Ledger, holders[5], errors.New("no majority")}
	r.wants(r.Ending(t.Context(), "e1", holders, "root"), r.Ledger.(refusing).why)
}

// An organization without a budget is suspended, then active again.
func TestSettlingOpensNothingNobodyOpened(t *testing.T) {
	r := newRig(t)
	r.must(r.Ending(t.Context(), "e1", one(ledger.Org("o2")), "root"))
	r.dir.orgs["o2"] = false
	r.must(r.Settle(t.Context(), "e1", one(ledger.Org("o2"))))
	r.dir.orgs["o2"] = true
	r.must(r.Settle(t.Context(), "e1", one(ledger.Org("o2"))))
	r.has(ledger.Org("o2"), ledger.StopUnset)
	// Nobody there, nothing ended: no holder either.
	r.must(r.Settle(t.Context(), "e1", one(ledger.Team("t2"))))
	if h := r.read(ledger.Team("t2")); h.Rev != 0 {
		t.Errorf("settling created %+v", h)
	}
}

// An account that is active again is settled while it is disabled once more, or
// leaves: whatever the order, the later end wins, the access never opens after it,
// and nobody is told of a conflict.
func TestAnEndWinsOverTheSettlingOfAReturn(t *testing.T) {
	member, over := ledger.Member("t1", "u1"), false
	ending := func(r *rig) { r.must(r.Ending(r.Context(), "e1", one(member), "root")) }
	settle := func(r *rig) { r.must(r.Settle(r.Context(), "e1", one(member))); over = true }
	returned := func(r *rig) {
		over = false
		r.must(r.OpenMember(r.Context(), "t1", "u1"))
		r.stops(member, ledger.StopAccount) // active in iterion
	}
	settling := func(r *rig, ctx context.Context, _ int64) error {
		plain := r.Ledger.(steps).Store
		r.Ledger = watched{r.Ledger, func() {
			found, err := plain.Holders(ctx, []ledger.HolderID{member})
			if r.must(err); over && !found[member].Closed() {
				t.Error("the settling opened the access after the end")
			}
		}}
		return r.Settle(ctx, "e1", one(member))
	}
	for how, end := range map[string]func(*rig){
		"is disabled": func(r *rig) { r.dir.members["t1/u1"] = false },
		"leaves":      func(r *rig) { delete(r.dir.members, "t1/u1") },
	} {
		played, passed, left := interleave(t, returned, settling, ending, end, settle)
		if left > 0 || passed != played {
			t.Errorf("the account %s: %d of %d orders left the access open, %d settled the return", how, left, played, passed)
		}
	}
}

// A member who left comes back, and an administrator opens the access again, while
// an end of before is settled: whatever the order, the access stays open.
func TestAReopeningWinsOverTheSettlingOfAnOldEnd(t *testing.T) {
	member := ledger.Member("t1", "u1")
	left := func(r *rig) {
		r.must(r.OpenMember(r.Context(), "t1", "u1"))
		r.stops(member, ledger.StopRemoved)
		r.must(r.Ending(r.Context(), "e1", one(member), "root")) // removed twice
		delete(r.dir.members, "t1/u1")
	}
	settling := func(r *rig, ctx context.Context, _ int64) error { return r.Settle(ctx, "e1", one(member)) }
	back := func(r *rig) { r.dir.members["t1/u1"] = true }
	reopen := func(r *rig) { r.must(r.ReopenMember(r.Context(), "t1", "u1", r.read(member).Rev)) }
	played, passed, open := interleave(t, left, settling, back, reopen)
	if open != played || passed != played {
		t.Errorf("%d of %d orders left the access open, %d settled the end", open, played, passed)
	}
}

// timeless is a ledger whose clock cannot be trusted.
type timeless struct{ ledger.Store }

func (timeless) Clock() (time.Time, error) {
	return time.Time{}, errors.New("the two clocks differ by an hour")
}

// The age of an end's stop decides who may lift it, so a server whose clock is
// wrong neither puts one nor judges another's.
func TestAnEndTakesTheClockOfTheDatabase(t *testing.T) {
	r := newRig(t)
	member := ledger.Member("t1", "u1")
	r.must(r.OpenMember(t.Context(), "t1", "u1"))
	plain := r.Ledger
	r.Ledger = timeless{plain}
	if err := r.Ending(t.Context(), "e1", one(member), "root"); err == nil {
		t.Error("an end was dated by a clock that is wrong")
	}
	r.has(member)
	r.must(plain.Stop(t.Context(), member, ledger.Ending("e2"), ledger.Mark{At: time.Now().Add(-2 * endingFor)}))
	r.must(r.Settle(t.Context(), "e1", one(member)))
	r.has(member, ledger.Ending("e2"))
	// What closes for good does not wait for a clock.
	delete(r.dir.members, "t1/u1")
	r.must(r.Settle(t.Context(), "e2", one(member)))
	r.has(member, ledger.StopRemoved)
	if m := r.read(member).Stops[ledger.StopRemoved]; time.Since(m.At) > time.Minute {
		t.Errorf("removed at %s", m.At)
	}
}

// Two ends of one access at the same time do not lift each other's stop, and the
// reconciliation leaves the one that is being written.
func TestTwoEndsAtOnce(t *testing.T) {
	r := newRig(t)
	member := ledger.Member("t1", "u1")
	r.must(r.OpenMember(t.Context(), "t1", "u1"))
	begin := func(end, by string) { r.must(r.Ending(t.Context(), end, one(member), by)) }
	begin("e1", "ann")
	begin("e2", "bob")
	r.must(r.Settle(t.Context(), "e1", one(member))) // given up
	r.has(member, ledger.Ending("e2"))
	// One whose process died long ago.
	old := ledger.Mark{At: time.Now().Add(-2 * endingFor), By: "cid"}
	r.must(r.Ledger.Stop(t.Context(), member, ledger.Ending("e0"), old))
	done, err := r.Reconcile(t.Context(), Orphans{})
	if r.must(err); done != (Reconciled{Settled: 1}) {
		t.Errorf("reconciled %+v", done)
	}
	r.has(member, ledger.Ending("e2"))
	delete(r.dir.members, "t1/u1")
	begin("e3", "dan")
	r.must(r.Settle(t.Context(), "e2", one(member)))
	r.has(member, ledger.Ending("e3"), ledger.StopRemoved)
	if m := r.read(member).Stops[ledger.StopRemoved]; m.By != "bob" {
		t.Errorf("removed by %q", m.By)
	}
	r.must(r.Settle(t.Context(), "e3", one(member)))
	r.has(member, ledger.StopRemoved)
	// More dead ends than a settling tries again after a conflict.
	for i := range 15 {
		r.must(r.Ledger.Stop(t.Context(), member, ledger.Ending(fmt.Sprint("d", i)), old))
	}
	_, err = r.Reconcile(t.Context(), Orphans{})
	r.must(err)
	r.has(member, ledger.StopRemoved)
}

// watched looks after every write of a settling.
type watched struct {
	ledger.Store
	look func()
}

func (w watched) StopAt(ctx context.Context, id ledger.HolderID, rev int64, s ledger.Stop, m ledger.Mark) error {
	defer w.look()
	return w.Store.StopAt(ctx, id, rev, s, m)
}

func (w watched) Lift(ctx context.Context, id ledger.HolderID, rev int64, s ledger.Stop) error {
	defer w.look()
	return w.Store.Lift(ctx, id, rev, s)
}

// The stop that waits for iterion goes after the one that iterion gives.
func TestSettlingAnEndNeverOpensTheAccess(t *testing.T) {
	r := newRig(t)
	member := ledger.Member("t1", "u1")
	r.must(r.OpenMember(t.Context(), "t1", "u1"))
	r.must(r.Ending(t.Context(), "e1", one(member), "root"))
	delete(r.dir.members, "t1/u1")
	writes := 0
	r.Ledger = watched{r.Ledger, func() {
		if writes++; !r.read(member).Closed() {
			t.Errorf("the access is open after write %d", writes)
		}
	}}
	r.must(r.Settle(t.Context(), "e1", one(member)))
	if r.has(member, ledger.StopRemoved); writes != 2 {
		t.Errorf("%d writes", writes)
	}
}

// No answer from iterion is not an absence.
func TestSettlingWaitsForIterion(t *testing.T) {
	r := newRig(t)
	r.must(r.OpenMember(t.Context(), "t1", "u1"))
	r.dir.err = errors.New("iterion does not answer")
	r.wants(r.Settle(t.Context(), "e1", []ledger.HolderID{ledger.Member("t1", "u1"), ledger.Team("t1"), ledger.Org("o1")}), r.dir.err)
	_, err := r.Reconcile(t.Context(), Orphans{})
	r.wants(err, r.dir.err)
	r.has(ledger.Member("t1", "u1"))
}

func TestTheReconciliationSettlesWhatNobodyDid(t *testing.T) {
	r := newRig(t)
	for i := range 3 * page / 2 { // more than a page, and two teams side by side
		r.must(r.Ledger.Configure(t.Context(), ledger.Member("t0", string(rune('a'+i%26))+time.Duration(i).String()), 0, ledger.Settings{}))
	}
	_, secret := r.issue(NewKey{Request: "r1", Team: "t1", Member: "u1"})
	r.must(r.Ledger.Configure(t.Context(), ledger.Team("t2"), 0, ledger.Settings{}))
	r.must(r.Ledger.Configure(t.Context(), ledger.Org("o2"), 0, ledger.Settings{}))
	done, err := r.Reconcile(t.Context(), Orphans{})
	if r.must(err); done != (Reconciled{Dropped: 3 * page / 2}) {
		t.Errorf("a team iterion does not have: %+v", done)
	}
	if !r.passes(secret) {
		t.Error("a reconciliation closed a member who is there")
	}
	// Paths that skipped the gateway.
	delete(r.dir.members, "t1/u1")
	r.dir.teams["t2"] = team{"o2", false}
	r.dir.orgs["o2"] = false
	// A departure whose process died, and one that is being written.
	old := ledger.Mark{At: time.Now().Add(-2 * endingFor), By: "ann"}
	r.must(r.Ledger.Stop(t.Context(), ledger.Team("t1"), ledger.Ending("e1"), old))
	r.must(r.Ledger.Stop(t.Context(), ledger.Member("t1", "u1"), ledger.Ending("e1"), old))
	r.must(r.Ending(t.Context(), "e1", one(ledger.Org("o1")), "ann"))
	done, err = r.Reconcile(t.Context(), Orphans{})
	if r.must(err); done != (Reconciled{Settled: 4}) {
		t.Errorf("reconciled %+v", done)
	}
	r.has(ledger.Member("t1", "u1"), ledger.StopRemoved)
	if m := r.read(ledger.Member("t1", "u1")).Stops[ledger.StopRemoved]; m.By != "ann" {
		t.Errorf("the reconciliation forgot who removed the member: %+v", m)
	}
	r.has(ledger.Team("t2"), ledger.StopInactive)
	r.has(ledger.Org("o2"), ledger.StopInactive)
	r.has(ledger.Team("t1"))
	r.has(ledger.Org("o1"), ledger.Ending("e1"))
	r.must(r.Settle(t.Context(), "e1", one(ledger.Org("o1"))))
	if done, err = r.Reconcile(t.Context(), Orphans{}); err != nil || done != (Reconciled{}) {
		t.Errorf("a second time: %+v, %v", done, err)
	}
}

// What a deleted team or a purged organization leaves goes, once its last call is
// settled. Who left a team that is there stays closed.
func TestTheReconciliationRemovesWhatIsNoMore(t *testing.T) {
	r := newRig(t)
	k, _ := r.issue(NewKey{Request: "r1", Team: "t1", Member: "u1"})
	r.stops(ledger.Member("t2", "u1"), ledger.StopRemoved)
	call, err := r.led.Admit(t.Context(), ledger.Call{Holders: k.Holders(), Held: 1})
	r.must(err)
	r.dir.teams, r.dir.orgs, r.dir.members = map[string]team{"t2": {"o2", true}}, map[string]bool{"o2": true}, nil
	there := func() (ids []ledger.HolderID) {
		all, err := r.Ledger.HoldersFrom(t.Context(), "", "", 100)
		r.must(err)
		for _, h := range all {
			ids = append(ids, h.ID)
		}
		return ids
	}
	done, err := r.Reconcile(t.Context(), Orphans{})
	if r.must(err); done != (Reconciled{KeysOff: 1}) || len(there()) != 6 {
		t.Errorf("during a call: %+v, %v", done, there())
	}
	r.has(ledger.Org("o1"), ledger.StopInactive)
	r.must(r.led.Settle(t.Context(), call, ledger.Outcome{Amount: 1}))
	done, err = r.Reconcile(t.Context(), Orphans{})
	want := []ledger.HolderID{ledger.Global, ledger.Key(k.ID), ledger.Member("t2", "u1")}
	if r.must(err); done != (Reconciled{Dropped: 3}) || !slices.Equal(there(), want) {
		t.Errorf("after it: %+v, %v", done, there())
	}
}

func TestTheReconciliationOfKeys(t *testing.T) {
	r := newRig(t)
	k, secret := r.issue(NewKey{Request: "r1", Team: "t1"})
	lost := ledger.Key("k-lost")
	r.must(r.Ledger.Configure(t.Context(), lost, 0, ledger.Settings{}))
	seen := Orphans{}
	done, err := r.Reconcile(t.Context(), seen)
	if r.must(err); done != (Reconciled{}) || len(seen) != 1 {
		t.Errorf("a holder whose key may be on its way: %+v, %v", done, seen)
	}
	// The key came meanwhile: it is forgotten.
	seen[ledger.Key(k.ID)] = time.Now().Add(-2 * orphanFor)
	seen[lost] = time.Now().Add(-2 * orphanFor)
	done, err = r.Reconcile(t.Context(), seen)
	if r.must(err); done != (Reconciled{Dropped: 1}) || len(seen) != 0 {
		t.Errorf("a holder without a key for an hour: %+v, %v", done, seen)
	}
	if h := r.read(lost); h.Rev != 0 || !r.passes(secret) {
		t.Errorf("the holder without a key is %+v, the key passes: %v", h, r.passes(secret))
	}
	// The team is of another organization now.
	r.dir.teams["t1"] = team{"o2", true}
	done, err = r.Reconcile(t.Context(), seen)
	if r.must(err); done != (Reconciled{KeysOff: 1}) || r.passes(secret) {
		t.Errorf("a key of a team that moved: %+v, it passes: %v", done, r.passes(secret))
	}
	if done, err = r.Reconcile(t.Context(), seen); err != nil || done != (Reconciled{}) {
		t.Errorf("a second time: %+v, %v", done, err)
	}
	// Another one lost its team.
	r.must(r.Ledger.Configure(t.Context(), ledger.Org("o2"), 0, ledger.Settings{}))
	r.must(r.Ledger.Configure(t.Context(), ledger.Team("t2"), 0, ledger.Settings{}))
	r.issue(NewKey{Request: "r1", Team: "t2"})
	delete(r.dir.teams, "t2")
	if done, err = r.Reconcile(t.Context(), seen); err != nil || done.KeysOff != 1 {
		t.Errorf("a key without a team: %+v, %v", done, err)
	}
}

func TestThePurgeOfAnOrganization(t *testing.T) {
	r := newRig(t)
	k, secret := r.issue(NewKey{Request: "r1", Team: "t1", Member: "u1"})
	r.must(r.Ledger.Configure(t.Context(), ledger.Org("o2"), 0, ledger.Settings{}))
	r.must(r.Ledger.Configure(t.Context(), ledger.Team("t2"), 0, ledger.Settings{}))
	r.must(r.Ledger.Configure(t.Context(), ledger.Team("t10"), 0, ledger.Settings{}))
	_, other := r.issue(NewKey{Request: "r1", Team: "t2"})
	a, err := r.led.Admit(t.Context(), ledger.Call{Holders: k.Holders(), Held: 1})
	r.must(err)
	r.wants(r.PurgeOrg(t.Context(), "o1", []string{"t1"}), ErrHeld)
	if keys, err := r.Catalog.Keys(t.Context(), catalog.Owner{Org: "o1"}, "", 0); err != nil || len(keys) != 1 {
		t.Errorf("a purge that could not end dropped its keys: %d, %v", len(keys), err)
	}
	if r.passes(secret) {
		t.Error("a key of an organization being purged passes")
	}
	r.must(r.led.Settle(t.Context(), a, ledger.Outcome{Amount: 1}))
	for range 2 {
		r.must(r.PurgeOrg(t.Context(), "o1", []string{"t1"}))
	}
	left, err := r.Ledger.HoldersFrom(t.Context(), "", "", 100)
	r.must(err)
	var ids []ledger.HolderID
	for _, h := range left {
		ids = append(ids, h.ID)
	}
	keys, err := r.Catalog.Keys(t.Context(), catalog.Owner{}, "", 0)
	if r.must(err); len(keys) != 1 || keys[0].Org != "o2" || len(ids) != 5 || !r.passes(other) {
		t.Errorf("after the purge of o1: %d keys, the holders %v", len(keys), ids)
	}
}

// A key that is left from before its team moved does not take the team's budgets
// along.
func TestThePurgeLeavesATeamThatMoved(t *testing.T) {
	r := newRig(t)
	r.issue(NewKey{Request: "r1", Team: "t1", Member: "u1"})
	r.dir.teams["t1"] = team{"o2", true}
	r.must(r.Ledger.Configure(t.Context(), ledger.Org("o2"), 0, ledger.Settings{}))
	_, secret := r.issue(NewKey{Request: "r2", Team: "t1", Member: "u1"})
	r.must(r.PurgeOrg(t.Context(), "o1", nil))
	if !r.passes(secret) {
		t.Error("the purge of its former organization closed the team")
	}
	r.has(ledger.Org("o1"))
	if keys, err := r.Catalog.Keys(t.Context(), catalog.Owner{Org: "o1"}, "", 0); err != nil || len(keys) != 0 {
		t.Errorf("%d keys left, %v", len(keys), err)
	}
	// One that was deleted long ago goes with its organization.
	r = newRig(t)
	r.issue(NewKey{Request: "r3", Team: "t1", Member: "u1"})
	delete(r.dir.teams, "t1")
	r.must(r.PurgeOrg(t.Context(), "o1", nil))
	if left, err := r.Ledger.HoldersFrom(t.Context(), "", "", 100); err != nil || len(left) != 1 {
		t.Errorf("left %+v, %v", left, err)
	}
}

// A call nobody settled does not keep an organization for ever.
func TestThePurgeSettlesWhatIsOver(t *testing.T) {
	r := newRig(t)
	k, _ := r.issue(NewKey{Request: "r1", Team: "t1"})
	short, err := ledger.New(r.Ledger, ledger.Options{Location: time.UTC, CallFor: time.Millisecond})
	r.must(err)
	_, err = short.Admit(t.Context(), ledger.Call{Holders: k.Holders(), Held: 1})
	r.must(err)
	time.Sleep(5 * time.Millisecond)
	r.must(r.PurgeOrg(t.Context(), "o1", []string{"t1"}))
}
