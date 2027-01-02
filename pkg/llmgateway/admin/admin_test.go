package admin

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/llmgateway/catalog"
	"github.com/iterion-cloud/iterion/pkg/llmgateway/ledger"
	"github.com/iterion-cloud/iterion/pkg/llmgateway/usage"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/pricefeed"
)

// directory is an iterion.
type directory struct {
	orgs    map[string]bool // active
	teams   map[string]team
	members map[string]bool // team/user: the account is active
	err     error
}

type team struct {
	org    string
	active bool
}

func standing(active, there bool) Status {
	switch {
	case !there:
		return Gone
	case !active:
		return Inactive
	}
	return Active
}

func (d *directory) Org(_ context.Context, org string) (Status, error) {
	active, there := d.orgs[org]
	return standing(active, there), d.err
}

func (d *directory) Team(_ context.Context, id string) (string, Status, error) {
	t, there := d.teams[id]
	return t.org, standing(t.active, there), d.err
}

func (d *directory) Members(_ context.Context, team string, users []string) (map[string]bool, error) {
	in := map[string]bool{}
	for _, u := range users {
		if active, there := d.members[team+"/"+u]; there {
			in[u] = active
		}
	}
	return in, d.err
}

func one(h ledger.HolderID) []ledger.HolderID { return []ledger.HolderID{h} }

type rig struct {
	*testing.T
	Admin
	dir *directory
	led *ledger.Ledger
}

// newRig is a gateway open to the team t1 of the organization o1, whose member
// is u1.
func newRig(t *testing.T) *rig {
	t.Helper()
	store := ledger.NewMemory()
	led, err := ledger.New(store, ledger.Options{Location: time.UTC})
	if err != nil {
		t.Fatal(err)
	}
	dir := &directory{
		orgs:    map[string]bool{"o1": true, "o2": true},
		teams:   map[string]team{"t1": {"o1", true}, "t2": {"o2", true}},
		members: map[string]bool{"t1/u1": true},
	}
	r := &rig{T: t, Admin: Admin{Catalog: catalog.NewMemory(), Ledger: store, Directory: dir, Books: led, Installation: &mark{},
		Usage: usage.NewMemory(store, led.Kept(), time.UTC),
		Feeds: pricefeed.NewMemoryConfigStore(), Sealer: aSealer(t), Transport: &company{}, Log: iterlog.Nop()}, dir: dir, led: led}
	for _, h := range []ledger.HolderID{ledger.Global, ledger.Org("o1"), ledger.Team("t1")} {
		r.must(store.Configure(t.Context(), h, 0, ledger.Settings{}))
	}
	return r
}

// twin is the same gateway seen by another request, whose stores a test replaces.
func (r *rig) twin() *rig {
	return &rig{T: r.T, dir: r.dir, led: r.led, Admin: Admin{
		Catalog: r.Catalog, Ledger: r.Ledger, Directory: r.Directory, Books: r.Books, Installation: r.Installation, Feeds: r.Feeds, Usage: r.Usage}}
}

func (r *rig) must(err error) {
	r.Helper()
	if err != nil {
		r.Fatal(err)
	}
}

func (r *rig) wants(err, want error) {
	r.Helper()
	if !errors.Is(err, want) {
		r.Errorf("%v, want %v", err, want)
	}
}

func (r *rig) read(id ledger.HolderID) ledger.Holder {
	r.Helper()
	found, err := r.Ledger.Holders(r.Context(), []ledger.HolderID{id})
	r.must(err)
	return found[id]
}

func (r *rig) stops(id ledger.HolderID, why ledger.Stop) {
	r.Helper()
	r.must(r.Ledger.Stop(r.Context(), id, why, ledger.Mark{At: time.Now(), By: "root"}))
}

