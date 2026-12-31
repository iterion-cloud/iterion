// Package runview — agent-driven merge-conflict resolution.
//
// The HTTP layer's `POST /merge/conflicts/resolve-with-agent` calls
// ResolveAllConflictsWithAgent below; it short-circuits to
// ErrAgentResolverNotWired when no LLM credential is reachable, and
// otherwise builds a claw direct-LLM call against the resolver prompt
// + schema, applies the returned resolutions via StageResolvedFile,
// and returns the refreshed conflict snapshot. The implementation
// lives in this file rather than service_control.go because the
// imports (model, detect) are heavy and would otherwise burden every
// service-control reader with the LLM dependency surface.
package runview

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"

	"github.com/iterion-cloud/iterion/pkg/backend/auxllm"
	"github.com/iterion-cloud/iterion/pkg/backend/detect"
	"github.com/iterion-cloud/iterion/pkg/backend/model"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/runtime"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// resolverSchema is the structured-output schema the agent is forced
// to populate via GenerateObjectDirect's synthetic tool. The model
// returns one entry per file in the conflict set; we tolerate it
// returning fewer (partial resolution) and silently skip entries
// whose path isn't in the active conflict set.
const resolverSchema = `{
  "type": "object",
  "required": ["files"],
  "properties": {
    "files": {
      "type": "array",
      "description": "One entry per conflicted file. The content field must hold the full, resolved file content with NO conflict markers remaining (no <<<<<<< / ======= / >>>>>>> lines).",
      "items": {
        "type": "object",
        "required": ["path", "content"],
        "properties": {
          "path":    {"type": "string"},
          "content": {"type": "string"}
        }
      }
    }
  }
}`

// resolverSystemPrompt is the resolver's calibration. The framing is
// deliberately conservative: "preserve the ours side unless the
// incoming change clearly supersedes it" — operators routinely care
// more about not losing in-flight work than picking the "best" merge.
const resolverSystemPrompt = "You are a git merge-conflict resolver. You receive the FULL content of one or more files that git left in a conflicted state after a squash merge.\n\nFor each file:\n1. Remove every <<<<<<<, =======, |||||||, and >>>>>>> marker.\n2. Produce a resolved file content that preserves the operator's intent:\n   - Default: keep the OURS side (the operator's main branch) and incorporate the INCOMING side's logic only when it clearly supersedes ours (bug fix, completed feature, deletion of dead code).\n   - When both sides edited the same line for different reasons, prefer the more recent / more specific change; if you can't decide, lean toward OURS.\n   - Preserve formatting, import order, and surrounding context from the OURS side.\n3. Return the FULL file content, not just the modified region. The content must compile / parse the same way the surrounding (non-conflicted) regions imply.\n\nReturn ONLY the structured tool call; do not add prose commentary."

// resolverFile mirrors the schema for a single returned file.
type resolverFile struct {
	Path    string `json:"path"`
	Content string `json:"content"`
}

// resolverResponse mirrors the structured-output schema above.
type resolverResponse struct {
	Files []resolverFile `json:"files"`
}

