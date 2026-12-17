// Package passwordseal is the password-hash-sealing data migration: every
// account password hash still stored as a bare Argon2id PHC string is
// sealed under the secrets key ring, bound to its account
// (auth.SealPasswordHash), so a database dump alone no longer allows
// guessing passwords offline.
//
// Rollout, expand then contract: a release carrying the step reads both
// formats and keeps writing unsealed hashes, so a rollback to the release
// before it stays possible. Once every server pod runs it, `iterion migrate
// epoch --apply` seals the existing hashes. Every pod then arms sealing
// within one poll of the ledger (ITERION_PASSWORD_HASH_ARM_POLL) and writes
// sealed hashes from then on, and the boot floor refuses any binary
// without the capability. A hash written unsealed in between is read,
// counted (iterion_password_hash_unsealed_after_arming_total) and sealed at
// the account's next sign-in.
package passwordseal

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/migrate"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/secrets/keyagreement"
)

const (
	// StepID is the step's ledger key.
	StepID = "password-hash-sealing"
	// Capability is what a binary compiles in when it reads sealed
	// password hashes; the step requires it.
	Capability = "password-hash-sealing"
	// usersCollection holds the accounts (pkg/identity MongoStore).
	usersCollection = "users"
)

// Step seals the unsealed password hashes.
type Step struct {
	// compat is what the binary running the step knows of the epoch:
	// PreApply refuses a store that moved past it.
	compat Compat
	// beforeSeal, when set, runs before each compare-and-set: what a write
	// landing between Apply's read and its write sees.
	beforeSeal func(ctx context.Context, userID string)
	// failApply, when set, fails an apply before it writes anything: an
	// apply interrupted after its claim.
	failApply func() error
}

// New returns the step for a binary that knows this step alone.
func New() *Step { return &Step{} }

// NewFor returns the step for a binary that knows compat (its epoch).
func NewFor(compat Compat) *Step { return &Step{compat: compat} }

// Compat is what a binary knows of the migrate epoch: its steps' ids and
// the capabilities it compiles in. The zero value knows this step and its
// capability alone.
type Compat struct {
	Steps        []string
	Capabilities []string
}

// ErrStoreMovedPast refuses the sealing step, `iterion migrate
// password-hashes` and its report on a store that a newer binary has
// migrated: a ledger entry of a step this binary does not know, or a live
// server recording a capability this binary lacks. Rewriting or counting
// password hashes there would ignore what the newer binary binds to them.
var ErrStoreMovedPast = errors.New("passwordseal: the store has moved past this binary")

// check refuses a store that moved past c: a ledger entry (schema_migrations)
// of a step c does not know, or a live server's key-check record naming a
// capability c lacks. A record without capabilities names none.
func (c Compat) check(ctx context.Context, db *mongo.Database, servers []keyagreement.Record) error {
	steps, caps := c.Steps, c.Capabilities
	if len(steps) == 0 {
		steps = []string{StepID}
	}
	if len(caps) == 0 {
		caps = []string{Capability}
	}
	known := migrate.NewCapabilities(steps...)
	ids, err := db.Collection(ledgerCollection).Distinct(ctx, "_id", bson.D{}).Raw()
	if err != nil {
		return fmt.Errorf("passwordseal: read the migration ledger's steps: %w", err)
	}
	var recorded []string
	vals, err := ids.Values()
	if err != nil {
		return fmt.Errorf("passwordseal: read the migration ledger's steps: %w", err)
	}
	for _, v := range vals {
		if id, ok := v.StringValueOK(); ok {
			recorded = append(recorded, id)
		}
	}
	if unknown := known.Missing(recorded); len(unknown) > 0 {
		return fmt.Errorf("%w: the migration ledger records step(s) %s this binary does not know — run the tool of the binary that migrated the store", ErrStoreMovedPast, strings.Join(unknown, ", "))
	}
	have := migrate.NewCapabilities(caps...)
	for _, srv := range servers {
		if missing := have.Missing(srv.Capabilities); len(missing) > 0 {
			return fmt.Errorf("%w: live server %s (%s) compiles in capability %s this binary lacks — run the tool of that release", ErrStoreMovedPast, srv.Host, srv.ID, strings.Join(missing, ", "))
		}
	}
	return nil
}

