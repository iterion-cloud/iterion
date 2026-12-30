package proxy

import (
	"encoding/json"
	"net/http"
	"strconv"
	"time"
)

// Problem is an answer that is not a completion, in the words the gateway
// chose: never a provider's, which may quote the request or a key.
type Problem struct {
	Status  int
	Type    string
	Code    string
	Message string
	// Param names the field of the request at fault.
	Param string
	// RetryAfter is sent when trying again later can succeed.
	RetryAfter time.Duration
	// Blocks are the limits that refuse a call, for budget_exceeded.
	Blocks []BlockedBy
	// why is for the operator's log, never for the client.
	why string
}

// BlockedBy is one limit that refuses a call, in euros.
type BlockedBy struct {
	Scope     string     `json:"scope"`
	Reason    string     `json:"reason"`
	Period    string     `json:"period,omitempty"`
	Required  string     `json:"required,omitempty"`
	Available string     `json:"available,omitempty"`
	ResetsAt  *time.Time `json:"resets_at,omitempty"`
}

// The types claw and the OpenAI clients read.
const (
	typeInvalidRequest = "invalid_request_error"
	typeAuthentication = "authentication_error"
	typePermission     = "permission_error"
	typeRateLimit      = "rate_limit_error"
	typeServer         = "server_error"
	// typeBudget is read by claw as a spend ceiling: the run waits for the
	// budget instead of trying again.
	typeBudget = "budget_exceeded"
)

func (p *Problem) Error() string { return "proxy: " + p.Code + ": " + p.Message }

// MarshalJSON is the OpenAI error envelope.
func (p *Problem) MarshalJSON() ([]byte, error) {
	type body struct {
		Message string      `json:"message"`
		Type    string      `json:"type"`
		Code    string      `json:"code"`
		Param   *string     `json:"param"`
		Blocks  []BlockedBy `json:"blocked_by,omitempty"`
	}
	b := body{Message: p.Message, Type: p.Type, Code: p.Code, Blocks: p.Blocks}
	if p.Param != "" {
		b.Param = &p.Param
	}
	return json.Marshal(map[string]body{"error": b})
}

// write answers a client that has received nothing yet.
func (p *Problem) write(w http.ResponseWriter) {
	b, err := json.Marshal(p)
	if err != nil { // strings, numbers and times always marshal
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("Cache-Control", "no-store")
	h.Set("Content-Length", strconv.Itoa(len(b)))
	if p.RetryAfter > 0 {
		h.Set("Retry-After", strconv.Itoa(int((p.RetryAfter+time.Second-1)/time.Second)))
	}
	w.WriteHeader(p.Status)
	_, _ = w.Write(b)
}
