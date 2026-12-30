package ledger

import (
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
	// Paused refuses every call.
	Paused bool `bson:"paused,omitempty"`
	// Models are the public models the holder may call; empty allows all.
	Models []string `bson:"models,omitempty"`
}

func (s Settings) validate() error {
	for p, v := range s.Limits {
		if !slices.Contains(Periods, p) {
			return fmt.Errorf("ledger: unknown period %q", p)
		}
		if v < 0 || v > MaxLimit {
			return fmt.Errorf("ledger: %s limit %d is outside 0..%d", p, v, MaxLimit)
		}
	}
	return nil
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
	ID       HolderID `bson:"_id"`
	Settings `bson:",inline"`
	Windows  map[string]Amounts `bson:"w,omitempty"`
	Holds    map[string]Hold    `bson:"holds,omitempty"`
	// Cutoff is the end of the latest window whose amounts were removed. No
	// hold enters a window that ended by then, whatever the clocks say.
	Cutoff time.Time `bson:"cutoff,omitempty"`
}

// blocks lists what refuses a on h. The store's conditional write must refuse
// exactly when it returns something.
func (h Holder) blocks(a Attempt) []Block {
	at := Block{Holder: h.ID, Required: a.Held}
	switch {
	case h.Paused:
		at.Reason = ReasonPaused
		return []Block{at}
	case len(h.Models) > 0 && !slices.Contains(h.Models, a.Model):
		at.Reason = ReasonModel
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
	Model   string     `bson:"model,omitempty"`
	Held    Micros     `bson:"held"`
	Amount  Micros     `bson:"amount"`
	// Estimated marks an amount nobody reported.
	Estimated bool `bson:"estimated,omitempty"`
	// Reported is a usage learned after the closing. The holders ignore it.
	Reported *Micros `bson:"reported,omitempty"`

	Terms  Terms  `bson:"terms"`
	Usage  *Usage `bson:"usage,omitempty"`
	Status int    `bson:"status,omitempty"`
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
	ReasonLimit   Reason = "limit"
	ReasonPaused  Reason = "paused"
	ReasonModel   Reason = "model"
	ReasonMissing Reason = "missing"
	// ReasonWindowGone refuses a window whose amounts were removed: a clock is
	// wrong, or was.
	ReasonWindowGone Reason = "window_gone"
	// ReasonContended is a refusal whose cause is gone: other calls held the
	// room, or a setting changed. Trying again may succeed.
	ReasonContended Reason = "contended"
)

// Block is one reason a holder refuses a call. The amounts are set for
// ReasonLimit, whose Limit includes the window's top-up.
type Block struct {
	Holder   HolderID
	Reason   Reason
	Period   Period
	Required Micros
	Limit    Micros
	Spent    Micros
	Held     Micros
	// ResetsAt is when the window ends; zero for the total.
	ResetsAt time.Time
}

// Available is what the window still admits, never below zero.
func (b Block) Available() Micros { return max(0, b.Limit-b.Spent-b.Held) }

// Refusal is the error of a call its holders refuse.
type Refusal struct{ Blocks []Block }

func (r *Refusal) Error() string {
	parts := make([]string, len(r.Blocks))
	for i, b := range r.Blocks {
		parts[i] = fmt.Sprintf("%s: %s", b.Holder, b.Reason)
		if b.Reason == ReasonLimit {
			parts[i] += fmt.Sprintf(" (%s, %d required, %d available)", b.Period, b.Required, b.Available())
		}
	}
	return "ledger: refused by " + strings.Join(parts, "; ")
}
