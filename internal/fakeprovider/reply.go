package fakeprovider

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"time"
)

// Reply is one scripted answer. With a Status other than 200, or Raw, it is
// written as it is; otherwise it is a completion, streamed when the call asks
// for a stream.
type Reply struct {
	Text  string
	Tools []Tool

	// Every is the pause before each chunk of a stream, or before a whole
	// answer.
	Every time.Duration
	// Chunk is how many bytes of text or arguments a chunk carries; zero is 16.
	Chunk int
	// Break ends a stream before its end.
	Break *Break

	// Usage is reported instead of what the server counted. The bill keeps the
	// count.
	Usage *Usage
	// NoUsage reports none, whatever the call asks for.
	NoUsage bool
	// RunningUsage puts the usage so far in every chunk of a stream.
	RunningUsage bool

	Status int
	Header map[string]string
	Raw    string
}

// Tool is a call the model makes; Arguments is a JSON object.
type Tool struct{ ID, Name, Arguments string }

// Break ends a stream after a number of chunks: with an error frame when Frame
// is not empty, then a clean end; otherwise the connection drops, in the middle
// of the next frame when Inside.
type Break struct {
	After  int
	Frame  string
	Inside bool
}

// Text is a normal answer.
func Text(text string) Reply { return Reply{Text: text} }

// ToolCall is an answer that calls one tool. The arguments are marshalled.
func ToolCall(id, name string, arguments any) Reply {
	b, err := json.Marshal(arguments)
	if err != nil {
		panic(fmt.Sprintf("fakeprovider: arguments of %s: %v", name, err))
	}
	return Reply{Tools: []Tool{{ID: id, Name: name, Arguments: string(b)}}}
}

// Refusal is an OpenAI error envelope.
func Refusal(status int, typ, code, message string) Reply {
	return Reply{Status: status, Raw: ErrorFrame(typ, code, message)}
}

// ErrorFrame is the OpenAI error envelope, as a body or as a stream's frame.
func ErrorFrame(typ, code, message string) string {
	b, _ := json.Marshal(map[string]any{"error": map[string]any{ // strings always marshal
		"message": message, "type": typ, "code": code, "param": nil,
	}})
	return string(b)
}

// OverflowVLLM is vLLM's refusal of a call that passes the window: no error
// envelope, and no context_length_exceeded.
func OverflowVLLM(window, input, output int) Reply {
	b, _ := json.Marshal(map[string]any{ // strings and numbers always marshal
		"object": "error",
		"message": fmt.Sprintf("This model's maximum context length is %d tokens. However, you requested %d tokens (%d in the messages, %d in the completion). Please reduce the length of the messages or completion.",
			window, input+output, input, output),
		"type": "BadRequestError", "param": nil, "code": http.StatusBadRequest,
	})
	return Reply{Status: http.StatusBadRequest, Raw: string(b)}
}

// OverflowOpenAI is OpenAI's: the code says context_length_exceeded, the
// message does not.
func OverflowOpenAI(window, input int) Reply {
	return Refusal(http.StatusBadRequest, "invalid_request_error", "context_length_exceeded",
		fmt.Sprintf("This model's maximum context length is %d tokens. However, your messages resulted in %d tokens. Please reduce the length of the messages.", window, input))
}

// Unauthorized is the answer to a wrong key.
func Unauthorized() Reply {
	return Refusal(http.StatusUnauthorized, "invalid_request_error", "invalid_api_key", "Incorrect API key provided.")
}

// PaymentRequired is a 402 of the given error type.
func PaymentRequired(typ, message string) Reply {
	return Refusal(http.StatusPaymentRequired, typ, typ, message)
}

// TooManyRequests is a 429 with a Retry-After.
func TooManyRequests(after time.Duration) Reply {
	return Refusal(http.StatusTooManyRequests, "rate_limit_error", "rate_limit_exceeded", "Rate limit reached.").retryAfter(after)
}

// Failure is a 5xx, with a Retry-After when after is not zero.
func Failure(status int, after time.Duration) Reply {
	r := Refusal(status, "server_error", "server_error", http.StatusText(status))
	if after == 0 {
		return r
	}
	return r.retryAfter(after)
}

// NotJSON is a 200 whose body is a proxy's page.
func NotJSON() Reply {
	return Reply{Raw: "<html><body>upstream connect error</body></html>", Header: map[string]string{"Content-Type": "text/html"}}
}

func (r Reply) retryAfter(d time.Duration) Reply {
	r.Header = map[string]string{"Retry-After": strconv.Itoa(int((d + time.Second - 1) / time.Second))}
	return r
}

func (r Reply) writeRaw(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	for k, v := range r.Header {
		w.Header().Set(k, v)
	}
	w.WriteHeader(max(r.Status, http.StatusOK))
	_, _ = w.Write([]byte(r.Raw))
}
