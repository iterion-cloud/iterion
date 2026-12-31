package pairorder

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/iterion-cloud/iterion/pkg/botsource"
	"github.com/iterion-cloud/iterion/pkg/llmroute"
	"github.com/iterion-cloud/iterion/pkg/migrate"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// row is what the step reads of one seat document.
type row struct {
	// id is the document's _id, as stored; label names it in a report.
	id    bson.RawValue
	label string
	// tenant is the document's tenant_id, when it has one.
	tenant string
	policy llmroute.Policy
	// pairOrder is the stored pair order as read, the write's fence on
	// the field it rewrites.
	pairOrder bson.RawValue
	// fenced is the seat's fence field as read; its Type is 0 when the
	// document has none.
	fenced bson.RawValue
	// sealed reports the seat's seal field set; sealedBy is the seat's
	// field naming who set it, as read.
	sealed   bool
	sealedBy string
	// expected is a provision approval's reviewed installation.
	expected *expectation
}

// expectation is what a parked provisioning approval reviewed
// (forge.ProvisionExpectation): the integration and its webhook config, at
// the versions it read.
type expectation struct {
	IntegrationID  string `bson:"integration_id"`
	Version        int64  `bson:"version"`
	WebhookID      string `bson:"webhook_id"`
	WebhookVersion int64  `bson:"webhook_version"`
}

// frozenRun is a run that may run again with the pair order it froze at
// its launch (store.Run.LLMRoutePolicy).
type frozenRun struct {
	id, status, tenant string
	order              []string
}

// seatReader reads the seat documents.
type seatReader interface {
	// rows visits, by id, the documents of s that hold a policy.
	rows(ctx context.Context, s seat, visit func(row) error) error
}

// source is what the census reads: the seats, and what its report reads
// beside them.
type source interface {
	seatReader
	// manifests visits the live bot sources, by id.
	manifests(ctx context.Context, visit func(botsource.BotSource) error) error
	// frozenRuns are the runs that may run again and froze a codex pair,
	// by id.
	frozenRuns(ctx context.Context) ([]frozenRun, error)
	// owners are the scopes holding a ChatGPT forfait and those holding an
	// OpenAI key (scopeOfOwner, scopeOfKey).
	owners(ctx context.Context) (forfaits, keys []string, err error)
}

// target is what the apply reads and writes.
type target interface {
	seatReader
	// swap writes next as s's pair order on r's document when it still
	// holds what r read (its pair order, its fence, its seal unset), with
	// the stamps s writes at at: false when it does not, moved or gone.
	swap(ctx context.Context, s seat, r row, next []string, at time.Time) (bool, error)
}

// finder is the read both handles give: the census's read-only collection
// and the apply's collection.
type finder interface {
	Find(ctx context.Context, filter any, opts ...options.Lister[options.FindOptions]) (*mongo.Cursor, error)
}

// readStore is the census's and the verify's view of the Mongo store: the
// read-only handle. Each collection is opened at its own call site by its
// constant (a seat's by the seat), so the collections the step reaches are
// read off the code (internal/docsguard).
type readStore struct{ db *migrate.ReadDB }

// writeStore is the apply's view of the Mongo store.
type writeStore struct{ db *mongo.Database }

func readOnly(src migrate.Source) readStore { return readStore{db: src.Mongo} }

func writable(dst migrate.Target) writeStore { return writeStore{db: dst.Mongo} }

func (m readStore) rows(ctx context.Context, s seat, visit func(row) error) error {
	return scanRows(ctx, s.read(m.db), s, visit)
}

func (m writeStore) rows(ctx context.Context, s seat, visit func(row) error) error {
	return scanRows(ctx, s.write(m.db), s, visit)
}

// scanRows visits, by id, the documents of s that hold a policy, read
// through coll.
func scanRows(ctx context.Context, coll finder, s seat, visit func(row) error) error {
	filter := bson.D{{Key: s.path, Value: bson.D{{Key: "$type", Value: "object"}}}}
	filter = append(filter, s.scope...)
	proj := bson.D{{Key: "_id", Value: 1}, {Key: s.path, Value: 1}}
	for _, f := range []string{s.tenant, s.fence, s.sealed, s.sealedBy, s.expected} {
		if f != "" {
			proj = append(proj, bson.E{Key: f, Value: 1})
		}
	}
	cur, err := coll.Find(ctx, filter, options.Find().SetProjection(proj).SetSort(bson.D{{Key: "_id", Value: 1}}))
	if err != nil {
		return fmt.Errorf("pairorder: read %s: %w", s.name, err)
	}
	defer func() { _ = cur.Close(ctx) }()
	for cur.Next(ctx) {
		r, err := decodeRow(s, slices.Clone(cur.Current))
		if err != nil {
			return err
		}
		if err := visit(r); err != nil {
			return err
		}
	}
	if err := cur.Err(); err != nil {
		return fmt.Errorf("pairorder: read %s: %w", s.name, err)
	}
	return nil
}

