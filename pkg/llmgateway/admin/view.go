package admin

import (
	"slices"
	"strings"
	"time"

	"github.com/iterion-cloud/iterion/pkg/llmgateway/catalog"
	"github.com/iterion-cloud/iterion/pkg/llmgateway/ledger"
)

// What the administration answers and takes, for the server and the command line.
// The types carry the gateway's name because the API's document names them without
// their package.
//
// The views are written field by field: a record of the gateway holds what no
// answer and no audit row may show, the digests of a key among them. Amounts are
// micro-euros before tax.

// GatewayWindowView is what a budget may still spend in one window.
type GatewayWindowView struct {
	Period ledger.Period `json:"period"`
	// Window names this one, for a top-up.
	Window string `json:"window"`
	// Limit includes TopUp, and is absent when the period has none.
	Limit     *ledger.Micros `json:"limit,omitempty"`
	Available *ledger.Micros `json:"available,omitempty"`
	TopUp     ledger.Micros  `json:"top_up"`
	Spent     ledger.Micros  `json:"spent"`
	// Held is what the calls under way may still cost.
	Held     ledger.Micros `json:"held"`
	ResetsAt *time.Time    `json:"resets_at,omitempty"`
}

type GatewayStopView struct {
	Stop string    `json:"stop"`
	At   time.Time `json:"at"`
	By   string    `json:"by,omitempty"`
}

// The states of a budget in a view.
const (
	StateUnopened = "unopened"
	StateOpen     = "open"
	StatePaused   = "paused"
	StateClosed   = "closed"
)

// GatewayBudgetView is one budget of the LLM gateway.
type GatewayBudgetView struct {
	// Rev is the revision an edit carries, zero for a budget nobody opened.
	Rev int64 `json:"rev"`
	// State is unopened, open, paused or closed: only an open budget lets a call
	// leave, if every other one of the call does.
	State string `json:"state"`
	// Stops say why it is not open.
	Stops []GatewayStopView `json:"stops,omitempty"`
	// Limits are what an administrator set, by period: day, week, month, total.
	Limits map[ledger.Period]ledger.Micros `json:"limits"`
	// Models are the only ones it may call; empty allows all.
	Models  []string            `json:"models"`
	Windows []GatewayWindowView `json:"windows"`
}

func StateOf(h ledger.Holder) string {
	if h.Rev == 0 {
		return StateUnopened
	}
	switch h.Refuses("") {
	case ledger.ReasonMissing:
		return StateUnopened
	case ledger.ReasonClosed:
		return StateClosed
	case ledger.ReasonPaused:
		return StatePaused
	}
	return StateOpen
}

func stopsOf(h ledger.Holder) []GatewayStopView {
	var out []GatewayStopView
	for stop, m := range h.Stops {
		name := string(stop)
		switch {
		case stop == ledger.StopUnset:
			continue
		case stop.IsEnding():
			name = "ending"
		}
		out = append(out, GatewayStopView{Stop: name, At: m.At, By: m.By})
	}
	slices.SortFunc(out, func(a, b GatewayStopView) int {
		return strings.Compare(a.Stop+a.At.Format(time.RFC3339Nano), b.Stop+b.At.Format(time.RFC3339Nano))
	})
	return out
}

func BudgetOf(a ledger.Account) GatewayBudgetView {
	v := GatewayBudgetView{
		Rev: a.Rev, State: StateOf(a.Holder), Stops: stopsOf(a.Holder),
		Limits: map[ledger.Period]ledger.Micros{}, Models: append([]string{}, a.Models...), Windows: []GatewayWindowView{},
	}
	for p, limit := range a.Limits {
		v.Limits[p] = limit
	}
	for _, w := range a.Windows {
		line := GatewayWindowView{Period: w.Period, Window: w.Window, TopUp: w.TopUp, Spent: w.Spent, Held: w.Held}
		if w.Limited {
			limit, left := w.Limit, w.Available()
			line.Limit, line.Available = &limit, &left
		}
		if !w.ResetsAt.IsZero() {
			line.ResetsAt = &w.ResetsAt
		}
		v.Windows = append(v.Windows, line)
	}
	return v
}

