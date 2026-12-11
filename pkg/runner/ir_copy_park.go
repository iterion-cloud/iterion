package runner

import (
	"context"
	"time"

	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/queue"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// referenceParkedIRCopy re-references the IR copy msg names before the
// runner parks msg on the DLQ (ADR-186): the park starts the message's
// second life, and the copy must outlive it for a replay to load its
// program. A failure is logged and counted and the park proceeds — the
// park is the safety net, and an operator's replay re-checks the copy.
func (r *Runner) referenceParkedIRCopy(msg *queue.RunMessage, logger *iterlog.Logger) {
	if msg == nil || msg.IRRef == nil {
		return
	}
	ledger := store.AsIRCopyLedger(r.cfg.Store)
	if ledger == nil {
		return
	}
	id, ok := store.IRCopyIDOfKey(msg.IRRef.StorageKey)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), archiveWriteTimeout)
	defer cancel()
	got, err := ledger.ReferenceIRCopy(ctx, id, time.Now().UTC().Truncate(time.Millisecond))
	outcome := "referenced"
	switch {
	case err != nil:
		outcome = "error"
		logger.Error("runner: run %s: re-referencing its IR copy before the DLQ park failed: %v — the park proceeds; a replay re-checks the copy", msg.RunID, err)
	case got == store.IRCopyClaimed:
		outcome = "claimed"
		logger.Warn("runner: run %s: the reaper claimed its IR copy — the parked message cannot be replayed; resume the run instead", msg.RunID)
	case got == store.IRCopyUnknown:
		outcome = "unknown"
		logger.Warn("runner: run %s: its IR copy has no ledger record (written before the ledger, or reclaimed) — a replay adopts it if its object still exists", msg.RunID)
	}
	if r.cfg.Metrics != nil && r.cfg.Metrics.IRCopyReferenceTotal != nil {
		r.cfg.Metrics.IRCopyReferenceTotal.WithLabelValues("park", outcome).Inc()
	}
}
