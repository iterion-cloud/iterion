package delegate

import (
	"context"
	"sync/atomic"
)

// RelayUsage is a single model call's charge, recorded on the launcher even
// if the sandbox runner disconnects before receiving the decision. Cache
// classes are disjoint from Input. Thinking is already included in Output.
type RelayUsage struct {
	Input, Output, CacheRead, CacheWrite, Thinking int
	UnreportedCalls                                int
}

// A complete-turn provider may receive its bill before the caller can
// consume the stream. Retain one immutable receipt for this request only.
// The cold watchdog must still be able to leave a stuck caller behind.
type modelReceiptKey struct{}
type modelAttempt struct {
	receipt atomic.Pointer[RelayUsage]
	phase   atomic.Uint32
}

const (
	attemptUnmarked uint32 = iota
	attemptPreparing
	attemptAdmitted
	attemptWithdrawn
)

func attempt(ctx context.Context) *modelAttempt {
	a, _ := ctx.Value(modelReceiptKey{}).(*modelAttempt)
	return a
}

// BeginModelSetup marks a provider which cannot send a billable request
// until it wins AdmitModelCall. Unmarked clients stay conservative.
func BeginModelSetup(ctx context.Context) {
	if a := attempt(ctx); a != nil {
		a.phase.CompareAndSwap(attemptUnmarked, attemptPreparing)
	}
}

// WithdrawModelSetup fences a late start before telling the caller that
// no inference was possible. An already admitted call can still be billed.
func WithdrawModelSetup(ctx context.Context) bool {
	a := attempt(ctx)
	return a != nil && a.phase.CompareAndSwap(attemptPreparing, attemptWithdrawn)
}

// AdmitModelCall commits the local admission after the durable guard.
func AdmitModelCall(ctx context.Context) bool {
	a := attempt(ctx)
	return a == nil || a.phase.CompareAndSwap(attemptPreparing, attemptAdmitted)
}

// ShareModelReceipt passes only the per-call settlement slot to an
// independently cancelled loopback handler.
func ShareModelReceipt(handler, turn context.Context) context.Context {
	if a := attempt(turn); a != nil {
		return context.WithValue(handler, modelReceiptKey{}, a)
	}
	return handler
}

func WithModelReceipt(ctx context.Context) context.Context {
	return context.WithValue(ctx, modelReceiptKey{}, new(modelAttempt))
}

// ReportModelReceipt records counters, never a decision. A gateway and
// the enclosing turn can both observe the same receipt.
func ReportModelReceipt(ctx context.Context, receipt RelayUsage) {
	if a := attempt(ctx); a != nil {
		a.receipt.CompareAndSwap(nil, &receipt)
	}
}

// ModelReceipt returns only a receipt that has already settled.
func ModelReceipt(ctx context.Context) (RelayUsage, bool) {
	if a := attempt(ctx); a != nil {
		if receipt := a.receipt.Load(); receipt != nil {
			return *receipt, true
		}
	}
	return RelayUsage{}, false
}
