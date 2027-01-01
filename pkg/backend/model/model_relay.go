package model

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math"
	"time"

	"github.com/iterion-cloud/iterion/pkg/backend/credroute"
	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/backend/modelroute"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
	"github.com/iterion-cloud/iterion/pkg/errtrack"
)

// The launcher is the only party that can choose the endpoint, the pair
// of programs and its call allowance. A runner asks for a decision, never
// a credential, a host file or the execution of a tool.
type sandboxTurnProvider interface {
	SandboxCallLimit() int
	RelayTurn(ctx context.Context, data json.RawMessage, maxTokens int, effort string) (json.RawMessage, delegate.RelayUsage, error)
}

// Only a reconciled refusal of the single forced output tool may be
// retried. The relay needs both an exact next request and the corresponding
// client notification. The direct client uses the error classification.
type formattingRetry interface {
	LowEffortRetry() (request, refusal json.RawMessage)
}

type relayBinding struct {
	spec   string
	client api.APIClient
}

func relayUnsupported(what string) error {
	return &delegate.ErrCapabilityUnsupported{Backend: modelroute.ACP, Capability: what,
		Remedy: "bind a qualified run-scoped launcher with an explicit sandbox inference allowance"}
}

// BindModelRelay seals a fresh __claw-runner registry to a single model
// before it is shared with the generation loop and its subagents. Check
// both resolution paths before considering a vendor factory or a key.
func (r *Registry) BindModelRelay(spec string, client api.APIClient) error {
	if !r.forwardedEnv || r.relay != nil || client == nil || modelroute.Parse(spec).Provider != modelroute.ACP {
		return relayUnsupported("sandbox model binding")
	}
	r.relay = &relayBinding{spec: spec, client: client}
	return nil
}

func (b *relayBinding) resolve(spec string) (api.APIClient, error) {
	if b.spec != spec {
		return nil, relayUnsupported("model outside the sandbox binding")
	}
	return b.client, nil
}

func resolveModelRelay(ctx context.Context, reg *Registry, call credroute.Call) (clawResolution, error) {
	if reg == nil {
		return clawResolution{}, clawRefusal(call, relayUnsupported("missing launcher registry"))
	}
	if !credroute.CarriedRunTrust(ctx).Trusted() || call.Leg.Provider != "" {
		return clawResolution{}, clawRefusal(call, relayUnsupported("untrusted workspace or provider override on a model relay"))
	}
	// Use the ordinary credential walk, including its sealed-run refusal.
	// Never populate the sandbox environment from the launcher's providers.
	client, spend, err := reg.resolveSpend(ctx, call.Spec)
	if err != nil {
		var ambient *ErrAmbientCredentialRefused
		if !errors.As(err, &ambient) {
			err = relayUnsupported("run-scoped sandbox provider")
		}
		return clawResolution{}, clawRefusal(call, err)
	}
	provider, ok := client.(sandboxTurnProvider)
	if !ok || provider.SandboxCallLimit() <= 0 {
		return clawResolution{}, clawRefusal(call, relayUnsupported("sandbox inference allowance"))
	}
	return clawResolution{relay: provider, spend: spend, env: map[string]string{}}, nil
}

// The multiplexer has one worker, which it joins on every exit. The
// launcher settles the receipt ledger only after that join. A reply
// lost on the way back to the container still carries a charge.
type modelRelay struct {
	formatRetry             json.RawMessage
	meter                   *relayMeter
	spend                   credroute.Spend
	provider                sandboxTurnProvider
	spec, effort            string
	screen                  func(string) string
	limit, maxTokens, calls int
	usage                   Usage
	cause                   error
	redact                  func(string) string
	refusal                 error // the vendor's, to the last call, when the runner may call again
	refused                 int   // calls the vendor refused
	answered                bool  // a call was answered, in the asked form or not
	completed               bool
}

func newModelRelay(task delegate.Task, provider sandboxTurnProvider) *modelRelay {
	ceiling := task.MaxTokens
	if ceiling <= 0 {
		ceiling = defaultMaxTokens
	}
	return &modelRelay{provider: provider, spec: task.Model, limit: provider.SandboxCallLimit(), maxTokens: ceiling,
		effort: coerceEffortForRoute(task.ReasoningEffort, modelroute.Parse(task.Model)), screen: task.ScreenModelText, redact: task.RedactSecrets}
}

// Refuse the whole payload if the runner included a known secret. A raw
// JSON substring check would miss escaped text. Rewriting arbitrary keys
// or a tool schema on the way to the model could change its meaning.
func relayTextAllowed(v any, screen func(string) string) bool {
	switch x := v.(type) {
	case string:
		return screen(x) == x
	case json.Number:
		return screen(x.String()) == x.String()
	case map[string]any:
		for key, child := range x {
			if screen(key) != key || !relayTextAllowed(child, screen) {
				return false
			}
		}
	case []any:
		for _, child := range x {
			if !relayTextAllowed(child, screen) {
				return false
			}
		}
	}
	return true
}

