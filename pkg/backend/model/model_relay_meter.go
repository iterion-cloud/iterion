package model

import (
	"sync"

	"github.com/iterion-cloud/iterion/pkg/backend/credroute"
	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// The runner meters steps in preference to a delegate's aggregate. Bind
// each event to one launcher receipt, including the credential that never
// crossed. The mux reader handles events while its worker performs calls.
type relayMeter struct {
	mu        sync.Mutex
	pending   []pendingStep
	node      string
	iteration int
	spend     credroute.Spend
	emit      func(string, LLMStepInfo)
}

type pendingStep struct {
	number int
	bill   delegate.RelayUsage
}

func (r *modelRelay) bindSteps(handler *delegate.MultiplexerHandler, task delegate.Task, hooks EventHooks) {
	if hooks.OnLLMStepFinish == nil {
		return
	}
	m := &relayMeter{node: task.NodeID, iteration: task.Iteration, spend: r.spend, emit: hooks.OnLLMStepFinish}
	r.meter = m
	other := handler.OnEvent
	handler.OnEvent = func(kind string, data map[string]any) {
		if kind != string(store.EventLLMStepFinished) {
			if other != nil {
				other(kind, data)
			}
			return
		}
		// A missing or undecodable event leaves its bill pending. An
		// extra one cannot create another bill.
		_, _ = ApplyRelayedEvent(EventHooks{OnLLMStepFinish: m.observe}, m.node, kind, data)
	}
}

func (m *relayMeter) record(number int, bill delegate.RelayUsage) {
	if m == nil || bill == (delegate.RelayUsage{}) {
		return
	}
	m.mu.Lock()
	m.pending = append(m.pending, pendingStep{number, bill})
	m.mu.Unlock()
}

func (m *relayMeter) observe(_ string, s LLMStepInfo) {
	// Parallel conversations can return their events in different order.
	m.mu.Lock()
	for i, p := range m.pending {
		b := p.bill
		if b.Input == s.InputTokens && b.Output == s.OutputTokens && b.CacheRead == s.CacheReadTokens && b.CacheWrite == s.CacheWriteTokens &&
			b.Thinking == s.ReasoningTokens && (b.UnreportedCalls != 0) == s.UsageUnreported {
			m.pending = append(m.pending[:i], m.pending[i+1:]...)
			m.mu.Unlock()
			m.publish(s)
			return
		}
	}
	m.mu.Unlock()
}

func (m *relayMeter) publish(s LLMStepInfo) {
	s.Credential = m.spend
	if m.spend.Slot != "" {
		s.Provider = m.spend.Slot
	}
	m.emit(m.node, s)
}

// Both mux goroutines have joined. The answer may have been lost after
// the vendor charged the call, even if earlier steps arrived intact.
func (m *relayMeter) drain() {
	if m == nil {
		return
	}
	for _, p := range m.pending {
		b := p.bill
		m.publish(LLMStepInfo{Number: p.number, Iteration: m.iteration, FinishReason: "unknown",
			InputTokens: b.Input, OutputTokens: b.Output, CacheReadTokens: b.CacheRead, CacheWriteTokens: b.CacheWrite,
			ReasoningTokens: b.Thinking, UsageUnreported: b.UnreportedCalls != 0})
	}
	m.pending = nil
}
