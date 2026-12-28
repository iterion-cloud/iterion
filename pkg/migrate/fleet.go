package migrate

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/iterion-cloud/iterion/pkg/queue"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// ClockSkew bounds the difference between a writer's clock and the store
// clock. A claim waits out both sides of that uncertainty (ADR-191 §9).
const ClockSkew = 5 * time.Minute

// FleetReader lists all live servers and runners, including draining ones.
type FleetReader interface {
	FleetMembers(context.Context) ([]queue.FleetMember, error)
}

// FleetWatcher checks the initial fleet, every intervening registration and
// the final fleet. A gap in observation must fail the watch.
type FleetWatcher interface {
	FleetReader
	WatchFleet(context.Context, time.Duration, func([]queue.FleetMember) error) error
}

// WithFleet binds the queue's read-only registry to a migration run.
// A nil watcher, including a typed nil, clears the binding.
func (h *Handles) WithFleet(f FleetWatcher) *Handles {
	if unbound(f) {
		f = nil
	}
	h.fleet = f
	return h
}

// CheckFleet reports every live process missing a required capability.
// Neither an unreadable fleet nor one with no live server can attest a rollout.
func CheckFleet(ctx context.Context, reader FleetReader, required []string) error {
	if reader == nil {
		return errors.New("migrate: no fleet registry reader")
	}
	members, err := reader.FleetMembers(ctx)
	if err != nil {
		return fmt.Errorf("migrate: read fleet registry: %w", err)
	}
	return checkMembers(members, required)
}

// CheckExactBirthsFleet is the fleet barrier of the exact-births step
// (ADR-181 P14): every live server and runner of the registry advertises
// store.ExactBirthsToken. It is CheckFleet with that one requirement, so it
// refuses what CheckFleet refuses: no reader, an unreadable registry (the
// read's error wrapped), a member of an unknown role, a member without
// capabilities, a member without the token (named), and a fleet with no
// live server.
//
// Every member counts, a draining runner and a runner below the publishers'
// epoch included: the inverse of the engine floor (pkg/server
// floorOverFleet), which leaves them out because neither takes a new run.
// A draining runner still finishes the run it holds, and a runner below the
// epoch may still hold one it took before the fence: both write the store.
//
// It is a point-in-time witness: one read of the registry and never a
// watch, even when the reader is a FleetWatcher, so a process that
// registers, or joins and leaves, after that read goes unseen. The claims
// of a FleetGuard step go through Runner.guardClaim instead, which refuses
// them when no registry is bound. A claim (the first, a retry from the same
// census, or one after a re-census) and the resume of a claim whose
// acknowledgement was never recorded watch the registry over 2*ClockSkew,
// every intervening registration included; the resume of an acknowledged
// claim is held against one read (CheckFleet).
//
// The exact-births step is held to an empty registry instead (ADR-181 D6,
// Requirements.FleetEmpty: CheckEmptyFleet at its census, the same rule over
// the watch at its claims), which this barrier refuses as having no live
// server: the registry refuses a step that asks for both.
func CheckExactBirthsFleet(ctx context.Context, reader FleetReader) error {
	return CheckFleet(ctx, reader, []string{store.ExactBirthsToken})
}

// CheckEmptyFleet requires an empty fleet registry: every live server and
// runner, draining ones included, is a refusal that names it. Neither a
// missing reader nor an unreadable registry can attest one. It is the rule a
// FleetEmpty step's census holds, and its acknowledged resume; a claim holds
// the same rule over the WatchFleet window (Runner.guardClaim).
func CheckEmptyFleet(ctx context.Context, reader FleetReader) error {
	if reader == nil {
		return errors.New("migrate: no fleet registry reader")
	}
	members, err := reader.FleetMembers(ctx)
	if err != nil {
		return fmt.Errorf("migrate: read fleet registry: %w", err)
	}
	return checkEmpty(members)
}

