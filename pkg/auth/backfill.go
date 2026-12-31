package auth

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
	"github.com/iterion-cloud/iterion/pkg/migrate"
)

const patCollection = "personal_access_tokens"

// Backfill is shared by the eager records step and a serving replica's
// first read. A Mongo database supplies the external records by default.
// For memory stores all participants use the same transaction coordinator.
type Backfill struct {
	writers      writerEpoch
	trust        trustView
	eager        bool
	DB           *mongo.Database
	Sessions     ProofStore
	PATs         ProofStore
	Evidence     ProvenanceEvidence
	Transactions credentialtx.Runner
	Timeout      time.Duration
	Now          func() time.Time
	// Hints reads a user's link evidence rows (the projection hints,
	// mfa.LinkEvidence), keyed by link credential ID. An account with
	// links loads them with the links, whatever any record assesses; a
	// Backfill without Hints cannot read such an account.
	Hints func(context.Context, string) (map[string]mfa.LinkEvidence, error)
	// Held reads a user's second factors, judged with known's writers. A
	// loss of protection is judged on them beside the primaries, in the
	// same snapshot; a Backfill without Held cannot judge one.
	Held func(ctx context.Context, userID string, known func(time.Time, []string) bool) ([]mfa.Credential, error)
}

// errHeldInventoryMissing answers a loss of protection met by a Backfill
// that cannot load the held factors: the judgement would read an enrolled
// account as unenrolled.
var errHeldInventoryMissing = errors.New("auth: the held factors are not loaded")

// errHintsMissing answers a read of a linked account by a Backfill that
// cannot load its hint rows: a projection would then judge the account on
// absent hints.
var errHintsMissing = errors.New("auth: link evidence hints are not loaded")

func (b Backfill) MigrateAccount(ctx context.Context, dst migrate.Target, id string, claimTime time.Time, hadPlatformRole bool) (bool, error) {
	if dst.Mongo == nil || claimTime.IsZero() {
		return false, errors.New("auth: records backfill requires a claimed Mongo target")
	}
	b.DB = dst.Mongo
	b.eager = true
	_, _, changed, err := b.apply(ctx, identity.NewMongoStore(dst.Mongo), id, claimTime, hadPlatformRole)
	return changed, err
}

// NeedsMigration reads only presence metadata on the runner's read-only
// source. All ages are in scope. Erased rows must not be re-identified.
func (Backfill) NeedsMigration(ctx context.Context, src migrate.Source, id string) (bool, error) {
	if src.Mongo == nil {
		return false, errors.New("auth: records verification requires Mongo")
	}
	var row struct {
		Status     identity.UserStatus         `bson:"status"`
		Provenance *identity.AccountProvenance `bson:"provenance"`
	}
	err := src.Mongo.Collection("users").FindOne(ctx, bson.M{"_id": id},
		options.FindOne().SetProjection(bson.M{"status": 1, "provenance": 1})).Decode(&row)
	if err != nil {
		return false, err
	}
	if row.Status == identity.UserStatusErased {
		return false, nil
	}
	p := row.Provenance
	if p == nil || p.PlatformRole == nil || p.PasswordStamp == nil || p.StandIn == nil {
		return true, nil
	}
	for _, q := range []struct {
		collection *migrate.ReadCollection
		filter     bson.M
	}{
		{src.Mongo.Collection("memberships"), bson.M{"user_id": id, "provenance": nil}},
		{src.Mongo.Collection("org_memberships"), bson.M{"user_id": id, "provenance": nil}},
		{src.Mongo.Collection("oidc_links"), bson.M{"user_id": id, "provenance": nil}},
		{src.Mongo.Collection("invitations"), bson.M{"invited_by": id, "accepted_at": nil, "provenance": nil}},
		{src.Mongo.Collection(SessionsCollectionName), bson.M{"user_id": id, "$or": bson.A{bson.M{"assurance": nil}, bson.M{"proof_stamp": nil}}}},
		{src.Mongo.Collection(patCollection), bson.M{"user_id": id, "$or": bson.A{bson.M{"assurance": nil}, bson.M{"proof_stamp": nil}}}},
	} {
		n, err := q.collection.CountDocuments(ctx, q.filter, options.Count().SetLimit(1))
		if err != nil || n > 0 {
			return n > 0, err
		}
	}
	return false, nil
}

