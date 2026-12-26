package secrets

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/iterion-cloud/iterion/pkg/dsl/secrethost"
	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
	"github.com/iterion-cloud/iterion/pkg/internal/mongoutil"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/store"
)

type GenericSecret struct {
	ID           string     `bson:"_id" json:"id"`
	TenantID     string     `bson:"tenant_id" json:"tenant_id"`
	ScopeTeamID  string     `bson:"scope_team" json:"scope_team_id"`
	ScopeUserID  string     `bson:"scope_user,omitempty" json:"scope_user_id,omitempty"`
	Name         string     `bson:"name" json:"name"`
	Last4        string     `bson:"last4,omitempty" json:"last4,omitempty"`
	SealedSecret []byte     `bson:"sealed_secret" json:"-"`
	CreatedBy    string     `bson:"created_by" json:"created_by"`
	CreatedAt    time.Time  `bson:"created_at" json:"created_at"`
	LastUsedAt   *time.Time `bson:"last_used_at,omitempty" json:"last_used_at,omitempty"`
	Fingerprint  string     `bson:"fingerprint,omitempty" json:"fingerprint,omitempty"`
	// AllowedHosts, when non-empty, pins the egress host allowlist this
	// secret may ever be materialised toward. Entries match exactly
	// (pkg/dsl/secrethost): "github.com" does not permit "api.github.com";
	// "*.example.org" is the explicit opt-in for one subdomain label. A
	// managed forge token is created with its forge hosts here so a prompt-injected bot cannot
	// exfiltrate it off-forge. It is the secret's OWN egress lock: it travels
	// through every resolution tier (buildGenericResolution) and is
	// intersected — never broadened — with any binding/workflow host policy
	// downstream (IntersectHosts / model.effectiveSecretHosts).
	AllowedHosts []string `bson:"allowed_hosts,omitempty" json:"allowed_hosts,omitempty"`
	// Written with the sealed token by the forge minter/refresh worker.
	// A changed plaintext invalidates it even if a writer retains the field.
	ForgeTokenProof *TokenPermissionProof `bson:"forge_token_proof,omitempty" json:"forge_token_proof,omitempty"`
	// RunClone marks a per-run forge token record (RunCloneScopeTeam): the
	// token one run clones and pushes with, minted for that run alone.
	RunClone *RunCloneToken `bson:"run_clone,omitempty" json:"-"`
}

type GenericSecretStore interface {
	Create(ctx context.Context, s GenericSecret) error
	Get(ctx context.Context, id string) (GenericSecret, error)
	// Update replaces the record except for LastUsedAt, owned by MarkUsed.
	Update(ctx context.Context, s GenericSecret) error
	Delete(ctx context.Context, id string) error
	ListByTeam(ctx context.Context, teamID, requestingUserID string) ([]GenericSecret, error)
	ListByUser(ctx context.Context, teamID, userID string) ([]GenericSecret, error)
	// DeleteByScopeUser removes every secret scoped to userID
	// (ScopeUserID), in every team and tenant whatever the context, and
	// answers how many it removed — an account's erasure ends the person's
	// own secrets. Team-wide secrets are never touched: an empty userID,
	// which would name them, is refused.
	DeleteByScopeUser(ctx context.Context, userID string) (int64, error)
	MarkUsed(ctx context.Context, id string, at time.Time) error
}

var (
	ErrGenericSecretNotFound      = errors.New("secrets: generic secret not found")
	ErrGenericSecretTenantMissing = errors.New("secrets: generic secret store called without tenant context")
	// ErrGenericSecretConflict is returned by UpdateIfFingerprint when the
	// stored fingerprint no longer matches the expected one — a concurrent
	// writer landed first. Callers reread and remerge.
	ErrGenericSecretConflict = errors.New("secrets: generic secret was modified concurrently")
)