// ledgerCollection is the migration ledger (pkg/store/mongo SchemaMigrations).
const ledgerCollection = "schema_migrations"

// ID implements migrate.Step.
func (*Step) ID() string { return StepID }

// AppliesTo implements migrate.Scoped: the accounts and their password
// hashes live in the cloud database alone.
func (*Step) AppliesTo(b migrate.Backend) (bool, string) {
	if b == migrate.BackendMongo {
		return true, ""
	}
	return false, "a filesystem store holds no accounts: password hashes live in the cloud database"
}

// Summary implements migrate.Step.
func (*Step) Summary() string {
	return "seal every bare Argon2id password hash under the secrets key ring, bound to its account"
}

// Requirements implements migrate.Step: the capability, never the boot
// floor (a server reads both formats until the step is applied).
func (*Step) Requirements() migrate.Requirements {
	return migrate.Requirements{Capabilities: []string{Capability}}
}

// unsealedFilter matches the users whose password_hash is a bare Argon2id
// PHC string (auth.IsUnsealedPasswordHash).
func unsealedFilter() bson.D {
	return bson.D{{Key: "password_hash", Value: bson.Regex{Pattern: `^\$argon2id\$`}}}
}

type userHash struct {
	ID           string `bson:"_id"`
	PasswordHash string `bson:"password_hash"`
}

// PreApply implements migrate.PreApplier: on Mongo, the key ring must be
// there and be the live servers' before the runner records the apply —
// a recorded apply is what the boot floor contracts on and what arms the
// servers, so a refused agreement must leave no trace of it. A filesystem
// store holds nothing to seal and has nothing to check.
func (s *Step) PreApply(ctx context.Context, dst migrate.Target) (string, error) {
	if dst.Backend != migrate.BackendMongo {
		return "", nil
	}
	if dst.Sealer == nil {
		return "", errors.New("passwordseal: no secrets key ring (ITERION_SECRETS_KEY or ITERION_SECRETS_KEYS with ITERION_SECRETS_KEY_ID): password hashes cannot be sealed")
	}
	servers, err := keyagreement.NewMongoStore(dst.Mongo).Live(ctx, keyagreement.LiveWindow)
	if err != nil {
		return "", fmt.Errorf("passwordseal: %w", err)
	}
	if err := s.compat.check(ctx, dst.Mongo, servers); err != nil {
		return "", err
	}
	return "", agree(ctx, dst.Mongo, dst.Sealer)
}

// censusSkew bounds how far a server's clock, which stamps an account's
// created_at, may run behind the store's: a census counts the accounts
// created more than this before its own instant on the store's clock.
var censusSkew = 5 * time.Minute

// Census implements migrate.Step: the users holding an unsealed hash and
// created more than censusSkew before the store's clock now (the census's
// cutoff, migrate.AsOfCensus), fingerprinted over their ids alone. An
// account signing up after the census is not counted, so it does not move
// what the --apply finds; the apply seals it anyway. A sign-in that rewrites
// an unsealed hash between the census and the apply (a cost rehash) leaves
// the fingerprint as it was; the apply's compare-and-set takes the value it
// reads, never the census's.
func (s *Step) Census(ctx context.Context, src migrate.Source) (migrate.Census, error) {
	switch src.Backend {
	case migrate.BackendFS:
		return migrate.Census{Fingerprint: migrate.NewFingerprint(StepID).Sum(), Notes: []string{"a filesystem store holds no accounts"}}, nil
	case migrate.BackendMongo:
	default:
		return migrate.Census{}, fmt.Errorf("passwordseal: census: unknown backend %q", src.Backend)
	}
	now, err := src.Mongo.Now(ctx)
	if err != nil {
		return migrate.Census{}, fmt.Errorf("passwordseal: census: %w", err)
	}
	c, err := s.CensusAsOf(ctx, src, now.Add(-censusSkew))
	c.Cutoff = now.Add(-censusSkew)
	return c, err
}

