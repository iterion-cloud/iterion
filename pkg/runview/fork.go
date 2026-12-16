package runview

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"time"

	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	gitlib "github.com/iterion-cloud/iterion/pkg/git"
	"github.com/iterion-cloud/iterion/pkg/runtime"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// ForkSpec describes a fork request — a "create-an-alternative-future"
// operation that mints a new run id, copies the parent's persisted
// state up to (NodeID, TurnIndex), and parks the new run in a
// resumable state ready for the caller to launch via Resume.
type ForkSpec struct {
	// RunID is the parent run to fork from.
	RunID string
	// NodeID identifies the anchor node (i.e. the node the new run
	// will re-execute from). Required.
	NodeID string
	// TurnIndex selects the per-(node, iter) turn checkpoint to
	// rehydrate from. Negative means "latest available turn for this
	// node". For claude_code the index is always 0 (one TurnCheckpoint
	// per delegate call).
	TurnIndex int
	// RewindCode controls the worktree state of the child run:
	//   - false (default): the child's worktree starts at the parent's
	//     current HEAD (inherit current files).
	//   - true: the child's worktree is reset to the snapshot ref
	//     recorded at (NodeID, iter) — `git reset --hard` semantics
	//     against the per-node snapshot.
	// Phase 2 wires per-node refs; per-turn refs are a Phase 5 polish.
	RewindCode bool
	// ForkName, when non-empty, overrides the auto-generated child
	// name. Cosmetic — the child's id is always a fresh UUID.
	ForkName string
	// NewInputs, when non-nil, replaces the child run's Inputs map
	// (merged onto the parent's). Useful for "fork with a different
	// prompt vars" workflows from the studio's ForkDialog JSON editor.
	//
	// The values an operator CHANGES here cross the same var-constraint gate
	// a launch crosses (`[enum: …]`, `[matching: "<re>"]`) — see
	// gateForkInputs. A value re-sent unchanged does not: the parent was
	// already admitted with it.
	NewInputs map[string]any
	// SourceExpectOrigin is the origin a checked surface admitted for RunID,
	// the source: the run Fork loads is verified against it before the child
	// exists. The child is created unbound. The zero value is unchecked.
	SourceExpectOrigin ActionOrigin
}

// ForkResult is the response shape returned to HTTP / CLI callers.
type ForkResult struct {
	NewRunID    string            `json:"new_run_id"`
	ParentRunID string            `json:"parent_run_id"`
	ForkAnchor  *store.ForkAnchor `json:"fork_anchor,omitempty"`
	// Notes carries what the fork decided that the caller must see: typed
	// admissions granted without a verdict (the unverifiable-source case:
	// values admitted without a pre-check, which the child's first resume
	// judges against the var constraints), and each key pin of the parent the
	// fork dropped because its key no longer exists (dropSweptKeyPins). Empty
	// for a fork that checked every supplied value and dropped no pin.
	Notes []string `json:"notes,omitempty"`
}

// ErrForkOfLegacyRun refuses the fork of a legacy run on a store whose birth
// policy births Exact runs (ADR-181 D5b): a fork child shares its parent's
// binding, and that store births no legacy run. The refusal also wraps
// store.ErrBirthRefused and comes before any write: the operator relaunches
// the run's workflow instead.
var ErrForkOfLegacyRun = errors.New("runview: a legacy run is not forked on a store that births Exact runs")

// ErrForkWithoutClone refuses, on a store whose birth policy births Exact
// runs, the fork of a parent carrying a commit pin, a push allowance or a
// forge provider whose fork re-executes without cloning its repository (the
// worktree and local arms): an Exact child takes that clone provenance from
// its parent at its birth (store.ChildTrustFromParent), and a pin with no
// clone to certify is one the runner refuses. The run's state, not a server
// fault: the refusal comes before any write, and the operator relaunches the
// run instead.
var ErrForkWithoutClone = errors.New("runview: a run whose child inherits its clone provenance is not forked onto a workspace that does not clone")

