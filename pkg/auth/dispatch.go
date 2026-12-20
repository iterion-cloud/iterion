package auth

import (
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
)

// PlatformDispatch is closed over the four exceptional effects in ADR-191
// §3. Only non-sensitive resource identifiers go into a target or version.
type PlatformDispatch struct {
	kind, target, version, fence string
	effect                       *effectAdmission
}

// Effect enumerates D7 independently of the D5 operator commands.
// Only the automatic avatars may follow a scoped creation.
type Effect string

const (
	CreateRepository Effect = "create-repository"
	ApplyAvatar      Effect = "apply-avatar"
	ConnectAvatar    Effect = "connect-avatar"
	ProjectBotAvatar Effect = "project-bot-avatar"
	EmitCustomEvent  Effect = "custom-event"
	LaunchRun        Effect = "launch-run"
	ResumeRun        Effect = "resume-run"
)

func (e Effect) Operation() string { return "dispatch/" + string(e) }

type effectAdmission struct {
	starter Starter
	inputs  []string
}

// DispatchEffect accepts only the authority the original request exercised.
// The credential and grant versions participate in the keyed input binding.
// They are never exposed in a receipt or audit. A retry on a new lineage
// cannot claim to be the original caller.
func (s *Service) DispatchEffect(ctx context.Context, b Starter, e Effect, version string, public []string, work DispatchWork, audit func(DispatchPhase)) (DispatchPhase, bool, error) {
	a := b.Action
	if !s.RecordsEnabled() || ActID(ctx) == "" || a.Operation != e.Operation() || version == "" || a.Use != mfa.StepUp || a.Act != "" || work.Send == nil || work.Check == nil || audit == nil {
		return "", false, ErrNotDerivable
	}
	switch e {
	case CreateRepository, ApplyAvatar, EmitCustomEvent, LaunchRun, ResumeRun:
		if a.Authority != "platform" || a.Category != mfa.Platform || a.Scope != mfa.PlatformScope() {
			return "", false, ErrNotDerivable
		}
	case ConnectAvatar, ProjectBotAvatar:
		allowed := a.Grant == mfa.Manage || e == ProjectBotAvatar && a.Grant == mfa.ManageOrg
		if !allowed || a.Destination.TeamID == "" || (a.Category != mfa.Credentials && a.Category != mfa.Platform) {
			return "", false, ErrNotDerivable
		}
	default:
		return "", false, ErrNotDerivable
	}
	fields := []string{string(b.Credential), b.Root, strconv.FormatInt(b.Generation, 10), strconv.FormatInt(b.StandingStamp, 10), strconv.FormatInt(a.AuthorityVersion, 10), strconv.FormatInt(a.TeamVersion, 10), strconv.FormatInt(a.OrgVersion, 10)}
	// For distinct launches the attempt is the effect identity. Reusing an
	// id always finds the same fence, even after an uncertain receipt ages out.
	fence := "effect/" + string(e) + "/" + ActID(ctx)
	op := PlatformDispatch{kind: string(e), target: a.Target, version: version, fence: fence, effect: &effectAdmission{starter: b.Clone(), inputs: append(fields, public...)}}
	return s.dispatch(ctx, b.actor(), op, work, audit)
}

func DLQDispatch(pool string, seq uint64, replay bool, parked time.Time) PlatformDispatch {
	kind := "dlq-discard"
	if replay {
		kind = "dlq-replay"
	}
	target := pool + "/" + strconv.FormatUint(seq, 10)
	return PlatformDispatch{kind, target, parked.UTC().Format(time.RFC3339Nano), "dlq/" + target, nil}
}

func WebhookDispatch(id string, attempt int) PlatformDispatch {
	return PlatformDispatch{"webhook-retry", id, strconv.Itoa(attempt), "webhook/" + id, nil}
}

func PriceFeedDispatch(name string, updated time.Time) PlatformDispatch {
	// A sync of all enabled feeds and a named sync can overlap.
	return PlatformDispatch{"price-feed-exec", name, updated.UTC().Format(time.RFC3339Nano), "platform-price-feeds", nil}
}

type DispatchPhase string