// CensusAsOf implements migrate.AsOfCensus: Census over the accounts
// created before cutoff (an account with no created_at counts as old).
func (s *Step) CensusAsOf(ctx context.Context, src migrate.Source, cutoff time.Time) (migrate.Census, error) {
	fp := migrate.NewFingerprint(StepID)
	if src.Backend != migrate.BackendMongo {
		return migrate.Census{Fingerprint: fp.Sum(), Notes: []string{"a filesystem store holds no accounts"}}, nil
	}
	users, err := findUnsealed(ctx, src.Mongo.Collection(usersCollection), cutoff)
	if err != nil {
		return migrate.Census{}, fmt.Errorf("passwordseal: census: %w", err)
	}
	for _, u := range users {
		fp.Add(u.ID)
	}
	return migrate.Census{Fingerprint: fp.Sum(), Count: int64(len(users))}, nil
}

// Apply implements migrate.Step for a census recorded without a cutoff:
// ApplyAsOf over every account.
func (s *Step) Apply(ctx context.Context, dst migrate.Target, expected int64) (int64, error) {
	return s.ApplyAsOf(ctx, dst, expected, time.Time{})
}

// ApplyAsOf implements migrate.AsOfCensus: each unsealed hash — whatever
// its account's age — is sealed for its account and written by
// compare-and-set on the exact value read, so a hash that moved meanwhile
// (a password change, a login's rehash) is left as it is; Verify then
// counts it if it is still unsealed. It refuses without a sealer, and with
// a CountMismatchError before any write when the unsealed hashes of the
// accounts created before cutoff (every account, with a zero cutoff) do
// not number expected.
func (s *Step) ApplyAsOf(ctx context.Context, dst migrate.Target, expected int64, cutoff time.Time) (int64, error) {
	switch dst.Backend {
	case migrate.BackendFS:
		if expected != 0 {
			return 0, &migrate.CountMismatchError{StepID: StepID, Expected: expected, Live: 0}
		}
		return 0, nil
	case migrate.BackendMongo:
	default:
		return 0, fmt.Errorf("passwordseal: apply: unknown backend %q", dst.Backend)
	}
	if dst.Sealer == nil {
		return 0, errors.New("passwordseal: apply: no secrets key ring (ITERION_SECRETS_KEY or ITERION_SECRETS_KEYS with ITERION_SECRETS_KEY_ID): password hashes cannot be sealed")
	}
	if s.failApply != nil {
		if err := s.failApply(); err != nil {
			return 0, err
		}
	}
	// Hashes sealed under a key the servers do not hold could never be
	// verified: the ring must be theirs before anything is written.
	if err := agree(ctx, dst.Mongo, dst.Sealer); err != nil {
		return 0, fmt.Errorf("passwordseal: apply: %w", err)
	}
	users := dst.Mongo.Collection(usersCollection)
	authorised, err := findUnsealed(ctx, users, cutoff)
	if err != nil {
		return 0, fmt.Errorf("passwordseal: apply: %w", err)
	}
	// More bare hashes than the census authorised is a record it did not
	// count; fewer is the step's own change made meanwhile — once the claim
	// is acknowledged every server arms, and an armed server's sign-in seals
	// a bare hash — or an account gone: nothing the apply must refuse.
	if int64(len(authorised)) > expected {
		return 0, &migrate.CountMismatchError{StepID: StepID, Expected: expected, Live: int64(len(authorised))}
	}
	found, err := findUnsealed(ctx, users, time.Time{})
	if err != nil {
		return 0, fmt.Errorf("passwordseal: apply: %w", err)
	}
	var changed int64
	for _, u := range found {
		sealed, err := auth.SealPasswordHash(dst.Sealer, u.ID, u.PasswordHash)
		if err != nil {
			return changed, fmt.Errorf("passwordseal: apply: %w", err)
		}
		if s.beforeSeal != nil {
			s.beforeSeal(ctx, u.ID)
		}
		res, err := users.UpdateOne(ctx,
			bson.D{{Key: "_id", Value: u.ID}, {Key: "password_hash", Value: u.PasswordHash}},
			bson.D{{Key: "$set", Value: bson.D{{Key: "password_hash", Value: sealed}}}})
		if err != nil {
			return changed, fmt.Errorf("passwordseal: apply: seal the hash of user %s: %w", u.ID, err)
		}
		changed += res.ModifiedCount
	}
	return changed, nil
}

