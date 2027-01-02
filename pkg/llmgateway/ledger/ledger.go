// Package ledger counts what LLM calls cost, before and after they leave
// (ADR-196). Every holder of a budget records a hold on the most a call can
// cost; the call leaves only once all of them did, and each hold is then
// replaced by what the call did cost.
//
// One durable record per attempt is the authority: it is inserted open, moves
// to sent if the call may leave, and is closed once with an amount that never
// changes. Holders only follow it. Every write is conditional, so a dead pod,
// a slow one and any number of concurrent sweeps end on the same amounts. An
// amount can end too high, never too low.
package ledger

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	iterlog "github.com/iterion-cloud/iterion/pkg/log"
)

var (
	// ErrUnavailable means the ledger cannot vouch for a hold now: no call may
	// leave, and the caller can try again.
	ErrUnavailable = errors.New("ledger: unavailable")
	// ErrClosed means the attempt was closed before its settlement arrived. Its
	// amount stands; the late one is kept beside it.
	ErrClosed = errors.New("ledger: attempt already closed")
	// ErrBusy is the ErrUnavailable of a process that has more work than it may
	// send to the database: another replica, or the same one later, can answer.
	ErrBusy = errors.New("ledger: busy")
	// ErrNoHolder means no holder has this id.
	ErrNoHolder = errors.New("ledger: no such holder")
	// ErrConflict means the holder changed since it was read.
	ErrConflict = errors.New("ledger: the holder changed since it was read")
	// ErrWindowOver means the window ended since it was read.
	ErrWindowOver = errors.New("ledger: the window is over")
)

// Options are the ledger's durations and its budget time zone. A zero
// duration takes the default named beside it.
type Options struct {
	// Location is the time zone days, weeks and months start in. Required.
	Location *time.Location
	// OpenFor is how long an attempt may take to collect its holds: 30 s.
	OpenFor time.Duration
	// CallFor is the longest a call may last once sent: 31 min, one more than
	// the gateway lets a call run.
	CallFor time.Duration
	// RecordsKept is how long a record outlives its call: 90 days. WindowsKept
	// is how long a window's amounts outlive its end: a week. New refuses less
	// than an hour more than OpenFor and CallFor.
	RecordsKept, WindowsKept time.Duration
	// SweepEvery and PruneEvery pace Run: 10 s and 1 h.
	SweepEvery, PruneEvery time.Duration
	// MaxAdmitting is how many calls one process may be admitting at once: 64.
	// One more is refused with ErrBusy before it writes anything, so what the
	// database can do goes to the calls already begun.
	MaxAdmitting int
	// Log receives what an operator must know. Nil discards it.
	Log *iterlog.Logger
}

// lastWrite is far more than a store gives a write. A hold that landed after
// its record was removed would count nothing, and a cost after its window was
// removed would open that window again.
const lastWrite = time.Hour

// maxDuration lets the durations be added without leaving an int64.
const maxDuration = 50 * 365 * 24 * time.Hour

// duration is an option and what a zero stands for.
type duration struct {
	name  string
	value *time.Duration
	def   time.Duration
}

func setDurations(all ...duration) error {
	for _, d := range all {
		if *d.value < 0 || *d.value > maxDuration {
			return fmt.Errorf("ledger: %s is outside 0..%s: %s", d.name, maxDuration, *d.value)
		}
		if *d.value == 0 {
			*d.value = d.def
		}
	}
	return nil
}

func setCount(name string, value *int, def int) error {
	if *value < 0 {
		return fmt.Errorf("ledger: %s is negative: %d", name, *value)
	}
	if *value == 0 {
		*value = def
	}
	return nil
}

// Ledger runs the protocol over a Store.
type Ledger struct {
	store     Store
	opt       Options
	admitting chan struct{}

	mu     sync.Mutex
	pruned time.Time
}

// Kept is how long the record of a call outlives its admission.
func (l *Ledger) Kept() time.Duration { return l.opt.RecordsKept }