// Fork mints a new run id, copies the parent's persisted state up to
// (NodeID, TurnIndex), and writes a synthetic Checkpoint anchored
// there. The child run lands in the `cancelled` status so the
// existing Resume dispatch can pick it up via resumeFromFailure — the
// caller (CLI / HTTP) calls Resume separately when ready to actually
// execute the fork.
//
// The child is born through the birth port, under the store's birth policy
// read before any effect (ADR-181 D4, D5b):
//   - on a store that births legacy (every release build) the child is born
//     a legacy root, as CreateRun births it, and the fork then saves the
//     whole child document, its parent link included;
//   - on a store that births Exact the parent is read through the read door
//     (store.ObserveRun) and the child is born Exact × Incarnation from its
//     launch preimage, every fact the fork carries stated there and its
//     binding the parent's, derived inside the port. The checkpoint, the
//     retained artifacts and the parked status reach it through their
//     granular writers, never through a save of the born document. A legacy
//     parent is refused there (ErrForkOfLegacyRun), and so is a parent whose
//     clone provenance its child would inherit on a workspace that does not
//     clone (ErrForkWithoutClone).
//
// Returns ForkResult on success. A refusal comes before any persistence, and
// a failure after the birth retires the child it made (store.DeleteRun), so
// a failed Fork leaves the parent untouched and no child run listed. On the
// filesystem store the retired Exact child leaves what DeleteRun leaves of
// any Exact run: its tombstone (runs/<child>/.deleted, reaped by `iterion
// runs prune`) and its incarnation namespace under .run-data-v1, the
// retained artifacts the fork copied into it included, which stay on disk
// with no run to list them. DeleteRun empties the run's directory alone, and
// no store API removes an incarnation namespace or an artifact; the fork
// removes no path of the store itself.
func (s *Service) Fork(ctx context.Context, spec ForkSpec) (*ForkResult, error) {
	if spec.RunID == "" {
		return nil, errors.New("runview: fork: run_id is required")
	}
	if spec.NodeID == "" {
		return nil, errors.New("runview: fork: node_id is required")
	}
	policy, err := store.BirthPolicyOf(ctx, s.store)
	if err != nil {
		return nil, fmt.Errorf("runview: fork: %w", err)
	}
	exact := policy == store.ExactBirths
	// Every read of the parent is made under parentCtx: on a store that
	// births Exact, bound to the binding the read door observed, which the
	// child's birth inherits, the record read without the parent's write
	// lock since the fork writes nothing to it; elsewhere the caller's own,
	// as the fork has always read a legacy parent.
	parentCtx := ctx
	var parent *store.Run
	if exact {
		parentCtx, parent, err = store.ObserveRun(store.WithoutRunDataBinding(ctx), s.store, spec.RunID, store.LockFreeObservation())
	} else {
		parent, err = s.store.LoadRun(ctx, spec.RunID)
	}
	if err != nil {
		return nil, fmt.Errorf("load parent run: %w", err)
	}
	if err := spec.SourceExpectOrigin.Verify(parent); err != nil {
		return nil, fmt.Errorf("runview: fork: %w", err)
	}
	if exact {
		if err := exactForkRefusal(parent); err != nil {
			return nil, err
		}
	}
	turnStore := store.AsTurnStore(s.store)
	if turnStore == nil {
		return nil, fmt.Errorf("runview: fork: backend store does not support turn checkpoints")
	}
	var turn *store.TurnCheckpoint
	if spec.TurnIndex < 0 {
		turn, err = turnStore.LatestTurn(parentCtx, spec.RunID, spec.NodeID)
	} else {
		// Resolve the turn at TurnIndex on the highest loop iteration that has
		// one. A node inside a loop may only have a checkpoint at this turn on
		// iter > 0, so the old hardcoded loop_iter=0 spuriously failed with
		// ErrTurnNotFound for any forked-at-explicit-turn looped node.
		turn, err = turnStore.LoadTurnAtIndex(parentCtx, spec.RunID, spec.NodeID, spec.TurnIndex)
	}
	if err != nil {
		return nil, fmt.Errorf("load turn checkpoint: %w", err)
	}
	if turn == nil {
		return nil, fmt.Errorf("runview: fork: no turn checkpoint at node=%s turn=%d", spec.NodeID, spec.TurnIndex)
	}
	childID, err := store.GenerateRunID()
	if err != nil {
		return nil, fmt.Errorf("generate child run id: %w", err)
	}
	// The var-constraint gate, on the ONE surface that writes operator var
	// values into a run without entering Engine.Run. Before the birth, so a
	// refusal leaves nothing behind and the atomic contract is untouched: the
	// caller receives no child id, still nothing behind. The child inherits
	// the parent's publish grant from the record; a value sent under that
	// name — the mask the fork dialog was shown — is not it.
	//
	// The delta the operator supplied is RECORDED on the child
	// (store.Run.ForkSuppliedInputs): the child's first resume judges exactly
	// those keys against the workflow it compiles — the gate this surface
	// skips. A fork of a fork carries the parent's own unjudged keys forward,
	// so no value an operator supplied rides an unjudged chain into a run
	// that never judges it.
	spec.NewInputs = store.DropServerMintedVars(spec.NewInputs)
	changed, note, err := s.gateForkInputs(parent, spec.NewInputs)
	if err != nil {
		return nil, err
	}
	inputs := map[string]any{}
	for k, v := range parent.Inputs {
		inputs[k] = v
	}
	for k, v := range spec.NewInputs {
		inputs[k] = v
	}
	child := &store.Run{ID: childID, WorkflowName: parent.WorkflowName, Inputs: inputs}
	// childCtx is the context every access to the child is made under: the
	// caller's own for a legacy child, as the fork has always written it
	// (an unchecked request makes no bound store access); the one its birth
	// bound to it for an Exact child.
	childCtx := ctx
	born, worktreeAdded, forkComplete := false, false, false
	// From the birth on, every error must undo the provisional child. Fork's
	// public contract is atomic: callers receive no child id on failure, so a
	// running run or linked worktree left behind would be unreachable garbage.
	// DeleteRun is deliberately called at the store layer because this is an
	// internal rollback of a not-yet-published run, not an operator deletion.
	defer func() {
		if forkComplete || !born {
			return
		}
		cleanupCtx := context.WithoutCancel(childCtx)
		if worktreeAdded {
			wtCtx, cancel := context.WithTimeout(cleanupCtx, 30*time.Second)
			cmd := exec.CommandContext(wtCtx, "git", gitlib.NoRunHooks("-C", child.RepoRoot, "worktree", "remove", "--force", child.WorkDir)...)
			cmd.Env = gitlib.SanitizeEnv(os.Environ())
			_, _ = cmd.CombinedOutput()
			cancel()
		}
		_ = s.store.DeleteRun(cleanupCtx, childID)
	}()
	if !exact {
		// A legacy child is born first, a root as CreateRun births it, the
		// binding the store's policy gives (store.NewRunInvocation): the
		// fork's facts, its parent link included, reach it through the save
		// below. Born as a child, it would take the parent's commit pin from
		// the store, which keeps a pin once written, on arms that do not
		// clone.
		invocation, err := store.PrepareRunInvocation(ctx, s.store, store.NewRunInvocation{Spec: store.RunCreateSpec{ID: childID, WorkflowName: parent.WorkflowName, Inputs: inputs}})
		if invocation.OwnedBirth {
			born, child = true, invocation.Run
		}
		if err != nil {
			return nil, fmt.Errorf("create child run: %w", err)
		}
		if format, protocol := store.LegacyBirths.Binding(); store.ValueFormat(child.FormatVersion) != format || child.DataProtocol != protocol {
			// Retired under the binding it was born with.
			childCtx = invocation.Context
			return nil, fmt.Errorf("runview: fork: child run %s was born format %d × protocol %d: the store's birth policy moved since the fork read it legacy: %w", childID, child.FormatVersion, child.DataProtocol, store.ErrBirthRefused)
		}
	}
	// Every fact the fork carries is stated on child here, which is the born
	// legacy child, or the Exact child's launch, born below. Nothing here
	// writes: the worktree itself is added once the child is born
	// (addForkWorktree).
	// Mirror the parent's launch-time metadata so resume can pick up
	// the workflow source + bundle without re-supplying.
	child.FilePath = parent.FilePath
	child.WorkflowHash = parent.WorkflowHash
	// … and the source it executed, file by file, so `rewind --auto` on
	// the child diffs against what the child actually runs.
	child.WorkflowSource = parent.WorkflowSource
	child.WorkflowSources = slices.Clone(parent.WorkflowSources)
	child.ArtifactCompatibilityRevision = parent.ArtifactCompatibilityRevision
	child.Preset = parent.Preset
	child.BundleHash = parent.BundleHash
	child.BundlePath = parent.BundlePath
	child.BundleName = parent.BundleName
	child.BundleVersion = parent.BundleVersion
	child.BundleWorkflow = parent.BundleWorkflow
	child.BundleDisplayName = parent.BundleDisplayName
	// The bot that served the launch, whatever the workspace arm below: a
	// cloud resume reads them to tell a bot's run from a loose `.bot` (a run
	// that carries none of them resumes on its recorded text, without the
	// bot's bundle), and re-resolves a stored bot's row from its tenant.
	child.BotID = parent.BotID
	child.BotSourceTier = parent.BotSourceTier
	child.BotSourceTenant = parent.BotSourceTenant
	child.LaunchEnv = parent.LaunchEnv
	child.IterionVersion = parent.IterionVersion
	child.TenantID = parent.TenantID
	child.OwnerID = parent.OwnerID
	// The frozen pool stamp travels with the fork: the child executes where
	// the parent would, and a child doc reading unmapped would later hit the
	// resume refusal (team mapping ≠ child stamp) with no recovery path.
	child.RunnerPool = parent.RunnerPool
	// The frozen gateway stamp rides the same carriage: the child is funded
	// by the credential that funded the parent, and a child doc left
	// unstamped would re-derive (or lose) the pair on resume.
	child.ContentBoundary = parent.ContentBoundary
	// So does the rest of the launch-frozen credential frame every resume
	// replays (SubmitResume reads each off the document): the webhook's key
	// pins — the stamp names the pinned key, and a child without the pin
	// would seal another key under it (ADR-131 §6) —, the routing policy
	// (allowlist and pair order, ADR-129 §5: nil reads as the package
	// defaults), the pinned providers (empty reads as the one-key-per-family
	// fill) and the attached pool (ADR-164).
	child.KeyOverrides = maps.Clone(parent.KeyOverrides)
	droppedPins := s.dropSweptKeyPins(ctx, parent, child)
	child.LLMRoutePolicy = parent.LLMRoutePolicy
	child.PinnedProviders = slices.Clone(parent.PinnedProviders)
	child.PoolAttachment = parent.PoolAttachment
	// The run policy rides the frame like the routing and pool policies:
	// a fork child pauses with its parent's warm window (ADR-183).
	if parent.RunPolicy != nil {
		policy := *parent.RunPolicy
		policy.Sources = maps.Clone(parent.RunPolicy.Sources)
		child.RunPolicy = &policy
	}
	// The override rows the parent executed with — its launch rows folded
	// over its routing policy's cells — are what every resume replays and
	// what the resume's walk reads, so the child dispatches and seals as the
	// parent did. The raw launch rows ride beside them for the subbot
	// children of the child's tree.
	child.ModelOverrides = slices.Clone(parent.ModelOverrides)
	child.LaunchModelOverrides = slices.Clone(parent.LaunchModelOverrides)
	// The run-level override choices ride too: the fork child is the
	// recovery path of the parent run, and an operator who killed codemode
	// (or pinned the permission gate) at launch expects the child to start
	// from THAT decision, not from the authored DSL the child's empty doc
	// would replay (found by tour 2 — the permission half is a pre-existing
	// hole of the same shape; both fixed here).
	child.PermissionOverride = parent.PermissionOverride
	child.CodemodeOverride = parent.CodemodeOverride
	child.CodemodeBoundsOverride = parent.CodemodeBoundsOverride
	if spec.ForkName != "" {
		child.Name = spec.ForkName
	} else {
		child.Name = fmt.Sprintf("%s · fork @ %s", parent.Name, spec.NodeID)
	}
	child.ForkedFrom = parent.ID
	child.ParentRunID = parent.ID
	// The unjudged var keys ride the fork chain until a resume judges them:
	// the operator's delta, plus any keys this parent inherited unjudged from
	// its own fork (they are absent from `changed` exactly when the child
	// re-sends the same value — which is not a verdict on it).
	child.ForkSuppliedInputs = unjudgedForkKeys(parent, changed)
	// A fork REPLACES the parent's future — it is the recovery path for a
	// run that can no longer continue — so it inherits the ISSUE
	// provenance (typically the board issue the parent was dispatched
	// from). Without this the pipeline card keeps pointing at the dead
	// parent forever, with no way to re-attach the live fork.
	//
	// Only the issue fields travel, and only when there IS an issue:
	//   - Kind is the parent's TRIGGER classification, not provenance —
	//     carrying it would make deriveSourceKind report the fork as
	//     "dispatcher"/"schedule" instead of "fork" (the board-launch
	//     path deliberately leaves it empty for the same reason, see
	//     pkg/server/pipeline_admission.go);
	//   - ScheduleID/ScheduleName feed the schedgate overlap gate
	//     (ListRunsBySchedule), so a live recovery fork would otherwise
	//     silently skip every subsequent tick of its schedule
	//     (overlap: skip, the default) — or be cancelled by it
	//     (overlap: supersede).
	if parent.Source != nil && parent.Source.IssueID != "" {
		child.Source = &store.RunSource{
			IssueID:         parent.Source.IssueID,
			IssueIdentifier: parent.Source.IssueIdentifier,
			IssueTitle:      parent.Source.IssueTitle,
		}
	}
	child.ForkAnchor = &store.ForkAnchor{
		NodeID:     spec.NodeID,
		LoopIter:   turn.LoopIter,
		TurnIndex:  turn.TurnIndex,
		RewindCode: spec.RewindCode,
	}
	child.SourceHash = parent.WorkflowHash
	// Rewind code: build a child worktree at the snapshot ref or at
	// parent.HEAD. Best-effort — failure of the worktree-side step
	// fails the whole fork (the child is meaningless without a code
	// landing spot).
	// Provenance first, and OUTSIDE the three-way branch: who wrote the
	// parent's code is a fact about the parent, not about how its workspace
	// was materialised. Every branch below produces a child that re-executes
	// that same code — a worktree of it, its own clone of it, or the parent's
	// own directory — so a child that loses the marker re-resolves the
	// tenant's secrets and can be handed a publish grant, whichever branch it
	// took. Inside the repo-targeted branch this was carried; the worktree
	// branch (checked FIRST, and taken by any workflow declaring
	// `worktree: auto`) and the local branch silently dropped it. The fork
	// author's metering subject rides the same carrier: the child of a fork
	// run is that author's spend, and every gated resume of it re-meters the
	// SAME bound the parent's launch entered.
	store.InheritTrustAndAuthor(child, parent)
	if parent.Worktree {
		newWtPath, err := forkWorktreePath(parent, s.store.Root(), child.ID)
		if err != nil {
			return nil, fmt.Errorf("fork worktree: %w", err)
		}
		child.Worktree = true
		child.WorkDir = newWtPath
		child.RepoRoot = parent.RepoRoot
		child.BaseCommit = parent.BaseCommit
	} else if parent.RepoURL != "" {
		// Repo-targeted parent (cloud): the child's workspace is ITS OWN
		// clone, made by the runner at resume (prepareRepoWorkspace reads
		// the message's RepoURL — the resume publisher copies it from this
		// run doc). Carry the clone coordinates and the pinned secret
		// overrides; NEVER inherit the parent's WorkDir — that is another
		// pod's ephemeral, already-wiped clone path, and the fork then
		// dies in "populate workspace: read workspace source …: no such
		// file or directory".
		child.RepoURL = parent.RepoURL
		child.RepoSHA = parent.RepoSHA
		child.ProjectPath = parent.ProjectPath
		child.SecretOverrides = parent.SecretOverrides
		// The pin belongs HERE and not above the branch, beside the
		// RepoURL/RepoSHA it certifies. Hoisted, it produced a child with an
		// admitted commit and nothing to clone — a document the runner
		// refuses outright, manufactured by the very commit that added the
		// refusal. On the worktree and local arms there is no clone and no
		// fetch, so there is nothing for a pin to certify: the child
		// re-executes a tree already materialised from the parent's own
		// verified checkout. Trust stays hoisted — it has no such
		// precondition, and the child inherits every withdrawal.
		child.RepoSHAExpected = parent.RepoSHAExpected
		// The child re-executes the parent's bot on the parent's repository:
		// it pushes what the parent's launch was allowed to push, and binds
		// its clone credential to the same lane provider, as stored — never
		// re-derived.
		if parent.GitPush != nil {
			gp := *parent.GitPush
			child.GitPush = &gp
		}
		child.CloneForgeProvider = parent.CloneForgeProvider
	} else {
		// Non-worktree local parent: child inherits the parent's WorkDir
		// (typically the user's cwd). Rewind is meaningless; ignore
		// spec.RewindCode silently.
		child.WorkDir = parent.WorkDir
	}
	checkpoint, err := forkCheckpoint(parentCtx, turnStore, parent, spec, turn)
	if err != nil {
		return nil, err
	}
	if exact {
		// The facts the fork carries are the child's launch: it is born with
		// them, Exact × Incarnation, its binding its parent's, which
		// parentCtx carries into the port (ADR-181 D4). Nothing re-saves the
		// born document. The launch is frozen without the forker's identity
		// (forkLaunchContext): the child keeps its parent's tenant and owner.
		launchCtx, err := forkLaunchContext(parentCtx, parent.ID)
		if err != nil {
			return nil, fmt.Errorf("runview: fork: launch of run %s: %w", childID, err)
		}
		preimage, err := store.FreezeRunLaunch(launchCtx, child)
		if err != nil {
			return nil, fmt.Errorf("runview: fork: launch preimage of run %s: %w", childID, err)
		}
		invocation, err := store.PrepareRunInvocation(parentCtx, s.store, store.LaunchBirthInvocation{Preimage: preimage})
		if invocation.OwnedBirth {
			born, child, childCtx = true, invocation.Run, invocation.Context
		}
		if err != nil {
			return nil, fmt.Errorf("create child run: %w", err)
		}
	}
	if child.Worktree {
		// A fork materialises a checkout without entering Engine.Run, so it
		// must ask the same shared-pool bound itself before growing the pool.
		// Cleanup remains best-effort and can never fail the requested fork.
		runtime.EnforceWorktreePoolBound(ctx, s.store.Root(), s.logger)
		if err := addForkWorktree(parent, spec, turn, child.WorkDir); err != nil {
			return nil, fmt.Errorf("fork worktree: %w", err)
		}
		worktreeAdded = true
	}
	// Provenance is useful only while it remains resolvable in the child's
	// run namespace. Copy every retained exact revision and its transitive
	// contract dependencies before the child is parked for resume.
	exactArtifacts, inferredArtifacts := forkArtifactRevisions(checkpoint)
	if err := copyForkArtifacts(parentCtx, childCtx, s.store, parent.ID, child.ID, exactArtifacts, inferredArtifacts); err != nil {
		return nil, fmt.Errorf("copy retained artifacts: %w", err)
	}
	if exact {
		if err := s.parkExactForkChild(childCtx, child, checkpoint); err != nil {
			return nil, err
		}
	} else {
		// WriteArtifact maintains the child run's artifact index and advances
		// its CAS version. Refresh both fields before the full-document save
		// so the fork cannot overwrite that index or conflict with its own
		// artifact copy.
		persistedChild, err := s.store.LoadRun(childCtx, child.ID)
		if err != nil {
			return nil, fmt.Errorf("reload child after copying retained artifacts: %w", err)
		}
		child.CASVersion = persistedChild.CASVersion
		child.ArtifactIndex = maps.Clone(persistedChild.ArtifactIndex)
		child.Checkpoint = checkpoint
		// Park the child as "cancelled" so the existing resumeFromFailure
		// dispatch picks it up unchanged. Caller posts /resume separately.
		child.Status = store.RunStatusCancelled
		child.UpdatedAt = time.Now().UTC()
		if err := s.store.SaveRun(childCtx, child); err != nil {
			return nil, fmt.Errorf("save child run: %w", err)
		}
		if err := s.store.SaveCheckpoint(childCtx, child.ID, child.Checkpoint); err != nil {
			return nil, fmt.Errorf("save child checkpoint: %w", err)
		}
	}
	forkComplete = true
	result := &ForkResult{
		NewRunID:    child.ID,
		ParentRunID: parent.ID,
		ForkAnchor:  child.ForkAnchor,
	}
	if note != "" {
		result.Notes = []string{note}
		if s.logger != nil {
			s.logger.Warn("runview: fork %s of %s admitted unverifiable new_inputs: %s", child.ID, parent.ID, note)
			s.logger.Warn("runview: fork %s records ForkSuppliedInputs=%v — the child's first resume judges them against the var constraints", child.ID, child.ForkSuppliedInputs)
		}
	}
	for _, dropped := range droppedPins {
		result.Notes = append(result.Notes, dropped)
		if s.logger != nil {
			s.logger.Warn("runview: fork %s of %s: %s", child.ID, parent.ID, dropped)
		}
	}
	return result, nil
}