func (r *modelRelay) request(ctx context.Context, data json.RawMessage) (json.RawMessage, error) {
	if r.cause != nil {
		return nil, r.cause
	}
	if r.calls >= r.limit {
		r.cause = relayUnsupported("sandbox inference allowance exhausted")
		return nil, r.cause
	}
	if r.screen != nil {
		value, ok, err := delegate.ExactValueContract().DecodeObject(ctx, data)
		if err != nil || !ok || !relayTextAllowed(value, r.screen) {
			r.cause = relayUnsupported("unscreened sandbox model request")
			return nil, r.cause
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r.refusal = nil
	effort := r.effort
	retrying := r.formatRetry != nil
	if retrying {
		// Exactly one formatting pass may follow the refused result. Neither
		// new messages, other tools nor another change of effort are allowed.
		if !bytes.Equal(data, r.formatRetry) {
			r.cause = relayUnsupported("changed formatting retry")
			return nil, r.cause
		}
		r.formatRetry = nil
		effort = "low"
	}
	r.calls++
	reply, bill, err := r.provider.RelayTurn(ctx, data, r.maxTokens, effort)
	if !r.record(bill) {
		r.meter.record(r.calls, delegate.RelayUsage{UnreportedCalls: 1})
		r.cause = errors.Join(errtrack.ErrAmbiguousEffect, errors.New("claw: invalid sandbox inference accounting"))
		return nil, r.cause
	}
	r.meter.record(r.calls, bill)
	if err != nil {
		// Claw can lower the effort of a settled formatting miss once.
		// Reserve only the exact replacement approved by the launcher.
		var format formattingRetry
		if !retrying && ctx.Err() == nil && r.calls < r.limit && effortRank(effort) > effortRank("low") &&
			len(reply) > 0 && bill.UnreportedCalls == 0 && !errtrack.IsAmbiguousEffect(err) && errors.As(err, &format) {
			if next, offer := format.LowEffortRetry(); len(next) > 0 && len(offer) > 0 {
				r.formatRetry, r.answered = next, true
				return offer, nil
			}
		}
		// All other refusals remain terminal. Retain the classification only.
		var unsupported *delegate.ErrCapabilityUnsupported
		r.cause = errors.New("claw: sandbox model decision refused")
		if errors.As(err, &unsupported) {
			r.cause = relayUnsupported("sandbox model decision")
		}
		var refusal *api.APIError
		if !errtrack.IsAmbiguousEffect(err) && errors.As(err, &refusal) {
			r.refused++
			r.cause = redactedThrough(r.redact, refusal)
			// The runner's loop goes on as it does for a direct provider: it
			// calls again, or compacts the conversation first, while the
			// allowance lasts. It makes a formatting pass once, and settles
			// the node without it.
			again := delegate.IsContextWindowError(refusal) ||
				refusal.IsRetryable() && !delegate.IsUsageWindow(clawUsageWindow(refusal, time.Now()))
			if len(reply) > 0 && (retrying || again && r.calls < r.limit) {
				if !retrying {
					r.refusal = r.cause
				}
				r.cause = nil
				return reply, nil
			}
		}
		if errtrack.IsAmbiguousEffect(err) {
			r.cause = errors.Join(errtrack.ErrAmbiguousEffect, r.cause)
		}
	} else if len(reply) == 0 || bill.UnreportedCalls != 0 {
		r.cause = errors.Join(errtrack.ErrAmbiguousEffect, errors.New("claw: incomplete sandbox decision"))
		return nil, r.cause
	}
	if r.cause != nil {
		if len(reply) != 0 {
			return reply, delegate.ErrModelRelayTerminal
		}
		return nil, r.cause
	}
	r.answered = true
	return reply, nil
}

func (r *modelRelay) record(b delegate.RelayUsage) bool {
	u := &r.usage
	if b.Input < 0 || b.Output < 0 || b.Input > math.MaxInt-u.TotalTokens || b.Output > math.MaxInt-u.TotalTokens-b.Input ||
		b.CacheRead < 0 || b.CacheRead > math.MaxInt-u.CacheReadTokens || b.CacheWrite < 0 || b.CacheWrite > math.MaxInt-u.CacheWriteTokens ||
		b.Thinking < 0 || b.Thinking > b.Output || b.UnreportedCalls < 0 || b.UnreportedCalls > 1 {
		u.UnreportedCalls++
		return false
	}
	u.InputTokens += b.Input
	u.OutputTokens += b.Output
	u.TotalTokens += b.Input + b.Output
	u.CacheReadTokens += b.CacheRead
	u.CacheWriteTokens += b.CacheWrite
	u.ReasoningTokens += b.Thinking
	u.UnreportedCalls += b.UnreportedCalls
	return true
}

func (r *modelRelay) settle(ctx context.Context, out *delegate.Result, verdict *error) {
	r.meter.drain()
	// A node stopped in the wait that follows a refusal ends on its stop.
	if r.cause == nil && *verdict != nil && ctx.Err() == nil {
		r.cause = r.refusal
	}
	if r.formatRetry != nil && r.cause == nil {
		r.cause = relayUnsupported("unfinished formatting retry")
	}
	if r.cause != nil {
		// The launcher's cause comes first: the runner's names it without the
		// vendor's words, and a reader takes the first it knows.
		*verdict = errors.Join(r.cause, *verdict)
	}
	if !r.answered && *verdict == nil {
		*verdict = relayUnsupported("sandbox result without a model decision")
	}
	if !r.completed && r.calls > r.refused {
		// A charge, a decision, or its tool may have outlived the reply.
		*verdict = errors.Join(errtrack.ErrAmbiguousEffect, *verdict)
	}
	// Only the launcher's receipts can authorize a bill. This replaces
	// the runner's cumulative view instead of adding it a second time.
	out.Tokens = r.usage.TotalTokens
	out.ThinkingTokens = r.usage.ReasoningTokens
	out.CostUSD = estimateUsageCost(ctx, r.spec, r.usage)
	out.CostIsSessionTotal = false
	out.UnreportedCalls = r.usage.UnreportedCalls
	out.Credential = r.spend
	out.EffectiveModel = r.spec
	if *verdict != nil {
		discardCrossingAnswer(out)
	}
	if out.Output != nil {
		stampDelegateOutputMeta(out.Output, *out, delegate.BackendClaw)
	}
}
