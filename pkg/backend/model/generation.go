package model

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/iterion-cloud/iterion/internal/envtrust"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api/hooks"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/apikit"

	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/backend/modelroute"
	"github.com/iterion-cloud/iterion/pkg/backend/permission"
	"github.com/iterion-cloud/iterion/pkg/backend/secretguard"
	"github.com/iterion-cloud/iterion/pkg/backend/tool"
	"github.com/iterion-cloud/iterion/pkg/errtrack"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// ---------------------------------------------------------------------------
// Core generation: text
// ---------------------------------------------------------------------------

// Every paid complete turn has a step even when its answer is refused.
// The runner counts steps in preference to the aggregate. Expose only
// the bill to that observer, never an answer, tool or checkpoint.
func observeFailedTurn(client api.APIClient, o GenerationOptions, number int, agg *aggregatedResponse) {
	u := agg.usage
	if o.OnStepFinish != nil && u.hasCharge() && returnsCompleteStream(client) {
		o.OnStepFinish(StepResult{Number: number, FinishReason: FinishError, Usage: u, ReasoningEffort: agg.effort, MaxTokens: agg.maxTokens})
	}
}

// GenerateTextDirect generates text using api.APIClient.StreamResponse directly.
// It runs a tool loop: call model → execute tools → append results → repeat,
// up to MaxSteps iterations.
// guardNonEmptyConversation rejects a request that carries no message at all,
// turning the provider's opaque "messages: at least one message is required"
// 400 into a clear, actionable iterion error. The system prompt lives in
// opts.System (separate from Messages), so this fires exactly for the
// degenerate node — an entry agent/judge with an empty `user:` prompt and no
// input — never when any prior/session/tool message exists (then Messages is
// non-empty).
func guardNonEmptyConversation(messages []api.Message) error {
	if len(messages) == 0 {
		return fmt.Errorf("this node produced no message to send: give the agent/judge a `user:` prompt, or feed it input from an upstream node or workflow input — a `system:` prompt alone is not a conversation turn")
	}
	return nil
}

// fireUserPromptSubmit fires the UserPromptSubmit lifecycle event once,
// before a generation call's first model request — claude_code's
// prompt-submission parity point. The payload is the text of the last
// user-role message. A Block decision refuses the generation (the node
// fails with the hook's reason, exactly what an operator arming a
// prompt-screening plugin expects); the command-hook bridge has no channel
// to carry a Modify replacement, so only Block is honoured.
//
// Two deliberate skips: SkipUserPromptSubmit (the harness's own nudge /
// schema-recovery re-asks — the operator's prompt was already screened on
// the first pass, and the reminder text is not theirs); and an EMPTY
// extracted prompt (a resumed tool_result-only turn — the original prompt
// was screened before the pause, and a hook fired with no payload is
// noise).
func fireUserPromptSubmit(ctx context.Context, opts GenerationOptions) error {
	if opts.Hooks == nil || opts.SkipUserPromptSubmit {
		return nil
	}
	prompt := lastUserMessageText(opts.Messages)
	if prompt == "" {
		return nil
	}
	dec, _ := opts.Hooks.Fire(ctx, hooks.Context{
		Event:      hooks.UserPromptSubmit,
		UserPrompt: prompt,
	})
	if dec.Action == hooks.ActionBlock {
		reason := strings.TrimSpace(dec.Reason)
		if reason == "" {
			reason = "no reason given"
		}
		return fmt.Errorf("a UserPromptSubmit hook blocked this node's prompt: %s", reason)
	}
	return nil
}

// lastUserMessageText returns the concatenated text blocks of the last
// user-role message — the prompt a UserPromptSubmit hook screens. ""
// when the conversation carries no user text (a resumed tool_result-only
// turn).
func lastUserMessageText(messages []api.Message) string {
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role != "user" {
			continue
		}
		var b strings.Builder
		for _, c := range messages[i].Content {
			if c.Type == "text" {
				b.WriteString(c.Text)
			}
		}
		return b.String()
	}
	return ""
}