// checkEmpty refuses each member of a fleet that must be empty, named by role
// and instance, whatever its role, epoch or draining mark: every one of them
// may still write the store.
func checkEmpty(members []queue.FleetMember) error {
	refusals := make([]error, 0, len(members))
	for _, m := range members {
		who := fmt.Sprintf("%s %q", m.Role, m.Instance)
		if m.Role != queue.FleetRoleServer && m.Role != queue.FleetRoleRunner {
			who = fmt.Sprintf("member %q of role %q", m.Instance, m.Role)
		}
		if m.Draining {
			who += ", draining,"
		}
		refusals = append(refusals, fmt.Errorf("fleet registry lists %s: the step needs it empty, every server and runner scaled to 0", who))
	}
	return errors.Join(refusals...)
}

// fsFleetNote is what a FleetEmpty step's census and claim report on a
// filesystem store, where the fleet rule does not apply.
const fsFleetNote = "fleet registry: not applicable to a filesystem store, where no server or runner registers; the census and the claim ran under the ledger's lock instead"

func checkMembers(members []queue.FleetMember, required []string) error {
	var refusals []error
	server := false
	for _, m := range members {
		switch m.Role {
		case queue.FleetRoleServer:
			server = true
		case queue.FleetRoleRunner:
		default:
			refusals = append(refusals, fmt.Errorf("fleet member %q has an unknown role %q", m.Instance, m.Role))
		}
		missing := NewCapabilities(m.Capabilities...).Missing(required)
		if m.Capabilities == nil || len(missing) != 0 {
			refusals = append(refusals, fmt.Errorf("fleet %s %q lacks capabilities %v", m.Role, m.Instance, missing))
		}
	}
	if !server {
		refusals = append(refusals, errors.New("fleet registry lists no live server"))
	}
	return errors.Join(refusals...)
}

// guardClaim holds a claim to the step's fleet rule: a claim (the first, a
// retry from the same census, one after a re-census) and the resume of a
// claim whose acknowledgement was never recorded watch the registry over
// 2*ClockSkew; the resume of an acknowledged claim reads it once, as does a
// claim with no registry bound, which that read refuses.
func (r *Runner) guardClaim(ctx context.Context, req Requirements, prev Entry) error {
	acknowledged := prev.State == StateApplying && prev.Apply != nil && !prev.Apply.ClaimAcknowledgedAt.IsZero()
	switch {
	case req.FleetEmpty:
		return r.guardEmptyFleet(ctx, acknowledged)
	case !req.FleetGuard:
		return nil
	}
	fleet := r.Handles.fleet
	if fleet == nil || acknowledged {
		return CheckFleet(ctx, fleet, req.Capabilities)
	}
	return fleet.WatchFleet(ctx, 2*ClockSkew, func(members []queue.FleetMember) error {
		return checkMembers(members, req.Capabilities)
	})
}

// guardEmptyFleet is guardClaim's rule for a FleetEmpty step: nothing on a
// filesystem store, which has no fleet (its claim runs under the ledger's
// lock, Runner.exclusive), and an empty registry on Mongo.
func (r *Runner) guardEmptyFleet(ctx context.Context, acknowledged bool) error {
	if r.Handles.Backend() == BackendFS {
		return nil
	}
	fleet := r.Handles.fleet
	if fleet == nil || acknowledged {
		return CheckEmptyFleet(ctx, fleet)
	}
	return fleet.WatchFleet(ctx, 2*ClockSkew, checkEmpty)
}

// A late arrival does not undo the claim. It is reported to the operator.
func (r *Runner) reportFleet(ctx context.Context, s Step, rep *Report) {
	switch req := s.Requirements(); {
	case req.FleetEmpty && r.Handles.Backend() == BackendFS:
		rep.Notes = append(rep.Notes, fsFleetNote)
	case req.FleetEmpty:
		if err := CheckEmptyFleet(ctx, r.Handles.fleet); err != nil {
			rep.Notes = append(rep.Notes, "fleet after claim: "+err.Error())
		}
	case req.FleetGuard:
		if err := CheckFleet(ctx, r.Handles.fleet, req.Capabilities); err != nil {
			rep.Notes = append(rep.Notes, "fleet after claim: "+err.Error())
		}
	}
}
