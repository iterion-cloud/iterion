package runview

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/iterion-cloud/iterion/pkg/connection"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/runtime"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/subbotcontracts"
	"github.com/iterion-cloud/iterion/pkg/subbotsource"
)

// maxSubbotDepth bounds nested subbot recursion so a child that (directly or
// transitively) runs itself fails cleanly instead of overflowing. Mirrors
// pkg/cli's guard — the two runners must agree so a bot behaves identically
// when launched from the CLI and from the studio.
const maxSubbotDepth = 8

type subbotDepthKey struct{}

// manageSubbotChild registers an in-process subbot child run with the run
// Manager so a studio Cancel/Pause targeting the CHILD's run id acts on it
// WHILE it executes its first pass — not only once it has paused on a human
// gate (before this, the child engine ran unregistered, so Cancel(childID) /
// Pause(childID) returned ErrRunNotActive and silently no-op'd mid-flight;
// only parent-ctx cancellation propagated). The pipeline board promises "act
// on any node of the tree", so the child must be individually controllable.
//
// Returns the cancellable ctx the child engine must run under, the engine
// options carrying the operator-pause signal, and a release func that MUST be
// called once the child engine's ACTIVE pass returns — BEFORE parking on
// AwaitSubbotTerminal. Releasing hands the run id back so an external
// `iterion resume` of a paused child can re-register the same id in its own
// manager (keeping it registered during the park would make that Register
// fail with "already registered"); the persisted run doc is the handoff.
//
// Registration failures refuse birth; an unmanaged child cannot satisfy the
// service's control and handoff contract.
func manageSubbotChild(mgr *Manager, parent context.Context, childRunID string) (context.Context, []runtime.EngineOption, func(), error) {
	ctx, err := mgr.Register(parent, childRunID)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("%w: subbot %s: manager register: %w", ErrSubbotLivenessUnavailable, childRunID, err)
	}
	// A child is resumed EXTERNALLY and this handle is released as soon as the
	// active pass returns, so a second registration for its id is a hand-off,
	// never a rival runner. Declared here rather than later because the child's
	// paused status lands in the store while childEng.Run is still returning —
	// the pipeline-board sidebar can be resuming it before the release, and
	// without this the resume fails on "already registered".
	mgr.ExpectHandoff(childRunID)
	var opts []runtime.EngineOption
	if pauseCh, perr := mgr.PauseSignal(childRunID); perr == nil {
		opts = append(opts, runtime.WithPauseSignal(pauseCh))
	}
	var once sync.Once
	release := func() { once.Do(func() { mgr.Deregister(childRunID) }) }
	return ctx, opts, release, nil
}

// UnresolvedSubbotChild is the error a local SubbotRunner — the studio's
// in-process runner, the CLI's and the dispatcher's — returns when a child's
// source does not resolve. It stays untyped, so the retry layers re-drive it:
// a `bot://` source resolves out of a bots.lock and a .botz tree that
// `iterion bots update` and `iterion bots sync` rewrite in place, file by
// file, and a tree half-copied at one attempt is whole at the next. The
// cloud runner resolves out of the run's frozen snapshot and types its
// refusal through runtime.SubbotChildRefusal.
func UnresolvedSubbotChild(source string, err error) error {
	return fmt.Errorf("resolve child %q: %w", source, err)
}

// RefuseSubbotChildBusinessStores refuses a subbot child whose business-store
// declarations do not merge over the ones its parent's execution context
// carries — a store without an id or a kind, a duplicate, a conflict with the
// parent's — as the structural refusal it is (runtime.SubbotChildRefusal):
// the same declarations merge the same way on every retry. It is the merge
// ResolveExecutionContext makes on the same inputs, taken before the child's
// context is resolved, so the refusal is typed rather than read among the
// store reads that resolution also makes. Nil when the declarations merge.
func RefuseSubbotChildBusinessStores(source string, parentContext *store.ExecutionContext, childWf *ir.Workflow) error {
	var inherited []store.ContextRef
	if parentContext != nil {
		inherited = parentContext.BusinessStores
	}
	declared := make([]store.ContextRef, 0, len(childWf.BusinessStores))
	for _, ref := range childWf.BusinessStores {
		declared = append(declared, store.ContextRef{ID: ref.ID, Kind: ref.Kind, Namespace: ref.Namespace, Required: ref.Required})
	}
	if _, err := store.MergeBusinessStores(inherited, declared); err != nil {
		return runtime.SubbotChildRefusal(fmt.Sprintf("subbot %q: invalid business-store declaration", source), err)
	}
	return nil
}

// subbotRunnerFor builds the runtime.SubbotRunner wired into every in-process
// engine the service spawns (Launch AND Resume paths). Before this, a bot
// declaring `subbot` nodes could only run through the CLI: the studio's
// in-process engine had no runner and died with "no SubbotRunner is wired".
//
// It mirrors pkg/cli's subbotRunnerForCLI: compile the child .bot (resolved
// relative to the parent's directory, falling back to the service workDir for
// inline-source parents), build a child executor sharing the service's store /
// secrets / board wiring, run it with the resolved `with:` data as inputs, and
// return the child's terminal-node output. Children inherit the service's
// engine options (broker publish, alerting, board MCP) so their run consoles
// are live in the studio, plus the parent linkage via WithParentRunID — which
// is what folds them into the parent's pipeline-board card. The child's model
// override rows are its root run's launch rows over its routing policy folded
// for the child's own bot (FoldForSubbotChild), never the parent's rows.
func (s *Service) subbotRunnerFor(parentPath string, runLogger *iterlog.Logger) runtime.SubbotRunner {
	return s.subbotRunnerUnder(nil, parentPath, runLogger)
}