// Zone is where the days of the budgets begin.
func (l *Ledger) Zone() *time.Location { return l.opt.Location }

// New returns a ledger over store.
func New(store Store, opt Options) (*Ledger, error) {
	if opt.Location == nil {
		return nil, errors.New("ledger: a budget time zone is required")
	}
	if err := setDurations(
		duration{"OpenFor", &opt.OpenFor, 30 * time.Second},
		duration{"CallFor", &opt.CallFor, 31 * time.Minute},
		duration{"RecordsKept", &opt.RecordsKept, 90 * 24 * time.Hour},
		duration{"WindowsKept", &opt.WindowsKept, 7 * 24 * time.Hour},
		duration{"SweepEvery", &opt.SweepEvery, 10 * time.Second},
		duration{"PruneEvery", &opt.PruneEvery, time.Hour},
	); err != nil {
		return nil, err
	}
	if err := setCount("MaxAdmitting", &opt.MaxAdmitting, 64); err != nil {
		return nil, err
	}
	if opt.Log == nil {
		opt.Log = iterlog.Nop()
	}
	if least := opt.OpenFor + opt.CallFor + lastWrite; opt.RecordsKept < least || opt.WindowsKept < least {
		return nil, fmt.Errorf("ledger: records kept %s and windows kept %s must outlive every write of a call: %s at least", opt.RecordsKept, opt.WindowsKept, least)
	}
	return &Ledger{store: store, opt: opt, admitting: make(chan struct{}, opt.MaxAdmitting)}, nil
}

// CallFor is how long a sent call may last before the sweep settles it.
func (l *Ledger) CallFor() time.Duration { return l.opt.CallFor }

// Now is the instant a call admitted now would carry: the database's clock.
func (l *Ledger) Now() (time.Time, error) { return l.store.Clock() }

// Call is what a caller asks the ledger to admit.
type Call struct {
	// Holders are the budgets the call counts against, Global among them.
	Holders []HolderID
	// Model is the public model name the holders may restrict.
	Model string
	// Kind is empty for a completion.
	Kind Kind
	// Held is the most the call can cost.
	Held Micros
	// Terms are kept with the attempt.
	Terms Terms
}

func (c Call) validate() error {
	if c.Held < 0 || c.Held > MaxHeld {
		return fmt.Errorf("ledger: held amount %d is outside 0..%d", c.Held, MaxHeld)
	}
	if len(c.Holders) > MaxHolders {
		return fmt.Errorf("ledger: a call counts against %d holders, %d at most", len(c.Holders), MaxHolders)
	}
	if !slices.Contains(c.Holders, Global) {
		return errors.New("ledger: a call counts against the global holder")
	}
	for i, h := range c.Holders {
		if h == "" || slices.Contains(c.Holders[:i], h) {
			return fmt.Errorf("ledger: holder %q is empty or repeated", h)
		}
	}
	return nil
}

