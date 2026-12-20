package server

import (
	"context"
	"crypto/sha512"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/iterion-cloud/iterion/pkg/audit"
	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/runview"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// dispatchIntent commits to the decoded request before server-side
// enrichment (notably newly minted per-run grants). Only this commitment
// enters the existing keyed receipt calculation. Never log or store it.
func dispatchIntent(request any) string {
	raw, err := json.Marshal(request)
	if err != nil {
		return ""
	}
	sum := sha512.Sum384(raw)
	return hex.EncodeToString(sum[:])
}

// A humanEffect is one prevalidated, immutable submission. Inputs contain
// public identifiers and transient request digests. The event, program and
// answers never enter the receipt or audit. A replay gets only the phase.
type humanEffect struct {
	kind                  auth.Effect
	team, target, version string
	inputs                []string
	check                 func(context.Context) error
	bot                   *launchBot
	// disclose rechecks the target after a send. A resume may change
	// status and a board launch may move the ticket, but neither may
	// expose a result for a different incarnation.
	disclose func(context.Context) error
}

func (s *Server) privilegedLaunch(actor auth.Identity) bool {
	return actor.IsSuperAdmin && s.authStore() != nil && s.authSvc.RecordsEnabled() && !actor.IsMachine() && !actor.IsSynthetic() && (!s.cfg.DisableAuth || actor.Credential != auth.CredentialDevMode)
}

func (h humanEffect) action() mfa.Action {
	scope := mfa.PlatformScope()
	if h.team != "" {
		scope = mfa.ScopeForTeam("", h.team)
	}
	return mfa.Action{Operation: h.kind.Operation(), Category: mfa.Platform, Scope: scope, Target: h.target, Grant: mfa.RequirePlatform}
}

// A stored bot's slug can be reused after deletion. Bind the frozen
// snapshot and its row id as well as the version, without serializing an
// entire bot collection into the receipt calculation.
func (s *Server) bindLaunchBot(h *humanEffect) {
	bot := h.bot
	if bot == nil || bot.Ref == nil {
		return
	}
	ref, rowID := *bot.Ref, bot.sourceRowID
	ref.Snapshot = nil
	h.inputs = append(h.inputs, rowID, dispatchIntent(ref))
	if ref.TenantID == "" {
		return // frozen catalog entry
	}
	verify := func(next func(context.Context) error) func(context.Context) error {
		return func(tx context.Context) error {
			if rowID == "" || s.botSources == nil {
				return errPlatformCAS
			}
			row, err := s.botSources.GetBySlug(store.WithTenant(tx, ref.TenantID), ref.TenantID, ref.Slug)
			if err != nil || row.ID != rowID || row.Version != ref.Version {
				return errPlatformCAS
			}
			return next(tx)
		}
	}
	h.check = verify(h.check)
	h.disclose = verify(h.disclose)
}

// The unmetered administrator branch in gateLaunch actually exercised
// platform authority, even when the actor was also a team member.
// An act id admitted to a dispatch stays with it. A request that reaches a
// path without the dispatch protocol, because its authority changed since,
// is refused here: never sent a second time, never answered from a stored
// result. A fresh act id is a new intent under the authority held now.
func (s *Server) refuseTakenEffect(w http.ResponseWriter, r *http.Request, kind auth.Effect) bool {
	taken, err := s.authSvc.EffectTaken(r.Context(), kind)
	if err == nil && !taken {
		return false
	}
	if err == nil {
		err = auth.ErrDispatchHeld
	}
	s.writeDispatchRefusal(w, r, kind, "", err)
	return true
}

func (s *Server) writeDispatchRefusal(w http.ResponseWriter, r *http.Request, kind auth.Effect, target string, err error) {
	switch {
	case kind == auth.ResumeRun && errors.Is(err, errPlatformCAS) && s.writeActionFailure(w, r, s.admittedAction(r, target), err):
	case errors.Is(err, auth.ErrDispatchHeld), errors.Is(err, errPlatformCAS):
		s.httpErrorFor(w, r, http.StatusConflict, "submission held or target changed")
	default:
		s.authError(w, r, err)
	}
}

func (s *Server) sendLaunchEffect(ctx context.Context, actor auth.Identity, h humanEffect, send func() error) (auth.DispatchPhase, bool, error) {
	if !s.privilegedLaunch(actor) {
		if taken, err := s.authSvc.EffectTaken(ctx, h.kind); taken || err != nil {
			if err == nil {
				err = auth.ErrDispatchHeld
			}
			return "", true, err
		}
		return auth.DispatchComplete, false, send()
	}
	if actor.Credential == auth.CredentialWSTicket {
		actor.Credential, actor.MintedBy = actor.MintedBy, ""
	}
	start, err := s.authSvc.PlanAction(ctx, actor, h.action())
	if err != nil {
		return "", true, err
	}
	if h.version == "" {
		h.version = auth.ActID(ctx)
	}
	if h.check == nil {
		h.check = func(context.Context) error { return nil }
	}
	if h.bot != nil {
		if h.disclose == nil {
			return "", true, auth.ErrNotDerivable
		}
		s.bindLaunchBot(&h)
	}
	var result error
	phase, replay, err := s.authSvc.DispatchEffect(ctx, start, h.kind, h.version, h.inputs, auth.DispatchWork{
		Check: h.check,
		Send: func(context.Context) auth.DispatchPhase {
			result = send()
			if result == nil {
				return auth.DispatchComplete
			}
			if h.kind == auth.EmitCustomEvent || runview.RunMayHaveStarted(result) {
				return auth.DispatchUncertain
			}
			return auth.DispatchCancelled
		},
	}, func(phase auth.DispatchPhase) {
		s.auditInsert(audit.Event{Scope: audit.ScopePlatform, TenantID: h.team, ActorID: actor.UserID, ActorKind: auditActorKind(actor, actor.UserID), Action: "platform.dispatch." + string(phase), Target: string(h.kind), TargetID: auth.ActID(ctx)})
	})
	if err != nil || replay {
		return phase, true, err
	}
	if h.disclose != nil {
		if err := s.authSvc.CheckStarterTarget(ctx, start, func(tx context.Context) error {
			// Only read the destination on this snapshot. No send or
			// outcome bookkeeping may run in a retried callback.
			return h.disclose(tx)
		}); err != nil {
			return phase, true, err
		}
	}
	return phase, false, result
}

func (s *Server) launchEffect(w http.ResponseWriter, r *http.Request, h humanEffect, send func() error) (error, bool) {
	actor, _ := auth.FromContext(r.Context())
	phase, handled, err := s.sendLaunchEffect(r.Context(), actor, h, send)
	if !handled {
		return err, false
	}
	if err == nil {
		dispatchResponse(w, r, phase)
	} else {
		s.writeDispatchRefusal(w, r, h.kind, h.target, err)
	}
	return nil, true
}

// Keep the gate's observation by value. Capturing a second observation
// by id can adopt a replacement between admission and dispatch. Include
// creation time for historical rows that predate birth ids.
type launchSource struct {
	origin      runview.ActionOrigin
	id, binding string
	created     time.Time
}

func captureLaunchSource(meta *store.Run) (launchSource, error) {
	if meta == nil || !meta.Trust.Trusted() {
		return launchSource{}, errPlatformCAS
	}
	header := store.RunDataHeader{RunID: meta.ID, BirthID: meta.BirthID, Protocol: meta.DataProtocol, Format: store.ValueFormat(meta.FormatVersion)}
	o, err := store.CaptureRunObservation(header, meta.TenantID, true)
	if err != nil {
		return launchSource{}, errPlatformCAS
	}
	binding := dispatchIntent([]any{o.Header(), o.TenantID(), meta.CreatedAt.UTC()})
	if binding == "" {
		return launchSource{}, errPlatformCAS
	}
	return launchSource{origin: runview.ExpectRunOrigin(o), id: meta.ID, binding: binding, created: meta.CreatedAt}, nil
}

func (src launchSource) load(ctx context.Context, runs *runview.Service) (*store.Run, error) {
	live, err := runs.LoadRunCtx(ctx, src.id)
	if err != nil || src.origin.Verify(live) != nil || !live.CreatedAt.Equal(src.created) || !live.Trust.Trusted() {
		return nil, errPlatformCAS
	}
	return live, nil
}

func (s *Server) resumeEffect(actor auth.Identity, meta *store.Run, spec *runview.ResumeSpec, request any) humanEffect {
	h := humanEffect{kind: auth.ResumeRun, target: spec.RunID}
	if !s.privilegedLaunch(actor) {
		return h
	}
	src, err := captureLaunchSource(meta)
	intent := dispatchIntent(request)
	if err != nil || src.id != spec.RunID || intent == "" || spec.ExpectOrigin.Verify(meta) != nil {
		h.check = func(context.Context) error { return errPlatformCAS }
		h.disclose = h.check
		return h
	}
	// The service verifies this birth again on the actual resume, even
	// when the client supplied no explicit expectation.
	spec.ExpectOrigin = src.origin
	h.team = meta.TenantID
	if h.team == "" {
		h.team = actor.TeamID
	}
	version, status := meta.UpdatedAt, meta.Status
	h.version = version.UTC().Format(time.RFC3339Nano)
	h.inputs = []string{src.binding, string(status), spec.FilePath, dispatchIntent(spec.Source), intent}
	h.check = func(tx context.Context) error {
		live, err := src.load(tx, s.runs)
		if err != nil || !live.UpdatedAt.Equal(version) || live.Status != status {
			return errPlatformCAS
		}
		return nil
	}
	h.disclose = func(tx context.Context) error {
		_, err := src.load(tx, s.runs)
		return err
	}
	return h
}