// subbotRoot is what the run a subbot tree hangs from froze at launch: its
// routing-policy snapshot and its own raw launch rows (SubbotRootLaunchRows,
// a document that predates the raw rows included). Every child of the
// tree folds them for its own bot (FoldForSubbotChild); they travel down
// the recursion, so a grandchild reads the root's, never its parent's.
type subbotRoot struct {
	policy     *store.RunLLMRoutePolicy
	launchRows []store.RunModelOverride
}

// subbotRunnerUnder is subbotRunnerFor below a known root; tree is nil at
// the top of the tree, where the request's parent is the root.
func (s *Service) subbotRunnerUnder(tree *subbotRoot, parentPath string, runLogger *iterlog.Logger) runtime.SubbotRunner {
	if runLogger == nil {
		// A fork of the service logger, never the service logger itself:
		// the matcher a run installs lands on the handle it is given, and
		// this process runs many runs through s.logger (iterion#2822).
		runLogger = s.logger.WithOwnRedactor()
	}
	var rootRows SubbotRowReader
	return func(ctx context.Context, req runtime.SubbotRequest) (result map[string]any, returnErr error) {
		depth, _ := ctx.Value(subbotDepthKey{}).(int)
		if depth >= maxSubbotDepth {
			return nil, runtime.SubbotChildRefusal(fmt.Sprintf("subbot recursion too deep (>%d) at %q — possible cycle", maxSubbotDepth, req.Source), nil)
		}
		// A child keeps the parent's original intention; a reload is not its source.
		if err := store.RequireRunValueFormat(ctx, req.ParentRunID); err != nil {
			return nil, err
		}

		// The parent's run document, read ONCE and before the child is
		// compiled: the child runs in what the parent produced, so it is
		// compiled for the parent's trust, seeds its execution context from
		// the parent's, and spends a connector credential on the parent's
		// provenance. A parent that cannot be read is refused, typed — the
		// rule the store applies when it creates the child's document.
		//
		// Read before the SOURCE is resolved too: the trust it carries
		// decides whether `bot://` may resolve at all (subbotsource), so the
		// refusal precedes any read of the checkout's lockfile.
		parentCtx, parentRun, parentLoadErr := store.LoadRunWithValueFormat(ctx, s.store, req.ParentRunID)
		if parentLoadErr != nil {
			return nil, fmt.Errorf("subbot %q: %w: %w", req.Source, store.ErrChildParentUnreadable, parentLoadErr)
		}
		ctx = parentCtx
		sourceResolver := subbotsource.NewResolver(subbotsource.ResolverOptions{ParentlessBaseDir: s.workDir, WorkDir: s.workDir, Trust: parentRun.Trust})
		resolvedSource, err := sourceResolver.Resolve(ctx, parentPath, req.Source)
		if err != nil {
			// The refusal reaches the run console as the parent's failure:
			// the files under the parent's directory (the consumer bundle's)
			// read relative to the parent, the work dir's others (its
			// bots.lock, its .botz/ tree) relative to the work dir, the
			// errno kept.
			return nil, UnresolvedSubbotChild(req.Source, cutBotSourceRefusal(parentPath, s.workDir, err))
		}
		if out, aerr, handled := ReattachSubbotChild(ctx, s.store, req, runLogger); handled {
			return out, aerr
		}
		// Only a fresh child needs a birth capability; existing-child reads
		// remain available to an exact parent with its original binding.
		if _, err := CheckSubbotBirthInvocation(ctx, s.store, req.ParentRunID); err != nil {
			return nil, err
		}

		childPath := resolvedSource.Path
		// The directory the child's ENGINE is rooted at, resolved once for
		// the compile's {{workspace}} placeholders, the executor and the
		// engine below (#1800):
		//
		//   - the parent's EFFECTIVE workdir when it passed one (its worktree
		//     when it swapped to one), not the service's repo root: that is
		//     the tree the parent's sandbox mounts and the parent's gate
		//     judges;
		//   - else the child's own bot directory, so its mirrors, skills and
		//     plugin files land beside the .bot they belong to — never in the
		//     server's process cwd, where every child shared one mirror and a
		//     test binary wrote into the checkout (#1803).
		childWorkDir := filepath.Dir(childPath)
		if req.WorkDir != "" {
			childWorkDir = req.WorkDir
		}
		// The refusal reaches the run console as the parent's failure: cut
		// like a launch's, its errno kept for SubbotChildRefusal.
		childWf, hash, childBundle, err := compileSubbotChild(childPath, resolvedSource.Bundle, childWorkDir, parentRun.Trust)
		if err != nil {
			return nil, runtime.SubbotChildRefusal(fmt.Sprintf("compile child %q", req.Source), err)
		}
		// A landing intent the child cannot act on never fires — its own
		// `worktree: none` declaration, a parent sandbox it would adopt (the
		// sandbox mounts one tree whatever the child declares), or a store
		// with no filesystem root (the cloud plane runs every child in
		// place): refused here, before any child run is recorded — the class
		// C329 closes at the parent's compile, one level down.
		if err := runtime.RefuseUnlandableSubbotLanding(req, childWf.Worktree, s.store.Root()); err != nil {
			return nil, runtime.SubbotChildRefusal(fmt.Sprintf("subbot %q", req.Source), err)
		}
		if err := RefuseSubbotChildBusinessStores(req.Source, parentRun.ExecutionContext, childWf); err != nil {
			return nil, err
		}
		childBotID, childBot := SubbotChildBotIdentity(childPath, childBundle)
		// The child's override rows: the root run's launch rows over its
		// routing policy folded for the child's own bot, screened before any
		// child run is recorded. At the top of the tree the parent read
		// above is the root.
		root := tree
		if root == nil {
			root = &subbotRoot{policy: parentRun.LLMRoutePolicy, launchRows: rootRows.LaunchRows(parentRun, runLogger)}
		}
		childRows, err := FoldForSubbotChild(childWf, root.policy, root.launchRows, childBot, "", runLogger)
		if err != nil {
			// The fold reads the root's frozen policy and launch rows, the
			// child's program and this process's environment: a retry in the
			// same process folds the same rows and meets the same screen.
			return nil, runtime.SubbotChildRefusal(fmt.Sprintf("subbot %q (bot %q)", req.Source, childBotID), err)
		}
		childRunID, err := store.GenerateRunID()
		if err != nil {
			return nil, err
		}
		var childContextSeed *store.ExecutionContext
		if parentRun != nil {
			childContextSeed = parentRun.ExecutionContext.Clone()
			if childContextSeed != nil {
				childContextSeed.Workflow = store.WorkflowContext{}
				childContextSeed.Lineage = store.LineageContext{}
			}
		}
		childContext, contextErr := ResolveExecutionContext(ctx, s.store, childRunID, LaunchSpec{
			FilePath:         childPath,
			WorkDir:          req.WorkDir,
			ParentRunID:      req.ParentRunID,
			ParentNodeID:     req.NodeID,
			ExecutionContext: childContextSeed,
		}, childWf, hash, s.executionContextPolicy, s.workDir)
		if contextErr != nil {
			return nil, contextErr
		}
		childContext.LaunchSurface = "runview-subbot"

		// A subbot is a run of its own, with its own guard: BuildExecutor
		// installs that guard on the handle it is given, so the child owes
		// a fork — on the parent's handle the child's matcher would replace
		// the parent's, which holds other values (iterion#2822).
		childLogger := runLogger.WithOwnRedactor()

		// Capture what the child emits — the terminal-node output (the last
		// node before Done) a contractless subbot returns, plus the per-node
		// outputs a contract's projection reads (#1280) — composing with the
		// service's watch-stamping hook (WithOnNodeFinished is single-slot,
		// so engineOptions' default would otherwise be lost). The callback
		// fires concurrently when the child fans out parallel branches, so
		// the capture is mutex-guarded.
		var capture SubbotOutputCapture
		// The node's landing intent arms the child's OWN finalization: when
		// the child's workflow completes, its worktree merges (AutoMerge) —
		// the same intent the runs API records on a launch. The child's run
		// doc carries it (engine_run's SaveRun block), so a cloud landing and
		// a resume replay read the same record the launch wrote.
		childFin := finalizationOpts{
			autoMerge:     req.AutoMerge,
			mergeInto:     req.MergeInto,
			mergeStrategy: store.MergeStrategy(req.MergeStrategy),
		}
		opts := s.engineOptions(childLogger, hash, childPath, "", childFin, launchExtras{}, childBundle)
		opts = append(opts, runtime.WithWorkDir(childWorkDir))
		// The child's document stamps the rows it runs with, as a launch's
		// does: the studio shows them and a resume of the child replays them
		// (resumeExecutorSpec).
		if len(childRows) > 0 {
			opts = append(opts, runtime.WithModelOverrides(RunModelOverrides(childRows)))
		}
		// …and what the root froze: a resume of the child on its own replays
		// the root's providers allowlist (resumeExecutorSpec), and the
		// child's own children fold the root's snapshot and launch rows when
		// the resumed child is the top of their tree.
		opts = append(opts, runtime.WithLLMRoutePolicy(root.policy), runtime.WithLaunchModelOverrides(root.launchRows))
		opts = append(opts,
			runtime.WithParentRunID(req.ParentRunID),
			runtime.WithParentNodeID(req.NodeID),
			// The node's `isolated:` assertion: the child keeps a worktree of
			// its own instead of working in the tree this request lends it.
			runtime.WithIsolatedChild(req.Isolated),
			runtime.WithBundle(childBundle),
			runtime.WithExecutionContext(childContext),
			// The child executes in the parent's sandbox when the parent has
			// one — the same tree, on every driver.
			runtime.WithSharedSandbox(req.ParentSandbox),
			// Recursive wiring so a child that itself declares subbot nodes can
			// run them (grandchild sources resolve relative to the CHILD's dir);
			// the ctx-carried depth keeps the recursion bounded.
			runtime.WithSubbotRunner(s.subbotRunnerUnder(root, childPath, childLogger)),
			runtime.WithOnNodeFinished(func(ctx context.Context, runID, nodeID string, out map[string]any) {
				capture.Record(nodeID, out)
				s.stampWatchedFromOutput(ctx, runID, nodeID, out)
			}),
		)
		// The child is born from the launch preimage of the engine built
		// below with these options (ADR-181 D3), its binding its parent's
		// (D4): an Exact parent's child starts on a birth its stamp finds
		// equal, a legacy child stamps and saves as it always has.
		childLaunch, err := runtime.LaunchPreimageOf(ctx, childWf, s.store, store.Run{ID: childRunID, ParentRunID: req.ParentRunID, Inputs: req.Vars, Status: store.RunStatusRunning}, opts...)
		if err != nil {
			return nil, fmt.Errorf("subbot %q: launch preimage of child run %s: %w", req.Source, childRunID, err)
		}
		// Record the child on the parent BEFORE running it, so a restart while
		// parked below re-attaches instead of spawning fresh.
		lease, err := AcquireSubbotLease(ctx, s.store, req.ParentRunID, childRunID, SubbotLeaseOptions{})
		if err != nil {
			return nil, err
		}
		defer func() { _ = lease.Release() }()
		preparationCtx, pauseOpts, deregisterChild, err := manageSubbotChild(s.manager, lease.Context, childRunID)
		if err != nil {
			return nil, err
		}
		releaseChild := func() { _ = lease.Release(); deregisterChild() }
		defer releaseChild()
		childInvocation, err := lease.PrepareInvocation(preparationCtx, s.store, childLaunch)
		if err != nil {
			if childInvocation.Context != nil {
				err = runtime.RetirePreparedRun(childInvocation.Context, s.store, childInvocation, err)
			}
			return nil, err
		}
		childValueCtx := childInvocation.Context
		abortContext := childValueCtx
		handedToEngine := false
		defer func() {
			if !handedToEngine && returnErr != nil {
				returnErr = runtime.RetirePreparedRun(abortContext, s.store, childInvocation, returnErr)
			}
		}()

		RecordSubbotChild(ctx, s.store, req, childRunID, runLogger)

		managedCtx := childValueCtx
		parkCtx, err := SubbotParkContext(ctx, childInvocation)
		if err != nil {
			return nil, err
		}

		// A subbot is a run of its own and resolves its own `action:` nodes:
		// the child's catalog is the SERVICE's workspace, not the child
		// bundle's directory, since the project tier belongs to the checkout
		// the operator is acting on.
		//
		// Its TRUST is the parent's (ConnectorTrustOfRun).
		childConnectors, childConnectorClient, cerr := s.localConnectors(childWf, "", ConnectorTrustOfRun(parentRun))
		if cerr != nil {
			return nil, cerr
		}

		childExec, err := BuildExecutor(ExecutorSpec{
			Ctx:         managedCtx,
			Workflow:    childWf,
			RouteInputs: req.Vars,
			Store:       s.store,
			// The child's file tools and fallback screen follow the tree its
			// engine runs in, not the server process's cwd.
			WorkDir:             childWorkDir,
			SandboxProbeWorkDir: childWorkDir,
			// Deliberately NOT claiming to know the tiers: a subbot child
			// under a sandboxed parent executes in the PARENT's sandbox
			// (WithSharedSandbox below), which no tier of the child's own
			// expresses. The executor stays closed until the child's engine
			// settles — it adopts the parent's sandbox, or resolves its own —
			// and nothing starts an MCP server before that point.
			SandboxTiersKnown: false,
			RunID:             childRunID,
			ParentRunID:       req.ParentRunID,
			Logger:            childLogger,
			StoreDir:          s.storeDir,
			Inbox:             s.inboxBinder(),
			AsyncAsk:          s.asyncAskBinder(),
			// A subbot is a DIFFERENT bot from its parent, so it keys its own
			// bot-scoped memory. Derived from the child's own path, exactly as
			// the CLI subbot runner does — without it the executor falls back
			// to the child WORKFLOW's name, and the same subbot bundle ends up
			// with two memory spaces depending on which surface launched the
			// parent.
			BotID:          childBotID,
			ModelOverrides: toModelOverrides(childRows),
			// The rows of the tree's root launch the child's fold read.
			LaunchModelOverrides: knownLaunchOverrides(ModelOverridesFromRun(root.launchRows)),
			// The child dispatches under the providers allowlist its root
			// froze, as the root does (startInProcess), as the cloud child
			// does (its message is a copy of the root's), and as a lone
			// resume of the child does (resumeExecutorSpec reads the root's
			// policy off the child's document). root.policy travels down the
			// recursion, so a grandchild dispatches under it too; nil — a
			// root with no list — leaves the child ungated, as its root.
			LLMProviders:    root.policy.ProviderAllowlist(),
			BoardRegister:   s.boardRegister,
			BoardRevoke:     s.boardRevoke,
			LocalSecrets:    s.localSecrets,
			LocalSealer:     s.localSealer,
			Connectors:      childConnectors,
			ConnectorClient: childConnectorClient,
			UsageCapSource:  s.usageCapSource,
		})
		if err != nil {
			return nil, err
		}

		childClosed := false
		closeChild := func() {
			if childClosed {
				return
			}
			childClosed = true
			if c, ok := any(childExec).(io.Closer); ok {
				_ = c.Close()
			}
		}
		defer closeChild()

		childExec.SetRunExtraEnv(s.runEnv)

		// The operator-pause signal (if the manager registered the child) so
		// Pause(childRunID) checkpoints the child at its next safe boundary.
		opts = append(opts, pauseOpts...)
		childEng := runtime.New(childWf, s.store, childExec, opts...)
		childCtx := context.WithValue(managedCtx, subbotDepthKey{}, depth+1)
		runErr := func() error {
			// Release at the end of this active pass, rather than when the
			// subbot runner returns: AwaitSubbotTerminal below deliberately
			// waits unlocked for an external resume. The defer also covers a
			// panic recovered by a surrounding fan-out branch, so a long-lived
			// studio process cannot strand the child's flock.
			defer releaseChild()
			defer closeChild()
			handedToEngine = true
			return childEng.RunPrepared(childCtx, childRunID, req.Vars, childInvocation)
		}()
		// Release the manager handle now the active pass is done: a paused
		// child is resumed EXTERNALLY (which re-registers the id in its own
		// manager), so keeping it here would both block that Register and
		// wrongly hold the id past the point this engine owns it.
		releaseChild()
		// Close promptly — BEFORE a potentially hours-long human wait below —
		// so per-child MCP servers / board-store watchers don't accumulate
		// under parallel fan-out (the inotify-instance exhaustion #197 fixed).
		closeChild()
		if runErr != nil {
			// A human gate inside the child pauses the CHILD run (its doc is
			// paused_waiting_human with a checkpoint + interaction); that is not
			// a parent failure. Park this branch until the operator answers the
			// child's review (pipeline-board sidebar / `iterion resume`) and the
			// child reaches a terminal state, then pick up its output.
			if errors.Is(runErr, runtime.ErrRunPaused) || errors.Is(runErr, runtime.ErrRunPausedOperator) {
				out, aerr := AwaitSubbotTerminal(parkCtx, s.store, childRunID, runLogger)
				if aerr == nil {
					// Output consumed — tidy the re-attach record. On error
					// (parent shutdown mid-park, or the child ended failed) the
					// record is LEFT so a resumed parent re-attaches / re-spawns
					// via ReattachSubbotChild (the single reuse-vs-fresh oracle).
					ClearSubbotChild(ctx, s.store, req)
				}
				return out, aerr
			}
			// Non-pause error: leave the re-attach record for the resume path.
			return nil, runErr
		}
		ClearSubbotChild(ctx, s.store, req)
		if contract := childWf.Contract; contract != nil {
			return subbotcontracts.ProjectOutput(contract, capture.ByNode()), nil
		}
		return capture.Terminal(), nil
	}
}

