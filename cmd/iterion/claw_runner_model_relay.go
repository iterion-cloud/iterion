package main

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
)

var errModelRelay = errors.New("runner: model relay unavailable or invalid")

// callModel keeps one request in flight. A subagent waiting for the
// channel can leave without spending an ID. A lost or refused request
// closes the model lane for the rest of the crossing.
func (d *proxyDispatcher) callModel(ctx context.Context, data json.RawMessage) (json.RawMessage, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-d.done:
		return nil, errModelRelay
	case d.modelGate <- struct{}{}:
	}
	defer func() { <-d.modelGate }()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	id := delegate.ModelRequestID(d.modelSeq + 1)
	request := delegate.Envelope{Type: delegate.EnvelopeModelRequest, ID: id, Data: data}
	if err := delegate.CheckEnvelopeLine(request); errors.Is(err, delegate.ErrEnvelopeLineTooLong) {
		return nil, err
	}
	if d.modelSeq+1 == 0 || !delegate.ValidModelRelayData(data) {
		d.failAllPending(errModelRelay)
		return nil, errModelRelay
	}
	d.modelSeq++
	reply, err := d.call(ctx, request)
	if err != nil || ctx.Err() != nil || reply.Type != delegate.EnvelopeModelReply || reply.ID != id || !delegate.ValidModelRelayData(reply.Data) {
		d.failAllPending(errModelRelay)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errModelRelay
	}
	return reply.Data, nil
}

// routeModelReply reserves the model ID space. A stale response, a reply
// for another lane or a wrong type never reaches a tool or approval.
func (d *proxyDispatcher) routeModelReply(env delegate.Envelope) bool {
	if env.Type == delegate.EnvelopeModelRelayV1 || env.Type == delegate.EnvelopeModelRequest {
		d.failAllPending(errModelRelay)
		return true
	}
	modelID := strings.HasPrefix(env.ID, "model-")
	if !modelID && env.Type != delegate.EnvelopeModelReply {
		return false
	}
	d.mu.Lock()
	ch := d.pending[env.ID]
	if ch == nil || !modelID || env.Type != delegate.EnvelopeModelReply {
		d.mu.Unlock()
		d.failAllPending(errModelRelay)
		return true
	}
	delete(d.pending, env.ID)
	d.mu.Unlock()
	ch <- env
	return true
}