// resolveAllConflictsWithAgent is the implementation behind the
// stub in service_control.go. Returns ErrAgentResolverNotWired when
// no provider credential is reachable so the UI surfaces a useful
// hint instead of a generic 5xx.
//
// Wired by overriding the stub at construction-time (see init()
// below) so the heavy imports don't pollute service_control.go's
// dependency surface.
func (s *Service) resolveAllConflictsWithAgent(ctx context.Context, runID, modelSpec string) (*MergeConflictsResponse, error) {
	if runID == "" {
		return nil, errors.New("runview: run_id is required")
	}
	r, err := s.store.LoadRun(ctx, runID)
	if err != nil {
		return nil, err
	}
	// The boundary refusal precedes every model question: it needs no
	// spec, and a credential-less host would otherwise answer "no LLM
	// credential" (500) before the policy refusal (403) ever ran — the
	// order the boundary witness pins on a blanked environment.
	if err := contentBoundaryRefusal(r.ContentBoundary); err != nil {
		return nil, err
	}
	if err := s.preStampPoolRefusal(ctx, r); err != nil {
		return nil, err
	}
	if r.MergeStatus != store.MergeStatusConflicted {
		return nil, fmt.Errorf("run %q has no pending conflict (merge_status=%q)", runID, r.MergeStatus)
	}
	// The response serves the pending merge back: a record over its bound
	// is refused before the model is asked or anything is staged.
	if err := checkPendingMergeBounds(r); err != nil {
		return nil, err
	}
	repoRoot, err := s.mergeRootOf(r)
	if err != nil {
		return nil, err
	}
	promptMax, err := conflictAgentPromptMax()
	if err != nil {
		return nil, err
	}
	timeout, err := conflictAgentTimeout()
	if err != nil {
		return nil, err
	}
	hold := conflictHoldFrom(ctx)
	det, err := runtime.ParseConflictsCtx(ctx, repoRoot)
	if err != nil {
		return nil, fmt.Errorf("parse conflicts: %w", err)
	}
	if len(det.Files) == 0 {
		// Nothing to resolve — return the empty snapshot so the UI
		// reflects the (already-clean) state.
		return conflictsResponse(r, det.Files)
	}
	readable, skipped := readConflicts(det.Files)
	readable, skipped = fitResolverPrompt(readable, skipped, promptMax)
	if len(readable) == 0 {
		reasons := make([]string, len(skipped))
		for i, f := range skipped {
			reasons[i] = f.Reason
		}
		return nil, fmt.Errorf("no conflicted file the resolver can read — resolve them with git: %s", strings.Join(reasons, "; "))
	}

	registry := auxllm.Registry()
	spec, err := resolveResolverModel(registry, modelSpec)
	if err != nil {
		return nil, err
	}
	if err := contentRefusal(r.ContentBoundary, r.RunnerPool, spec); err != nil {
		return nil, err
	}
	client, err := registry.Resolve(spec)
	if err != nil {
		return nil, fmt.Errorf("resolve model %q: %w", spec, err)
	}

	prompt, err := buildResolverPrompt(readable)
	if err != nil {
		return nil, fmt.Errorf("build prompt: %w", err)
	}
	// What the staging compares the answer with: each shown file's path
	// and content. The listing itself is garbage before the model call.
	shown := make(map[string]string, len(readable))
	var shownBytes int64
	for _, f := range readable {
		shown[f.Path] = f.Content
		shownBytes += int64(len(f.Path) + len(f.Content))
	}
	if err := hold.Resize(ctx, agentModelCallWeight(int64(len(prompt)), shownBytes, promptMax)); err != nil {
		return nil, err
	}

	opts := model.GenerationOptions{
		Model:          spec,
		System:         resolverSystemPrompt,
		Messages:       []api.Message{userMessage(prompt)},
		ExplicitSchema: json.RawMessage(resolverSchema),
		SchemaName:     "merge_conflict_resolution",
		MaxTokens:      32_000, // resolver can emit large files verbatim
	}
	callCtx, cancel := ctx, context.CancelFunc(func() {})
	if timeout > 0 {
		callCtx, cancel = context.WithTimeout(ctx, timeout)
	}
	res, err := model.GenerateObjectDirect[resolverResponse](callCtx, client, opts)
	timedOut := callCtx.Err() != nil && ctx.Err() == nil
	cancel()
	if err != nil {
		if timedOut {
			return nil, fmt.Errorf("agent call: the model did not answer within %s (%s): %w", timeout, EnvConflictAgentTimeout, err)
		}
		return nil, fmt.Errorf("agent call: %w", err)
	}

	// The staging holds the conflicts it reads again, then the listing it
	// answers with and its skipped files, the last of them at most one per
	// shown file answered with nothing.
	worst := slices.Clone(skipped)
	for path := range shown {
		worst = append(worst, AgentSkippedFile{Path: path, Reason: agentNoResolution})
	}
	stage, answer, err := agentStageWeights(shownBytes, promptMax, agentSkippedJSONLen(worst))
	if err != nil {
		return nil, err
	}
	if err := hold.Resize(ctx, max(stage, answer)); err != nil {
		return nil, err
	}
	// Validate + stage. Tolerate the model returning files not in the
	// conflict set (skip them silently) but require at least one
	// staged file — otherwise the operator clicked the button and
	// nothing happened, which is worse than a clear error.
	// The model call above runs outside the host's hold on the repository,
	// on a conflict read before it; the staging runs under the hold, on the
	// conflict read again there (stageAgentResolutions).
	var current *store.Run
	var next runtime.ConflictDetail
	if err := s.underRepository(ctx, repoRoot, func() error {
		var staged map[string]bool
		var err error
		current, staged, err = s.stageAgentResolutions(ctx, runID, repoRoot, shown, res.Object.Files)
		if err != nil {
			return err
		}
		for path := range shown {
			if !staged[path] {
				skipped = append(skipped, AgentSkippedFile{Path: path, Reason: agentNoResolution})
			}
		}
		res, shown = nil, nil
		// A shrink: the staging's share was the larger of the two.
		if err := hold.Resize(ctx, answer); err != nil {
			return err
		}
		next, err = runtime.ParseConflictsCtx(ctx, repoRoot)
		if err != nil {
			return fmt.Errorf("re-parse conflicts: %w", err)
		}
		return nil
	}); err != nil {
		return nil, err
	}
	resp, err := conflictsResponse(current, next.Files)
	if err != nil {
		return nil, err
	}
	sort.Slice(skipped, func(i, j int) bool { return skipped[i].Path < skipped[j].Path })
	resp.AgentSkipped = skipped
	return resp, nil
}