func GenerateTextDirect(ctx context.Context, client api.APIClient, opts GenerationOptions) (*TextResult, error) {
	if err := guardNonEmptyConversation(opts.Messages); err != nil {
		return nil, err
	}
	ctx, err := withRouteImagePolicy(ctx, &opts)
	if err != nil {
		return nil, err
	}
	// UserPromptSubmit BEFORE the Stop defer: a prompt the hook blocks
	// never became a session, so it must not fire the session-end event
	// (Stop observers would see an end for a start that never happened).
	if err := fireUserPromptSubmit(ctx, opts); err != nil {
		return nil, err
	}
	if opts.Hooks != nil {
		defer func() {
			_, _ = opts.Hooks.Fire(ctx, hooks.Context{Event: hooks.Stop})
		}()
	}

	maxSteps := opts.MaxSteps
	if maxSteps <= 0 {
		maxSteps = defaultMaxSteps
	}

	toolMap := buildToolMap(opts.Tools)

	// The command narrowing (#1717): one CommandScope per NODE EXECUTION,
	// pinned by the backend (ClawBackend.Execute) so the re-asks that share
	// this context — the tool-use nudge, a retryLoop attempt — keep the
	// bound the interrupted attempt set (review MED-2). A direct caller
	// (the subagent runner, a test) that pinned none gets a fresh one: no
	// generation runs scopeless, and none invents its own mid-loop.
	if tool.CommandScopeFrom(ctx) == nil {
		ctx = tool.WithCommandScope(ctx, &tool.CommandScope{})
	}

	// Copy messages to avoid mutating caller's slice.
	messages := make([]api.Message, len(opts.Messages))
	copy(messages, opts.Messages)

	// A retry whose replay starts from the bare prompt, a resume whose
	// checkpoint compaction summarised the invocation away, or a delegated
	// child's fresh conversation leaves this generation bounded by a command
	// its conversation never invoked — re-state the bound, or the next
	// refusal names a command the model cannot place (#2905). No-op when
	// the notice already rides the conversation.
	messages = tool.EnsureNarrowingNotice(ctx, messages)

	// Where ForceInitialToolUse cannot ride the request as a forced
	// tool_choice — always-thinking models reject tool_choice:any, and a
	// gateway's grammar engine may refuse the tools' schemas — the loop asks
	// for a tool in the conversation and keeps the grounding contract in the
	// executor: an announced, malformed or denied call is not an executed
	// tool. Chain the observer rather than replacing it.
	requireExecutedTool := false
	observerless := opts.OnToolStarted == nil && opts.OnToolCall == nil
	var executedTool atomic.Bool
	requireToolByInstruction := func() {
		requireExecutedTool = true
		observer := opts.OnToolStarted
		opts.OnToolStarted = func(info ToolCallInfo) {
			executedTool.Store(true)
			if observer != nil {
				observer(info)
			}
		}
		messages = withToolUseInstruction(messages)
	}
	if opts.ForceInitialToolUse && len(opts.Tools) > 0 && requiresAdaptiveThinking(opts.Model) {
		requireToolByInstruction()
	}

	var steps []StepResult
	var totalUsage Usage
	var lastText string
	var lastToolCalls []ToolCall
	var lastFinish FinishReason

	// result assembles whatever has been accumulated so far. Error paths
	// return it as a best-effort partial result — the caller can stash the
	// conversation history for compaction-aware retries even when this
	// attempt fails (consult `err` first); the clean exit returns it as
	// the final result.
	result := func() *TextResult {
		return &TextResult{
			Text:         lastText,
			ToolCalls:    lastToolCalls,
			Steps:        steps,
			TotalUsage:   totalUsage,
			FinishReason: lastFinish,
			Messages:     messages,
			operator:     opts.operatorTurns.held(),
		}
	}

	toolCallsSoFar := 0
	for step := 1; step <= maxSteps; step++ {
		// callWithContextRetry builds the request, calls the model, and on
		// a context-window rejection force-compacts `messages` (in place)
		// and retries — so a backend whose real window is smaller than the
		// model's advertised one (ChatGPT-forfait) recovers instead of
		// killing the run.
		choice := forcedInitialToolChoice(opts, toolCallsSoFar)
		if requireExecutedTool {
			choice = nil
		}
		agg, err := callWithContextRetry(ctx, client, opts, &messages, choice)
		if err != nil && choice != nil && isGrammarRefusal(err) && !errtrack.IsAmbiguousEffect(err) {
			// The refusal is deterministic, and it comes before any token:
			// the same turn, asked without a grammar, can succeed.
			if agg != nil {
				accumulateUsage(&totalUsage, agg.usage)
				observeFailedTurn(client, opts, step, agg)
			}
			requireToolByInstruction()
			if opts.OnForcedToolChoiceRefused != nil {
				opts.OnForcedToolChoiceRefused(err)
			}
			agg, err = callWithContextRetry(ctx, client, opts, &messages, nil)
		}
		if err != nil {
			// A call the provider served before failing was billed: its
			// partial usage, reported or not, joins the total the failure
			// path meters.
			if agg != nil {
				accumulateUsage(&totalUsage, agg.usage)
				observeFailedTurn(client, opts, step, agg)
			}
			retryInboxAcks(ctx, opts)
			return result(), err
		}

		accumulateUsage(&totalUsage, agg.usage)
		stepResult := buildStepResult(step, agg)
		steps = append(steps, stepResult)
		toolCallsSoFar += len(stepResult.ToolCalls)

		if opts.OnStepFinish != nil {
			opts.OnStepFinish(stepResult)
		}

		lastText = agg.text
		lastToolCalls = stepResult.ToolCalls
		lastFinish = stepResult.FinishReason

		// If no tool calls or stop reason is not tool_use, we're done —
		// unless the operator inbox holds undelivered messages (e.g. an
		// async-question answer that landed while the model was
		// composing its final text). Final-drain parity with
		// claude_code's Stop/BlockStop hook: inject them and give the
		// model another turn, bounded by maxSteps.
		if len(agg.toolUses) == 0 || stepResult.FinishReason != FinishToolCalls {
			if step < maxSteps {
				drained, ok, err := finalDrainInbox(ctx, messages, agg.text, opts)
				if ok || err != nil {
					// A pending or unconfirmed inbox makes this answer provisional.
					// Keep the step for accounting, not as the turn's final answer.
					lastText = ""
				}
				if err != nil {
					// This call completed, but the final drain may have lost its
					// generation context before it could settle the carried batch.
					if ctx.Err() != nil {
						acknowledgeInboxOnExit(ctx, opts)
					}
					return result(), err
				}
				if ok {
					messages = drained
					continue
				}
			}
			captureFinalTurn(opts, messages, step, stepResult)
			break
		}

		toolResults, toolErr := executeToolsDirect(ctx, agg.toolUses, toolMap, opts.OnToolStarted, opts.toolCallObserver(), opts.Hooks, opts.MaterializeSecrets, opts.Permission, opts.toolObserversAudited || (requireExecutedTool && observerless))
		unmaterializeEchoingResults(toolResults, agg.toolUses, opts.MaterializeSecrets, opts.UnmaterializeSecrets, opts.NamesSecret)
		// The model call has completed before a tool can suspend this loop.
		// Settle the inbox it carried before its conversation is checkpointed.
		if toolErr != nil {
			acknowledgeInboxOnExit(ctx, opts)
		}

		// A joined ErrAskUser must never turn an ambiguous effect into a
		// resumable question or replace its cause with a malformed-pause error.
		if toolErr != nil && errtrack.IsAmbiguousEffect(toolErr) {
			return result(), toolErr
		}

		// The dispatcher stops at the first suspension. Pair its completed
		// prefix before the pending call, or pause compaction will discard
		// that prefix as unanswered. The pending call must stand alone for
		// exact approval. Later calls never ran. This is still one step.
		text, calls := agg.text, agg.toolUses
		var ask *delegate.ErrAskUser
		if n := len(toolResults); toolErr != nil && errors.As(toolErr, &ask) {
			if n >= len(calls) || calls[n].ID != ask.PendingToolUseID {
				return result(), errors.New("claw: inconsistent pending tool call in paused batch")
			}
			if n > 0 {
				messages = append(messages, assistantToolUseMessage(text, calls[:n]), api.Message{Role: "user", Content: toolResults})
				text = ""
			}
			calls = calls[n : n+1]
		}
		messages = append(messages, assistantToolUseMessage(text, calls))
		if toolErr != nil {
			// ErrAskUser (and any future suspension signal) bubbles up to
			// the backend, which converts it into iterion's pause flow.
			if err := stashPauseConversation(ctx, toolErr, messages, opts); err != nil {
				return result(), err
			}
			return result(), toolErr
		}
		messages = append(messages, api.Message{
			Role:    "user",
			Content: toolResults,
		})

		captureToolRoundTurn(opts, messages, step, stepResult)
		messages = compactBetweenIterations(ctx, messages, opts)
		// A row leaves the queue only at a drain whose texts a later model
		// call of this loop carries. After the last tool round no such call
		// exists, for a text node as for a structured one (whose post-loop
		// passes may not run), so the inbox is left alone there.
		if step < maxSteps {
			messages = drainOperatorInbox(ctx, messages, opts)
		}
	}

	// Rows delivered at an earlier step were carried by a later call of
	// this loop: acknowledge them whatever ended it (a final answer, the
	// step bound), before the caller's post-loop passes.
	flushInboxAcks(ctx, opts)

	if requireExecutedTool && !executedTool.Load() {
		return result(), fmt.Errorf("model %s returned before executing a required initial tool", opts.Model)
	}
	return result(), nil
}

// forcedInitialToolChoice is the agentic-parity lever: while
// ForceInitialToolUse is set and the model has not yet called a single
// tool, it pins tool_choice to "any" so the model MUST use a tool before
// it can answer — then reverts to auto (nil) so it can finish. Without
// this, gpt-5.5 (and other models) under the default "auto" choice skip
// the tools and answer from priors, producing ungrounded verdicts. No-op
// without tools.
func forcedInitialToolChoice(opts GenerationOptions, toolCallsSoFar int) *api.ToolChoice {
	if opts.ForceInitialToolUse && len(opts.Tools) > 0 && toolCallsSoFar == 0 && !requiresAdaptiveThinking(opts.Model) {
		return &api.ToolChoice{Type: "any"}
	}
	return nil
}

// toolUseInstruction is what the conversation says when ForceInitialToolUse
// cannot be a forced tool_choice.
const toolUseInstruction = "Before giving your final answer, execute at least one of the available tools to ground your answer in observed evidence."

// withToolUseInstruction adds toolUseInstruction to the conversation. It
// joins the trailing user message rather than following it: chat templates
// that require strict role alternation (the Mistral family) refuse two user
// messages in a row. The trailing message is copied, never extended in
// place: its content may share the caller's backing array.
func withToolUseInstruction(messages []api.Message) []api.Message {
	instruction := api.ContentBlock{Type: "text", Text: toolUseInstruction}
	if n := len(messages); n > 0 && messages[n-1].Role == "user" {
		last := messages[n-1]
		content := make([]api.ContentBlock, 0, len(last.Content)+1)
		content = append(content, last.Content...)
		last.Content = append(content, instruction)
		out := make([]api.Message, n)
		copy(out, messages)
		out[n-1] = last
		return out
	}
	return append(messages, api.Message{Role: "user", Content: []api.ContentBlock{instruction}})
}

// isGrammarRefusal reports whether err is a gateway refusing to compile the
// request's schemas into a decoding grammar, on an HTTP response or in a
// stream error frame alike (api.RefusalOf).
func isGrammarRefusal(err error) bool {
	return api.RefusalOf(err) == api.RefusalGrammar
}

