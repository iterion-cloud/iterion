package delegate

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
	"time"

	"github.com/iterion-cloud/iterion/pkg/backend/ambient"
	"github.com/iterion-cloud/iterion/pkg/backend/credroute"
	"github.com/iterion-cloud/iterion/pkg/plugin"
	"github.com/iterion-cloud/iterion/pkg/scripthost"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// IOTask is the on-the-wire form of a [Task] used by the claw
// runner sub-binary IPC.
//
// IOTask carries the serializable Task value fields that the runner may
// need after reconstruction, including prompt-composition inputs,
// multimodal user content, board/session routing, memory routing, and
// tool metadata. The following Task fields are intentionally NOT carried
// over the wire:
//
//   - Sandbox: the [sandbox.Run] handle is not portable across
//     processes (it wraps a live container). The runner is, by
//     definition, *already inside* the sandbox so it doesn't need it.
//   - Hooks: a [TaskHooks] struct of closures. Go closures don't
//     survive process boundaries; intermediate observability events
//     are surfaced via the envelope channel (see [Envelope]) and the
//     launcher fires the hooks on the parent side after demuxing.
//   - MaterializeSecrets: a closure bound to launcher-side secretguard
//     state. Secret materialisation happens on the parent side for
//     host-executed tools; closures cannot be serialized into the runner.
//   - InboxDrain: a launcher-side closure used to drain queued operator
//     messages; closures cannot cross process boundaries.
//
// V2-1+ wire format: NDJSON envelopes (see [Envelope]). The launcher
// emits one [EnvelopeTask] wrapping an IOTask; the runner emits any
// number of intermediate envelopes (tool_call / ask_user /
// session_capture / event) and finishes with one [EnvelopeResult]
// wrapping an [IOResult].
//
// V2-2: the [Task.ToolDefs] slice is carried over the wire as
// [IOToolDef] entries — the [ToolDef.Execute] closure is dropped (it
// captures launcher-side state like the MCP manager). The runner executes
// the in-container tools itself and builds, for each launcher-placed one,
// a proxy ToolDef whose Execute emits [EnvelopeToolCall] and blocks on the
// matching [EnvelopeToolResult] (placement: tool.SandboxPlacementOf).
type IOTask struct {
	// InboxRelayV1 confirms the runner announcement. Zero is an unlimited final drain window.
	InboxRelayV1          *time.Duration   `json:"inbox_relay_v1,omitempty"`
	NodeID                string           `json:"node_id"`
	Iteration             int              `json:"iteration,omitempty"`
	TodoScope             string           `json:"todo_scope,omitempty"`
	SystemPrompt          string           `json:"system_prompt,omitempty"`
	SystemPromptMode      SystemPromptMode `json:"system_prompt_mode,omitempty"`
	UserPrompt            string           `json:"user_prompt,omitempty"`
	UserContent           []ContentBlock   `json:"user_content,omitempty"`
	AllowedTools          []string         `json:"allowed_tools,omitempty"`
	ToolsDeclared         bool             `json:"tools_declared,omitempty"`
	Readonly              bool             `json:"readonly,omitempty"`
	Capabilities          []string         `json:"capabilities,omitempty"`
	StoreDir              string           `json:"store_dir,omitempty"`
	RunStoreDir           string           `json:"run_store_dir,omitempty"`
	Handoff               string           `json:"handoff,omitempty"`
	HandoffMode           string           `json:"handoff_mode,omitempty"`
	BoardHTTPEndpoint     string           `json:"board_http_endpoint,omitempty"`
	ConnectorHTTPEndpoint string           `json:"connector_http_endpoint,omitempty"`
	BoardRunToken         string           `json:"board_run_token,omitempty"`
	RunsHTTPEndpoint      string           `json:"runs_http_endpoint,omitempty"`
	AskUserHTTPEndpoint   string           `json:"ask_user_http_endpoint,omitempty"`
	AskUserRunToken       string           `json:"ask_user_run_token,omitempty"`
	ToolDefs              []IOToolDef      `json:"tool_defs,omitempty"`
	OutputSchema          json.RawMessage  `json:"output_schema,omitempty"`
	Model                 string           `json:"model,omitempty"`
	HasTools              bool             `json:"has_tools,omitempty"`
	ToolMaxSteps          int              `json:"tool_max_steps,omitempty"`
	ToolTurnsAnchor       *string          `json:"tool_turns_anchor,omitempty"`
	MaxTokens             int              `json:"max_tokens,omitempty"`
	WorkDir               string           `json:"work_dir,omitempty"`
	// WorkspaceTrust travels WITH WorkDir, because the two answer one
	// question about the same directory: a runner that rebuilt the task with
	// the trusted zero value would read an outsider's checkout as the
	// tenant's own exactly when the run is sandboxed. A launcher that predates
	// the field sends nothing, which reads as trusted — and for an untrusted
	// task the launcher also announces the trust before the task
	// (EnvelopeWorkspaceTrust), which a runner that predates the field refuses.
	WorkspaceTrust store.RunTrust `json:"workspace_trust,omitempty"`
	// InjectedHooks travels WITH WorkspaceTrust, for the same reason: on an
	// untrusted workspace it is the only hook configuration a node may run
	// (see Task.InjectedHooks), and the on-disk record of those groups lives
	// inside the checkout, where the runner must not go looking for it.
	// Dropped here the sandboxed run fails closed — no hooks at all — which
	// is why the field exists beside SettingsHooks rather than folding into
	// it: SettingsHooks is the workspace's document, this is iterion's own
	// in-memory record.
	InjectedHooks map[string][]any `json:"injected_hooks,omitempty"`
	BaseDir       string           `json:"base_dir,omitempty"`
	RepoRoot      string           `json:"repo_root,omitempty"`
	ProjectDir    string           `json:"project_dir,omitempty"`
	// ScratchDir is the run's scratch read root as the RUNNER sees it —
	// the fixed container path on a sandbox crossing, where the host path
	// would not exist. The runner's read tools (read_file, glob, grep)
	// accept it as a read root beside the workspace (#2650): bots keep
	// their run state there by design, and claude_code's unbounded Read
	// reaches it, so without it a sandboxed claw node cannot read the
	// run's own briefs. Empty from a launcher that predates it: the runner
	// keeps its workspace-only scope. Since the narrowing (#2869) it is
	// the root a runner that predates ScratchReadRoots registers alone:
	// the shared project scratch when the push carries it (the run
	// subtree lies beneath it, so the old runner reads exactly the union
	// the new one does), else the run subtree. Written by the launcher at
	// the crossing (model.ClawBackend.runnerIOTask) from the engine's
	// SetScratchDirs push, which Task.ScratchReadRoots carried.
	ScratchDir string `json:"scratch_dir,omitempty"`
	// ScratchReadRoots is the ordered narrowing list (#2869): the run
	// family's scratch subtree first, then the shared project scratch
	// while the workflow still references it. A runner that reads it
	// registers every entry; one that predates it registers ScratchDir
	// alone. Empty from a launcher that predates the narrowing:
	// ScratchDir alone then holds the legacy project scratch.
	ScratchReadRoots []string `json:"scratch_read_roots,omitempty"`
	// ScratchAnchor is the project scratch the ScratchReadRoots lie
	// beneath (#2869): the runner attaches each root below it as a nested
	// read root (tool.ReadScope.AddExtraRootBeneath), never following a
	// link between the two — other runs write the shared scratch, so a
	// link planted at runs/<id> must contain nothing rather than become
	// the root. Empty from a launcher that predates it: every root then
	// attaches plain.
	ScratchAnchor string `json:"scratch_anchor,omitempty"`
	// SkillAllowlist is the run's pinned skill set as the RUNNER serves it
	// (iterion#1719): name → path WORKSPACE-RELATIVE, so the value means the
	// same thing on both sides of the sandbox wire (the host's absolute
	// paths would not exist in the container). Never set from a Task field
	// — the launcher re-roots Task.SkillAllowlist at the crossing
	// (model.ClawBackend.runnerIOTask), the way ScratchDir is written
	// there. SkillAllowlistArmed carries the pinned mode itself: an armed
	// run with no owned skills crosses an empty map, which `omitempty`
	// would drop, and the runner must refuse rather than walk.
	SkillAllowlist         map[string]string `json:"skill_allowlist,omitempty"`
	SkillAllowlistArmed    bool              `json:"skill_allowlist_armed,omitempty"`
	ReasoningEffort        string            `json:"reasoning_effort,omitempty"`
	Ultracode              bool              `json:"ultracode,omitempty"`
	SecretsHygiene         bool              `json:"secrets_hygiene,omitempty"`
	SecretFiles            []SecretFileHint  `json:"secret_files,omitempty"`
	CursorFragments        []string          `json:"cursor_fragments,omitempty"`
	SkillHints             []SkillHint       `json:"skill_hints,omitempty"`
	PresetFragment         string            `json:"preset_fragment,omitempty"`
	CompactThresholdRatio  float64           `json:"compact_threshold_ratio,omitempty"`
	CompactPreserveRecent  int               `json:"compact_preserve_recent,omitempty"`
	SessionID              string            `json:"session_id,omitempty"`
	SessionSlot            string            `json:"session_slot,omitempty"`
	ForkSession            bool              `json:"fork_session,omitempty"`
	SessionFingerprint     string            `json:"session_fingerprint,omitempty"`
	ProviderHint           string            `json:"provider_hint,omitempty"`
	InteractionEnabled     bool              `json:"interaction_enabled,omitempty"`
	ResumeConversation     json.RawMessage   `json:"resume_conversation,omitempty"`
	ResumePendingToolUseID string            `json:"resume_pending_tool_use_id,omitempty"`
	ResumeAnswer           string            `json:"resume_answer,omitempty"`
	// ResumeCommandNarrowing is the checkpointed command narrowing (#1717)
	// the resumed generation re-pins — it must cross beside the
	// conversation: a resumed SANDBOXED node rebuilds its loop in the
	// container, where the bound the paused generation held is otherwise
	// lost.
	ResumeCommandNarrowing *CommandNarrowingState `json:"resume_command_narrowing,omitempty"`
	Memory                 *MemorySpec            `json:"memory,omitempty"`
	// HostMemory is the node's memory when the launcher serves it: the runner
	// forwards each call instead of opening a store of its own.
	HostMemory           *MemorySpec                 `json:"host_memory,omitempty"`
	AutoMemoryDir        string                      `json:"auto_memory_dir,omitempty"`
	AutoMemoryPrompt     string                      `json:"auto_memory_prompt,omitempty"`
	AmbientContext       string                      `json:"ambient_context,omitempty"`
	AmbientContextSource string                      `json:"ambient_context_source,omitempty"`
	Codemode             bool                        `json:"codemode,omitempty"`
	CodemodeBounds       *scripthost.Limits          `json:"codemode_bounds,omitempty"`
	SubagentReserve      *scripthost.SubagentReserve `json:"codemode_subagents,omitempty"`
	// CodemodeState requires the matching pre-task capability marker. No
	// bank identity or storage quota crosses this transport.
	CodemodeState bool                  `json:"codemode_state,omitempty"`
	CompressMode  string                `json:"compress_mode,omitempty"`
	Rewriters     []plugin.RewriterSpec `json:"rewriters,omitempty"`
	SettingsHooks json.RawMessage       `json:"settings_hooks,omitempty"`
	// Retry is the launcher's claw retry budget, which is the backend's
	// rather than the task's: no Task field carries it. The runner retries
	// with it instead of reading its own env, so a variable a repository's
	// devcontainer declares cannot set how many attempts are billed. Nil
	// from a launcher that predates it: the runner keeps the built-in
	// defaults.
	Retry *IORetryPolicy `json:"retry,omitempty"`
	// SlashCommandMaxBytes is the launcher's answer for the `command`
	// tool's body/expansion ceiling, in the registration's vocabulary (0 =
	// the built-in default, negative = unbounded). The dial that resolves
	// it is read on the HOST (model.SlashCommandMaxBytesForRegistry,
	// ITERION_CLAW_SLASH_COMMAND_MAX_BYTES): the tool is PlacementSandbox,
	// so the registration that executes in a sandboxed run is the
	// container's, and the container's environment carries no dial — an
	// operator who tightens the ceiling for a review run would otherwise
	// keep the default there. 0 from a launcher that predates the field:
	// the runner keeps the built-in default, as it did.
	SlashCommandMaxBytes int `json:"slash_command_max_bytes,omitempty"`
	// LauncherEndsNodeSession says the launcher spawned the runner inside the
	// node's session and ends that session when the node ends
	// (docs/adr/127-an-agent-nodes-processes-end-with-the-node.md): what the
	// runner starts carries it already, and the launcher's sweep is the one
	// that stops and reports it. False from a launcher that predates it: the
	// runner then ends a session of its own.
	LauncherEndsNodeSession bool `json:"launcher_ends_node_session,omitempty"`
	// CredentialFunds is the crossing's record of the env it composed: each
	// credential variable it wrote, and the Spend whose credential that
	// variable carries — a run's key, its forfait, the pod's own — never a
	// value. The runner names every call it makes (the node's, a
	// subagent's) through it, and its events and its result carry what each
	// spent (ADR-161 decision 8: the keys are written by the process that
	// built the call). Never set from a Task field — the launcher writes it
	// at the crossing (model.ClawBackend.runnerIOTask). Nil from a launcher
	// that predates it: the runner's calls name no credential.
	CredentialFunds map[string]credroute.Spend `json:"credential_funds,omitempty"`
	// Values is the task's value contract (Task.Values). It does not ride
	// the object: an exact task crosses in the exact task frame instead
	// (MarshalJSON), which a runner that predates it fails to decode before
	// any model call, and which a runner that knows it reads back here
	// (UnmarshalJSON). A legacy task crosses as the plain object, byte for
	// byte as before.
	Values ValueContract `json:"-"`
}

