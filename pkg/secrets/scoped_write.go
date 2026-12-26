package secrets

import (
	"context"
	"errors"
	"reflect"

	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// StoredWrite edits one tenant's keys and generic credentials inside the
// standing transaction. Never retain this view after the callback returns.
type StoredWrite struct {
	ctx     context.Context
	keys    ApiKeyStore
	generic GenericSecretStore
	tenant  string
	owner   string
}

var ErrStoredWrite = errors.New("credential write outside tenant transaction")

func InStoredWrite(ctx context.Context, keys ApiKeyStore, generic GenericSecretStore, tenant, owner string, fn func(StoredWrite) error) error {
	if !credentialtx.InTransaction(ctx) || tenant == "" {
		return ErrStoredWrite
	}
	return fn(StoredWrite{store.WithTenant(ctx, tenant), keys, generic, tenant, owner})
}

func (w StoredWrite) Context() context.Context {
	if w.ctx == nil || !credentialtx.InTransaction(w.ctx) {
		panic("inactive credential write")
	}
	return w.ctx
}

func (w StoredWrite) owns(tenant, team, owner string) bool {
	return (tenant == "" || tenant == w.tenant) && team == w.tenant && owner == w.owner
}

// Create and promotion clear previous defaults atomically. A rename of an
// existing default must never demote another writer's choice.
func (w StoredWrite) CreateKey(k ApiKey) error {
	if !w.owns(k.TenantID, k.ScopeTeamID, k.ScopeUserID) {
		return ErrStoredWrite
	}
	if err := w.keys.Create(w.Context(), k); err != nil {
		return err
	}
	if k.IsDefault {
		return w.keys.ClearDefault(w.Context(), w.tenant, w.owner, k.Provider, k.ID)
	}
	return nil
}

// Check the same record that the handler used for the provider, ownership,
// derivation decision and sealing. Only last_used_at is telemetry.
func (w StoredWrite) checkKey(before ApiKey, patch *ApiKeyPatch) error {
	current, err := w.keys.Get(w.Context(), before.ID)
	if err != nil {
		return err
	}
	before.LastUsedAt = current.LastUsedAt
	if patch != nil && patch.Secret == nil && patch.BaseURL == nil {
		// A metadata-only patch never re-seals a value. A concurrent
		// gateway move may stand alongside the rename.
		before.BaseURL, before.SealedSecret = current.BaseURL, current.SealedSecret
		before.Last4, before.Fingerprint = current.Last4, current.Fingerprint
	}
	if !w.owns(current.TenantID, current.ScopeTeamID, current.ScopeUserID) || !reflect.DeepEqual(before, current) {
		return ErrApiKeyChanged
	}
	return nil
}

func (w StoredWrite) PatchKey(before ApiKey, patch ApiKeyPatch) (ApiKey, error) {
	if err := w.checkKey(before, &patch); err != nil {
		return ApiKey{}, err
	}
	after, err := w.keys.Patch(w.Context(), before.ID, patch)
	if err == nil && patch.IsDefault != nil && *patch.IsDefault && after.IsDefault {
		err = w.keys.ClearDefault(w.Context(), w.tenant, w.owner, after.Provider, after.ID)
	}
	return after, err
}

func (w StoredWrite) DeleteKey(before ApiKey) error {
	if err := w.checkKey(before, nil); err != nil {
		return err
	}
	return w.keys.Delete(w.Context(), before.ID)
}

func (w StoredWrite) CreateGeneric(rec GenericSecret) error {
	if !w.owns(rec.TenantID, rec.ScopeTeamID, rec.ScopeUserID) {
		return ErrStoredWrite
	}
	return w.generic.Create(w.Context(), rec)
}

func (w StoredWrite) checkGeneric(before GenericSecret) (GenericSecret, error) {
	current, err := w.generic.Get(w.Context(), before.ID)
	if err != nil {
		return GenericSecret{}, err
	}
	before.LastUsedAt = current.LastUsedAt
	if !w.owns(current.TenantID, current.ScopeTeamID, current.ScopeUserID) || !reflect.DeepEqual(before, current) {
		return GenericSecret{}, ErrGenericSecretConflict
	}
	return current, nil
}

func (w StoredWrite) UpdateGeneric(before, after GenericSecret) error {
	if before.ID != after.ID || !w.owns(after.TenantID, after.ScopeTeamID, after.ScopeUserID) {
		return ErrStoredWrite
	}
	current, err := w.checkGeneric(before)
	if err != nil {
		return err
	}
	after.LastUsedAt = current.LastUsedAt
	return w.generic.Update(w.Context(), after)
}

func (w StoredWrite) DeleteGeneric(before GenericSecret) error {
	if _, err := w.checkGeneric(before); err != nil {
		return err
	}
	return w.generic.Delete(w.Context(), before.ID)
}