// Admit holds c.Held on every holder and returns the attempt, which may then
// leave: the caller sends it once and settles it with Settle. A *Refusal names
// the limits that block. Any other error means no call may leave.
func (l *Ledger) Admit(ctx context.Context, c Call) (Attempt, error) {
	if err := c.validate(); err != nil {
		return Attempt{}, err
	}
	select {
	case l.admitting <- struct{}{}:
		defer func() { <-l.admitting }()
	default:
		return Attempt{}, unavailable("admit", ErrBusy)
	}
	at, err := l.store.Clock()
	if err != nil {
		return Attempt{}, unavailable("clock", err)
	}
	a := Attempt{
		ID: newID(), State: Open, At: at.Truncate(time.Millisecond), Due: at.Add(l.opt.OpenFor),
		Holders: slices.Clone(c.Holders), Windows: WindowsAt(at, l.opt.Location),
		Kind: c.Kind, Model: c.Model, Held: c.Held, Terms: c.Terms,
		tallies: tallies(c.Kind, at, l.opt.Location), counts: map[HolderID][]tally{},
	}
	// A refusal a plain read already shows needs no record: a blocked key that
	// insists costs reads, never writes on the holders everyone shares.
	if err := l.explain(ctx, a, a.Holders); err != nil {
		return Attempt{}, err
	}
	if err := l.store.Insert(ctx, a); err != nil {
		return Attempt{}, unavailable("record the attempt", err)
	}
	refused, err := l.hold(ctx, a)
	if err == nil && len(refused) == 0 {
		err = l.depart(ctx, &a)
		if err == nil {
			return a, nil
		}
	}
	// The call does not leave, so the attempt closes at zero even if a write
	// whose answer was lost did move it to sent.
	l.close(ctx, a, Outcome{}, Open, Sent)
	if err != nil {
		return Attempt{}, err
	}
	if err := l.explain(ctx, a, refused); err != nil {
		return Attempt{}, err
	}
	// The room or the setting that was missing came back since.
	r := &Refusal{At: a.At}
	for _, h := range refused {
		r.Blocks = append(r.Blocks, Block{Holder: h, Reason: ReasonContended, Required: a.Held})
	}
	return Attempt{}, r
}

// hold asks every holder at once and returns those that refused.
func (l *Ledger) hold(ctx context.Context, a Attempt) ([]HolderID, error) {
	held, errs := make([]bool, len(a.Holders)), make([]error, len(a.Holders))
	var wg sync.WaitGroup
	for i, h := range a.Holders {
		wg.Go(func() { held[i], errs[i] = l.store.Hold(ctx, h, a) })
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return nil, unavailable("hold", err)
	}
	var refused []HolderID
	for i, h := range a.Holders {
		if !held[i] {
			refused = append(refused, h)
		}
	}
	return refused, nil
}

var errLate = errors.New("the attempt took too long")

// depart moves a to sent. Only an acknowledged move lets the call leave.
func (l *Ledger) depart(ctx context.Context, a *Attempt) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	now, err := l.store.Clock()
	if err != nil {
		return unavailable("clock", err)
	}
	// A process that was suspended may resume before any sweep, in a day whose
	// limits never saw this call.
	if !now.Before(a.Due) {
		return unavailable("let the call leave", errLate)
	}
	due := now.Add(l.opt.CallFor)
	ok, err := l.store.Move(ctx, a.ID, Move{To: Sent, Due: due}, Open)
	if err != nil {
		return unavailable("let the call leave", err)
	}
	if !ok {
		return unavailable("let the call leave", errLate)
	}
	a.State, a.Due = Sent, due
	return nil
}

// explain returns a *Refusal naming what blocks a on holders, nil if nothing
// does.
func (l *Ledger) explain(ctx context.Context, a Attempt, holders []HolderID) error {
	found, err := l.store.Holders(ctx, holders)
	if err != nil {
		return unavailable("read the holders", err)
	}
	r := &Refusal{At: a.At}
	for _, id := range holders {
		h, ok := found[id]
		if !ok {
			r.Blocks = append(r.Blocks, Block{Holder: id, Reason: ReasonMissing, Required: a.Held})
			continue
		}
		r.Blocks = append(append(r.Blocks, h.blocks(a)...), h.outpaced(a)...)
		a.counts[id] = h.counted(a)
	}
	if len(r.Blocks) == 0 {
		return nil
	}
	return r
}

// Settle closes a, sent, as its call ended. ErrClosed means a sweep closed it
// first at what was held, and that the amount is kept beside. After an
// ErrUnavailable, trying again is safe and loses nothing.
func (l *Ledger) Settle(ctx context.Context, a Attempt, o Outcome) error {
	if o.Amount < 0 || o.Amount > MaxHeld {
		return fmt.Errorf("ledger: settled amount %d is outside 0..%d", o.Amount, MaxHeld)
	}
	ok, err := l.close(ctx, a, o, Sent)
	if err != nil {
		return unavailable("settle", err)
	}
	if ok {
		return nil
	}
	kept, err := l.store.Report(ctx, a.ID, o.Amount)
	switch {
	case err != nil:
		return unavailable("keep an amount learned too late", err)
	case !kept:
		return errors.New("ledger: the attempt was closed before its settlement, and its record is gone")
	}
	return ErrClosed
}