// ExactTaskFrame is the version tag of the exact task frame: an Exact run's
// task crosses the sandbox wire as the JSON array [ExactTaskFrame, <task>],
// the frame being the capability marker of ADR-181 P9b. A runner that
// predates it decodes a task envelope into an IOTask object and refuses the
// array ("cannot unmarshal array"), before any model call; the launcher then
// reads no announcement in the result (IOResult.ValueFormat) and refuses the
// crossing, typed. A runner that reads the frame's version tag announces the
// contract on every result it writes for the task, its own refusals
// included, a malformed shape or body among them.
const ExactTaskFrame = "iterion.exact-task/1"

// MarshalJSON writes a legacy task as its object and an exact task in the
// exact task frame.
func (t IOTask) MarshalJSON() ([]byte, error) {
	type object IOTask
	body, err := json.Marshal(object(t))
	if err != nil || !t.Values.Exact() {
		return body, err
	}
	return json.Marshal([]any{ExactTaskFrame, json.RawMessage(body)})
}

// UnmarshalJSON reads a task object as a legacy task, and an exact task
// frame as an exact task. The contract is read off the frame's version tag
// before the shape and the body decode, so a frame of ExactTaskFrame that is
// malformed still carries the exact contract for the runner's refusal. A
// frame of another version is refused: this runner cannot know what it
// promises.
func (t *IOTask) UnmarshalJSON(data []byte) error {
	type object IOTask
	t.Values = ValueContract{}
	trimmed := bytes.TrimLeft(data, " \t\r\n")
	if len(trimmed) == 0 || trimmed[0] != '[' {
		if err := json.Unmarshal(data, (*object)(t)); err != nil {
			return err
		}
		return nil
	}
	var frame []json.RawMessage
	if err := json.Unmarshal(data, &frame); err != nil {
		return fmt.Errorf("delegate: decode the task frame: %w", err)
	}
	var version string
	versionOK := len(frame) > 0 && json.Unmarshal(frame[0], &version) == nil
	if versionOK && version == ExactTaskFrame {
		t.Values = ExactValueContract()
	}
	if len(frame) != 2 || !versionOK {
		return fmt.Errorf("delegate: a task frame is [version, task], got %d elements", len(frame))
	}
	if version != ExactTaskFrame {
		return fmt.Errorf("delegate: task frame %q is not %q, the one this runner reads — upgrade the runner", version, ExactTaskFrame)
	}
	if err := json.Unmarshal(frame[1], (*object)(t)); err != nil {
		return fmt.Errorf("delegate: decode the exact task: %w", err)
	}
	return nil
}