// passes is whether a call with this secret would leave.
func (r *rig) passes(secret string) bool {
	r.Helper()
	sum, ok := catalog.SecretDigest(secret)
	if !ok {
		r.Fatalf("%q is not a secret", secret)
	}
	k, err := r.Catalog.KeyByDigest(r.Context(), sum)
	if errors.Is(err, catalog.ErrNotFound) {
		return false
	}
	r.must(err)
	if k.Refuses(sum, time.Now()) != "" {
		return false
	}
	_, err = r.led.Admit(r.Context(), ledger.Call{Holders: k.Holders(), Model: "m", Held: 1})
	var refused *ledger.Refusal
	if err != nil && !errors.As(err, &refused) {
		r.Fatal(err)
	}
	return err == nil
}

func (r *rig) issue(n NewKey) (catalog.Key, string) {
	r.Helper()
	k, secret, err := r.CreateKey(r.Context(), n, "root")
	r.must(err)
	return k, secret
}

func TestAKeyIsIssuedOnce(t *testing.T) {
	r := newRig(t)
	n := NewKey{Request: "r1", Name: "laptop", Team: "t1", Member: "u1", Settings: ledger.Settings{Limits: map[ledger.Period]ledger.Micros{ledger.Day: 5}}}
	k, secret := r.issue(n)
	if k.Org != "o1" || k.By != "root" || k.Name != "laptop" || k.Last4 != secret[len(secret)-4:] || len(k.Digests) != 1 || k.Created.IsZero() {
		t.Errorf("the key %+v", k)
	}
	stored, err := r.Catalog.Key(t.Context(), k.ID)
	if r.must(err); !reflect.DeepEqual(stored, k) {
		t.Errorf("answered %+v\nstored   %+v", k, stored)
	}
	if h := r.read(ledger.Key(k.ID)); h.Limits[ledger.Day] != 5 {
		t.Errorf("the holder %+v", h)
	}
	if strings.Contains(fmt.Sprintf("%+v", stored), secret) {
		t.Error("the catalog keeps the secret")
	}
	if !r.passes(secret) {
		t.Error("the key does not open the gateway")
	}
	// The same request again, after a lost answer.
	n.Name, n.Settings = "other", ledger.Settings{}
	again, none, err := r.CreateKey(t.Context(), n, "root")
	r.wants(err, ErrExists)
	if none != "" || !reflect.DeepEqual(again, k) {
		t.Errorf("repeated, the request got %+v and the secret %q", again, none)
	}
	if h := r.read(ledger.Key(k.ID)); h.Limits[ledger.Day] != 5 || h.Rev != 1 {
		t.Errorf("the repeated request changed the key's limits: %+v", h)
	}
	// Somebody else's request of the same name, or one for somebody else, does
	// not read it.
	r.dir.members["t1/u2"] = true
	for by, member := range map[string]string{"ann": "u1", "root": "u2"} {
		other := n
		other.Member = member
		found, none, err := r.CreateKey(t.Context(), other, by)
		if r.wants(err, ErrExists); none != "" || !reflect.DeepEqual(found, catalog.Key{}) {
			t.Errorf("%s asking for %s got %+v", by, member, found)
		}
	}
	r.must(r.RevokeKey(t.Context(), k.ID, "root"))
	_, _, err = r.CreateKey(t.Context(), n, "root")
	r.wants(err, ErrExists)
	if left, err := r.Ledger.HoldersFrom(t.Context(), "key:", "", 9); err != nil || len(left) != 1 {
		t.Errorf("the same request again and again left %d holders (%v)", len(left), err)
	}
	// Another team's request of the same name is another request, and learns
	// nothing of this one.
	r.dir.teams["t3"] = team{"o1", true}
	r.must(r.Ledger.Configure(t.Context(), ledger.Team("t3"), 0, ledger.Settings{}))
	if other, _ := r.issue(NewKey{Request: "r1", Team: "t3"}); other.ID == k.ID || other.Team != "t3" {
		t.Errorf("the other team got %+v", other)
	}
}

// putting runs before each PutKey.
type putting struct {
	catalog.Store
	before func() error
}

func (c *putting) PutKey(ctx context.Context, k catalog.Key) error {
	if c.before != nil {
		before := c.before
		c.before = nil
		if err := before(); err != nil {
			return err
		}
	}
	return c.Store.PutKey(ctx, k)
}

