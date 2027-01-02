package ledger

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// Micros is an amount in micro-euros before tax.
type Micros int64

// MaxHeld bounds what one call holds or costs, and MaxLimit one limit or
// top-up. It takes nine million calls at MaxHeld for a holder's amounts to
// leave an int64.
const (
	MaxHeld  Micros = 1e12 // one million euros
	MaxLimit Micros = 1e15
)

// MaxHolders bounds the holders of one call, which are five at most today. Every
// running call is in the document of the global holder, so it also bounds what
// all the documents hold together.
const MaxHolders = 8

// HolderID names a budget: the platform, an organization, a team, a member
// within a team, or a key.
type HolderID string

// Global is the platform's holder. Every call counts against it.
const Global HolderID = "global"

// Org is the holder of an organization, the envelope of its teams (ADR-175).
func Org(id string) HolderID { return HolderID("org:" + id) }

// Team is the holder of a team.
func Team(id string) HolderID { return HolderID("team:" + id) }

// Member is the holder of a member within one team.
func Member(team, user string) HolderID { return HolderID("member:" + team + "/" + user) }

// Key is the holder of a gateway key.
func Key(id string) HolderID { return HolderID("key:" + id) }

// Settings are what an administrator decides on a holder.
type Settings struct {
	// Limits is the most the holder may spend per period. A period without an
	// entry has no limit; zero admits only free calls.
	Limits map[Period]Micros `bson:"limits,omitempty"`
	// Models are the public models the holder may call; empty allows all.
	Models []string `bson:"models,omitempty"`
	// MemberKeys lets the members of a team issue keys of their own. The ledger
	// only keeps it.
	MemberKeys bool `bson:"member_keys,omitempty"`
	// MemberLimits are the limits that a member of a team starts with. The ledger
	// only keeps them: it judges a member by the limits of their own holder.
	MemberLimits map[Period]Micros `bson:"member_limits,omitempty"`
	// Quotas are the most calls the holder may make in a time. A quota without an
	// entry does not exist for it; zero admits none.
	Quotas map[Quota]int64 `bson:"quotas,omitempty"`
	// MemberQuotas are, like MemberLimits, what a member of a team starts with.
	MemberQuotas map[Quota]int64 `bson:"member_quotas,omitempty"`
}

// Validate refuses limits that no holder can have.
func (s Settings) Validate() error {
	for _, limits := range []map[Period]Micros{s.Limits, s.MemberLimits} {
		for p, v := range limits {
			if !slices.Contains(Periods, p) {
				return fmt.Errorf("ledger: unknown period %q", p)
			}
			if v < 0 || v > MaxLimit {
				return fmt.Errorf("ledger: %s limit %d is outside 0..%d", p, v, MaxLimit)
			}
		}
	}
	return errors.Join(validateQuotas(s.Quotas), validateQuotas(s.MemberQuotas))
}

// Stop is why a holder admits no call. Each one is put and lifted on its own,
// and a holder with any of them, known to this version or not, refuses.
type Stop string

const (
	// StopPaused is an administrator's pause.
	StopPaused Stop = "paused"
	// StopRemoved closes a member who left the team. The member's return does
	// not lift it.
	StopRemoved Stop = "removed"
	// StopAccount closes the members of a disabled or erased account.
	StopAccount Stop = "account"
	// StopInactive closes a team or an organization that is suspended or
	// deleted.
	StopInactive Stop = "inactive"
	// StopUnset is on a holder that another stop created: nobody opened it, and
	// lifting that stop must not. Configure lifts it.
	StopUnset Stop = "unset"
)

// Stops are those with a name of their own, but StopUnset, which only the store
// puts.
var Stops = []Stop{StopPaused, StopRemoved, StopAccount, StopInactive}

const ending = "ending-"

// Ending closes what iterion is about to end, until somebody read there how it
// went. Each end has an id of lower-case letters and digits that no other has:
// two at the same time do not lift each other's stop.
func Ending(end string) Stop { return Stop(ending + end) }

// IsEnding reports whether s is the Ending of an end.
func (s Stop) IsEnding() bool { return strings.HasPrefix(string(s), ending) }

// closes reports whether s ends an access instead of suspending a budget. It
// must outlast an election, since nobody watches for its loss.
func (s Stop) closes() bool { return s != StopPaused && s != StopUnset }

func (s Stop) validate() error {
	// An end's id names a field of the document.
	end, is := strings.CutPrefix(string(s), ending)
	if is && end != "" && strings.Trim(end, "abcdefghijklmnopqrstuvwxyz0123456789") == "" || slices.Contains(Stops, s) {
		return nil
	}
	return fmt.Errorf("ledger: unknown stop %q", s)
}