// SubbotOutputCapture records what a child run emitted, node by node: the
// last node_finished output — the terminal-node output a contractless subbot
// has always returned — and the per-node outputs a contract's projection
// reads (#1280). The engine fires the callback concurrently when the child
// fans out parallel branches, so every access is mutex-guarded. A nil output
// leaves the capture as it was, as the terminal-only capture did.
type SubbotOutputCapture struct {
	mu     sync.Mutex
	last   map[string]any
	byNode map[string]map[string]any
}

// Record one node_finished output of the child.
func (c *SubbotOutputCapture) Record(nodeID string, out map[string]any) {
	if out == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.byNode == nil {
		c.byNode = make(map[string]map[string]any)
	}
	c.byNode[nodeID] = out
	c.last = out
}

// Terminal is the child's terminal-node output — the output of the last node
// that finished.
func (c *SubbotOutputCapture) Terminal() map[string]any {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.last
}

// ByNode is the child's outputs keyed by node id, the last finish of a node
// winning.
func (c *SubbotOutputCapture) ByNode() map[string]map[string]any {
	c.mu.Lock()
	defer c.mu.Unlock()
	byNode := make(map[string]map[string]any, len(c.byNode))
	for id, out := range c.byNode {
		byNode[id] = out
	}
	return byNode
}

