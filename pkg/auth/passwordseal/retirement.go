package passwordseal

import (
	"context"
	"errors"
	"fmt"
	"sort"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/secrets"
)

// KeyUsage counts the records that a ring key opens. Separate uses remain
// visible even on an account without a password.
type KeyUsage struct {
	ByKey    map[string]int64 `json:"by_key"`
	ToReseal int64            `json:"to_reseal"`
	Resealed int64            `json:"resealed"`
}

type OutstandingBatch struct {
	Owner     string `json:"owner"`
	ID        string `json:"id"`
	KeyID     string `json:"key_id"`
	Remaining int    `json:"remaining"`
}

// Both the migration and subsequent rotations compare the exact annotation
// read alongside the old hash. A stale or absent binding stays stale or absent.
// Only the binding changes. The original annotation's steps, time, anchors
// and designation survive. Comparing raw BSON also preserves unmodelled fields.
func (u userHash) rewrite(ctx context.Context, users *mongo.Collection, next string, set bson.M) (bool, error) {
	filter := bson.M{"_id": u.ID}
	if u.PasswordHash != "" {
		filter["password_hash"] = u.PasswordHash
	} else {
		filter["password_hash"] = bson.M{"$in": bson.A{nil, ""}}
	}
	if len(u.Provenance) == 0 {
		filter["provenance"] = nil
	} else {
		filter["provenance"] = u.Provenance
	}
	if next != "" {
		set["password_hash"] = next
		if len(u.Provenance) > 0 {
			var p identity.AccountProvenance
			if err := bson.Unmarshal(u.Provenance, &p); err != nil {
				return false, err
			}
			if p.RebindPassword(u.PasswordHash, next) {
				set["provenance.password_stamp.binding"] = p.PasswordStamp.Binding
			}
		}
	}
	result, err := users.UpdateOne(ctx, filter, bson.M{"$set": set})
	if err != nil {
		return false, err
	}
	return result.ModifiedCount == 1, nil
}

func (r *ResealReport) verifier(sealer secrets.KeyedSealer, uid, value string, usage *KeyUsage) (string, error) {
	opened, err := auth.OpenSealedPasswordHash(sealer, auth.BootstrapVerifierID(uid), value)
	if err != nil {
		r.Unreadable = append(r.Unreadable, "bootstrap verifier for "+uid)
		return "", nil
	}
	usage.ByKey[opened.OpenedBy]++
	if opened.OpenedBy == r.Current && opened.Named == r.Current {
		return "", nil
	}
	usage.ToReseal++
	return auth.SealPasswordHash(sealer, auth.BootstrapVerifierID(uid), opened.PHC)
}

// Current and prior declarations share the account CAS. A concurrent
// bootstrap rotation must never have a verifier restored from this snapshot.
func (r *ResealReport) verifiers(sealer secrets.KeyedSealer, u userHash, set bson.M) (int64, int64, error) {
	if len(u.Provenance) == 0 {
		return 0, 0, nil
	}
	var p identity.AccountProvenance
	if err := bson.Unmarshal(u.Provenance, &p); err != nil {
		return 0, 0, err
	}
	var current, prior int64
	if p.BootstrapVerifier != "" {
		next, err := r.verifier(sealer, u.ID, p.BootstrapVerifier, &r.CurrentVerifiers)
		if err != nil {
			return 0, 0, err
		}
		if next != "" {
			set["provenance.bootstrap_verifier"] = next
			current++
		}
	}
	for i, old := range p.ReplacedVerifiers {
		next, err := r.verifier(sealer, u.ID, old, &r.ReplacedVerifiers)
		if err != nil {
			return 0, 0, err
		}
		if next != "" {
			p.ReplacedVerifiers[i] = next
			prior++
		}
	}
	if prior > 0 {
		set["provenance.replaced_verifiers"] = p.ReplacedVerifiers
	}
	return current, prior, nil
}

