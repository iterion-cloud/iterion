package store

import (
	"context"
	"fmt"
	"time"
)

var _ RunLaunchCompleter = (*FilesystemRunStore)(nil)

// SealRunLaunchCompletion is the filesystem's completion (ADR-181 D3): it
// resolves the completed run (LaunchCompletionOf) and seals its run.json,
// encoded once; the seal reads and writes nothing. The completion's Write rewrites run.json
// with those bytes under the store lock and the run's write lock, past the
// protocol fence of the lock's read (writeLaunchCompletion). The filesystem
// hosts no capacity park: a parked preimage is refused, and its caller
// completes the run queued, then parks it through the granular writers.
func (s *FilesystemRunStore) SealRunLaunchCompletion(ctx context.Context, p *RunLaunchPreimage, prior *Run) (RunLaunchCompletion, error) {
	if p == nil {
		return nil, fmt.Errorf("%w: no preimage", ErrRunLaunchPreimage)
	}
	if p.park != nil {
		return nil, fmt.Errorf("%w: run %s is parked, and the filesystem store hosts no capacity park to arm its retry in the completion", ErrRunLaunchPreimage, p.spec.ID)
	}
	completed, _, err := LaunchCompletionOf(ctx, p, prior, time.Now().UTC())
	if err != nil {
		return nil, err
	}
	data, err := marshalRunValueJSON(ctx, completed)
	if err != nil {
		return nil, fmt.Errorf("store: marshal run: %w", err)
	}
	version := prior.CASVersion
	return SealLaunchCompletion(p, completed, data, func(ctx context.Context, data []byte) error {
		return s.writeLaunchCompletion(ctx, completed.ID, version, data)
	})
}

// writeLaunchCompletion rewrites the run.json of run id with data, provided
// the run the lock reads (lockExistingRunMetadata, which reaches the protocol
// fence under ctx's binding) stands at version: a run written since is
// ErrRunConflict, and nothing is written. The run exists: no run is born
// here.
func (s *FilesystemRunStore) writeLaunchCompletion(ctx context.Context, id string, version int64, data []byte) error {
	current, unlock, err := s.lockExistingRunMetadata(ctx, id)
	if err != nil {
		return err
	}
	defer unlock()
	if current.CASVersion != version {
		return fmt.Errorf("store: complete run %s read at version %d, now at %d: %w", id, version, current.CASVersion, ErrRunConflict)
	}
	// A launch completion replaces the whole document. Even a current
	// projection may omit the store's outstanding reservations.
	if len(current.PendingModelEffects) != 0 {
		return fmt.Errorf("store: complete run %s with pending model effects: %w", id, ErrRunConflict)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return writeFileAtomic(s.runJSONPath(id), data, filePerm)
}