// SubbotParentTrust is the trust a sub-bot child is compiled for: its
// parent's, read off the parent's run document — the child runs in the
// parent's workspace, and the store stamps the same value on the child's
// document when it creates it (store.ChildTrustFromParent). A parent that
// cannot be read is refused, typed (store.ErrChildParentUnreadable), the rule
// CreateChildRun applies: an unknown provenance never compiles as trusted.
func SubbotParentTrust(ctx context.Context, st store.RunStore, parentRunID string) (store.RunTrust, error) {
	parent, err := st.LoadRun(ctx, parentRunID)
	if err != nil {
		return "", fmt.Errorf("%w: sub-bot parent %q: %w", store.ErrChildParentUnreadable, parentRunID, err)
	}
	return parent.Trust, nil
}

// ConnectorTrustOfRun is the connector trust read off a run document: a
// sub-bot child's PARENT (the same place pkg/runner's subbot reads it for
// runtime.WithTrust), or the run an `iterion resume` replays.
//
// A child is a run of its own, but its code came out of the parent's
// workspace, so inheriting is the only honest answer; a resumed fork run is
// still a fork run. A document that does not load leaves it UNSTATED rather
// than assumed: store.RunTrust's zero value is the TRUSTED one, so "no
// document" and "the operator's own checkout" are the same bytes, and only the
// resolver's ActionTrust can tell them apart. The run still runs and still
// reads; a mutating `action:` node is refused naming why.
//
// A named function rather than three lines at each call site: this is the one
// trust decision in the tree that is a RULE rather than a field read, and a
// rule with no name has no test.
func ConnectorTrustOfRun(run *store.Run) connection.ActionTrust {
	if run == nil {
		return connection.TrustUnknown()
	}
	return connection.TrustOfRun(run.Trust)
}

