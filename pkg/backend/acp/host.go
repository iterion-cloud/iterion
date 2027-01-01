package acp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"strings"

	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/backend/modelroute"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
)

// Host runs the pinned pair in a fresh placement per decision. Provision
// supplies the placement only. The launcher owns the vendor connection.
// A nil Transport uses a direct, single-use HTTP transport. Any injected
// RoundTripper must enforce the same one-attempt contract.
type Host struct {
	Provision        Provision
	RelayMaxCalls    int
	MaxResponseBytes int64
	MaxFrameBytes    int
	Transport        http.RoundTripper
}

// Bind does no I/O. Both credential admission and dispatch call it.
// Reauthorize before provisioning, outside the sandbox request context.
func (h Host) Bind(model string, authorize func(context.Context) (string, error)) (api.APIClient, error) {
	var p TurnProvider
	provision := func(ctx context.Context, pair Pair, limits Limits) (Sandbox, error) {
		if _, ok := generationFields(limits); !ok {
			return Sandbox{}, p.unsupported("vendor generation options")
		}
		key, err := authorize(ctx)
		if err != nil || strings.TrimSpace(key) == "" || strings.ContainsAny(key, "\r\n") {
			return Sandbox{}, p.unsupported("run API key")
		}
		s, err := h.Provision(ctx, pair, limits)
		if err != nil {
			if s.Release != nil {
				s.Release()
			}
			return Sandbox{}, p.unsupported("isolated ACP placement")
		}
		if s.Infer != nil {
			if s.Release != nil {
				s.Release()
			}
			return Sandbox{}, p.unsupported("multiple ACP upstreams")
		}
		if s.MaxFrameBytes == 0 {
			s.MaxFrameBytes = h.MaxFrameBytes
			if s.MaxFrameBytes == 0 {
				// NDJSON frame lengths need a byte for the line ending. A larger
				// operator byte allowance must not hit the old fixed frame default.
				s.MaxFrameBytes = int(min(int64(math.MaxInt-1), max(int64(16<<20), s.MaxRequestBytes, h.MaxResponseBytes)))
			}
		}
		s.Infer = func(call context.Context, w http.ResponseWriter, input ModelInput) (ModelReply, error) {
			// HTTP servers can give handlers a context unrelated to the
			// engine's deadline. Either cancellation stops inference.
			request, cancel := context.WithCancel(call)
			defer cancel()
			stop := context.AfterFunc(ctx, cancel)
			defer stop()
			if ctx.Err() != nil {
				return ModelReply{}, errors.Join(errBeforeDispatch, ctx.Err())
			}
			return h.infer(delegate.ShareModelReceipt(request, ctx), w, key, input)
		}
		return s, nil
	}
	if h.Provision == nil || authorize == nil || h.RelayMaxCalls < 0 || h.MaxFrameBytes < 0 || h.MaxFrameBytes == math.MaxInt || h.MaxResponseBytes < 0 {
		return nil, ErrUnsupported
	}
	switch model {
	case modelroute.ACPClaudeModel:
		p = ClaudeProvider(provision)
	case modelroute.ACPCodexModel:
		p = CodexProvider(provision)
	default:
		return nil, ErrUnsupported
	}
	p.RelayMaxCalls = h.RelayMaxCalls
	return &p, nil
}

// Fetch one complete vendor response. Only a locally reconstructed SSE
// stream reaches the CLI. This keeps headers, private reasoning, account
// identifiers, remote state and server error bodies out of the sandbox.
func (h Host) infer(ctx context.Context, w http.ResponseWriter, key string, in ModelInput) (ModelReply, error) {
	payload, ok := vendorPayload(in)
	if !ok {
		w.WriteHeader(http.StatusBadRequest)
		return ModelReply{}, errors.Join(errBeforeDispatch, ErrProtocol)
	}
	endpoint := "https://api.anthropic.com/v1/messages"
	if in.Model == modelroute.ACPCodexModel {
		endpoint = "https://api.openai.com/v1/responses"
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return ModelReply{}, errors.Join(errBeforeDispatch, ErrProtocol)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(data))
	if err != nil {
		return ModelReply{}, errors.Join(errBeforeDispatch, ErrProtocol)
	}
	req.GetBody = nil
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if in.Model == modelroute.ACPCodexModel {
		req.Header.Set("Authorization", "Bearer "+key)
	} else {
		req.Header.Set("X-Api-Key", key)
		req.Header.Set("Anthropic-Version", "2023-06-01")
	}
	transport := h.Transport
	if transport == nil {
		transport = &http.Transport{DisableKeepAlives: true, DisableCompression: true}
	}
	// No redirect handling, fallback, retry or inherited proxy.
	if err := ctx.Err(); err != nil {
		return ModelReply{}, errors.Join(errBeforeDispatch, err)
	}
	resp, err := transport.RoundTrip(req)
	if resp != nil && resp.Body != nil {
		defer resp.Body.Close()
	}
	if err != nil || resp == nil || resp.Body == nil {
		w.WriteHeader(http.StatusBadGateway)
		return ModelReply{}, errors.New("acp: upstream unavailable")
	}

	if resp.StatusCode != http.StatusOK {
		w.WriteHeader(http.StatusBadGateway)
		if resp.StatusCode >= http.StatusBadRequest {
			return ModelReply{}, vendorRefusal(in.Model, resp)
		}
		return ModelReply{}, ErrIndeterminate
	}
	limit := h.MaxResponseBytes
	if limit <= 0 {
		limit = 16 << 20
	}
	if limit < math.MaxInt64 {
		limit++
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit))
	if err != nil || int64(len(body)) >= limit {
		w.WriteHeader(http.StatusBadGateway)
		return ModelReply{}, ErrIndeterminate
	}
	// Once the full bounded body is in memory its bill survives even a
	// disconnect at EOF. Never authorize a cancelled decision.
	reply, ok := vendorReply(context.WithoutCancel(ctx), in.Model, body)
	if !ok {
		w.WriteHeader(http.StatusBadGateway)
		return ModelReply{}, ErrIndeterminate
	}
	// Settlement precedes every downstream write, even on an incomplete
	// answer. Delivery and Body.Close can both be interrupted.
	delegate.ReportModelReceipt(ctx, reply.bill())
	if ctx.Err() != nil {
		reply.Text = ""
	}
	if reply.Text == "" {
		// A terminal refusal or incomplete answer can still be billed.
		w.WriteHeader(http.StatusUnprocessableEntity)
		return reply, nil
	}
	// Even a disconnected CLI cannot erase the vendor's receipt.
	writeDecisionStream(w, reply)
	return reply, nil
}
