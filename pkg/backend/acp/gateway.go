package acp

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sync"

	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
)

// ModelInput carries only the conversation to the runner's resolved upstream.
// System and Messages use the chosen pair's native content format. Headers,
// endpoints, tools and generation options never come from the agent. Treat
// content as data, including any links in it.
type ModelInput struct {
	Limits
	System, Messages json.RawMessage
}

// ModelReply binds the charge to the exact final text sent to the agent.
// The decision itself is compared in memory and never logged.
type ModelReply struct {
	Receipt
	Text string
}

// Infer performs a single, cancellation-aware upstream call. The runner must
// enforce Limits, write the pair's streaming response to w, and return the
// independent, final provider receipt. It must not retry or follow links.
type Infer func(ctx context.Context, w http.ResponseWriter, input ModelInput) (ModelReply, error)

// Only the built-in host can certify a refusal before RoundTrip.
// An arbitrary Infer error may have been returned after submission.
var errBeforeDispatch = errors.New("acp: local refusal before dispatch")

// turnGateway belongs to one sandbox, reachable only by the pinned process.
// No inference before negotiation, no second request even during a stream,
// and no later tool release after an attempted auxiliary request.
type turnGateway struct {
	path     string
	limits   Limits
	maxBytes int64
	infer    Infer

	mu                                                sync.Mutex
	armed, started, settled, refused, closed, skipped bool
	reply                                             ModelReply
}

func (g *turnGateway) arm() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.armed = !g.closed && !g.refused && !g.started
	return g.armed
}

func (g *turnGateway) disarm() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.armed, g.closed = false, true
	return g.started
}

func (g *turnGateway) notDispatched() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.closed && (!g.started || g.skipped)
}

func (g *turnGateway) confirms(text string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.closed && g.settled && !g.refused && text != "" && text == g.reply.Text
}

func (g *turnGateway) report() (Receipt, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.settled {
		return Receipt{}, ErrIndeterminate
	}
	if g.refused {
		return g.reply.Receipt, ErrProtocol
	}
	return g.reply.Receipt, nil
}

func (g *turnGateway) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	// Neither discovery nor local token counting can reach the provider.
	// Claude 2.1.282 uses the beta query marker on the Messages endpoint.
	beta := g.path == "/v1/messages" && req.URL.RawQuery == "beta=true"
	if req.Method != http.MethodPost || req.URL.Path != g.path {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	g.mu.Lock()
	if !g.armed || g.started || g.refused || (req.URL.RawQuery != "" && !beta) {
		g.refused = true
		g.mu.Unlock()
		w.WriteHeader(http.StatusForbidden)
		return
	}
	// Reserve the only slot before reading a potentially slow body.
	g.armed = false
	g.mu.Unlock()
	input, ok := g.decode(w, req)
	g.mu.Lock()
	if !ok || g.refused || g.closed || req.Context().Err() != nil {
		g.refused = true
		g.mu.Unlock()
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	g.started = true
	g.mu.Unlock()
	reply, err := g.infer(req.Context(), w, input)
	g.mu.Lock()
	g.reply, g.settled = reply, err == nil
	g.skipped = errors.Is(err, errBeforeDispatch)
	g.mu.Unlock()
}

func (g *turnGateway) decode(w http.ResponseWriter, req *http.Request) (ModelInput, bool) {
	limit := g.maxBytes
	if limit <= 0 {
		limit = 16 << 20
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, req.Body, limit))
	if err != nil {
		return ModelInput{}, false
	}
	obj, ok, err := delegate.ExactValueContract().DecodeObject(req.Context(), body)
	if err != nil || !ok || obj["model"] != g.limits.Model || obj["stream"] != true {
		return ModelInput{}, false
	}
	for _, field := range []string{"tools", "mcp_servers"} {
		if v, present := obj[field]; present {
			if list, ok := v.([]any); !ok || len(list) != 0 {
				return ModelInput{}, false
			}
		}
	}
	system, messages := "system", "messages"
	if g.path == "/v1/responses" {
		system, messages = "instructions", "input"
	}
	if turns, ok := obj[messages].([]any); !ok || len(turns) == 0 {
		return ModelInput{}, false
	}
	// Preserve the pair's exact numerical values and content representation.
	var fields Entity
	if json.Unmarshal(body, &fields) != nil {
		return ModelInput{}, false
	}
	return ModelInput{Limits: g.limits, System: fields[system], Messages: fields[messages]}, true
}