// exactForkRefusal is what a store that births Exact refuses of a fork,
// before any effect: a legacy parent (ErrForkOfLegacyRun, D5b), and a parent
// carrying a commit pin, a push allowance or a forge provider whose fork
// re-executes without cloning its repository (the worktree and local arms,
// ErrForkWithoutClone).
// An Exact child takes that clone provenance from its parent at its birth
// (store.ChildTrustFromParent), and the fork carries it onto the re-clone
// arm only: a pin with no clone to certify is one the runner refuses.
func exactForkRefusal(parent *store.Run) error {
	format, protocol := store.ExactBirths.Binding()
	if store.ValueFormat(parent.FormatVersion) != format || parent.DataProtocol != protocol {
		return fmt.Errorf("%w: run %s is bound format %d × protocol %d, and this store births format %d × protocol %d only: relaunch its workflow instead of forking it: %w", ErrForkOfLegacyRun, parent.ID, parent.FormatVersion, parent.DataProtocol, format, protocol, store.ErrBirthRefused)
	}
	if (parent.Worktree || parent.RepoURL == "") && (parent.RepoSHAExpected != "" || parent.GitPush != nil || parent.CloneForgeProvider != "") {
		return fmt.Errorf("%w: run %s carries a commit pin, a push allowance or a forge provider, which an Exact child inherits from its parent, and its fork re-executes without cloning its repository (only a repo-targeted run, its repository cloned again at the child's resume, forks with them): relaunch it instead of forking it", ErrForkWithoutClone, parent.ID)
	}
	return nil
}

