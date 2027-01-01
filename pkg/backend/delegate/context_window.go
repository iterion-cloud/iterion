package delegate

import (
	"github.com/iterion-cloud/iterion/pkg/errtrack"
	"github.com/iterion-cloud/iterion/pkg/internal/strutil"
)

// contextWindowMarkers identifies a backend's rejection of a request
// for exceeding the model's context window. claw's markers live in an
// internal package, so we mirror them here (provider-agnostic).
var contextWindowMarkers = []string{
	"context_length_exceeded", "maximum context length", "context window",
	"context length", "too many tokens", "prompt is too long",
	"input is too long", "request is too large",
}

// IsContextWindowError reports whether err is the backend rejecting a
// request for exceeding the model's context window.
func IsContextWindowError(err error) bool {
	// A context limit in a joined error cannot authorize replay.
	if err == nil || errtrack.IsAmbiguousEffect(err) {
		return false
	}
	return strutil.ContainsAnyFold(err.Error(), contextWindowMarkers)
}