// IORetryPolicy is model.RetryPolicy on the wire (this package cannot
// import model), resolved by the launcher: every field is set. A zero field
// would mean the default, as it does there.
type IORetryPolicy struct {
	MaxAttempts          int           `json:"max_attempts,omitempty"`
	MaxAttemptsTransient int           `json:"max_attempts_transient,omitempty"`
	BackoffBase          time.Duration `json:"backoff_base,omitempty"`
}

// IOToolDef is the wire form of a [ToolDef]. The Execute closure is
// dropped — Go closures don't survive process boundaries — and the
// runner builds proxies whose Execute round-trips through the
// envelope channel back to the launcher's original ToolDef. V2-2.
type IOToolDef struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"input_schema,omitempty"`
}

// IOResult is the on-the-wire form of a [Result] returned by the
// claw runner. Carries an explicit Error string for protocol-level
// failures (the runner's exit code is also non-zero in that case,
// but the structured Error lets the launcher surface a typed
// message without re-parsing stderr).
type IOResult struct {
	CostUSD            float64 `json:"cost_usd,omitempty"`
	UnreportedCalls    int     `json:"usage_unreported_calls,omitempty"`
	CostIsSessionTotal bool    `json:"cost_is_session_total,omitempty"`
	EffectiveModel     string  `json:"effective_model,omitempty"`
	ContextWindow      int     `json:"context_window,omitempty"`
	MaxOutputTokens    int     `json:"max_output_tokens,omitempty"`
	PeakInputTokens    int     `json:"peak_input_tokens,omitempty"`
	ThinkingTokens     int     `json:"thinking_tokens,omitempty"`
	ThinkingMs         int     `json:"thinking_ms,omitempty"`
	ToolTurns          int     `json:"tool_turns,omitempty"`
	// ToolExecuted is Result.ToolExecuted: false is a real answer (only
	// refused or malformed calls), nil means the runner predates it.
	ToolExecuted *bool `json:"tool_executed,omitempty"`
	// The efforts the in-container call's model requests carried
	// (Result.WireReasoningEffort*): the launcher records what reached the
	// model, not only what it handed the runner.
	WireReasoningEffort         string `json:"wire_reasoning_effort,omitempty"`
	WireReasoningEffortLast     string `json:"wire_reasoning_effort_last,omitempty"`
	WireReasoningEffortReported bool   `json:"wire_reasoning_effort_reported,omitempty"`

	Output              map[string]any  `json:"output,omitempty"`
	Tokens              int             `json:"tokens,omitempty"`
	DurationMS          int64           `json:"duration_ms,omitempty"`
	ExitCode            int             `json:"exit_code,omitempty"`
	Stderr              string          `json:"stderr,omitempty"`
	BackendName         string          `json:"backend_name,omitempty"`
	RawOutputLen        int             `json:"raw_output_len,omitempty"`
	ParseFallback       bool            `json:"parse_fallback,omitempty"`
	ParseError          string          `json:"parse_error,omitempty"`
	FormattingPassUsed  bool            `json:"formatting_pass_used,omitempty"`
	SessionID           string          `json:"session_id,omitempty"`
	SessionFingerprint  string          `json:"session_fingerprint,omitempty"`
	PendingConversation json.RawMessage `json:"pending_conversation,omitempty"`
	PendingToolUseID    string          `json:"pending_tool_use_id,omitempty"`
	// PendingPermissionInput is the exact captured arguments of a
	// permission-gate pause (#3513): the approval binds to these bytes, so
	// the pause cannot checkpoint without them crossing. The in-process
	// Result field is json:"-" — only this wire form carries it.
	PendingPermissionInput json.RawMessage `json:"pending_permission_input,omitempty"`
	// PendingCommandNarrowing rides the pause the container raised (#1717):
	// the bound the in-container generation held crosses back with the
	// conversation, or the resumed crossing restarts unbounded.
	PendingCommandNarrowing *CommandNarrowingState `json:"pending_command_narrowing,omitempty"`
	// Credential is what the runner's call spent, as the runner's own walk
	// named it through the crossing's record (Result.Credential): the
	// launcher relays it verbatim. Nil from a runner that predates it, or a
	// call that named none.
	Credential *credroute.Spend `json:"credential,omitempty"`
	Error      string           `json:"error,omitempty"`
	// AmbiguousEffect prevents a retry after an indeterminate side effect.
	// A diagnostic string cannot carry this classification.
	AmbiguousEffect bool `json:"ambiguous_effect,omitempty"`
	// ForkReplayRefusal says Error is the in-container backend's refusal of
	// a run fork's replay, and names its kind (model.ForkReplayRefusalKind;
	// empty: no refusal): the launcher rebuilds the type, which the engine
	// records as RESUME_INVALID and the fallback chain stops on.
	ForkReplayRefusal string `json:"fork_replay_refusal,omitempty"`
	// ProviderError carries a typed provider refusal across the runner. Error
	// remains the human-readable wrapper; it is never parsed for HTTP status.
	ProviderError *api.APIError `json:"provider_error,omitempty"`
	// ProviderErrorStream says ProviderError was raised mid-stream (an error
	// event of the response stream, not the HTTP refusal of the request), so
	// the launcher rebuilds the stream error the in-process path returns and
	// both classify it alike.
	ProviderErrorStream bool `json:"provider_error_stream,omitempty"`
	// ValueFormat is the runner's announcement that it read the task under
	// the exact contract (Result.Values): 2 when it did, absent otherwise.
	// The launcher of an exact task refuses a result that does not carry it
	// (an image that predates the exact task frame) and reads Output under
	// the exact contract (DecodeIOResult). A runner that read the exact task
	// frame and refused the task before running it — a malformed body, a
	// skew with the launcher — announces it on that refusal too, so its
	// cause and its exit status reach the node as a legacy run reports them;
	// a runner that did not read the exact task frame announces nothing.
	ValueFormat int `json:"value_format,omitempty"`
}

// exactResultFormat is IOResult.ValueFormat's announcement of the exact
// contract: the run value format it reads (store.ExactValueFormat).
const exactResultFormat = int(store.ExactValueFormat)

// AnnouncesExactValues reports whether the runner announced it read the task
// under the exact contract.
func (r IOResult) AnnouncesExactValues() bool { return r.ValueFormat == exactResultFormat }

// DecodeIOResult reads a result envelope's data under values: under the
// legacy contract json.Unmarshal, as always; under the exact contract the
// same, except Output, which decodes through the exact reading — a number
// keeps its lexeme, and an Output the exact reading cannot hold is refused
// (ErrExactValueRefused).
func DecodeIOResult(ctx context.Context, data []byte, values ValueContract) (IOResult, error) {
	var res IOResult
	if !values.Exact() {
		err := json.Unmarshal(data, &res)
		return res, err
	}
	var wire struct {
		IOResult
		Output json.RawMessage `json:"output,omitempty"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return IOResult{}, err
	}
	res = wire.IOResult
	if len(wire.Output) == 0 {
		return res, nil
	}
	output, ok, err := values.DecodeObject(ctx, wire.Output)
	if err != nil {
		return IOResult{}, fmt.Errorf("output: %w", err)
	}
	if !ok {
		return IOResult{}, errors.New("output is not a JSON object")
	}
	res.Output = output
	return res, nil
}