const (
	DispatchAuthorized DispatchPhase = "authorized"
	DispatchAttempted  DispatchPhase = "attempted"
	DispatchCancelled  DispatchPhase = "cancelled"
	DispatchComplete   DispatchPhase = "complete"
	DispatchUncertain  DispatchPhase = "uncertain"
	DispatchCleanup    DispatchPhase = "published_cleanup_pending"
)

type dispatchRecord struct {
	Cleanup bool          `bson:"cleanup,omitempty"`
	Request string        `bson:"request"`
	Version string        `bson:"version"`
	Phase   DispatchPhase `bson:"phase"`
}

var ErrDispatchHeld = errors.New("platform dispatch held for this target")

func (op PlatformDispatch) binding(actor Identity, version string) actBinding {
	if op.effect != nil {
		// The recorded version, not the live target revision: an effect that
		// writes its own target (the applied avatar) advances that revision.
		return op.effect.starter.binding(append([]string{version}, op.effect.inputs...), nil)
	}
	return actBinding{actor: actor.UserID, target: actor.UserID, kind: "dispatch/" + op.kind, inputs: []string{op.target, version}}
}

// Check both the admitted identity and the live account. No dispatch
// decision or protected response relies on the middleware snapshot alone.
func (s *Service) CheckPlatformDispatch(ctx context.Context, actor Identity) error {
	if !s.RecordsEnabled() || !actor.IsSuperAdmin {
		return ErrNotDerivable
	}
	u, v, err := s.platformAction(ctx, actor, "platform-dispatch", actor.UserID)
	if err != nil {
		return err
	}
	if !u.IsSuperAdmin || v.Restricted() {
		return ErrNotDerivable
	}
	if !actor.ExpiresAt.IsZero() && !s.now().Before(actor.ExpiresAt) {
		return ErrTokenExpired
	}
	return nil
}

func (s *Service) checkDispatch(ctx context.Context, actor Identity, op PlatformDispatch) error {
	if op.effect == nil {
		return s.CheckPlatformDispatch(ctx, actor)
	}
	_, err := s.CheckStarter(ctx, op.effect.starter)
	return err
}

// EffectTaken reports whether the request's act id already belongs to a
// dispatch of effect e, at any phase and under any authority. An act
// admitted to a dispatch is closed to every path that does not take the
// dispatch protocol: a retry that lost the platform override, or gained a
// team grant, is refused there instead of being sent again or answered
// from a stored result. The answer grants no authority. An unreadable
// history refuses.
func (s *Service) EffectTaken(ctx context.Context, e Effect) (bool, error) {
	id := ActID(ctx)
	if !s.RecordsEnabled() || id == "" {
		return false, nil
	}
	ctx, cancel := s.records.acts.bounded(ctx)
	defer cancel()
	a := s.records.acts
	// The fence outlives the receipt of an attempted send.
	for _, majority := range []bool{true, false} {
		if _, ok, err := a.history.lookup(ctx, "fence/effect/"+string(e)+"/"+id, majority); err != nil || ok {
			return ok, err
		}
	}
	for _, majority := range []bool{true, false} {
		row, ok, err := a.history.lookup(ctx, id, majority)
		if err != nil {
			return false, ErrCredentialNotDurable
		}
		if ok && row.Kind == e.Operation() && row.Dispatch != nil {
			return true, nil
		}
	}
	return false, nil
}

// DispatchStatus precedes a target lookup, since even a successful
// dispatch can have removed the target. A changed target never entitles
// the holder of a previous request id to dispatch a second time.
func (s *Service) DispatchStatus(ctx context.Context, actor Identity, op PlatformDispatch) (DispatchPhase, error) {
	if op.kind == "" || ActID(ctx) == "" {
		return "", ErrIdempotencyKeyMismatch
	}
	if !s.RecordsEnabled() {
		return "", ErrNotDerivable
	}
	ctx, cancel := s.records.acts.bounded(ctx)
	defer cancel()
	if err := s.checkDispatch(ctx, actor, op); err != nil {
		return "", err
	}
	a := s.records.acts
	id := ActID(ctx)
	for _, majority := range []bool{true, false} {
		row, ok, err := a.history.lookup(ctx, id, majority)
		if err != nil {
			return "", ErrCredentialNotDurable
		}
		if !ok {
			continue
		}
		if row.Dispatch == nil || row.Dispatch.Request != id {
			return "", ErrIdempotencyKeyMismatch
		}
		if err = a.validateBinding(row, id, op.binding(actor, row.Dispatch.Version)); err != nil {
			return "", err
		}
		if !majority {
			return "", ErrCredentialNotDurable
		}
		return row.Dispatch.Phase, nil
	}
	return "", nil
}

