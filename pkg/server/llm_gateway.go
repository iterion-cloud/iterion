package server

import (
	"context"
	"time"

	"github.com/iterion-cloud/iterion/pkg/lease"
)

const (
	// llmGatewayInterval is the pace of the reconciliations: how long an end
	// that a dead server left half-way can wait.
	llmGatewayInterval = 5 * time.Minute
	// llmGatewayLeasePace is the lease's renewal and campaign pace.
	llmGatewayLeasePace = time.Minute
)

func (s *Server) llmGatewayStarts() bool { return s.cfg.LLMGateway != nil }

// runElectedLLMGateway reconciles the LLM gateway with iterion on the one
// replica that holds its lease (ADR-196, decision 2). A pass is idempotent.
func (s *Server) runElectedLLMGateway(ctx context.Context) {
	health := s.newLeaseHealth()
	err := lease.Run(ctx, s.leases, lease.Spec{
		Name: leaseLLMGateway, Owner: s.replicaID, TTL: 3 * llmGatewayLeasePace, Retry: llmGatewayLeasePace,
		Info: s.infof, Warn: s.warnf, Health: health,
	}, func(ctx context.Context) {
		ticker := time.NewTicker(llmGatewayInterval)
		defer ticker.Stop()
		for {
			if health.Observe(s.reconcileLLMGateway(ctx)) {
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	})
	if err != nil && ctx.Err() == nil {
		s.warnf("LLM gateway: the lease campaign ended: %v — an end that a dead server left half-way waits", err)
	}
}

func (s *Server) reconcileLLMGateway(ctx context.Context) lease.PassVerdict {
	var pass lease.Pass
	done, err := s.cfg.LLMGateway.Reconcile(ctx)
	if done.Settled+done.KeysOff+done.Dropped > 0 {
		s.infof("LLM gateway: the reconciliation settled %d accesses, turned off %d keys whose team changed organization, removed %d budgets of nobody", done.Settled, done.KeysOff, done.Dropped)
	}
	if err != nil {
		s.warnf("LLM gateway: %v — the next reconciliation, in %s, starts again", err, llmGatewayInterval)
		pass.FailedUnlessDone(ctx, err)
	} else {
		pass.SucceededUnlessDone(ctx)
	}
	return pass.Verdict()
}
