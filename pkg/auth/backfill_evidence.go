package auth

import (
	"context"
	"maps"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/orgsso"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
)

// ProviderFact and AuditFact are narrow projections. The backfill does not
// need a provider configuration, login IP, address or credential material.
type ProviderFact struct {
	ID          string        `bson:"_id"`
	TeamID      string        `bson:"tenant_id"`
	Kind        orgsso.Kind   `bson:"kind"`
	DefaultRole identity.Role `bson:"default_role"`
}

type AuditFact struct {
	Actor  string `bson:"actor_id"`
	Target string `bson:"target_id"`
	Tenant string `bson:"tenant_id"`
	Action string `bson:"action"`
	Meta   struct {
		Provider string `bson:"provider"`
		Kind     string `bson:"kind"`
	} `bson:"meta"`
}

// ProvenanceEvidence supplies the audit facts that outlive a removed
// provider or grant. Trust history is independent of provider ownership.
type ProvenanceEvidence interface {
	ProviderFacts(context.Context) ([]ProviderFact, error)
	AuditFacts(context.Context, string) ([]AuditFact, error)
	EnsureProviderOff(context.Context, string, time.Time) error
	ProviderEverOn(context.Context, string, time.Time) (bool, error)
}

type mongoEvidence struct{ db *mongo.Database }

const providerHistoryCollection = "mfa_provider_trust"

func (e mongoEvidence) ProviderFacts(ctx context.Context) ([]ProviderFact, error) {
	cur, err := e.db.Collection(orgsso.SSOProvidersCollectionName, primaryOptions()).Find(ctx, bson.M{}, options.Find().SetProjection(
		bson.M{"kind": 1, "tenant_id": 1, "default_role": 1}))
	if err != nil {
		return nil, err
	}
	defer cur.Close(ctx)
	var rows []ProviderFact
	if err = cur.All(ctx, &rows); err != nil {
		return nil, err
	}
	return rows, nil
}

func (e mongoEvidence) AuditFacts(ctx context.Context, id string) ([]AuditFact, error) {
	roles := bson.M{"$in": bson.A{"member.role_changed", "org_member.role_changed", "org_member.added"}}
	q := bson.M{"$or": bson.A{
		bson.M{"action": "auth.login.succeeded", "actor_id": id, "meta.provider": bson.M{"$exists": true}},
		bson.M{"action": roles, "target_id": id},
		bson.M{"action": roles, "actor_id": id},
		bson.M{"action": bson.M{"$in": bson.A{"org_sso.created", "org_sso.updated", "org_sso.deleted"}}, "meta.kind": "github"},
	}}
	cur, err := e.db.Collection("audit_events", primaryOptions()).Find(ctx, q, options.Find().SetProjection(
		bson.M{"action": 1, "actor_id": 1, "target_id": 1, "tenant_id": 1, "meta.provider": 1, "meta.kind": 1}))
	if err != nil {
		return nil, err
	}
	defer cur.Close(ctx)
	var rows []AuditFact
	if err = cur.All(ctx, &rows); err != nil {
		return nil, err
	}
	return rows, nil
}

func (e mongoEvidence) EnsureProviderOff(ctx context.Context, key string, at time.Time) error {
	_, err := e.db.Collection(providerHistoryCollection, primaryOptions()).UpdateOne(ctx, bson.M{"_id": key},
		bson.M{"$setOnInsert": bson.M{"enabled": false, "created_at": at}}, options.UpdateOne().SetUpsert(true))
	return err
}