// ToIOTask converts a [Task] to its wire form. The Sandbox handle and
// closure fields are dropped; the [ToolDef.Execute] closures are
// replaced by metadata-only [IOToolDef] entries (V2-2 — the runner
// executes the in-container tools and proxies the launcher-placed ones).
func ToIOTask(t Task) IOTask {
	var ioToolDefs []IOToolDef
	if len(t.ToolDefs) > 0 {
		ioToolDefs = make([]IOToolDef, len(t.ToolDefs))
		for i, td := range t.ToolDefs {
			ioToolDefs[i] = IOToolDef{
				Name:        td.Name,
				Description: td.Description,
				InputSchema: td.InputSchema,
			}
		}
	}
	return IOTask{
		NodeID:                 t.NodeID,
		Iteration:              t.Iteration,
		TodoScope:              t.TodoScope,
		SystemPrompt:           t.SystemPrompt,
		SystemPromptMode:       t.SystemPromptMode,
		UserPrompt:             t.UserPrompt,
		UserContent:            t.UserContent,
		AllowedTools:           t.AllowedTools,
		ToolsDeclared:          t.ToolsDeclared,
		Readonly:               t.Readonly,
		Capabilities:           t.Capabilities,
		StoreDir:               t.StoreDir,
		RunStoreDir:            t.RunStoreDir,
		Handoff:                t.Handoff,
		HandoffMode:            t.HandoffMode,
		BoardHTTPEndpoint:      t.BoardHTTPEndpoint,
		ConnectorHTTPEndpoint:  t.ConnectorHTTPEndpoint,
		BoardRunToken:          t.BoardRunToken,
		RunsHTTPEndpoint:       t.RunsHTTPEndpoint,
		AskUserHTTPEndpoint:    t.AskUserHTTPEndpoint,
		AskUserRunToken:        t.AskUserRunToken,
		ToolDefs:               ioToolDefs,
		OutputSchema:           t.OutputSchema,
		Model:                  t.Model,
		HasTools:               t.HasTools,
		ToolMaxSteps:           t.ToolMaxSteps,
		ToolTurnsAnchor:        t.ToolTurnsAnchor,
		MaxTokens:              t.MaxTokens,
		WorkDir:                t.WorkDir,
		WorkspaceTrust:         t.WorkspaceTrust,
		InjectedHooks:          t.InjectedHooks,
		BaseDir:                t.BaseDir,
		RepoRoot:               t.RepoRoot,
		ProjectDir:             t.ProjectDir,
		ScratchReadRoots:       t.ScratchReadRoots,
		ScratchAnchor:          t.ScratchAnchor,
		ReasoningEffort:        t.ReasoningEffort,
		Ultracode:              t.Ultracode,
		SecretsHygiene:         t.SecretsHygiene,
		SecretFiles:            t.SecretFiles,
		CursorFragments:        t.CursorFragments,
		SkillHints:             t.SkillHints,
		PresetFragment:         t.PresetFragment,
		CompactThresholdRatio:  t.CompactThresholdRatio,
		CompactPreserveRecent:  t.CompactPreserveRecent,
		SessionID:              t.SessionID,
		SessionSlot:            t.SessionSlot,
		ForkSession:            t.ForkSession,
		SessionFingerprint:     t.SessionFingerprint,
		ProviderHint:           t.ProviderHint,
		InteractionEnabled:     t.InteractionEnabled,
		ResumeConversation:     t.ResumeConversation,
		ResumePendingToolUseID: t.ResumePendingToolUseID,
		ResumeAnswer:           t.ResumeAnswer,
		ResumeCommandNarrowing: t.ResumeCommandNarrowing,
		Memory:                 t.Memory,
		AutoMemoryDir:          t.AutoMemoryDir,
		AutoMemoryPrompt:       t.AutoMemoryPrompt,
		AmbientContext:         t.AmbientContext.String(),
		AmbientContextSource:   t.AmbientContextSource,
		Codemode:               t.Codemode,
		CodemodeBounds:         t.CodemodeBounds,
		SubagentReserve:        t.SubagentReserve,
		CompressMode:           t.CompressMode,
		Rewriters:              t.Rewriters,
		SettingsHooks:          t.SettingsHooks,
		Values:                 t.Values,
	}
}

