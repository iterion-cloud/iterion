package admin

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/llmgateway/catalog"
	"github.com/iterion-cloud/iterion/pkg/llmgateway/ledger"
)

func limits(p ledger.Period, m ledger.Micros) func(*ledger.Settings) {
	return func(s *ledger.Settings) { s.Limits = map[ledger.Period]ledger.Micros{p: m} }
}

// A budget is opened or changed for whom iterion has and does not hold back, at
// the revision its administrator saw.
func TestDecide(t *testing.T) {
	r := newRig(t)
	ctx := t.Context()
	r.dir.orgs["o3"], r.dir.teams["t3"], r.dir.members["t1/off"] = false, team{"o1", false}, false
	k, _ := r.issue(NewKey{Request: "r1", Team: "t1"})
	revoked, _ := r.issue(NewKey{Request: "r2", Team: "t1"})
	r.must(r.RevokeKey(ctx, revoked.ID, "ann"))
	for id, want := range map[ledger.HolderID]error{
		ledger.Global: nil, ledger.Org("o1"): nil, ledger.Org("o2"): nil, ledger.Org("o3"): ErrGone, ledger.Org("o9"): ErrGone,
		ledger.Team("t1"): nil, ledger.Team("t2"): nil, ledger.Team("t3"): ErrGone, ledger.Team("t9"): ErrGone,
		ledger.Member("t1", "u1"): nil, ledger.Member("t1", "off"): ErrGone, ledger.Member("t1", "u9"): ErrGone, ledger.Member("t2", "u1"): ErrGone,
		ledger.Key(k.ID): nil, ledger.Key(revoked.ID): catalog.ErrRevoked, ledger.Key("k9"): catalog.ErrNotFound,
	} {
		rev := r.read(id).Rev
		if err := r.Decide(ctx, id, rev, limits(ledger.Day, 7)); !errors.Is(err, want) {
			t.Errorf("%s: %v, want %v", id, err, want)
		}
		now := r.read(id)
		if changed := now.Rev != rev; changed != (want == nil) || changed && (now.Limits[ledger.Day] != 7 || !now.Opened()) {
			t.Errorf("%s: %+v after %v", id, now, want)
		}
		if want == nil {
			r.wants(r.Decide(ctx, id, rev, limits(ledger.Day, 8)), ledger.ErrConflict)
		}
	}
	r.wants(r.Decide(ctx, ledger.Global, r.read(ledger.Global).Rev, limits("year", 8)), ErrInvalid)
	r.dir.err = errors.New("no answer")
	if err := r.Decide(ctx, ledger.Org("o1"), r.read(ledger.Org("o1")).Rev, limits(ledger.Day, 9)); !errors.Is(err, r.dir.err) {
		t.Errorf("iterion did not answer: %v", err)
	}
}

// A team that a suspension closed before anybody opened it is not opened by a
// decision made on what was there before.
func TestDecideDoesNotOpenWhatEndsMeanwhile(t *testing.T) {
	r := newRig(t)
	ctx := t.Context()
	id := ledger.Team("t2")
	ended := false
	r.Directory = hooked{r.dir, func() {
		if !ended {
			ended = true
			r.must(r.Ending(ctx, "e1", one(id), "root"))
			r.dir.teams["t2"] = team{"o2", false}
			r.must(r.Settle(ctx, "e1", one(id)))
		}
	}}
	err := r.Decide(ctx, id, 0, func(*ledger.Settings) {})
	if h := r.read(id); !ended || err == nil || h.Opened() || !h.Closed() {
		t.Errorf("%v: %+v", err, h)
	}
	// Iterion answered before the end: the revision tells.
	r2 := newRig(t)
	r2.Directory = after{r2.dir, func() {
		r2.must(r2.Ledger.Stop(ctx, id, ledger.Ending("e1"), ledger.Mark{At: time.Now()}))
	}}
	r2.wants(r2.Decide(ctx, id, 0, func(*ledger.Settings) {}), ledger.ErrConflict)
	if h := r2.read(id); h.Opened() {
		t.Errorf("opened: %+v", h)
	}
}

// A revision that comes true between the read and the write changes nothing: the
// settings that were read are not its own.
func TestDecideKeepsWhatOthersWrote(t *testing.T) {
	r := newRig(t)
	ctx := t.Context()
	id := ledger.Team("t1")
	r.Directory = hooked{r.dir, func() {
		r.must(r.Ledger.Configure(ctx, id, 1, ledger.Settings{MemberKeys: true}))
	}}
	r.wants(r.Decide(ctx, id, 2, limits(ledger.Day, 7)), ledger.ErrConflict)
	if h := r.read(id); h.Limits != nil {
		t.Errorf("the settings of revision 1 were changed at revision 2: %+v", h)
	}
}

