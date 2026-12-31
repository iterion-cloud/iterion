package auth

import (
	"context"
	"reflect"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/readpref"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/migrate"
)

// ProofRecord projects only what is needed to annotate a PAT or session.
// No bearer or bearer digest crosses this boundary.
type ProofRecord struct {
	ID         string                    `bson:"_id"`
	UserID     string                    `bson:"user_id"`
	Lineage    string                    `bson:"lineage,omitempty"`
	CreatedAt  time.Time                 `bson:"created_at"`
	IssuedAt   time.Time                 `bson:"issued_at"`
	Assurance  *mfa.Assurance            `bson:"assurance,omitempty"`
	ProofStamp *identity.ProvenanceStamp `bson:"proof_stamp,omitempty"`
}

type ProofStore interface {
	ProofRecords(context.Context, string) ([]ProofRecord, error)
	// ProofHeads is ProofRecords with each assurance cut to its version. A
	// session row holds every proof of its lineage, so what a request reads
	// of the account's rows must not grow with them.
	ProofHeads(context.Context, string) ([]ProofRecord, error)
	AnnotateProof(context.Context, ProofRecord, mfa.Assurance, *identity.ProvenanceStamp) error
}

func (r ProofRecord) binding(kind string) []string {
	id := r.ID
	if kind == "session" && r.Lineage != "" {
		id = r.Lineage
	}
	return []string{kind, r.UserID, id}
}

func (r ProofRecord) valid(kind string) bool {
	return r.Assurance != nil && r.Assurance.Version == mfa.AssuranceVersion && r.ProofStamp.Matches(r.binding(kind)...)
}

// Head is the record as ProofHeads answers it.
func (r ProofRecord) Head() ProofRecord {
	if r.Assurance != nil {
		r.Assurance = &mfa.Assurance{Version: r.Assurance.Version}
	}
	return r
}

type proofChange struct {
	store     ProofStore
	row       ProofRecord
	assurance mfa.Assurance
	stamp     *identity.ProvenanceStamp
}

// A legacy successor inherits the lineage even if an old binary wrote
// it after the claim. A new unannotated lineage or PAT in the skew
// window is restricted or refused, never assigned a stand-in.
func planProofs(store ProofStore, kind string, rows []ProofRecord, standIn mfa.Anchors, claim, now time.Time) []proofChange {
	return writerEpoch(nil).planProofs(store, kind, rows, standIn, claim, now)
}

// annotated reports whether a row's proof stands as it is. It reads the head
// alone, so it answers the same of a record and of its head.
func (e writerEpoch) annotated(kind string, r ProofRecord) bool {
	return r.valid(kind) && e.trusted(r.ProofStamp)
}

func (e writerEpoch) planProofs(store ProofStore, kind string, rows []ProofRecord, standIn mfa.Anchors, claim, now time.Time) []proofChange {
	byLineage := map[string]mfa.Assurance{}
	if kind == "session" {
		for _, r := range rows {
			if !e.annotated(kind, r) {
				continue
			}
			root := r.binding(kind)[2]
			if old, ok := byLineage[root]; ok && !reflect.DeepEqual(old, *r.Assurance) {
				byLineage[root] = mfa.MissingAssurance()
			} else {
				byLineage[root] = r.Assurance.Clone()
			}
		}
	}
	var out []proofChange
	for _, r := range rows {
		if e.annotated(kind, r) {
			continue
		}
		key := r.binding(kind)
		a, ok := byLineage[key[2]]
		if !ok {
			at := r.CreatedAt
			if kind == "session" {
				at = r.IssuedAt
			}
			a = mfa.LegacyAssurance(standIn)
			if !claim.IsZero() && (at.IsZero() || !at.Before(claim.Add(-migrate.ClockSkew))) {
				a = mfa.MissingAssurance()
			}
		}
		if r.ProofStamp != nil && !e.trusted(r.ProofStamp) {
			a = mfa.MissingAssurance()
		}
		out = append(out, proofChange{store, r, a, identity.StampProvenance(now, key...)})
	}
	return out
}