// FromIOTask converts an [IOTask] back to a [Task]. Sandbox is left
// nil (the runner is inside the sandbox already); ToolDefs is left
// nil (the runner registers them on its own); Hooks, MaterializeSecrets,
// and InboxDrain are left zero (closures don't cross processes —
// intermediate events are surfaced through the envelope channel).
func FromIOTask(t IOTask) Task {
	return Task{
		NodeID:                 t.NodeID,
		Iteration:              t.Iteration,
		TodoScope:              t.TodoScope,
		SystemPrompt:           t.SystemPrompt,
		SystemPromptMode:       t.SystemPromptMode,
		UserPrompt:             t.UserPrompt,
		UserContent:            t.UserContent,
		AllowedTools:           t.AllowedTools,
		ToolsDeclared:          t.ToolsDeclared,
		Readonly:               t.Readonly,
		Capabilities:           t.Capabilities,
		StoreDir:               t.StoreDir,
		RunStoreDir:            t.RunStoreDir,
		Handoff:                t.Handoff,
		HandoffMode:            t.HandoffMode,
		BoardHTTPEndpoint:      t.BoardHTTPEndpoint,
		ConnectorHTTPEndpoint:  t.ConnectorHTTPEndpoint,
		BoardRunToken:          t.BoardRunToken,
		RunsHTTPEndpoint:       t.RunsHTTPEndpoint,
		AskUserHTTPEndpoint:    t.AskUserHTTPEndpoint,
		AskUserRunToken:        t.AskUserRunToken,
		OutputSchema:           t.OutputSchema,
		Model:                  t.Model,
		HasTools:               t.HasTools,
		ToolMaxSteps:           t.ToolMaxSteps,
		ToolTurnsAnchor:        t.ToolTurnsAnchor,
		MaxTokens:              t.MaxTokens,
		WorkDir:                t.WorkDir,
		WorkspaceTrust:         t.WorkspaceTrust,
		InjectedHooks:          t.InjectedHooks,
		BaseDir:                t.BaseDir,
		RepoRoot:               t.RepoRoot,
		ProjectDir:             t.ProjectDir,
		ScratchReadRoots:       t.ScratchReadRoots,
		ScratchAnchor:          t.ScratchAnchor,
		ReasoningEffort:        t.ReasoningEffort,
		Ultracode:              t.Ultracode,
		SecretsHygiene:         t.SecretsHygiene,
		SecretFiles:            t.SecretFiles,
		CursorFragments:        t.CursorFragments,
		SkillHints:             t.SkillHints,
		PresetFragment:         t.PresetFragment,
		CompactThresholdRatio:  t.CompactThresholdRatio,
		CompactPreserveRecent:  t.CompactPreserveRecent,
		SessionID:              t.SessionID,
		SessionSlot:            t.SessionSlot,
		ForkSession:            t.ForkSession,
		SessionFingerprint:     t.SessionFingerprint,
		ProviderHint:           t.ProviderHint,
		InteractionEnabled:     t.InteractionEnabled,
		ResumeConversation:     t.ResumeConversation,
		ResumePendingToolUseID: t.ResumePendingToolUseID,
		ResumeAnswer:           t.ResumeAnswer,
		ResumeCommandNarrowing: t.ResumeCommandNarrowing,
		Memory:                 t.Memory,
		AutoMemoryDir:          t.AutoMemoryDir,
		AutoMemoryPrompt:       t.AutoMemoryPrompt,
		AmbientContext:         ambientFromIO(t.AmbientContext),
		AmbientContextSource:   t.AmbientContextSource,
		Codemode:               t.Codemode,
		CodemodeBounds:         t.CodemodeBounds,
		SubagentReserve:        t.SubagentReserve,
		CompressMode:           t.CompressMode,
		Rewriters:              t.Rewriters,
		SettingsHooks:          t.SettingsHooks,
		Values:                 t.Values,
	}
}