// ForgeTokenSecretNames are the workflow secret names a run reads its forge
// token by, highest precedence first: the token its clone, its host-side
// pushes and its mid-run rotation authenticate with (pkg/runner). A stored
// secret answering one of them is presented to a forge, so the server judges
// a team secret's name against this list (with every forge.secret a bot of
// the team declares) before it lets a write make a lane present it.
var ForgeTokenSecretNames = []string{"forge_token", "gitlab_token", "github_token"}

type GenericResolution struct {
	Name        string
	SecretID    string
	Plaintext   []byte
	SealedBlob  []byte
	SourceScope string // "user" | "binding" | "team"
	// AllowedHosts is the egress host allowlist of this resolution: the
	// secret's own lock, narrowed by a bot-secret binding's allowed hosts
	// (IntersectHosts; secrethost.DenyAll when they share no host). Empty =
	// no restriction. The publisher threads it onto
	// RunBundle.GenericSecretHosts; the runner's secret guard intersects it
	// with the workflow's declared hosts (model.effectiveSecretHosts) so no
	// layer can broaden another.
	AllowedHosts []string
	// BindingHosts is the bot binding's OWN allowed_hosts, set only on a
	// binding-tier resolution: the admin-set narrowing alone, without the
	// secret's own lock AllowedHosts folds in. A caller that binds the
	// credential from its provenance narrows by it, never widens.
	BindingHosts []string
}

func ResolveGeneric(
	ctx context.Context,
	secretStore GenericSecretStore,
	teamID, userID string,
	names []string,
	sealer Sealer,
	uses UseRecorder,
	logger *iterlog.Logger,
) (map[string]GenericResolution, error) {
	if secretStore == nil {
		return map[string]GenericResolution{}, nil
	}
	if teamID == "" {
		return nil, fmt.Errorf("secrets: team id required for generic secret resolve")
	}
	if len(names) == 0 {
		return map[string]GenericResolution{}, nil
	}
	visible, err := secretStore.ListByTeam(ctx, teamID, userID)
	if err != nil {
		return nil, err
	}
	sort.SliceStable(visible, func(i, j int) bool {
		ai := genericSecretRank(visible[i], userID)
		aj := genericSecretRank(visible[j], userID)
		if ai != aj {
			return ai < aj
		}
		return visible[i].CreatedAt.Before(visible[j].CreatedAt)
	})
	want := make(map[string]bool, len(names))
	for _, name := range names {
		if name = strings.TrimSpace(name); name != "" {
			want[name] = true
		}
	}
	out := make(map[string]GenericResolution, len(want))
	candidates := make(map[string]bool, len(want))
	for _, s := range visible {
		if !want[s.Name] {
			continue
		}
		candidates[s.Name] = true
		if _, exists := out[s.Name]; exists {
			continue
		}
		r, ok := buildGenericResolution(ctx, s, sealer, uses, userID, logger)
		if ok {
			out[s.Name] = r
		}
	}
	// Expected fall-through: a requested name with no stored secret at all.
	// Debug (not warn) — a run may legitimately declare an optional secret the
	// team never configured. Names that HAD a candidate but dropped on unseal
	// are already warned by buildGenericResolution, so don't double-log them.
	for name := range want {
		if _, ok := out[name]; ok || candidates[name] {
			continue
		}
		logger.Debug("secrets: no generic secret named %q visible for team=%s — leaving credential unset", name, teamID)
	}
	return out, nil
}

func genericSecretRank(s GenericSecret, currentUserID string) int {
	if currentUserID != "" && s.ScopeUserID == currentUserID {
		return 0
	}
	if s.ScopeUserID == "" {
		return 1
	}
	return 99
}

