package runview

import (
	"context"
	"fmt"
	"runtime/debug"
	"sort"
	"time"

	"github.com/iterion-cloud/iterion/pkg/store"
)

// pipelineSchedulerInterval is the backstop poll cadence for the pipeline
// scheduler. The primary wakeup is the queue's signal (a slot freed or an
// item enqueued); the ticker only catches a missed signal or a restart
// backlog, so it can be lazy.
const pipelineSchedulerInterval = 5 * time.Second

// enqueuePipeline parks an over-limit root launch. The in-memory FIFO
// entry was already added by admitOrEnqueue; here we persist a queued run
// doc so the board renders the waiting pipeline in TODO and it survives a
// restart. It is born through the store's birth port (ADR-181 D3) under the
// store's birth policy, read here and again inside the birth:
//
//   - a store that births legacy gets the queued doc this path has always
//     written (queuedLaunch), in one insert. Best-effort: if the store can't
//     create it, the FIFO entry still starts the run later;
//   - a store that births Exact × Incarnation gets the launch preimage of the
//     engine the scheduler's start builds (startInProcess, withQueuedBirth),
//     so that start finds the birth equal to its stamp and saves nothing. A
//     launch that cannot be born there is refused and leaves the queue: an
//     Exact run is never started on a document it was not born with.
func (s *Service) enqueuePipeline(parent context.Context, runID string, spec LaunchSpec, position int) (*LaunchResult, error) {
	if policy, err := store.BirthPolicyOf(parent, s.store); err == nil && policy == store.ExactBirths {
		if _, err := s.startInProcess(withQueuedBirth(parent), runID, spec, true); err != nil {
			s.pipelineQueue.dropQueued(runID)
			return nil, err
		}
	} else if err := s.persistQueuedLaunch(parent, runID, spec); err != nil {
		// The FIFO entry is then memory-only: rebuildPipelineQueue reads
		// the store on restart, so this queued launch is LOST if the
		// server restarts before a slot frees.
		s.logger.Warn("runview: persist queued pipeline %s: %v (queue entry is memory-only — lost on server restart)", runID, err)
	}
	s.logger.Info("runview: pipeline %s queued at position %d (concurrency cap %d reached)", runID, position, s.maxConcurrentPipelines)
	closed := make(chan struct{})
	close(closed)
	return &LaunchResult{RunID: runID, Done: closed, QueuePosition: position}, nil
}

// persistQueuedLaunch births the queued doc of a parked launch on a store
// that births legacy (queuedLaunch), through the birth port.
func (s *Service) persistQueuedLaunch(parent context.Context, runID string, spec LaunchSpec) error {
	wfName := ""
	if wf, _, _, cErr := compileForLaunch(spec.FilePath, spec.Source, spec.BundleDir, spec.BundleEntry, s.effectiveWorkDir(spec.WorkDir), spec.Trust); cErr == nil {
		wfName = wf.Name
	}
	launch, err := store.FreezeRunLaunch(parent, queuedLaunch(runID, wfName, spec))
	if err != nil {
		return err
	}
	_, err = store.PersistLaunchBirth(parent, s.store, launch)
	return err
}

// queuedLaunch is the queued doc a parked launch persists on a store that
// births legacy: its workflow, file, bot and inputs, and what a restart
// cannot reopen — inline host workflows have no file, so their source and
// the already-resolved model/funding choices are kept with the queued run,
// just as the cloud publication does — with its run name and execution
// context. The engine's start stamps the rest and saves, as every legacy
// start does.
func queuedLaunch(runID, wfName string, spec LaunchSpec) *store.Run {
	inputs := varsToInputs(spec.Vars)
	return &store.Run{
		ID:                   runID,
		WorkflowName:         wfName,
		FilePath:             spec.FilePath,
		BotID:                spec.BotID,
		Inputs:               inputs,
		Status:               store.RunStatusQueued,
		WorkflowSource:       spec.Source,
		LLMRoutePolicy:       spec.LLMRoutePolicy,
		PoolAttachment:       spec.PoolAttachment,
		LaunchModelOverrides: RunModelOverrides(spec.ModelOverrides),
		Name:                 store.GenerateRunName(spec.FilePath + ":" + runID),
		ExecutionContext:     spec.ExecutionContext.Clone(),
	}
}

