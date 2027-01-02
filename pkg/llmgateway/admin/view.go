package admin

import (
	"maps"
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
	// StateExhausted is said of a budget above another alone: it is open, and one of
	// its limits has nothing left now. Only free calls leave.
	StateExhausted = "exhausted"
	// StateBlocked is said like StateExhausted: a quota of the budget admits no call.
	StateBlocked = "blocked"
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
	// Quotas are the numbers of calls it bounds, in the order of ledger.Quotas.
	Quotas []GatewayQuotaView `json:"quotas"`
}

// GatewayQuotaView is a number of calls that a budget bounds, and how many were
// made. ResetsAt is absent from one that nobody uses yet.
type GatewayQuotaView struct {
	Quota    ledger.Quota `json:"quota"`
	Most     int64        `json:"most"`
	Made     int64        `json:"made"`
	ResetsAt time.Time    `json:"resets_at,omitzero" openapi:"optional"`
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
		Limits: LimitsOf(a.Limits), Models: append([]string{}, a.Models...), Windows: []GatewayWindowView{}, Quotas: []GatewayQuotaView{},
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
	for _, p := range a.Paces {
		v.Quotas = append(v.Quotas, GatewayQuotaView{Quota: p.Quota, Most: p.Most, Made: p.Made, ResetsAt: p.ResetsAt})
	}
	return v
}

// MemberBudgetOf is the budget of a member of team. One that nobody opened says the
// limits it opens with, so that whoever opens it with others sees these first.
func MemberBudgetOf(team ledger.Holder, member ledger.Account) GatewayBudgetView {
	v := BudgetOf(member)
	if v.State == StateUnopened {
		v.Limits, v.Quotas = LimitsOf(team.MemberLimits), []GatewayQuotaView{}
		for _, q := range ledger.Quotas {
			if most, ok := team.MemberQuotas[q]; ok {
				v.Quotas = append(v.Quotas, GatewayQuotaView{Quota: q, Most: most})
			}
		}
	}
	return v
}

// LimitsOf are limits as a view says them, empty when there is none.
func LimitsOf(limits map[ledger.Period]ledger.Micros) map[ledger.Period]ledger.Micros {
	out := map[ledger.Period]ledger.Micros{}
	maps.Copy(out, limits)
	return out
}

// QuotasOf are quotas as a view says them, empty when there is none.
func QuotasOf(quotas map[ledger.Quota]int64) map[ledger.Quota]int64 {
	out := map[ledger.Quota]int64{}
	maps.Copy(out, quotas)
	return out
}

// Audited is what an audit row says of a budget.
func Audited(h ledger.Holder) map[string]any {
	return map[string]any{
		"rev": h.Rev, "state": StateOf(h), "limits": AuditedLimits(h.Limits), "models": append([]string{}, h.Models...),
		"member_keys": h.MemberKeys, "member_limits": AuditedLimits(h.MemberLimits),
		"quotas": QuotasOf(h.Quotas), "member_quotas": QuotasOf(h.MemberQuotas),
	}
}

// AuditedLimits is what an audit row says of limits.
func AuditedLimits(limits map[ledger.Period]ledger.Micros) map[string]any {
	out := map[string]any{}
	for p, limit := range limits {
		out[string(p)] = int64(limit)
	}
	return out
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

// AboveOf is the state of a budget above another one.
func AboveOf(a ledger.Account) string {
	s := StateOf(a.Holder)
	if most, ok := a.Quotas[ledger.CallsPerMinute]; s == StateOpen && ok && most == 0 {
		return StateBlocked
	}
	if s == StateOpen && slices.ContainsFunc(a.Windows, func(w ledger.Standing) bool { return w.Limited && w.Available() == 0 }) {
		return StateExhausted
	}
	return s
}

// GatewayCallable is a model somebody may call, with what a client's configuration
// says of it.
type GatewayCallable struct {
	Name string `json:"name"`
	// Window is how many tokens the prompt and the answer add up to at most, and
	// MaxOutput how many the answer has.
	Window    int `json:"window"`
	MaxOutput int `json:"max_output"`
	// Images is whether a message may carry one.
	Images bool `json:"images"`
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
	Name   string       `json:"name,omitempty"`
	OrgID  string       `json:"org_id"`
	Above  GatewayAbove `json:"above"`
	// MemberKeys is whether the members may issue keys of their own.
	MemberKeys bool `json:"member_keys"`
	// MemberLimits are the limits that a new member starts with.
	MemberLimits map[ledger.Period]ledger.Micros `json:"member_limits"`
	// MemberQuotas are the quotas that a new member starts with.
	MemberQuotas map[ledger.Quota]int64 `json:"member_quotas"`
	Budget       GatewayBudgetView      `json:"budget"`
	Members      []GatewayMemberLine    `json:"members"`
	// Offered are the names of the models its organization may call.
	Offered []string `json:"offered_models"`
	// Callable are those that the list of no budget from the platform to the team
	// leaves out, whatever each has left to spend: its state says that.
	Callable []GatewayCallable `json:"callable_models"`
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
	// Callable are the models that the list of no budget from the platform to the
	// member leaves out, whatever each has left to spend: its state says that. A key
	// may have its own list.
	Callable []GatewayCallable `json:"callable_models"`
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
	// Quotas replace them all. Absent, which is what a client that does not know
	// them sends, they are kept; empty removes them. Zero admits no call.
	Quotas map[ledger.Quota]int64 `json:"quotas,omitzero" openapi:"optional"`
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

type GatewayMemberLimitsRequest struct {
	Rev int64 `json:"rev"`
	// MemberLimits replace them all. A member who has a budget keeps theirs.
	MemberLimits map[ledger.Period]ledger.Micros `json:"member_limits"`
	// MemberQuotas replace them all, and are kept when absent.
	MemberQuotas map[ledger.Quota]int64 `json:"member_quotas,omitzero" openapi:"optional"`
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
	// Limits, Models and Quotas are the key's own, under those of its team and its
	// member.
	Limits map[ledger.Period]ledger.Micros `json:"limits,omitempty"`
	Models []string                        `json:"models,omitempty"`
	Quotas map[ledger.Quota]int64          `json:"quotas,omitempty"`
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