func buildGenericResolution(ctx context.Context, s GenericSecret, sealer Sealer, uses UseRecorder, currentUserID string, logger *iterlog.Logger) (GenericResolution, bool) {
	warnEgressLockServesNothing(s, logger)
	scope := "team"
	if currentUserID != "" && s.ScopeUserID == currentUserID {
		scope = "user"
	}
	r := GenericResolution{
		Name:        s.Name,
		SecretID:    s.ID,
		SealedBlob:  s.SealedSecret,
		SourceScope: scope,
		// The secret's own egress lock is the baseline for every tier; a
		// binding/workflow policy can only narrow it further, never broaden it.
		AllowedHosts: append([]string(nil), s.AllowedHosts...),
	}
	if sealer == nil {
		return r, true
	}
	pt, err := UseGenericSecret(ctx, uses, sealer, s)
	if err != nil {
		// Erreurs-explicites: a sealed blob that EXISTS but won't open is an
		// unexpected failure (corrupt store, wrong/rotated master key). Warn —
		// naming the secret's name + id + reason, never the value — so an
		// operator whose credential silently vanished has something to grep.
		logger.Warn("secrets: generic secret %q (id=%s) failed to unseal — credential dropped: %v", s.Name, s.ID, err)
		return GenericResolution{}, false
	}
	r.Plaintext = pt
	return r, true
}

// warnEgressLockServesNothing names, at every resolution of a stored secret,
// an egress lock that no longer serves what it was written for: an entry the
// host rule refuses matches no host, and a lock of github.com alone does not
// reach api.github.com — hosts match exactly (pkg/dsl/secrethost). The value
// still resolves under that lock; the warning makes the narrowing visible.
// A forge connection's managed token regains its hosts on its next token
// write (forge.RewriteManagedSecret).
func warnEgressLockServesNothing(s GenericSecret, logger *iterlog.Logger) {
	for _, h := range s.AllowedHosts {
		if err := secrethost.Validate(secrethost.Canonical(h)); err != nil {
			logger.Warn("secrets: generic secret %q (id=%s) carries the egress host entry %q, which matches no host: %v — rewrite its allowed_hosts", s.Name, s.ID, h, err)
		}
	}
	if len(s.AllowedHosts) == 1 && secrethost.Canonical(s.AllowedHosts[0]) == githubDotCom {
		logger.Warn("secrets: generic secret %q (id=%s) is egress-locked to %q alone: hosts match exactly, so the value does not reach api.github.com — a forge-managed token regains the API hosts on its next token write; add them to any other secret used against the GitHub API", s.Name, s.ID, s.AllowedHosts[0])
	}
}

// githubDotCom is github.com's apex: a lock naming it alone serves git over
// HTTPS, not the API.
const githubDotCom = "github.com"

// SealInto seals value for rec.ID and stamps the three derived fields
// (SealedSecret + Last4 + Fingerprint) onto rec. rec.ID must already be set
// (the AAD binds the ciphertext to it). This owns the seal-and-stamp triple so
// the CLI and every REST surface share one definition instead of hand-copying
// it (a missed field would silently ship a stale last4/fingerprint).
func SealInto(sealer Sealer, rec *GenericSecret, value string) error {
	sealed, err := SealGenericSecret(sealer, rec.ID, []byte(value))
	if err != nil {
		return err
	}
	rec.SealedSecret = sealed
	rec.Last4 = Last4(value)
	rec.Fingerprint = FingerprintSHA256(value)
	// A manually sealed value has no provider-issued permission evidence.
	// Minting paths attach a fresh proof after sealing the returned token.
	rec.ForgeTokenProof = nil
	return nil
}

func SealGenericSecret(sealer Sealer, secretID string, plaintext []byte) ([]byte, error) {
	if sealer == nil {
		return nil, errors.New("secrets: nil sealer")
	}
	return sealer.Seal(plaintext, genericSecretAAD(secretID))
}

// UseGenericSecret opens a stored generic secret for use and records the
// use on the record (last_used_at, through uses). It is the opener every
// production reader goes through; OpenGenericSecret is its raw primitive.
func UseGenericSecret(ctx context.Context, uses UseRecorder, sealer Sealer, gs GenericSecret) ([]byte, error) {
	if err := CheckUseRecorder(uses, CredentialGenericSecret, gs.ID); err != nil {
		return nil, err
	}
	pt, err := OpenGenericSecret(sealer, gs.ID, gs.SealedSecret)
	if err != nil {
		return nil, err
	}
	uses.RecordUse(ctx, CredentialUse{Kind: CredentialGenericSecret, ID: gs.ID, TenantID: gs.TenantID})
	return pt, nil
}