// existing refuses the revision of a holder that does not exist, where only an
// existing one can be meant.
func existing(h HolderID, rev int64) error {
	if rev == 0 {
		return fmt.Errorf("%w: %s", ErrNoHolder, h)
	}
	return nil
}

// page refuses a limit that would read everything, or nothing.
func page(limit int) error {
	if limit < 1 {
		return fmt.Errorf("ledger: a page of %d holders", limit)
	}
	return nil
}

// Mark is who did something, and when.
type Mark struct {
	At time.Time `bson:"at"`
	By string    `bson:"by,omitempty"`
}

// Amounts are what a holder counts in one window.
type Amounts struct {
	End   time.Time `bson:"e,omitempty"`
	Spent Micros    `bson:"s,omitempty"`
	Held  Micros    `bson:"h,omitempty"`
	TopUp Micros    `bson:"t,omitempty"`
}

// Hold is one attempt's reservation on a holder, in the windows of the
// attempt's instant.
type Hold struct {
	Amount  Micros   `bson:"a"`
	Windows []string `bson:"w"`
}

// Holder is one budget: its settings, its amounts and its holds, in one
// document so that one conditional write judges them together.
type Holder struct {
	ID HolderID `bson:"_id"`
	// Rev grows with every decision on the holder, never with a call. An edit
	// carries the one it read.
	Rev      int64 `bson:"rev"`
	Settings `bson:",inline"`
	Stops    map[Stop]Mark      `bson:"stops,omitempty"`
	Windows  map[string]Amounts `bson:"w,omitempty"`
	Holds    map[string]Hold    `bson:"holds,omitempty"`
	// Counts are the calls of each quota's time, by the key of a tally.
	Counts map[string]Count `bson:"n,omitempty"`
	// Cutoff is the end of the latest window whose amounts were removed. No
	// hold enters a window that ended by then, whatever the clocks say.
	Cutoff time.Time `bson:"cutoff,omitempty"`
}

// Closed reports whether the access has ended: its owner left, or is disabled,
// suspended or deleted.
func (h Holder) Closed() bool { return len(h.Stops) > 0 && stopped(h.Stops) == ReasonClosed }

// Opened reports whether somebody opened the holder, paused or closed since. The
// zero Holder, which a store does not have, is not.
func (h Holder) Opened() bool {
	_, unset := h.Stops[StopUnset]
	return h.Rev > 0 && !unset
}

// Admits reports whether the settings let the holder call model.
func (s Settings) Admits(model string) bool {
	return len(s.Models) == 0 || slices.Contains(s.Models, model)
}

// Refuses names what refuses every call for model on h, whatever it costs; it
// is empty when only the limits can.
func (h Holder) Refuses(model string) Reason {
	switch {
	case len(h.Stops) > 0:
		return stopped(h.Stops)
	case !h.Admits(model):
		return ReasonModel
	}
	return ""
}

// blocks lists what refuses a on h, its quotas aside. The store's conditional write
// must refuse exactly when it returns something, or when paced is false.
func (h Holder) blocks(a Attempt) []Block {
	at := Block{Holder: h.ID, Required: a.Held, Reason: h.Refuses(a.Model)}
	switch {
	case at.Reason != "":
		return []Block{at}
	case !h.Cutoff.IsZero() && !a.firstEnd().After(h.Cutoff):
		at.Reason = ReasonWindowGone
		return []Block{at}
	}
	var out []Block
	for _, w := range a.Windows {
		limit, ok := h.Limits[w.Period]
		if !ok {
			continue
		}
		n := h.Windows[w.Key]
		limit += n.TopUp
		if n.Spent+n.Held+a.Held <= limit {
			continue
		}
		out = append(out, Block{
			Holder: h.ID, Reason: ReasonLimit, Period: w.Period, Required: a.Held,
			Limit: limit, Spent: n.Spent, Held: n.Held, ResetsAt: w.End,
		})
	}
	return out
}

// stopped names the refusal of a holder with stops. What ended the access comes
// before what was never opened, and that before a pause.
func stopped(stops map[Stop]Mark) Reason {
	reason := ReasonPaused
	for s := range stops {
		if s.closes() {
			return ReasonClosed
		}
		if s == StopUnset {
			reason = ReasonMissing
		}
	}
	return reason
}

// State is where an attempt stands.
type State string

const (
	Open   State = "open"   // collecting its holds
	Sent   State = "sent"   // allowed to leave
	Closed State = "closed" // counted, for good
)

// Terms are what one call agreed to before it left: where it goes and what a
// token costs there, in micro-euros per million. A change of price or provider
// reaches the calls admitted after it.
type Terms struct {
	Provider string `bson:"provider,omitempty"`
	Upstream string `bson:"upstream,omitempty"`
	// Target is the digest of what was certified.
	Target string `bson:"target,omitempty"`
	Input  Micros `bson:"input"`
	Cached Micros `bson:"cached"`
	Output Micros `bson:"output"`
	// FailuresUnbilled is whether a failure of the provider costs nothing.
	FailuresUnbilled bool `bson:"failures_unbilled,omitempty"`
}