func TestACreationThatStoppedHalfwayIsMadeAgain(t *testing.T) {
	r := newRig(t)
	killed := errors.New("the pod was killed")
	r.Catalog = &putting{r.Catalog, func() error { return killed }}
	n := NewKey{Request: "r1", Team: "t1", Settings: ledger.Settings{Models: []string{"m"}}}
	_, secret, err := r.CreateKey(t.Context(), n, "root")
	r.wants(err, killed)
	if secret != "" {
		t.Error("a key that was not written has a secret")
	}
	if _, secret = r.issue(n); !r.passes(secret) {
		t.Error("the second try gave a key that does not work")
	}
}

// The same request twice at once, the second with other limits: the key that
// comes out has the limits, the name and the secret of one of them.
func TestTwoCreationsDoNotMix(t *testing.T) {
	r := newRig(t)
	plain := r.twin()
	limits := func(v ledger.Micros) ledger.Settings {
		return ledger.Settings{Limits: map[ledger.Period]ledger.Micros{ledger.Day: v}}
	}
	var won catalog.Key
	var works string
	r.Catalog = &putting{plain.Catalog, func() (err error) {
		won, works, err = plain.CreateKey(t.Context(), NewKey{Request: "r1", Name: "second", Team: "t1", Settings: limits(7)}, "root")
		return err
	}}
	k, secret, err := r.CreateKey(t.Context(), NewKey{Request: "r1", Name: "first", Team: "t1", Settings: limits(5)}, "root")
	r.wants(err, ErrExists)
	if secret != "" || k.ID != won.ID || k.Name != "second" || r.read(ledger.Key(k.ID)).Limits[ledger.Day] != 7 || !r.passes(works) {
		t.Errorf("the two requests gave %+v with %+v, and the secret %q", k, r.read(ledger.Key(k.ID)), secret)
	}
	keys, err := plain.Catalog.Keys(t.Context(), catalog.Owner{Team: "t1"}, "", 0)
	r.must(err)
	left, err := plain.Ledger.HoldersFrom(t.Context(), "key:", "", 9)
	if r.must(err); len(keys) != 1 || len(left) != 1 {
		t.Errorf("one request left %d keys and %d holders", len(keys), len(left))
	}
}

func TestWhoMayHaveAKey(t *testing.T) {
	bad := errors.New("iterion does not answer")
	for name, c := range map[string]struct {
		set  func(r *rig)
		key  NewKey
		want error
	}{
		"a team iterion does not have":   {key: NewKey{Team: "t9"}, want: ErrGone},
		"somebody of another team":       {key: NewKey{Team: "t1", Member: "u2"}, want: ErrGone},
		"a team that iterion suspended":  {set: func(r *rig) { r.dir.teams["t1"] = team{"o1", false} }, key: NewKey{Team: "t1"}, want: ErrGone},
		"an organization it suspended":   {set: func(r *rig) { r.dir.orgs["o1"] = false }, key: NewKey{Team: "t1"}, want: ErrGone},
		"a disabled account":             {set: func(r *rig) { r.dir.members["t1/u1"] = false }, key: NewKey{Team: "t1", Member: "u1"}, want: ErrGone},
		"a team without access":          {key: NewKey{Team: "t2"}, want: ErrNoAccess},
		"an organization without access": {set: func(r *rig) { r.dir.teams["t1"] = team{"o2", true} }, key: NewKey{Team: "t1"}, want: ErrNoAccess},
		"a team that is suspended":       {set: func(r *rig) { r.stops(ledger.Team("t1"), ledger.StopInactive) }, key: NewKey{Team: "t1"}, want: ErrNoAccess},
		"a team only a stop created": {set: func(r *rig) {
			r.must(r.Ledger.Configure(r.Context(), ledger.Org("o2"), 0, ledger.Settings{}))
			r.stops(ledger.Team("t2"), ledger.StopPaused)
		}, key: NewKey{Team: "t2"}, want: ErrNoAccess},
		"a member who left and came back": {set: func(r *rig) { r.stops(ledger.Member("t1", "u1"), ledger.StopRemoved) }, key: NewKey{Team: "t1", Member: "u1"}, want: ErrClosed},
		"an iterion that does not answer": {set: func(r *rig) { r.dir.err = bad }, key: NewKey{Team: "t1", Member: "u1"}, want: bad},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			if c.set != nil {
				c.set(r)
			}
			c.key.Request = "r1"
			_, secret, err := r.CreateKey(t.Context(), c.key, "root")
			r.wants(err, c.want)
			keys, err := r.Catalog.Keys(t.Context(), catalog.Owner{}, "", 0)
			if r.must(err); secret != "" || len(keys) > 0 {
				t.Errorf("a refused key was written: %+v", keys)
			}
		})
	}
	r := newRig(t)
	for _, n := range []NewKey{{Team: "t1"}, {Request: "a/b", Team: "t1"}, {Request: "r1", Team: "t1", Member: "u1", Bot: "b"}, {Request: "r1", Team: "t1", Name: "a\nb"}} {
		if _, _, err := r.CreateKey(t.Context(), n, "root"); err == nil {
			t.Errorf("%+v was issued", n)
		}
		if left, err := r.Ledger.HoldersFrom(t.Context(), "key:", "", 1); err != nil || len(left) > 0 {
			t.Errorf("%+v was refused and left %+v (%v)", n, left, err)
		}
	}
	// A paused team prepares its keys.
	r.stops(ledger.Team("t1"), ledger.StopPaused)
	if _, secret := r.issue(NewKey{Request: "r1", Team: "t1"}); r.passes(secret) {
		t.Error("the key of a paused team works")
	}
}

