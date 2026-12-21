package auth

import (
	"context"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
)

// RiskInputs carries the facts of one sign-in attempt that the risk seam
// reads. The server fills the device cookie, client network, user agent and
// TLS transport class through WithRiskInputs; AccountID and Now are set by
// the auth service when they are absent.
type RiskInputs struct {
	AccountID   string
	DeviceToken string
	Network     string
	UserAgent   string
	Transport   mfa.Transport
	Now         time.Time
}

// RiskEvaluator turns one sign-in attempt into the signals present. A nil
// Config.Risk leaves every signal absent; an error is treated as every
// signal present (fail closed to a challenge, never to a skip).
type RiskEvaluator interface {
	Signals(ctx context.Context, in RiskInputs) (mfa.RiskSignals, error)
}

// RiskFunc adapts a function to RiskEvaluator (fixtures and tests).
type RiskFunc func(context.Context, RiskInputs) (mfa.RiskSignals, error)

func (f RiskFunc) Signals(ctx context.Context, in RiskInputs) (mfa.RiskSignals, error) {
	return f(ctx, in)
}

type riskInputsKey struct{}

// WithRiskInputs attaches the request's sign-in observations to ctx.
func WithRiskInputs(ctx context.Context, in RiskInputs) context.Context {
	return context.WithValue(ctx, riskInputsKey{}, in)
}

func riskInputsFrom(ctx context.Context) RiskInputs {
	in, _ := ctx.Value(riskInputsKey{}).(RiskInputs)
	return in
}