// hooked runs a function before iterion answers, and after one once it did.
type hooked struct {
	Directory
	before func()
}

func (h hooked) Team(ctx context.Context, id string) (string, Status, error) {
	h.before()
	return h.Directory.Team(ctx, id)
}

type after struct {
	Directory
	then func()
}

func (a after) Team(ctx context.Context, id string) (string, Status, error) {
	org, s, err := a.Directory.Team(ctx, id)
	a.then()
	return org, s, err
}

func TestAPauseHoldsUntilItIsLiftedAndNothingElseLiftsIt(t *testing.T) {
	r := newRig(t)
	ctx := t.Context()
	_, secret := r.issue(NewKey{Request: "r1", Team: "t1", Member: "u1"})
	for _, id := range []ledger.HolderID{ledger.Global, ledger.Org("o1"), ledger.Team("t1"), ledger.Member("t1", "u1")} {
		r.must(r.Pause(ctx, id, "ann"))
		if r.passes(secret) || r.read(id).Stops[ledger.StopPaused].By != "ann" {
			t.Errorf("%s is paused, and lets a call leave", id)
		}
		r.must(r.Decide(ctx, id, r.read(id).Rev, func(*ledger.Settings) {}))
		r.must(r.Settle(ctx, "", one(id)))
		if r.passes(secret) {
			t.Errorf("a decision lifted the pause of %s", id)
		}
		r.wants(r.Resume(ctx, id, r.read(id).Rev-1), ledger.ErrConflict)
		r.must(r.Resume(ctx, id, r.read(id).Rev))
		if !r.passes(secret) {
			t.Errorf("%s does not let calls leave again", id)
		}
	}
	// The end of a pause does not open what closed. A pause asks nothing of iterion.
	id := ledger.Member("t1", "u1")
	delete(r.dir.members, "t1/u1")
	r.dir.err = errors.New("no answer")
	r.must(r.Pause(ctx, id, "ann"))
	r.dir.err = nil
	r.must(r.Settle(ctx, "", one(id)))
	r.must(r.Resume(ctx, id, r.read(id).Rev))
	if h := r.read(id); !h.Closed() {
		t.Errorf("the end of a pause opened %+v", h)
	}
	// Nobody has a budget by being paused.
	r.wants(r.Pause(ctx, ledger.Org("o9"), "ann"), ErrGone)
	if h := r.read(ledger.Org("o9")); h.Rev != 0 {
		t.Errorf("a pause wrote %+v", h)
	}
	r.must(r.Pause(ctx, ledger.Org("o2"), "ann"))
	r.must(r.Resume(ctx, ledger.Org("o2"), r.read(ledger.Org("o2")).Rev))
	if h := r.read(ledger.Org("o2")); h.Opened() {
		t.Errorf("the end of a pause opened %+v", h)
	}
}

func TestATopUpIsOfTheWindowThatWasSeen(t *testing.T) {
	r := newRig(t)
	ctx := t.Context()
	id := ledger.Org("o1")
	r.must(r.Decide(ctx, id, 1, limits(ledger.Month, 10)))
	month := ledger.WindowsAt(time.Now(), time.UTC)[2].Key
	r.wants(r.TopUp(ctx, id, 2, ledger.Month, "m199901", 5), ledger.ErrWindowOver)
	r.wants(r.TopUp(ctx, id, 1, ledger.Month, month, 5), ledger.ErrConflict)
	r.wants(r.TopUp(ctx, id, 1, ledger.Day, "d", 5), ledger.ErrConflict) // it may have had that limit
	r.wants(r.TopUp(ctx, id, 2, ledger.Day, "d", 5), ErrInvalid)
	r.wants(r.TopUp(ctx, id, 2, ledger.Month, month, -1), ErrInvalid)
	r.wants(r.TopUp(ctx, id, 2, ledger.Month, month, ledger.MaxLimit+1), ErrInvalid)
	r.must(r.TopUp(ctx, id, 2, ledger.Month, month, 5))
	if got := r.read(id).Windows[month].TopUp; got != 5 {
		t.Errorf("topped up by %d", got)
	}
}

