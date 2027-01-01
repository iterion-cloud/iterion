package acp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
	"github.com/iterion-cloud/iterion/pkg/errtrack"
)

// SystemBlocks normally has json:"-" on the provider request. Carry both
// representations so the launcher's ordinary turn logic selects the same one.
type relayRequest struct {
	api.CreateMessageRequest
	SystemBlocks []api.ContentBlock `json:"system_blocks,omitempty"`
}

type relayReply struct {
	Model   string        `json:"model"`
	Answer  string        `json:"answer,omitempty"`
	Receipt *Receipt      `json:"receipt,omitempty"`
	Failure *relayFailure `json:"failure,omitempty"`
}

// No diagnostics, provider responses or arbitrary capability names cross
// the channel on failure. Both classifications may apply to the same call.
type relayFailure struct {
	Formatting  bool `json:"formatting,omitempty"`
	Unsupported bool `json:"unsupported"`
	Ambiguous   bool `json:"ambiguous"`
	// Status is the vendor's error status of a call that may be made again,
	// after the delay it asked for.
	Status       int   `json:"status,omitempty"`
	RetryAfterMs int64 `json:"retry_after_ms,omitempty"`
	// Network marks such a call the vendor blames on its network or its load,
	// which the runner's loop retries for longer.
	Network bool `json:"network,omitempty"`
	// ContextWindow marks a conversation the vendor refused for its length: the
	// runner's loop compacts it and calls again.
	ContextWindow bool `json:"context_window,omitempty"`
}

// refusedCall is what the runner reads of a vendor's refusal, never its words.
func refusedCall(refusal *api.APIError) relayFailure {
	switch {
	case refusal.IsRetryable():
		return relayFailure{Status: refusal.StatusCode, RetryAfterMs: refusal.RetryAfter.Milliseconds(), Network: delegate.IsNetworkError(refusal)}
	case delegate.IsContextWindowError(refusal):
		return relayFailure{ContextWindow: true}
	}
	return relayFailure{}
}

func (f relayFailure) cause() error {
	if api.IsRetryableStatus(f.Status) && f.RetryAfterMs >= 0 && f == (relayFailure{Status: f.Status, RetryAfterMs: f.RetryAfterMs, Network: f.Network}) {
		message := "refused by the vendor"
		if f.Network {
			message = "network error at the vendor"
		}
		refusal := api.NewHTTPError("acp", f.Status, message, "")
		refusal.RetryAfter = time.Duration(f.RetryAfterMs) * time.Millisecond
		return refusal
	}
	if f == (relayFailure{ContextWindow: true}) {
		return api.NewHTTPError("acp", http.StatusBadRequest, "the conversation exceeds the context window", "")
	}
	if f.Formatting && !f.Unsupported && !f.Ambiguous {
		return &formattingRefusal{}
	}
	err := ErrProtocol
	if f.Unsupported {
		err = &delegate.ErrCapabilityUnsupported{Backend: "acp", Capability: "sandbox model decision",
			Remedy: "use an authorized model, adapter and inference budget"}
	}
	if f.Ambiguous {
		err = errors.Join(errtrack.ErrAmbiguousEffect, err)
	}
	return err
}

