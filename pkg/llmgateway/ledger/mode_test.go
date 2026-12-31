package ledger

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/mongo"
)

func TestTheModeTrustsAPrimaryAloneOnlyAfterTheWait(t *testing.T) {
	at := func(s int) time.Time { return time.Unix(int64(1000+s), 0) }
	type step struct {
		sec  int
		do   string // "majority", "failed", "gone", or the term of a primary alone
		want Mode
	}
	for _, c := range []struct {
		name   string
		strict bool
		steps  []step
	}{
		{"a lost secondary", false, []step{
			{0, "majority", ModeMajority}, {1, "failed", ModeRefusing}, {1, "p1", ModeRefusing},
			{15, "p1", ModeRefusing}, {16, "p1", ModeDegraded}, {17, "failed", ModeDegraded},
			{18, "p1", ModeDegraded}, {19, "majority", ModeMajority},
		}},
		{"strict never trusts it", true, []step{
			{0, "majority", ModeMajority}, {1, "failed", ModeRefusing}, {1, "p1", ModeRefusing},
			{60, "p1", ModeRefusing}, {61, "majority", ModeMajority},
		}},
		{"a majority starts the wait again", false, []step{
			{0, "failed", ModeRefusing}, {0, "p1", ModeRefusing}, {10, "majority", ModeMajority},
			{11, "failed", ModeRefusing}, {16, "p1", ModeRefusing}, {30, "p1", ModeRefusing}, {31, "p1", ModeDegraded},
		}},
		{"so does another primary", false, []step{
			{0, "failed", ModeRefusing}, {0, "p1", ModeRefusing}, {14, "p2", ModeRefusing},
			{28, "p2", ModeRefusing}, {29, "p2", ModeDegraded}, {40, "p3", ModeRefusing}, {55, "p3", ModeDegraded},
		}},
		{"a trusted primary that disappears", false, []step{
			{0, "failed", ModeRefusing}, {0, "p1", ModeRefusing}, {15, "p1", ModeDegraded},
			{16, "gone", ModeRefusing}, {17, "p1", ModeDegraded}, {18, "gone", ModeRefusing},
			{19, "p2", ModeRefusing}, {33, "p2", ModeRefusing}, {34, "p2", ModeDegraded},
		}},
		{"no primary at all, then one", false, []step{
			{0, "failed", ModeRefusing}, {60, "failed", ModeRefusing}, {61, "p2", ModeRefusing}, {75, "p2", ModeRefusing},
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			m := mode{strict: c.strict, after: 15 * time.Second}
			for i, s := range c.steps {
				switch s.do {
				case "majority":
					m.majority(at(s.sec))
				case "failed":
					m.failed(at(s.sec))
				case "gone":
					m.gone(at(s.sec))
				default:
					m.alone(at(s.sec), s.do)
				}
				if got := m.current().Mode; got != s.want {
					t.Fatalf("step %d (%s at %ds): mode %s, want %s", i, s.do, s.sec, got, s.want)
				}
			}
		})
	}
}

// A write the primary did not answer ends the trust at once; one it judged and
// refused says nothing of it.
func TestAFailedWriteEndsTheTrustInAPrimaryAlone(t *testing.T) {
	lost, judged := errors.New("connection lost"), mongo.WriteException{WriteErrors: mongo.WriteErrors{{Code: 11000}}}
	for _, c := range []struct {
		name string
		mode Mode
		err  error
		want Mode
	}{
		{"degraded, no answer", ModeDegraded, lost, ModeRefusing},
		{"degraded, refused by the primary", ModeDegraded, judged, ModeDegraded},
		{"majority, no answer", ModeMajority, lost, ModeRefusing},
		{"majority, refused by the primary", ModeMajority, judged, ModeMajority},
	} {
		for name, run := range map[string]func(*Mongo) error{
			"admit": func(m *Mongo) error {
				return m.admit(t.Context(), collection{}, func(context.Context, *mongo.Collection) error { return c.err })
			},
			"count": func(m *Mongo) error {
				return m.count(t.Context(), collection{}, func(context.Context, *mongo.Collection) error { return c.err })
			},
		} {
			m := &Mongo{opt: MongoOptions{AckWithin: time.Second}, kick: make(chan struct{}, 1), slots: make(chan struct{}, 1)}
			m.mode.set(c.mode, time.Now())
			if err := run(m); err == nil {
				t.Fatalf("%s: %s lost its error", c.name, name)
			}
			if got := m.Status().Mode; got != c.want || len(m.kick) == 1 != (c.err == lost) {
				t.Errorf("%s: after %s the mode is %s, want %s; probe asked %v", c.name, name, got, c.want, len(m.kick) == 1)
			}
		}
	}
}