// LoadProvenance returns the effective role, the primary credentials and
// the held factors. The provenance it returns carries the loss state the
// account reads now, written or not: in an act's transaction the voids the
// account had not absorbed are folded and committed with it; any other read
// folds the same state and writes none of it.
func (b Backfill) LoadProvenance(ctx context.Context, store identity.Store, id string, claimTime time.Time, hadPlatformRole bool) (identity.User, mfa.Account, error) {
	u, a, _, err := b.apply(ctx, store, id, claimTime, hadPlatformRole)
	if err == nil && u.Status == identity.UserStatusErased {
		err = identity.ErrNotFound
	}
	return u, a, err
}

func (b *Backfill) configure() {
	if b.Now == nil {
		b.Now = time.Now
	}
	if b.DB != nil {
		if b.Evidence == nil {
			b.Evidence = mongoEvidence{b.DB}
		}
		if b.Hints == nil {
			b.Hints = mongoEvidence{b.DB}.Hints().LinkEvidence
		}
		if b.Held == nil {
			store := mfa.NewMongoStore(b.DB)
			b.Held = func(ctx context.Context, id string, _ func(time.Time, []string) bool) ([]mfa.Credential, error) {
				return mfa.HeldCredentials(ctx, store, id)
			}
		}
		if b.Sessions == nil {
			b.Sessions = mongoProofs{b.DB.Collection(SessionsCollectionName, primaryOptions()), true}
		}
		if b.PATs == nil {
			b.PATs = mongoProofs{b.DB.Collection(patCollection, primaryOptions()), false}
		}
		if b.Transactions == nil {
			b.Transactions = credentialtx.NewMongo(b.DB)
		}
	} else if b.Transactions == nil {
		b.Transactions = credentialtx.SharedMemory()
	}
}

func (b Backfill) apply(ctx context.Context, store identity.Store, id string, claimTime time.Time, hadRole bool) (identity.User, mfa.Account, bool, error) {
	b.configure()
	// Only an act's own transaction commits a void's fold and its
	// materialization: a policy snapshot (policyRead) and a read outside any
	// transaction must stay possible on a set without its majority.
	staging := credentialtx.InTransaction(ctx) && ctx.Value(policyDirtyKey{}) == nil
	var u identity.User
	var a mfa.Account
	var changed bool
	read := func(tx context.Context) error {
		plan, err := b.plan(tx, store, id, claimTime, hadRole, staging)
		if err != nil {
			return err
		}
		u, a = plan.user, plan.account
		changed = len(plan.writes) > 0
		if changed {
			markPolicyWrite(tx)
		}
		for _, write := range plan.writes {
			if err = write(tx); err != nil {
				if errors.Is(err, identity.ErrProvenanceChanged) || errors.Is(err, identity.ErrUserPasswordChanged) {
					return credentialtx.ErrConflict
				}
				return err
			}
		}
		return nil
	}
	var err error
	if credentialtx.InTransaction(ctx) {
		err = read(ctx)
	} else {
		// Abort a read-only snapshot instead of asking for a majority
		// commit. A newly elected PSA primary has its own current facts,
		// but no majority commit point until another data node rejoins.
		// Every actual annotation still requires a majority.
		readOnly := errors.New("auth: no provenance write required")
		err = credentialtx.Retry(ctx, b.Timeout, func(attempt context.Context) error {
			return b.Transactions.Run(attempt, func(tx context.Context) error {
				if err := read(tx); err != nil {
					return err
				}
				if !changed && tx.Err() == nil {
					return readOnly
				}
				return tx.Err()
			})
		})
		if err == readOnly {
			err = nil
		}
	}
	if err != nil {
		return identity.User{}, mfa.Account{}, false, err
	}
	return u, a, changed, nil
}

type accountPlan struct {
	writers writerEpoch
	trust   trustView
	// staging holds in an act's transaction (apply).
	staging bool
	// keys caches each linked provider's trust as this read assessed it.
	keys    map[mfa.ProviderKey]keyTrust
	held    []mfa.Credential
	hasHeld bool
	// folded is the loss state the voids the account had not absorbed
	// leave; nil when nothing moved.
	folded  *lossState
	user    identity.User
	account mfa.Account
	writes  []func(context.Context) error
}