// Reject duplicate keys before decoding typed fields, preserve exact tool
// arguments, and reject aliases and ignored fields (including explicit nulls)
// that would disappear or change meaning in the typed representation.
func decodeRelay(ctx context.Context, data json.RawMessage, dst any) bool {
	if object, ok, err := delegate.ExactValueContract().DecodeObject(ctx, data); err != nil || !ok || object == nil {
		return false
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	d.UseNumber()
	if d.Decode(dst) != nil {
		return false
	}
	encoded, err := json.Marshal(dst)
	return err == nil && (bytes.Equal(data, encoded) || sameJSON(data, encoded))
}

// vendorRefusalOf is the vendor's refusal a turn ended with, nil when it ended
// otherwise or left its outcome undecided.
func vendorRefusalOf(err error) *api.APIError {
	var refusal *api.APIError
	if errtrack.IsAmbiguousEffect(err) || !errors.As(err, &refusal) {
		return nil
	}
	return refusal
}

// Match claw's request builder. Only a forced tool suppresses thinking.
func allowedRelayThinking(req api.CreateMessageRequest) bool {
	if choice := req.ToolChoice; choice != nil {
		switch choice.Type {
		case "tool", "any":
			return (choice.Type == "tool") == (choice.Name != "") &&
				req.Thinking != nil && *req.Thinking == (api.ThinkingConfig{Type: "off"})
		case "auto", "none":
			return choice.Name == "" && req.Thinking == nil
		default:
			return false
		}
	}
	return req.Thinking == nil
}

func forcedFormatting(r api.CreateMessageRequest) bool {
	return len(r.Tools) == 1 && r.Tools[0].Name == "structured_output" && r.ToolChoice != nil && r.ToolChoice.Type == "tool" && r.ToolChoice.Name == "structured_output"
}

// Only a confirmed, fully billed, malformed formatting answer can offer
// a single replacement request. The launcher retains its complete wire
// representation. No permission, answer or free-form diagnostic crosses.
type formattingRefusal struct{ retry, offer json.RawMessage }

func (*formattingRefusal) Error() string { return ErrProtocol.Error() }
func (*formattingRefusal) Unwrap() error { return ErrProtocol }
func (e *formattingRefusal) LowEffortRetry() (request, refusal json.RawMessage) {
	return e.retry, e.offer
}

// RelayTurn admits one sandbox request under launcher-owned limits. The
// launcher counts calls across the invocation and retains the charge even
// when delivery fails. A nonempty failure reply is safe to forward.
func (p TurnProvider) RelayTurn(ctx context.Context, data json.RawMessage, maxTokens int, effort string) (json.RawMessage, delegate.RelayUsage, error) {
	var wire relayRequest
	var decision *turnDecision
	var err error
	if p.RelayMaxCalls <= 0 || !decodeRelay(ctx, data, &wire) || wire.Model != p.Model || wire.Stream ||
		wire.MaxTokens <= 0 || wire.MaxTokens > maxTokens || wire.ReasoningEffort != effort || !allowedRelayThinking(wire.CreateMessageRequest) {
		err = p.unsupported("sandbox model request")
	} else {
		req := wire.CreateMessageRequest
		req.SystemBlocks = wire.SystemBlocks
		decision, err = p.decide(ctx, req)
		// Release can settle a receipt and cancel the launcher before the
		// runner learns of the cancellation. No decision may cross that gap.
		if decision != nil && ctx.Err() != nil {
			err = &failedTurn{cause: ctx.Err(), receipt: decision.receipt}
			decision = nil
		}
	}

	reply := relayReply{Model: p.Model}
	if decision != nil {
		reply.Receipt = &decision.receipt
		if decision.failure != "" {
			err = ErrProtocol
		} else {
			reply.Answer = decision.answer
		}
	}
	var bill delegate.RelayUsage
	if err != nil {
		var unsupported *delegate.ErrCapabilityUnsupported
		reply.Failure = &relayFailure{Unsupported: errors.As(err, &unsupported), Ambiguous: errtrack.IsAmbiguousEffect(err)}
		var failed *failedTurn
		if errors.As(err, &failed) {
			reply.Receipt = &failed.receipt
		}
		// The launcher keeps the vendor's refusal.
		if refusal := vendorRefusalOf(err); refusal != nil {
			*reply.Failure = refusedCall(refusal)
		} else {
			err = reply.Failure.cause()
		}
		if reply.Failure.Ambiguous && reply.Receipt == nil {
			bill.UnreportedCalls = 1
		}
	}
	if r := reply.Receipt; r != nil {
		bill = r.bill()
	}
	// The reply contains only strings, booleans and integers.
	raw, _ := json.Marshal(reply)
	// The default reply stays terminal. Only a launcher that actually
	// reserved the replacement call may forward the formatting offer.
	if decision != nil && decision.invalidFormat && ctx.Err() == nil && forcedFormatting(wire.CreateMessageRequest) {
		wire.ReasoningEffort = "low"
		if next, encodeErr := json.Marshal(wire); encodeErr == nil {
			reply.Failure.Formatting = true
			offer, _ := json.Marshal(reply)
			err = &formattingRefusal{retry: next, offer: offer}
		}
	}
	return raw, bill, err
}

type relayClient struct {
	model string
	call  func(context.Context, json.RawMessage) (json.RawMessage, error)
}

// NewRelayClient binds a sandbox runner to one launcher-owned model. It
// never creates a native client or retries a failed transport.
func NewRelayClient(modelID string, call func(context.Context, json.RawMessage) (json.RawMessage, error)) api.APIClient {
	return &relayClient{model: modelID, call: call}
}

func (*relayClient) ReturnsCompleteStream() bool { return true }

func (c *relayClient) StreamResponse(ctx context.Context, req api.CreateMessageRequest) (<-chan api.StreamEvent, error) {
	if c.call == nil || c.model == "" || req.Model != c.model {
		return nil, relayFailure{Unsupported: true}.cause()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	raw, err := json.Marshal(relayRequest{req, req.SystemBlocks})
	if err != nil {
		return nil, ErrProtocol
	}
	// Even the shortest correlation ID needs room in the line. The runner
	// checks its actual sequence before dispatching a near-limit request.
	if err := delegate.CheckEnvelopeLine(delegate.Envelope{Type: delegate.EnvelopeModelRequest, ID: delegate.ModelRequestID(1), Data: raw}); err != nil {
		return nil, err
	}
	data, err := c.call(ctx, raw)
	if errors.Is(err, delegate.ErrEnvelopeLineTooLong) {
		return nil, delegate.ErrEnvelopeLineTooLong
	}
	var reply relayReply
	if err != nil || !decodeRelay(ctx, data, &reply) || reply.Model != c.model ||
		(reply.Receipt != nil && (reply.Receipt.Model != c.model || !reply.Receipt.valid())) {
		return nil, relayFailure{Ambiguous: true}.cause()
	}
	if reply.Receipt != nil {
		delegate.ReportModelReceipt(ctx, reply.Receipt.bill())
	}
	if reply.Failure != nil && reply.Answer == "" {
		if reply.Failure.Formatting && (!forcedFormatting(req) || reply.Receipt == nil || !reply.Receipt.supportsText() || reply.Receipt.Output > req.MaxTokens) {
			err = relayFailure{Ambiguous: true}.cause()
		} else {
			err = reply.Failure.cause()
		}
	} else if reply.Failure == nil && reply.Receipt != nil && reply.Receipt.supportsText() && reply.Receipt.Output <= req.MaxTokens {
		// Revalidate the complete answer against the runner's original
		// request. Never accept serialized stream events or tool call IDs.
		blocks, parseErr := turnBlocks(ctx, req, reply.Answer)
		if parseErr == nil {
			return reply.Receipt.events(blocks), nil
		}
	}
	if err == nil {
		err = relayFailure{Ambiguous: true}.cause()
	}
	if reply.Receipt != nil {
		err = &failedTurn{cause: err, receipt: *reply.Receipt}
	}
	return nil, err
}
