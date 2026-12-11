package runner

import (
	"context"
	"time"

	"github.com/iterion-cloud/iterion/pkg/errtrack"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/queue"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// irCopyHoldReferenceEvery is how often a runner holding a delivery
// re-references the IR copy its message names: well inside the copy's
// retention (the run stream's and the DLQ's ages plus a day, nine days by
// default), so no hold outlives it.
const irCopyHoldReferenceEvery = 12 * time.Hour

// referenceParkedIRCopy re-references the IR copy msg names before the
// runner parks msg on the DLQ (ADR-186): the park starts the message's
// second life, and the copy must outlive it for a replay to load its
// program. A failure is logged and counted and the park proceeds — the
// park is the safety net, and an operator's replay re-checks the copy.
func (r *Runner) referenceParkedIRCopy(msg *queue.RunMessage, logger *iterlog.Logger) {
	r.referenceIRCopy(msg, logger, "park")
}

// holdIRCopy keeps the IR copy msg names referenced while this runner holds
// its delivery (ADR-186): a long run or a warm hold (ADR-183) can hold it
// past the copy's retention, and a later park still reads the copy (the
// capacity and usage-window parks freeze the program from it) or parks the
// message for a replay. It re-references the copy every
// irCopyHoldReferenceEvery until ctx ends, with the delivery's hold.
func (r *Runner) holdIRCopy(ctx context.Context, msg *queue.RunMessage, logger *iterlog.Logger) {
	if msg == nil || msg.IRRef == nil || store.AsIRCopyLedger(r.cfg.Store) == nil {
		return
	}
	if _, ok := store.IRCopyIDOfKey(msg.IRRef.StorageKey); !ok {
		return
	}
	every := irCopyHoldReferenceEvery
	if r.irCopyHoldEvery > 0 {
		every = r.irCopyHoldEvery
	}
	errtrack.Go("runner.irCopyHold", func() {
		t := time.NewTicker(every)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				r.referenceIRCopy(msg, logger, "hold")
			}
		}
	})
}

// referenceIRCopy moves the reference time of the IR copy msg names to now,
// for site (park: the message starts its life on the DLQ; hold: this runner
// still holds its delivery). A failure is logged and counted; the caller
// goes on.
func (r *Runner) referenceIRCopy(msg *queue.RunMessage, logger *iterlog.Logger, site string) {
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
		logger.Error("runner: run %s: re-referencing its IR copy (%s) failed: %v — it goes on; a replay re-checks the copy", msg.RunID, site, err)
	case got == store.IRCopyClaimed:
		outcome = "claimed"
		logger.Warn("runner: run %s: the reaper claimed its IR copy (%s) — a park of this message cannot be replayed; resume the run instead", msg.RunID, site)
	case got == store.IRCopyUnknown:
		outcome = "unknown"
		logger.Warn("runner: run %s: its IR copy has no ledger record (%s; written before the ledger, or reclaimed) — a replay adopts it if its object still exists", msg.RunID, site)
	}
	if r.cfg.Metrics != nil && r.cfg.Metrics.IRCopyReferenceTotal != nil {
		r.cfg.Metrics.IRCopyReferenceTotal.WithLabelValues(site, outcome).Inc()
	}
}