func (op PlatformDispatch) reserve(ctx context.Context, a *CredentialActs, receipt *dispatchRecord) error {
	lockID := "fence/" + op.fence
	row, ok, err := a.history.lookup(ctx, lockID, false)
	if err != nil {
		return err
	}
	// A confirmed publication only permits manual cleanup, never a replay.
	if ok && (row.Dispatch == nil || op.kind != "dlq-discard" || row.Dispatch.Phase != DispatchCleanup || row.Dispatch.Version != op.version) {
		return ErrDispatchHeld
	}
	receipt.Cleanup = ok
	fence := actRecord{ID: lockID, Kind: op.kind, Dispatch: receipt, ExpiresAt: time.Now().UTC().Add(a.lifetime())}
	if ok {
		fence.ExpiresAt = time.Time{}
		return a.history.change(ctx, row, &fence)
	}
	return a.history.insert(ctx, fence)
}

func (op PlatformDispatch) transition(ctx context.Context, a *CredentialActs, actor Identity, from, to DispatchPhase) error {
	id := ActID(ctx)
	receipt, ok, err := a.history.lookup(ctx, id, false)
	if err != nil {
		return err
	}
	if !ok || receipt.Dispatch == nil || receipt.Dispatch.Phase != from || receipt.Dispatch.Request != id ||
		a.validateBinding(receipt, id, op.binding(actor, op.version)) != nil {
		return ErrDispatchHeld
	}
	fence, ok, err := a.history.lookup(ctx, "fence/"+op.fence, false)
	if err != nil {
		return err
	}
	if !ok || fence.Dispatch == nil || *fence.Dispatch != *receipt.Dispatch || fence.Kind != op.kind {
		return ErrDispatchHeld
	}
	d := *receipt.Dispatch
	d.Phase = to
	next := receipt
	copyD := d
	next.Dispatch = &copyD
	if err = a.history.change(ctx, receipt, &next); err != nil {
		return err
	}
	if to == DispatchCancelled && d.Cleanup {
		d.Phase = DispatchCleanup
	} else if to == DispatchCancelled || to == DispatchComplete {
		return a.history.change(ctx, fence, nil)
	}
	// No TTL after an attempted send. Recovery is an explicit operator
	// decision if the caller died before persisting a definitive outcome.
	held := fence
	held.Dispatch = &d
	held.ExpiresAt = time.Time{}
	return a.history.change(ctx, fence, &held)
}

func (s *Service) dispatchBegin(ctx context.Context, actor Identity, op PlatformDispatch, check func(context.Context) error) error {
	a := s.records.acts
	return credentialtx.Retry(ctx, a.timeout, func(attempt context.Context) error {
		return a.runner.Run(attempt, func(tx context.Context) error {
			if err := s.checkDispatch(tx, actor, op); err != nil {
				return err
			}
			if err := check(tx); err != nil {
				return err
			}
			if err := op.transition(tx, a, actor, DispatchAuthorized, DispatchAttempted); err != nil {
				return err
			}
			return s.touch(tx, actor, identity.CredentialWrite{})
		})
	})
}

func (s *Service) dispatchFinish(ctx context.Context, actor Identity, op PlatformDispatch, from, phase DispatchPhase, book func(context.Context) error) error {
	a := s.records.acts
	return credentialtx.Retry(context.WithoutCancel(ctx), a.timeout, func(attempt context.Context) error {
		return a.runner.Run(attempt, func(tx context.Context) error {
			if book != nil && (phase == DispatchComplete || phase == DispatchUncertain) {
				if err := book(tx); err != nil {
					return err
				}
			}
			return op.transition(tx, a, actor, from, phase)
		})
	})
}