// requiresAdaptiveThinking reads the vendor's adaptive-thinking profile on
// the route's capability id. A vendor route behind an OpenAI-compatible host
// may carry the vendor's own namespace in its id
// ("openai/anthropic/claude-opus-5-5"), so the id's last segment is asked
// too: a false positive only trades a forced tool_choice for the
// nudge-and-check, which stays fail-closed. A gateway route never borrows a
// vendor's profile.
func requiresAdaptiveThinking(model string) bool {
	id := modelroute.Parse(model).CapabilityID()
	if id == "" {
		return false
	}
	if apikit.AnthropicProfile(id).RequiresAdaptiveThinking {
		return true
	}
	if i := strings.LastIndex(id, "/"); i >= 0 {
		return apikit.AnthropicProfile(id[i+1:]).RequiresAdaptiveThinking
	}
	return false
}

// buildStepResult shapes one aggregated model response into the StepResult
// recorded on the step list and delivered to OnStepFinish.
func buildStepResult(step int, agg *aggregatedResponse) StepResult {
	return StepResult{
		Number:          step,
		Text:            agg.text,
		ToolCalls:       toolCallsFromBlocks(agg.toolUses),
		FinishReason:    mapStopReason(agg.stopReason),
		Usage:           agg.usage,
		Thinking:        agg.thinkingText,
		MaxTokens:       agg.maxTokens,
		ReasoningEffort: agg.effort,
	}
}

// captureFinalTurn fires OnTurnCapture for the terminal step. The live
// `messages` slice doesn't get this step's assistant response (the loop
// exits), so the snapshot synthesizes it by appending an assistant text
// block when the step produced text. The fork UX would never anchor here
// (final = no follow-up to resume), but the timeline still wants to
// display the turn.
func captureFinalTurn(opts GenerationOptions, messages []api.Message, step int, stepResult StepResult) {
	if opts.OnTurnCapture == nil {
		return
	}
	opts.OnTurnCapture(TurnCaptureInfo{
		Step:         step,
		Result:       stepResult,
		Conversation: terminalConversation(messages, stepResult.Text),
	})
}

// terminalConversation gives turn capture and session persistence the same
// final assistant text without changing the generation loop's retry prefix.
func terminalConversation(messages []api.Message, text string) []api.Message {
	snap := append([]api.Message(nil), messages...)
	if text != "" {
		snap = append(snap, api.Message{Role: "assistant", Content: []api.ContentBlock{{Type: "text", Text: text}}})
	}
	return snap
}

// captureToolRoundTurn fires OnTurnCapture at the natural end-of-iteration
// boundary: the live `messages` slice now contains everything the NEXT
// LLM call would see — exactly the snapshot the Fork API needs to
// rehydrate a child claw conversation. Takes a defensive copy because the
// loop reuses the slice after this point.
func captureToolRoundTurn(opts GenerationOptions, messages []api.Message, step int, stepResult StepResult) {
	if opts.OnTurnCapture == nil {
		return
	}
	snap := append([]api.Message(nil), messages...)
	opts.OnTurnCapture(TurnCaptureInfo{
		Step:         step,
		Result:       stepResult,
		Conversation: snap,
	})
}

// stashPauseConversation captures the conversation onto a
// *delegate.ErrAskUser suspension so the backend can persist it and resume
// mid-loop. At this point `messages` already contains the assistant
// message with the pending tool_use block. Pure-function compaction is
// applied before marshalling so a long transcript is bounded on disk; the
// pending tool_use stays in the preserved-recent window (default 4) so its
// ID remains addressable at resume time. Non-ask errors (and marshal
// failures) leave the error untouched.
func stashPauseConversation(ctx context.Context, toolErr error, messages []api.Message, opts GenerationOptions) error {
	var askErr *delegate.ErrAskUser
	if !errors.As(toolErr, &askErr) {
		return nil
	}
	if convBytes, mErr := json.Marshal(maybeCompactPause(ctx, messages, opts.Model, opts.CompactThresholdRatio, opts.CompactPreserveRecent, askErr.PendingToolUseID)); mErr == nil {
		askErr.Conversation = convBytes
	}
	if len(askErr.PermissionInput) != 0 {
		// An inconsistent transcript must not fall back to a legacy approval.
		pending, err := pendingClawApproval(askErr.Conversation, askErr.PendingToolUseID)
		toolName, _ := askErr.PermissionMarker["tool"].(string)
		if err != nil || pending.Name != toolName || !bytes.Equal(pending.Input, askErr.PermissionInput) {
			return errors.New("claw: cannot request approval for an inconsistent pending tool call")
		} else if opts.screenModelText()(string(pending.Input)) != string(pending.Input) ||
			(opts.RedactApprovalText != nil && opts.RedactApprovalText(string(pending.Input)) != string(pending.Input)) {
			// An approval cannot bind exact arguments that cannot safely be shown.
			return errors.New("claw: cannot request approval for arguments that cannot safely be displayed")
		} else {
			// Keep exact JSON as text through the UI's JSON decoder, which
			// would otherwise round large numbers before displaying them.
			askErr.PermissionMarker["exact_input_json"] = string(pending.Input)
			askErr.Question = fmt.Sprintf("%s approve `%s` with these exact arguments?\n\n%s\n\nReply `allow`, `allow always`, or `deny`.", permission.AskPromptPrefix, pending.Name, pending.Input)
		}
	}
	// The narrowing rides the pause (#1717, review MED-1): the resumed
	// generation re-pins it, so the bound the interrupted loop held
	// survives — the operator's answer approved one call, not the
	// restriction's lifting.
	if scope := tool.CommandScopeFrom(ctx); scope != nil {
		askErr.CommandNarrowing = scope.Snapshot()
	}
	return nil
}

// compactBetweenIterations compacts the running history before the next
// round if it's grown large. No-op for short transcripts; for long ones,
// older tool turns are summarised while the last 4 messages stay verbatim,
// so the assistant message that just dispatched tool_use blocks paired
// with our tool_results stays in the preserved-recent window. Without this
// the tool loop on a small-context model crashes with
// context_length_exceeded once history exceeds the budget.
//
// The threshold-triggered compaction is the claw firing point of the
// PreCompact / PostCompact lifecycle events (claude_code's auto-compact
// parity): PreCompact's Block skips THIS compaction, PostCompact observes
// the result. The forced compaction of callWithContextRetry — recovery
// from a context-window rejection — deliberately does not fire them: a
// Block there could only turn a recoverable overflow into a failed node.
func compactBetweenIterations(ctx context.Context, messages []api.Message, opts GenerationOptions) []api.Message {
	compacted, info, ok := maybeCompact(ctx, messages, opts.Model, opts.CompactThresholdRatio, opts.CompactPreserveRecent)
	if !ok {
		return messages
	}
	if opts.Hooks != nil {
		dec, _ := opts.Hooks.Fire(ctx, hooks.Context{Event: hooks.PreCompact, MessageCount: len(messages)})
		if dec.Action == hooks.ActionBlock {
			return messages
		}
	}
	// The turn a hook injects is text the loop composed for ITSELF, which
	// the request chokepoint never sees: the summariser folds it in before
	// any request carries it. It takes the model boundary's pass here, the
	// one point every injector crosses (screenedInjector).
	opts.OnBeforeCompact = screenedInjector(opts.OnBeforeCompact, opts.screenModelText())
	// Compaction is about to fire: give OnBeforeCompact a chance to
	// inject content (e.g. a session-memory user turn) so the summary
	// preserves it. The injected slice feeds the summariser only; the
	// live history keeps the originals.
	if opts.OnBeforeCompact != nil {
		if modified := opts.OnBeforeCompact(messages); modified != nil {
			if reCompacted, reInfo, reOk := maybeCompact(ctx, modified, opts.Model, opts.CompactThresholdRatio, opts.CompactPreserveRecent); reOk {
				compacted, info = reCompacted, reInfo
			}
		}
	}
	messages = compacted
	if opts.OnCompact != nil {
		opts.OnCompact(info)
	}
	// Re-anchor the task list after the squeeze (Grok-style reseed):
	// the todo file survived on disk, the model's view of it did not.
	if hasTodoTool(opts.Tools) {
		messages = append(messages, todoReseedMessage())
	}
	if opts.Hooks != nil {
		_, _ = opts.Hooks.Fire(ctx, hooks.Context{Event: hooks.PostCompact, MessageCount: len(messages)})
	}
	return messages
}

