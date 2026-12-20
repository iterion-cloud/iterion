// Package mfaclient is the wire contract shared by the two native clients.
// A challenge never becomes a session. Only a client that actually receives a
// successful verification response can install credentials.
package mfaclient

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"time"
)

const VerifyPath = "/api/auth/mfa/verify"
const StepUpPath = "/api/me/mfa/step-up/verify"

type Factor struct {
	ID   string `json:"id"`
	Kind string `json:"kind"`
}

// Challenge stays in the native client. UI bindings receive a local handle and
// the list of supported factors only.
type Challenge struct {
	Ticket    string    `json:"ticket"`
	ExpiresAt time.Time `json:"expires_at"`
	Methods   []string  `json:"methods"`
	Factors   []Factor  `json:"factors"`
}

func (c *Challenge) Error() string { return "mfa_required" }

var ErrChallenge = errors.New("invalid or expired verification challenge; sign in again")

// Required returns (nil, nil) for an ordinary error. An unsupported or
// malformed challenge is never rendered as an error body (it carries a ticket).
func Required(status int, body []byte) (*Challenge, error) {
	if status != http.StatusForbidden {
		return nil, nil
	}
	var response struct {
		ErrorCode string          `json:"error_code"`
		Challenge json.RawMessage `json:"challenge"`
	}
	if json.Unmarshal(body, &response) != nil || response.ErrorCode != "mfa_required" {
		return nil, nil
	}
	return decodeChallenge(response.Challenge, false)
}

// StepUp decodes only an authenticated challenge for the original operation.
// A linked answer needs the initiating browser's cookies at the callback.
// Native sessions can still choose any other offered method.
func StepUp(body []byte, id string) (*Challenge, error) {
	var reply struct {
		Code      string          `json:"error_code"`
		ID        string          `json:"act_id"`
		Challenge json.RawMessage `json:"challenge"`
	}
	if id == "" || json.Unmarshal(body, &reply) != nil || reply.Code != "step_up_required" || reply.ID != id {
		return nil, ErrChallenge
	}
	return decodeChallenge(reply.Challenge, true)
}

func decodeChallenge(raw json.RawMessage, localOnly bool) (*Challenge, error) {
	var c Challenge
	if json.Unmarshal(raw, &c) != nil || c.Ticket == "" || !time.Now().Before(c.ExpiresAt) {
		return nil, ErrChallenge
	}
	c.Factors = slices.DeleteFunc(c.Factors, func(f Factor) bool {
		if f.ID == "" || !slices.Contains(c.Methods, f.Kind) {
			return true
		}
		switch f.Kind {
		case "link":
			return localOnly
		case "totp", "recovery":
			return false
		case "password":
			return f.ID != "password"
		default:
			return true
		}
	})
	if len(c.Factors) == 0 {
		return nil, ErrChallenge
	}
	return &c, nil
}

// Answer accepts only choices offered by this particular server challenge.
func (c *Challenge) Answer(choice int, code string) (map[string]string, error) {
	if choice < 0 || choice >= len(c.Factors) || !time.Now().Before(c.ExpiresAt) {
		return nil, ErrChallenge
	}
	f := c.Factors[choice]
	if f.Kind == "link" {
		if code != "" {
			return nil, ErrChallenge
		}
		return map[string]string{"ticket": c.Ticket, "method": f.Kind, "factor_id": f.ID}, nil
	}
	if code == "" {
		return nil, ErrChallenge
	}
	return map[string]string{"ticket": c.Ticket, "method": f.Kind, "factor_id": f.ID, "code": code}, nil
}

const ActHeader = "Idempotency-Key"

// Stamp is called before the first send. Replays clone the same request,
// including when a desktop pane supplied its own act id.
func Stamp(req *http.Request) string {
	switch req.Method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		if id := req.Header.Get(ActHeader); id != "" {
			return id
		}
		var id [16]byte
		rand.Read(id[:])
		value := hex.EncodeToString(id[:])
		req.Header.Set(ActHeader, value)
		return value
	}
	return ""
}