// GenericSecretUseMarker writes a generic secret's last_used_at through st,
// under the record's own tenant. A record deleted since it was read is not an
// error.
func GenericSecretUseMarker(st GenericSecretStore) UseMarker {
	return func(ctx context.Context, use CredentialUse, at time.Time) error {
		err := st.MarkUsed(store.WithTenant(ctx, use.TenantID), use.ID, at)
		if errors.Is(err, ErrGenericSecretNotFound) {
			return nil
		}
		return err
	}
}

// OpenGenericSecret is the raw opener: it records nothing. Production code
// opens through UseGenericSecret (internal/sweep/forgeegress).
func OpenGenericSecret(sealer Sealer, secretID string, sealed []byte) ([]byte, error) {
	if sealer == nil {
		return nil, errors.New("secrets: nil sealer")
	}
	return sealer.Open(sealed, genericSecretAAD(secretID))
}

func genericSecretAAD(secretID string) []byte {
	return []byte("generic_secret:" + secretID)
}

func NewGenericSecretID() string {
	return uuid.NewString()
}

type MemoryGenericSecretStore struct {
	secrets map[string]GenericSecret
}

func NewMemoryGenericSecretStore() *MemoryGenericSecretStore {
	return &MemoryGenericSecretStore{secrets: make(map[string]GenericSecret)}
}

// View publishes writes only after the account transaction succeeds.
// Values are replaced as a whole. No method edits a slice in place.
func (m *MemoryGenericSecretStore) view(ctx context.Context) (*MemoryGenericSecretStore, func()) {
	return credentialtx.View(ctx, credentialtx.SharedMemory(), m, func() *MemoryGenericSecretStore {
		return &MemoryGenericSecretStore{secrets: maps.Clone(m.secrets)}
	}, func(v *MemoryGenericSecretStore) { m.secrets = v.secrets })
}

// stampTenant mirrors the Mongo store's write behaviour: the row's
// TenantID comes from the CONTEXT, not from the caller's struct. Without
// this the memory store cannot express the failure the Mongo one produces
// — a row written under one tenant and read under another — so a whole
// class of tenant-scoping bugs stays invisible to tests that use it
// (measured: the credential-wiring defect of #997 survived every unit
// test precisely here). A ctx with no tenant leaves the caller's value
// untouched, which keeps the many tenant-less fixtures working.
func stampTenant(ctx context.Context, current string) string {
	if t, ok := store.TenantFromContext(ctx); ok {
		return t
	}
	return current
}

// visibleToTenant mirrors the Mongo store's READ filter. A row that was
// never stamped (TenantID empty — a tenant-less fixture) stays visible to
// everyone; a stamped row is visible only under its own tenant.
func visibleToTenant(ctx context.Context, rowTenant string) bool {
	t, ok := store.TenantFromContext(ctx)
	if !ok || rowTenant == "" {
		return true
	}
	return rowTenant == t
}

func (m *MemoryGenericSecretStore) Create(ctx context.Context, s GenericSecret) error {
	m, unlock := m.view(ctx)
	defer unlock()
	s.TenantID = stampTenant(ctx, s.TenantID)
	m.secrets[s.ID] = s
	return nil
}

func (m *MemoryGenericSecretStore) Get(ctx context.Context, id string) (GenericSecret, error) {
	m, unlock := m.view(ctx)
	defer unlock()
	s, ok := m.secrets[id]
	if !ok || !visibleToTenant(ctx, s.TenantID) {
		return GenericSecret{}, ErrGenericSecretNotFound
	}
	return s, nil
}

