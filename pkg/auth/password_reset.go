package auth

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"time"

	"github.com/google/uuid"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/readpref"

	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
	"github.com/iterion-cloud/iterion/pkg/internal/mongoutil"
	"github.com/iterion-cloud/iterion/pkg/mail"
)

// ResetTokenPrefix marks an iterion password-reset token (one-shot,
// short-lived; emailed to the account address).
const ResetTokenPrefix = "iar_"

// ResetTokenTTL bounds how long a reset link stays valid.
const ResetTokenTTL = 60 * time.Minute

// PasswordReset is one pending reset at rest. The plaintext token
// travels only in the email; only the hash is persisted.
type PasswordReset struct {
	ID     string `bson:"_id"`
	UserID string `bson:"user_id"`
	// Email is the address the link was sent to: a reset redeems only while
	// the account still has it. Empty on a reset minted before the field
	// existed.
	Email      string     `bson:"email,omitempty"`
	TokenHash  string     `bson:"token_hash"`
	CreatedAt  time.Time  `bson:"created_at"`
	ExpiresAt  time.Time  `bson:"expires_at"`
	ConsumedAt *time.Time `bson:"consumed_at,omitempty"`
}

// ErrPasswordManaged prevents a change the next boot would undo.
var ErrPasswordManaged = errors.New("auth: password managed by the deployment; ask the operator to rotate it in the deployment configuration and restart the servers")

// PasswordManaged reports whether boot reconciles this account's password.
func (s *Service) PasswordManaged(email string) bool {
	return s != nil && s.bootstrapAdminPassword != "" && s.declaredBootstrapEmail(email)
}

// ErrResetNotFound is the store's generic miss (callers collapse it
// into ErrInvalidCredentials — a reset token is a credential).
var ErrResetNotFound = errors.New("auth: reset token not found")

// PasswordResetStore persists pending resets. Mongo in production;
// memory for tests/local. Keep semantics in lock-step.
type PasswordResetStore interface {
	Create(ctx context.Context, p PasswordReset) error
	GetByTokenHash(ctx context.Context, hash string) (PasswordReset, error)
	// Consume atomically marks the reset used; ok=false when it was
	// already consumed (replay).
	Consume(ctx context.Context, id string, at time.Time) (bool, error)
	// Release gives a consumed reset back — only the consumption stamped at
	// at, so a later one is never undone: a confirm that claimed the link
	// and then could not complete leaves it usable.
	Release(ctx context.Context, id string, at time.Time) error
	// DeleteByUser removes every reset of the account, spent or not, and
	// answers how many: a change of the address the links were sent to ends
	// them.
	DeleteByUser(ctx context.Context, userID string) (int64, error)
}

// ---- Mongo store ----

const resetsCollectionName = "password_resets"

type MongoPasswordResetStore struct{ coll *mongo.Collection }

func NewMongoPasswordResetStore(db *mongo.Database) *MongoPasswordResetStore {
	return &MongoPasswordResetStore{coll: db.Collection(resetsCollectionName, options.Collection().SetReadPreference(readpref.Primary()))}
}

func (s *MongoPasswordResetStore) EnsureSchema(ctx context.Context) error {
	if _, err := s.coll.Indexes().CreateMany(ctx, []mongo.IndexModel{
		{Keys: bson.D{{Key: "token_hash", Value: 1}}, Options: options.Index().SetUnique(true).SetName("token_hash_unique")},
		{Keys: bson.D{{Key: "expires_at", Value: 1}}, Options: options.Index().SetName("resets_ttl").SetExpireAfterSeconds(0)},
	}); err != nil && !mongoutil.IsIndexConflict(err) {
		return fmt.Errorf("auth: ensure password_resets indexes: %w", err)
	}
	return nil
}

func (s *MongoPasswordResetStore) Create(ctx context.Context, p PasswordReset) error {
	if _, err := s.coll.InsertOne(ctx, p); err != nil {
		return fmt.Errorf("auth: insert reset: %w", err)
	}
	return nil
}