func TestRotation(t *testing.T) {
	r := newRig(t)
	k, first := r.issue(NewKey{Request: "r1", Team: "t1"})
	k, second, err := r.RotateKey(t.Context(), k.ID, k.Rev, time.Hour)
	r.must(err)
	if !r.passes(first) || !r.passes(second) || k.Last4 != second[len(second)-4:] || k.Digests[1].Until.IsZero() || !k.Digests[0].Until.IsZero() {
		t.Errorf("during the overlap: %+v", k)
	}
	// A rotation during an overlap leaves two secrets, not three.
	k, third, err := r.RotateKey(t.Context(), k.ID, k.Rev, time.Hour)
	r.must(err)
	if r.passes(first) || !r.passes(second) || !r.passes(third) {
		t.Errorf("after two rotations: %+v", k)
	}
	k, err = r.EndOverlap(t.Context(), k.ID, k.Rev)
	r.must(err)
	if r.passes(second) || !r.passes(third) {
		t.Errorf("after the end of the overlap: %+v", k)
	}
	k, fourth, err := r.RotateKey(t.Context(), k.ID, k.Rev, 0)
	r.must(err)
	if r.passes(third) || !r.passes(fourth) || len(k.Digests) != 1 {
		t.Errorf("after a rotation without an overlap: %+v", k)
	}
	_, short, err := r.RotateKey(t.Context(), k.ID, k.Rev, 30*time.Millisecond)
	r.must(err)
	if time.Sleep(60 * time.Millisecond); r.passes(fourth) || !r.passes(short) {
		t.Error("a secret outlived its overlap")
	}
	if _, secret, err := r.RotateKey(t.Context(), k.ID, 99, -1); err == nil || secret != "" {
		t.Error("a negative overlap was taken")
	}
}

