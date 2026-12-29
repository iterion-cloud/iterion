package ledger

import (
	"errors"
	"fmt"
	"sync"
	"time"
)

// Mode is what the store's acknowledgements are worth.
type Mode string

const (
	// ModeMajority: a majority holds every acknowledged write.
	ModeMajority Mode = "majority"
	// ModeRefusing: no majority answers, and the primary may be isolated. No
	// call is admitted.
	ModeRefusing Mode = "refusing"
	// ModeDegraded: no majority answers, and the primary has outlived the time
	// in which an isolated one steps down. Its own journal acknowledges writes;
	// an election before a secondary catches up loses them.
	ModeDegraded Mode = "degraded"
)

// Status is the store's mode and when it began.
type Status struct {
	Mode  Mode
	Since time.Time
}

var errNoMajority = errors.New("no majority acknowledges writes")

// mode decides which acknowledgement admits a call. It is fed by probes and by
// the writes themselves.
type mode struct {
	// strict keeps refusing for as long as no majority answers.
	strict bool
	// after is how long the same primary must stay writable, without a
	// majority, before it is trusted alone. It exceeds the replica set's
	// election timeout, by which an isolated primary has stepped down.
	after  time.Duration
	change func(Status)

	mu     sync.Mutex
	status Status
	term   string    // the primary's term, seen writable without a majority
	from   time.Time // when it was first seen so
}

func (m *mode) set(to Mode, now time.Time) {
	if m.status.Mode == to {
		return
	}
	m.status = Status{Mode: to, Since: now}
	if m.change != nil {
		m.change(m.status)
	}
}

func (m *mode) current() Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.status
}

// majority records that a majority acknowledged a write.
func (m *mode) majority(now time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.term = ""
	m.set(ModeMajority, now)
}

// failed records that a write a majority should have acknowledged was not. A
// degraded store expects it.
func (m *mode) failed(now time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.status.Mode != ModeDegraded {
		m.set(ModeRefusing, now)
	}
}

// gone records that no primary acknowledged a write. Trust ends with it: the
// next one to answer may be another, and the same one keeps the wait it did.
func (m *mode) gone(now time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.status.Mode == ModeDegraded {
		m.set(ModeRefusing, now)
	}
}

// alone records that the primary of this term acknowledged a write by itself,
// right after a majority failed to. Another term starts the wait again.
func (m *mode) alone(now time.Time, term string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.term != term {
		m.term, m.from = term, now
		m.set(ModeRefusing, now)
		return
	}
	if m.status.Mode == ModeRefusing && !m.strict && now.Sub(m.from) >= m.after {
		m.set(ModeDegraded, now)
	}
}

// clock is the database's time, carried between two readings by this process's
// monotonic clock.
type clock struct {
	maxSkew, maxAge time.Duration

	mu   sync.Mutex
	db   time.Time
	at   time.Time // when db was read, with its monotonic reading
	skew time.Duration
}

func (c *clock) read(db, asked, answered time.Time) {
	mid := asked.Add(answered.Sub(asked) / 2)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.db, c.at, c.skew = db, mid, db.Sub(mid.Round(0)).Abs()
}

func (c *clock) now(now time.Time) (time.Time, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch age := now.Sub(c.at); {
	case c.at.IsZero():
		return time.Time{}, errors.New("the database's clock was never read")
	case age > c.maxAge:
		return time.Time{}, fmt.Errorf("the database's clock was last read %s ago", age.Round(time.Second))
	case c.skew > c.maxSkew:
		return time.Time{}, fmt.Errorf("this process's clock and the database's differ by %s", c.skew.Round(time.Second))
	default:
		return c.db.Add(age).UTC(), nil
	}
}