// RecordSubbotChild persists childRunID under req.ReattachKey on the parent
// run doc so a PARENT resumed after a process restart re-attaches to this
// child instead of spawning a fresh one. Called at child launch, BEFORE the
// child engine runs, so an interrupt while parked leaves a durable record.
// The parent learns which child ran even if re-attachment is disabled or
// persisting the binding fails. A failed write is logged and non-fatal.
func RecordSubbotChild(ctx context.Context, rs store.RunStore, req runtime.SubbotRequest, childRunID string, logger *iterlog.Logger) {
	if req.OnChildCreated != nil {
		req.OnChildCreated(childRunID)
	}
	if req.ReattachKey == "" || req.ParentRunID == "" {
		return
	}
	if err := rs.SetSubbotChild(ctx, req.ParentRunID, req.ReattachKey, childRunID); err != nil && logger != nil {
		logger.Warn("subbot: record child %s for re-attach (parent %s key %s): %v", childRunID, req.ParentRunID, req.ReattachKey, err)
	}
}

// ClearSubbotChild drops req.ReattachKey from the parent's re-attach map once
// the child's terminal output has been consumed (or the child ended badly and
// a resume should spawn fresh). No-op when the key or parent id is empty.
func ClearSubbotChild(ctx context.Context, rs store.RunStore, req runtime.SubbotRequest) {
	if req.ReattachKey == "" || req.ParentRunID == "" {
		return
	}
	_ = rs.ClearSubbotChild(ctx, req.ParentRunID, req.ReattachKey)
}

