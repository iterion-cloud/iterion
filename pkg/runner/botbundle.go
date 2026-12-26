package runner

import (
	"context"
	"errors"
	"fmt"

	"github.com/iterion-cloud/iterion/pkg/bundle"
	"github.com/iterion-cloud/iterion/pkg/queue"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// ErrLegacyBotBundle marks a message that names a stored bot without a frozen
// snapshot: a publisher older than snapshots wrote it, and a DLQ replay or a
// message still in the stream brings it back. The runner does not rebuild
// such a bot from the bot store: a slug deleted and created again since the
// launch restarts its versions, so the row holding "the launch's version" can
// be another bot's program (#3871). It is an ErrIRUnloadable — every
// redelivery reaches the same verdict, so the delivery is acked and the run
// left failed_resumable — and an operator's resume re-resolves the bot and
// freezes its current program.
var ErrLegacyBotBundle = fmt.Errorf("%w: the message names a stored bot without a frozen snapshot", ErrIRUnloadable)

// materializeBotBundle verifies and materializes the immutable snapshot a
// message's bundle reference carries, inline or stored out of band, as the
// run's bundle. A reference without a snapshot is refused (ErrLegacyBotBundle):
// every publication freezes one, and only a frozen snapshot proves the
// program the launch resolved. A frozen re-admission (a capacity or
// usage-window park's, runview.FrozenResume) carries the parked delivery's
// snapshot, stored out of band under its content-addressed key.
func (r *Runner) materializeBotBundle(ctx context.Context, ref *queue.BotBundleRef) (*bundle.Bundle, func(), error) {
	if ref.SnapshotDigest != "" || len(ref.Snapshot) > 0 || ref.SnapshotRef != nil {
		body := ref.Snapshot
		if ref.SnapshotRef != nil {
			if len(body) > 0 {
				return nil, nil, fmt.Errorf("snapshot has both inline and stored payload")
			}
			blobs := store.AsIRBlobStore(r.cfg.Store)
			if blobs == nil {
				return nil, nil, fmt.Errorf("snapshot blob store unavailable")
			}
			var err error
			body, err = blobs.GetIRBlob(ctx, ref.SnapshotRef.StorageKey)
			if err != nil {
				return nil, nil, fmt.Errorf("fetch snapshot: %w", err)
			}
		}
		snapshot, err := bundle.DecodeSnapshot(body, ref.SnapshotDigest)
		if err != nil {
			return nil, nil, err
		}
		dir, cleanup, err := snapshot.Materialize()
		if err != nil {
			return nil, nil, err
		}
		// The snapshot's entry is the launched file (Snapshot.EntryPath):
		// main.bot for a canonical bundle, but a promoted sibling entry or
		// the loose catalogue file the snapshot froze alone (#1896) is the
		// main this run compiles — opening for main.bot would refuse the
		// dir.
		b, err := bundle.OpenDirEntry(dir, snapshot.EntryPath())
		if err != nil {
			cleanup()
			// A redelivery would bring back the same verified manifest.
			// Leave I/O failures retryable, including reads of that file.
			var decode *bundle.ManifestDecodeError
			if errors.As(err, &decode) {
				return nil, nil, fmt.Errorf("%w: %w", ErrIRUnloadable, err)
			}
			return nil, nil, err
		}
		return b, cleanup, nil
	}
	return nil, nil, fmt.Errorf("%w (%s/%s v%d): resume the run to re-resolve the bot and freeze its program", ErrLegacyBotBundle, ref.TenantID, ref.Slug, ref.Version)
}