// Waiting behind this process's own work says nothing of the database: were it
// counted in the time a write has to be answered, a burst of calls would pass
// for a lost majority and stop every one of them.
func TestWaitingForATurnIsNotASilentDatabase(t *testing.T) {
	const ack = 800 * time.Millisecond
	m := &Mongo{opt: MongoOptions{AckWithin: ack}, slots: make(chan struct{}, 1), kick: make(chan struct{}, 1)}
	m.mode.majority(time.Now())
	var others sync.WaitGroup
	defer others.Wait()
	var running atomic.Int32
	busy := make(chan struct{})
	occupy := func(d time.Duration) {
		others.Go(func() {
			err := m.count(t.Context(), collection{}, func(context.Context, *mongo.Collection) error {
				running.Add(1)
				defer running.Add(-1)
				busy <- struct{}{}
				time.Sleep(d)
				return nil
			})
			if err != nil {
				t.Error(err)
			}
		})
		<-busy
	}
	left := func(ctx context.Context) time.Duration {
		at, ok := ctx.Deadline()
		if !ok {
			t.Error("a write without a deadline")
		}
		return time.Until(at)
	}

	occupy(ack / 2)
	err := m.admit(t.Context(), collection{}, func(ctx context.Context, _ *mongo.Collection) error {
		if running.Load() != 0 {
			t.Error("two operations at once, want one")
		}
		if got := left(ctx); got < ack*3/4 {
			t.Errorf("%s left once its turn came, want its own %s", got, ack)
		}
		return nil
	})
	if err != nil {
		t.Error(err)
	}

	// An admission gives up, a cost waits longer.
	occupy(5 * ack / 2)
	if err := m.admit(t.Context(), collection{}, func(context.Context, *mongo.Collection) error { return nil }); !errors.Is(err, ErrBusy) {
		t.Errorf("an admission behind a long write = %v, want ErrBusy", err)
	}
	if err := m.count(t.Context(), collection{}, func(context.Context, *mongo.Collection) error { return nil }); err != nil {
		t.Errorf("a cost behind a long write = %v", err)
	}
	if got := m.Status().Mode; got != ModeMajority {
		t.Errorf("mode %v after a wait, want the majority kept", got)
	}
}

func TestTheClockIsTheDatabasesOrNone(t *testing.T) {
	c := clock{maxSkew: time.Minute, maxAge: 20 * time.Second}
	now := time.Now()
	if _, err := c.now(now); err == nil {
		t.Fatal("a clock never read answered")
	}
	db := now.Add(40 * time.Second)
	c.read(db, now.Add(-time.Second), now.Add(time.Second))
	if got, err := c.now(now.Add(5 * time.Second)); err != nil || !got.Equal(db.Add(5*time.Second)) {
		t.Fatalf("now = %s, %v; want the database's time carried on: %s", got, err, db.Add(5*time.Second))
	}
	if _, err := c.now(now.Add(21 * time.Second)); err == nil {
		t.Fatal("a stale reading answered")
	}
	for _, off := range []time.Duration{61 * time.Second, -61 * time.Second, 9 * 24 * time.Hour} {
		c.read(now.Add(off), now, now)
		if _, err := c.now(now); err == nil {
			t.Fatalf("clocks %s apart answered", off)
		}
	}
}

// Waiting for a turn costs the database nothing, so a read stops waiting with
// its client.
func TestAReadWaitsNoLongerThanItsClient(t *testing.T) {
	m := &Mongo{opt: MongoOptions{AckWithin: time.Minute}, slots: make(chan struct{}, 1), kick: make(chan struct{}, 1)}
	m.slots <- struct{}{}
	ctx, leave := context.WithCancel(t.Context())
	leave()
	done := make(chan error, 1)
	go func() { _, err := m.Holders(ctx, []HolderID{Global}); done <- err }()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("error %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Error("it still waits for its turn")
	}
}

// A turn that comes as the client leaves is given back: a read would keep it
// for as long as the database takes.
func TestATurnIsNotForAClientThatLeft(t *testing.T) {
	m := &Mongo{opt: MongoOptions{AckWithin: time.Second}, slots: make(chan struct{}, 1), kick: make(chan struct{}, 1)}
	ctx, leave := context.WithCancel(t.Context())
	leave()
	for range 200 { // both are ready, and select picks either
		if release, err := m.slot(ctx, time.Second); err == nil {
			release()
			t.Fatal("a client that left has a turn")
		}
	}
	if len(m.slots) != 0 {
		t.Errorf("%d turns are still taken", len(m.slots))
	}
}