func (m *MemoryGenericSecretStore) Update(ctx context.Context, s GenericSecret) error {
	m, unlock := m.view(ctx)
	defer unlock()
	cur, ok := m.secrets[s.ID]
	if !ok || !visibleToTenant(ctx, cur.TenantID) {
		return ErrGenericSecretNotFound
	}
	s.TenantID = stampTenant(ctx, cur.TenantID)
	s.LastUsedAt = cur.LastUsedAt
	m.secrets[s.ID] = s
	return nil
}

// ListAllInTeam returns EVERY secret of a team, personal scopes included —
// unlike ListByTeam, which is the resolution view of one user. Callers that
// must reason about NAME COLLISIONS across scopes (a personal secret
// outranks the team one at resolution) need this whole-team view.
func (m *MemoryGenericSecretStore) ListAllInTeam(ctx context.Context, teamID string) ([]GenericSecret, error) {
	m, unlock := m.view(ctx)
	defer unlock()
	var out []GenericSecret
	for _, s := range m.secrets {
		if s.ScopeTeamID == teamID {
			out = append(out, s)
		}
	}
	return out, nil
}

// UpdateIfFingerprint is the CAS write for documents SHARED between writers
// (the forge security-read map is rewritten by every replica's refresh
// worker): the replace only lands when the stored fingerprint still matches
// what the caller read, else ErrGenericSecretConflict.
func (m *MemoryGenericSecretStore) UpdateIfFingerprint(ctx context.Context, s GenericSecret, expected string) error {
	m, unlock := m.view(ctx)
	defer unlock()
	cur, ok := m.secrets[s.ID]
	if !ok || !visibleToTenant(ctx, cur.TenantID) {
		return ErrGenericSecretNotFound
	}
	if cur.Fingerprint != expected {
		return ErrGenericSecretConflict
	}
	s.TenantID = stampTenant(ctx, cur.TenantID)
	s.LastUsedAt = cur.LastUsedAt
	m.secrets[s.ID] = s
	return nil
}

func (m *MemoryGenericSecretStore) Delete(ctx context.Context, id string) error {
	m, unlock := m.view(ctx)
	defer unlock()
	s, ok := m.secrets[id]
	if !ok || !visibleToTenant(ctx, s.TenantID) {
		return ErrGenericSecretNotFound
	}
	delete(m.secrets, id)
	return nil
}

func (m *MemoryGenericSecretStore) DeleteByScopeUser(ctx context.Context, userID string) (int64, error) {
	if userID == "" {
		return 0, errScopeUserRequired
	}
	m, unlock := m.view(ctx)
	defer unlock()
	var n int64
	for id, sec := range m.secrets {
		if sec.ScopeUserID == userID {
			delete(m.secrets, id)
			n++
		}
	}
	return n, nil
}

func (m *MemoryGenericSecretStore) ListByTeam(ctx context.Context, teamID, userID string) ([]GenericSecret, error) {
	m, unlock := m.view(ctx)
	defer unlock()
	var out []GenericSecret
	for _, s := range m.secrets {
		if s.ScopeTeamID != teamID {
			continue
		}
		if s.ScopeUserID != "" && s.ScopeUserID != userID {
			continue
		}
		out = append(out, s)
	}
	return out, nil
}

func (m *MemoryGenericSecretStore) ListByUser(ctx context.Context, teamID, userID string) ([]GenericSecret, error) {
	m, unlock := m.view(ctx)
	defer unlock()
	var out []GenericSecret
	for _, s := range m.secrets {
		if s.ScopeTeamID == teamID && s.ScopeUserID == userID {
			out = append(out, s)
		}
	}
	return out, nil
}

func (m *MemoryGenericSecretStore) MarkUsed(ctx context.Context, id string, at time.Time) error {
	m, unlock := m.view(ctx)
	defer unlock()
	s, ok := m.secrets[id]
	if !ok || !visibleToTenant(ctx, s.TenantID) {
		return ErrGenericSecretNotFound
	}
	t := at
	s.LastUsedAt = &t
	m.secrets[id] = s
	return nil
}

type MongoGenericSecretStore struct {
	coll *mongo.Collection
}

const GenericSecretsCollectionName = "generic_secrets"

