package admin

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/iterion-cloud/iterion/pkg/llmgateway/catalog"
	"github.com/iterion-cloud/iterion/pkg/llmgateway/ledger"
	"github.com/iterion-cloud/iterion/pkg/llmgateway/usage"
)

// Count adds up the calls that ended since the last time, and what the
// certifications cost.
func (a *Admin) Count(ctx context.Context) error {
	now, err := a.Ledger.Clock()
	if err != nil {
		return err
	}
	last, err := a.Catalog.Certifications(ctx)
	errs := []error{err}
	for _, c := range last {
		errs = append(errs, a.keepTrial(ctx, c))
	}
	if err := a.Usage.Count(ctx, now); err != nil {
		errs = append(errs, fmt.Errorf("gateway administration: %w", err))
	}
	return errors.Join(errs...)
}

// keepTrial keeps what c cost so far: the catalog has the last certification of a
// model only.
func (a *Admin) keepTrial(ctx context.Context, c catalog.Certification) error {
	if c.Done == 0 {
		return nil
	}
	if err := a.Usage.PutTrial(ctx, usage.Trial{
		ID: c.Token, Model: c.Model, Provider: c.Provider, Day: usage.DayOf(c.Started, a.Books.Zone()),
		Calls: c.Done, Spent: c.Spent, Over: c.State != catalog.CertificationRuns,
	}); err != nil {
		return fmt.Errorf("gateway administration: %w", err)
	}
	return nil
}

// UsageFileLines is how many lines a file has at most.
const UsageFileLines = 50_000

// GatewayUsageSums are what calls add up to.
type GatewayUsageSums struct {
	// Calls reached a provider, or may have; FailedCalls are those it refused or
	// failed, and that cost nothing.
	Calls       int64 `json:"calls"`
	FailedCalls int64 `json:"failed_calls"`
	// The tokens the provider reported. InputTokens include CachedTokens.
	InputTokens  int64 `json:"input_tokens"`
	CachedTokens int64 `json:"cached_tokens"`
	OutputTokens int64 `json:"output_tokens"`
	// Amount is what the budgets counted.
	Amount ledger.Micros `json:"amount"`
	// EstimatedCalls ended without anybody saying what they used. They count the
	// most they could cost, EstimatedAmount, which is in Amount.
	EstimatedCalls  int64         `json:"estimated_calls"`
	EstimatedAmount ledger.Micros `json:"estimated_amount"`
	// Corrected is what the cost of some of them, known too late for the budgets,
	// adds to Amount: below zero most often.
	Corrected ledger.Micros `json:"corrected"`
}

// UsageSumsOf are s as a view says them.
func UsageSumsOf(s usage.Sums) GatewayUsageSums {
	return GatewayUsageSums{
		Calls: s.Calls, FailedCalls: s.Failed, InputTokens: s.Input, CachedTokens: s.Cached, OutputTokens: s.Output,
		Amount: s.Amount, EstimatedCalls: s.Estimated, EstimatedAmount: s.EstimatedAmount, Corrected: s.Corrected,
	}
}

// GatewayUsageLine is one line of a report. It has what the report tells apart. A
// name is absent once what it named is gone: the id stays.
type GatewayUsageLine struct {
	Day      string `json:"day,omitempty"`
	OrgID    string `json:"org_id,omitempty"`
	OrgName  string `json:"org_name,omitempty"`
	TeamID   string `json:"team_id,omitempty"`
	TeamName string `json:"team_name,omitempty"`
	// UserID is absent from the line of the keys of a team and of its bots.
	UserID   string `json:"user_id,omitempty"`
	UserName string `json:"user_name,omitempty"`
	KeyID    string `json:"key_id,omitempty"`
	KeyName  string `json:"key_name,omitempty"`
	// KeyLast4 ends the key's secret, and Bot is the one it was issued to.
	KeyLast4 string `json:"key_last4,omitempty"`
	Bot      string `json:"bot,omitempty"`
	Model    string `json:"model,omitempty"`
	Provider string `json:"provider,omitempty"`
	GatewayUsageSums
}

// GatewayUsageTrial is one certification of a model, which no budget counts.
type GatewayUsageTrial struct {
	Day      string `json:"day"`
	Model    string `json:"model"`
	Provider string `json:"provider,omitempty"`
	Calls    int    `json:"calls"`
	// Amount is by the tokens the provider reported, and the most a call could cost
	// where it reported none.
	Amount ledger.Micros `json:"amount"`
	// Ended is false while it runs, and for one that its server left: it may have
	// cost more.
	Ended bool `json:"ended"`
}

// GatewayUsageView is what was used in some days, by what a report tells apart.
type GatewayUsageView struct {
	// From and To are its days, both included, and Today the one it is, in the time
	// zone of the budgets.
	From  string `json:"from"`
	To    string `json:"to"`
	Today string `json:"today"`
	Zone  string `json:"zone"`
	// TeamID is the one team it covers, for a token that reaches no other.
	TeamID string `json:"team_id,omitempty"`
	// By is what tells its lines apart, among day, org, team, member, key, model and
	// provider: a member comes with their team, a team with its organization.
	By []usage.Dimension `json:"by"`
	// CountedAt is when the calls were counted last: those since are not here. It is
	// absent before the first count.
	CountedAt *time.Time       `json:"counted_at,omitempty"`
	Total     GatewayUsageSums `json:"total"`
	// Lines are the dearest first. More is how many others are in Total alone.
	Lines []GatewayUsageLine `json:"lines"`
	More  int                `json:"more"`
	// Certifications are those begun in these days, for the whole platform alone.
	Certifications []GatewayUsageTrial `json:"certifications,omitempty"`
}