// iterion forgets its gateway only once no call can leave through it, and remembers
// it as soon as one can.
func TestRetire(t *testing.T) {
	r := newRig(t)
	ctx := t.Context()
	m := &mark{there: true}
	l := LinkForTest(&r.Admin, m)
	l.installation = &steppedMark{m, func() { t.Error("a removal that is refused touched the mark") }, nil}
	r.wants(l.Retire(ctx, false), ErrOpen)
	l.installation = m
	r.must(r.Pause(ctx, ledger.Global, "ann"))
	r.must(l.Retire(ctx, false))
	r.must(r.Decide(ctx, ledger.Org("o1"), r.read(ledger.Org("o1")).Rev, limits(ledger.Day, 7)))
	if m.there {
		t.Error("the mark is still there")
	}
	r.must(r.Resume(ctx, ledger.Global, r.read(ledger.Global).Rev))
	if !m.there {
		t.Error("the gateway is open, and iterion has none")
	}
	m.err = errors.New("no majority")
	if err := l.Retire(ctx, true); !errors.Is(err, m.err) {
		t.Errorf("the removal failed: %v", err)
	}
	m.err = nil
	r.must(l.Retire(ctx, true))
	if m.there {
		t.Error("the word of an administrator was not taken")
	}

	// A gateway that nobody opened lets nothing through.
	empty := newRig(t)
	empty.Ledger = ledger.NewMemory()
	books, err := ledger.New(empty.Ledger, ledger.Options{Location: time.UTC})
	empty.must(err)
	empty.Books = books
	m = &mark{there: true}
	empty.must(LinkForTest(&empty.Admin, m).Retire(ctx, false))
	empty.must(empty.Decide(ctx, ledger.Global, 0, func(*ledger.Settings) {}))
	if !m.there {
		t.Error("the gateway was opened, and iterion has none")
	}
}

// Whatever becomes of a request that found the gateway open, or opened it, iterion
// remembers it.
func TestAnOpenGatewayIsRememberedWithoutTheRequest(t *testing.T) {
	r := newRig(t)
	m := &mark{there: true}
	l := LinkForTest(&r.Admin, m)
	inner := r.Ledger
	r.must(r.Pause(t.Context(), ledger.Global, "ann"))
	rev := r.read(ledger.Global).Rev

	// Somebody opens it in the middle of a removal whose request is then given up.
	ctx, cancel := context.WithCancel(t.Context())
	l.installation = &steppedMark{m, func() {
		if ctx.Err() == nil {
			r.must(inner.Lift(ctx, ledger.Global, rev, ledger.StopPaused))
			cancel()
		}
	}, nil}
	if err := l.Retire(ctx, false); err == nil || !m.there {
		t.Errorf("a removal that was given up: %v, and the mark is there: %v", err, m.there)
	}

	r.must(r.Pause(t.Context(), ledger.Global, "ann"))
	r.must(LinkForTest(&r.Admin, m).Retire(t.Context(), false))
	lost := errors.New("no answer")
	for name, open := range map[string]func(context.Context, int64) error{
		"the end of a pause": func(ctx context.Context, rev int64) error { return r.Resume(ctx, ledger.Global, rev) },
		"a decision": func(ctx context.Context, rev int64) error {
			return r.Decide(ctx, ledger.Global, rev, func(*ledger.Settings) {})
		},
	} {
		for _, unclear := range []error{nil, lost} {
			m.there = false
			ctx, cancel := context.WithCancel(t.Context())
			r.Ledger = answering{inner, func() error { cancel(); return unclear }}
			if err := open(ctx, r.read(ledger.Global).Rev); !errors.Is(err, unclear) || !m.there {
				t.Errorf("%s that was given up (%v): %v, and the mark is there: %v", name, unclear, err, m.there)
			}
			m.there = false
			r.Ledger = inner
			r.wants(open(t.Context(), r.read(ledger.Global).Rev-1), ledger.ErrConflict)
			if m.there {
				t.Errorf("%s was refused, and wrote the mark", name)
			}
		}
	}
}

// answering says what then returns once a write is made.
type answering struct {
	ledger.Store
	then func() error
}

func (a answering) Lift(ctx context.Context, id ledger.HolderID, rev int64, s ledger.Stop) error {
	return errors.Join(a.Store.Lift(ctx, id, rev, s), a.then())
}

func (a answering) Configure(ctx context.Context, id ledger.HolderID, rev int64, s ledger.Settings) error {
	return errors.Join(a.Store.Configure(ctx, id, rev, s), a.then())
}

