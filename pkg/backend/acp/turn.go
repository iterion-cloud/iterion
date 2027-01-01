package acp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync/atomic"

	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
	"github.com/iterion-cloud/iterion/pkg/errtrack"
)

// TurnProvider adapts a stateless ACP decision to the client of the claw
// generation loop. The agent sees the already screened conversation and tool
// schemas. It never receives an Execute closure, an approval or a run token.
// All effects, including ask_user and Codemode, stay in claw's dispatcher.
type TurnProvider struct {
	Agent Implementation
	Model string
	// RelayMaxCalls grants a sandbox invocation this many model calls across
	// its entire generation loop, independently of tool_max_steps. Only a
	// positive value opts into sandbox relay. Direct turns are unaffected.
	RelayMaxCalls int
	// SystemPromptMode is the ACP systemPrompt mode of each session: empty
	// is "append". Another mode must be advertised by the adapter, or the
	// session is refused before session/new.
	SystemPromptMode string
	// ImageFormats lists the inline image formats ("png", "jpeg", ...) the
	// pair is witnessed to forward to its vendor byte for byte within the
	// CLI's resampling bound, AnimationBound's values. Past it the CLI
	// resamples an image it can decode (Claude Code: longest side resized
	// to 2000 px, an image over 512,000 decoded bytes re-encoded as JPEG;
	// Codex: resized to 2048 px on the longest side and 2,500 32x32
	// patches; JPEG and WebP kept in their format, PNG and GIF written as
	// PNG, possibly larger). An attachment in another format is refused
	// before launch. Empty admits every format validInlineImage accepts.
	ImageFormats []string
	// ImagePixelLimit is the largest width x height the CLI decodes. A
	// larger attachment, which the CLI could not process, is refused
	// before launch. Zero bounds nothing.
	ImagePixelLimit int64
	// AnimationBound is the CLI's resampling bound, past which it flattens
	// an animated image (see imageInfo) to a still: such an attachment is
	// refused before launch, whatever its format. A still image past the
	// bound is admitted and resampled. An image the CLI cannot process,
	// within the bound or past it, reaches the vendor as a text note in
	// place of the image: the gateway refuses that request before any
	// vendor call.
	AnimationBound ImageBound
	// Open must provision a fresh, isolated agent with native tools, automatic
	// retries, other models and ambient sources disabled. It enforces Limits
	// before inference or refuses. No command comes from the workflow.
	Open func(context.Context, Limits) (TurnLaunch, error)
}

// SandboxCallLimit is enforced by the launcher across all calls in one invocation.
func (p TurnProvider) SandboxCallLimit() int { return p.RelayMaxCalls }

// Limits describes the requested inference, without its user data.
// Images is the number of inline images the turn attaches: the CLI's
// request must carry exactly that many image blocks.
type Limits struct {
	Model           string
	MaxTokens       int
	ReasoningEffort string
	Thinking        *api.ThinkingConfig
	Images          int
}

// TurnLaunch is owned by one call. The launcher attests the binary, placement
// and provider independently of the untrusted initialize response.
type TurnLaunch struct {
	Stream        io.ReadWriteCloser
	Cwd           string
	Meta          Entity
	MaxFrameBytes int
	// Configure selects advertised options required by this specific harness.
	Configure func(context.Context, *Client, string) error
	// Report is called after the agent has been closed. The authoritative
	// provider must attest exactly one settled request and its usage. A missing
	// receipt, extra request or disagreement cannot authorize a tool.
	Report func() (Receipt, error)
	// Release disposes of a provisioned sandbox on every path, including
	// failed negotiation before a prompt or receipt exists.
	Release func()
	gateway *turnGateway
}

// Receipt counts non-overlapping token classes. Thinking is part of output.
// Context occupancy and cumulative session cost are never token counters.
type Receipt struct {
	Model                                          string
	Input, Output, CacheRead, CacheWrite, Thinking int
}

var _ api.APIClient = (*TurnProvider)(nil)

// ReturnsCompleteStream signals that the entire turn, including any effects,
// runs during StreamResponse. A successful return is buffered and closed.
func (TurnProvider) ReturnsCompleteStream() bool { return true }