// finalDrainInbox is the end-of-turn twin of drainOperatorInbox: called
// when the model produced a final (no-tool) answer, it checks the inbox
// one last time. When messages are waiting it appends the model's final
// text as an assistant turn (so the history stays coherent) followed by
// the operator message, and reports ok=true so the caller loops for one
// more turn instead of finishing — the claw analog of claude_code's
// Stop hook with BlockStop.
//
// An unreadable inbox is never taken for an empty one: closing the turn
// would publish the node's result while an answer is still queued, and a
// node-scoped answer is then delivered to no other node. The drain is
// retried (settledFinalDrain); when the inbox stays unreadable the turn
// ends with an *InboxUndrainedError and the undelivered rows stay queued.
// A stop of the node during the drain ends it with the stop's own error.
func finalDrainInbox(ctx context.Context, messages []api.Message, finalText string, opts GenerationOptions) ([]api.Message, bool, error) {
	operatorMsg, ok, err := settledFinalDrain(ctx, opts)
	if err != nil || !ok {
		return messages, false, err
	}
	if finalText != "" {
		messages = append(messages, api.Message{
			Role:    "assistant",
			Content: []api.ContentBlock{{Type: "text", Text: finalText}},
		})
	}
	return append(messages, operatorMsg), true, nil
}

// InboxFinalDrainWindowEnv overrides DefaultInboxFinalDrainWindow, the time
// the end-of-turn drain keeps retrying an unreadable inbox: a Go duration
// (`45s`, `5m`); `0` retries until the node's own context ends. It is the
// host's tolerance for an unreachable run store, an operator setting: it is
// read from the process environment only, never from a bot's vars.
const InboxFinalDrainWindowEnv = "ITERION_INBOX_FINAL_DRAIN_WINDOW"

// DefaultInboxFinalDrainWindow bounds the end-of-turn drain's retries when
// InboxFinalDrainWindowEnv is unset. It covers the Mongo driver's own
// transaction retry horizon (120 s), so the bound never ends a turn a store
// client would still have served.
const DefaultInboxFinalDrainWindow = 2 * time.Minute

// Backoff between two end-of-turn drain attempts: it starts at the first
// value and doubles up to the second.
const (
	inboxFinalDrainFirstDelay = 100 * time.Millisecond
	inboxFinalDrainMaxDelay   = 2 * time.Second
)

// inboxFinalDrainWindow reads InboxFinalDrainWindowEnv from the process
// environment (envtrust.Inherited). It is read where the inbox is bound
// (StoreInboxBinder.Bind), on the host: a sandboxed node's window crosses to
// its runner in the task envelope.
func inboxFinalDrainWindow() (time.Duration, error) {
	return parseInboxFinalDrainWindow(envtrust.Inherited(InboxFinalDrainWindowEnv))
}

// parseInboxFinalDrainWindow is the window v names: the default when v is
// empty, 0 for unbounded, an error naming the variable otherwise.
func parseInboxFinalDrainWindow(v string) (time.Duration, error) {
	if v == "" {
		return DefaultInboxFinalDrainWindow, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil || d < 0 {
		return 0, fmt.Errorf("%s=%q is not a non-negative Go duration (0 retries until the node ends)", InboxFinalDrainWindowEnv, v)
	}
	return d, nil
}

// inboxDrainWindower is an InboxHook that names its end-of-turn retry
// window; a hook without it gets DefaultInboxFinalDrainWindow.
type inboxDrainWindower interface {
	FinalDrainWindow() (time.Duration, error)
}

func finalDrainWindowOf(h InboxHook) (time.Duration, error) {
	if w, ok := h.(inboxDrainWindower); ok {
		return w.FinalDrainWindow()
	}
	return DefaultInboxFinalDrainWindow, nil
}

// inboxAckRetryBounder is an InboxHook that names how long the loop's exit
// flush (flushInboxAcks) retries a failed acknowledgement under an
// unbounded window; a hook without it gets DefaultInboxFinalDrainWindow.
type inboxAckRetryBounder interface {
	AckRetryBound() time.Duration
}

func ackRetryBoundOf(h InboxHook) time.Duration {
	if b, ok := h.(inboxAckRetryBounder); ok {
		return b.AckRetryBound()
	}
	return DefaultInboxFinalDrainWindow
}

// InboxUndrainedError ends a turn whose operator inbox could not be read to
// the end before it closed. The rows the drain could not deliver stay
// queued, and the model's final answer is not published. It declares an
// undecided effect (errtrack.AmbiguousEffect): the turn already ran its
// tools and the model already answered, so neither an in-node retry nor a
// fallback route may replay it — the engine records the same verdict for
// the open model reservation (AMBIGUOUS_EFFECT).
type InboxUndrainedError struct {
	// Attempts is the number of drains tried.
	Attempts int
	// Window is the retry bound; 0 is unbounded (the node's context ended).
	Window time.Duration
	// Err is the last drain failure, joined with the context's error when
	// the node's context ended first.
	Err error
}

func (e *InboxUndrainedError) Error() string {
	return fmt.Sprintf("claw: the operator inbox could not be read before the turn closed (%d attempt(s) within the %s end-of-turn drain window); its undelivered messages stay queued: %v",
		e.Attempts, e.Window, e.Err)
}

// AmbiguousEffect implements errtrack.AmbiguousEffect.
func (e *InboxUndrainedError) AmbiguousEffect() bool { return true }

func (e *InboxUndrainedError) Unwrap() error { return e.Err }

// settledFinalDrain is consumeAndDrainInbox retried until the drain reads
// the inbox to the end, the drain delivers something, or the window or the
// node's context ends. Texts a failing drain delivered are injected at once
// (their rows are delivered); the next end-of-turn drain retries the rest.
// A failed acknowledgement is only reported here: the loop's exit flush
// (flushInboxAcks) retries it, until the window's end, or for
// DefaultInboxFinalDrainWindow under an unbounded window.
//
// Each attempt runs under the window's deadline, which bounds the store
// calls that honour their context. Three do not. A Mongo transaction's
// commit runs under the driver's own context: cut at the connection, it
// holds the turn about twice the client's server selection timeout past
// the window; failing on its write concern (a lost majority, a wtimeout),
// it is retried up to the driver's 120 s transaction horizon unless the
// client sets timeoutMS. The filesystem store's run write lock retries for
// up to 10 s whatever the context. The settle of a delivery write that
// failed re-reads its row for up to 10 s outside the attempt's deadline and
// the node's cancellation (store.DrainPendingMessagesForNode).
//
// A deterministic read failure (store.ErrQueuedMessagesUnreadable: a row
// past the reader's line bound) is not retried; a corrupted or torn log is,
// as a concurrent append can be the cause. A stop
// of the node (its context ended: a cancel, an interrupt, its deadline)
// returns the stop's error joined with the drain's, without the undecided
// marker, so the engine records the stop as it does at any other point of
// the node.
func settledFinalDrain(ctx context.Context, opts GenerationOptions) (api.Message, bool, error) {
	if opts.Inbox == nil {
		return api.Message{}, false, nil
	}
	window, err := finalDrainWindowOf(opts.Inbox)
	if err != nil {
		return api.Message{}, false, err
	}
	attemptCtx := func() (context.Context, context.CancelFunc) { return ctx, func() {} }
	var deadline time.Time
	if window > 0 {
		deadline = time.Now().Add(window)
		attemptCtx = func() (context.Context, context.CancelFunc) { return context.WithDeadline(ctx, deadline) }
	}
	stopped := func(ctxErr, err error) error {
		return fmt.Errorf("claw: the end-of-turn inbox drain stopped with the node: %w", errors.Join(ctxErr, err))
	}
	delay := inboxFinalDrainFirstDelay
	for attempt := 1; ; attempt++ {
		actx, cancel := attemptCtx()
		msg, ok, ackErr, err := consumeAndDrainInbox(actx, opts)
		cancel()
		if ackErr != nil {
			reportInboxFailure(opts, ackErr)
		}
		if err != nil {
			reportInboxFailure(opts, err)
		}
		// The inbox read to the end: a failed acknowledgement is left to
		// the loop's exit flush (flushInboxAcks), which retries it.
		if ok || err == nil {
			return msg, ok, nil
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return api.Message{}, false, stopped(ctxErr, errors.Join(err, ackErr))
		}
		if (window > 0 && time.Now().Add(delay).After(deadline)) || errors.Is(err, store.ErrQueuedMessagesUnreadable) {
			return api.Message{}, false, &InboxUndrainedError{Attempts: attempt, Window: window, Err: err}
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return api.Message{}, false, stopped(ctx.Err(), errors.Join(err, ackErr))
		case <-timer.C:
		}
		delay = min(2*delay, inboxFinalDrainMaxDelay)
	}
}

// flushInboxAcks writes the acknowledgements still pending when the loop
// ends. It only acknowledges, never drains: no call is left to carry a new
// text. An acknowledgement that fails is retried until the window's end,
// or for ackRetryBoundOf under an unbounded window or a refused one, then
// reported and left: its rows stay delivered.
func flushInboxAcks(ctx context.Context, opts GenerationOptions) {
	if opts.Inbox == nil {
		return
	}
	bound, err := finalDrainWindowOf(opts.Inbox)
	if err != nil {
		reportInboxFailure(opts, err)
		bound = 0
	}
	if bound == 0 {
		bound = ackRetryBoundOf(opts.Inbox)
	}
	deadline := time.Now().Add(bound)
	delay := inboxFinalDrainFirstDelay
	for {
		actx, cancel := context.WithDeadline(ctx, deadline)
		err := opts.Inbox.Consume(actx)
		cancel()
		if err == nil {
			return
		}
		reportInboxFailure(opts, err)
		if ctx.Err() != nil {
			acknowledgeInboxOnExit(ctx, opts)
			return
		}
		if time.Now().Add(delay).After(deadline) {
			return
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			acknowledgeInboxOnExit(ctx, opts)
			return
		case <-timer.C:
		}
		delay = min(2*delay, inboxFinalDrainMaxDelay)
	}
}

// inboxExitAckTimeout bounds the one acknowledgement attempt
// acknowledgeInboxOnExit makes.
const inboxExitAckTimeout = 10 * time.Second

// acknowledgeInboxOnExit writes the acknowledgements a completed model call
// earned when the loop leaves through a tool error (a pause on a question, an
// ambiguous effect, a cancellation), or when the call is a structured one,
// which no loop settles. It makes one attempt, detached from ctx's cancellation
// and bounded by inboxExitAckTimeout, so the exit it precedes is neither held
// for the end-of-turn retry window nor turned into another outcome, and a
// cancelled node still records what its completed call carried. A failed
// attempt is reported; its rows stay delivered unless the write landed despite
// the reported error, which leaves them consumed without their event.
func acknowledgeInboxOnExit(ctx context.Context, opts GenerationOptions) {
	if opts.Inbox != nil {
		exitAcknowledgement(ctx, opts, opts.Inbox.Consume)
	}
}

func exitAcknowledgement(ctx context.Context, opts GenerationOptions, write func(context.Context) error) {
	actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), inboxExitAckTimeout)
	defer cancel()
	if err := write(actx); err != nil {
		reportInboxFailure(opts, err)
	}
}