// TopUp sets what h may spend on top of its limit in the window of p whose key
// is window: a total for that window, not an increment. A window that is over
// is ErrWindowOver, so what an administrator meant for one month never lands in
// the next.
func (l *Ledger) TopUp(ctx context.Context, h HolderID, rev int64, p Period, window string, amount Micros) error {
	now, err := l.store.Clock()
	if err != nil {
		return unavailable("clock", err)
	}
	for _, w := range WindowsAt(now, l.opt.Location) {
		if w.Period != p {
			continue
		}
		if w.Key != window {
			return fmt.Errorf("%w: %s, now %s", ErrWindowOver, window, w.Key)
		}
		return l.store.TopUp(ctx, h, rev, w, amount)
	}
	return fmt.Errorf("ledger: unknown period %q", p)
}

// Standing is what a holder may still spend in one window, now.
type Standing struct {
	Period Period
	// Window is the key TopUp takes.
	Window string
	// Limited is false when the period has no limit: Limit is then meaningless.
	// Limit includes TopUp.
	Limited      bool
	Limit, TopUp Micros
	Spent, Held  Micros
	// ResetsAt is when the window ends; zero for the total.
	ResetsAt time.Time
}

// Available is what the window still admits, never below zero.
func (s Standing) Available() Micros { return max(0, s.Limit-s.Spent-s.Held) }

// Account is a holder as it stands: what an administrator decided, what stops
// it, and what it counts in the windows of now.
type Account struct {
	Holder
	// Windows replaces the holder's amounts.
	Windows []Standing
	// Paces are its quotas, in the order of Quotas.
	Paces []Pace
}

// Accounts returns the holders among ids that exist. It is a read: only Admit
// decides.
func (l *Ledger) Accounts(ctx context.Context, ids ...HolderID) (map[HolderID]Account, error) {
	now, err := l.store.Clock()
	if err != nil {
		return nil, unavailable("clock", err)
	}
	found, err := l.store.Holders(ctx, ids)
	if err != nil {
		return nil, unavailable("read the holders", err)
	}
	out := map[HolderID]Account{}
	for id, h := range found {
		a := Account{Holder: h, Paces: h.paces(now, l.opt.Location)}
		for _, w := range WindowsAt(now, l.opt.Location) {
			n := h.Windows[w.Key]
			limit, limited := h.Limits[w.Period]
			a.Windows = append(a.Windows, Standing{
				Period: w.Period, Window: w.Key, Limited: limited, Limit: limit + n.TopUp, TopUp: n.TopUp,
				Spent: n.Spent, Held: n.Held, ResetsAt: w.End,
			})
		}
		out[id] = a
	}
	return out, nil
}

// close closes a at its outcome, then settles its holders. It reports whether this
// call closed it. A holder left out is the sweep's to settle.
func (l *Ledger) close(ctx context.Context, a Attempt, o Outcome, from ...State) (bool, error) {
	ok, err := l.store.Move(ctx, a.ID, Move{
		To: Closed, Due: a.At.Add(l.opt.RecordsKept), Outcome: o,
	}, from...)
	if err != nil || !ok {
		return false, err
	}
	var wg sync.WaitGroup
	for _, h := range a.Holders {
		wg.Go(func() { _, _ = l.store.Settle(ctx, h, a.ID, a.hold(), o.Amount) })
	}
	wg.Wait()
	return true, nil
}

func unavailable(doing string, err error) error {
	return fmt.Errorf("%w: %s: %w", ErrUnavailable, doing, err)
}

// newID is a random attempt id. It names a field of the holder documents, so
// it holds letters and digits only.
func newID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return "a" + hex.EncodeToString(b[:])
}
