package store

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// RunInvocationPreparation makes birth versus existing pickup explicit. A
// missing existing run and a duplicate birth are errors, never interchangeable.
type RunInvocationPreparation interface{ runInvocationPreparation() }
type ExistingRunInvocation struct{ ID string }

func (ExistingRunInvocation) runInvocationPreparation() {}

// NewLegacyRunInvocation prepares the historical launch format only. Exact
// births need the complete transactional launch preimage, not this local port.
// A store whose birth policy births exact refuses it (ResolveBirth).
type NewLegacyRunInvocation struct{ Spec RunCreateSpec }

func (NewLegacyRunInvocation) runInvocationPreparation() {}

// NewRunInvocation prepares a birth whose binding the store mints (ADR-181
// D2, D4). The store reads BirthPolicyOf inside the birth and births legacy,
// or Exact × Incarnation where the policy says so; a child shares its
// parent's full binding. The caller sets neither Spec.Format nor
// Spec.DataProtocol. A child's ctx carries the binding of the parent Spec
// names: its format, and its data binding when it holds one (an incarnation
// parent needs it). A root birth's ctx carries no binding. The prepared
// context carries the child's full binding.
type NewRunInvocation struct{ Spec RunCreateSpec }

func (NewRunInvocation) runInvocationPreparation() {}

// LaunchBirthInvocation prepares the birth of a launch preimage (ADR-181 D3):
// PersistLaunchBirth seals and inserts Preimage, under the launch's guard when
// ctx carries one, and the prepared invocation owns the receipt as a
// NewLegacyRunInvocation owns its birth: OwnedBirth, the original birth
// snapshot, and a context bound to the run the store minted. A run born
// Exact × Incarnation is bound by its format and its data binding, birth
// identity included; a run born legacy is bound by its format alone, as a
// NewLegacyRunInvocation is. ctx is the preimage's: a child's carries its
// parent's binding, which the prepared context no longer carries.
//
// A store that is no RunLaunchCreator (a decorator that hides the creator it
// wraps) births no preimage. It births the preimage's creation spec (the run
// ID, the workflow name, the parent, the bot and the inputs) as a
// NewLegacyRunInvocation does on it: legacy only, after its birth policy, so
// never where that policy births exact (ResolveBirth, RequireLegacyBirth).
// The engine's start then stamps and saves the rest of the launch, as every
// legacy start does. A preimage carrying an admission output, a park or a
// submission attempt has no such spec, and is refused there.
//
// Reservation, when set, publishes the birth through the reservation its
// launcher took before preparing it (a sub-bot child's lease, RunBirthStore):
// a RunLaunchReservation publishes the preimage; any other reservation
// publishes its creation spec, legacy only, as a ReservedRunInvocation does.
// As for a ReservedRunInvocation, a receipt the publication returns beside an
// error is owned and returned with it, for the caller to retire.
type LaunchBirthInvocation struct {
	Preimage    *RunLaunchPreimage
	Reservation RunBirthReservation
}

func (LaunchBirthInvocation) runInvocationPreparation() {}

// PreparedRunInvocation belongs to one caller. OwnedBirth records only a
// successful exclusive create by that caller; it grants no execution authority.
// Context must be carried through the builder and Engine.Run/Resume unchanged
// except for additive context values. Reloads compare its original binding.
type PreparedRunInvocation struct {
	Context       context.Context
	Run           *Run
	OwnedBirth    bool
	birthIdentity string
	birthID       string
	birthFormat   ValueFormat
	birthProtocol RunDataProtocol
	birthEpoch    string
	birthVersion  int64
	birthStatus   RunStatus
	birthQueuedAt *time.Time
}