func (e mongoEvidence) ProviderEverOn(ctx context.Context, key string, since time.Time) (bool, error) {
	var row struct {
		Enabled      bool      `bson:"enabled"`
		LastEnabled  time.Time `bson:"last_enabled"`
		LastDisabled time.Time `bson:"last_disabled"`
	}
	err := e.db.Collection(providerHistoryCollection, primaryOptions()).FindOne(ctx, bson.M{"_id": key}).Decode(&row)
	if err == mongo.ErrNoDocuments {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return row.Enabled || !row.LastEnabled.Before(since) || !row.LastDisabled.Before(since), nil
}

// MemoryEvidence shares the identity transaction for history writes.
// Catalog and Trail are the immutable input snapshot of a memory database.
type MemoryEvidence struct {
	Catalog     []ProviderFact
	Trail       []AuditFact
	Coordinator *credentialtx.Memory
	off         map[string]bool
}

func (e *MemoryEvidence) ProviderFacts(context.Context) ([]ProviderFact, error) {
	return e.Catalog, nil
}
func (e *MemoryEvidence) AuditFacts(_ context.Context, id string) ([]AuditFact, error) {
	var out []AuditFact
	for _, r := range e.Trail {
		if r.Actor == id || r.Target == id || strings.HasPrefix(r.Action, "org_sso.") {
			out = append(out, r)
		}
	}
	return out, nil
}
func (e *MemoryEvidence) view(ctx context.Context) (*MemoryEvidence, func(), error) {
	coord := e.Coordinator
	if coord == nil {
		coord = credentialtx.SharedMemory()
	}
	return credentialtx.ViewContext(ctx, coord, e, func() *MemoryEvidence {
		s := *e
		s.off = maps.Clone(e.off)
		return &s
	}, func(s *MemoryEvidence) { e.off = s.off })
}
func (e *MemoryEvidence) EnsureProviderOff(ctx context.Context, key string, _ time.Time) error {
	v, unlock, err := e.view(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	if v.off == nil {
		v.off = map[string]bool{}
	}
	if _, known := v.off[key]; !known {
		v.off[key] = true
	}
	return nil
}
func (e *MemoryEvidence) ProviderEverOn(ctx context.Context, key string, _ time.Time) (bool, error) {
	v, unlock, err := e.view(ctx)
	if err != nil {
		return false, err
	}
	defer unlock()
	return !v.off[key], nil
}

type evidence struct {
	source    ProvenanceEvidence
	teams     map[string]string
	providers []ProviderFact
	live      mfa.Anchors
	slugs     map[string]string
	github    map[string]bool
	trails    map[string][]AuditFact
}

func readEvidence(ctx context.Context, store identity.Store, source ProvenanceEvidence, user identity.User) (*evidence, error) {
	e := &evidence{source: source, teams: map[string]string{}, slugs: map[string]string{}, github: map[string]bool{}, trails: map[string][]AuditFact{}}
	if source != nil {
		var err error
		e.providers, err = source.ProviderFacts(ctx)
		if err != nil {
			return nil, err
		}
		ids := make([]string, 0, len(e.providers))
		for _, r := range e.providers {
			ids = append(ids, r.TeamID)
		}
		teams, err := store.GetTeamsByIDs(ctx, ids)
		if err != nil {
			return nil, err
		}
		for key, t := range teams {
			e.teams[key] = t.OrgID
		}
		for _, r := range e.providers {
			org := e.teams[r.TeamID]
			if org == "" {
				continue
			}
			if r.Kind == orgsso.KindGitHub {
				e.github[org] = true
				continue
			}
			slug := (orgsso.OrgSSOProvider{ID: r.ID}).OIDCSlug()
			anchor := mfa.ProviderAnchor(org, slug)
			e.slugs[slug] = anchor
			e.live = append(e.live, anchor)
		}
	}
	return e, e.load(ctx, user.ID)
}

func (e *evidence) load(ctx context.Context, id string) error {
	if _, ok := e.trails[id]; ok || e.source == nil {
		return nil
	}
	trail, err := e.source.AuditFacts(ctx, id)
	if err != nil {
		return err
	}
	e.trails[id] = trail
	for _, r := range trail {
		if strings.HasPrefix(r.Action, "org_sso.") && r.Meta.Kind == "github" {
			e.github[r.Tenant] = true
		}
	}
	return nil
}

func (e *evidence) anchor(slug string) string {
	if name := e.slugs[slug]; name != "" {
		return name
	}
	if _, ok := orgsso.ParseOIDCSlug(slug); ok {
		return "unknown:" + slug
	}
	return ""
}

func (e *evidence) signins(id string) mfa.Anchors {
	var anchors mfa.Anchors
	for _, r := range e.trails[id] {
		if r.Action != "auth.login.succeeded" || r.Actor != id {
			continue
		}
		if name := e.anchor(r.Meta.Provider); name != "" {
			anchors = append(anchors, name)
		}
	}
	return mfa.Union(anchors)
}
