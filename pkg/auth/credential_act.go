package auth

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha512"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"maps"
	"strconv"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/mongo"

	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
)

var (
	ErrCredentialConflict     = credentialtx.ErrConflict
	ErrCredentialNotDurable   = credentialtx.ErrNotDurable
	ErrIdempotencyKeyMismatch = errors.New("auth: idempotency key mismatch")
	errActOutsideTransaction  = errors.New("auth: credential write requires a transaction")
)

const (
	DefaultActIDTTL   = 24 * time.Hour
	DefaultActTimeout = credentialtx.DefaultTimeout
	actDomain         = "iterion/act-id/v1"
)

type admission struct {
	id        string
	version   int64
	authority int64
	status    identity.UserStatus
	admin     bool
	grants    map[string]int64
}
type admissionKey struct{}
type targetKey struct{}
type actIDKey struct{}

func admitted(u identity.User) admission {
	return admission{id: u.ID, authority: u.AuthorityVersion, version: u.CredentialVersion, status: u.Status, admin: u.IsSuperAdmin, grants: maps.Clone(u.GrantVersions)}
}
func WithAdmission(ctx context.Context, u identity.User) context.Context {
	return context.WithValue(ctx, admissionKey{}, admitted(u))
}
func WithTarget(ctx context.Context, u identity.User) context.Context {
	return context.WithValue(ctx, targetKey{}, admitted(u))
}

// WithActID binds the request before any attempt. The caller must echo
// the id even when the outcome is uncertain.
func WithActID(ctx context.Context, key string) (context.Context, error) {
	if key == "" {
		var id [16]byte
		if _, err := rand.Read(id[:]); err != nil {
			return ctx, err
		}
		key = hex.EncodeToString(id[:])
	} else if len(key) != 32 {
		return ctx, ErrIdempotencyKeyMismatch
	} else if _, err := hex.DecodeString(key); err != nil {
		return ctx, ErrIdempotencyKeyMismatch
	}
	return context.WithValue(ctx, actIDKey{}, strings.ToLower(key)), nil
}
func ActID(ctx context.Context) string { id, _ := ctx.Value(actIDKey{}).(string); return id }

// DocumentActID keeps a retried import stable at each document boundary.
func DocumentActID(ctx context.Context, index int) (context.Context, error) {
	id := ActID(ctx)
	if id == "" || index < 0 {
		return ctx, ErrIdempotencyKeyMismatch
	}
	sum := sha512.Sum384([]byte("iterion/import/v1/" + id + "/" + strconv.Itoa(index)))
	return WithActID(ctx, hex.EncodeToString(sum[:16]))
}

type ActKeyRing interface {
	CurrentKeyID() string
	DeriveKey(kid, label string) ([]byte, error)
}

type CredentialActs struct {
	runner       credentialtx.Runner
	history      actHistory
	ring         ActKeyRing
	timeout, ttl time.Duration
}

func NewMongoCredentialActs(db *mongo.Database, ring ActKeyRing, timeout, ttl time.Duration) *CredentialActs {
	return &CredentialActs{runner: credentialtx.NewMongo(db), history: newMongoHistory(db), ring: ring, timeout: timeout, ttl: ttl}
}
func NewMemoryCredentialActs(coord *credentialtx.Memory, ring ActKeyRing, timeout, ttl time.Duration) *CredentialActs {
	if coord == nil {
		coord = credentialtx.SharedMemory()
	}
	return &CredentialActs{runner: coord, history: &memoryHistory{coord: coord, rows: make(map[string]actRecord)}, ring: ring, timeout: timeout, ttl: ttl}
}
func (a *CredentialActs) EnsureSchema(ctx context.Context) error {
	if a.ring == nil || a.ring.CurrentKeyID() == "" {
		return errors.New("auth: key ring required for credential acts")
	}
	if h, ok := a.history.(*mongoHistory); ok {
		return h.ensure(ctx)
	}
	return nil
}

// Only canonical public values belong in inputs. The typed constructors
// for each act select these explicitly, never by serializing a request.
// Proving a replacement password uses the existing slow verifier instead.
type actBinding struct {
	actor, target, kind string
	inputs              []string
	recheck             func(context.Context) error
	dispatch            *dispatchRecord
	removal             *RemovalScope
}

func (a *CredentialActs) digest(b actBinding, id, kid string) ([]byte, error) {
	if a.ring == nil || kid == "" {
		return nil, ErrIdempotencyKeyMismatch
	}
	key, err := a.ring.DeriveKey(kid, actDomain)
	if err != nil || len(key) != sha512.Size384 {
		return nil, ErrIdempotencyKeyMismatch
	}
	defer clear(key)
	mac := hmac.New(sha512.New384, key)
	for _, field := range append([]string{id, b.actor, b.target, b.kind}, b.inputs...) {
		var n [8]byte
		binary.BigEndian.PutUint64(n[:], uint64(len(field)))
		mac.Write(n[:])
		mac.Write([]byte(field))
	}
	return mac.Sum(nil), nil
}