func PrepareRunInvocation(ctx context.Context, runs RunStore, preparation RunInvocationPreparation) (PreparedRunInvocation, error) {
	switch p := preparation.(type) {
	case ExistingRunInvocation:
		bound, r, err := LoadRunWithValueFormat(ctx, runs, p.ID)
		if err != nil {
			return PreparedRunInvocation{}, err
		}
		return PreparedRunInvocation{Context: bound, Run: r}, nil
	case ReservedRunInvocation:
		return prepareReservedRunInvocation(ctx, p)
	case NewRunInvocation:
		return prepareNewRunInvocation(ctx, runs, p)
	case LaunchBirthInvocation:
		return prepareLaunchBirthInvocation(ctx, runs, p)
	case NewLegacyRunInvocation:
		return prepareLegacyRunInvocation(ctx, runs, p.Spec)

	default:
		return PreparedRunInvocation{}, fmt.Errorf("%w: missing invocation preparation", ErrInvalidValueFormat)
	}
}

// prepareLegacyRunInvocation births spec in the historical format and binds
// the prepared context to that format (NewLegacyRunInvocation).
func prepareLegacyRunInvocation(ctx context.Context, runs RunStore, spec RunCreateSpec) (PreparedRunInvocation, error) {
	spec, err := spec.Normalize(ctx)
	if err != nil {
		return PreparedRunInvocation{}, err
	}
	if err := CheckLegacyRunInvocationFormat(spec.Format); err != nil {
		return PreparedRunInvocation{}, err
	}
	original, err := WithRunValueFormat(ctx, RunValueFormat{RunID: spec.ID, Format: spec.Format})
	if err != nil {
		return PreparedRunInvocation{}, err
	}
	r, err := CreateRunWithValueFormat(original, runs, spec)
	if err != nil {
		return PreparedRunInvocation{}, err
	}
	if r == nil || r.ID != spec.ID {
		return PreparedRunInvocation{}, fmt.Errorf("%w: created run differs from %q", ErrValueFormatChanged, spec.ID)
	}
	// The declaration was captured before birth, not from a later read.
	// Verify the creator's response even if cancellation just arrived.
	actual, err := CaptureRunValueFormat(r)
	if err != nil {
		return PreparedRunInvocation{}, err
	}
	if actual.Format != spec.Format {
		return PreparedRunInvocation{}, fmt.Errorf("%w: creator returned a different format", ErrValueFormatChanged)
	}
	return ownedBirth(original, r, spec.Format), original.Err()
}

// ownedBirth is the prepared invocation of a birth this caller created: the
// receipt r, its original format and the context bound to it.
func ownedBirth(ctx context.Context, r *Run, format ValueFormat) PreparedRunInvocation {
	result := PreparedRunInvocation{Context: ctx, Run: r, OwnedBirth: true, birthIdentity: r.BirthID, birthID: r.ID, birthFormat: format, birthProtocol: r.DataProtocol, birthEpoch: r.ExecutionEpoch, birthVersion: r.CASVersion, birthStatus: r.Status}
	if r.QueuedAt != nil {
		copy := *r.QueuedAt
		result.birthQueuedAt = &copy
	}
	return result
}