// Audited is what an audit row says of a budget.
func Audited(h ledger.Holder) map[string]any {
	limits := map[string]any{}
	for p, limit := range h.Limits {
		limits[string(p)] = int64(limit)
	}
	return map[string]any{"rev": h.Rev, "state": StateOf(h), "limits": limits, "models": append([]string{}, h.Models...), "member_keys": h.MemberKeys}
}

// The states of a key. Its budget has its own.
const (
	KeyActive   = "active"
	KeyDisabled = "disabled"
	KeyRevoked  = "revoked"
	KeyExpired  = "expired"
)

// GatewayKeyView is one key, never its secret.
type GatewayKeyView struct {
	ID    string `json:"id"`
	Rev   int64  `json:"rev"`
	Name  string `json:"name,omitempty"`
	Last4 string `json:"last4"`
	// Member or Bot uses it, or the team.
	Member string `json:"member,omitempty"`
	Bot    string `json:"bot,omitempty"`
	// State is active, disabled (its team changed organization), revoked or
	// expired.
	State     string     `json:"state"`
	CreatedAt time.Time  `json:"created_at"`
	CreatedBy string     `json:"created_by,omitempty"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	// FormerUntil is when the secret that a rotation replaced stops working.
	FormerUntil *time.Time        `json:"former_secret_until,omitempty"`
	Budget      GatewayBudgetView `json:"budget"`
}

func keyState(k catalog.Key, now time.Time) string {
	switch {
	case k.Revoked != nil:
		return KeyRevoked
	case k.Disabled != nil:
		return KeyDisabled
	case !k.Expires.IsZero() && !now.Before(k.Expires):
		return KeyExpired
	}
	return KeyActive
}

func KeyOf(k catalog.Key, budget ledger.Account, now time.Time) GatewayKeyView {
	v := GatewayKeyView{
		ID: k.ID, Rev: k.Rev, Name: k.Name, Last4: k.Last4, Member: k.Member, Bot: k.Bot,
		State: keyState(k, now), CreatedAt: k.Created, CreatedBy: k.By, Budget: BudgetOf(budget),
	}
	if !k.Expires.IsZero() {
		v.ExpiresAt = &k.Expires
	}
	for _, d := range k.Digests[min(1, len(k.Digests)):] {
		if now.Before(d.Until) {
			v.FormerUntil = &d.Until
		}
	}
	return v
}

func KeyAudited(k catalog.Key, now time.Time) map[string]any {
	out := map[string]any{"name": k.Name, "last4": k.Last4, "state": keyState(k, now)}
	if k.Member != "" {
		out["member"] = k.Member
	}
	if k.Bot != "" {
		out["bot"] = k.Bot
	}
	if !k.Expires.IsZero() {
		out["expires_at"] = k.Expires.Format(time.RFC3339)
	}
	return out
}

// GatewayAbove are the states of the budgets above one, which refuse its calls as
// its own does: never their amounts, which are not its administrators' to read.
type GatewayAbove struct {
	Platform string `json:"platform"`
	Org      string `json:"org,omitempty"`
	Team     string `json:"team,omitempty"`
}

type GatewayOrgLine struct {
	OrgID  string            `json:"org_id"`
	Name   string            `json:"name,omitempty"`
	Budget GatewayBudgetView `json:"budget"`
}

type GatewayPlatformView struct {
	Budget GatewayBudgetView `json:"budget"`
	// Orgs are the organizations that have a budget. Next, when there are more,
	// is the ?after= of the next page.
	Orgs []GatewayOrgLine `json:"orgs"`
	Next string           `json:"next,omitempty"`
}

type GatewayTeamLine struct {
	TeamID     string            `json:"team_id"`
	Name       string            `json:"name,omitempty"`
	MemberKeys bool              `json:"member_keys"`
	Budget     GatewayBudgetView `json:"budget"`
}

type GatewayOrgView struct {
	OrgID  string            `json:"org_id"`
	Above  GatewayAbove      `json:"above"`
	Budget GatewayBudgetView `json:"budget"`
	Teams  []GatewayTeamLine `json:"teams"`
	// Offered are the names of the models its organization may call.
	Offered []string `json:"offered_models"`
}

type GatewayMemberLine struct {
	UserID string            `json:"user_id"`
	Name   string            `json:"name,omitempty"`
	Email  string            `json:"email,omitempty"`
	Budget GatewayBudgetView `json:"budget"`
}

type GatewayTeamView struct {
	TeamID string       `json:"team_id"`
	OrgID  string       `json:"org_id"`
	Above  GatewayAbove `json:"above"`
	// MemberKeys is whether the members may issue keys of their own.
	MemberKeys bool                `json:"member_keys"`
	Budget     GatewayBudgetView   `json:"budget"`
	Members    []GatewayMemberLine `json:"members"`
	// Offered are the names of the models its organization may call.
	Offered []string `json:"offered_models"`
	// BaseURL is what a client takes as its base URL, absent when nobody set it.
	BaseURL string `json:"base_url,omitempty"`
}

type GatewayKeysView struct {
	Keys []GatewayKeyView `json:"keys"`
	Next string           `json:"next,omitempty"`
}

// GatewayIssuedView is the one answer that holds a secret.
type GatewayIssuedView struct {
	Key    GatewayKeyView `json:"key"`
	Secret string         `json:"secret"`
}

type GatewayMyTeamView struct {
	TeamID     string            `json:"team_id"`
	Name       string            `json:"name,omitempty"`
	OrgID      string            `json:"org_id"`
	Above      GatewayAbove      `json:"above"`
	MemberKeys bool              `json:"member_keys"`
	Budget     GatewayBudgetView `json:"budget"`
	// Keys are a page. Next, when there are more, is the ?after= of the next one,
	// with ?team_id=.
	Keys []GatewayKeyView `json:"keys"`
	Next string           `json:"next,omitempty"`
	// Offered are the names of the models its organization may call.
	Offered []string `json:"offered_models"`
}

type GatewayMyView struct {
	Teams []GatewayMyTeamView `json:"teams"`
	// BaseURL is what a client takes as its base URL, absent when nobody set it.
	BaseURL string `json:"base_url,omitempty"`
}

// The bodies of the requests.

type GatewayLimitsRequest struct {
	// Rev is the revision the administrator saw, zero to open the budget.
	Rev int64 `json:"rev"`
	// Limits replace them all. A period without one has no limit; zero admits only
	// free calls.
	Limits map[ledger.Period]ledger.Micros `json:"limits"`
	// Models replace them all; none allows every model.
	Models []string `json:"models"`
}

type GatewayPauseRequest struct {
	Paused bool `json:"paused"`
	// Rev is the revision the administrator saw. Only the end of a pause needs it.
	Rev int64 `json:"rev"`
}

type GatewayTopUpRequest struct {
	Rev    int64         `json:"rev"`
	Period ledger.Period `json:"period"`
	// Window is the one the administrator saw: a top-up never lands in the next.
	Window string `json:"window"`
	// Amount is the total top-up of the window, not an addition to it.
	Amount ledger.Micros `json:"amount"`
}

type GatewayMemberKeysRequest struct {
	Rev        int64 `json:"rev"`
	MemberKeys bool  `json:"member_keys"`
}

type GatewayRevRequest struct {
	Rev int64 `json:"rev"`
}

type GatewayCreateKeyRequest struct {
	// Request is drawn by the client and sent again after a lost answer: it issues
	// one key, however many times it is made.
	Request string `json:"request"`
	Name    string `json:"name"`
	// Member or Bot uses the key, one at most, or the team.
	Member    string     `json:"member,omitempty"`
	Bot       string     `json:"bot,omitempty"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	// Limits and Models are the key's own, under those of its team and its member.
	Limits map[ledger.Period]ledger.Micros `json:"limits,omitempty"`
	Models []string                        `json:"models,omitempty"`
}

type GatewayEditKeyRequest struct {
	Rev  int64  `json:"rev"`
	Name string `json:"name"`
	// ExpiresAt is when the key stops working, absent for never.
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
}

type GatewayRotateKeyRequest struct {
	Rev int64 `json:"rev"`
	// OverlapSeconds is how long the secret it replaces still works, 30 days at
	// most; zero stops it now.
	OverlapSeconds int64 `json:"overlap_seconds"`
}
