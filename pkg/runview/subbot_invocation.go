package runview

import (
	"context"
	"fmt"

	"github.com/iterion-cloud/iterion/pkg/backend/model"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// ErrSubbotLineageRefused refuses the birth of a sub-bot child whose parent
// is bound otherwise than the store births now (ADR-181 D4, D5b): a child
// shares its parent's format, data protocol and birth link, so on a store
// whose exact-births step is applied the child of a legacy parent is never
// born, and the parent is relaunched instead. Nothing was written. It wraps
// store.ErrBirthRefused.
var ErrSubbotLineageRefused = fmt.Errorf("%w: a sub-bot child shares its parent's binding, and its store births another", store.ErrBirthRefused)

// PrepareSubbotInvocation is the explicit child birth seam, after recording
// the parent relationship: launch, the child's launch preimage (the
// runtime.LaunchPreimageOf of the engine that runs it, frozen under the
// parent's binding), is born through the store's port
// (store.LaunchBirthInvocation), which derives the child's binding from its
// parent's. The prepared context keeps ctx's cancellation and tenant values,
// carries the child's binding and no longer its parent's, and never a model
// execution grant. The parent's binding on ctx is checked against the store's
// birth policy first (CheckSubbotBirthInvocation); missing or foreign
// bindings are refused without reloading or recapturing the parent. This
// helper does not grant execution authority or revalidate a later parent
// mutation; the adapter retains responsibility for its authoritative reads.
func PrepareSubbotInvocation(ctx context.Context, runs store.RunStore, parentID string, launch *store.RunLaunchPreimage) (store.PreparedRunInvocation, error) {
	if launch == nil || launch.ParentRunID() != parentID {
		return store.PreparedRunInvocation{}, fmt.Errorf("%w: the child's launch does not name parent %s", store.ErrValueFormatChanged, parentID)
	}
	if _, err := CheckSubbotBirthInvocation(ctx, runs, parentID); err != nil {
		return store.PreparedRunInvocation{}, err
	}
	childCtx := model.WithoutOutputCorrectionOwnership(model.WithExecutionUsageCollector(ctx, nil))
	return store.PrepareRunInvocation(childCtx, runs, store.LaunchBirthInvocation{Preimage: launch})
}

// CheckSubbotBirthInvocation validates the original parent intention and the
// child birth mode without reading or writing either run. ctx carries the
// parent's binding: its format, and its data binding when it holds one. The
// child shares that binding (ADR-181 D4), so a parent bound otherwise than
// runs births now (store.BirthPolicyOf) is refused with
// ErrSubbotLineageRefused before any effect; the store reads the policy and
// the parent again inside the birth. A parent bound the format runs births,
// on a store that births a data protocol, whose ctx carries no data binding
// for it is refused with store.ErrRunDataBindingRequired, a
// store.ErrBirthRefused and never a value-format refusal, so the parent's
// node fails as any refused birth fails it: without reading the parent, its
// protocol is unknown. Reattachment needs only the original parent
// intention; call this after it declines to handle.
func CheckSubbotBirthInvocation(ctx context.Context, runs store.RunStore, parentID string) (store.ValueFormat, error) {
	if err := store.RequireRunValueFormat(ctx, parentID); err != nil {
		return 0, err
	}
	format, err := store.ValueFormatForWrite(ctx, parentID)
	if err != nil {
		return 0, err
	}
	protocol, dataBound := store.HistoricalRunData, false
	if b, ok := store.RunDataBindingFrom(ctx); ok && b.Header().RunID == parentID {
		protocol, dataBound = b.Header().Protocol, true
	}
	policy, err := store.BirthPolicyOf(ctx, runs)
	if err != nil {
		return 0, err
	}
	f, p := policy.Binding()
	if !dataBound && format == f && p != store.HistoricalRunData {
		return 0, fmt.Errorf("%w: %w: parent %s is bound format %d and its context carries no run data binding for it, so the protocol its child would share is unknown; this store births format %d × protocol %d", store.ErrBirthRefused, store.ErrRunDataBindingRequired, parentID, format, f, p)
	}
	if f != format || p != protocol {
		return 0, fmt.Errorf("%w: parent %s is bound format %d × protocol %d, and this store births format %d × protocol %d: relaunch the parent", ErrSubbotLineageRefused, parentID, format, protocol, f, p)
	}
	return format, nil
}

// PrepareInvocation publishes this lease's reserved child before the host links
// it to its parent: launch, the child's launch preimage (the
// runtime.LaunchPreimageOf of the engine that runs it, frozen under the
// parent's binding), is born through the store's port under the lease's
// reservation (store.LaunchBirthInvocation), which derives the child's
// binding from its parent's. ctx may carry the manager's cancellation, but
// must retain the original parent binding; the prepared context carries the
// child's binding, never the parent's. Publication errors can carry an owned
// receipt; callers retire that receipt before releasing the lease.
func (l *SubbotLease) PrepareInvocation(ctx context.Context, runs store.RunStore, launch *store.RunLaunchPreimage) (store.PreparedRunInvocation, error) {
	if l == nil || l.reservation == nil || launch == nil || launch.RunID() != l.childID || launch.ParentRunID() != l.parentID {
		return store.PreparedRunInvocation{}, store.ErrRunBirthState
	}
	if err := l.Context.Err(); err != nil {
		return store.PreparedRunInvocation{}, err
	}
	if _, err := CheckSubbotBirthInvocation(ctx, runs, l.parentID); err != nil {
		return store.PreparedRunInvocation{}, err
	}
	childCtx := model.WithoutOutputCorrectionOwnership(model.WithExecutionUsageCollector(ctx, nil))
	return store.PrepareRunInvocation(childCtx, runs, store.LaunchBirthInvocation{Preimage: launch, Reservation: l.reservation})
}
