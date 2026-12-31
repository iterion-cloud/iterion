package store

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"sync"
	"time"
)

// A completion never mints (ADR-181 D3). A keyed launch whose run its own
// launch persisted and never handed on (runview.QueuedBySubmission) is
// completed by the next submission of its key as a new attempt: phases 0 and
// 1 of that attempt freeze and admit its launch as a birth's do
// (FreezeRunLaunch, RecordSubmissionAttempt, Admit), and its phase 2 writes
// that launch over the run instead of inserting one. The run keeps what its
// birth minted (the birth identity, the value format, the data protocol, the
// execution epoch and the creation instant), and the completion mints only
// its attempt: the queued and submission instants, the update instant, the
// next version. The version its caller read is the write's precondition, the
// one value of the write the caller states: a run written since (a claim, a
// park, another completion) refuses the completion with ErrRunConflict, and
// nothing is written.

// RunLaunchCompleter is a store that completes a launch over the run it
// names (ADR-181 D3). SealRunLaunchCompletion is a writer of that run, as the
// birth's SealRunLaunch is of its own: it seals the completion of prior, the
// run as its caller read it, by p, the frozen and admitted launch of the new
// attempt (LaunchCompletionOf), encoded once, and the seal itself reads and
// writes nothing. The returned completion's Write writes the run through the
// store's metadata writers, under the protocol fence every one of them
// reaches: it performs only database operations on those bytes, so a guard
// may replay it (PersistLaunchCompletion). The protocol-1 writer fence holds
// the seal and its Write as one writer (storetest.WriterFenceRows).
type RunLaunchCompleter interface {
	SealRunLaunchCompletion(ctx context.Context, p *RunLaunchPreimage, prior *Run) (RunLaunchCompletion, error)
}

// AsRunLaunchCompleter returns s as RunLaunchCompleter, or nil.
func AsRunLaunchCompleter(s RunStore) RunLaunchCompleter { return capability[RunLaunchCompleter](s) }

// RunLaunchCompletion is a sealed completion: the one encoding of the run it
// writes and the database operations that write it. It hands out no receipt:
// a Write may run in a transaction its caller still aborts, so the completed
// run is adopted only by PersistLaunchCompletion, once its guard returned
// nil.
type RunLaunchCompletion interface {
	// Write replaces the run the completion names with its encoding plus
	// the stored document's fields this binary does not know, kept as the
	// store's whole-document save keeps them, provided the run still stands
	// at the version its caller read: a run written since is
	// ErrRunConflict, and nothing is written. ctx carries the binding of
	// the incarnation the caller read, as every write of a protocol-1 run
	// does: an unbound write of one is refused by the protocol fence, and a
	// run born again under its ID by that binding. Each call on the same
	// stored document writes the same bytes, so a guard's replay writes the
	// same completion.
	Write(context.Context) error
	// Encoding is a copy of the sealed encoding: the very bytes a Write
	// writes when it keeps no field of the stored document.
	Encoding() []byte
	// receipt is the completed run once a Write returned nil.
	receipt() (*Run, error)
}