func (p *accountPlan) stage(fn func(context.Context) error) { p.writes = append(p.writes, fn) }

// Compute every missing annotation to a fixed point before publishing
// the first CAS. An outgoing grant participates even if its grantee has
// never signed in on this binary.
func (b Backfill) plan(ctx context.Context, store identity.Store, id string, claim time.Time, hadRole, staging bool) (*accountPlan, error) {
	user, err := store.GetUser(ctx, id)
	if err != nil {
		return nil, err
	}
	p := &accountPlan{user: user, writers: b.writers, trust: b.trust, staging: staging, keys: map[mfa.ProviderKey]keyTrust{}}
	if user.Status == identity.UserStatusErased {
		return p, nil
	}
	now := b.Now().UTC().Truncate(time.Millisecond)
	facts, err := readEvidence(ctx, store, b.Evidence, user)
	if err != nil {
		return nil, err
	}
	links, err := store.ListOIDCLinksByUser(ctx, id)
	if err != nil {
		return nil, err
	}
	// The hint rows load with the links, whatever any record assesses: a
	// replay and a projection judge a usable link on its row, and one read
	// never sees a link without the row the same snapshot holds. A removed
	// link's row is inert: a projection needs the credential at its version.
	var hints map[string]mfa.LinkEvidence
	if len(links) > 0 {
		if b.Hints == nil {
			return nil, errHintsMissing
		}
		if hints, err = b.Hints(ctx, id); err != nil {
			return nil, fmt.Errorf("auth: read the link evidence of %s: %w", id, err)
		}
	}
	if b.Held != nil {
		if p.held, err = b.Held(ctx, id, b.writers.known); err != nil {
			return nil, err
		}
		p.hasHeld = true
	}
	record, err := p.resolvePrimaries(ctx, store, user, links, facts, claim, now, b.eager)
	if err != nil {
		return nil, err
	}
	p.account.IdPEvidence = hints
	p.user.IsSuperAdmin = record.EffectivePlatformRole(user.IsSuperAdmin, !claim.IsZero(), hadRole)
	if record.PlatformRole != nil && !b.writers.trusted(record.PlatformRole) {
		p.user.IsSuperAdmin = false
	}
	if record.PlatformRole == nil && !claim.IsZero() {
		record.SetPlatformRole(p.user.IsSuperAdmin, now)
	}
	// The reader gets the folded loss state whether or not this read may
	// write it, so an outside read and the act that commits it agree.
	view := record
	if p.folded != nil {
		view = record.Clone()
		p.folded.write(view)
		if staging {
			record = view
		}
	}
	if !reflect.DeepEqual(record, user.Provenance) {
		p.stage(func(tx context.Context) error {
			_, err := store.PatchUser(tx, id, identity.UserPatch{
				IfPasswordHash: &user.PasswordHash, IfProvenance: &user.Provenance, Provenance: record,
				IfNotStatus: []identity.UserStatus{identity.UserStatusErased},
			})
			return err
		})
	}
	p.user.Provenance = view
	standIn := mfa.Union(record.StandIn, facts.signins(id))
	for _, c := range p.account.Credentials {
		standIn = mfa.Union(standIn, c.Anchors)
	}
	for _, source := range []struct {
		store ProofStore
		kind  string
	}{{b.Sessions, "session"}, {b.PATs, "pat"}} {
		if source.store == nil {
			continue
		}
		rows, err := source.store.ProofHeads(ctx, id)
		if err != nil {
			return nil, err
		}
		if !slices.ContainsFunc(rows, func(r ProofRecord) bool { return !b.writers.annotated(source.kind, r) }) {
			continue
		}
		if rows, err = source.store.ProofRecords(ctx, id); err != nil {
			return nil, err
		}
		for _, change := range b.writers.planProofs(source.store, source.kind, rows, standIn, claim, now) {
			p.stage(func(tx context.Context) error {
				return change.store.AnnotateProof(tx, change.row, change.assurance, change.stamp)
			})
		}
	}
	if err := p.planGrants(ctx, store, facts, standIn, now, claim); err != nil {
		return nil, err
	}
	p.account.Credentials = append(p.account.Credentials, p.held...)
	return p, nil
}