func NewMongoGenericSecretStore(db *mongo.Database) *MongoGenericSecretStore {
	return &MongoGenericSecretStore{coll: db.Collection(GenericSecretsCollectionName)}
}

func (s *MongoGenericSecretStore) EnsureSchema(ctx context.Context) error {
	_, err := s.coll.Indexes().CreateMany(ctx, []mongo.IndexModel{
		{Keys: bson.D{{Key: "scope_team", Value: 1}, {Key: "scope_user", Value: 1}, {Key: "name", Value: 1}}, Options: options.Index().SetName("team_user_name")},
		{Keys: bson.D{{Key: "scope_team", Value: 1}, {Key: "name", Value: 1}}, Options: options.Index().SetName("team_name")},
	})
	if err != nil && !mongoutil.IsIndexConflict(err) {
		return fmt.Errorf("secrets: ensure generic_secrets indexes: %w", err)
	}
	return nil
}

func (s *MongoGenericSecretStore) Create(ctx context.Context, rec GenericSecret) error {
	tenantID, ok := store.TenantFromContext(ctx)
	if !ok || tenantID == "" {
		return ErrGenericSecretTenantMissing
	}
	rec.TenantID = tenantID
	if _, err := s.coll.InsertOne(ctx, rec); err != nil {
		return fmt.Errorf("secrets: insert generic secret: %w", err)
	}
	return nil
}

func (s *MongoGenericSecretStore) Get(ctx context.Context, id string) (GenericSecret, error) {
	filter, err := withGenericSecretTenantFilter(ctx, bson.M{"_id": id})
	if err != nil {
		return GenericSecret{}, err
	}
	var rec GenericSecret
	err = s.coll.FindOne(ctx, filter).Decode(&rec)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return GenericSecret{}, ErrGenericSecretNotFound
	}
	if err != nil {
		return GenericSecret{}, fmt.Errorf("secrets: get generic secret: %w", err)
	}
	return rec, nil
}

func (s *MongoGenericSecretStore) Update(ctx context.Context, rec GenericSecret) error {
	tenantID, ok := store.TenantFromContext(ctx)
	if !ok || tenantID == "" {
		return ErrGenericSecretTenantMissing
	}
	rec.TenantID = tenantID
	return mongoutil.ReplaceKeepingLastUsed(ctx, s.coll,
		bson.M{"_id": rec.ID, "tenant_id": tenantID}, rec,
		nil, ErrGenericSecretNotFound, "secrets: update generic secret")
}

// ListAllInTeam returns every secret of a team, personal scopes included
// (see the memory implementation for why callers need the whole-team view).
func (s *MongoGenericSecretStore) ListAllInTeam(ctx context.Context, teamID string) ([]GenericSecret, error) {
	filter, err := withGenericSecretTenantFilter(ctx, bson.M{"scope_team": teamID})
	if err != nil {
		return nil, err
	}
	cur, err := s.coll.Find(ctx, filter, options.Find().SetSort(bson.M{"created_at": 1}))
	if err != nil {
		return nil, fmt.Errorf("secrets: list team generic secrets: %w", err)
	}
	defer cur.Close(ctx)
	var out []GenericSecret
	if err := cur.All(ctx, &out); err != nil {
		return nil, fmt.Errorf("secrets: decode generic secrets: %w", err)
	}
	return out, nil
}

// UpdateIfFingerprint is the CAS variant of Update: the replace lands only
// when the stored fingerprint still matches what the caller read (see the
// memory implementation for the why). A no-match is disambiguated into
// not-found vs conflict with a second lookup.
func (s *MongoGenericSecretStore) UpdateIfFingerprint(ctx context.Context, rec GenericSecret, expected string) error {
	tenantID, ok := store.TenantFromContext(ctx)
	if !ok || tenantID == "" {
		return ErrGenericSecretTenantMissing
	}
	rec.TenantID = tenantID
	err := mongoutil.ReplaceKeepingLastUsed(ctx, s.coll,
		bson.M{"_id": rec.ID, "tenant_id": tenantID, "fingerprint": expected}, rec,
		nil, ErrGenericSecretConflict, "secrets: guarded update generic secret")
	if errors.Is(err, ErrGenericSecretConflict) {
		if _, gerr := s.Get(ctx, rec.ID); errors.Is(gerr, ErrGenericSecretNotFound) {
			return ErrGenericSecretNotFound
		}
	}
	return err
}