// forkLaunchContext is the context an Exact fork child's launch is frozen
// under: the run data binding and the value format parentCtx carries for the
// parent, which the child shares (ADR-181 D4), and nothing else. Phase 0
// stamps a launch that names no tenant with the principal of its context
// (store.FreezeRunLaunch): under the forker's identity, the child of a
// tenantless parent would be born into the forker's tenant, under the
// forker's ownership. A fork never moves a run: the child's launch names its
// parent's tenant and owner, empty ones included, as the legacy child's save
// does; a store that stamps an empty tenant at its insert (Mongo) stamps the
// two children alike. The freeze reads values only, so the context keeps no
// deadline; parentCtx's own is checked here.
func forkLaunchContext(parentCtx context.Context, parentID string) (context.Context, error) {
	if err := parentCtx.Err(); err != nil {
		return nil, err
	}
	binding, bound := store.RunDataBindingFrom(parentCtx)
	if !bound {
		return nil, fmt.Errorf("the read of parent %s bound no run data binding: %w", parentID, store.ErrRunDataBindingRequired)
	}
	if err := store.RequireRunValueFormat(parentCtx, parentID); err != nil {
		return nil, fmt.Errorf("the read of parent %s bound no value format: %w", parentID, err)
	}
	format, err := store.ValueFormatForWrite(parentCtx, parentID)
	if err != nil {
		return nil, fmt.Errorf("the value format of parent %s: %w", parentID, err)
	}
	ctx, err := store.WithRunDataBinding(context.Background(), binding)
	if err != nil {
		return nil, fmt.Errorf("bind the data binding of parent %s: %w", parentID, err)
	}
	ctx, err = store.WithRunValueFormat(ctx, store.RunValueFormat{RunID: parentID, Format: format})
	if err != nil {
		return nil, fmt.Errorf("bind the value format of parent %s: %w", parentID, err)
	}
	return ctx, nil
}