// ReattachSubbotChild checks whether THIS subbot-node execution already has an
// in-flight/finished child recorded on the parent from a prior (interrupted)
// run, and re-uses it instead of spawning a fresh one — the fix for a parent
// parked on a child's human gate across a process restart: the orphan sweep
// promotes the parent to failed_resumable, the child stays answerable, and a
// resume must pick the SAME child up rather than lose its work.
//
// handled=true means the existing child fully satisfied the node (out/err are
// authoritative — return them). handled=false means "no reusable child — the
// caller spawns fresh"; the stale record, if any, has been cleared.
//
// The output of a reused child is projected from the contract pinned on the
// CHILD's run doc at launch (#1280) — the one the run executed — so re-attach
// never recompiles the child's source: a source that changed or vanished
// while the parent was down changes nothing. A child with no pinned contract
// (it kept none, or it ran on an older build) keeps the terminal semantics.
//
// Terminal semantics mirror AwaitSubbotTerminal: finished → its output;
// paused/running/queued → park on it (external resume drives it to terminal);
// ordinary failed/cancelled or a vanished child → spawn fresh; a child whose
// end keeps its binding (childEndKeepsBinding) or a failed store read →
// preserve the binding and return the error.
func ReattachSubbotChild(ctx context.Context, rs store.RunStore, req runtime.SubbotRequest, logger *iterlog.Logger) (out map[string]any, err error, handled bool) {
	if req.ReattachKey == "" || req.ParentRunID == "" {
		return nil, nil, false
	}
	parentCtx, parent, perr := store.LoadRunWithValueFormat(ctx, rs, req.ParentRunID)
	if perr != nil && !store.RunAbsent(perr) {
		return nil, fmt.Errorf("subbot parent %s: load reattachment: %w", req.ParentRunID, perr), true
	}
	if perr != nil || parent == nil {
		return nil, nil, false
	}
	ctx = parentCtx
	childRunID := parent.SubbotChildren[req.ReattachKey]
	if childRunID == "" {
		return nil, nil, false
	}
	child, cerr := rs.LoadRun(ctx, childRunID)
	if cerr != nil && !store.RunAbsent(cerr) {
		// A failed read is no evidence that the child vanished. Keep its
		// binding and refuse a fresh execution until its outcome is readable.
		return nil, fmt.Errorf("subbot child %s: load reattachment: %w", childRunID, cerr), true
	}
	if cerr != nil || child == nil {
		// The recorded child vanished (pruned) — drop the stale record and
		// spawn fresh.
		ClearSubbotChild(ctx, rs, req)
		return nil, nil, false
	}
	// This is a separate observation of the recorded child, not a child
	// execution grant. Capture once; every later poll retains that original.
	if child.ID != childRunID {
		return nil, store.ErrValueFormatChanged, true
	}
	binding, berr := store.CaptureRunValueFormat(child)
	if berr != nil {
		return nil, berr, true
	}
	childCtx, berr := store.WithRunValueFormat(ctx, binding)
	if berr != nil {
		return nil, berr, true
	}
	if err := ctx.Err(); err != nil {
		return nil, err, true
	}
	// Persist the relationship inside this attempt's event window before
	// consuming or awaiting the child. The operational map is cleared on
	// success and cannot be the console's historical source of truth.
	attach := func() error {
		var err error
		if req.OnChildAttached != nil {
			err = req.OnChildAttached(childRunID)
		} else {
			_, err = rs.AppendEvent(ctx, req.ParentRunID, store.Event{Type: store.EventSubbotAttached, NodeID: req.NodeID, Data: map[string]any{"child_run_id": childRunID}})
		}
		if err != nil {
			return fmt.Errorf("record subbot attachment: %w", err)
		}
		return nil
	}
	if err := stoppedChildModelEffect(child); err != nil {
		// The binding stays, as for a kept child: this attempt ends on it.
		return nil, endOnKeptChild(err, attach), true
	}
	switch child.Status {
	case store.RunStatusFinished:
		out, oerr := subbotChildOutput(childCtx, rs, child)
		if oerr != nil {
			// Preserve the attachment on contract decoding or durable output
			// read failure. Partial data must not become successful consumption
			// that clears the link or causes a finished child to execute again.
			return nil, oerr, true
		}
		if logger != nil {
			logger.Info("subbot: re-attaching to finished child run %s (answered while the parent was down)", childRunID)
		}
		if err := attach(); err != nil {
			return nil, err, true
		}
		ClearSubbotChild(ctx, rs, req)
		return out, nil, true
	case store.RunStatusFailed, store.RunStatusFailedResumable, store.RunStatusCancelled:
		if childEndKeepsBinding(child.FailureCode) {
			return nil, endOnKeptChild(subbotChildFailure(child), attach), true
		}
		// The prior child ended badly; the documented behaviour is to re-run
		// the subbot fresh. Drop the record so the fresh child is re-recorded.
		ClearSubbotChild(ctx, rs, req)
		return nil, nil, false
	default:
		// queued / running / paused_* → the in-flight child. Park on it exactly
		// as the first execution did; its external resume (board answer /
		// `iterion resume --run-id <child>`) drives it to terminal.
		if logger != nil {
			logger.Info("subbot: re-attaching to in-flight child run %s (%s) after restart — no fresh child spawned", childRunID, child.Status)
		}
		if err := attach(); err != nil {
			return nil, err, true
		}
		out, aerr := AwaitSubbotTerminal(childCtx, rs, childRunID, logger)
		if aerr == nil {
			// Clear ONLY on successful consumption. On error (parent shutdown
			// mid-park → ctx cancelled, or the child ended failed/cancelled) LEAVE
			// the record so the next resume re-attaches / re-decides — mirrors the
			// first-execution path in subbotRunnerFor and ADR-083's invariant.
			ClearSubbotChild(ctx, rs, req)
		}
		return out, aerr, true
	}
}