func TestTheLifeOfAKey(t *testing.T) {
	r := newRig(t)
	k, secret := r.issue(NewKey{Request: "r1", Team: "t1"})
	read := k.Rev
	// The reconciliation turns off the keys of a team that changed organization.
	r.must(r.Catalog.StopKey(t.Context(), k.ID, r.mark("ann"), false))
	if r.passes(secret) {
		t.Error("a disabled key works")
	}
	edits := map[string]func(rev int64) error{
		"edit":    func(rev int64) error { _, err := r.EditKey(t.Context(), k.ID, rev, "n", time.Time{}); return err },
		"rotate":  func(rev int64) error { _, _, err := r.RotateKey(t.Context(), k.ID, rev, 0); return err },
		"overlap": func(rev int64) error { _, err := r.EndOverlap(t.Context(), k.ID, rev); return err },
	}
	for name, edit := range edits {
		if err := edit(read); !errors.Is(err, catalog.ErrConflict) {
			t.Errorf("%s did not see that the key was disabled: %v", name, err)
		}
	}
	k, err := r.Catalog.Key(t.Context(), k.ID)
	if r.must(err); k.Disabled == nil || k.Disabled.By != "ann" || time.Since(k.Disabled.At) > time.Minute {
		t.Errorf("the disabled key %+v", k)
	}
	if _, secret, err := r.RotateKey(t.Context(), k.ID, k.Rev, 0); !errors.Is(err, ErrDisabled) || secret != "" {
		t.Errorf("a disabled key got a secret that opens nothing: %v", err)
	}
	r.must(r.RevokeKey(t.Context(), k.ID, "ann"))
	if gone, err := r.Catalog.Key(t.Context(), k.ID); err != nil || gone.Revoked == nil {
		t.Errorf("revoked %+v, %v", gone, err)
	} else if _, _, err := r.RotateKey(t.Context(), k.ID, gone.Rev, 0); !errors.Is(err, catalog.ErrRevoked) {
		t.Errorf("a key both disabled and revoked: %v", err)
	}
	k, secret = r.issue(NewKey{Request: "r2", Team: "t1"})
	end := time.Now().Add(-time.Second).UTC().Truncate(time.Millisecond)
	k, err = r.EditKey(t.Context(), k.ID, k.Rev, "old", end)
	if r.must(err); k.Name != "old" || !k.Expires.Equal(end) || r.passes(secret) {
		t.Errorf("the key that ended %+v", k)
	}
	r.must(r.RevokeKey(t.Context(), k.ID, "ann"))
	k, err = r.Catalog.Key(t.Context(), k.ID)
	r.must(err)
	for name, edit := range edits {
		if err := edit(k.Rev); !errors.Is(err, catalog.ErrRevoked) {
			t.Errorf("%s of a revoked key: %v", name, err)
		}
	}
	r.wants(r.RevokeKey(t.Context(), "k9", "ann"), catalog.ErrNotFound)
}

// steps runs a departure between the operations of an opening.
type steps struct {
	ledger.Store
	Directory
	next func()
}

func (s steps) Holders(ctx context.Context, ids []ledger.HolderID) (map[ledger.HolderID]ledger.Holder, error) {
	s.next()
	return s.Store.Holders(ctx, ids)
}

func (s steps) Configure(ctx context.Context, h ledger.HolderID, rev int64, v ledger.Settings) error {
	s.next()
	return s.Store.Configure(ctx, h, rev, v)
}

func (s steps) StopAt(ctx context.Context, h ledger.HolderID, rev int64, why ledger.Stop, m ledger.Mark) error {
	s.next()
	return s.Store.StopAt(ctx, h, rev, why, m)
}

func (s steps) Lift(ctx context.Context, h ledger.HolderID, rev int64, why ledger.Stop) error {
	s.next()
	return s.Store.Lift(ctx, h, rev, why)
}

func (s steps) Members(ctx context.Context, team string, users []string) (map[string]bool, error) {
	s.next()
	return s.Directory.Members(ctx, team, users)
}

// interleave plays a departure between the operations of an opening, in every
// way, and returns how many openings passed and how many left the access open.
// The opening starts by reading the holder, as an administrator's screen does.
func interleave(t *testing.T, before func(*rig), open func(r *rig, ctx context.Context, rev int64) error, departure ...func(*rig)) (played, passed, left int) {
	const slots = 6 // before each operation of the opening, then after it
	member := ledger.Member("t1", "u1")
	var play func(at []int)
	play = func(at []int) {
		if len(at) < len(departure) {
			first := 0
			if len(at) > 0 {
				first = at[len(at)-1]
			}
			for slot := first; slot <= slots; slot++ {
				play(append(slices.Clone(at), slot))
			}
			return
		}
		r := newRig(t)
		before(r)
		slot, done := 0, 0
		next := func() {
			for done < len(at) && at[done] <= slot {
				departure[done](r)
				done++
			}
			slot++
		}
		plain, dir := r.Ledger, r.Directory
		// The departure writes the plain stores: only the opening has steps.
		o := r.twin()
		s := steps{Store: plain, Directory: dir, next: next}
		o.Ledger, o.Directory = s, s
		found, err := s.Holders(t.Context(), []ledger.HolderID{member})
		r.must(err)
		if err := open(o, t.Context(), found[member].Rev); err == nil {
			passed++
		}
		slot = slots
		next()
		played++
		if h := r.read(member); !h.Closed() {
			left++
			t.Logf("a departure at %v left %+v", at, h)
		}
	}
	play(nil)
	return played, passed, left
}