// A removal and an opening at the same time, at every point of one within the
// other, whether the removal of the mark is told or not: a gateway that lets calls
// leave is one that iterion remembers.
func TestARemovalNeverForgetsAnOpenGateway(t *testing.T) {
	opened := map[string]bool{}
	for _, inside := range []string{"retire", "resume"} {
		for _, unclear := range []error{nil, errors.New("no answer")} {
			for at := range 6 {
				r := newRig(t)
				ctx := t.Context()
				r.must(r.Pause(ctx, ledger.Global, "ann"))
				rev := r.read(ledger.Global).Rev
				m := &mark{there: true}
				calls, outer := 0, true
				var l *Link
				between := func() {
					if !outer {
						return
					}
					if calls++; calls-1 == at {
						outer = false
						if inside == "retire" {
							_ = l.Retire(ctx, false)
						} else {
							_ = r.Resume(ctx, ledger.Global, rev)
						}
						outer = true
					}
				}
				r.Ledger = stepped{r.Ledger, between}
				l = LinkForTest(&r.Admin, &steppedMark{m, between, unclear})
				if inside == "retire" {
					_ = r.Resume(ctx, ledger.Global, rev)
				} else if err := l.Retire(ctx, false); err == nil && unclear != nil {
					t.Errorf("a removal that got no answer said it was made")
				}
				between() // after its last step
				if h := r.read(ledger.Global); len(h.Stops) == 0 {
					opened[inside] = true
					if !m.there {
						t.Errorf("%s at step %d (%v): the gateway is open, and iterion forgot it", inside, at, unclear)
					}
				}
			}
		}
	}
	if len(opened) != 2 {
		t.Errorf("the gateway was opened within %v only", opened)
	}
}

// stepped runs a function before each step on the ledger, steppedMark before each
// on the mark.
type stepped struct {
	ledger.Store
	before func()
}

func (w stepped) Holders(ctx context.Context, ids []ledger.HolderID) (map[ledger.HolderID]ledger.Holder, error) {
	w.before()
	return w.Store.Holders(ctx, ids)
}

func (w stepped) Lift(ctx context.Context, id ledger.HolderID, rev int64, s ledger.Stop) error {
	w.before()
	return w.Store.Lift(ctx, id, rev, s)
}

type steppedMark struct {
	*mark
	before  func()
	unclear error // of a removal that is made
}

func (w *steppedMark) Install(ctx context.Context) error { w.before(); return w.mark.Install(ctx) }
func (w *steppedMark) Remove(ctx context.Context) error {
	w.before()
	return errors.Join(w.mark.Remove(ctx), w.unclear)
}

// A member asks for a key of their own only while the team lets its members.
func TestAMembersOwnKeyNeedsTheTeamsWord(t *testing.T) {
	r := newRig(t)
	ctx := t.Context()
	id := ledger.Team("t1")
	mine := NewKey{Request: "r1", Team: "t1", Member: "u1", Own: true}
	_, _, err := r.CreateKey(ctx, mine, "u1")
	r.wants(err, ErrMemberKeys)
	if h := r.read(ledger.Member("t1", "u1")); h.Rev != 0 {
		t.Errorf("a refusal opened the member's access: %+v", h)
	}
	r.must(r.Decide(ctx, id, r.read(id).Rev, func(s *ledger.Settings) { s.MemberKeys = true }))
	_, secret, err := r.CreateKey(ctx, mine, "u1")
	r.must(err)
	r.must(r.Decide(ctx, id, r.read(id).Rev, func(s *ledger.Settings) { s.MemberKeys = false }))
	mine.Request = "r2"
	_, _, err = r.CreateKey(ctx, mine, "u1")
	r.wants(err, ErrMemberKeys)
	if !r.passes(secret) {
		t.Error("the key that was issued stopped")
	}
}

// What an administrator asked and no retry makes right says so.
func TestAnInvalidKeyIsRefusedAsSuch(t *testing.T) {
	r := newRig(t)
	ctx := t.Context()
	k, _ := r.issue(NewKey{Request: "r1", Team: "t1"})
	for name, err := range map[string]error{
		"no request": func() error { _, _, err := r.CreateKey(ctx, NewKey{Team: "t1"}, "ann"); return err }(),
		"a name": func() error {
			_, _, err := r.CreateKey(ctx, NewKey{Request: "r2", Team: "t1", Name: strings.Repeat("x", 200)}, "ann")
			return err
		}(),
		"two owners": func() error {
			_, _, err := r.CreateKey(ctx, NewKey{Request: "r2", Team: "t1", Member: "u1", Bot: "b"}, "ann")
			return err
		}(),
		"a limit": func() error {
			_, _, err := r.CreateKey(ctx, NewKey{Request: "r2", Team: "t1", Settings: ledger.Settings{Limits: map[ledger.Period]ledger.Micros{ledger.Day: -1}}}, "ann")
			return err
		}(),
		"a new name": func() error { _, err := r.EditKey(ctx, k.ID, k.Rev, " x", time.Time{}); return err }(),
		"an overlap": func() error { _, _, err := r.RotateKey(ctx, k.ID, k.Rev, -1); return err }(),
	} {
		if !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if keys, err := r.Catalog.Keys(ctx, catalog.Owner{}, "", 0); err != nil || len(keys) != 1 {
		t.Errorf("%d keys, %v", len(keys), err)
	}
}
