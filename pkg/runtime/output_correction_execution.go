package runtime

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/iterion-cloud/iterion/pkg/backend/model"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// A lost grant is a stopped attempt, never permission to adopt another owner's
// epoch. The caller must unwind its resources without running another round.
var errCorrectionOwnershipLost = fmt.Errorf("%w: output correction execution ownership lost", ErrAdmissionStopped)

var ErrExecutionOutcomeCASUnavailable = errors.New("runtime: execution store lacks outcome compare-and-set")

func requireExecutionOutcomeCAS(runs store.RunStore, runID string) error {
	if store.AsRunOutcomeCASStore(runs) == nil {
		return fmt.Errorf("%w for run %s", ErrExecutionOutcomeCASUnavailable, runID)
	}
	return nil
}

// correctionExecution is invocation authority, obtained from the successful
// atomic claim response. Its authority is immutable, and it is shared by a
// run's branches. This carrier is deliberately not installed by Engine yet:
// the owned claim and checkpoint callsites must be composed before
// activation.
//
// ownEpochs is the one fact it gathers on the way: the epochs this
// execution's own status writes left the run at. Every status change rotates
// the epoch, so a run this execution paused, parked or ended no longer reads
// at the grant's: a branch's pause at the epoch it nominated
// (pauseBranchAtHuman, store.WithModelBranchPause), the trunk's pause
// (noteOwnPause) and every outcome the engine's fenced writes recorded
// (noteOwnOutcome). A run at one of those epochs is this execution's own
// document; at any other it is another writer's (ownsDocument,
// stopOutcomeOf).
type correctionExecution struct {
	runs      store.RunStore
	ledger    store.OutputCorrectionCASStore
	authority store.RunExecutionAuthority

	ownMu     sync.Mutex
	ownEpochs map[string]bool
	// paused: the trunk's pause of this execution landed, whoever moved the run
	// since.
	paused bool

	handover handover
}

// noteOwnEpoch records an epoch one of this execution's own status writes
// left the run at.
func (x *correctionExecution) noteOwnEpoch(epoch string) {
	if epoch == "" {
		return
	}
	x.ownMu.Lock()
	defer x.ownMu.Unlock()
	if x.ownEpochs == nil {
		x.ownEpochs = make(map[string]bool)
	}
	x.ownEpochs[epoch] = true
}

// ownsEpoch reports whether noteOwnEpoch recorded epoch.
func (x *correctionExecution) ownsEpoch(epoch string) bool {
	x.ownMu.Lock()
	defer x.ownMu.Unlock()
	return epoch != "" && x.ownEpochs[epoch]
}

// notePaused records that the trunk's pause of this execution landed.
func (x *correctionExecution) notePaused() {
	x.ownMu.Lock()
	defer x.ownMu.Unlock()
	x.paused = true
}

// pausedTrunk reports whether notePaused did.
func (x *correctionExecution) pausedTrunk() bool {
	x.ownMu.Lock()
	defer x.ownMu.Unlock()
	return x.paused
}

func acquireCorrectionExecution(ctx context.Context, runs store.RunStore, observed *store.Run, intent store.RunExecutionIntent, publishedAt time.Time) (*correctionExecution, error) {
	ledger := store.AsObservedExecutionStore(runs)
	if ledger == nil {
		return nil, nil
	}
	if observed == nil {
		return nil, errors.New("output correction: claim without run snapshot")
	}
	if err := requireExecutionOutcomeCAS(runs, observed.ID); err != nil {
		return nil, err
	}
	expected := store.RunExecutionExpectation{Version: observed.CASVersion, Epoch: observed.ExecutionEpoch, Status: observed.Status, QueuedAt: observed.QueuedAt, PublishedAt: publishedAt}
	authority, acquired, err := ledger.AcquireRunExecutionIf(ctx, observed.ID, expected, intent)
	if err != nil {
		return nil, err
	}
	if !acquired {
		return nil, errCorrectionOwnershipLost
	}
	if authority.RunID != observed.ID || authority.Epoch == "" {
		return nil, errors.New("output correction: invalid acquired authority")
	}
	return &correctionExecution{runs: runs, ledger: ledger, authority: authority}, nil
}

func (x *correctionExecution) context(ctx context.Context) context.Context {
	if x == nil {
		return ctx
	}
	ctx = context.WithValue(ctx, correctionExecutionKey{}, x)
	return model.WithOutputCorrectionOwnership(ctx, model.OutputCorrectionOwnership{Protocol: model.OutputCorrectionProtocol, Authority: x.authority})
}

func (x *correctionExecution) load(ctx context.Context, key string) (store.OutputCorrectionEpisode, bool, error) {
	r, err := x.runs.LoadRun(ctx, x.authority.RunID)
	if err != nil {
		return store.OutputCorrectionEpisode{}, false, err
	}
	if !x.authority.Matches(r) {
		return store.OutputCorrectionEpisode{}, false, errCorrectionOwnershipLost
	}
	ep, exists := r.OutputCorrections[key]
	return ep, exists, nil
}

func (x *correctionExecution) decision(ctx context.Context, key string, old store.OutputCorrectionEpisode, exists bool, next store.OutputCorrectionEpisode) (store.OutputCorrectionEpisode, error) {
	expected := store.ExpectOutputCorrection(old)
	if !exists {
		expected = store.OutputCorrectionExpected{Absent: true}
	}
	next.Revision = old.Revision + 1
	next.UpdatedAt = time.Now().UTC()
	applied, err := x.ledger.SetRunOutputCorrectionIf(ctx, x.authority.RunID, x.authority, key, expected, next)
	if err != nil {
		return old, err
	}
	if !applied {
		return old, fmt.Errorf("%w: episode decision conflicted", errCorrectionOwnershipLost)
	}
	return next, nil
}