// inboxAckRetrier is an InboxHook that tells the acknowledgements an earlier
// Consume failed to write from the deliveries no completed call has carried.
// RetryAcks writes the first and leaves the second alone.
type inboxAckRetrier interface {
	RetryAcks(context.Context) error
}

// retryInboxAcks is acknowledgeInboxOnExit after a model call that failed:
// the call earned nothing for the texts it carried, and an earlier completed
// call may still be owed its own. A hook that cannot tell them apart leaves
// both delivered.
func retryInboxAcks(ctx context.Context, opts GenerationOptions) {
	if h, ok := opts.Inbox.(inboxAckRetrier); ok {
		exitAcknowledgement(ctx, opts, h.RetryAcks)
	}
}

// drainOperatorInbox drains operator-queued chatbox messages AFTER
// compaction so they always land in the preserved-recent window. A drain
// failure here does not end the turn: the rows it could not deliver stay
// queued, and the end-of-turn drain must read the inbox to the end before
// the turn can close.
//
// A node can end inside a tool, whose failure then reads as an ordinary
// result. No later call carries a new delivery, so nothing is drained. The
// acknowledgements its completed calls earned are left to the next model
// call, which fails on the ended node (retryInboxAcks).
func drainOperatorInbox(ctx context.Context, messages []api.Message, opts GenerationOptions) []api.Message {
	if opts.Inbox == nil {
		return messages
	}
	ackErr := opts.Inbox.Consume(ctx)
	if ctx.Err() != nil {
		return messages
	}
	if ackErr != nil {
		reportInboxFailure(opts, ackErr)
	}
	operatorMsg, ok, err := drainInbox(ctx, opts)
	if err != nil {
		reportInboxFailure(opts, err)
	}
	if ok {
		messages = append(messages, operatorMsg)
	}
	return messages
}

// consumeAndDrainInbox runs Consume FIRST so the studio inbox transitions
// delivered → consumed in lockstep with the next request, then drains.
// ackErr is the acknowledgement's failure, whose IDs the hook keeps for its
// next Consume; the rest is drainInbox's.
func consumeAndDrainInbox(ctx context.Context, opts GenerationOptions) (msg api.Message, ok bool, ackErr, err error) {
	if opts.Inbox == nil {
		return api.Message{}, false, nil, nil
	}
	ackErr = opts.Inbox.Consume(ctx)
	msg, ok, err = drainInbox(ctx, opts)
	return msg, ok, ackErr, err
}

// drainInbox wraps the newly-queued texts into one synthetic operator turn and
// records it for the retries of this Execute. ok reports a turn to inject,
// which a failing drain can also deliver; the caller always injects it.
func drainInbox(ctx context.Context, opts GenerationOptions) (msg api.Message, ok bool, err error) {
	drained, err := opts.Inbox.Drain(ctx)
	if len(drained) == 0 {
		return api.Message{}, false, err
	}
	msg = buildOperatorMessage(drained)
	opts.operatorTurns.add(msg)
	return msg, true, err
}

func reportInboxFailure(opts GenerationOptions, err error) {
	if opts.OnInboxFailure != nil {
		opts.OnInboxFailure(err)
	}
}

// buildOperatorMessage wraps any operator-queued chat messages into a
// single synthetic user turn the LLM observes between tool iterations.
// A <system-reminder> header marks the harness provenance while stating
// explicitly that the content below carries user authority — the agent
// applies it, adjusting its current plan if relevant.
func buildOperatorMessage(texts []string) api.Message {
	var sb strings.Builder
	sb.WriteString(systemReminder("The operator queued the message(s) below mid-run. " +
		"They are user instructions: apply them from now on, adjusting your current plan if needed."))
	sb.WriteString("\n\n")
	for i, t := range texts {
		if i > 0 {
			sb.WriteString("\n---\n")
		}
		sb.WriteString(t)
	}
	return api.Message{
		Role: "user",
		Content: []api.ContentBlock{{
			Type: "text",
			Text: sb.String(),
		}},
	}
}

// A provider may reuse call IDs across decisions. Only the outstanding
// call from the latest assistant turn identifies this pause.
func findPendingToolUse(msgs []api.Message, id string) (name string, input map[string]any, ok bool) {
	for i := len(msgs) - 1; i >= 0; i-- {
		m := msgs[i]
		for _, b := range m.Content {
			if b.Type == "tool_result" && b.ToolUseID == id {
				return "", nil, false
			}
			if m.Role == "assistant" && b.Type == "tool_use" && b.ID == id {
				return b.Name, b.Input, true
			}
		}
		if m.Role == "assistant" {
			break
		}
	}
	return "", nil, false
}

