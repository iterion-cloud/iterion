package forge

import (
	"context"
	"errors"
	"fmt"

	"github.com/iterion-cloud/iterion/pkg/auth"
)

// ProvisionPhase separates the durable reservation from the one activation
// that can publish an integration and consume an approval. Only storage work
// runs in a retryable transaction.
type ProvisionPhase uint8

const (
	ReserveHook ProvisionPhase = iota
	PrepareHook
	ActivateHook
	NarrowRuntime
)

// ProvisionAuthority is the standing writer of an authenticated request.
// Check and Write must match the exact connection and epoch. The avatar
// callback may use only the fresh bot's original client, after activation.
type ProvisionAuthority interface {
	Check(context.Context, Connection, RepoIntegration) error
	Write(context.Context, Connection, RepoIntegration, ProvisionPhase, func(context.Context) error) error
	Avatar(context.Context, Connection, RepoIntegration, func(context.Context) error) error
	RevokeRuntime(context.Context, Connection, string) error
}

type provisionGuard struct{ authority ProvisionAuthority }

func (g provisionGuard) check(ctx context.Context, conn Connection, ri RepoIntegration) error {
	if g.authority == nil {
		return nil
	}
	return g.authority.Check(ctx, conn, ri)
}

func (g provisionGuard) write(ctx context.Context, conn Connection, ri RepoIntegration, phase ProvisionPhase, write func(context.Context) error) error {
	if g.authority == nil {
		return write(ctx)
	}
	return g.authority.Write(ctx, conn, ri, phase, write)
}

// ProvisionAuthorized keeps the same actor across both halves of a hook
// change, including the branch that updates only local projections.
func (o *Orchestrator) ProvisionAuthorized(ctx context.Context, req ProvisionRequest, a ProvisionAuthority) (ProvisionResult, error) {
	if a == nil {
		return ProvisionResult{}, auth.ErrNotDerivable
	}
	return o.provision(ctx, req, provisionGuard{a})
}

func (o *Orchestrator) applyProjectAvatar(ctx context.Context, guard provisionGuard, conn Connection, ri RepoIntegration, minted *projectBotMint) error {
	if minted == nil || minted.setter == nil || len(o.BotAvatar) == 0 {
		return nil
	}
	send := func(call context.Context) error {
		_, err := minted.setter.SetAvatar(call, o.BotAvatar)
		return err
	}
	if guard.authority != nil {
		return guard.authority.Avatar(ctx, conn, ri, send)
	}
	pb := *minted.bot
	now := o.clock()
	if err := send(ctx); err != nil {
		pb.AvatarError = "avatar upload failed"
	} else {
		pb.AvatarAppliedAt = &now
	}
	return o.Integrations.RecordProjectBot(ctx, ri.ID, ri.ManagedSecretID, pb.TokenID, &pb, now)
}

// Undo only this pending reservation. A confirmed successor owns its own
// hook and credential, even if a timed-out request used the same URL.
// Providers have no conditional hook writes (ADR-138). The lease is held
// during this repair, and the integration CAS protects the local snapshots.
func (o *Orchestrator) undoLostProvision(ctx context.Context, conn Connection, admin Admin, existing, reserved RepoIntegration, minted *projectBotMint, written configWrite, hookID string, spec HookSpec, cause error) error {
	if errors.Is(cause, auth.ErrCredentialNotDurable) {
		// The activation may have committed. Never tear down that epoch.
		return cause
	}
	repair, cancel := repairContext(ctx)
	defer cancel()
	live, err := o.Integrations.GetProvision(repair, reserved.ID)
	if err != nil {
		return errors.Join(cause, err)
	}
	if live.Version != reserved.Version || !live.ProvisionPending || live.Retired {
		return cause
	}
	// The reversible mutation is either a change to the active hook, or
	// an independent creation. An uncertain reply can still be located
	// by the immutable URL. Never delete an unrelated hook in this repo.
	repaired := true
	if admin != nil {
		if hookID == "" {
			found, lookupErr := admin.GetHook(repair, reserved.RepoFullName, spec.URL)
			if lookupErr != nil {
				repaired = false
				cause = errors.Join(cause, errors.New("forge: inspect unconfirmed hook on the forge"))
			}
			if found != nil && found.URL == spec.URL {
				hookID = found.ID
			}
		}
		if hookID != "" {
			if hookID == existing.HookID && existing.WebhookID != "" && reserved.CandidateWebhookID == "" {
				before := HookSpec{URL: existing.HookURL, Secret: spec.Secret, Events: ToNativeEvents(conn.Provider, existing.EventsNormalized), Active: true, Version: reserved.Version}
				_, err = admin.UpdateHook(repair, reserved.RepoFullName, hookID, before)
			} else {
				err = admin.DeleteHook(repair, reserved.RepoFullName, hookID)
				if errors.Is(err, ErrHookNotFound) {
					err = nil
				}
			}
			if err != nil {
				repaired = false
				if o.LogWarn != nil {
					o.LogWarn("forge: check hook compensation for integration %s", reserved.ID)
				}
				cause = errors.Join(cause, fmt.Errorf("forge: hook compensation failed for integration %s", reserved.ID))
			}
		}
	}
	if err := o.restoreConfig(repair, written); err != nil {
		cause = errors.Join(cause, err)
	}
	removeBot := minted != nil && live.ProjectBot != nil && live.ManagedSecretID == minted.secret.ID && live.ProjectBot.TokenID == minted.bot.TokenID
	if removeBot {
		live.ManagedSecretID, live.ProjectBot = existing.ManagedSecretID, existing.ProjectBot
	}
	// Retain the immutable candidate for a retry. A previously active
	// epoch can continue with its prior settings after the repair.
	restoreActive := repaired && existing.WebhookID != "" && !existing.ProvisionPending && reserved.CandidateWebhookID == ""
	if restoreActive {
		live.ProvisionPending = false
	}
	if removeBot || restoreActive {
		if err := o.Integrations.Update(repair, live); err != nil {
			return errors.Join(cause, err)
		}
	}
	if removeBot {
		o.undoProjectBot(repair, conn, reserved.RepoFullName, minted.bot, minted.secret.ID)
	}
	return cause
}