func TestADepartureWinsOverEveryOpening(t *testing.T) {
	member := ledger.Member("t1", "u1")
	ending := func(r *rig) { r.must(r.Ending(r.Context(), "e1", one(member), "root")) }
	leave := func(r *rig) { delete(r.dir.members, "t1/u1") }
	disable := func(r *rig) { r.dir.members["t1/u1"] = false }
	settle := func(r *rig) { r.must(r.Settle(r.Context(), "e1", one(member))) }
	opened := func(r *rig) { r.must(r.OpenMember(r.Context(), "t1", "u1")) }
	back := func(r *rig) { opened(r); r.stops(member, ledger.StopRemoved) }
	open := func(r *rig, ctx context.Context, _ int64) error { return r.OpenMember(ctx, "t1", "u1") }
	reopen := func(r *rig, ctx context.Context, rev int64) error { return r.ReopenMember(ctx, "t1", "u1", rev) }
	for name, c := range map[string]struct {
		before func(*rig)
		open   func(*rig, context.Context, int64) error
	}{
		"the member's first key": {func(*rig) {}, open},
		"another key":            {opened, open},
		"the return of a member": {back, reopen},
	} {
		for how, departure := range map[string][]func(*rig){
			"leaves":                             {ending, leave, settle},
			"is disabled":                        {ending, disable, settle},
			"leaves, and the process dies there": {ending, leave},
			"leaves while others settle":         {ending, settle, ending, leave, settle},
		} {
			played, passed, left := interleave(t, c.before, c.open, departure...)
			if left > 0 {
				t.Errorf("%s, a member %s: %d of %d departures left the access open", name, how, left, played)
			}
			if passed == 0 || passed == played {
				t.Errorf("%s, a member %s: %d of %d openings passed, so one order never happened", name, how, passed, played)
			}
		}
	}
	// The controls forget one step each.
	remove := func(r *rig) { r.stops(member, ledger.StopRemoved) }
	if _, _, left := interleave(t, back, reopen, remove, leave); left == 0 {
		t.Error("with one plain stop, no departure left the access open: the race is not exercised")
	}
	if _, _, left := interleave(t, opened, open, leave); left == 0 {
		t.Error("without a stop, no departure left the access open")
	}
}

// rival lets another administrator write just before the first Configure.
type rival struct {
	ledger.Store
	write func()
}

func (s *rival) Configure(ctx context.Context, h ledger.HolderID, rev int64, v ledger.Settings) error {
	if s.write != nil {
		s.write()
		s.write = nil
	}
	return s.Store.Configure(ctx, h, rev, v)
}

func TestAnOpeningThatFindsAnotherIsDone(t *testing.T) {
	r := newRig(t)
	plain, member := r.Ledger, ledger.Member("t1", "u1")
	r.Ledger = &rival{plain, func() {
		r.must(plain.Configure(t.Context(), member, 0, ledger.Settings{Models: []string{"m"}}))
	}}
	r.must(r.OpenMember(t.Context(), "t1", "u1"))
	if h := r.read(member); h.Rev != 1 || !slices.Equal(h.Models, []string{"m"}) {
		t.Errorf("the other opening was overwritten: %+v", h)
	}
}