// LaunchCompletionOf is the run p completes prior with at now, and the
// park it is completed on (nil when it is queued). p is the launch of the new
// attempt, frozen (FreezeRunLaunch), recording its submission attempt
// (RecordSubmissionAttempt) and admitted, unsealed; prior is the run as the
// caller read it. The completed run is p's launch, queued (failed_resumable
// on a park) and holding:
//
//   - what prior's birth minted: its birth identity, value format, data
//     protocol, execution epoch and creation instant;
//   - the attempt's own mint: now as its update instant, its queued and
//     submission instants the marker that retires prior's attempt
//     (RetiringQueuedAt: two milliseconds past the later of now's
//     millisecond and prior's), and
//     prior's version plus one, the version the write produces from the one
//     it is conditional on;
//   - the birth budget the launch carries only on an Exact × Incarnation
//     binding, as a birth keeps it (LaunchResolution.Mint).
//
// It refuses, before any effect, what CheckLaunchCompletion refuses.
func LaunchCompletionOf(ctx context.Context, p *RunLaunchPreimage, prior *Run, now time.Time) (*Run, *CapacityPark, error) {
	if ctx == nil {
		return nil, nil, fmt.Errorf("%w: nil context", ErrInvalidValueFormat)
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if err := CheckLaunchCompletion(p, prior); err != nil {
		return nil, nil, err
	}
	completed, err := copyLaunchExact(ctx, &p.launch)
	if err != nil {
		return nil, nil, err
	}
	completed.Status = RunStatusQueued
	if p.park != nil {
		completed.Status = RunStatusFailedResumable
	}
	completed.BirthID = prior.BirthID
	completed.FormatVersion, completed.DataProtocol = prior.FormatVersion, prior.DataProtocol
	completed.ExecutionEpoch = prior.ExecutionEpoch
	completed.CreatedAt = prior.CreatedAt
	if format, protocol := ExactBirths.Binding(); ValueFormat(completed.FormatVersion) != format || completed.DataProtocol != protocol {
		completed.BirthBudget = nil
	}
	completed.CASVersion = prior.CASVersion + 1
	// The marker retires prior's attempt: a runner claims the run only for a
	// delivery published at or after it (ClaimQueuedRunIfAttempt), and
	// prior's rollback ends the run only at prior's marker
	// (FailRunAtLaunchIfAttempt), compared at the millisecond a store such as
	// Mongo keeps. It is minted past every delivery prior's attempt
	// published up to now (RetiringQueuedAt), floored by PublishAt to the
	// millisecond after its marker or its lease or not; and on this
	// replica's clock, which may read prior's millisecond or an instant
	// before it, it still takes the floor after prior's millisecond.
	queued := RetiringQueuedAt(now, prior.QueuedAt)
	submitted := queued
	completed.UpdatedAt, completed.QueuedAt, completed.SubmissionAttemptAt = now, &queued, &submitted
	var park *CapacityPark
	if p.park != nil {
		copy := *p.park
		park = &copy
	}
	return &completed, park, nil
}

// CheckLaunchCompletion refuses the completion of prior by p that no
// admission output changes: a launch of another run or another parent, a run
// that carries no birth, inputs the exact codec refused at phase 0 for a run
// that records its inputs exactly (SealLaunchBirth's refusal), and a launch
// that states another value than prior of a field a run's whole-document save
// never changes once written (writeOnceLaunchFields). It reads and writes
// nothing. The admission (Admit) sets none of the fields it judges, so a
// caller runs it on the frozen launch at phase 0, before any admission
// effect, and LaunchCompletionOf runs it again at the seal.
func CheckLaunchCompletion(p *RunLaunchPreimage, prior *Run) error {
	if p == nil || prior == nil {
		return fmt.Errorf("%w: a completion needs the launch of its attempt and the run it completes", ErrRunLaunchPreimage)
	}
	if p.sealed || !p.exact || !p.submission {
		return fmt.Errorf("%w: run %s: a completion writes an unsealed launch frozen by FreezeRunLaunch that records its submission attempt", ErrRunLaunchPreimage, p.spec.ID)
	}
	if p.spec.Status != "" && p.spec.Status != RunStatusQueued {
		return fmt.Errorf("%w: run %s: a completion is a queued attempt, and this launch is %s", ErrRunLaunchPreimage, p.spec.ID, p.spec.Status)
	}
	if prior.ID != p.spec.ID || prior.ParentRunID != p.launch.ParentRunID {
		return fmt.Errorf("%w: the launch of run %s (parent %q) does not complete run %s (parent %q)", ErrRunLaunchPreimage, p.spec.ID, p.launch.ParentRunID, prior.ID, prior.ParentRunID)
	}
	if prior.BirthID == "" || prior.CASVersion <= 0 || prior.CreatedAt.IsZero() {
		return fmt.Errorf("%w: run %s carries no birth to complete (birth %q, version %d)", ErrRunLaunchPreimage, prior.ID, prior.BirthID, prior.CASVersion)
	}
	if p.inexact != nil {
		if format, err := NormalizeValueFormat(prior.FormatVersion); err != nil || format != LegacyValueFormat {
			return fmt.Errorf("%w, and run %s in format %d × protocol %d records them exactly", p.inexact, prior.ID, prior.FormatVersion, prior.DataProtocol)
		}
	}
	return checkWriteOnceLaunchFields(&p.launch, prior)
}

// writeOnceLaunchFields are the launch fields a run's whole-document save
// keeps once written, whatever the saver carries (FilesystemRunStore.SaveRun,
// the Mongo saveRun): the provenance a run's denied capabilities are read
// back from, the server's push allowance and forge, and the launch-frozen
// outcome contract.
var writeOnceLaunchFields = []string{"Trust", "RepoSHAExpected", "ForkAuthorSubject", "GitPush", "CloneForgeProvider", "RoutingPolicy"}

// checkWriteOnceLaunchFields refuses a completion whose launch states another
// value than prior holds of a write-once launch field prior holds: a
// completion is the same submission, and a save of the run never changes
// that value.
func checkWriteOnceLaunchFields(completed, prior *Run) error {
	c, was := reflect.ValueOf(completed).Elem(), reflect.ValueOf(prior).Elem()
	for _, name := range writeOnceLaunchFields {
		held := was.FieldByName(name)
		if held.IsZero() || reflect.DeepEqual(c.FieldByName(name).Interface(), held.Interface()) {
			continue
		}
		return fmt.Errorf("%w: the completion of run %s states another %s than the run holds, which no save of it changes", ErrRunLaunchPreimage, prior.ID, name)
	}
	return nil
}

// sealedLaunchCompletion is the RunLaunchCompletion SealLaunchCompletion
// returns.
type sealedLaunchCompletion struct {
	mu       sync.Mutex
	run      Run
	encoding []byte
	write    func(context.Context, []byte) error
	written  bool
}

// SealLaunchCompletion is how a RunLaunchCompleter returns its completion:
// completed is the run LaunchCompletionOf resolved, encoding its document's
// one encoding, and write the store's database operations, which receive the
// Write's context and a copy of encoding on every call, and refuse a run that
// no longer stands at prior's version. Sealing p ends its admission.
func SealLaunchCompletion(p *RunLaunchPreimage, completed *Run, encoding []byte, write func(context.Context, []byte) error) (RunLaunchCompletion, error) {
	if p == nil || completed == nil || write == nil || len(encoding) == 0 {
		return nil, fmt.Errorf("%w: an incomplete completion seal", ErrRunLaunchPreimage)
	}
	p.sealed = true
	return &sealedLaunchCompletion{run: *completed, encoding: slices.Clone(encoding), write: write}, nil
}

func (c *sealedLaunchCompletion) Write(ctx context.Context) error {
	if ctx == nil {
		return fmt.Errorf("%w: nil context", ErrInvalidValueFormat)
	}
	if err := c.write(ctx, slices.Clone(c.encoding)); err != nil {
		return err
	}
	c.mu.Lock()
	c.written = true
	c.mu.Unlock()
	return nil
}

func (c *sealedLaunchCompletion) receipt() (*Run, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.written {
		return nil, fmt.Errorf("%w: the completion of run %s was never written", ErrRunLaunchPreimage, c.run.ID)
	}
	r := c.run
	return &r, nil
}

func (c *sealedLaunchCompletion) Encoding() []byte { return slices.Clone(c.encoding) }

// PersistLaunchCompletion completes prior by p on runs under the launch's
// admission, when the launching surface installed a guard (ADR-181 D3, the
// replay invariant). ctx carries the binding of the incarnation prior was
// read as (ObserveRun, or a binding captured from its header):
//
//   - the store seals the completion before the guard: its attempt's instants
//     and its document's one encoding are minted once
//     (RunLaunchCompleter.SealRunLaunchCompletion);
//   - the guard's callback is the sealed completion's Write, which replays
//     only database operations on those same bytes, conditional on prior's
//     version;
//   - the completed run is adopted only once the guard returned nil.
//
// A run written since prior was read refuses the completion with
// ErrRunConflict: the completion writes nothing, and the caller keeps no
// receipt.
func PersistLaunchCompletion(ctx context.Context, runs RunStore, p *RunLaunchPreimage, prior *Run) (*Run, error) {
	if ctx == nil {
		return nil, fmt.Errorf("%w: nil context", ErrInvalidValueFormat)
	}
	completer := AsRunLaunchCompleter(runs)
	if completer == nil {
		return nil, fmt.Errorf("%w: %T completes no launch preimage (RunLaunchCompleter)", ErrValueFormatCapability, runs)
	}
	completion, err := completer.SealRunLaunchCompletion(ctx, p, prior)
	if err != nil {
		return nil, err
	}
	if err := PersistLaunch(ctx, completion.Write); err != nil {
		return nil, err
	}
	return completion.receipt()
}