// forkCheckpoint is the child's synthetic checkpoint, anchoring the engine at
// spec.NodeID: the engine's resumeFromFailure path re-executes NodeID first,
// then walks downstream. It reads the parent's turn messages and its pause
// node's latest turn under ctx, and writes nothing.
func forkCheckpoint(ctx context.Context, turnStore store.TurnStore, parent *store.Run, spec ForkSpec, turn *store.TurnCheckpoint) (*store.Checkpoint, error) {
	artifactRevisionsKnown := parent.Checkpoint != nil && parent.Checkpoint.ArtifactRevisionsKnown
	artifactsKnown := parent.Checkpoint != nil && parent.Checkpoint.ArtifactsKnown
	cp := &store.Checkpoint{
		NodeID:                 spec.NodeID,
		Outputs:                copyOutputs(parent.Checkpoint),
		LoopCounters:           copyLoopCounters(parent.Checkpoint, spec.NodeID, turn.LoopIter),
		ArtifactVersions:       copyArtifactVersions(parent.Checkpoint),
		Artifacts:              copyArtifacts(parent.Checkpoint),
		ArtifactOwners:         copyArtifactOwners(parent.Checkpoint),
		ArtifactsKnown:         artifactsKnown,
		ArtifactRevisions:      copyArtifactRevisions(parent.Checkpoint),
		ArtifactRevisionsKnown: artifactRevisionsKnown,
		Vars:                   copyVars(parent.Checkpoint),
		BackendName:            turn.Backend,
		BackendSessionID:       turn.SessionID,
		SessionLedger:          forkSessionLedger(parent.Checkpoint, turn),
		// The anchor re-executes first, so it needs the incoming state an
		// ordinary resume would rebuild it from: which edges fired into it,
		// and the floor a stabilized fan-out left it. Only the anchor's own
		// entries travel — the child never re-runs what sat below it, so
		// carrying more could only resurrect a selection nothing remakes.
		SelectedIncoming: copySelectedIncomingFor(parent.Checkpoint, spec.NodeID),
		SettledIncoming:  copySettledIncomingFor(parent.Checkpoint, spec.NodeID),
	}
	// Claw rehydration: when the turn checkpoint has a MessagesRef
	// (i.e. the parent was running on the claw backend), load the
	// sibling messages.json blob and pin it to the checkpoint so the
	// child run's first delegate call replays the conversation.
	// claude_code skips this — the CLI owns its own session jsonl,
	// and BackendSessionID alone is the rehydration anchor.
	if turn.Backend == delegate.BackendClaw && turn.MessagesRef != "" {
		msgBytes, mErr := turnStore.LoadTurnMessages(ctx, parent.ID, spec.NodeID, turn.LoopIter, turn.TurnIndex)
		if mErr != nil {
			return nil, fmt.Errorf("load turn messages for claw rehydration: %w", mErr)
		}
		cp.BackendConversation = msgBytes
		// The stranding fact travels with the conversation (#2461): when the
		// parent's pause checkpoint says these turns are a stranded crossing's
		// own, the child's resumed crossing keeps its captures out of the
		// session store too. The asymmetry is deliberate — a false positive
		// costs one capture the child's fresh store never accumulates; a
		// false negative repeats the session replacement the field closes.
		// Scoped to the pause's own anchor: the stranded conversation is the
		// pause node's LAST turns, so the child inherits the fact only when
		// it re-executes exactly that turn. Any other anchor — another node,
		// or an earlier turn of the pause node — pins a conversation that
		// joined the session normally, and stamping it stranded would have
		// OnSessionCapture silently refuse the child's legitimate captures.
		if parent.Checkpoint != nil && parent.Checkpoint.BackendSessionStranded &&
			spec.NodeID == parent.Checkpoint.NodeID {
			anchorsCrossing, anchorsErr := anchorsThePauseNodesLatestTurn(ctx, turnStore, parent.ID, turn)
			if anchorsErr != nil {
				return nil, anchorsErr
			}
			if anchorsCrossing {
				cp.BackendSessionStranded = true
			}
		}
	}
	// Drop the forked node's existing output and every logical binding that
	// may have come from it so re-execution starts fresh. Besides explicit
	// owners/revisions, compatibility checkpoints can contain an ownerless
	// artifact whose value equals the anchor output. That equality may be
	// ambiguous when another node returned the same value, but retaining it is
	// unsafe: the checkpoint would make stale anchor work authoritative and a
	// later resume could assign it to the peer. Invalidate conservatively.
	invalidateForkAnchorArtifacts(cp, spec.NodeID)
	runtime.CompactCheckpointArtifactValues(cp)
	return cp, nil
}