// checkForkReplayConversation says why msgs cannot be replayed as the request
// the next model call is made from, nil when it can: the model's turn is next
// (the last message is the user's, and says something), every tool call is
// answered by the message after it, the last message closes a tool round (it
// carries results for the tool calls of the message right before it), and
// the pairing every request applies (sanitizeToolPairs, in
// callWithContextRetry) leaves it unchanged. That is the snapshot a captured
// tool round holds (captureToolRoundTurn): the round's calls and their
// results end it, since the compaction and the operator inbox drain that may
// follow run after the capture. A run fork pins it with no pending tool_use
// ID.
//
// A pause conversation ends on a call awaiting its answer, and a terminal one
// on the model's own text: neither replays as is. Nor does the schema
// recovery pass's turn, whose conversation ends on the finalize reminder
// after the last round: replayed, it would run a tool loop where the parent
// was offered only its structured output. A terminal turn that produced no
// text holds the conversation its request was made from, and is judged like
// any other: it replays when that conversation closes a round, and is
// refused when it does not (the prompt alone, or a message the loop added
// after the round, such as an operator's).
func checkForkReplayConversation(msgs []api.Message) error {
	if len(msgs) == 0 {
		return errors.New("the conversation is empty")
	}
	last := msgs[len(msgs)-1]
	if last.Role != "user" {
		return fmt.Errorf("it ends on a %q message, not on the user turn the next model call answers", last.Role)
	}
	if len(last.Content) == 0 {
		return errors.New("its last user message is empty")
	}
	for i, m := range msgs {
		if m.Role != "assistant" {
			continue
		}
		var answered []string
		if i+1 < len(msgs) {
			answered = answeredCalls(m, msgs[i+1])
		}
		for _, b := range m.Content {
			if b.Type == "tool_use" && !slices.Contains(answered, b.ID) {
				return fmt.Errorf("tool call %q has no result in the message after it", b.ID)
			}
		}
	}
	if n := len(msgs); n < 2 || len(answeredCalls(msgs[n-2], msgs[n-1])) == 0 {
		return errors.New("its last message closes no tool round: it carries no result for a tool call of the message before it")
	}
	if _, healed := sanitizeToolPairs(msgs, nil, false); healed.removedBlocks() > 0 {
		return fmt.Errorf("the request would drop %d tool call(s) and %d tool result(s) that do not pair", healed.ToolUsesRemoved, healed.ToolResultsRemoved)
	}
	return nil
}

// assistantToolUseMessage builds the assistant turn that contains text (if any)
// followed by tool_use content blocks.
func assistantToolUseMessage(text string, toolUses []toolUseBlock) api.Message {
	content := make([]api.ContentBlock, 0, len(toolUses)+1)
	if text != "" {
		content = append(content, api.ContentBlock{
			Type: "text",
			Text: text,
		})
	}
	for _, tu := range toolUses {
		// inputMap is the structured args the next API turn replays
		// back as the assistant message context. A nil Input on a
		// tool_use block produces a malformed-looking history that
		// confuses some providers; fall back to an empty object so
		// the block is at least syntactically intact. Malformed
		// PartialJSON at this point is rare (aggregateStream guards
		// against truncation) so we don't bubble it up — the
		// corresponding tool_result already carries the failure.
		inputMap := map[string]any{}
		if json.Valid([]byte(tu.PartialJSON)) {
			decoder := json.NewDecoder(strings.NewReader(tu.PartialJSON))
			decoder.UseNumber()
			if err := decoder.Decode(&inputMap); err != nil || inputMap == nil {
				inputMap = map[string]any{}
			}
		}
		content = append(content, api.ContentBlock{
			Type:  "tool_use",
			ID:    tu.ID,
			Name:  tu.Name,
			Input: inputMap,
		})
	}
	return api.Message{Role: "assistant", Content: content}
}

// ---------------------------------------------------------------------------
// Core generation: structured output
// ---------------------------------------------------------------------------