// finder is the read findUnsealed needs: a writable collection (the apply)
// or a census's read-only one.
type finder interface {
	Find(ctx context.Context, filter any, opts ...options.Lister[options.FindOptions]) (*mongo.Cursor, error)
}

// findUnsealed reads the users holding an unsealed hash, created before
// cutoff (every one with a zero cutoff; an account with no created_at
// counts as old), in id order.
func findUnsealed(ctx context.Context, users finder, cutoff time.Time) ([]userHash, error) {
	filter := unsealedFilter()
	if !cutoff.IsZero() {
		filter = append(filter, bson.E{Key: "$or", Value: bson.A{
			bson.D{{Key: "created_at", Value: bson.D{{Key: "$lt", Value: cutoff}}}},
			bson.D{{Key: "created_at", Value: bson.D{{Key: "$exists", Value: false}}}},
		}})
	}
	cur, err := users.Find(ctx, filter, findIDAndHash())
	if err != nil {
		return nil, fmt.Errorf("find unsealed hashes: %w", err)
	}
	var out []userHash
	if err := cur.All(ctx, &out); err != nil {
		return nil, fmt.Errorf("read unsealed hashes: %w", err)
	}
	return out, nil
}

// Verify implements migrate.Step: the users still holding an unsealed hash.
func (*Step) Verify(ctx context.Context, src migrate.Source) (int64, error) {
	switch src.Backend {
	case migrate.BackendFS:
		return 0, nil
	case migrate.BackendMongo:
	default:
		return 0, fmt.Errorf("passwordseal: verify: unknown backend %q", src.Backend)
	}
	n, err := src.Mongo.Collection(usersCollection).CountDocuments(ctx, unsealedFilter())
	if err != nil {
		return 0, fmt.Errorf("passwordseal: verify: count unsealed hashes: %w", err)
	}
	return n, nil
}

// findIDAndHash reads only the id and the hash, in id order: the census
// fingerprint is order-sensitive.
func findIDAndHash() *options.FindOptionsBuilder {
	return options.Find().
		SetProjection(bson.D{{Key: "_id", Value: 1}, {Key: "password_hash", Value: 1}}).
		SetSort(bson.D{{Key: "_id", Value: 1}})
}

// resealBeforeWrite, when set, runs before each of Reseal's
// compare-and-sets: what a write landing between its read and its write
// sees.
var resealBeforeWrite func(ctx context.Context, userID string)

// ResealOptions tunes Reseal.
type ResealOptions struct {
	// Apply writes; without it Reseal only reports.
	Apply bool
	// SealUnsealed seals the bare Argon2id hashes too: the ones written
	// between the password-hash-sealing migration and the arming of every
	// server. Set once the step has an apply recorded.
	SealUnsealed bool
	// Compat is what the running binary knows of the epoch: the report and
	// the apply both refuse a store that moved past it (ErrStoreMovedPast).
	Compat Compat
}

// ResealReport is what Reseal found and did.
type ResealReport struct {
	// Current is the key id new seals are made under.
	Current string `json:"current"`
	// ByKey counts the sealed hashes by the id of the ring key that opens
	// each — not the id each names, which a rebuilt ring may have moved.
	ByKey map[string]int64 `json:"by_key"`
	// Unsealed counts the bare Argon2id hashes.
	Unsealed int64 `json:"unsealed"`
	// ToReseal counts the sealed hashes not opened by the current key under
	// its own name: --apply seals them again under it.
	ToReseal int64 `json:"to_reseal"`
	// ToSeal counts the unsealed hashes --apply seals (SealUnsealed).
	ToSeal int64 `json:"to_seal"`
	// Unopenable names the accounts whose sealed hash no ring key opens:
	// their passwords cannot be verified until a reset.
	Unopenable []string `json:"unopenable,omitempty"`
	// Resealed and Sealed count the hashes written (apply only).
	Resealed int64 `json:"resealed"`
	Sealed   int64 `json:"sealed"`
	// Moved counts the hashes that changed between the read and the
	// write, left as they are (apply only).
	Moved int64 `json:"moved"`
	// After is the report of the store once the apply wrote (apply only).
	After *ResealReport `json:"after,omitempty"`
	// Servers are the live servers' records: each one's current key.
	Servers []keyagreement.Record `json:"servers"`
	// Measured is true once the hashes were counted: a run refused before
	// (the key agreement) carries no counts.
	Measured bool `json:"measured"`
	// Ring names the key ids of the ring this run used.
	Ring []string `json:"ring"`
	// Unpinned names the ring's key ids no pin holds yet: for them nothing
	// was compared — a check of a key against its pin is no match there.
	Unpinned []string `json:"unpinned,omitempty"`
}