func sessionProof(s Session) ProofRecord {
	s = s.snapshot()
	return ProofRecord{ID: s.ID, UserID: s.UserID, Lineage: s.LineageID, IssuedAt: s.IssuedAt, Assurance: s.Assurance, ProofStamp: s.ProofStamp}
}

func (m *MemorySessionStore) ProofRecords(ctx context.Context, id string) ([]ProofRecord, error) {
	return m.proofs(ctx, id, sessionProof)
}

func (m *MemorySessionStore) ProofHeads(ctx context.Context, id string) ([]ProofRecord, error) {
	return m.proofs(ctx, id, func(s Session) ProofRecord {
		return ProofRecord{ID: s.ID, UserID: s.UserID, Lineage: s.LineageID, IssuedAt: s.IssuedAt, Assurance: s.Assurance, ProofStamp: s.ProofStamp.Clone()}.Head()
	})
}

func (m *MemorySessionStore) proofs(ctx context.Context, id string, project func(Session) ProofRecord) ([]ProofRecord, error) {
	v, unlock, err := m.view(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	var out []ProofRecord
	for key := range v.byUserID[id] {
		out = append(out, project(v.byID[key]))
	}
	return out, nil
}

func (m *MemorySessionStore) AnnotateProof(ctx context.Context, before ProofRecord, a mfa.Assurance, s *identity.ProvenanceStamp) error {
	v, unlock, err := m.view(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	row, ok := v.byID[before.ID]
	if !ok || !reflect.DeepEqual(sessionProof(row), before) {
		return identity.ErrProvenanceChanged
	}
	row.Assurance = &a
	row.ProofStamp = s
	v.byID[row.ID] = row.snapshot()
	return nil
}

func (m *MongoSessionStore) ProofRecords(ctx context.Context, id string) ([]ProofRecord, error) {
	return mongoProofs{m.coll, true}.ProofRecords(ctx, id)
}

func (m *MongoSessionStore) ProofHeads(ctx context.Context, id string) ([]ProofRecord, error) {
	return mongoProofs{m.coll, true}.ProofHeads(ctx, id)
}

func (m *MongoSessionStore) AnnotateProof(ctx context.Context, before ProofRecord, a mfa.Assurance, s *identity.ProvenanceStamp) error {
	return mongoProofs{m.coll, true}.AnnotateProof(ctx, before, a, s)
}

func primaryOptions() *options.CollectionOptionsBuilder {
	return options.Collection().SetReadPreference(readpref.Primary())
}

type mongoProofs struct {
	collection *mongo.Collection
	session    bool
}

func (m mongoProofs) ProofRecords(ctx context.Context, id string) ([]ProofRecord, error) {
	return m.find(ctx, id, "assurance")
}

func (m mongoProofs) ProofHeads(ctx context.Context, id string) ([]ProofRecord, error) {
	return m.find(ctx, id, "assurance.version")
}

func (m mongoProofs) find(ctx context.Context, id, assurance string) ([]ProofRecord, error) {
	projection := bson.M{"user_id": 1, "lineage": 1, "issued_at": 1, "created_at": 1, assurance: 1, "proof_stamp": 1}
	cur, err := m.collection.Find(ctx, bson.M{"user_id": id}, options.Find().SetProjection(projection))
	if err != nil {
		return nil, err
	}
	defer cur.Close(ctx)
	var out []ProofRecord
	if err = cur.All(ctx, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (m mongoProofs) AnnotateProof(ctx context.Context, r ProofRecord, a mfa.Assurance, s *identity.ProvenanceStamp) error {
	filter := bson.M{"_id": r.ID, "user_id": r.UserID, "assurance": r.Assurance, "proof_stamp": r.ProofStamp}
	if m.session {
		if r.Lineage == "" {
			filter["lineage"] = bson.M{"$in": bson.A{nil, ""}}
		} else {
			filter["lineage"] = r.Lineage
		}
	}
	res, err := m.collection.UpdateOne(ctx, filter, bson.M{"$set": bson.M{"assurance": a, "proof_stamp": s}})
	if err != nil {
		return err
	}
	if res.MatchedCount != 1 {
		return identity.ErrProvenanceChanged
	}
	return nil
}