// DispatchWork isolates the sole effect from two retryable store callbacks.
type DispatchWork struct {
	Check func(context.Context) error
	Send  func(context.Context) DispatchPhase
	Book  func(context.Context) error
}

func (op PlatformDispatch) AuditFields() map[string]any {
	return map[string]any{"command": op.kind, "target": op.target, "version": op.version}
}

func (s *Service) WebhookRetryHeld(ctx context.Context, id string) (bool, error) {
	if !s.RecordsEnabled() {
		return false, nil
	}
	op := WebhookDispatch(id, 0)
	_, ok, err := s.records.acts.history.lookup(ctx, "fence/"+op.fence, false)
	return ok, err
}

// DispatchPlatform never retries send. Only the goroutine whose admission
// and transition both committed can enter it. All others see a receipt.
func (s *Service) DispatchPlatform(ctx context.Context, actor Identity, op PlatformDispatch,
	work DispatchWork, audit func(DispatchPhase)) (DispatchPhase, bool, error) {
	if op.effect != nil {
		return "", false, ErrNotDerivable
	}
	return s.dispatch(ctx, actor, op, work, audit)
}

func (s *Service) dispatch(ctx context.Context, actor Identity, op PlatformDispatch,
	work DispatchWork, audit func(DispatchPhase)) (DispatchPhase, bool, error) {
	if phase, err := s.DispatchStatus(ctx, actor, op); err != nil || phase != "" {
		return phase, true, err
	}
	d := &dispatchRecord{Request: ActID(ctx), Version: op.version, Phase: DispatchAuthorized}
	binding := op.binding(actor, op.version)
	reserve := func(w Write) error {
		if err := work.Check(w.Context()); err != nil {
			return err
		}
		return op.reserve(w.Context(), s.records.acts, d)
	}
	var replay bool
	var err error
	if op.effect == nil {
		replay, err = s.standingWrite(ctx, actor, binding.kind, binding.inputs, d, reserve)
	} else {
		replay, err = s.writeStarter(ctx, op.effect.starter, append([]string{op.version}, op.effect.inputs...), d, reserve)
	}
	if err != nil {
		return "", false, err
	}
	if replay {
		phase, err := s.DispatchStatus(ctx, actor, op)
		return phase, true, err
	}
	audit(DispatchAuthorized)
	if err = s.dispatchBegin(ctx, actor, op, work.Check); err != nil {
		if s.dispatchFinish(ctx, actor, op, DispatchAuthorized, DispatchCancelled, nil) == nil {
			audit(DispatchCancelled)
		}
		return "", false, err
	}
	audit(DispatchAttempted)
	// Audit and acknowledgement can race both revocation and target change.
	// Check the two on one primary snapshot immediately before the only send.
	// The target read is the slow step: standing and proof freshness are
	// judged after it, so neither expires nor ages while it runs. A refusal
	// of either keeps its own answer.
	if op.effect != nil {
		err = s.policyRead(ctx, func(tx context.Context) error {
			target := work.Check(tx)
			if _, _, err := s.checkStarter(tx, op.effect.starter); err != nil {
				return err
			}
			return target
		})
	} else {
		err = s.checkDispatch(ctx, actor, op)
	}
	if err != nil {
		if s.dispatchFinish(ctx, actor, op, DispatchAttempted, DispatchCancelled, nil) == nil {
			audit(DispatchCancelled)
		}
		return "", false, err
	}
	phase := work.Send(ctx)
	if phase != DispatchComplete && phase != DispatchCancelled && (phase != DispatchCleanup || op.kind != "dlq-replay") {
		phase = DispatchUncertain
	}
	if err = s.dispatchFinish(ctx, actor, op, DispatchAttempted, phase, work.Book); err != nil {
		audit(DispatchUncertain)
		return "", false, ErrCredentialNotDurable
	}
	audit(phase)
	if err = s.checkDispatch(ctx, actor, op); err != nil {
		return "", false, err
	}
	return phase, false, nil
}