// ToIOResult converts a [Result] to its wire form.
func ToIOResult(r Result) IOResult {
	var credential *credroute.Spend
	if r.Credential != (credroute.Spend{}) {
		c := r.Credential
		credential = &c
	}
	var toolExecuted *bool
	if r.ToolExecuted != nil {
		v := *r.ToolExecuted
		toolExecuted = &v
	}
	return IOResult{
		Credential:         credential,
		Output:             r.Output,
		Tokens:             r.Tokens,
		CostUSD:            r.CostUSD,
		UnreportedCalls:    r.UnreportedCalls,
		CostIsSessionTotal: r.CostIsSessionTotal,
		EffectiveModel:     r.EffectiveModel,
		ContextWindow:      r.ContextWindow,
		MaxOutputTokens:    r.MaxOutputTokens,
		PeakInputTokens:    r.PeakInputTokens,
		ThinkingTokens:     r.ThinkingTokens,
		ThinkingMs:         r.ThinkingMs,
		ToolTurns:          r.ToolTurns,
		ToolExecuted:       toolExecuted,

		WireReasoningEffort:         r.WireReasoningEffort,
		WireReasoningEffortLast:     r.WireReasoningEffortLast,
		WireReasoningEffortReported: r.WireReasoningEffortReported,

		DurationMS:              r.Duration.Milliseconds(),
		ExitCode:                r.ExitCode,
		Stderr:                  r.Stderr,
		BackendName:             r.BackendName,
		RawOutputLen:            r.RawOutputLen,
		ParseFallback:           r.ParseFallback,
		ParseError:              r.ParseError,
		FormattingPassUsed:      r.FormattingPassUsed,
		SessionID:               r.SessionID,
		SessionFingerprint:      r.SessionFingerprint,
		PendingConversation:     r.PendingConversation,
		PendingToolUseID:        r.PendingToolUseID,
		PendingCommandNarrowing: r.PendingCommandNarrowing,

		PendingPermissionInput: r.PendingPermissionInput,
		ValueFormat:            ioValueFormat(r.Values),
	}
}