// parkExactForkChild parks an Exact fork child for its resume through the
// granular writers, under ctx, the child's birth binding: its status, from
// the status it was born with to cancelled, which the existing
// resumeFromFailure dispatch picks up unchanged, then its checkpoint. The
// order is load-bearing: a transition to a status that carries no pause
// pointer strips the pointer off the checkpoint it finds
// (store.RunStatus.CarriesPausePointer), and on Mongo that strip unsets the
// checkpoint's interaction_questions, a payload key every Exact checkpoint
// record carries, leaving a record no read decodes. Parked first, the child
// holds no checkpoint to strip. The born document is never saved whole: its
// launch is immutable (ADR-181 D3).
func (s *Service) parkExactForkChild(ctx context.Context, child *store.Run, checkpoint *store.Checkpoint) error {
	parked, err := s.store.UpdateRunStatusIf(ctx, child.ID, store.RunStatusCancelled, "", []store.RunStatus{child.Status})
	if err != nil {
		return fmt.Errorf("park child run: %w", err)
	}
	if !parked {
		return fmt.Errorf("runview: fork: child run %s left its birth status %s before the fork parked it", child.ID, child.Status)
	}
	if err := s.store.SaveCheckpoint(ctx, child.ID, checkpoint); err != nil {
		return fmt.Errorf("save child checkpoint: %w", err)
	}
	return nil
}

// dropSweptKeyPins applies the credential sweep's rule to the key pins a fork
// copies: a pin whose key row no longer exists is the explicit clear, not a
// replacement (pkg/server's sweep clears the webhook's and the subscription's
// pins at the key's deletion; the parent's document keeps its frozen copy).
// The child — the recovery path of a run that cannot continue — would
// otherwise replay a pin no resume can honour: a gateway pin is exclusive, so
// every resume of it would be refused. Each dropped pin is returned as the
// fork's note. A pin the store cannot answer for is kept, said in the log:
// the child's resume then names it.
func (s *Service) dropSweptKeyPins(ctx context.Context, parent, child *store.Run) []string {
	if s.forkKeyPinCheck == nil || len(child.KeyOverrides) == 0 {
		return nil
	}
	providers := slices.Sorted(maps.Keys(child.KeyOverrides))
	var notes []string
	for _, prov := range providers {
		keyID := child.KeyOverrides[prov]
		exists, err := s.forkKeyPinCheck(ctx, parent.TenantID, keyID)
		switch {
		case err != nil:
			if s.logger != nil {
				s.logger.Warn("runview: fork of %s: the %s key pin %s could not be checked (%v) — kept: the child's resume names it if its key is gone", parent.ID, prov, keyID, err)
			}
		case !exists:
			delete(child.KeyOverrides, prov)
			notes = append(notes, fmt.Sprintf("the parent's %s key pin %s was dropped: its key no longer exists (deleted since the pin was written — a swept pin is the explicit clear), so the child's routes take the team's current key", prov, keyID))
		}
	}
	return notes
}

func invalidateForkAnchorArtifacts(cp *store.Checkpoint, nodeID string) {
	if cp == nil {
		return
	}
	anchorOutput, hasAnchorOutput := cp.Outputs[nodeID]
	for logicalRef, owner := range cp.ArtifactOwners {
		if owner != nodeID {
			continue
		}
		delete(cp.Artifacts, logicalRef)
		delete(cp.ArtifactOwners, logicalRef)
		delete(cp.ArtifactRevisions, logicalRef)
	}
	for logicalRef, revision := range cp.ArtifactRevisions {
		if revision.NodeID != nodeID {
			continue
		}
		delete(cp.Artifacts, logicalRef)
		delete(cp.ArtifactOwners, logicalRef)
		delete(cp.ArtifactRevisions, logicalRef)
	}
	for logicalRef, value := range cp.Artifacts {
		owner := cp.ArtifactOwners[logicalRef]
		revision, exact := cp.ArtifactRevisions[logicalRef]
		ownedByAnchor := owner == nodeID || (exact && revision.NodeID == nodeID)
		ownerlessAnchorValue := owner == "" && !exact && hasAnchorOutput && runtime.ArtifactValuesEqual(value, anchorOutput)
		if !ownedByAnchor && !ownerlessAnchorValue {
			continue
		}
		delete(cp.Artifacts, logicalRef)
		delete(cp.ArtifactOwners, logicalRef)
		delete(cp.ArtifactRevisions, logicalRef)
	}
	delete(cp.Outputs, nodeID)
}