// agentNoResolution is the reason of a shown file the model answered with
// no resolution.
const agentNoResolution = "the resolver returned no resolution for it; resolve it by hand or ask again"

// EnvConflictAgentPromptMB bounds, in MiB, the prompt the merge-conflict
// resolver sends its model: it shows the readable files in listing order
// while the prompt stays under the bound, and a file past it is neither
// shown nor written with an answer (fitResolverPrompt). The bound sets what
// the prompt and the model call may cost the server
// (MergeConflictsAgentWeight, agentModelCallWeight).
const EnvConflictAgentPromptMB = "ITERION_MERGE_CONFLICT_AGENT_PROMPT_MB"

// defaultConflictAgentPromptMB is about 250 thousand tokens of source: far
// more than the resolver's answer can return whole (it rewrites every file
// it shows within its 32000 output tokens).
const defaultConflictAgentPromptMB = 1

// conflictAgentPromptMax reads EnvConflictAgentPromptMB, in bytes; a value
// that is no whole number of MiB from 1 to 1 TiB is an error naming it.
func conflictAgentPromptMax() (int64, error) {
	return runtime.ConflictBoundMB(EnvConflictAgentPromptMB, defaultConflictAgentPromptMB)
}

// The most buildResolverPrompt writes besides the files' paths and
// contents: its first line, and each file's header with its three numbers
// at their widest (twenty bytes each) and the newlines after its content.
const (
	resolverPromptIntroMax = 64
	resolverPromptFileMax  = 86 + 2
)

// fitResolverPrompt keeps of readable, in order, the files whose prompt
// stays under max bytes (resolverPromptIntroMax and, per file,
// resolverPromptFileMax with its path and content) and moves the others to
// unread with their refusal: the model never sees them, so none is written
// with its answer.
func fitResolverPrompt(readable []runtime.ConflictFile, unread []AgentSkippedFile, max int64) ([]runtime.ConflictFile, []AgentSkippedFile) {
	size := int64(resolverPromptIntroMax)
	var shown []runtime.ConflictFile
	for _, f := range readable {
		n := int64(resolverPromptFileMax + len(f.Path) + len(f.Content))
		if size+n > max {
			unread = append(unread, AgentSkippedFile{Path: f.Path, Reason: fmt.Sprintf("%s was not shown to the resolver: with the files before it, its prompt exceeds the %d MiB the resolver sends a model (%s); resolve it by hand", f.Path, max>>20, EnvConflictAgentPromptMB)})
			continue
		}
		size += n
		shown = append(shown, f)
	}
	return shown, unread
}

// readConflicts splits a conflict listing into the files whose content it
// carries, the only ones the resolver shows the model and stages an answer
// for, and the refusals of the others (ReadErr): a file the model never saw
// is never overwritten with its answer.
func readConflicts(files []runtime.ConflictFile) (readable []runtime.ConflictFile, unread []AgentSkippedFile) {
	for _, f := range files {
		if f.ReadErr != "" {
			unread = append(unread, AgentSkippedFile{Path: f.Path, Reason: f.ReadErr})
			continue
		}
		readable = append(readable, f)
	}
	return readable, unread
}

// ErrConflictSetChanged is an agent resolution answering a conflict that is
// no longer the repository's: while the model answered, a file it resolves
// was resolved or edited, the merge was aborted or finalized, or the run's
// record left the conflicted state. Nothing of the answer is written — a
// resolution made meanwhile is never overwritten — and the handler answers
// 409; a retry asks the model about the conflict as it is now.
var ErrConflictSetChanged = errors.New("runview: the merge conflict changed while the agent answered")