func (s *MongoGenericSecretStore) Delete(ctx context.Context, id string) error {
	filter, err := withGenericSecretTenantFilter(ctx, bson.M{"_id": id})
	if err != nil {
		return err
	}
	res, err := s.coll.DeleteOne(ctx, filter)
	if err != nil {
		return fmt.Errorf("secrets: delete generic secret: %w", err)
	}
	if res.DeletedCount == 0 {
		return ErrGenericSecretNotFound
	}
	return nil
}

func (s *MongoGenericSecretStore) ListByTeam(ctx context.Context, teamID, userID string) ([]GenericSecret, error) {
	filter, err := withGenericSecretTenantFilter(ctx, bson.M{
		"scope_team": teamID,
		"$or": []bson.M{
			{"scope_user": bson.M{"$exists": false}},
			{"scope_user": ""},
			{"scope_user": userID},
		},
	})
	if err != nil {
		return nil, err
	}
	cur, err := s.coll.Find(ctx, filter, options.Find().SetSort(bson.M{"created_at": 1}))
	if err != nil {
		return nil, fmt.Errorf("secrets: list generic secrets: %w", err)
	}
	defer cur.Close(ctx)
	var out []GenericSecret
	if err := cur.All(ctx, &out); err != nil {
		return nil, fmt.Errorf("secrets: decode generic secrets: %w", err)
	}
	return out, nil
}

// DeleteByScopeUser filters on scope_user alone: the erasure crosses every
// tenant the person held a secret in.
func (s *MongoGenericSecretStore) DeleteByScopeUser(ctx context.Context, userID string) (int64, error) {
	if userID == "" {
		return 0, errScopeUserRequired
	}
	res, err := s.coll.DeleteMany(ctx, bson.M{"scope_user": userID})
	if err != nil {
		return 0, fmt.Errorf("secrets: delete the generic secrets of user %s: %w", userID, err)
	}
	return res.DeletedCount, nil
}

func (s *MongoGenericSecretStore) ListByUser(ctx context.Context, teamID, userID string) ([]GenericSecret, error) {
	filter, err := withGenericSecretTenantFilter(ctx, bson.M{"scope_team": teamID, "scope_user": userID})
	if err != nil {
		return nil, err
	}
	cur, err := s.coll.Find(ctx, filter, options.Find().SetSort(bson.M{"created_at": 1}))
	if err != nil {
		return nil, fmt.Errorf("secrets: list user generic secrets: %w", err)
	}
	defer cur.Close(ctx)
	var out []GenericSecret
	if err := cur.All(ctx, &out); err != nil {
		return nil, fmt.Errorf("secrets: decode user generic secrets: %w", err)
	}
	return out, nil
}

func (s *MongoGenericSecretStore) MarkUsed(ctx context.Context, id string, at time.Time) error {
	filter, err := withGenericSecretTenantFilter(ctx, bson.M{"_id": id})
	if err != nil {
		return err
	}
	if _, err := s.coll.UpdateOne(ctx, filter, bson.M{"$set": bson.M{"last_used_at": at}}); err != nil {
		return fmt.Errorf("secrets: mark generic secret used: %w", err)
	}
	return nil
}

func withGenericSecretTenantFilter(ctx context.Context, base bson.M) (bson.M, error) {
	tenantID, ok := store.TenantFromContext(ctx)
	if !ok || tenantID == "" {
		return nil, ErrGenericSecretTenantMissing
	}
	out := make(bson.M, len(base)+1)
	for k, v := range base {
		out[k] = v
	}
	out["tenant_id"] = tenantID
	return out, nil
}