// prepareNewRunInvocation reads the parent's binding from ctx, leaves the
// child's binding to the store and binds the prepared context to the
// store's receipt: its format and its data header, birth identity included.
func prepareNewRunInvocation(ctx context.Context, runs RunStore, p NewRunInvocation) (PreparedRunInvocation, error) {
	if ctx == nil {
		return PreparedRunInvocation{}, fmt.Errorf("%w: nil context", ErrInvalidValueFormat)
	}
	spec := p.Spec
	if spec.Format != 0 || spec.DataProtocol != HistoricalRunData {
		return PreparedRunInvocation{}, fmt.Errorf("%w: run %s sets format %d × protocol %d; the store mints a NewRunInvocation's binding", ErrInvalidValueFormat, spec.ID, spec.Format, spec.DataProtocol)
	}
	spec.storeBinding = true
	format, formatBound := ctx.Value(runValueFormatKey{}).(RunValueFormat)
	data, dataBound := RunDataBindingFrom(ctx)
	if spec.ParentRunID != "" {
		if err := RequireRunValueFormat(ctx, spec.ParentRunID); err != nil {
			return PreparedRunInvocation{}, fmt.Errorf("child run %s inherits the binding of parent %s from its context: %w", spec.ID, spec.ParentRunID, err)
		}
		spec.parentFormat = format
		if dataBound {
			if data.header.RunID != spec.ParentRunID {
				return PreparedRunInvocation{}, fmt.Errorf("%w: child run %s carries the data binding of run %s, not of its parent %s", ErrRunDataIdentityChanged, spec.ID, data.header.RunID, spec.ParentRunID)
			}
			spec.parentData = data
		}
	} else if formatBound || dataBound {
		boundTo := format.RunID
		if !formatBound {
			boundTo = data.header.RunID
		}
		return PreparedRunInvocation{}, fmt.Errorf("%w: root run %s has its binding minted by the store, and its context is already bound to run %q", ErrValueFormatChanged, spec.ID, boundTo)
	}
	birth := WithoutRunDataBinding(ctx)
	r, err := CreateRunWithValueFormat(birth, runs, spec)
	if err != nil {
		return PreparedRunInvocation{}, err
	}
	if r == nil || r.ID != spec.ID || r.ParentRunID != spec.ParentRunID {
		return PreparedRunInvocation{}, fmt.Errorf("%w: created run differs from %q", ErrValueFormatChanged, spec.ID)
	}
	binding, err := CaptureRunDataBinding(RunDataHeader{RunID: r.ID, Format: ValueFormat(r.FormatVersion), Protocol: r.DataProtocol, BirthID: r.BirthID})
	if err != nil {
		return PreparedRunInvocation{}, err
	}
	bound, err := WithRunValueFormat(birth, RunValueFormat{RunID: r.ID, Format: binding.header.Format})
	if err != nil {
		return PreparedRunInvocation{}, err
	}
	if bound, err = WithRunDataBinding(bound, binding); err != nil {
		return PreparedRunInvocation{}, err
	}
	return ownedBirth(bound, r, binding.header.Format), birth.Err()
}

// prepareLaunchBirthInvocation births p's preimage through PersistLaunchBirth
// and binds the prepared context to the receipt (LaunchBirthInvocation). As a
// NewLegacyRunInvocation does, it keeps a birth that committed while ctx was
// cancelled, and returns the cancellation beside it: the caller retires the
// birth it made (runtime.AbortPreparedRun).
func prepareLaunchBirthInvocation(ctx context.Context, runs RunStore, p LaunchBirthInvocation) (PreparedRunInvocation, error) {
	if ctx == nil {
		return PreparedRunInvocation{}, fmt.Errorf("%w: nil context", ErrInvalidValueFormat)
	}
	if p.Preimage == nil {
		return PreparedRunInvocation{}, fmt.Errorf("%w: no preimage", ErrRunLaunchPreimage)
	}
	if p.Reservation != nil {
		return prepareReservedLaunchBirth(ctx, p.Preimage, p.Reservation)
	}
	if AsRunLaunchCreator(runs) == nil {
		spec, err := p.Preimage.creationSpec()
		if err != nil {
			return PreparedRunInvocation{}, fmt.Errorf("%w: %T births no launch preimage (RunLaunchCreator)", err, runs)
		}
		return prepareLegacyRunInvocation(p.Preimage.birthContext(ctx), runs, spec)
	}
	id, parentID := p.Preimage.spec.ID, p.Preimage.spec.ParentRunID
	r, err := PersistLaunchBirth(ctx, runs, p.Preimage)
	if err != nil {
		return PreparedRunInvocation{}, err
	}
	if r == nil || r.ID != id || r.ParentRunID != parentID {
		return PreparedRunInvocation{}, fmt.Errorf("%w: born run differs from %q", ErrValueFormatChanged, id)
	}
	bound, format, err := bindBornRun(ctx, r)
	if bound == nil {
		return PreparedRunInvocation{}, err
	}
	if err == nil {
		err = ctx.Err()
	}
	return ownedBirth(bound, r, format), err
}