// stageAgentResolutions writes the model's answer, under the host's hold on
// repoRoot. shown is the conflict the model was given (each file's path and
// content), read before the hold; the run's status and the conflict are
// read again here, and the answer is staged only when the run is still
// conflicted and every file it resolves is still unmerged with the bytes
// the model saw. Otherwise nothing is staged and the outcome is
// ErrConflictSetChanged. Every file is checked before the first is written,
// so a refusal stages nothing. It returns the run as read here and the
// paths it staged.
func (s *Service) stageAgentResolutions(ctx context.Context, runID, repoRoot string, shown map[string]string, answer []resolverFile) (*store.Run, map[string]bool, error) {
	current, err := s.store.LoadRun(ctx, runID)
	if err != nil {
		return nil, nil, err
	}
	if current.MergeStatus != store.MergeStatusConflicted {
		return nil, nil, fmt.Errorf("%w: run %q is no longer conflicted (merge_status=%q); nothing staged", ErrConflictSetChanged, runID, current.MergeStatus)
	}
	live, err := runtime.ParseConflictsCtx(ctx, repoRoot)
	if err != nil {
		return nil, nil, fmt.Errorf("re-read conflicts: %w", err)
	}
	unmerged := make(map[string]runtime.ConflictFile, len(live.Files))
	for _, f := range live.Files {
		unmerged[f.Path] = f
	}
	var staging []resolverFile
	var moved []string
	for _, f := range answer {
		saw, ok := shown[f.Path]
		if !ok {
			continue
		}
		if runtime.HasConflictMarkers(f.Content) {
			// Agent missed a marker — refuse rather than stage a
			// file that still won't compile.
			return nil, nil, fmt.Errorf("agent left conflict markers in %q; resolve manually", f.Path)
		}
		now, still := unmerged[f.Path]
		switch {
		case !still:
			moved = append(moved, fmt.Sprintf("%s is no longer conflicted", f.Path))
		case now.Content != saw || now.ReadErr != "":
			moved = append(moved, fmt.Sprintf("%s changed since the agent read it", f.Path))
		default:
			staging = append(staging, f)
		}
	}
	if len(moved) > 0 {
		return nil, nil, fmt.Errorf("%w: %s; nothing staged — ask the agent again", ErrConflictSetChanged, strings.Join(moved, ", "))
	}
	if len(staging) == 0 {
		return nil, nil, fmt.Errorf("agent returned no usable resolutions (responded with %d files, none matched the conflict set)", len(answer))
	}
	staged := make(map[string]bool, len(staging))
	for _, f := range staging {
		if err := runtime.StageResolvedFile(repoRoot, f.Path, f.Content); err != nil {
			return nil, nil, fmt.Errorf("stage %s: %w", f.Path, err)
		}
		staged[f.Path] = true
	}
	return current, staged, nil
}

func init() {
	resolveAllConflictsWithAgentImpl = func(ctx context.Context, s *Service, runID, modelSpec string) (*MergeConflictsResponse, error) {
		return s.resolveAllConflictsWithAgent(ctx, runID, modelSpec)
	}
}

// resolveResolverModel picks the model spec to use for the agent
// call. Caller's pin wins; otherwise we fall back to the detector's
// suggested claw model. Returns ErrAgentResolverNotWired when no
// model is available so the UI surfaces a friendly message.
func resolveResolverModel(registry *model.Registry, override string) (string, error) {
	if override != "" {
		return override, nil
	}
	// Honour an explicit operator override via env — useful in
	// devloops where the detector's pick isn't what we want for
	// resolution.
	if env := ir.LookupEnv("ITERION_CONFLICT_RESOLVER_MODEL"); env != "" {
		return env, nil
	}
	report := detect.Detect(context.Background())
	spec := detect.SuggestedModel(detect.BackendClaw, report.Providers)
	if spec == "" {
		return "", ErrAgentResolverNotWired
	}
	return spec, nil
}

// buildResolverPrompt assembles the user-message body for the
// resolver. Each conflicted file is rendered as a `<file path="..."
// hunks="N">` block followed by the full content (markers included).
// The model has been told (system prompt) to emit fully-resolved
// content per file.
func buildResolverPrompt(files []runtime.ConflictFile) (string, error) {
	var b strings.Builder
	b.WriteString("Resolve the following ")
	if len(files) == 1 {
		b.WriteString("conflicted file.\n\n")
	} else {
		fmt.Fprintf(&b, "%d conflicted files.\n\n", len(files))
	}
	for i, f := range files {
		fmt.Fprintf(&b, "--- file %d/%d: %s (%d hunk%s) ---\n",
			i+1, len(files), f.Path, len(f.Hunks), pluralS(len(f.Hunks)))
		b.WriteString(f.Content)
		if !strings.HasSuffix(f.Content, "\n") {
			b.WriteString("\n")
		}
		b.WriteString("\n")
	}
	return b.String(), nil
}

func pluralS(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

// userMessage wraps a text body in an api.Message with the user role.
// Centralised so future agentic features (tool use, system blocks)
// have one place to adjust.
func userMessage(text string) api.Message {
	return api.Message{
		Role:    "user",
		Content: []api.ContentBlock{{Type: "text", Text: text}},
	}
}