// decodeRow reads one projected seat document. A policy that does not
// decode fails the read, naming the document: the server's own reads of it
// fail the same way.
func decodeRow(s seat, doc bson.Raw) (row, error) {
	var r row
	id, err := doc.LookupErr("_id")
	if err != nil {
		return r, fmt.Errorf("pairorder: %s: a document without an _id", s.name)
	}
	r.id, r.label = id, id.String()
	if str, ok := id.StringValueOK(); ok {
		r.label = str
	}
	if s.tenant != "" {
		r.tenant, _ = doc.Lookup(strings.Split(s.tenant, ".")...).StringValueOK()
	}
	at := strings.Split(s.path, ".")
	pol, err := doc.LookupErr(at...)
	if err != nil {
		return r, fmt.Errorf("pairorder: %s %s: read the routing policy: %w", s.name, r.label, err)
	}
	if err := pol.Unmarshal(&r.policy); err != nil {
		return r, fmt.Errorf("pairorder: %s %s: decode the routing policy: %w", s.name, r.label, err)
	}
	if v, err := doc.LookupErr(append(at, "pair_order")...); err == nil {
		r.pairOrder = v
	}
	if s.fence != "" {
		if v, err := doc.LookupErr(s.fence); err == nil {
			r.fenced = v
		}
	}
	if s.sealed != "" {
		r.sealed, _ = doc.Lookup(s.sealed).BooleanOK()
	}
	if s.sealedBy != "" {
		r.sealedBy, _ = doc.Lookup(s.sealedBy).StringValueOK()
	}
	if s.expected != "" {
		if v, err := doc.LookupErr(s.expected); err == nil && v.Type == bson.TypeEmbeddedDocument {
			var e expectation
			if err := v.Unmarshal(&e); err != nil {
				return r, fmt.Errorf("pairorder: %s %s: decode %s: %w", s.name, r.label, s.expected, err)
			}
			r.expected = &e
		}
	}
	return r, nil
}

// asRead is the filter on field f holding v as read: v itself, or no
// field when the read found none.
func asRead(f string, v bson.RawValue) bson.E {
	if v.Type == 0 {
		return bson.E{Key: f, Value: bson.D{{Key: "$exists", Value: false}}}
	}
	return bson.E{Key: f, Value: v}
}

func (m writeStore) swap(ctx context.Context, s seat, r row, next []string, at time.Time) (bool, error) {
	filter := bson.D{{Key: "_id", Value: r.id}, asRead(s.path+".pair_order", r.pairOrder)}
	// The seat's scope narrows the write as it narrowed the read; an _id
	// it names is the document's own, already the filter's first key.
	for _, e := range s.scope {
		if e.Key != "_id" {
			filter = append(filter, e)
		}
	}
	if s.fence != "" {
		filter = append(filter, asRead(s.fence, r.fenced))
	}
	if s.sealed != "" {
		filter = append(filter, bson.E{Key: s.sealed, Value: bson.D{{Key: "$ne", Value: true}}})
	}
	set := bson.D{{Key: s.path + ".pair_order", Value: next}}
	if s.stampUpdatedAt {
		set = append(set, bson.E{Key: "updated_at", Value: at})
	}
	if s.stampUpdatedBy {
		set = append(set, bson.E{Key: "updated_by", Value: UpdatedBy})
	}
	update := bson.D{{Key: "$set", Value: set}}
	if s.bumpVersion {
		update = append(update, bson.E{Key: "$inc", Value: bson.D{{Key: "version", Value: 1}}})
	}
	res, err := s.write(m.db).UpdateOne(ctx, filter, update)
	if err != nil {
		return false, fmt.Errorf("pairorder: write %s %s: %w", s.name, r.label, err)
	}
	return res.MatchedCount == 1, nil
}

func (m readStore) manifests(ctx context.Context, visit func(botsource.BotSource) error) error {
	return botsource.EachRow(ctx, m.db.Collection(botsource.CollectionName), visit)
}

// runsCollection is the run store's collection of run documents, the name
// pkg/store/mongo writes.
const runsCollection = "runs"

// mayRunAgain are the statuses a run leaves to run again: not terminal, or
// terminal and resumable — the store's own predicates over its vocabulary.
var mayRunAgain = func() bson.A {
	var out bson.A
	for _, st := range store.AllRunStatuses {
		if !st.IsTerminal() || st.IsResumable() {
			out = append(out, string(st))
		}
	}
	return out
}()

// codexPair matches a pair naming the codex harness.
var codexPair = "^" + regexp.QuoteMeta(llmroute.Pair(llmroute.HarnessCodex, ""))

