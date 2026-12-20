package secrets

import (
	"context"
	"fmt"
	"sort"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// RunCloneScopeTeam is the scope_team of every per-run forge token record. No
// team carries this id, so the records stay out of every team's secret list
// and out of name resolution (both filter on the team): they are reachable
// by id only — the run's sealed CloneCredential.Ref — and by the server's
// own sweep (RunCloneTokenLister).
const RunCloneScopeTeam = "iterion:run-clone"

// RunCloneTokenSecretName is the name every per-run forge token record
// carries.
const RunCloneTokenSecretName = "run_clone_token"

// RunCloneToken is what the server knows of a per-run forge token beside the
// sealed value: which run it serves, where it was minted, what it may do and
// when it dies. It is everything a re-mint needs and everything a revocation
// needs, so the sweep never re-derives either from a source that may have
// moved since the launch.
type RunCloneToken struct {
	// RunID is the run the token serves.
	RunID string `bson:"run_id"`
	// ConnectionID is the forge connection the token was minted through.
	ConnectionID string `bson:"connection_id"`
	// ForgeBaseURL is the connection's web base the token was minted on:
	// where it is revoked, even once the connection is gone.
	ForgeBaseURL string `bson:"forge_base_url"`
	// Repository is the one repository (short name, as the forge's mint takes
	// it) the token may reach.
	Repository string `bson:"repository"`
	// Permissions is the exact permission set the token was minted with.
	Permissions map[string]string `bson:"permissions"`
	// MintedAt is when this record's first token was minted: the age a
	// record of a run that never appeared, or that left its live statuses
	// before this record existed, is judged by.
	MintedAt time.Time `bson:"minted_at"`
	// ExpiresAt is when the current token stops being valid.
	ExpiresAt time.Time `bson:"expires_at"`
	// RefreshedAt is when the current token was minted.
	RefreshedAt time.Time `bson:"refreshed_at"`
	// PreviousSealed is the token the last refresh replaced, as the record
	// sealed it (OpenGenericSecret under the record's id): still valid until
	// its own expiry — a runner re-reads the record every few minutes, so the
	// refresh does not revoke it — and revoked with the current one when the
	// run ends.
	PreviousSealed []byte `bson:"previous_sealed,omitempty"`
	// PreviousExpiresAt is when PreviousSealed's token dies on its own.
	PreviousExpiresAt time.Time `bson:"previous_expires_at,omitempty"`
}

// RunCloneTokenLister lists per-run forge token records across every tenant:
// the server's sweep re-mints the live ones and revokes the rest. runID ""
// lists them all; otherwise only that run's. Records come sorted by id, a
// stable order the sweep's verdict does not depend on.
type RunCloneTokenLister interface {
	ListRunCloneTokens(ctx context.Context, runID string) ([]GenericSecret, error)
}

var (
	_ RunCloneTokenLister = (*MemoryGenericSecretStore)(nil)
	_ RunCloneTokenLister = (*MongoGenericSecretStore)(nil)
)

// ListRunCloneTokens lists the per-run forge token records, tenant-blind like
// the Mongo twin.
func (m *MemoryGenericSecretStore) ListRunCloneTokens(ctx context.Context, runID string) ([]GenericSecret, error) {
	m, unlock := m.view(ctx)
	defer unlock()
	var out []GenericSecret
	for _, s := range m.secrets {
		if s.ScopeTeamID != RunCloneScopeTeam || s.RunClone == nil {
			continue
		}
		if runID != "" && s.RunClone.RunID != runID {
			continue
		}
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// ListRunCloneTokens reads the per-run forge token records through the
// scope_team index. Deliberately no tenant filter: the sweep that calls it
// serves every tenant, and each record carries its own tenant for the
// tenant-scoped writes that follow.
func (s *MongoGenericSecretStore) ListRunCloneTokens(ctx context.Context, runID string) ([]GenericSecret, error) {
	filter := bson.M{"scope_team": RunCloneScopeTeam, "run_clone": bson.M{"$exists": true}}
	if runID != "" {
		filter["run_clone.run_id"] = runID
	}
	cur, err := s.coll.Find(ctx, filter, options.Find().SetSort(bson.M{"_id": 1}))
	if err != nil {
		return nil, fmt.Errorf("secrets: list run clone tokens: %w", err)
	}
	defer cur.Close(ctx)
	var out []GenericSecret
	if err := cur.All(ctx, &out); err != nil {
		return nil, fmt.Errorf("secrets: decode run clone tokens: %w", err)
	}
	return out, nil
}