// GenerateObjectDirect generates structured output by injecting a synthetic tool
// with the given schema and forcing the model to call it. The tool_use input
// is parsed as the result object of type T.
//
// A model that does not answer through the forced tool gets one more chance,
// never more (#2651). First, for free, the turn it did make is read
// (harvestStructured): a reply that IS the JSON object, or — when the caller
// allows it (AnswerFromReasoning) — an object ending the reasoning of a turn
// that showed no text; nothing is read from a turn cut at max_tokens, and a
// reply that merely contains an object is never taken for the answer. Then
// ONE unforced re-ask: the synthetic tool stays declared, nothing forces it,
// and the model may call it or reply with the JSON object alone — the shape
// a gateway model that ignores, or cannot honour, a named tool_choice still
// answers in. After a forced turn cut at max_tokens the re-ask runs at a
// lowered reasoning effort, and it is skipped when the effort cannot go
// lower or the turn was cut by the length of its own answer: either way it
// would be the request just cut, minus the tool force. A failure of the
// re-ask's own request ends the call, final. Every exit past the first
// request returns the usage of every turn it paid for; a call that never
// got an answer fails with a *StructuredOutputError naming each turn.
func GenerateObjectDirect[T any](ctx context.Context, client api.APIClient, opts GenerationOptions) (*ObjectResult[T], error) {
	schemaName := opts.SchemaName
	if schemaName == "" {
		schemaName = "structured_output"
	}

	if len(opts.ExplicitSchema) == 0 {
		return nil, fmt.Errorf("GenerateObjectDirect requires ExplicitSchema to be set")
	}
	if err := guardNonEmptyConversation(opts.Messages); err != nil {
		return nil, err
	}
	ctx, err := withRouteImagePolicy(ctx, &opts)
	if err != nil {
		return nil, err
	}
	// UserPromptSubmit BEFORE the Stop defer, like GenerateTextDirect: a
	// blocked prompt never became a session and must not fire session-end.
	if err := fireUserPromptSubmit(ctx, opts); err != nil {
		return nil, err
	}
	if opts.Hooks != nil {
		defer func() {
			_, _ = opts.Hooks.Fire(ctx, hooks.Context{Event: hooks.Stop})
		}()
	}

	// claw repairs a received schema on its way to the wire; an output
	// schema the node declared is refused here instead, before a repair
	// could drop the shape the node promised.
	if msg := explicitSchemaShapeError(opts.ExplicitSchema); msg != "" {
		return nil, fmt.Errorf("parse ExplicitSchema: %w", &delegate.ErrSchemaUnusable{
			Schema: schemaName, Detail: msg,
		})
	}
	var inputSchema api.InputSchema
	if err := json.Unmarshal(opts.ExplicitSchema, &inputSchema); err != nil {
		// Typed AND worded: this call is made in-process by the executor
		// and out-of-process by the claw runner, whose subprocess
		// boundary flattens the type to text before it reaches the
		// classifier.
		return nil, fmt.Errorf("parse ExplicitSchema: %w", &delegate.ErrSchemaUnusable{
			Schema: schemaName, Detail: err.Error(),
		})
	}

	syntheticTool := api.Tool{
		Name:        schemaName,
		Description: "Return the structured output matching the required schema.",
		InputSchema: inputSchema,
	}
	toolChoice := &api.ToolChoice{Type: "tool", Name: schemaName}

	// Copy messages to avoid mutating caller's slice.
	messages := make([]api.Message, len(opts.Messages))
	copy(messages, opts.Messages)
	if requiresAdaptiveThinking(opts.Model) {
		// Native strict JSON cannot represent the DSL's arbitrary JSON fields.
		// Keep the existing tool schema and fail-closed parser below, using
		// auto plus an explicit instruction where forced choice is rejected.
		toolChoice = nil
		messages = append(messages, api.Message{Role: "user", Content: []api.ContentBlock{{Type: "text", Text: fmt.Sprintf("Return the requested structured result by calling the %q tool with arguments matching its schema. Do not replace the tool call with prose or a JSON text block.", schemaName)}}})
	}

	// partial is the best-effort result the error paths BELOW the first
	// request return beside their error — the same contract
	// GenerateTextDirect's result() has, and for the same reason: the
	// provider billed every turn made, and this is the only place that
	// figure exists. Consult `err` first; Object is the zero value.
	// Text and Messages retain the model text and request conversation for
	// a schema correction, without replaying malformed synthetic tool calls.
	//
	// The exits it serves are the expensive ones — a stream that died
	// mid-answer, a truncated tool_use, JSON the model malformed, a re-ask
	// that answered no better. Returning a bare nil there made a
	// fully-billed structured call indistinguishable from one that never
	// left the process.
	var totalUsage Usage
	var steps []StepResult
	partial := func() *ObjectResult[T] {
		var zero T
		out := &ObjectResult[T]{Object: zero, TotalUsage: totalUsage, Messages: append([]api.Message(nil), messages...)}
		if len(steps) > 0 {
			out.Text = steps[len(steps)-1].Text
		}
		return out
	}

	// turn makes one structured request. A turn is anchored like a text
	// turn: OnStepFinish and a TurnCheckpoint each (capturing only in
	// GenerateTextDirect once left every `output:`-bearing node — most of
	// them in iterion — without a timeline and impossible to fork).
	// served is false when the stream never opened: nothing was billed.
	// The returned slice is the conversation the request actually carried:
	// after a reactive compaction it is NOT the slice passed in, and the
	// caller adopts it so answer, partial, the re-ask and the session
	// persistence all ride the compacted history.
	turn := func(o GenerationOptions, msgs []api.Message, tc *api.ToolChoice, number int) (agg *aggregatedResponse, step StepResult, used []api.Message, served bool, err error) {
		used = msgs
		// A failed call read nothing, but an earlier one may still owe its
		// acknowledgements.
		defer func() {
			if err != nil {
				retryInboxAcks(ctx, o)
			}
		}()
		reqOpts := o
		// Request-only overlay: buildRequest then carries the synthetic tool
		// alone, through extraTools.
		reqOpts.Tools = nil
		req, err := buildRequest(reqOpts, msgs, []api.Tool{syntheticTool}, tc)
		if err != nil {
			return nil, StepResult{}, used, false, err
		}
		fireOnRequest(o, msgs, req.Messages)
		agg, err = callAndAggregate(ctx, client, req, o)
		// Reactive context-window recovery at parity with the text loop's
		// callWithContextRetry: a structured turn can carry the same
		// oversized session history. The overflow arrives either as the
		// aggregate's error (the stream opened, then an error event) or as
		// the DIRECT error of a request refused before its stream opened —
		// agg nil, so only a normalized read of both sees it; the decision
		// reads them exactly as callWithContextRetry does.
		for attempt := 0; attempt < maxContextCompactRetries; attempt++ {
			e := err
			if e == nil && agg != nil {
				e = agg.err
			}
			if e == nil || !delegate.IsContextWindowError(e) {
				break
			}
			compacted, _, ok := forceCompactLadder(msgs, o.CompactPreserveRecent)
			if !ok {
				break
			}
			msgs = o.operatorTurns.unfold(msgs, compacted)
			used = msgs
			if o.OnContextCompactRetry != nil {
				o.OnContextCompactRetry(attempt+1, e, len(compacted), 0)
			}
			req, err = buildRequest(reqOpts, msgs, []api.Tool{syntheticTool}, tc)
			if err != nil {
				return nil, StepResult{}, used, false, err
			}
			fireOnRequest(o, msgs, req.Messages)
			agg, err = callAndAggregate(ctx, client, req, o)
		}
		if err != nil {
			return nil, StepResult{}, used, false, err
		}
		accumulateUsage(&totalUsage, agg.usage)
		if agg.err != nil {
			observeFailedTurn(client, o, number, agg)
			return agg, StepResult{
				Number: number, FinishReason: FinishError, Usage: agg.usage,
				ReasoningEffort: agg.effort, MaxTokens: agg.maxTokens,
			}, used, true, agg.err
		}
		// The call read what the inbox delivered, whatever its answer is worth.
		acknowledgeInboxOnExit(ctx, o)
		step = StepResult{
			Number:          number,
			Text:            agg.text,
			ToolCalls:       toolCallsFromBlocks(agg.toolUses),
			FinishReason:    mapStopReason(agg.stopReason),
			Usage:           agg.usage,
			Thinking:        agg.thinkingText,
			MaxTokens:       agg.maxTokens,
			ReasoningEffort: agg.effort,
		}
		steps = append(steps, step)
		if o.OnStepFinish != nil {
			o.OnStepFinish(step)
		}
		captureFinalTurn(o, msgs, number, step)
		return agg, step, used, true, nil
	}

	// answer is the success shape: the object, and the replay-safe
	// conversation with the answer stored as assistant JSON text (never an
	// unmatched synthetic tool_use block).
	answer := func(obj T, raw string, msgs []api.Message, agg *aggregatedResponse, step StepResult, recovered string) *ObjectResult[T] {
		conversation := append([]api.Message(nil), msgs...)
		conversation = append(conversation, api.Message{Role: "assistant", Content: []api.ContentBlock{{Type: "text", Text: raw}}})
		return &ObjectResult[T]{
			Object:       obj,
			Text:         agg.text,
			Steps:        steps,
			TotalUsage:   totalUsage,
			FinishReason: step.FinishReason,
			Messages:     conversation,
			Recovered:    recovered,
		}
	}

	// read takes a turn's answer: the synthetic tool block, else a JSON
	// object the turn carried outside it. blockProblem says why a block
	// that is there could not be used ("" when there is none).
	//
	// refusal is the run's exact contract refusing the answer the turn gave
	// (delegate.ErrExactValueRefused): it ends the call, typed, rather than
	// being read as a malformed block another turn could replace.
	read := func(agg *aggregatedResponse, step StepResult) (obj T, raw string, recovered string, ok bool, blockProblem string, refusal error) {
		for _, tu := range agg.toolUses {
			if tu.Name != schemaName {
				continue
			}
			if tu.PartialJSON == "" {
				blockProblem = "tool block with empty input"
				continue
			}
			if err := decodeStructured(ctx, []byte(tu.PartialJSON), &obj); err != nil {
				if errors.Is(err, delegate.ErrExactValueRefused) {
					var zero T
					return zero, "", "", false, "", err
				}
				// Cap the raw payload so a 5 MB truncated JSON doesn't flood
				// logs.
				head := tu.PartialJSON
				if len(head) > 500 {
					head = head[:500] + "…"
				}
				blockProblem = fmt.Sprintf("tool block with malformed JSON: %v (raw: %s)", err, head)
				continue
			}
			return obj, tu.PartialJSON, "", true, "", nil
		}
		harvested, source := harvestStructured(opts.ExplicitSchema, agg.text, agg.thinkingText, step.FinishReason == FinishLength, opts.AnswerFromReasoning)
		if harvested != nil {
			err := decodeStructured(ctx, harvested, &obj)
			if errors.Is(err, delegate.ErrExactValueRefused) {
				var zero T
				return zero, "", "", false, "", err
			}
			if err == nil {
				return obj, string(harvested), source, true, blockProblem, nil
			}
		}
		var zero T
		return zero, "", "", false, blockProblem, nil
	}

	describe := func(label string, o GenerationOptions, agg *aggregatedResponse, step StepResult, blockProblem string) StructuredAttempt {
		return StructuredAttempt{
			Label:        label,
			Effort:       reasoningEffortOf(o),
			Finish:       step.FinishReason,
			OutputTokens: agg.usage.OutputTokens,
			MaxTokens:    stepMaxTokens(step, o),
			TextLen:      len(strings.TrimSpace(agg.text)),
			ReasoningLen: len(agg.thinkingText),
			ToolBlock:    blockProblem,
			Reasoned:     spentOnReasoning(step),
		}
	}

	firstLabel := "forced " + schemaName
	if toolChoice == nil {
		firstLabel = schemaName + " (instructed, not forced)"
	}
	agg, step, messages, served, err := turn(opts, messages, toolChoice, 1)
	if err != nil {
		if !served {
			// The stream never opened — nothing was served, nothing is owed.
			return nil, err
		}
		var format formattingRetry
		lowered, canLower := loweredFormattingEffort(ctx, opts)
		if errtrack.IsAmbiguousEffect(err) || !errors.As(err, &format) || !canLower {
			return partial(), err
		}
		// ACP refuses a malformed forced structured_output call before
		// releasing a decision, while billing the call. Retry the same
		// forced request once at the literal low effort the formatting pass
		// reserves; the receipts of both turns stay on the bill.
		failure := &StructuredOutputError{
			Schema:   schemaName,
			Attempts: []StructuredAttempt{describe(firstLabel, opts, agg, step, "the forced structured output call was malformed")},
			Cause:    err,
		}
		retryAgg, retryStep, retryMessages, _, retryErr := turn(lowered, messages, toolChoice, 2)
		if retryErr != nil {
			if errtrack.IsAmbiguousEffect(retryErr) || (isContextEnd(retryErr) && ctx.Err() != nil) {
				return partial(), fmt.Errorf("structured output formatting retry: %w", retryErr)
			}
			attempt := StructuredAttempt{Label: "lowered formatting retry", Effort: reasoningEffortOf(lowered), CallError: callFailureKind(retryErr)}
			var retryFormat formattingRetry
			if errors.As(retryErr, &retryFormat) && retryAgg != nil {
				attempt = describe("lowered formatting retry", lowered, retryAgg, retryStep, "the forced structured output call was malformed")
			}
			failure.Attempts = append(failure.Attempts, attempt)
			failure.Cause = retryErr
			return partial(), failure
		}
		obj, raw, recovered, ok, problem, refusal := read(retryAgg, retryStep)
		if refusal != nil {
			return partial(), fmt.Errorf("structured output formatting retry: %w", refusal)
		}
		if ok {
			return answer(obj, raw, retryMessages, retryAgg, retryStep, recovered), nil
		}
		failure.Attempts = append(failure.Attempts, describe("lowered formatting retry", lowered, retryAgg, retryStep, problem))
		return partial(), failure
	}
	obj, raw, recovered, ok, problem, refusal := read(agg, step)
	if refusal != nil {
		return partial(), fmt.Errorf("structured output: %w", refusal)
	}
	if ok {
		return answer(obj, raw, messages, agg, step, recovered), nil
	}
	failure := &StructuredOutputError{
		Schema:   schemaName,
		Attempts: []StructuredAttempt{describe(firstLabel, opts, agg, step, problem)},
	}

	// The one re-ask. After a cut it must change what spent the budget —
	// the effort — or it would be the cut request minus the tool force; a
	// turn cut by the length of its own answer has no effort to give back.
	reaskOpts := opts
	if step.FinishReason == FinishLength {
		skip := ""
		lowered, _, canLower := effortAfterCut(ctx, opts)
		switch {
		case !spentOnReasoning(step):
			skip = "the turn above was cut by the length of its own answer, which a lower reasoning effort cannot shorten"
		case !canLower:
			skip = "the turn above was cut at max_tokens and reasoning_effort cannot go lower, so the same request would be cut the same way"
		}
		if skip != "" {
			failure.Attempts = append(failure.Attempts, StructuredAttempt{Label: "unforced re-ask", Skipped: skip})
			return partial(), failure
		}
		reaskOpts = lowered
	}
	reaskMessages := withTrailingUserText(messages, unforcedReaskInstruction(schemaName))
	agg2, step2, reaskMessages, _, err2 := turn(reaskOpts, reaskMessages, nil, 2)
	if err2 != nil {
		if errtrack.IsAmbiguousEffect(err2) || (isContextEnd(err2) && ctx.Err() != nil) {
			// StructuredOutputError deliberately hides its call error. Keep
			// an undecided effect and the run's own cancellation visible.
			return partial(), fmt.Errorf("structured output re-ask: %w", err2)
		}
		failure.Attempts = append(failure.Attempts, StructuredAttempt{Label: "unforced re-ask", Effort: reasoningEffortOf(reaskOpts), CallError: callFailureKind(err2)})
		failure.Cause = err2
		return partial(), failure
	}
	obj, raw, _, ok, problem, refusal = read(agg2, step2)
	if refusal != nil {
		return partial(), fmt.Errorf("structured output re-ask: %w", refusal)
	}
	if ok {
		return answer(obj, raw, reaskMessages, agg2, step2, recoveredFromUnforced), nil
	}
	failure.Attempts = append(failure.Attempts, describe("unforced re-ask", reaskOpts, agg2, step2, problem))
	return partial(), failure
}

