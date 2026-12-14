package botreplay

import (
	"context"

	"github.com/iterion-cloud/iterion/pkg/store"
)

// recordLaunch is the birth of the run Record drives its node under: a root
// of its disposable store, born through the launch preimage port under that
// store's own birth policy (ADR-181 D5c). No engine executes it, so its
// launch states the run ID, the workflow's name and the scenario's input
// alone.
func recordLaunch(ctx context.Context, runID, workflowName string, input map[string]any) (store.RunInvocationPreparation, error) {
	preimage, err := store.FreezeRunLaunch(ctx, &store.Run{ID: runID, WorkflowName: workflowName, Inputs: input})
	if err != nil {
		return nil, err
	}
	return store.LaunchBirthInvocation{Preimage: preimage}, nil
}