func (r Receipt) bill() delegate.RelayUsage {
	return delegate.RelayUsage{Input: r.Input, Output: r.Output, CacheRead: r.CacheRead, CacheWrite: r.CacheWrite, Thinking: r.Thinking}
}

type failedTurn struct {
	cause   error
	receipt Receipt
}

func (e *failedTurn) Error() string { return e.cause.Error() }
func (e *failedTurn) Unwrap() error { return e.cause }
func (e *failedTurn) FailedCallUsage() (input, output, cacheRead, cacheWrite, thinking int) {
	r := e.receipt
	return r.Input, r.Output, r.CacheRead, r.CacheWrite, r.Thinking
}

func (p TurnProvider) unsupported(capability string) error {
	return &delegate.ErrCapabilityUnsupported{Backend: "acp", Capability: capability,
		Remedy: fmt.Sprintf("use a qualified one-turn launcher for %s %s or use a direct claw provider", p.Agent.Name, p.Agent.Version)}
}

const turnInstruction = `You are the decision maker for an Iterion workflow. The input JSON contains the conversation, tools and optional tool_choice. Consider the last user message and prior tool results. Return exactly one JSON object. For a final answer return {"text":"your answer"}. To request tools return {"calls":[{"name":"exact advertised name","arguments":{}}]}. Use only the listed tools. Honour tool_choice: any requires a call, tool requires that exact name. Never execute tools yourself. Iterion will execute permitted calls and supply the results in the next conversation.`

func (p TurnProvider) StreamResponse(ctx context.Context, req api.CreateMessageRequest) (<-chan api.StreamEvent, error) {
	d, err := p.decide(ctx, req)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, &failedTurn{cause: err, receipt: d.receipt}
	}
	if d.invalidFormat && forcedFormatting(req) {
		return nil, &failedTurn{cause: &formattingRefusal{}, receipt: d.receipt}
	}
	if d.failure != "" {
		return d.receipt.failure(d.failure), nil
	}
	return d.receipt.events(d.blocks), nil
}

// Share the entire admission path with the relay. Only a qualified decision
// retains its answer. A rejected one can still carry a billable receipt.
type turnDecision struct {
	invalidFormat   bool
	receipt         Receipt
	answer, failure string
	blocks          []decisionBlock
}