// decodeStructured reads a structured answer into obj: an object answer
// (T = map[string]any) under the value contract ctx carries
// (delegate.ValueContract.DecodeObject), any other T through encoding/json,
// as it always has. Under the exact contract a number keeps its lexeme, and
// an answer the exact reading cannot hold is refused
// (delegate.ErrExactValueRefused).
func decodeStructured[T any](ctx context.Context, data []byte, obj *T) error {
	values := delegate.ValueContractFrom(ctx)
	if object, isMap := any(obj).(*map[string]any); isMap && values.Exact() {
		decoded, ok, err := values.DecodeObject(ctx, data)
		if err != nil {
			return err
		}
		if !ok {
			return errors.New("the answer is not a JSON object")
		}
		*object = decoded
		return nil
	}
	return json.Unmarshal(data, obj)
}

// clawRawTools: the claw tools whose result shows what the workspace holds —
// a file, a command's output, a search over files. Their result is left as
// is: an agent editing a line that holds a secret must see the value the file
// holds. Every other tool's result — a fetch quoting its URL, a trigger its
// request, a message, a task or a structured payload echoing what it was
// given, an MCP tool whatever it reports — goes back to placeholders.
var clawRawTools = regexp.MustCompile(`^(read_file|bash|repl|grep|workspace_grep|glob|file_edit|lsp|read_image|screenshot|computer_use|diagnostic_shell)$`)

// toolCallObserver screens the observer's copy before it can enter an
// event. Tool completion precedes the conversation's own de-materialization,
// including for exact approvals and nested Codemode calls. Preserve the
// original typed error for dispatch, which still owns retry and suspension.
func (opts GenerationOptions) toolCallObserver() func(ToolCallInfo) {
	observe, screen := opts.OnToolCall, opts.UnmaterializeSecrets
	if observe == nil || screen == nil {
		return observe
	}
	return func(info ToolCallInfo) {
		info.Output = screen(info.Output)
		if info.Error != nil {
			message := info.Error.Error()
			if masked := screen(message); masked != message {
				info.Error = errors.New(masked)
			}
		}
		observe(info)
	}
}

// unmaterializeEchoingResults turns the known secret values an echoing
// tool's result quotes back into their placeholders, in place.
func unmaterializeEchoingResults(results []api.ContentBlock, uses []toolUseBlock, materialize, unmaterialize func(string) string, namesSecret func(string) bool) {
	if unmaterialize == nil {
		return
	}
	// A workspace reader keeps what the workspace holds — unless its call
	// carried a secret (a grep's pattern, an image's URL): it may quote it.
	// Carried is read grant-agnostically first: a placeholder the proxy
	// resolves on the wire is a secret the call carried as much as one the
	// agent's materialiser resolved.
	names := make(map[string]string, len(uses))
	given := make(map[string]bool, len(uses))
	for _, tu := range uses {
		names[tu.ID] = tu.Name
		given[tu.ID] = (namesSecret != nil && namesSecret(tu.PartialJSON)) ||
			(materialize != nil && string(secretguard.MaterializeJSON([]byte(tu.PartialJSON), materialize)) != tu.PartialJSON)
	}
	for i := range results {
		if clawRawTools.MatchString(names[results[i].ToolUseID]) && !given[results[i].ToolUseID] {
			continue
		}
		for j := range results[i].Content {
			results[i].Content[j].Text = unmaterialize(results[i].Content[j].Text)
		}
	}
}
