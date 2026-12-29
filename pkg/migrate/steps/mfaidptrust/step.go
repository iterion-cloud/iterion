// Package mfaidptrust is the migration step mfa-idp-trust-armed of ADR-191
// §6 and §9: it writes every provider's trust record off, so turning a
// provider's flag on, and the platform's allowance of the email OTP, can be
// armed.
//
// The step is registered by the slice's last commit only: a binary that
// compiles its capability vouches for every protection it arms (ADR-191
// L2106-2108, TestIdPTrustStepShipsWithItsProtections). Until then it
// ships here unregistered.
package mfaidptrust

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/readpref"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/orgsso"
	"github.com/iterion-cloud/iterion/pkg/migrate"
)

const (
	StepID     = mfa.IdPTrustStep
	Capability = "mfa-idp-trust-v1"
)

// Step writes the missing trust records off. Its cohort is not stable and
// has no cutoff: it grows only by a provider row an older binary creates,
// which the fleet check refuses during census and claim, and refusing then
// re-censusing is the fail-closed answer to the rest.
type Step struct{}

func (Step) ID() string { return StepID }
func (Step) Summary() string {
	return "write every identity provider's trust record off, so turning a provider's flag on can be armed"
}
func (Step) Requirements() migrate.Requirements {
	return migrate.Requirements{
		ExplicitOnly: true, FleetGuard: true,
		Capabilities: []string{Capability}, RequiresApplied: []string{mfa.StepUpStep},
	}
}

func (Step) AppliesTo(backend migrate.Backend) (bool, string) {
	if backend != migrate.BackendMongo {
		return false, "only the cloud store holds identity providers"
	}
	return true, ""
}

func (Step) Census(ctx context.Context, src migrate.Source) (migrate.Census, error) {
	if src.Mongo == nil {
		return migrate.Census{}, errors.New("mfaidptrust: no identity store")
	}
	keys, notes, err := missingKeys(ctx, src.Mongo.Collection(orgsso.SSOProvidersCollectionName), src.Mongo.Collection(auth.TeamsCollection), src.Mongo.Collection(mfa.ProviderTrustCollection))
	if err != nil {
		return migrate.Census{}, err
	}
	fp := migrate.NewFingerprint(StepID)
	for _, k := range keys {
		fp.Add(string(k))
	}
	return migrate.Census{Fingerprint: fp.Sum(), Count: int64(len(keys)), Notes: notes}, nil
}

// Apply recounts on the primary and refuses a count other than the one
// claimed before any write, then inserts each missing record off. It never
// compares the claim's fingerprint, so a resume tolerates churn.
func (Step) Apply(ctx context.Context, dst migrate.Target, expected int64) (int64, error) {
	if dst.Mongo == nil || dst.Claim.Apply == nil || dst.Claim.Apply.ClaimAcknowledgedAt.IsZero() || dst.Claim.FirstApplyAt().IsZero() {
		return 0, errors.New("mfaidptrust: apply needs the identity store and an acknowledged claim")
	}
	primary := options.Collection().SetReadPreference(readpref.Primary())
	keys, _, err := missingKeys(ctx, dst.Mongo.Collection(orgsso.SSOProvidersCollectionName, primary), dst.Mongo.Collection(auth.TeamsCollection, primary), dst.Mongo.Collection(mfa.ProviderTrustCollection, primary))
	if err != nil {
		return 0, err
	}
	if live := int64(len(keys)); live != expected {
		return 0, &migrate.CountMismatchError{StepID: StepID, Expected: expected, Live: live}
	}
	store := mfa.NewMongoTrustStore(dst.Mongo, mfa.NewMongoStore(dst.Mongo))
	at := dst.Claim.FirstApplyAt()
	var n int64
	for _, k := range keys {
		if _, err := store.EnsureOff(ctx, k, at); err != nil {
			return n, fmt.Errorf("mfaidptrust: write the trust record of %s: %w", k, err)
		}
		n++
	}
	return n, nil
}

func (Step) Verify(ctx context.Context, src migrate.Source) (int64, error) {
	if src.Mongo == nil {
		return 0, errors.New("mfaidptrust: no identity store")
	}
	keys, _, err := missingKeys(ctx, src.Mongo.Collection(orgsso.SSOProvidersCollectionName), src.Mongo.Collection(auth.TeamsCollection), src.Mongo.Collection(mfa.ProviderTrustCollection))
	return int64(len(keys)), err
}

// missingKeys is the key space minus the keys whose trust record exists,
// sorted. It reads no clock and no record's creation time.
//
// I-R3F7: Census.Count equals Verify at the same snapshot. The runner reads
// the census as the outstanding work, both when it replays a non-stable
// step (Verify only for a stable cohort) and when it re-censuses.
func missingKeys(ctx context.Context, providers, teams, records auth.KeyFinder) ([]mfa.ProviderKey, []string, error) {
	keys, notes, err := auth.TrustKeys(ctx, providers, teams)
	if err != nil || len(keys) == 0 {
		return nil, notes, err
	}
	cur, err := records.Find(ctx, bson.M{"_id": bson.M{"$in": keys}}, options.Find().SetProjection(bson.M{"_id": 1}))
	if err != nil {
		return nil, nil, fmt.Errorf("mfaidptrust: list trust records: %w", err)
	}
	var found []struct {
		Key mfa.ProviderKey `bson:"_id"`
	}
	if err = cur.All(ctx, &found); err != nil {
		return nil, nil, fmt.Errorf("mfaidptrust: read trust records: %w", err)
	}
	present := map[mfa.ProviderKey]bool{}
	for _, r := range found {
		present[r.Key] = true
	}
	return slices.DeleteFunc(keys, func(k mfa.ProviderKey) bool { return present[k] }), notes, nil
}