// startPipelineScheduler runs the goroutine that admits queued roots as
// slots free. No-op when the concurrency cap is disabled.
func (s *Service) startPipelineScheduler() {
	if s.pipelineQueue == nil {
		return
	}
	s.pipelineStop = make(chan struct{})
	go func() {
		t := time.NewTicker(pipelineSchedulerInterval)
		defer t.Stop()
		for {
			select {
			case <-s.pipelineStop:
				return
			case <-s.pipelineQueue.wake:
			case <-t.C:
			}
			if s.draining.Load() {
				return
			}
			for _, it := range s.pipelineQueue.dequeueReady() {
				// Contain a per-item launch panic so one poisoned queue
				// entry cannot kill the scheduler and strand every
				// waiting pipeline behind it.
				func() {
					defer func() {
						if r := recover(); r != nil && s.logger != nil {
							s.logger.Error("runview: PANIC starting queued pipeline %s: %v\n%s", it.runID, r, debug.Stack())
						}
					}()
					s.startQueuedRun(it)
				}()
			}
		}
	}()
}

// stopPipelineScheduler ends the scheduler goroutine. Idempotent (Stop
// and Drain may both run in one teardown). Queued pipelines stay
// persisted as queued docs and are recovered on the next boot, so
// stopping the scheduler never strands them.
func (s *Service) stopPipelineScheduler() {
	s.pipelineStopOnce.Do(func() {
		if s.pipelineStop != nil {
			close(s.pipelineStop)
		}
	})
}

// startQueuedRun starts a root that had been deferred by the concurrency
// gate. Its queued doc already exists, so it starts with precreate=false
// (the engine claims the queued doc via runResolveDoc). On a start error
// the reserved slot is released and the doc is failed so it leaves the
// board's TODO lane.
func (s *Service) startQueuedRun(it queuedItem) {
	queued := s.queuedRunContext(it.runID)
	// A run cancelled while it waited must not be started by the drain that
	// happened to pop it. dropQueued normally removes it first; this is the
	// belt-and-braces for the dequeue-then-cancel interleaving.
	if r, err := s.store.LoadRun(store.WithoutTenantFilter(queued), it.runID); err == nil &&
		r.Status != store.RunStatusQueued {
		s.pipelineQueue.slotFreed(it.runID)
		return
	}
	if _, err := s.startInProcess(queued, it.runID, it.spec, false); err != nil {
		s.logger.Warn("runview: start queued pipeline %s: %v", it.runID, err)
		s.pipelineQueue.slotFreed(it.runID)
		ctx := store.WithoutTenantFilter(queued)
		if uErr := store.FailRunAtLaunch(ctx, s.store, it.runID, "queued pipeline failed to start: "+err.Error()); uErr != nil {
			s.logger.Warn("runview: mark queued pipeline %s failed: %v", it.runID, uErr)
		}
	}
}

// queuedRunContext is the context a queued root is started under:
// context.Background(), bound, for a run born under the incarnation data
// protocol (an Exact birth, enqueuePipeline), to the birth its store holds,
// observed once through the read door (store.ObserveRun): its value format
// and its data binding, without which such a run refuses every read and
// write. A run under the historical protocol, or one the door cannot
// observe, is started unbound, as it always was.
func (s *Service) queuedRunContext(runID string) context.Context {
	base := context.Background()
	observed, run, err := store.ObserveRun(store.WithoutTenantFilter(base), s.store, runID, store.LockFreeObservation())
	if err != nil || run.DataProtocol != store.IncarnationRunData {
		return base
	}
	binding, ok := store.RunDataBindingFrom(observed)
	if !ok {
		return base
	}
	bound, err := store.BindRunValueFormat(base, run)
	if err == nil {
		bound, err = store.WithRunDataBinding(bound, binding)
	}
	if err != nil {
		s.logger.Warn("runview: bind queued pipeline %s to its birth: %v", runID, err)
		return base
	}
	return bound
}

