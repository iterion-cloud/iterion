package cloudsched

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/iterion-cloud/iterion/pkg/internal/storekit"
)

// MemoryStore is an in-memory Store for tests + single-process use. ClaimTick
// enforces the same CAS-on-next_fire_at semantics as the Mongo store.
type MemoryStore struct {
	scopeMu  sync.Mutex
	scopes   map[string]string
	intentMu sync.Mutex
	intents  map[string]LaunchIntent
	kit      *storekit.Memory[ScheduledBot]
}

// NewMemoryStore returns an empty in-memory store.
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{intents: map[string]LaunchIntent{}, kit: storekit.NewMemory[ScheduledBot](ErrNotFound)}
}

var _ Store = (*MemoryStore)(nil)

func (s *MemoryStore) Create(ctx context.Context, sb ScheduledBot) error {
	kit, release := s.kit.TransactionView(ctx)
	defer release()
	return kit.Insert(sb.ID, sb, fmt.Errorf("cloudsched: schedule %q already exists", sb.ID))
}

func (s *MemoryStore) Get(ctx context.Context, id string) (ScheduledBot, error) {
	kit, release := s.kit.TransactionView(ctx)
	defer release()
	return kit.Get(id)
}

func (s *MemoryStore) ListByIntegration(ctx context.Context, tenantID, integrationID string) ([]ScheduledBot, error) {
	kit, release := s.kit.TransactionView(ctx)
	defer release()
	return kit.List(func(sb ScheduledBot) bool {
		return sb.TenantID == tenantID && sb.RepoIntegrationID == integrationID
	}), nil
}

func (s *MemoryStore) ListByTenant(ctx context.Context, tenantID string) ([]ScheduledBot, error) {
	kit, release := s.kit.TransactionView(ctx)
	defer release()
	out := kit.List(func(sb ScheduledBot) bool { return sb.TenantID == tenantID })
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out, nil
}

func (s *MemoryStore) ListDue(ctx context.Context, now time.Time, limit int) ([]ScheduledBot, error) {
	kit, release := s.kit.TransactionView(ctx)
	defer release()
	out := kit.List(func(sb ScheduledBot) bool {
		return !sb.Disabled && !sb.NextFireAt.After(now)
	})
	sort.Slice(out, func(i, j int) bool { return out[i].NextFireAt.Before(out[j].NextFireAt) })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (s *MemoryStore) ListEnabled(ctx context.Context) ([]ScheduledBot, error) {
	kit, release := s.kit.TransactionView(ctx)
	defer release()
	out := kit.List(func(sb ScheduledBot) bool { return !sb.Disabled })
	sort.Slice(out, func(i, j int) bool {
		if !out[i].NextFireAt.Equal(out[j].NextFireAt) {
			return out[i].NextFireAt.Before(out[j].NextFireAt)
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

func (s *MemoryStore) ClaimTick(ctx context.Context, id string, expectedNext, newNext, firedAt time.Time) (bool, error) {
	kit, release := s.kit.TransactionView(ctx)
	defer release()
	// A missing row and a lost CAS both mean "didn't win", never an error.
	won, _ := kit.Mutate(id, func(sb *ScheduledBot) bool {
		if !sb.NextFireAt.Equal(expectedNext) {
			return false // lost the CAS (another caller already advanced it)
		}
		sb.NextFireAt = newNext
		f := firedAt
		sb.LastFireAt = &f
		sb.UpdatedAt = firedAt
		return true
	})
	return won, nil
}

func (s *MemoryStore) MarkLaunchError(ctx context.Context, id, lastError string, at time.Time) error {
	kit, release := s.kit.TransactionView(ctx)
	defer release()
	_, err := kit.Mutate(id, func(sb *ScheduledBot) bool {
		sb.LastError = lastError
		sb.LastErrorAt = nil
		if lastError != "" {
			t := at.UTC()
			sb.LastErrorAt = &t
		}
		return true
	})
	return err
}

func (s *MemoryStore) MarkRunOutcome(ctx context.Context, id, runID, status, errMsg, errCode string, at time.Time) error {
	kit, release := s.kit.TransactionView(ctx)
	defer release()
	_, err := kit.Mutate(id, func(sb *ScheduledBot) bool {
		// Monotonicity guard (twin of the mongo filter): an out-of-order
		// delivery — overlapping runs of one schedule, or a redelivery
		// racing a newer stamp — cannot move the health field backwards.
		if sb.LastRunAt != nil && sb.LastRunAt.After(at.UTC()) {
			return false
		}
		sb.LastRunID = runID
		sb.LastRunStatus = status
		sb.LastRunError = errMsg
		sb.LastRunErrorCode = errCode
		t := at.UTC()
		sb.LastRunAt = &t
		return true
	})
	return err
}

func (s *MemoryStore) Update(ctx context.Context, id string, patch SchedulePatch) (ScheduledBot, error) {
	kit, release := s.kit.TransactionView(ctx)
	defer release()
	var out ScheduledBot
	if _, err := kit.Mutate(id, func(sb *ScheduledBot) bool {
		applySchedulePatch(sb, patch)
		out = *sb
		return true
	}); err != nil {
		return ScheduledBot{}, err
	}
	return out, nil
}

func (s *MemoryStore) Delete(ctx context.Context, id string) error {
	kit, release := s.kit.TransactionView(ctx)
	defer release()
	return kit.Delete(id)
}

func (s *MemoryStore) DeleteByIntegration(ctx context.Context, tenantID, integrationID string) error {
	kit, release := s.kit.TransactionView(ctx)
	defer release()
	kit.DeleteWhere(func(sb ScheduledBot) bool {
		return sb.TenantID == tenantID && sb.RepoIntegrationID == integrationID
	})
	return nil
}