// Usage is what the provider says a call used, in tokens: Input includes
// Cached.
type Usage struct {
	Input  int `bson:"input"`
	Cached int `bson:"cached"`
	Output int `bson:"output"`
}

// Outcome is how a call ended.
type Outcome struct {
	Amount Micros
	// Estimated marks an amount nobody reported.
	Estimated bool
	// Usage is nil when nobody reported it.
	Usage *Usage
	// Status is the provider's HTTP status, 0 when it never answered.
	Status int
}

// Attempt is one call to one target: the durable record that decides whether
// the call may leave and what it counts.
type Attempt struct {
	ID    string    `bson:"_id"`
	State State     `bson:"state"`
	At    time.Time `bson:"at"`
	// Due is when the sweep acts on the record: it closes an open one at zero,
	// a sent one at what was held, and removes a closed one.
	Due     time.Time  `bson:"due"`
	Holders []HolderID `bson:"holders"`
	Windows []Window   `bson:"windows"`
	// Kind is empty for a completion.
	Kind   Kind   `bson:"kind,omitempty"`
	Model  string `bson:"model,omitempty"`
	Held   Micros `bson:"held"`
	Amount Micros `bson:"amount"`
	// Estimated marks an amount nobody reported.
	Estimated bool `bson:"estimated,omitempty"`
	// Reported is a usage learned after the closing. The holders ignore it.
	Reported *Micros `bson:"reported,omitempty"`

	Terms  Terms  `bson:"terms"`
	Usage  *Usage `bson:"usage,omitempty"`
	Status int    `bson:"status,omitempty"`

	// tallies are the counts the call adds one to, and counts those of each holder
	// that had a quota for them when it was read. They serve the admission alone.
	tallies []tally
	counts  map[HolderID][]tally
}

func (a Attempt) hold() Hold {
	h := Hold{Amount: a.Held}
	for _, w := range a.Windows {
		h.Windows = append(h.Windows, w.Key)
	}
	return h
}

// firstEnd is when the first of a's windows ends.
func (a Attempt) firstEnd() time.Time {
	var first time.Time
	for _, w := range a.Windows {
		if !w.End.IsZero() && (first.IsZero() || w.End.Before(first)) {
			first = w.End
		}
	}
	return first
}

// Reason is why a holder refuses a call.
type Reason string

const (
	ReasonLimit Reason = "limit"
	// ReasonQuota is a number of calls already made.
	ReasonQuota  Reason = "quota"
	ReasonPaused Reason = "paused"
	ReasonModel  Reason = "model"
	// ReasonMissing is a holder nobody opened.
	ReasonMissing Reason = "missing"
	// ReasonClosed is a holder whose owner left, or is suspended or deleted.
	ReasonClosed Reason = "closed"
	// ReasonWindowGone refuses a window whose amounts were removed: a clock is
	// wrong, or was.
	ReasonWindowGone Reason = "window_gone"
	// ReasonContended is a refusal whose cause is gone: other calls held the
	// room, or a setting changed. Trying again may succeed.
	ReasonContended Reason = "contended"
)

// Block is one reason a holder refuses a call. The amounts are set for
// ReasonLimit, whose Limit includes the window's top-up; Quota, Most and Made for
// ReasonQuota.
type Block struct {
	Holder   HolderID
	Reason   Reason
	Period   Period
	Required Micros
	Limit    Micros
	Spent    Micros
	Held     Micros
	Quota    Quota
	Most     int64
	Made     int64
	// ResetsAt is when the window ends; zero for the total.
	ResetsAt time.Time
}

// Available is what the window still admits, never below zero.
func (b Block) Available() Micros { return max(0, b.Limit-b.Spent-b.Held) }

// Refusal is the error of a call its holders refuse.
type Refusal struct {
	Blocks []Block
	// At is the ledger's time, for what ResetsAt says of it.
	At time.Time
}

func (r *Refusal) Error() string {
	parts := make([]string, len(r.Blocks))
	for i, b := range r.Blocks {
		parts[i] = fmt.Sprintf("%s: %s", b.Holder, b.Reason)
		if b.Reason == ReasonLimit {
			parts[i] += fmt.Sprintf(" (%s, %d required, %d available)", b.Period, b.Required, b.Available())
		}
		if b.Reason == ReasonQuota {
			parts[i] += fmt.Sprintf(" (%s, %d made of %d)", b.Quota, b.Made, b.Most)
		}
	}
	return "ledger: refused by " + strings.Join(parts, "; ")
}