func (s *MongoPasswordResetStore) GetByTokenHash(ctx context.Context, hash string) (PasswordReset, error) {
	return mongoutil.FindOne[PasswordReset](ctx, s.coll, bson.M{"token_hash": hash}, ErrResetNotFound, "auth: get reset")
}

func (s *MongoPasswordResetStore) Release(ctx context.Context, id string, at time.Time) error {
	if _, err := s.coll.UpdateOne(ctx,
		bson.M{"_id": id, "consumed_at": at},
		bson.M{"$unset": bson.M{"consumed_at": ""}}); err != nil {
		return fmt.Errorf("auth: release reset: %w", err)
	}
	return nil
}

func (s *MongoPasswordResetStore) DeleteByUser(ctx context.Context, userID string) (int64, error) {
	res, err := s.coll.DeleteMany(ctx, bson.M{"user_id": userID})
	if err != nil {
		return 0, fmt.Errorf("auth: delete the resets of user %s: %w", userID, err)
	}
	return res.DeletedCount, nil
}

func (s *MongoPasswordResetStore) Consume(ctx context.Context, id string, at time.Time) (bool, error) {
	res, err := s.coll.UpdateOne(ctx,
		bson.M{"_id": id, "consumed_at": bson.M{"$exists": false}},
		bson.M{"$set": bson.M{"consumed_at": at}})
	if err != nil {
		return false, fmt.Errorf("auth: consume reset: %w", err)
	}
	return res.ModifiedCount == 1, nil
}

// ---- Memory store ----

type MemoryPasswordResetStore struct {
	coord  *credentialtx.Memory
	byID   map[string]PasswordReset
	byHash map[string]string
}

func NewMemoryPasswordResetStore() *MemoryPasswordResetStore {
	return NewMemoryPasswordResetStoreWithCoordinator(credentialtx.SharedMemory())
}

func NewMemoryPasswordResetStoreWithCoordinator(coord *credentialtx.Memory) *MemoryPasswordResetStore {
	return &MemoryPasswordResetStore{coord: coord, byID: map[string]PasswordReset{}, byHash: map[string]string{}}
}