func (m readStore) frozenRuns(ctx context.Context) ([]frozenRun, error) {
	filter := bson.D{
		{Key: "deleted_at", Value: bson.D{{Key: "$exists", Value: false}}},
		{Key: "status", Value: bson.D{{Key: "$in", Value: mayRunAgain}}},
		{Key: "llm_route_policy.pair_order", Value: bson.Regex{Pattern: codexPair}},
	}
	opts := options.Find().
		SetProjection(bson.D{{Key: "_id", Value: 1}, {Key: "status", Value: 1}, {Key: "tenant_id", Value: 1}, {Key: "llm_route_policy.pair_order", Value: 1}}).
		SetSort(bson.D{{Key: "_id", Value: 1}})
	cur, err := m.db.Collection(runsCollection).Find(ctx, filter, opts)
	if err != nil {
		return nil, fmt.Errorf("pairorder: read the runs that froze a codex pair: %w", err)
	}
	defer func() { _ = cur.Close(ctx) }()
	var out []frozenRun
	for cur.Next(ctx) {
		var d struct {
			ID     string `bson:"_id"`
			Status string `bson:"status"`
			Tenant string `bson:"tenant_id"`
			Policy struct {
				PairOrder []string `bson:"pair_order"`
			} `bson:"llm_route_policy"`
		}
		if err := cur.Decode(&d); err != nil {
			return nil, fmt.Errorf("pairorder: read the runs that froze a codex pair: decode: %w", err)
		}
		out = append(out, frozenRun{id: d.ID, status: d.Status, tenant: d.Tenant, order: d.Policy.PairOrder})
	}
	if err := cur.Err(); err != nil {
		return nil, fmt.Errorf("pairorder: read the runs that froze a codex pair: %w", err)
	}
	return out, nil
}

func (m readStore) owners(ctx context.Context) ([]string, []string, error) {
	var forfaits, keys []string
	err := each(ctx, m.db.Collection(secrets.OAuthCollectionName), bson.D{{Key: "kind", Value: string(secrets.OAuthKindCodex)}}, bson.D{{Key: "user_id", Value: 1}}, func(doc bson.Raw) {
		owner, _ := doc.Lookup("user_id").StringValueOK()
		forfaits = append(forfaits, scopeOfOwner(owner))
	})
	if err != nil {
		return nil, nil, err
	}
	err = each(ctx, m.db.Collection(secrets.ApiKeysCollectionName), bson.D{{Key: "provider", Value: string(secrets.ProviderOpenAI)}}, bson.D{{Key: "tenant_id", Value: 1}, {Key: "scope_user", Value: 1}}, func(doc bson.Raw) {
		tenant, _ := doc.Lookup("tenant_id").StringValueOK()
		user, _ := doc.Lookup("scope_user").StringValueOK()
		keys = append(keys, scopeOfKey(tenant, user))
	})
	if err != nil {
		return nil, nil, err
	}
	return forfaits, keys, nil
}

// each visits the projected documents of a credential collection that
// match filter, by id. Only the owner fields are projected: no sealed
// field leaves the store.
func each(ctx context.Context, coll *migrate.ReadCollection, filter, proj bson.D, visit func(bson.Raw)) error {
	cur, err := coll.Find(ctx, filter, options.Find().SetProjection(proj).SetSort(bson.D{{Key: "_id", Value: 1}}))
	if err != nil {
		return fmt.Errorf("pairorder: read %s: %w", coll.Name(), err)
	}
	defer func() { _ = cur.Close(ctx) }()
	for cur.Next(ctx) {
		visit(cur.Current)
	}
	if err := cur.Err(); err != nil {
		return fmt.Errorf("pairorder: read %s: %w", coll.Name(), err)
	}
	return nil
}

// scopeOfOwner names the scope an OAuth record's owner key addresses: the
// platform, an org tier, a team (secrets.OrgOwnerKey) or a user.
func scopeOfOwner(owner string) string {
	switch {
	case owner == secrets.PlatformOwnerKey:
		return "platform"
	case secrets.IsOrgTierScope(owner):
		org, _ := secrets.OrgIDFromTierScope(owner)
		return "org " + org
	}
	if team, ok := strings.CutPrefix(owner, secrets.OrgOwnerPrefix); ok {
		return "team " + team
	}
	return "user " + owner
}

// scopeOfKey names the scope an API key row addresses: the platform, an
// org tier, a user's own key in a team, or a team.
func scopeOfKey(tenant, user string) string {
	switch {
	case tenant == secrets.PlatformTenantID:
		return "platform"
	case secrets.IsOrgTierScope(tenant):
		org, _ := secrets.OrgIDFromTierScope(tenant)
		return "org " + org
	case user != "":
		return "user " + user
	}
	return "team " + tenant
}