// rebuildPipelineQueue recovers pipelines left waiting (persisted as
// queued docs) by a previous process lifetime, re-enqueuing them oldest-
// first so FIFO order survives a restart. Only ROOT queued docs occupy a
// slot. The in-memory launch spec is reconstructed minimally from the doc
// (file path or inline source + inputs + model/funding choices); other launch overrides (backend,
// merge-into, branch-name, compress, permission) are not recovered — a
// documented V1 limitation. No-op when the cap is disabled.
func (s *Service) rebuildPipelineQueue() {
	if s.pipelineQueue == nil {
		return
	}
	ctx := store.WithoutTenantFilter(context.Background())
	ids, err := s.store.ListRuns(ctx)
	if err != nil {
		s.logger.Warn("runview: rebuild pipeline queue: list runs: %v", err)
		return
	}
	type queuedDoc struct {
		id   string
		at   time.Time
		spec LaunchSpec
	}
	var recovered []queuedDoc
	for _, id := range ids {
		r, err := s.store.LoadRun(ctx, id)
		if err != nil || r.Status != store.RunStatusQueued || r.ParentRunID != "" {
			continue
		}
		at := r.CreatedAt
		if r.QueuedAt != nil {
			at = *r.QueuedAt
		}
		recovered = append(recovered, queuedDoc{
			id: id,
			at: at,
			spec: LaunchSpec{
				RunID:            id,
				FilePath:         r.FilePath,
				Source:           r.WorkflowSource,
				LLMRoutePolicy:   r.LLMRoutePolicy,
				PoolAttachment:   r.PoolAttachment,
				ModelOverrides:   ModelOverrideEntriesFromRun(r.LaunchModelOverrides),
				BotID:            r.BotID,
				Vars:             inputsToVars(r.Inputs),
				ExecutionContext: r.ExecutionContext.Clone(),
				// Carry the ticket through the restart so a recovered launch
				// can still spend its own needs-attention reservation in
				// dequeueReady. The board stamps Source.IssueID at launch, so
				// it is available here; leaving it empty made every recovered
				// pipeline anonymous to the reservation gate.
				PipelineTicketID: pipelineTicketIDOf(r),
			},
		})
	}
	sort.Slice(recovered, func(i, j int) bool { return recovered[i].at.Before(recovered[j].at) })
	for _, d := range recovered {
		s.pipelineQueue.enqueueRebuilt(d.id, d.spec)
	}
	if len(recovered) > 0 {
		s.logger.Info("runview: recovered %d queued pipeline(s) from a previous session", len(recovered))
	}
}

// varsToInputs converts launch --var overrides (strings) into the run's
// inputs map, used to persist a queued doc so the board can render its
// entry input.
func varsToInputs(vars map[string]string) map[string]any {
	if len(vars) == 0 {
		return nil
	}
	out := make(map[string]any, len(vars))
	for k, v := range vars {
		out[k] = v
	}
	return out
}

// inputsToVars best-effort reconstructs launch --var strings from a
// persisted run's inputs when recovering a queued pipeline across a
// restart. Non-string inputs are stringified (launch vars are strings in
// practice), which is lossy only for complex values — acceptable for V1.
func inputsToVars(inputs map[string]any) map[string]string {
	if len(inputs) == 0 {
		return nil
	}
	out := make(map[string]string, len(inputs))
	for k, v := range inputs {
		switch t := v.(type) {
		case string:
			out[k] = t
		default:
			out[k] = fmt.Sprintf("%v", t)
		}
	}
	return out
}
