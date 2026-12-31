package delegate

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"unicode/utf8"
)

const (
	// EnvelopeModelRelayV1 is an empty pre-task marker. Each crossing has
	// a fresh sequence covering all model requests, including subagents.
	EnvelopeModelRelayV1 EnvelopeType = "model_relay_v1"
	EnvelopeModelRequest EnvelopeType = "model_request"
	EnvelopeModelReply   EnvelopeType = "model_reply"
)

// ErrModelRelayTerminal allows the handler to return a final structured
// receipt while closing the worker to further requests. No error text
// crosses the wire.
var ErrModelRelayTerminal = errors.New("delegate: terminal model relay response")

// ModelRequestID numbers requests from one, independently of tool calls.
func ModelRequestID(n uint64) string { return "model-" + strconv.FormatUint(n, 10) }

// ValidModelRelayData checks only the transport. The model protocol owns
// the schema. Absent reply data is a terminal refusal on this channel.
func ValidModelRelayData(data json.RawMessage) bool {
	return len(data) < MaxEnvelopeLineBytes && utf8.Valid(data) && json.Valid(data) &&
		!bytes.Equal(bytes.TrimSpace(data), []byte("null"))
}

// handleModelRequest never forwards launcher diagnostics. Other errors, a
// missing handler and unshippable replies use the same empty refusal.
func (m *Multiplexer) handleModelRequest(ctx context.Context, req Envelope) (Envelope, error) {
	reply := Envelope{Type: EnvelopeModelReply, ID: req.ID}
	if m.handler.OnModelRequest == nil || ctx.Err() != nil || !ValidModelRelayData(req.Data) {
		return reply, ErrModelRelayTerminal
	}
	data, err := m.handler.OnModelRequest(ctx, req.Data)
	if (err != nil && !errors.Is(err, ErrModelRelayTerminal)) || ctx.Err() != nil || !ValidModelRelayData(data) {
		return reply, ErrModelRelayTerminal
	}
	reply.Data = bytes.Clone(data)
	if CheckEnvelopeLine(reply) != nil {
		reply.Data = nil
		return reply, ErrModelRelayTerminal
	}
	return reply, err
}