// Reseal reports the password hashes by the ring key that opens each and,
// with opts.Apply, seals again under the ring's current key every hash the
// current key does not open under its own name — named after another key,
// or opened only by another ring key (auth.OpenSealedPasswordHash) — and,
// with opts.SealUnsealed, seals the bare ones. Each write is a
// compare-and-set on the exact value read: a hash a sign-in or a password
// change rewrote meanwhile is left as it is. Before writing, the ring must
// be the servers' (keyagreement.Agree). A key can be retired from the ring
// once the report counts no hash it opens. A hash no ring key opens is
// reported, never written, and fails the run.
func Reseal(ctx context.Context, db *mongo.Database, sealer secrets.KeyedSealer, opts ResealOptions) (ResealReport, error) {
	if sealer == nil {
		return ResealReport{}, errors.New("passwordseal: reseal: no secrets key ring (ITERION_SECRETS_KEY or ITERION_SECRETS_KEYS with ITERION_SECRETS_KEY_ID)")
	}
	servers, err := keyagreement.NewMongoStore(db).Live(ctx, keyagreement.LiveWindow)
	if err != nil {
		return ResealReport{}, fmt.Errorf("passwordseal: reseal: %w", err)
	}
	// Both modes: an operator retires keys on the report, and a report that
	// cannot see what a newer binary binds to the hashes must not count.
	if err := opts.Compat.check(ctx, db, servers); err != nil {
		return ResealReport{Current: sealer.CurrentKeyID(), Servers: servers}, fmt.Errorf("passwordseal: reseal: %w", err)
	}
	// A ring holding another key under a pinned id is refused in both
	// modes: its report would count the hashes of the real key as
	// unopenable. The liveness agreement gates the writes only.
	if err := pinned(ctx, db, sealer); err != nil {
		return ResealReport{Current: sealer.CurrentKeyID(), Servers: servers}, fmt.Errorf("passwordseal: reseal: %w", err)
	}
	unpinned, err := unpinnedIDs(ctx, db, sealer)
	if err != nil {
		return ResealReport{Current: sealer.CurrentKeyID(), Servers: servers}, fmt.Errorf("passwordseal: reseal: %w", err)
	}
	if opts.Apply {
		if err := agree(ctx, db, sealer); err != nil {
			return ResealReport{Current: sealer.CurrentKeyID(), Servers: servers}, fmt.Errorf("passwordseal: reseal: %w", err)
		}
	}
	rep, err := reseal(ctx, db, sealer, opts)
	rep.Servers = servers
	rep.Unpinned = unpinned
	if ring, ok := sealer.(keyagreement.Ring); ok {
		for id := range ring.KeyChecks() {
			rep.Ring = append(rep.Ring, id)
		}
		sort.Strings(rep.Ring)
	}
	if err != nil || !opts.Apply {
		return rep, err
	}
	after, err := reseal(ctx, db, sealer, ResealOptions{SealUnsealed: opts.SealUnsealed})
	rep.After = &after
	return rep, err
}

// agree refuses a ring that does not match the key pins, or is not the
// live servers'.
func agree(ctx context.Context, db *mongo.Database, sealer secrets.KeyedSealer) error {
	if err := pinned(ctx, db, sealer); err != nil {
		return err
	}
	ring := sealer.(keyagreement.Ring)
	return keyagreement.Agree(ctx, keyagreement.NewMongoStore(db), ring, keyagreement.LiveWindow)
}