// forkWorktreePath is where the child run's worktree is added: under the
// store, named for the child. The parent must record its repository root.
func forkWorktreePath(parent *store.Run, storeRoot, childID string) (string, error) {
	if parent.RepoRoot == "" {
		return "", fmt.Errorf("parent run has no repo root recorded — cannot fork worktree")
	}
	newWtPath, err := filepath.Abs(filepath.Join(storeRoot, "worktrees", childID))
	if err != nil {
		return "", fmt.Errorf("resolve new worktree path: %w", err)
	}
	return newWtPath, nil
}

// addForkWorktree materialises the child run's worktree at newWtPath. With
// RewindCode=true the worktree is created at the per-node snapshot
// ref; otherwise it's created at the parent's current HEAD (inherit
// current files). A missing snapshot ref produces a clean
// `git worktree add` error — callers see it instead of a silent
// HEAD fallback.
func addForkWorktree(parent *store.Run, spec ForkSpec, turn *store.TurnCheckpoint, newWtPath string) error {
	target := "HEAD"
	if spec.RewindCode {
		target = store.NodeSnapshotRef(parent.ID, spec.NodeID, turn.LoopIter)
	}
	// Bounded: this runs synchronously inside the fork HTTP handler; a
	// wedged git process (stale index.lock, a hung filter) would
	// otherwise pin the request goroutine forever.
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	// The parent's repository is a run's: its post-checkout hook would run in
	// the child's tree as it is checked out.
	wtCmd := exec.CommandContext(ctx, "git", gitlib.NoRunHooks("-C", parent.RepoRoot, "worktree", "add", newWtPath, target)...)
	// -C names the repository; an inherited GIT_DIR would override it.
	wtCmd.Env = gitlib.SanitizeEnv(os.Environ())
	out, err := wtCmd.CombinedOutput()
	if err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			return fmt.Errorf("git worktree add %s %s: timed out", newWtPath, target)
		}
		return fmt.Errorf("git worktree add %s %s: %w\noutput: %s", newWtPath, target, err, out)
	}
	return nil
}

func copyOutputs(cp *store.Checkpoint) map[string]map[string]any {
	if cp == nil {
		return map[string]map[string]any{}
	}
	out := make(map[string]map[string]any, len(cp.Outputs))
	for k, v := range cp.Outputs {
		out[k] = maps.Clone(v)
	}
	return out
}

func copyLoopCounters(cp *store.Checkpoint, anchorNode string, anchorIter int) map[string]int {
	out := map[string]int{}
	if cp != nil {
		out = maps.Clone(cp.LoopCounters)
		if out == nil {
			out = map[string]int{}
		}
	}
	if anchorIter > 0 {
		out[anchorNode] = anchorIter
	}
	return out
}

func copyArtifactVersions(cp *store.Checkpoint) map[string]int {
	if cp == nil {
		return map[string]int{}
	}
	if out := maps.Clone(cp.ArtifactVersions); out != nil {
		return out
	}
	return map[string]int{}
}

func copyArtifacts(cp *store.Checkpoint) map[string]map[string]any {
	if cp == nil {
		return map[string]map[string]any{}
	}
	out := make(map[string]map[string]any, len(cp.Artifacts))
	for k, v := range cp.Artifacts {
		out[k] = maps.Clone(v)
	}
	return out
}

func copyArtifactOwners(cp *store.Checkpoint) map[string]string {
	if cp == nil {
		return map[string]string{}
	}
	owners := maps.Clone(cp.ArtifactOwners)
	if owners == nil {
		owners = make(map[string]string)
	}
	for name, revision := range cp.ArtifactRevisions {
		if _, present := cp.Artifacts[name]; present && owners[name] == "" {
			owners[name] = revision.NodeID
		}
	}
	return owners
}

func copyArtifactRevisions(cp *store.Checkpoint) map[string]store.ArtifactRevisionRef {
	if cp == nil {
		return map[string]store.ArtifactRevisionRef{}
	}
	if out := maps.Clone(cp.ArtifactRevisions); out != nil {
		return out
	}
	return map[string]store.ArtifactRevisionRef{}
}

// forkArtifactRevisions returns every retained physical revision. Verified
// logical provenance is copied fail-closed; explicitly unverified bindings and
// checkpoint-output/allocator compatibility roots are copied best-effort.
func forkArtifactRevisions(cp *store.Checkpoint) (exact, inferred []store.ArtifactRevisionRef) {
	if cp == nil {
		return nil, nil
	}
	represented := make(map[string]bool, len(cp.ArtifactRevisions))
	for logicalRef, revision := range cp.ArtifactRevisions {
		if revision.ContractLogicalRef == "" {
			revision.ContractLogicalRef = logicalRef
		}
		represented[revision.NodeID] = true
		if revision.Unverified {
			inferred = append(inferred, revision)
			continue
		}
		exact = append(exact, revision)
	}
	if cp.ArtifactRevisionsKnown {
		return exact, inferred
	}
	for nodeID := range cp.Outputs {
		if represented[nodeID] || cp.ArtifactVersions[nodeID] <= 0 {
			continue
		}
		inferred = append(inferred, store.ArtifactRevisionRef{NodeID: nodeID, Version: cp.ArtifactVersions[nodeID] - 1})
	}
	return exact, inferred
}

var errInferredForkArtifactUnavailable = errors.New("inferred fork artifact unavailable")