// subbotAwaitPollInterval is how often AwaitSubbotTerminal re-reads the child
// run while parked on a human gate. Store reads are cheap (one run.json), and
// a human answer arrives on human timescales — 1s keeps the parent responsive
// without hammering the store.
const subbotAwaitPollInterval = time.Second

// AwaitSubbotTerminal parks a subbot node whose in-process child engine
// returned a pause (human gate / operator pause) until the child run reaches a
// terminal state, then reconstructs the child's terminal output from the
// store. The child is resumed EXTERNALLY — the pipeline-board sidebar answer
// or `iterion resume --run-id <child>` claims the paused run doc and drives a
// fresh engine to completion in another goroutine/process; this waiter only
// observes the store.
//
// Terminal semantics: finished → the child's output, projected from the
// contract pinned on its run doc when it keeps one (#1280); failed /
// failed_resumable / cancelled → error (the parent branch fails; resuming the
// PARENT re-runs the subbot node with a fresh child, unless the child's end
// keeps its binding: childEndKeepsBinding). A child that pauses
// again after a resume (several human gates) simply keeps this waiter parked
// — each new pause surfaces on the pipeline board like the first.
//
// Shared by every runner closure (studio, cloud pod, dispatcher, CLI) so all
// surfaces behave identically.
func AwaitSubbotTerminal(ctx context.Context, rs store.RunStore, childRunID string, logger *iterlog.Logger) (map[string]any, error) {
	if logger != nil {
		logger.Info("subbot child run %s paused for human input — answer it from the pipeline board (or `iterion resume --run-id %s`); the parent continues when the child finishes", childRunID, childRunID)
	}
	ticker := time.NewTicker(subbotAwaitPollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ticker.C:
		}
		bound, run, err := store.LoadRunWithValueFormat(ctx, rs, childRunID)
		if err != nil {
			return nil, fmt.Errorf("subbot child %s: load run: %w", childRunID, err)
		}
		ctx = bound
		if err := stoppedChildModelEffect(run); err != nil {
			return nil, err
		}
		switch run.Status {
		case store.RunStatusFinished:
			return subbotChildOutput(ctx, rs, run)
		case store.RunStatusFailed, store.RunStatusFailedResumable, store.RunStatusCancelled:
			return nil, subbotChildFailure(run)
		}
		// queued / running / paused_* → keep waiting.
	}
}

// endOnKeptChild ends an attempt on a child that keeps its binding: it
// records the child in the attempt's window, as the arms that consume or park
// on a child do, and returns the attempt's failure. The child's verdict leads
// the error whatever that write meets, so the parent still reads the child's
// code — an undecided effect, a refused spend — and the write's own failure
// follows it. A context error stays text: the runtime reads one in the chain
// as a stopped child and settles the parent as cancelled over the child's
// deterministic verdict. Any other error, an authority refusal included,
// stays in the chain.
func endOnKeptChild(verdict error, attach func() error) error {
	err := attach()
	if err == nil {
		return verdict
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("%w; %v", verdict, err)
	}
	return fmt.Errorf("%w; %w", verdict, err)
}

// A running child can still commit its continuation. Once that execution
// has stopped, even a human pause cannot be resumed with a pending effect.
// Keep the attachment so a parent retry cannot spawn a duplicate child.
func stoppedChildModelEffect(child *store.Run) error {
	if child.Status == store.RunStatusRunning {
		return nil
	}
	return runtime.CheckModelEffectReplay(child)
}

// childEndKeepsBinding reports whether a child that ended failed,
// failed_resumable or cancelled with code stays bound to its parent: a
// re-driven parent re-attaches it and fails its subbot node with the child's
// own failure, instead of spawning a fresh child.
//
//   - AMBIGUOUS_EFFECT: the child may have taken an effect nothing can
//     confirm, and a fresh child could duplicate it.
//   - SPEND_REFUSED: the child spent a figure no budget counter held; a fresh
//     child would let the parent go on past it, where the re-attached
//     child's code latches the refusal on the parent too.
//
// Only an operator lifts either: by resuming the child once its cause is
// settled, or by rewinding the parent onto its subbot node — inside a
// fan-out, onto the fan-out's router, since a fan-out whose refused child ran
// first never reached its subbot node — which releases the binding: for an
// AMBIGUOUS_EFFECT child, the fresh child then performs the undecided effect
// again. A cancel of a failed_resumable SPEND_REFUSED child releases it too:
// the cancel records CANCELLED, an ordinary end. A failed run cannot be
// cancelled, and the store refuses to cancel an AMBIGUOUS_EFFECT run. Every other code is an ordinary failure a
// fresh child re-runs.
func childEndKeepsBinding(code store.FailureCode) bool {
	switch code {
	case store.FailureAmbiguousEffect, store.FailureSpendRefused:
		return true
	}
	return false
}