func (a *CredentialActs) validateBinding(r actRecord, id string, b actBinding) error {
	d, err := a.digest(b, id, r.KeyID)
	if err != nil || r.ID != id || r.UserID != b.target || r.Actor != b.actor || r.Kind != b.kind || !hmac.Equal(r.Binding, d) {
		return ErrIdempotencyKeyMismatch
	}
	return nil
}

func (a *CredentialActs) prior(ctx context.Context, b actBinding) (bool, error) {
	return a.priorBound(ctx, func(actRecord) (actBinding, error) { return b, nil })
}

// Most acts already have a binding. When the original act removed the
// resource, reconstruct it from the request and its recorded destination.
// Both paths use the same validation, recheck and majority decision.
func (a *CredentialActs) priorBound(ctx context.Context, bind func(actRecord) (actBinding, error)) (bool, error) {
	id := ActID(ctx)
	for _, majority := range []bool{true, false} {
		r, found, err := a.history.lookup(ctx, id, majority)
		if err != nil {
			return false, ErrCredentialNotDurable
		}
		if !found {
			continue
		}
		b, err := bind(r)
		if err != nil {
			return false, err
		}
		if err := a.validateBinding(r, id, b); err != nil {
			return false, err
		}
		if b.recheck != nil {
			if err = b.recheck(ctx); err != nil {
				return false, err
			}
		}
		if !majority {
			return false, ErrCredentialNotDurable
		}
		return true, nil
	}
	return false, nil
}

func (s *Service) verifyReplacement(userID, pw string) func(context.Context) error {
	return func(ctx context.Context) error {
		u, err := s.store.GetUser(ctx, userID)
		if err != nil {
			return err
		}
		ok, _, err := s.passwords.Verify(ctx, userID, pw, u.PasswordHash)
		if errors.Is(err, ErrPasswordHashingBusy) {
			return err
		}
		if err != nil || !ok {
			return ErrIdempotencyKeyMismatch
		}
		return nil
	}
}

// Each attempt re-admits the request before consulting history. prepare
// computes expensive inputs outside Run and returns a fresh transactional
// closure. Only a new durable success may release the closure's result.
type prepareAct func(context.Context) (func(context.Context) error, error)
type admitAct func(context.Context) (actBinding, prepareAct, error)

func (a *CredentialActs) run(ctx context.Context, admit admitAct) (replayed bool, err error) {
	if ActID(ctx) == "" {
		ctx, err = WithActID(ctx, "")
		if err != nil {
			return false, err
		}
	}
	if a == nil || a.ring == nil {
		return false, errors.New("auth: missing credential act configuration")
	}
	ttl := a.lifetime()
	err = credentialtx.Retry(ctx, a.timeout, func(attempt context.Context) error {
		b, prepare, err := admit(attempt)
		if err != nil {
			return err
		}
		if b.actor == "" || b.target == "" || b.kind == "" {
			return ErrIdempotencyKeyMismatch
		}
		done, err := a.prior(attempt, b)
		if err != nil {
			return err
		}
		if done {
			replayed = true
			return nil
		}
		r := actRecord{Removal: b.removal, Dispatch: b.dispatch, ID: ActID(attempt), UserID: b.target, Actor: b.actor, Kind: b.kind, KeyID: a.ring.CurrentKeyID()}
		r.Binding, err = a.digest(b, r.ID, r.KeyID)
		if err != nil {
			return err
		}
		write, err := prepare(attempt)
		if err != nil {
			return err
		}
		return a.runner.Run(attempt, func(tx context.Context) error {
			if err := write(tx); err != nil {
				return err
			}
			r.ExpiresAt = time.Now().UTC().Add(ttl)
			return a.history.insert(tx, r)
		})
	})
	return replayed, err
}

// takingAccountBudget is added to an act's deadline for each linked account
// it judges and writes (takeSources): the deadline is sized for one account.
const takingAccountBudget = 25 * time.Millisecond

// forTaking is a with the deadline t's accounts take.
func (a *CredentialActs) forTaking(t *providerTaking) *CredentialActs {
	if a == nil || t == nil || len(t.accounts) == 0 {
		return a
	}
	out := *a
	if out.timeout <= 0 {
		out.timeout = DefaultActTimeout
	}
	out.timeout += time.Duration(len(t.accounts)) * takingAccountBudget
	return &out
}

// Limit the full admission or receipt probe outside a transaction.
// Its bound does not cover detached cleanup or any external dispatch.
func (a *CredentialActs) bounded(ctx context.Context) (context.Context, context.CancelFunc) {
	bound := a.timeout
	if bound <= 0 {
		bound = DefaultActTimeout
	}
	return context.WithTimeout(ctx, bound)
}

func (a *CredentialActs) lifetime() time.Duration {
	ttl := a.ttl
	if ttl <= 0 {
		ttl = DefaultActIDTTL
	}
	return ttl
}