func (r *ResealReport) password(sealer secrets.KeyedSealer, u userHash, opts ResealOptions) (string, error) {
	if u.PasswordHash == "" {
		return "", nil
	}
	if auth.IsUnsealedPasswordHash(u.PasswordHash) {
		r.Unsealed++
		if !opts.SealUnsealed {
			return "", nil
		}
		r.ToSeal++
		return auth.SealPasswordHash(sealer, u.ID, u.PasswordHash)
	}
	opened, err := auth.OpenSealedPasswordHash(sealer, u.ID, u.PasswordHash)
	if err != nil {
		r.Unopenable = append(r.Unopenable, u.ID)
		return "", nil
	}
	r.ByKey[opened.OpenedBy]++
	if opened.OpenedBy == r.Current && opened.Named == r.Current {
		return "", nil
	}
	r.ToReseal++
	return auth.SealPasswordHash(sealer, u.ID, opened.PHC)
}

func (r *ResealReport) account(ctx context.Context, users *mongo.Collection, sealer secrets.KeyedSealer, opts ResealOptions, u userHash) error {
	set := bson.M{}
	next, err := r.password(sealer, u, opts)
	if err != nil {
		return err
	}
	current, prior, err := r.verifiers(sealer, u, set)
	if err != nil {
		return err
	}
	if !opts.Apply || next == "" && len(set) == 0 {
		return nil
	}
	if resealBeforeWrite != nil {
		resealBeforeWrite(ctx, u.ID)
	}
	changed, err := u.rewrite(ctx, users, next, set)
	if err != nil {
		return err
	}
	if !changed {
		r.Moved++
		return nil
	}
	r.CurrentVerifiers.Resealed += current
	r.ReplacedVerifiers.Resealed += prior
	if next != "" {
		if auth.IsUnsealedPasswordHash(u.PasswordHash) {
			r.Sealed++
		} else {
			r.Resealed++
		}
	}
	return nil
}

// Recovery codes are never recoverable in the clear. Count every nonempty
// batch, including one last verifier, until the owner uses or replaces it.
func (r *ResealReport) secondFactors(ctx context.Context, db *mongo.Database, sealer secrets.KeyedSealer, apply bool) error {
	ring, ok := sealer.(mfa.KeyRing)
	if !ok {
		return errors.New("key ring cannot open MFA credentials")
	}
	store := mfa.NewMongoStore(db)
	service, err := mfa.NewService(store, ring, mfa.Options{})
	if err != nil {
		return err
	}
	err = store.Visit(ctx, func(f mfa.Factor) error {
		r.Seeds.ByKey[f.KeyID]++
		if !service.SeedReadable(f) {
			r.Unreadable = append(r.Unreadable, "factor "+f.ID)
			return nil
		}
		if f.KeyID == r.Current {
			return nil
		}
		r.Seeds.ToReseal++
		if !apply {
			return nil
		}
		if err := service.Reseal(ctx, f); err != nil {
			if errors.Is(err, mfa.ErrFactorChanged) {
				r.Moved++
				return nil
			}
			return err
		}
		r.Seeds.Resealed++
		return nil
	}, func(b mfa.RecoveryBatch) error {
		if len(b.Digests) == 0 {
			return nil
		}
		if !service.RecoveryReadable(b) {
			r.Unreadable = append(r.Unreadable, "recovery batch "+b.ID)
		}
		r.BatchesByKey[b.KeyID]++
		r.Batches = append(r.Batches, OutstandingBatch{Owner: b.UserID, ID: b.ID, KeyID: b.KeyID, Remaining: len(b.Digests)})
		return nil
	})
	if err != nil {
		return fmt.Errorf("passwordseal: read or re-seal factors: %w", err)
	}
	sort.Slice(r.Batches, func(i, j int) bool { return r.Batches[i].ID < r.Batches[j].ID })
	sort.Strings(r.Unreadable)
	return nil
}
