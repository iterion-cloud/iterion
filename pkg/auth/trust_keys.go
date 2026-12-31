package auth

import (
	"context"
	"fmt"
	"slices"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
	"github.com/iterion-cloud/iterion/pkg/auth/orgsso"
)

// TeamsCollection holds the teams an org provider row names by tenant.
const TeamsCollection = "teams"

// KeyFinder reads a collection: a census's read-only handle or an apply's
// primary collection.
type KeyFinder interface {
	Find(ctx context.Context, filter any, opts ...options.Lister[options.FindOptions]) (*mongo.Cursor, error)
}

// TrustKeys is the key space of the provider trust records the idp-trust
// step guarantees: each OIDC org provider row's key, under its team's org,
// and the compiled deployment slugs, which every process knows even
// without their configuration. A GitHub team gate has no trust record and
// a row without an org cannot be keyed; each is excluded with a note. A
// deleted provider has no row, so its key is not in the space and its
// absent record keeps reading on. The keys are sorted and unique.
func TrustKeys(ctx context.Context, providers, teams KeyFinder) ([]mfa.ProviderKey, []string, error) {
	var rows []struct {
		ID     string      `bson:"_id"`
		Tenant string      `bson:"tenant_id"`
		Kind   orgsso.Kind `bson:"kind"`
	}
	cur, err := providers.Find(ctx, bson.M{}, options.Find().SetSort(bson.D{{Key: "_id", Value: 1}}).SetProjection(bson.M{"tenant_id": 1, "kind": 1}))
	if err != nil {
		return nil, nil, fmt.Errorf("auth: list org providers: %w", err)
	}
	if err = cur.All(ctx, &rows); err != nil {
		return nil, nil, fmt.Errorf("auth: read org providers: %w", err)
	}
	var tenants []string
	for _, r := range rows {
		tenants = append(tenants, r.Tenant)
	}
	slices.Sort(tenants)
	orgs := map[string]string{}
	if tenants = slices.Compact(tenants); len(tenants) > 0 {
		var found []struct {
			ID  string `bson:"_id"`
			Org string `bson:"org_id"`
		}
		cur, err = teams.Find(ctx, bson.M{"_id": bson.M{"$in": tenants}}, options.Find().SetProjection(bson.M{"org_id": 1}))
		if err != nil {
			return nil, nil, fmt.Errorf("auth: list provider teams: %w", err)
		}
		if err = cur.All(ctx, &found); err != nil {
			return nil, nil, fmt.Errorf("auth: read provider teams: %w", err)
		}
		for _, t := range found {
			orgs[t.ID] = t.Org
		}
	}
	var keys []mfa.ProviderKey
	var notes []string
	for _, r := range rows {
		switch {
		case r.Kind == orgsso.KindGitHub:
			notes = append(notes, fmt.Sprintf("org provider %s is a GitHub team gate: it has no trust record", r.ID))
		case r.Kind != orgsso.KindOIDC:
			notes = append(notes, fmt.Sprintf("org provider %s has kind %q: no trust record", r.ID, r.Kind))
		case orgs[r.Tenant] == "":
			notes = append(notes, fmt.Sprintf("org provider %s names team %q, which has no org: no trust record", r.ID, r.Tenant))
		default:
			keys = append(keys, mfa.OrgKey(orgs[r.Tenant], (orgsso.OrgSSOProvider{ID: r.ID}).OIDCSlug()))
		}
	}
	for _, slug := range oidc.DeploymentSlugs() {
		keys = append(keys, mfa.DeploymentKey(slug))
	}
	slices.Sort(keys)
	return slices.Compact(keys), notes, nil
}
