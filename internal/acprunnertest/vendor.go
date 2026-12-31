package acprunnertest

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// Transport answers vendor requests in memory, without a listener or a
// credential store. Tests inspect only synthetic requests.
type Transport func(*http.Request) (*http.Response, error)

func (f Transport) RoundTrip(req *http.Request) (*http.Response, error) {
	defer req.Body.Close()
	return f(req)
}

func Response(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}
}

// VendorResponse is the native, non-streaming response before the
// launcher constructs the pair's private stream.
func VendorResponse(model, text string) string {
	quoted, _ := json.Marshal(text)
	switch model {
	case ClaudeModel:
		return fmt.Sprintf(`{"type":"message","model":"claude-sonnet-4-6","role":"assistant","content":[{"type":"thinking","thinking":"upstream-private"},{"type":"text","text":%s}],"stop_reason":"end_turn","usage":{"input_tokens":10,"output_tokens":3,"cache_read_input_tokens":2,"cache_creation_input_tokens":1}}`, quoted)
	case CodexModel:
		return fmt.Sprintf(`{"model":"gpt-5.4-2026-03-05","status":"completed","output":[{"type":"reasoning","id":"upstream-private"},{"type":"message","role":"assistant","status":"completed","phase":"final_answer","content":[{"type":"output_text","text":%s}]}],"usage":{"input_tokens":11,"output_tokens":5,"total_tokens":16,"input_tokens_details":{"cached_tokens":2},"output_tokens_details":{"reasoning_tokens":1}}}`, quoted)
	default:
		return ""
	}
}