// unpinnedIDs names the ring's key ids no pin holds.
func unpinnedIDs(ctx context.Context, db *mongo.Database, sealer secrets.KeyedSealer) ([]string, error) {
	ring := sealer.(keyagreement.Ring)
	ids := make([]string, 0, len(ring.KeyChecks()))
	for id := range ring.KeyChecks() {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	pins, err := keyagreement.NewMongoStore(db).Pins(ctx, ids)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, id := range ids {
		if _, ok := pins[id]; !ok {
			out = append(out, id)
		}
	}
	return out, nil
}

// pinned refuses a ring holding another key under an id pinned to a key
// (keyagreement.CheckPins, compare only: a tool pins nothing).
func pinned(ctx context.Context, db *mongo.Database, sealer secrets.KeyedSealer) error {
	ring, ok := sealer.(keyagreement.Ring)
	if !ok {
		return fmt.Errorf("%w: the key ring gives no check values to compare", keyagreement.ErrDisagree)
	}
	return keyagreement.CheckPins(ctx, keyagreement.NewMongoStore(db), ring, false)
}

func reseal(ctx context.Context, db *mongo.Database, sealer secrets.KeyedSealer, opts ResealOptions) (ResealReport, error) {
	rep := ResealReport{Current: sealer.CurrentKeyID(), ByKey: map[string]int64{}}
	users := db.Collection(usersCollection)
	cur, err := users.Find(ctx, bson.D{{Key: "password_hash", Value: bson.Regex{Pattern: `^\$(argon2id|iterion-sealed)\$`}}}, findIDAndHash())
	if err != nil {
		return rep, fmt.Errorf("passwordseal: reseal: find password hashes: %w", err)
	}
	var found []userHash
	if err := cur.All(ctx, &found); err != nil {
		return rep, fmt.Errorf("passwordseal: reseal: read password hashes: %w", err)
	}
	rep.Measured = true
	for _, u := range found {
		var next string
		if auth.IsUnsealedPasswordHash(u.PasswordHash) {
			rep.Unsealed++
			if !opts.SealUnsealed {
				continue
			}
			sealed, err := auth.SealPasswordHash(sealer, u.ID, u.PasswordHash)
			if err != nil {
				return rep, fmt.Errorf("passwordseal: reseal: %w", err)
			}
			rep.ToSeal++
			next = sealed
		} else {
			o, err := auth.OpenSealedPasswordHash(sealer, u.ID, u.PasswordHash)
			if err != nil {
				rep.Unopenable = append(rep.Unopenable, u.ID)
				continue
			}
			rep.ByKey[o.OpenedBy]++
			if o.OpenedBy == rep.Current && o.Named == rep.Current {
				continue
			}
			resealed, err := auth.SealPasswordHash(sealer, u.ID, o.PHC)
			if err != nil {
				return rep, fmt.Errorf("passwordseal: reseal: %w", err)
			}
			rep.ToReseal++
			next = resealed
		}
		if !opts.Apply {
			continue
		}
		if resealBeforeWrite != nil {
			resealBeforeWrite(ctx, u.ID)
		}
		res, err := users.UpdateOne(ctx,
			bson.D{{Key: "_id", Value: u.ID}, {Key: "password_hash", Value: u.PasswordHash}},
			bson.D{{Key: "$set", Value: bson.D{{Key: "password_hash", Value: next}}}})
		if err != nil {
			return rep, fmt.Errorf("passwordseal: reseal: write the hash of user %s: %w", u.ID, err)
		}
		switch {
		case res.ModifiedCount != 1:
			rep.Moved++
		case auth.IsUnsealedPasswordHash(u.PasswordHash):
			rep.Sealed++
		default:
			rep.Resealed++
		}
	}
	sort.Strings(rep.Unopenable)
	if len(rep.Unopenable) > 0 {
		return rep, fmt.Errorf("passwordseal: reseal: %d password hashes no ring key opens (accounts %s): their key must return to the ring, or their passwords be reset", len(rep.Unopenable), strings.Join(rep.Unopenable, ", "))
	}
	return rep, nil
}