// bindBornRun binds ctx to the run r a launch birth returned, and to no other
// run (ADR-181 D4): the binding ctx carries for another run, a child's
// parent's, is dropped, and the born run's own is installed. A run born
// Exact × Incarnation is bound by its format and its data binding, birth
// identity included; a run born legacy by its format alone, as a
// NewLegacyRunInvocation is. Every write of the born run made under the
// returned context then reaches its birth, never the parent's.
//
// A data binding is refused on a cancelled context, and the birth was made
// already: ctx cancelled past the birth binds the born run on ctx without its
// cancellation, and returns the cancellation beside it, so the caller still
// owns the birth and retires it. A nil context is returned only when no
// binding can be made.
func bindBornRun(ctx context.Context, r *Run) (context.Context, ValueFormat, error) {
	bound, format, err := bindRun(ctx, r)
	if err != nil && ctx.Err() != nil {
		if detached, f, derr := bindRun(context.WithoutCancel(ctx), r); derr == nil {
			return detached, f, ctx.Err()
		}
	}
	return bound, format, err
}

// bindRun is bindBornRun's binding of ctx to r.
func bindRun(ctx context.Context, r *Run) (context.Context, ValueFormat, error) {
	format, err := NormalizeValueFormat(r.FormatVersion)
	if err != nil {
		return nil, 0, err
	}
	bound, err := WithRunValueFormat(WithoutRunDataBinding(ctx), RunValueFormat{RunID: r.ID, Format: format})
	if err != nil {
		return nil, 0, err
	}
	if r.DataProtocol != HistoricalRunData {
		binding, err := CaptureRunDataBinding(RunDataHeader{RunID: r.ID, Format: format, Protocol: r.DataProtocol, BirthID: r.BirthID})
		if err != nil {
			return nil, 0, err
		}
		if bound, err = WithRunDataBinding(bound, binding); err != nil {
			return nil, 0, err
		}
	}
	return bound, format, nil
}

// prepareReservedLaunchBirth publishes p through the reservation its launcher
// holds (LaunchBirthInvocation.Reservation) and binds the prepared context to
// the receipt (bindBornRun). A publication that returns its receipt beside an
// error keeps the ownership a ReservedRunInvocation keeps: a validated receipt
// is owned and returned with the error, a pure cancellation classified
// (IsRunBirthPublicationCancellation), and the caller retires it.
func prepareReservedLaunchBirth(ctx context.Context, p *RunLaunchPreimage, reservation RunBirthReservation) (PreparedRunInvocation, error) {
	id, parentID := p.spec.ID, p.spec.ParentRunID
	var r *Run
	var publishErr error
	if publisher, ok := reservation.(RunLaunchReservation); ok {
		r, publishErr = publisher.PublishLaunch(ctx, p)
	} else {
		// A reservation that publishes no preimage publishes the creation
		// spec, in the historical format, under the store's birth policy.
		spec, err := p.reservedCreationSpec()
		if err != nil {
			return PreparedRunInvocation{}, fmt.Errorf("%w: %T publishes no launch preimage (RunLaunchReservation)", err, reservation)
		}
		spec.Format = LegacyValueFormat
		legacy, err := WithRunValueFormat(WithoutRunDataBinding(ctx), RunValueFormat{RunID: id, Format: LegacyValueFormat})
		if err != nil {
			return PreparedRunInvocation{}, err
		}
		r, publishErr = reservation.Publish(legacy, spec)
	}
	if r == nil {
		if publishErr != nil {
			return PreparedRunInvocation{}, publishErr
		}
		return PreparedRunInvocation{}, fmt.Errorf("%w: publication returned no receipt", ErrValueFormatCapability)
	}
	// Validate the receipt even when acknowledgement failed: an invalid or
	// foreign receipt never manufactures cleanup ownership.
	if r.ID != id || r.ParentRunID != parentID || r.BirthID == "" || r.ExecutionEpoch == "" || r.CASVersion < 1 || !r.Status.CanStartExecution() || p.spec.Status != "" && r.Status != p.spec.Status {
		return PreparedRunInvocation{}, errors.Join(publishErr, fmt.Errorf("%w: publication receipt differs from declared birth", ErrValueFormatChanged))
	}
	bound, format, bindErr := bindBornRun(ctx, r)
	if bound == nil {
		return PreparedRunInvocation{}, errors.Join(publishErr, bindErr)
	}
	result := ownedBirth(bound, r, format)
	if publishErr == nil {
		publishErr = bindErr
	}
	if publishErr == nil {
		publishErr = ctx.Err()
	}
	if publishErr != nil {
		return result, &runBirthPublicationFailure{cause: publishErr, cancellation: pureBirthCancellation(publishErr, ctx.Err())}
	}
	return result, nil
}

