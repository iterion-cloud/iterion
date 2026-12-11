package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/iterion-cloud/iterion/pkg/lease"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// The IR copy reaper (ADR-186) reclaims the offloaded IR copies no message
// can name any more: one elected replica claims the ledger's due records,
// deletes each object, then forgets the record.

const (
	// irCopyReapInterval is the pace of the passes. A copy past its
	// retention is reclaimed within the hour.
	irCopyReapInterval = time.Hour
	// irCopyReapBatch bounds one claim call; a pass claims batches until
	// none is due.
	irCopyReapBatch = 200
	// irCopyStaleClaim is how long a claim protects its record from another
	// reaper: a holder that died mid-pass leaves claims a later pass takes
	// over once this old.
	irCopyStaleClaim = 15 * time.Minute
	// irCopyRetentionMargin is added to the queue window by default.
	irCopyRetentionMargin = 24 * time.Hour
	// irCopyLeasePace is the lease's renewal and campaign pace.
	irCopyLeasePace = time.Minute
)

// irCopyReapSettings is the reaper's operator configuration, resolved once
// in New (irCopyReapSettingsFromEnv).
type irCopyReapSettings struct {
	// off is ITERION_IR_COPY_REAPER=off: the reaper does not start; the
	// ledger keeps recording.
	off bool
	// retention is how long after its last reference a copy is reclaimed.
	retention time.Duration
}

// irCopyReapSettingsFromEnv resolves the reaper's settings: the retention
// defaults to the queue window (Config.IRCopyQueueWindow) plus a day, and
// ITERION_IR_COPY_RETENTION overrides it — a value shorter than the queue
// window is kept, with a warning, as the operator's explicit choice.
func irCopyReapSettingsFromEnv(window time.Duration, getenv func(string) string, warnf func(format string, args ...any)) irCopyReapSettings {
	out := irCopyReapSettings{retention: window + irCopyRetentionMargin}
	switch raw := strings.TrimSpace(getenv("ITERION_IR_COPY_REAPER")); strings.ToLower(raw) {
	case "", "on":
	case "off":
		out.off = true
	default:
		warnf("IR copy reaper: ITERION_IR_COPY_REAPER=%q is neither on nor off — the reaper stays on", raw)
	}
	if raw := strings.TrimSpace(getenv("ITERION_IR_COPY_RETENTION")); raw != "" {
		d, err := time.ParseDuration(raw)
		switch {
		case err != nil || d <= 0:
			warnf("IR copy reaper: ITERION_IR_COPY_RETENTION=%q is not a positive duration — keeping the default %s", raw, out.retention)
		default:
			if d < window {
				warnf("IR copy reaper: ITERION_IR_COPY_RETENTION=%s is shorter than the queue window %s (run stream + DLQ retention) — a message still deliverable may find its IR copy reclaimed and fail IR_UNLOADABLE", d, window)
			}
			out.retention = d
		}
	}
	return out
}

// irCopyReaperStart is the reaper's start condition: a queue window to
// derive the retention from (a server that publishes to a queue), a store
// that records IR copies and can delete them, and no operator off switch.
// Its start site and the lease registry (leasedNets) both ask HERE.
func (s *Server) irCopyReaperStart() (store.IRCopyLedger, store.IRCopyObjects, bool) {
	if s.cfg.IRCopyQueueWindow <= 0 || s.irCopyReap.off {
		return nil, nil, false
	}
	ledger, objects := store.AsIRCopyLedger(s.cfg.Store), store.AsIRCopyObjects(s.cfg.Store)
	return ledger, objects, ledger != nil && objects != nil
}

// irCopyReaperStarts is irCopyReaperStart's verdict alone, the shape the
// lease registry reads.
func (s *Server) irCopyReaperStarts() bool {
	_, _, ok := s.irCopyReaperStart()
	return ok
}