// ioValueFormat is the announcement a result of contract c carries.
func ioValueFormat(c ValueContract) int {
	if c.Exact() {
		return exactResultFormat
	}
	return 0
}

// FromIOResult converts an [IOResult] back to a [Result]. The Error
// field is dropped — the launcher surfaces it via a separate error
// return value, not by populating the Result.
func FromIOResult(r IOResult) Result {
	var credential credroute.Spend
	if r.Credential != nil {
		credential = *r.Credential
	}
	var toolExecuted *bool
	if r.ToolExecuted != nil {
		v := *r.ToolExecuted
		toolExecuted = &v
	}
	return Result{
		Credential:         credential,
		Output:             r.Output,
		Tokens:             r.Tokens,
		CostUSD:            r.CostUSD,
		UnreportedCalls:    r.UnreportedCalls,
		CostIsSessionTotal: r.CostIsSessionTotal,
		EffectiveModel:     r.EffectiveModel,
		ContextWindow:      r.ContextWindow,
		MaxOutputTokens:    r.MaxOutputTokens,
		PeakInputTokens:    r.PeakInputTokens,
		ThinkingTokens:     r.ThinkingTokens,
		ThinkingMs:         r.ThinkingMs,
		ToolTurns:          r.ToolTurns,
		ToolExecuted:       toolExecuted,

		WireReasoningEffort:         r.WireReasoningEffort,
		WireReasoningEffortLast:     r.WireReasoningEffortLast,
		WireReasoningEffortReported: r.WireReasoningEffortReported,

		Duration:                time.Duration(r.DurationMS) * time.Millisecond,
		ExitCode:                r.ExitCode,
		Stderr:                  r.Stderr,
		BackendName:             r.BackendName,
		RawOutputLen:            r.RawOutputLen,
		ParseFallback:           r.ParseFallback,
		ParseError:              r.ParseError,
		FormattingPassUsed:      r.FormattingPassUsed,
		SessionID:               r.SessionID,
		SessionFingerprint:      r.SessionFingerprint,
		PendingConversation:     r.PendingConversation,
		PendingToolUseID:        r.PendingToolUseID,
		PendingCommandNarrowing: r.PendingCommandNarrowing,

		PendingPermissionInput: r.PendingPermissionInput,
		Values:                 resultValueContract(r),
	}
}

// resultValueContract is the contract a result's announcement names.
func resultValueContract(r IOResult) ValueContract {
	if r.AnnouncesExactValues() {
		return ExactValueContract()
	}
	return ValueContract{}
}

// ambientFromIO decodes the wire spelling of an ambient-context policy. An
// empty or unknown value, from a host older than the field, is the default.
func ambientFromIO(s string) ambient.Policy {
	p, _ := ambient.Parse(s)
	return p
}
