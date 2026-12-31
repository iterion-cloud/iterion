package model

import (
	"context"
	"fmt"

	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// nodeValueContract derives the value contract one node execution reads its
// backend and sandbox values under (ADR-181 P9b) from the value format ctx
// binds — the read the runtime's own contract makes
// (delegate.RunValueContract) — for the run the node belongs to: the run id
// the engine threads on the trunk (WithRunID), else the one its template
// snapshot names, which a fan-out branch carries without the trunk's
// identity, else the run of the data binding ctx carries. Only
// withNodeValueContract calls it, at the entries of a node execution; every
// read below an entry takes the contract off the context
// (delegate.ValueContractFrom).
//
// A context that names no run and carries no data binding is read legacy,
// bound or not: no birth policy births format 2 × protocol 0
// (store.ExactBirths), and the store binds every protocol-1 run's data
// binding beside its format, so such a context binds a historical run, at
// most. A context bound to another run than the one the node names is
// refused (store.ErrValueFormatChanged).
func nodeValueContract(ctx context.Context) (delegate.ValueContract, error) {
	runID := RunIDFromContext(ctx)
	if runID == "" {
		if td := TemplateDataFromContext(ctx); td != nil {
			runID = td.RunID
		}
	}
	if runID == "" {
		binding, bound := store.RunDataBindingFrom(ctx)
		if !bound {
			return delegate.ValueContract{}, nil
		}
		runID = binding.Header().RunID
	}
	values, err := delegate.RunValueContract(ctx, runID)
	if err != nil {
		return delegate.ValueContract{}, fmt.Errorf("model: the run's value contract: %w", err)
	}
	return values, nil
}

// withNodeValueContract returns ctx carrying the value contract of the node
// execution ctx belongs to (nodeValueContract, delegate.WithValueContract).
// Every exported ClawExecutor entry the runtime calls that reaches a backend
// or a generation calls it first — Execute, ExecuteReviewCompanion,
// ExecuteHumanLLMForInteraction — so no read below it decodes under a
// contract nobody derived. An output-correction round is no fresh entry: it
// runs under the contract its handle froze when the node's execution failed
// validation (OutputCorrectionHandle.values).
func withNodeValueContract(ctx context.Context) (context.Context, error) {
	values, err := nodeValueContract(ctx)
	if err != nil {
		return nil, err
	}
	return delegate.WithValueContract(ctx, values), nil
}

// refuseInexactBackend refuses an exact task on a backend that does not read
// its output under the task's contract (delegate.CarriesExactValues), before
// it runs: claude_code, frozen by ADR-178, and every CLI-agent backend whose
// SDK decodes the answer into binary64 before iterion reads it. Typed, so the
// run classifies it as a capability the route lacks and a fallback route can
// serve the node.
func refuseInexactBackend(backendName string, backend delegate.Backend, task delegate.Task) error {
	if !task.Values.Exact() || delegate.CarriesExactValues(backend) {
		return nil
	}
	return &delegate.ErrCapabilityUnsupported{
		NodeID:     task.NodeID,
		Backend:    backendName,
		Capability: delegate.CapabilityExactValues,
		Remedy:     "route the node to claw, the one harness that carries an Exact run's values (ADR-178): this backend's answer is decoded into binary64 before iterion reads it",
	}
}
