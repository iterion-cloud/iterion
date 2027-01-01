package server

import (
	"context"
	"crypto/sha512"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
	gatewayadmin "github.com/iterion-cloud/iterion/pkg/llmgateway/admin"
	"github.com/iterion-cloud/iterion/pkg/llmgateway/catalog"
	"github.com/iterion-cloud/iterion/pkg/llmgateway/ledger"
	"github.com/iterion-cloud/iterion/pkg/secrets"
)

// provisionGatewayBot receives an authorized, validated request. The catalog
// arbitrates concurrent issuers across replicas. Only the winner ever has the
// plaintext; a retry can acknowledge a matching pair but never finish a half
// write by issuing another key or rotating the existing one.
func (s *Server) provisionGatewayBot(ctx context.Context, team, org, by, requestID, name, bot, repo, model string) (keyID, credentialID string, err error) {
	if team == "" || team == secrets.PlatformTenantID || secrets.IsOrgTierScope(team) || org == "" || by == "" || requestID == "" || name == "" || bot == "" || repo == "" || model == "" {
		return "", "", gatewayadmin.ErrInvalid
	}
	if s.apiKeys == nil || s.sealer == nil || s.cfg.LLMGateway == nil {
		return "", "", errors.New("gateway provisioning requires a gateway and a team credential store")
	}
	base, err := gatewayBaseURLFor(secrets.ProviderOpenAICompatible, s.cfg.LLMGateway.BaseURL())
	if err != nil {
		return "", "", errors.New("gateway provisioning requires a public HTTPS gateway URL")
	}
	a, err := s.cfg.LLMGateway.Admin(ctx)
	if err != nil || a == nil {
		return "", "", errors.New("gateway administration unavailable for provisioning")
	}
	var starter auth.Starter
	standing := s.storedStanding(ctx)
	if standing {
		actor, _ := auth.FromContext(ctx)
		if actor.UserID != by {
			return "", "", auth.ErrNotDerivable
		}
		starter, err = s.storedAction(ctx, actor, storedTarget{team, "", team}, "llm-gateway-provision-bot")
		if err != nil {
			return "", "", err
		}
	}
	n := gatewayadmin.NewKey{Request: requestID, Team: team, Name: name, Bot: bot, Settings: ledger.Settings{Models: []string{model}}}
	k, value, err := a.CreateKey(ctx, n, by)
	repeated := errors.Is(err, gatewayadmin.ErrExists)
	if err != nil && !repeated {
		return "", "", err
	}
	if repeated && (k.ID == "" || k.Org != org || k.Name != name || k.Disabled != nil || k.Revoked != nil || !k.Expires.IsZero()) {
		return "", "", gatewayadmin.ErrExists
	}
	// A UUIDv8 binds the row to this immutable issuance and its exact request,
	// even if someone subsequently edits the row's audience or the key's limits.
	inputs := []string{k.ID, team, org, by, requestID, name, bot, repo, model, base}
	binding, _ := json.Marshal(inputs) // strings only
	id := uuid.NewHash(sha512.New384(), uuid.NameSpaceURL, binding, 8).String()
	row := secrets.ApiKey{ID: id, ScopeTeamID: team, CreatedBy: by, CreatedAt: k.Created, Name: name,
		Provider: secrets.ProviderOpenAICompatible, BaseURL: base, Bots: []string{bot}, Repos: []string{repo}}
	if repeated {
		if err := s.matchGatewayProvision(ctx, a, k, row, model); err != nil {
			return "", "", err
		}
	} else {
		if k.Org != org {
			err = errors.New("gateway team changed organization during provisioning")
		} else {
			err = s.storeGatewayProvision(ctx, row, value, inputs, starter, standing)
		}
		if err != nil {
			// An uncertain commit may already be funding runs. Never revoke it
			// or report a credential id until a retry observes both records.
			if errors.Is(err, credentialtx.ErrNotDurable) {
				return k.ID, "", credentialtx.ErrNotDurable
			}
			cleanup, cancel := context.WithCancel(context.WithoutCancel(ctx))
			defer cancel()
			timer := time.AfterFunc(credentialtx.DefaultTimeout, cancel)
			defer timer.Stop()
			if a.RevokeKey(cleanup, k.ID, by) != nil {
				return k.ID, "", errors.New("gateway credential storage failed and key revocation is unconfirmed")
			}
			return k.ID, "", errors.New("gateway credential storage failed; issued key revoked")
		}
	}
	if standing {
		if _, err := s.authSvc.CheckStarter(ctx, starter); err != nil {
			return "", "", err
		}
	}
	return k.ID, id, nil
}

func (s *Server) storeGatewayProvision(ctx context.Context, row secrets.ApiKey, value string, inputs []string, starter auth.Starter, standing bool) error {
	if err := secrets.ValidateAPIKeyShape(row.Provider, value); err != nil {
		return err
	}
	row.Last4 = secrets.Last4(value)
	row.Fingerprint = secrets.APIKeyFingerprint(row.Provider, value, row.BaseURL)
	sealed, err := secrets.SealAPIKeyFor(s.sealer, row, []byte(value))
	if err != nil {
		return err
	}
	row.SealedSecret = sealed
	write := func(tx context.Context) error {
		return secrets.InStoredWrite(tx, s.apiKeys, s.genericSecrets, row.ScopeTeamID, "", func(w secrets.StoredWrite) error {
			return w.CreateKey(row)
		})
	}
	if !standing {
		return credentialtx.SharedMemory().Run(ctx, write)
	}
	_, err = s.authSvc.WriteStarter(ctx, starter, inputs, func(w auth.Write) error { return write(w.Context()) })
	return err
}

func (s *Server) matchGatewayProvision(ctx context.Context, a *gatewayadmin.Admin, k catalog.Key, want secrets.ApiKey, model string) error {
	ctx = teamTenantCtx(ctx, k.Team)
	row, err := s.apiKeys.Get(ctx, want.ID)
	if errors.Is(err, secrets.ErrApiKeyNotFound) {
		return gatewayadmin.ErrExists
	}
	if err != nil {
		return errors.New("cannot confirm gateway credential storage")
	}
	if row.ID != want.ID || row.TenantID != k.Team || row.ScopeTeamID != k.Team || row.ScopeUserID != "" || row.CreatedBy != want.CreatedBy || row.IsDefault ||
		row.Provider != want.Provider || row.BaseURL != want.BaseURL || row.Name != want.Name || !slices.Equal(row.Bots, want.Bots) || !slices.Equal(row.Repos, want.Repos) {
		return gatewayadmin.ErrExists
	}
	h := ledger.Key(k.ID)
	holders, err := a.Ledger.Holders(ctx, []ledger.HolderID{h})
	if err != nil {
		return err
	}
	if !holders[h].Opened() || len(holders[h].Stops) != 0 || !slices.Equal(holders[h].Models, []string{model}) {
		return gatewayadmin.ErrExists
	}
	// Neither an edited credential nor a rotation (even with overlap) is a
	// receipt for the original request. Compare the actual sealed material.
	plain, err := secrets.UseApiKey(ctx, s.credentialUses(), s.sealer, row)
	if err != nil {
		return errors.New("cannot verify sealed gateway credential")
	}
	defer clear(plain)
	sum, ok := catalog.SecretDigest(string(plain))
	if !ok || len(k.Digests) != 1 || k.Digests[0].Sum != sum || !k.Digests[0].Until.IsZero() {
		return gatewayadmin.ErrExists
	}
	return nil
}
