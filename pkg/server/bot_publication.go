package server

import (
	"context"
	"crypto/sha512"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/botregistry"
	"github.com/iterion-cloud/iterion/pkg/botsource"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// The intent describes the decoded request, including the version and
// identity supplied by its author. A retry may find a newer row or no row
// at all. Never put source, a prompt or a credential in an act or challenge.
type botSourceIntent struct {
	tenant, slug, operation, digest string
}

func (i botSourceIntent) inputs(changes bool) []string {
	branch := "content"
	if changes {
		branch = "credentials"
	}
	return []string{branch, i.digest}
}

func (i botSourceIntent) action(changes bool) mfa.Action {
	a := mfa.Action{Operation: i.operation, Target: i.slug}
	switch {
	case botsource.IsPlatform(i.tenant):
		a.Scope, a.Category = mfa.PlatformScope(), mfa.Platform
	default:
		a.Scope, a.Grant = mfa.ScopeForTeam("", i.tenant), mfa.EditBots
		if changes {
			a.Category = mfa.Credentials
		} else {
			a.Use = mfa.Check
		}
	}
	return a
}

// beginBotSource checks a receipt before reading mutable target state.
// A successful edit typically changes its own delta to zero. Ask about
// the two possible original decisions, each under its own authority.
// A mismatched receipt is never permission to start another write.
func (s *Server) beginBotSource(w http.ResponseWriter, r *http.Request, tenant, slug, op string, fields ...any) (botSourceIntent, bool) {
	raw, err := json.Marshal(append(fields, forceRequested(r)))
	if err != nil {
		s.httpErrorFor(w, r, http.StatusBadRequest, "invalid bot source input")
		return botSourceIntent{}, false
	}
	sum := sha512.Sum384(raw)
	i := botSourceIntent{tenant, slug, op, "sha384:" + hex.EncodeToString(sum[:])}
	ctx := r.Context()
	if r.Header.Get("Idempotency-Key") == "" || !s.storedStanding(ctx) {
		return i, true
	}
	actor, _ := auth.FromContext(ctx)
	for _, changes := range []bool{false, true} {
		if changes {
			if _, err := s.checkDerivation(ctx, actor, auth.MintTeamToken); err != nil {
				s.derivationError(w, r, err)
				return i, false
			}
		}
		start, err := s.authSvc.PlanAction(ctx, actor, i.action(changes))
		if err == nil {
			var replay bool
			replay, err = s.authSvc.StarterReplay(ctx, start, i.inputs(changes))
			if errors.Is(err, auth.ErrIdempotencyKeyMismatch) && !changes {
				continue
			}
			if err == nil && replay {
				actDone(w, r)
				return i, false
			}
			if err == nil && !changes {
				return i, true
			}
			if err == nil {
				err = auth.ErrIdempotencyKeyMismatch
			}
		}
		s.authError(w, r, err)
		return i, false
	}
	return i, false
}

var errBotAnswered = errors.New("bot source mutation already answered")

// A publication is pinned to the exact source whose bytes were projected.
// The store rechecks its identity and version under the same transaction
// as the actor, grant, receipt and history. No parsing or file I/O runs in
// that transaction.
func (s *Server) publishBotSource(w http.ResponseWriter, r *http.Request, i botSourceIntent, changed []string, publish func(context.Context, botsource.Publication) error) error {
	changes := len(changed) != 0
	if changes {
		if err := s.botCredentialWriteAdmitted(r.Context(), i.slug, changed); err != nil {
			return err
		}
	}
	var start auth.Starter
	var ok bool
	if changes && !botsource.IsPlatform(i.tenant) {
		start, ok = s.prepareTeamDoor(w, r, i.tenant, mfa.EditBots, i.operation, i.slug, i.inputs(true))
	} else {
		start, ok = s.prepareDoor(w, r, i.action(changes), i.inputs(changes))
	}
	if !ok {
		return errBotAnswered
	}
	run := func(tx context.Context) error {
		return botsource.InPublication(tx, s.botSources, i.tenant, i.slug, func(p botsource.Publication) error {
			return publish(tx, p)
		})
	}
	err, answered := s.commitDoor(w, r, start, i.inputs(changes), func(tx context.Context) error {
		if start.Version == 0 {
			// Single-user mode has neither actor rows nor an act service.
			return s.botSources.RunLocal(tx, run)
		}
		return run(tx)
	})
	if answered {
		return errBotAnswered
	}
	return err
}

// A deletion can expose a differently spelled team row, a platform
// override or the baked catalogue. Resolve the mutable tiers on the
// supplied snapshot, never via discovery's process cache.
type botFallback struct {
	rows    []botsource.BotSource
	catalog map[string]string
}

func (s *Server) storedBotFallback(ctx context.Context, tenant, slug string) ([]botsource.BotSource, error) {
	if botsource.IsPlatform(tenant) {
		return nil, nil
	}
	norm := botregistry.NormalizeName(slug)
	platform := botsource.PlatformTenantID
	if !strings.Contains(norm, "-") {
		row, err := s.botSources.GetBySlug(store.WithTenant(ctx, platform), platform, slug)
		if errors.Is(err, botsource.ErrNotFound) {
			return nil, nil
		}
		return []botsource.BotSource{row}, err
	}
	// The first other matching team row wins over every lower tier
	// (teamBotRow). Platform resolution can differ between a canonical
	// spelling and a normalized invocation. Check each potential override.
	team, err := s.botSources.LaunchSpellings(store.WithTenant(ctx, tenant), slug)
	if err != nil {
		return nil, err
	}
	for _, row := range team {
		if row.Slug != slug {
			return []botsource.BotSource{row}, nil
		}
	}
	return s.botSources.LaunchSpellings(store.WithTenant(ctx, platform), slug)
}

func (s *Server) botFallback(ctx context.Context, tenant, slug string) (botFallback, error) {
	rows, err := s.storedBotFallback(ctx, tenant, slug)
	if err != nil {
		return botFallback{}, err
	}
	below := botFallback{rows: rows}
	for _, row := range rows {
		if row.TenantID == tenant || row.Slug == botregistry.NormalizeName(slug) {
			return below, nil
		}
	}
	// Without a canonical override a lane using that spelling can still
	// reach the baked catalogue. Keep file I/O outside the transaction.
	below.catalog, _, err = s.catalogBundleFiles(slug)
	return below, err
}

// No successor means removal closes the lane. Any successor that would
// spend credentials differently requires the credentials category.
func (b botFallback) changedFrom(before botCredentialFactSet) []string {
	for _, row := range b.rows {
		if changed := botCredentialFacts(row.Files).changedFrom(before); len(changed) != 0 {
			return changed
		}
	}
	if b.catalog != nil {
		return botCredentialFacts(b.catalog).changedFrom(before)
	}
	return nil
}

func (s *Server) checkBotFallback(tx context.Context, i botSourceIntent, expected botFallback) error {
	rows, err := s.storedBotFallback(tx, i.tenant, i.slug)
	if err != nil {
		return err
	}
	if len(rows) != len(expected.rows) {
		return botsource.ErrVersionConflict
	}
	for n, current := range rows {
		prior := expected.rows[n]
		if current.ID != prior.ID || current.Version != prior.Version || current.TenantID != prior.TenantID || current.Slug != prior.Slug {
			return botsource.ErrVersionConflict
		}
	}
	return nil
}

// Fork, scaffold, import and whole-bundle creation all introduce their
// own credential facts. An otherwise empty projection may also withdraw
// the facts of an existing lower tier by shadowing it.
func (s *Server) createBotSource(w http.ResponseWriter, r *http.Request, i botSourceIntent, bs botsource.BotSource) (out botsource.BotSource, err error) {
	facts := botCredentialFacts(bs.Files)
	changed := facts.changedFrom(botCredentialFactSet{})
	var shadow *botFallback
	if len(changed) == 0 {
		below, err := s.botFallback(r.Context(), i.tenant, i.slug)
		if err != nil {
			return out, err
		}
		shadow = &below
		changed = below.changedFrom(facts)
	}
	err = s.publishBotSource(w, r, i, changed, func(tx context.Context, p botsource.Publication) error {
		if shadow != nil {
			if err := s.checkBotFallback(tx, i, *shadow); err != nil {
				return err
			}
		}
		var err error
		out, err = p.Create(bs)
		return err
	})
	return out, err
}