// copyForkArtifacts copies each retained revision and its required
// dependencies from the parent, read under readCtx, to the child, written
// under writeCtx: each run's reads and writes under its own binding.
func copyForkArtifacts(readCtx, writeCtx context.Context, runStore store.RunStore, parentRunID, childRunID string, exact, inferred []store.ArtifactRevisionRef) error {
	if runStore == nil || len(exact)+len(inferred) == 0 {
		return nil
	}
	type revisionKey struct {
		nodeID  string
		version int
	}
	seen := make(map[revisionKey]bool)
	artifacts := make(map[revisionKey]*store.Artifact)
	logicalProducers := make(map[string]string, len(exact)+len(inferred))
	for _, revision := range append(append([]store.ArtifactRevisionRef(nil), exact...), inferred...) {
		if revision.ContractLogicalRef != "" && revision.NodeID != "" {
			logicalProducers[revision.ContractLogicalRef] = revision.NodeID
		}
	}
	var collectOne func(revisionKey, bool) error
	collectOne = func(key revisionKey, optionalRoot bool) error {
		if key.nodeID == "" {
			return errors.New("artifact revision has no producer node")
		}
		if seen[key] {
			return nil
		}
		seen[key] = true
		artifact, err := runStore.LoadArtifact(readCtx, parentRunID, key.nodeID, key.version)
		if err != nil {
			if optionalRoot {
				delete(seen, key)
				return fmt.Errorf("%w: %s/%d: %v", errInferredForkArtifactUnavailable, key.nodeID, key.version, err)
			}
			return fmt.Errorf("load %s/%d from parent: %w", key.nodeID, key.version, err)
		}
		if artifact == nil || artifact.RunID != parentRunID || artifact.NodeID != key.nodeID || artifact.Version != key.version {
			if optionalRoot {
				delete(seen, key)
				return fmt.Errorf("%w: %s/%d has mismatched persisted identity", errInferredForkArtifactUnavailable, key.nodeID, key.version)
			}
			return fmt.Errorf("parent artifact %s/%d has mismatched persisted identity", key.nodeID, key.version)
		}
		if artifact.Contract != nil {
			if artifact.Contract.LogicalRef != "" {
				logicalProducers[artifact.Contract.LogicalRef] = key.nodeID
			}
			for _, dependency := range artifact.Contract.Dependencies {
				if !dependency.Required || dependency.LogicalRef == "" {
					continue
				}
				depNode := dependency.NodeID
				if depNode == "" {
					depNode = logicalProducers[dependency.LogicalRef]
				}
				if depNode == "" {
					return fmt.Errorf("artifact %s/%d requires logical artifact %q whose producer is absent from the retained checkpoint", key.nodeID, key.version, dependency.LogicalRef)
				}
				if err := collectOne(revisionKey{nodeID: depNode, version: dependency.Version}, false); err != nil {
					return err
				}
			}
		}
		artifacts[key] = artifact
		return nil
	}
	keys := make([]revisionKey, 0, len(exact)+len(inferred))
	for _, revision := range exact {
		keys = append(keys, revisionKey{nodeID: revision.NodeID, version: revision.Version})
	}
	for _, key := range keys {
		if err := collectOne(key, false); err != nil {
			return err
		}
	}
	for _, revision := range inferred {
		key := revisionKey{nodeID: revision.NodeID, version: revision.Version}
		if err := collectOne(key, true); err != nil {
			// Checkpoint outputs are the compatibility authority for inferred
			// legacy roots. A missing old blob therefore omits only the copy;
			// exact roots and dependencies discovered from a loaded contract
			// remain fail-closed above and inside collectOne.
			if errors.Is(err, errInferredForkArtifactUnavailable) {
				continue
			}
			return err
		}
	}
	keys = keys[:0]
	for key := range artifacts {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].nodeID != keys[j].nodeID {
			return keys[i].nodeID < keys[j].nodeID
		}
		return keys[i].version < keys[j].version
	})
	for _, key := range keys {
		clone := *artifacts[key]
		clone.RunID = childRunID
		if err := runStore.WriteArtifact(writeCtx, &clone); err != nil {
			return fmt.Errorf("write %s/%d to child: %w", key.nodeID, key.version, err)
		}
	}
	return nil
}

// copySelectedIncomingFor / copySettledIncomingFor carry ONE node's incoming
// state into the child checkpoint: the edges routing selected for it, and the
// floor a stabilized fan-out left it. A nil result is the honest answer when
// the parent recorded nothing — the resolver then falls back to source-output
// presence, exactly as it would on the parent.
func copySelectedIncomingFor(cp *store.Checkpoint, nodeID string) map[string][]store.IncomingEdge {
	if cp == nil {
		return nil
	}
	return copyIncomingFor(cp.SelectedIncoming, nodeID)
}

func copySettledIncomingFor(cp *store.Checkpoint, nodeID string) map[string][]store.IncomingEdge {
	if cp == nil {
		return nil
	}
	return copyIncomingFor(cp.SettledIncoming, nodeID)
}

func copyIncomingFor(src map[string][]store.IncomingEdge, nodeID string) map[string][]store.IncomingEdge {
	edges := src[nodeID]
	if len(edges) == 0 {
		return nil
	}
	return map[string][]store.IncomingEdge{nodeID: append([]store.IncomingEdge(nil), edges...)}
}

func copyVars(cp *store.Checkpoint) map[string]any {
	if cp == nil {
		return map[string]any{}
	}
	if out := maps.Clone(cp.Vars); out != nil {
		return out
	}
	return map[string]any{}
}

// anchorsThePauseNodesLatestTurn reports whether the fork's resolved
// anchor turn is the node's latest turn checkpoint. A pause's stranded
// conversation is that node's last turns, so only that anchor rehydrates
// the stranded exchange — any earlier turn pinned a conversation that
// joined the session normally. A store failure fails the fork: guessing
// would silently decide whether the child's captures mirror.
func anchorsThePauseNodesLatestTurn(ctx context.Context, turnStore store.TurnStore, runID string, turn *store.TurnCheckpoint) (bool, error) {
	latest, err := turnStore.LatestTurn(ctx, runID, turn.NodeID)
	if err != nil {
		return false, fmt.Errorf("resolve the pause node's latest turn for stranding propagation: %w", err)
	}
	return latest != nil && latest.LoopIter == turn.LoopIter && latest.TurnIndex == turn.TurnIndex, nil
}

// forkSessionLedger is the child run's session ledger: the parent's, plus the
// background work the forked turn's own processes lost. The child
// resumes that session, so its agent must be told; the union also covers a
// later process of the same session, whose entry the parent's ledger holds —
// telling twice is harmless, not telling leaves the agent waiting on work
// that no longer exists.
func forkSessionLedger(cp *store.Checkpoint, turn *store.TurnCheckpoint) []store.SessionLedgerEntry {
	byID := map[string][]string{}
	if cp != nil {
		for _, e := range cp.SessionLedger {
			byID[e.SessionID] = slices.Clone(e.Tasks)
		}
	}
	if turn != nil && turn.SessionID != "" {
		for _, t := range turn.TerminatedBackground {
			if !slices.Contains(byID[turn.SessionID], t) {
				byID[turn.SessionID] = append(byID[turn.SessionID], t)
			}
		}
	}
	out := make([]store.SessionLedgerEntry, 0, len(byID))
	for id, tasks := range byID {
		if id != "" && len(tasks) > 0 {
			out = append(out, store.SessionLedgerEntry{SessionID: id, Tasks: tasks})
		}
	}
	if len(out) == 0 {
		return nil
	}
	sort.Slice(out, func(i, j int) bool { return out[i].SessionID < out[j].SessionID })
	return out
}