// A member starts with what the team gives its new members, whoever opens their
// access, and keeps what an administrator decided for them.
func TestANewMemberStartsWithTheTeamsLimits(t *testing.T) {
	first, second := map[ledger.Period]ledger.Micros{ledger.Month: 50}, map[ledger.Period]ledger.Micros{ledger.Day: 7}
	team, member := ledger.Team("t1"), ledger.Member("t1", "u1")
	give := func(r *rig, limits map[ledger.Period]ledger.Micros) {
		r.must(r.Decide(r.Context(), team, r.read(team).Rev, func(s *ledger.Settings) { s.MemberLimits = limits }))
	}
	open := func(r *rig) { r.must(r.OpenMember(r.Context(), "t1", "u1")) }
	own := func(r *rig) {
		r.must(r.Decide(r.Context(), member, r.read(member).Rev, func(s *ledger.Settings) { s.Limits, s.Models = nil, []string{"m"} }))
	}
	for name, c := range map[string]struct {
		play func(*rig)
		want map[ledger.Period]ledger.Micros
	}{
		"without one":                    {open, nil},
		"their first key":                {func(r *rig) { give(r, first); r.issue(NewKey{Request: "r1", Team: "t1", Member: "u1"}) }, first},
		"a later change":                 {func(r *rig) { give(r, first); open(r); give(r, second); open(r) }, first},
		"an administrator's word before": {func(r *rig) { give(r, first); own(r); open(r) }, nil},
		"a pause of who had nothing before": {func(r *rig) {
			give(r, first)
			r.must(r.Pause(r.Context(), member, "ann"))
			open(r)
		}, first},
		"their return": {func(r *rig) {
			give(r, first)
			open(r)
			r.stops(member, ledger.StopRemoved)
			give(r, second)
			r.must(r.ReopenMember(r.Context(), "t1", "u1", r.read(member).Rev))
			open(r)
		}, first},
	} {
		r := newRig(t)
		c.play(r)
		if h := r.read(member); !maps.Equal(h.Limits, c.want) || !h.Opened() || len(h.MemberLimits) != 0 {
			t.Errorf("%s: %+v, want %v", name, h, c.want)
		}
	}
}

// What a member's return needs, and what it does not undo.
func TestTheReturnOfAMember(t *testing.T) {
	r := newRig(t)
	member := ledger.Member("t1", "u1")
	_, secret := r.issue(NewKey{Request: "r1", Team: "t1", Member: "u1"})
	r.stops(member, ledger.StopRemoved)
	delete(r.dir.members, "t1/u1")
	r.wants(r.ReopenMember(t.Context(), "t1", "u1", r.read(member).Rev), ErrGone)
	r.dir.members["t1/u1"] = true
	if r.passes(secret) {
		t.Error("coming back is enough to open the access")
	}
	r.stops(member, ledger.StopAccount)
	r.must(r.ReopenMember(t.Context(), "t1", "u1", r.read(member).Rev))
	if h := r.read(member); r.passes(secret) || len(h.Stops) != 1 {
		t.Errorf("the return lifted what the account's end put: %+v", h)
	}
	r.must(r.Ledger.Lift(t.Context(), member, r.read(member).Rev, ledger.StopAccount))
	if !r.passes(secret) {
		t.Error("the key of a member who is back does not work")
	}
	r.wants(r.ReopenMember(t.Context(), "t1", "u1", 1), ledger.ErrConflict)
}

// Whoever creates two keys of a new member at once gets both.
func TestConcurrentOpenings(t *testing.T) {
	r := newRig(t)
	errs := make(chan error)
	for i := range 4 {
		go func() {
			_, _, err := r.CreateKey(t.Context(), NewKey{Request: fmt.Sprint("r", i), Team: "t1", Member: "u1"}, "root")
			errs <- err
		}()
	}
	for range 4 {
		if err := <-errs; err != nil {
			t.Error(err)
		}
	}
	keys, err := r.Catalog.Keys(t.Context(), catalog.Owner{Team: "t1", Member: "u1"}, "", 0)
	if r.must(err); len(keys) != 4 || slices.ContainsFunc(keys, func(k catalog.Key) bool { return k.Org != "o1" }) {
		t.Errorf("%+v", keys)
	}
}