// subbotChildFailure reconstructs the child's persisted classification, not
// just its text: recovery and reattachment must still see an undecided effect,
// and the parent a refused spend.
//
// A SPEND_REFUSED child stays bound to its parent (childEndKeepsBinding) and
// every resume of the parent re-attaches it, so the text names the two ways
// past it right after the child's id, ahead of the child's words, near the
// head of the record, the part store.ClipRunError keeps when it clips the
// failure's text: resuming the child, or — the only way for a `failed`
// child, which no resume takes — rewinding the parent onto its subbot node,
// or inside a fan-out onto its router.
// The child's own remedy, the text after its last
// store.RunErrorHintSeparator, is cut: it tells the operator to resume the
// run by hand, which on the parent ends the same way, and the parent's
// refusal appends a remedy of its own after this text.
//
// An AMBIGUOUS_EFFECT child gets no such clause: a rewind of the parent
// releases it and performs its undecided effect again in a fresh child, and
// its own resume re-executes the node, performing the call again, so the
// remote state is reconciled before it (docs/resume.md).
func subbotChildFailure(run *store.Run) error {
	msg := run.Error
	ended := fmt.Sprintf("subbot child run %s ended %s", run.ID, run.Status)
	if run.FailureCode == store.FailureSpendRefused {
		if i := strings.LastIndex(msg, store.RunErrorHintSeparator); i >= 0 {
			msg = msg[:i]
		}
		ended += " (every resume of the parent re-attaches this child and ends the same way: " + runtime.SubbotSpendRefusedHint(run.ID) + ")"
	}
	if msg == "" {
		msg = string(run.Status)
	}
	return &runtime.RuntimeError{Code: run.FailureCode, Message: ended + ": " + msg}
}

// subbotChildOutput returns what a finished child's parent receives: the
// output projected from the contract pinned on the child's run doc — the one
// the run executed (#1280) — when it carries one, else the terminal-node
// output the subbot has always returned.
func subbotChildOutput(ctx context.Context, rs store.RunStore, run *store.Run) (map[string]any, error) {
	if len(run.PublicContract) > 0 {
		var contract ir.PublicContract
		if err := json.Unmarshal(run.PublicContract, &contract); err != nil {
			return nil, fmt.Errorf("subbot child %s: decode its pinned contract: %w", run.ID, err)
		}
		outputs, err := subbotNodeOutputs(ctx, rs, run.ID)
		if err != nil {
			return nil, err
		}
		return subbotcontracts.ProjectOutput(&contract, outputs), nil
	}
	return subbotTerminalOutput(ctx, rs, run)
}

// subbotNodeOutputs collects every node_finished output of a run keyed by
// node id, the last finish of a node winning — the same last-wins rule the
// in-process capture applies. The payloads are the store's secret-scrubbed
// copies, the form subbotTerminalOutput already reads.
func subbotNodeOutputs(ctx context.Context, rs store.RunStore, runID string) (map[string]map[string]any, error) {
	byNode := map[string]map[string]any{}
	err := rs.ScanEvents(ctx, runID, func(e *store.Event) bool {
		if e.Type == store.EventNodeFinished && e.NodeID != "" {
			if out, ok := e.Data["output"].(map[string]any); ok && out != nil {
				byNode[e.NodeID] = out
			}
		}
		return true
	})
	if err != nil {
		return nil, err
	}
	return byNode, nil
}

// subbotTerminalOutput reconstructs a finished child's terminal-node output
// from the store. The in-process capture (WithOnNodeFinished) is unavailable
// once the child was resumed in another engine, so the durable record is
// events.jsonl: every node emits node_finished with its (secret-scrubbed)
// output payload, so the LAST one is exactly what the in-process capture
// would have held (the run doc keeps its checkpoint on finish; the events
// are read for their scrubbed payloads, not because the checkpoint is gone).
// Falls back to the latest-written `publish:` artifact when the event payload
// is absent (legacy events). A child with neither returns an empty map — the
// subbot's declared output schema will flag missing fields if that matters.
func subbotTerminalOutput(ctx context.Context, rs store.RunStore, run *store.Run) (map[string]any, error) {
	var lastOutput map[string]any
	err := rs.ScanEvents(ctx, run.ID, func(e *store.Event) bool {
		if e.Type == store.EventNodeFinished && e.NodeID != "" {
			if out, ok := e.Data["output"].(map[string]any); ok && out != nil {
				lastOutput = out
			}
		}
		return true
	})
	if err != nil {
		return nil, err
	}
	if lastOutput != nil {
		return lastOutput, nil
	}
	var best *store.Artifact
	for nodeID := range run.ArtifactIndex {
		art, err := rs.LoadLatestArtifact(ctx, run.ID, nodeID)
		if err != nil {
			return nil, err
		}
		if art == nil || len(art.Data) == 0 {
			continue
		}
		if best == nil || art.WrittenAt.After(best.WrittenAt) {
			best = art
		}
	}
	if best != nil {
		return best.Data, nil
	}
	return map[string]any{}, nil
}