func (p TurnProvider) decide(ctx context.Context, req api.CreateMessageRequest) (*turnDecision, error) {
	delegate.BeginModelSetup(ctx)
	if p.Model == "" || req.Model != p.Model || p.Agent.Name == "" || p.Agent.Version == "" || p.Open == nil {
		return nil, p.unsupported("pinned model and adapter")
	}
	if req.Temperature != nil || req.TopP != nil || req.FrequencyPenalty != nil || req.PresencePenalty != nil || len(req.Stop) != 0 || req.ResponseFormat != nil {
		return nil, p.unsupported("native sampling options or response format")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	messages, images, err := p.attachImages(req.Messages)
	if err != nil {
		return nil, err
	}
	input, err := json.Marshal(struct {
		Messages []api.Message   `json:"messages"`
		Tools    []api.Tool      `json:"tools"`
		Choice   *api.ToolChoice `json:"tool_choice,omitempty"`
	}{messages, req.Tools, req.ToolChoice})
	if err != nil {
		return nil, ErrProtocol
	}
	system := req.System
	if len(req.SystemBlocks) > 0 {
		parts := make([]string, 0, len(req.SystemBlocks))
		for _, block := range req.SystemBlocks {
			if block.Type != "text" {
				return nil, p.unsupported("non-text system block")
			}
			parts = append(parts, block.Text)
		}
		system = strings.Join(parts, "\n")
	}
	instruction := turnInstruction
	if len(images) != 0 {
		instruction += " Each image_reference in the conversation identifies an attached image by its 1-based id in attachment order."
	}
	mode := p.SystemPromptMode
	if mode == "" {
		mode = "append"
	}
	instructions, _ := json.Marshal(map[string]any{"mode": mode, "content": []map[string]string{{"type": "text", "text": system + "\n\n" + instruction}}})
	launch, err := p.Open(ctx, Limits{Model: req.Model, MaxTokens: req.MaxTokens, ReasoningEffort: req.ReasoningEffort, Thinking: req.Thinking, Images: len(images)})
	if launch.Release != nil {
		defer launch.Release()
	}
	if err != nil {
		if launch.Stream != nil {
			_ = launch.Stream.Close()
		}
		return nil, err
	}
	if launch.Stream == nil {
		return nil, p.unsupported("isolated stream")
	}
	if launch.Report == nil {
		_ = launch.Stream.Close()
		return nil, p.unsupported("authoritative per-call accounting")
	}
	turn, settle := context.WithCancel(ctx)
	defer settle()
	if launch.gateway != nil {
		launch.gateway.settleWith(settle)
	}
	result, snap, runErr := p.run(turn, launch, instructions, string(input), images)
	if launch.gateway != nil && launch.gateway.disarm() && runErr != nil {
		runErr = errors.Join(errtrack.ErrAmbiguousEffect, runErr)
	}
	acted := errors.Is(runErr, errAgentActed) || len(snap.Tools) != 0
	// The CLI's reaction to the refused request is a consequence: the
	// refusal, made before any vendor call, is the turn's outcome.
	if launch.gateway != nil && launch.gateway.unprocessedImage() {
		refusal := p.unsupported("image the CLI could not process, forwarded as a note")
		if acted {
			return nil, refusal
		}
		return nil, withoutEffect(ctx, refusal)
	}
	// A vendor's error status decides the turn: nothing was generated, so the
	// agent had no answer to act on. An agent that acted all the same leaves
	// the outcome undecided.
	if launch.gateway != nil && !acted {
		if refusal := launch.gateway.refusedByVendor(); refusal != nil {
			return nil, withoutEffect(ctx, refusal)
		}
	}
	if runErr != nil && !errtrack.IsAmbiguousEffect(runErr) {
		if errors.Is(runErr, ErrUnsupported) {
			return nil, errors.Join(p.unsupported("negotiated session capabilities"), runErr)
		}
		return nil, runErr
	}
	// A refused guest can leave the ACP session indeterminate even
	// when the closed gateway proves there was no upstream attempt.
	if launch.gateway != nil && launch.gateway.notDispatched() {
		return nil, &failedTurn{cause: errors.Join(runErr, errtrack.ErrAmbiguousEffect, ErrProtocol), receipt: Receipt{Model: p.Model}}
	}
	receipt, err := launch.Report()
	refused := launch.gateway != nil && errors.Is(err, ErrProtocol)
	if (err != nil && !refused) || receipt.Model != req.Model || !receipt.valid() {
		return nil, errors.Join(runErr, errtrack.ErrAmbiguousEffect, errors.New("acp: missing or inconsistent provider receipt"))
	}
	delegate.ReportModelReceipt(ctx, receipt.bill())
	if refused {
		return nil, &failedTurn{cause: errors.Join(errtrack.ErrAmbiguousEffect, runErr, ErrProtocol), receipt: receipt}
	}
	if runErr != nil {
		return nil, &failedTurn{cause: runErr, receipt: receipt}
	}
	if launch.gateway != nil && !launch.gateway.confirms(result.Text) {
		return nil, &failedTurn{cause: errors.Join(errtrack.ErrAmbiguousEffect, ErrProtocol), receipt: receipt}
	}
	// The host must enforce the cap before inference. An upstream breach
	// remains billable, but its decision must never release a tool.
	if req.MaxTokens > 0 && receipt.Output > req.MaxTokens {
		return nil, &failedTurn{cause: p.unsupported("provider output above the requested token limit"), receipt: receipt}
	}
	// Claude ACP 0.115.0 reports thinking inside outputTokens without
	// the optional breakdown. A reported breakdown must always agree.
	claude := ClaudeProvider(nil)
	bundled := launch.gateway != nil && p.Model == claude.Model && p.Agent == claude.Agent
	if !receipt.supportsText() || result.StopReason != "end_turn" || len(snap.Tools) != 0 || !receipt.matches(ctx, snap.StateReport["usage"], bundled) {
		return &turnDecision{receipt: receipt, failure: "acp: unqualified terminal state, native tool or usage"}, nil
	}
	blocks, err := turnBlocks(ctx, req, result.Text)
	if err != nil {
		return &turnDecision{receipt: receipt, failure: "acp: invalid decision", invalidFormat: true}, nil
	}
	return &turnDecision{receipt: receipt, answer: result.Text, blocks: blocks}, nil
}

// withoutEffect is the outcome of a turn that generated nothing, once the effect
// reserved for it is given back.
func withoutEffect(ctx context.Context, outcome error) error {
	if err := delegate.ReleaseModelEffect(ctx); err != nil {
		return errors.Join(errtrack.ErrAmbiguousEffect, err, outcome)
	}
	return outcome
}

// errAgentActed marks the failure of a turn whose agent asked for a permission,
// a file or a terminal, or reported a tool of its own.
var errAgentActed = errors.New("acp: the agent acted by itself")

func (p TurnProvider) run(ctx context.Context, launch TurnLaunch, system json.RawMessage, input string, images []promptImage) (_ Candidate, _ Snapshot, failure error) {
	var attempted atomic.Bool
	client := NewClient(launch.Stream, ClientOptions{validateFrame: validTurnFrame, MaxFrameBytes: launch.MaxFrameBytes, Request: func(_ context.Context, method string, _ json.RawMessage) (any, *RPCError) {
		attempted.Store(true)
		if method == "session/request_permission" {
			return map[string]any{"outcome": map[string]string{"outcome": "cancelled"}}, nil
		}
		return nil, &RPCError{Code: -32601, Message: "Method not found"}
	}})
	defer client.Close()
	if launch.gateway != nil {
		defer launch.gateway.disarm()
	}
	info, err := client.Initialize(ctx)
	if err != nil {
		return Candidate{}, Snapshot{}, err
	}
	if info.Info != p.Agent {
		return Candidate{}, Snapshot{}, p.unsupported("adapter identity")
	}
	if len(images) != 0 && !info.supportsImages() {
		return Candidate{}, Snapshot{}, p.unsupported("session.prompt.image")
	}
	session, err := client.NewSession(ctx, SessionRequest{Cwd: launch.Cwd, Meta: launch.Meta, SystemPrompt: system})
	if err != nil {
		return Candidate{}, Snapshot{}, err
	}
	id := session.SessionID
	defer func() {
		if failure == nil {
			return
		}
		// No inference starts for a turn that failed. Then the reader applies
		// the frames it received, which say what the agent did.
		if launch.gateway != nil {
			launch.gateway.disarm()
		}
		_ = client.Close()
		if client.acted() {
			failure = errors.Join(errAgentActed, failure)
		}
	}()
	if launch.Configure != nil {
		if err := launch.Configure(ctx, client, id); err != nil {
			return Candidate{}, Snapshot{}, err
		}
	}
	if err := client.SetTitle(ctx, id, "Iterion"); err != nil {
		return Candidate{}, Snapshot{}, err
	}
	if attempted.Load() {
		return Candidate{}, Snapshot{}, p.unsupported("agent-initiated requests")
	}
	// Negotiation cannot dispatch an inference. From here the launcher can
	// disappear with a paid call or a tool in flight, before the next cursor.
	if err := delegate.ArmModelEffect(ctx); err != nil {
		return Candidate{}, Snapshot{}, err
	}
	if !delegate.AdmitModelCall(ctx) {
		return Candidate{}, Snapshot{}, withoutEffect(ctx, context.Canceled)
	}
	if launch.gateway != nil && !launch.gateway.arm() {
		return Candidate{}, Snapshot{}, p.unsupported("inference during setup")
	}
	// One insertion in a fresh session. The key is session-scoped. A lost
	// acknowledgement never causes automatic submission to a new session.
	sub, err := client.prompt(ctx, id, input, "iterion-turn", images)
	if sub == nil {
		// An RPC rejection contradicting observed activity on this fresh,
		// single-writer session is not evidence that nothing was inserted.
		snap, _ := client.Snapshot(id)
		if len(snap.Messages) != 0 || len(snap.Tools) != 0 || snap.State != "idle" {
			err = errors.Join(errtrack.ErrAmbiguousEffect, err)
		}
		return Candidate{}, Snapshot{}, err
	}
	var result Candidate
	if err == nil {
		result, err = sub.Wait(ctx)
	}
	if err == nil {
		// Freeze admission at the candidate. A first inference made during
		// close cannot justify a decision already made before that call.
		if launch.gateway != nil {
			launch.gateway.disarm()
		}
		err = client.CloseSession(ctx, id)
	}
	if err != nil {
		return Candidate{}, Snapshot{}, errors.Join(errtrack.ErrAmbiguousEffect, err)
	}
	// Wait is a candidate. Close is the final barrier: a last patch can
	// retract the answer before the agent acknowledges the close.
	client.mu.Lock()
	state := client.sessions[id]
	final, ok := state.candidate(sub)
	key := state.turnMessage(sub.messageID)
	snap := clone(state.Snapshot)
	client.mu.Unlock()
	if attempted.Load() || !ok || final.StopReason != result.StopReason || final.Text != result.Text ||
		(final.StopReason == "end_turn" && !matchesDecision(ctx, snap.Messages[key]["content"], final.Text)) {
		return Candidate{}, Snapshot{}, errors.Join(errtrack.ErrAmbiguousEffect, ErrProtocol)
	}
	return result, snap, nil
}

// A fresh decision session admits only the acknowledged user and a single
// agent message. Even its first chunk must follow the echo. Thoughts and
// session notices are independent of the answer.
func (s *sessionState) turnMessage(userID string) string {
	user := "user_message:" + userID
	if s.firstAgentContent <= max(s.firstSeen[user], s.contentSeq[user]) {
		return ""
	}
	var answer string
	for _, key := range s.MessageOrder {
		switch {
		case strings.HasPrefix(key, "user_message:") && key != user:
			return ""
		case strings.HasPrefix(key, "agent_message:"):
			if answer != "" || s.contentSeq[key] >= s.idleSeq {
				return ""
			}
			answer = key
		}
	}
	return answer
}

// textOf is a display projection. Before dispatch, require every block
// to be unambiguous text and account for every byte of the decision.
func matchesDecision(ctx context.Context, raw json.RawMessage, answer string) bool {
	value, err := delegate.ExactValueContract().DecodeValue(ctx, raw)
	blocks, ok := value.([]any)
	if err != nil || !ok || len(blocks) == 0 {
		return false
	}
	for _, item := range blocks {
		block, ok := item.(map[string]any)
		if !ok || block["type"] != "text" {
			return false
		}
		for key := range block {
			switch key {
			case "type", "text", "_meta", "annotations":
			default:
				return false
			}
		}
		text, ok := block["text"].(string)
		if !ok {
			return false
		}
		answer, ok = strings.CutPrefix(answer, text)
		if !ok {
			return false
		}
	}
	return answer == ""
}

// Qualify raw frames before encoding/json can merge duplicate fields or
// accept differently cased spellings of a struct tag. An invalid frame must
// never reach the reducer or resolve a pending call, even for one instant.
func validTurnFrame(ctx context.Context, raw json.RawMessage) bool {
	frame, ok, err := delegate.ExactValueContract().DecodeObject(ctx, raw)
	if err != nil || !ok {
		return false
	}
	params, _ := frame["params"].(map[string]any)
	result, _ := frame["result"].(map[string]any)
	info, _ := result["info"].(map[string]any)
	return exactFieldNames(frame, "jsonrpc", "id", "method", "params", "result", "error") &&
		exactFieldNames(params, "sessionId", "update") &&
		exactFieldNames(result, "protocolVersion", "info", "capabilities", "sessionId", "configOptions", "title", "messageId") &&
		exactFieldNames(info, "name", "version")
}

// Preserve extension fields, but disallow aliases for typed wire fields.
func exactFieldNames(object map[string]any, names ...string) bool {
	for key := range object {
		for _, name := range names {
			if key != name && strings.EqualFold(key, name) {
				return false
			}
		}
	}
	return true
}