// RequireRunValueFormat distinguishes a captured legacy invocation from an
// unbound legacy API caller. It validates intention only, never existence or
// execution authority; the caller must still load and compare the durable run.
func RequireRunValueFormat(ctx context.Context, id string) error {
	if _, err := ValueFormatForWrite(ctx, id); err != nil {
		return err
	}
	if _, bound := ctx.Value(runValueFormatKey{}).(RunValueFormat); !bound {
		return fmt.Errorf("%w: invocation has no original format binding", ErrValueFormatCapability)
	}
	return nil
}

// OriginalBirth is the immutable successful-create observation, not a grant.
// Editing Run or public OwnedBirth cannot manufacture or change this snapshot.
func (p PreparedRunInvocation) OriginalBirth() (RunValueFormat, RunExecutionExpectation, bool) {
	if !p.OwnedBirth || p.birthID == "" || p.birthEpoch == "" {
		return RunValueFormat{}, RunExecutionExpectation{}, false
	}
	expected := RunExecutionExpectation{Version: p.birthVersion, Epoch: p.birthEpoch, Status: p.birthStatus}
	if p.birthQueuedAt != nil {
		copy := *p.birthQueuedAt
		expected.QueuedAt = &copy
	}
	return RunValueFormat{RunID: p.birthID, Format: p.birthFormat}, expected, true
}

// BindOriginalBirth returns ctx bound to the run this invocation's caller
// birthed, and to no other run: the binding ctx carries for another run (a
// sub-bot parent's) is dropped, and the birth's own is installed from the
// original receipt, as bindBornRun binds a prepared context. A context of
// ctx's lifetime that reads or writes the born run apart from the prepared
// context (a parent parked on its child) is built with it: it keeps ctx's
// cancellation, and a birth under the incarnation data protocol is not bound
// on a cancelled ctx.
func (p PreparedRunInvocation) BindOriginalBirth(ctx context.Context) (context.Context, error) {
	if ctx == nil {
		return nil, fmt.Errorf("%w: nil context", ErrInvalidValueFormat)
	}
	if _, _, ok := p.OriginalBirth(); !ok {
		return nil, fmt.Errorf("%w: the invocation holds no original birth", ErrValueFormatCapability)
	}
	bound, _, err := bindRun(ctx, &Run{ID: p.birthID, FormatVersion: int(p.birthFormat), DataProtocol: p.birthProtocol, BirthID: p.birthIdentity})
	return bound, err
}

// CheckLegacyRunInvocationFormat checks only the format supported by the
// NewLegacyRunInvocation mode. It grants no authority and performs no store IO.
// Callers may use it before publishing a child relationship; preparation keeps
// the same policy after normalizing the complete birth specification.
func CheckLegacyRunInvocationFormat(format ValueFormat) error {
	normalized, err := NormalizeValueFormat(int(format))
	if err != nil {
		return err
	}
	if normalized != LegacyValueFormat {
		return fmt.Errorf("%w: exact invocation birth is not connected", ErrValueFormatCapability)
	}
	return nil
}

// OriginalBirthID retains the immutable store-owned incarnation from the
// original create receipt, independently of the mutable public Run snapshot.
// Historical creators without a BirthID cannot supply a strong child reference.
func (p PreparedRunInvocation) OriginalBirthID() (string, bool) {
	_, _, owned := p.OriginalBirth()
	return p.birthIdentity, owned && p.birthIdentity != ""
}
