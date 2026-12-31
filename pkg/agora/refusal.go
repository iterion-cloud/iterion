package agora

import (
	"errors"
	"net/http"
	"time"
)

// Code is why the relay refuses. Clients decide on it, never on the text.
type Code string

const (
	CodeMalformed      Code = "malformed"
	CodeTokenRefused   Code = "token_refused"
	CodeNotEnabled     Code = "not_enabled"
	CodeNotAllowed     Code = "not_allowed"
	CodeUnknownLog     Code = "unknown_log"
	CodeUnknownDevice  Code = "unknown_device"
	CodeNoKeyPackage   Code = "no_key_package"
	CodeRequestReused  Code = "request_reused"
	CodeStaleNote      Code = "stale_note"
	CodeLogClosed      Code = "log_closed"
	CodeEntryTooLarge  Code = "entry_too_large"
	CodeRateExceeded   Code = "rate_exceeded"
	CodeVolumeExceeded Code = "volume_exceeded"
	CodeDraining       Code = "draining"
)

var statuses = map[Code]int{
	CodeMalformed:      http.StatusBadRequest,
	CodeTokenRefused:   http.StatusUnauthorized,
	CodeNotEnabled:     http.StatusForbidden,
	CodeNotAllowed:     http.StatusForbidden,
	CodeUnknownLog:     http.StatusNotFound,
	CodeUnknownDevice:  http.StatusNotFound,
	CodeNoKeyPackage:   http.StatusNotFound,
	CodeRequestReused:  http.StatusConflict,
	CodeStaleNote:      http.StatusConflict,
	CodeLogClosed:      http.StatusConflict,
	CodeEntryTooLarge:  http.StatusRequestEntityTooLarge,
	CodeRateExceeded:   http.StatusTooManyRequests,
	CodeVolumeExceeded: http.StatusInsufficientStorage,
	CodeDraining:       http.StatusServiceUnavailable,
}

// Refusal is an answer of the contract. Every other error is a failure of the
// server, and says nothing of the request.
type Refusal struct {
	Code Code `json:"error_code"`
	// Text is for a person, and the same for every reason that must not be
	// told apart: a log that is not there, and one the account may not read.
	Text string `json:"error"`
	// Setting names the ceiling that was reached.
	Setting string `json:"setting,omitempty"`
	// LastChange is the number of the change a stale note missed.
	LastChange uint64 `json:"last_change,omitempty"`
	// RetryAfter is the delay of a rate, carried by a header.
	RetryAfter time.Duration `json:"-"`
}

func (r *Refusal) Error() string { return r.Text }

// Status is the HTTP status that goes with the code.
func (r *Refusal) Status() int { return statuses[r.Code] }

func refuse(code Code, text string) *Refusal { return &Refusal{Code: code, Text: text} }

func malformed(err error) *Refusal { return refuse(CodeMalformed, err.Error()) }

func ceiling(code Code, setting, text string) *Refusal {
	return &Refusal{Code: code, Text: text, Setting: setting}
}

// isRefusal reports whether err is an answer of the contract, with this code.
func isRefusal(err error, code Code) bool {
	var r *Refusal
	return errors.As(err, &r) && r.Code == code
}