func (s *MemoryPasswordResetStore) Create(ctx context.Context, p PasswordReset) error {
	s, unlock, err := s.view(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	s.byID[p.ID] = p
	s.byHash[p.TokenHash] = p.ID
	return nil
}

func (s *MemoryPasswordResetStore) GetByTokenHash(ctx context.Context, hash string) (PasswordReset, error) {
	s, unlock, err := s.view(ctx)
	if err != nil {
		return PasswordReset{}, err
	}
	defer unlock()
	id, ok := s.byHash[hash]
	if !ok {
		return PasswordReset{}, ErrResetNotFound
	}
	return s.byID[id], nil
}

func (s *MemoryPasswordResetStore) Release(ctx context.Context, id string, at time.Time) error {
	s, unlock, err := s.view(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	p, ok := s.byID[id]
	if !ok || p.ConsumedAt == nil || !p.ConsumedAt.Equal(at) {
		return nil
	}
	p.ConsumedAt = nil
	s.byID[id] = p
	return nil
}

func (s *MemoryPasswordResetStore) DeleteByUser(ctx context.Context, userID string) (int64, error) {
	s, unlock, err := s.view(ctx)
	if err != nil {
		return 0, err
	}
	defer unlock()
	var n int64
	for id, p := range s.byID {
		if p.UserID == userID {
			delete(s.byID, id)
			delete(s.byHash, p.TokenHash)
			n++
		}
	}
	return n, nil
}

func (s *MemoryPasswordResetStore) Consume(ctx context.Context, id string, at time.Time) (bool, error) {
	s, unlock, err := s.view(ctx)
	if err != nil {
		return false, err
	}
	defer unlock()
	p, ok := s.byID[id]
	if !ok || p.ConsumedAt != nil {
		return false, nil
	}
	at2 := at
	p.ConsumedAt = &at2
	s.byID[id] = p
	return true, nil
}

// ---- Service methods ----

// RequestPasswordReset mints a one-shot reset token and emails the
// link. ALWAYS returns nil — account enumeration via this endpoint
// must be impossible. Unknown emails are silent even server-side
// (logging them would let an attacker flood the logs with arbitrary
// PII); disabled accounts and store failures are logged server-side
// only. No-op (logged) when the reset store or mailer isn't wired.
func (s *Service) RequestPasswordReset(ctx context.Context, email string) error {
	if s.resets == nil || s.mailer == nil {
		s.logf("auth: password reset requested but store/mailer not wired")
		return nil
	}
	norm := identity.NormalizeEmail(email)
	u, err := s.store.GetUserByEmail(ctx, norm)
	if err != nil {
		// Anti-enumeration: an unknown email must be indistinguishable from
		// success at the API — always nil. Server-side logs stay honest:
		// a store outage is an error, only a genuine miss is silent.
		if !errors.Is(err, identity.ErrNotFound) && !errors.Is(err, context.Canceled) {
			s.logf("auth: reset lookup for %s failed: %v", norm, err)
		}
		return nil
	}
	if s.PasswordManaged(u.Email) {
		return nil
	}
	if u.Status.SignInRefused() {
		s.logf("auth: reset requested for %s account %s", u.Status, u.ID)
		return nil
	}
	tok, _, err := GenerateRandomToken(32)
	if err != nil {
		s.logf("auth: reset token mint: %v", err)
		return nil
	}
	plaintext := ResetTokenPrefix + tok
	now := s.now().UTC()
	rec := PasswordReset{
		ID:        uuid.NewString(),
		UserID:    u.ID,
		Email:     u.Email,
		TokenHash: HashRefreshToken(plaintext),
		CreatedAt: now,
		ExpiresAt: now.Add(ResetTokenTTL),
	}
	if s.RecordsEnabled() {
		// Serialize this insert with address changes and the erasure mark.
		// A request admitted before the terminal scrub must never recreate
		// the former address after that scrub.
		acts := s.records.acts
		err = credentialtx.Retry(ctx, acts.timeout, func(attempt context.Context) error {
			return acts.runner.Run(attempt, func(tx context.Context) error {
				live, err := s.store.WriteCredential(tx, u.ID, identity.CredentialWrite{})
				if err != nil {
					return err
				}
				if live.Status.SignInRefused() || live.Email != rec.Email {
					return ErrInvalidCredentials
				}
				return s.resets.Create(tx, rec)
			})
		})
	} else {
		err = s.resets.Create(ctx, rec)
	}
	if err != nil {
		s.logf("auth: persist reset: %v", err)
		return nil
	}
	msg := mail.RenderPasswordReset(u.Email, mail.ResetData{
		ResetURL:       s.publicURL + "/auth/reset?token=" + plaintext,
		ExpiresMinutes: int(ResetTokenTTL.Minutes()),
	})
	if err := s.mailer.Send(ctx, msg); err != nil {
		s.logf("auth: send reset email to %s: %v", u.Email, err)
	}
	return nil
}

// ConfirmPasswordReset redeems a one-shot token: revokes every live
// session, sets the new password, and issues a fresh login. It holds the
// account's credential-change claim throughout (claimCredentialChange), and
// claims the link itself before anything is revoked: a second submission of
// the same link finds it claimed and revokes nothing. A revocation that
// fails before the commit is answered as the failure it is and gives the
// link back, the password left as it was (the sessions may already have
// ended); the commit is followed by a second revocation and the new session
// (openSessionAfterChange), and a failure there is ErrPasswordChangedSignIn:
// the password is reset and the link spent. A commit that failed with
// anything but its precondition's refusal may have landed: the second
// revocation runs anyway and the link stays spent (commitUnconfirmed).
func (s *Service) ConfirmPasswordReset(ctx context.Context, token, newPassword, userAgent, ip string) (LoginResult, error) {
	if s.resets == nil {
		return LoginResult{}, refused(ErrInvalidCredentials, ReasonResetUnavailable)
	}
	if len(newPassword) < MinPasswordLen {
		return LoginResult{}, ErrPasswordWeak
	}
	rec, err := s.resets.GetByTokenHash(ctx, HashRefreshToken(token))
	if errors.Is(err, ErrResetNotFound) {
		return LoginResult{}, refused(ErrInvalidCredentials, ReasonResetTokenInvalid)
	}
	if err != nil {
		return LoginResult{}, fmt.Errorf("auth: read the reset record: %w", err)
	}
	if s.records != nil {
		return s.runPasswordAct(ctx, passwordAct{kind: mailPassword, user: rec.UserID, reset: rec, next: newPassword, userAgent: userAgent, ip: ip})
	}
	// Millisecond precision, the store's: Release matches the stamp exactly.
	now := s.now().UTC().Truncate(time.Millisecond)
	if now.After(rec.ExpiresAt) || rec.ConsumedAt != nil {
		// A spent link refuses here, before anything below: a replay of an
		// old link must not sign the account out everywhere.
		return LoginResult{}, refused(ErrInvalidCredentials, ReasonResetTokenInvalid)
	}
	// Every read runs before the link is claimed: a read that fails is
	// answered as the failure it is and leaves the link usable.
	u, err := s.store.GetUser(ctx, rec.UserID)
	if errors.Is(err, identity.ErrNotFound) {
		return LoginResult{}, refused(ErrInvalidCredentials, ReasonUnknownAccount)
	}
	if err == nil {
		switch {
		case u.Status == identity.UserStatusErased:
			return LoginResult{}, refused(ErrInvalidCredentials, ReasonErased)
		case u.Status.SignInRefused():
			return LoginResult{}, refused(ErrInvalidCredentials, ReasonDisabled)
		case rec.Email != "" && u.Email != identity.NormalizeEmail(rec.Email):
			// The link went to an address the account has left: its holder
			// no longer proves the account's mailbox. Refused before anything
			// is claimed or revoked.
			return LoginResult{}, refused(ErrInvalidCredentials, ReasonResetTokenInvalid)
		}
	}
	if err != nil {
		return LoginResult{}, fmt.Errorf("auth: read the account of reset %s: %w", rec.ID, err)
	}
	if s.PasswordManaged(u.Email) {
		return LoginResult{}, ErrPasswordManaged
	}
	hash, err := s.passwords.Hash(ctx, u.ID, newPassword)
	if err != nil {
		return LoginResult{}, err
	}
	ctx, release, err := s.claimCredentialChange(ctx, u.ID)
	if err != nil {
		return LoginResult{}, err
	}
	defer release()
	lc, err := s.prepareLogin(ctx, u, "")
	if err != nil {
		return LoginResult{}, err
	}
	ok, err := s.resets.Consume(ctx, rec.ID, now)
	if err != nil {
		return LoginResult{}, fmt.Errorf("auth: consume reset %s: %w", rec.ID, err)
	}
	if !ok {
		// Another redemption of the same link claimed it first.
		return LoginResult{}, refused(ErrInvalidCredentials, ReasonResetTokenInvalid)
	}
	// A reset means the old credential may be compromised: every live
	// session ends before the new password lands.
	if _, err := s.revokeAccount(ctx, u.ID); err != nil {
		s.releaseReset(ctx, rec.ID, now)
		return LoginResult{}, err
	}
	active := identity.UserStatusActive
	// The redemption owns the credential, the status it unblocks and the
	// lockout — under the precondition that a deactivation committed since
	// the check above wins: a token minted while the account was open must
	// not reactivate one an admin has closed since, nor hand out a session
	// for it. The refusal stays opaque, like the disabled check above.
	patch := identity.UserPatch{
		PasswordHash: &hash,
		Status:       &active,
		Lockout:      &identity.UserLockout{},
		LastLoginAt:  &now,
		IfNotStatus:  identity.SignInRefusingStatuses(),
	}
	if rec.Email != "" {
		// ...and an address change committed since the check above wins too.
		patch.IfEmail = &rec.Email
	}
	u, err = s.store.PatchUser(ctx, u.ID, patch)
	if errors.Is(err, identity.ErrUserStatusChanged) {
		return LoginResult{}, refused(ErrInvalidCredentials, ReasonDisabled)
	}
	if errors.Is(err, identity.ErrUserEmailChanged) {
		return LoginResult{}, refused(ErrInvalidCredentials, ReasonResetTokenInvalid)
	}
	if err != nil {
		return LoginResult{}, s.commitUnconfirmed(ctx, rec.UserID, err)
	}
	return s.openSessionAfterChange(ctx, lc, u, userAgent, ip)
}

// releaseReset gives a claimed reset link back after its confirm failed
// before its commit was sent. A release that fails is logged: the link
// stays spent, and the account's owner requests another one.
func (s *Service) releaseReset(ctx context.Context, id string, at time.Time) {
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sessionOpTimeout)
	defer cancel()
	if err := s.resets.Release(rctx, id, at); err != nil && s.logger != nil {
		s.logger.Error("auth: give back reset %s after its confirm failed: %v (the link stays spent)", id, err)
	}
}

// ChangePassword is the authenticated self-service rotation: verify the
// current password, revoke every session of the account, set the new
// password, and re-issue a login so the caller's session continues
// seamlessly. It holds the account's credential-change claim throughout
// (claimCredentialChange): a twin of the request waits, then finds the
// password it verified replaced. The revocation runs before the new password
// is committed: one that fails is answered as the failure it is and leaves
// the password as it was (the sessions may already have ended). The commit
// is followed by a second revocation and the new session
// (openSessionAfterChange); a failure there is ErrPasswordChangedSignIn.
// Personal access tokens are kept: a password change is no compromise
// response (RevokeUserSessions and the PAT revocation of "sign out
// everywhere" are).
func (s *Service) ChangePassword(ctx context.Context, userID, currentPassword, newPassword, userAgent, ip string) (LoginResult, error) {
	if len(newPassword) < MinPasswordLen {
		return LoginResult{}, ErrPasswordWeak
	}
	if s.records != nil {
		return s.runPasswordAct(ctx, passwordAct{kind: sessionPassword, user: userID, current: currentPassword, next: newPassword, userAgent: userAgent, ip: ip})
	}
	u, err := s.store.GetUser(ctx, userID)
	if errors.Is(err, identity.ErrNotFound) {
		return LoginResult{}, s.refuseProof(ctx, currentPassword, refused(ErrInvalidCredentials, ReasonUnknownAccount))
	}
	if err == nil && u.Status != identity.UserStatusActive {
		return LoginResult{}, s.refuseProof(ctx, currentPassword, refused(ErrInvalidCredentials, ReasonWrongStatus))
	}
	if err != nil {
		return LoginResult{}, fmt.Errorf("auth: read user %s: %w", userID, err)
	}
	if err := s.provePassword(ctx, u, currentPassword); err != nil {
		return LoginResult{}, err
	}
	if s.PasswordManaged(u.Email) {
		return LoginResult{}, ErrPasswordManaged
	}
	hash, err := s.passwords.Hash(ctx, u.ID, newPassword)
	if err != nil {
		return LoginResult{}, err
	}
	ctx, release, err := s.claimCredentialChange(ctx, u.ID)
	if err != nil {
		return LoginResult{}, err
	}
	defer release()
	verified := u.PasswordHash
	if u, err = s.store.GetUser(ctx, userID); err != nil {
		return LoginResult{}, fmt.Errorf("auth: read user %s: %w", userID, err)
	}
	if u.Status != identity.UserStatusActive {
		return LoginResult{}, refused(ErrInvalidCredentials, ReasonCredentialReplaced)
	}
	if verified, err = s.stillProven(ctx, u, currentPassword, verified); err != nil {
		return LoginResult{}, err
	}
	// The session's reads run before the change commits: a read that fails
	// then leaves the password and every session as they were.
	lc, err := s.prepareLogin(ctx, u, "")
	if err != nil {
		return LoginResult{}, err
	}
	if _, err := s.revokeAccount(ctx, u.ID); err != nil {
		return LoginResult{}, err
	}
	// The rotation owns the credential alone, under the precondition that
	// REPRODUCES the checks above: the row must still be active — the new
	// password must not land on a closed account, nor over an admin password
	// reset committed since, whose temporary password is already on its way
	// to the account's owner out of band — and still hold the password this
	// request verified.
	commitAt := s.now().UTC()
	u, err = s.store.PatchUser(ctx, u.ID, identity.UserPatch{
		PasswordHash: &hash,
		// The proof verified: the brute-force counter it fed clears, the
		// way a verified login clears it.
		Lockout:        &identity.UserLockout{},
		IfNotStatus:    append(identity.SignInRefusingStatuses(), identity.UserStatusPendingPasswordChange),
		IfPasswordHash: &verified,
		// A lock landed while the current password was being checked
		// stands: the change does not clear it.
		IfNotLockedAt: &commitAt,
	})
	if errors.Is(err, identity.ErrUserPasswordChanged) {
		return LoginResult{}, refused(ErrInvalidCredentials, ReasonCredentialReplaced)
	}
	if errors.Is(err, identity.ErrUserLocked) {
		return LoginResult{}, refused(ErrInvalidCredentials, ReasonLocked)
	}
	if errors.Is(err, identity.ErrUserStatusChanged) {
		return LoginResult{}, refused(ErrInvalidCredentials, ReasonWrongStatus)
	}
	if err != nil {
		return LoginResult{}, s.commitUnconfirmed(ctx, userID, err)
	}
	return s.openSessionAfterChange(ctx, lc, u, userAgent, ip)
}

// ResetPasswordByAdmin replaces the account's password with hash — a
// temporary one an administrator hands to its owner out of band — and marks
// the account pending_password_change, under the account's credential-change
// claim: every session ends before the commit, and again after it, so a
// sign-in with the old password during the reset is covered; personal access
// tokens are kept and refused while the account is pending. A refusal of the
// commit (the account disabled meanwhile) is identity.ErrUserStatusChanged;
// a commit that failed otherwise may have landed, and the revocation after it
// runs anyway (commitUnconfirmed). A revocation that fails before the commit
// is returned, nothing committed; one that fails after it is logged — the
// temporary password is set, and the pending status already refuses every
// session's refresh and derivation.
func (s *Service) ResetPasswordByAdmin(ctx context.Context, userID, hash string) (identity.User, error) {
	if s.bootstrapAdminPassword != "" {
		target, err := s.store.GetUser(ctx, userID)
		if err != nil {
			return identity.User{}, err
		}
		if s.PasswordManaged(target.Email) {
			return identity.User{}, ErrPasswordManaged
		}
	}
	ctx, release, err := s.claimCredentialChange(ctx, userID)
	if err != nil {
		return identity.User{}, err
	}
	defer release()
	if _, err := s.revokeAccount(ctx, userID); err != nil {
		return identity.User{}, err
	}
	pending := identity.UserStatusPendingPasswordChange
	u, err := s.store.PatchUser(ctx, userID, identity.UserPatch{
		PasswordHash: &hash,
		Status:       &pending,
		// Every write that installs a new password clears the brute-force
		// lockout: the temporary password is usable at once.
		Lockout:     &identity.UserLockout{},
		IfNotStatus: identity.SignInRefusingStatuses(),
	})
	if errors.Is(err, identity.ErrUserStatusChanged) {
		return identity.User{}, err
	}
	if err != nil {
		return identity.User{}, s.commitUnconfirmed(ctx, userID, err)
	}
	if _, err := s.revokeAccount(ctx, userID); err != nil && s.logger != nil {
		s.logger.Error("auth: the temporary password of user %s is set, but the revocation after it failed: %v", userID, err)
	}
	return u, nil
}

// stillProven answers the hash a credential change commits under, re-read
// as u after its proof verified the hash verified. The stored hash may
// have moved meanwhile: another replica's sign-in rewrote it for the same
// password. The same password verified against the new value carries the
// change on, under the new value — the proof already counted, so a
// mismatch here feeds no lockout — and any other value is a credential
// replaced meanwhile (ReasonCredentialReplaced). A transient failure of
// that verification is returned as it is.
func (s *Service) stillProven(ctx context.Context, u identity.User, password, verified string) (string, error) {
	if u.PasswordHash == verified {
		return verified, nil
	}
	ok, _, err := s.passwords.Verify(ctx, u.ID, password, u.PasswordHash)
	switch {
	case err != nil && !errors.Is(err, errPasswordMismatch) && !errors.Is(err, ErrInvalidPasswordHash) && !errors.Is(err, ErrPasswordKeyUnavailable):
		return "", err
	case err != nil || !ok:
		return "", refused(ErrInvalidCredentials, ReasonCredentialReplaced)
	}
	return u.PasswordHash, nil
}

// refuseProof answers refusal to a password proof after the work of every
// refusal (PasswordHasher.Refuse), or the transient failure that work met.
func (s *Service) refuseProof(ctx context.Context, password string, refusal error) error {
	if err := s.passwords.Refuse(ctx, password); err != nil {
		return err
	}
	return refusal
}

// provePassword checks password as the proof of authority of a route acting
// on account u, the login's proof's twin: it is refused while the account is
// locked, a wrong one feeds the same brute-force counter the sign-in reads,
// and a right one is decided by claimProof before the route goes on — a
// lock landed meanwhile refuses it. The refusals are ErrInvalidCredentials,
// annotated with their reason.
func (s *Service) provePassword(ctx context.Context, u identity.User, password string) error {
	if passwordProofLocked(s.now(), u) {
		if err := s.passwords.Refuse(ctx, password); err != nil {
			return err
		}
		return refused(ErrInvalidCredentials, ReasonLocked)
	}
	// The failure counts as soon as the comparison failed (Login's rule).
	v, err := s.passwords.verify(ctx, u.ID, password, u.PasswordHash, func() { s.countPasswordProofFailure(ctx, u) })
	if err != nil {
		return s.proofFailure(ctx, u.ID, password, err)
	}
	if !v.ok {
		return refused(ErrInvalidCredentials, ReasonBadPassword)
	}
	_, err = s.claimProof(ctx, u, password, v)
	if errors.Is(err, identity.ErrUserStatusChanged) {
		return refused(ErrInvalidCredentials, ReasonWrongStatus)
	}
	return err
}

// logf logs through the service logger when one is wired.
func (s *Service) logf(format string, args ...any) {
	if s.logger != nil {
		s.logger.Warn(format, args...)
	}
}

func (m *MemoryPasswordResetStore) view(ctx context.Context) (*MemoryPasswordResetStore, func(), error) {
	return credentialtx.ViewContext(ctx, m.coord, m, m.clone, m.publish)
}
func (m *MemoryPasswordResetStore) clone() *MemoryPasswordResetStore {
	v := *m
	v.byID = maps.Clone(m.byID)
	v.byHash = maps.Clone(m.byHash)
	return &v
}
func (m *MemoryPasswordResetStore) publish(v *MemoryPasswordResetStore) {
	m.byID = v.byID
	m.byHash = v.byHash
}