// runElectedIRCopyReaper runs the reaper on the ONE replica holding its
// lease, and campaigns for it on every other. A pass is idempotent — a claim
// is one conditional write, a delete of a missing object succeeds — and the
// election keeps its listing and deletes one replica's.
func (s *Server) runElectedIRCopyReaper(ctx context.Context, ledger store.IRCopyLedger, objects store.IRCopyObjects) {
	health := s.newLeaseHealth()
	retention := s.irCopyReap.retention
	err := lease.Run(ctx, s.leases, lease.Spec{
		Name:   leaseIRCopyReaper,
		Owner:  s.replicaID,
		TTL:    3 * irCopyLeasePace,
		Retry:  irCopyLeasePace,
		Info:   s.infof,
		Warn:   s.warnf,
		Health: health,
	}, func(ctx context.Context) {
		ticker := time.NewTicker(irCopyReapInterval)
		defer ticker.Stop()
		for {
			health.Observe(s.reapIRCopies(ctx, ledger, objects, time.Now().UTC(), retention))
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	})
	if err != nil && ctx.Err() == nil {
		s.warnf("IR copy reaper: the lease campaign ended: %v — offloaded IR copies accumulate until their run is deleted", err)
	}
}

// reapIRCopies is one pass: claim the due records batch by batch, delete
// each object, forget each record. A copy that fails keeps its claim, and a
// later pass takes it over once the claim is stale.
func (s *Server) reapIRCopies(ctx context.Context, ledger store.IRCopyLedger, objects store.IRCopyObjects, now time.Time, retention time.Duration) lease.PassVerdict {
	var pass lease.Pass
	dueBefore, staleBefore := now.Add(-retention), now.Add(-irCopyStaleClaim)
	for ctx.Err() == nil {
		claimed, err := ledger.ClaimDueIRCopies(ctx, dueBefore, staleBefore, now, irCopyReapBatch)
		if err != nil {
			s.countIRCopyReap("error")
			s.warnf("IR copy reaper: claim due copies: %v", err)
			pass.Failed(err)
			break
		}
		for _, c := range claimed {
			if err := s.reapIRCopy(ctx, ledger, objects, c); err != nil {
				s.warnf("IR copy reaper: %v", err)
				pass.Failed(err)
				continue
			}
			pass.Succeeded()
		}
		if len(claimed) < irCopyReapBatch {
			break
		}
	}
	return pass.Verdict()
}

// reapIRCopy reclaims one claimed copy: the object first, then the record.
func (s *Server) reapIRCopy(ctx context.Context, ledger store.IRCopyLedger, objects store.IRCopyObjects, c store.IRCopy) error {
	if err := store.CheckIRCopyKey(c); err != nil {
		s.countIRCopyReap("refused")
		return fmt.Errorf("IR copy %s left in place: %w", c.ID, err)
	}
	if err := objects.DeleteIRCopyObject(ctx, c); err != nil {
		s.countIRCopyReap("error")
		return fmt.Errorf("delete IR copy %s: %w", c.ID, err)
	}
	if err := ledger.ForgetIRCopy(ctx, c.ID, c.ReapingAt); err != nil {
		s.countIRCopyReap("error")
		return fmt.Errorf("forget IR copy %s (its object is deleted): %w", c.ID, err)
	}
	s.countIRCopyReap("reaped")
	return nil
}

func (s *Server) countIRCopyReap(outcome string) {
	if s.cfg.Metrics != nil && s.cfg.Metrics.IRCopyReapTotal != nil {
		s.cfg.Metrics.IRCopyReapTotal.WithLabelValues(outcome).Inc()
	}
}

// errIRCopyReclaimed is the DLQ replay's refusal for a message whose IR copy
// the reaper claimed or reclaimed: no runner could load its program.
var errIRCopyReclaimed = errors.New("its IR copy was reclaimed")

// referenceReplayedIRCopy re-references the IR copy a replayed message
// names (ADR-186), so the copy outlives the message's new life. A copy the
// ledger does not know is adopted when its object exists — a copy written
// before the ledger — and refused when it does not. A store without a
// ledger, or a key that names no IR copy, has nothing to keep.
func (s *Server) referenceReplayedIRCopy(ctx context.Context, storageKey string, now time.Time) error {
	ledger := store.AsIRCopyLedger(s.cfg.Store)
	if ledger == nil {
		return nil
	}
	id, ok := store.IRCopyIDOfKey(storageKey)
	if !ok {
		return nil
	}
	outcome, err := s.referenceIRCopy(ctx, ledger, id, storageKey, now)
	s.countIRCopyReference(outcome)
	return err
}

func (s *Server) referenceIRCopy(ctx context.Context, ledger store.IRCopyLedger, id, storageKey string, now time.Time) (string, error) {
	got, err := ledger.ReferenceIRCopy(ctx, id, now)
	switch {
	case err != nil:
		return "error", fmt.Errorf("re-reference its IR copy: %w", err)
	case got == store.IRCopyReferenced:
		return "referenced", nil
	case got == store.IRCopyClaimed:
		return "claimed", errIRCopyReclaimed
	}
	blobs := store.AsIRBlobStore(s.cfg.Store)
	if blobs == nil {
		return "unknown", errIRCopyReclaimed
	}
	if _, err := blobs.GetIRBlob(store.WithoutTenantFilter(ctx), storageKey); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "unknown", errIRCopyReclaimed
		}
		s.warnf("dlq replay: IR copy %s unreadable: %v", storageKey, err)
		return "error", errors.New("its IR copy is unrecorded and could not be read")
	}
	runID, _ := store.IRContentRunID(id)
	adopted, err := ledger.AdoptIRCopy(ctx, store.IRCopy{ID: id, RunID: runID, StorageKey: storageKey, ReferencedAt: now})
	if err != nil {
		return "error", fmt.Errorf("adopt its IR copy: %w", err)
	}
	if !adopted {
		// Recorded meanwhile: reference the record that won.
		return s.referenceIRCopy(ctx, ledger, id, storageKey, now)
	}
	return "adopted", nil
}

func (s *Server) countIRCopyReference(outcome string) {
	if s.cfg.Metrics != nil && s.cfg.Metrics.IRCopyReferenceTotal != nil {
		s.cfg.Metrics.IRCopyReferenceTotal.WithLabelValues("replay", outcome).Inc()
	}
}

// handleIRCopiesAdopt records, once, the IR copies written before the
// ledger existed (ADR-186), so the reaper reclaims them like the others.
// Idempotent: a second call adopts nothing new.
func (s *Server) handleIRCopiesAdopt(w http.ResponseWriter, r *http.Request) {
	adopter := store.AsIRCopyAdopter(s.cfg.Store)
	if adopter == nil {
		httpError(w, http.StatusNotImplemented, "ir copies adopt: this store keeps no IR copy ledger")
		return
	}
	got, err := adopter.AdoptIRCopies(r.Context())
	if err != nil {
		httpError(w, http.StatusBadGateway, "ir copies adopt: %v (adopted %d of %d seen before the failure; a second call resumes)", err, got.Adopted, got.Seen)
		return
	}
	s.auditPlatform(r, "", "ir_copies.adopted", "ir_copies", "", map[string]any{"seen": got.Seen, "adopted": got.Adopted})
	writeJSON(w, got)
}
