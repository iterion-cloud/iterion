package proxy

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"hash/maphash"
	"math"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"

	"github.com/iterion-cloud/iterion/pkg/llmgateway/catalog"
	"github.com/iterion-cloud/iterion/pkg/llmgateway/ledger"
)

// Request is a chat completion request the gateway and a provider read alike,
// and in which nothing can make the provider bill more than its Bound.
type Request struct {
	Model      string
	Stream     bool
	WantsUsage bool // the client asked for the usage of a stream
	Images     bool // some message carries an image
	Output     int  // the output cap the client asked for; 0 when it asked for none
	Items      int  // messages and tools
	Size       int  // bytes received

	// top are the top-level fields as received, null ones left out. They share
	// the memory of the body.
	top    []topField
	effort string
	// rendered bounds what the text received can become in the prompt, in
	// bytes, hence in tokens. See ParseRequest.
	rendered int

	growth      int // what writing JSON values again can add
	toolResults int // messages of role tool
	longestCall int // the longest function name an assistant message calls
}

type topField struct {
	name string
	raw  []byte
}

const (
	// maxNesting is far above what a JSON schema needs. Decoders have limits of
	// their own, and a template indents by depth.
	maxNesting = 64
	// maxNames is how many names the objects being read may hold, those around
	// them included: far above what a schema has.
	maxNames = 1 << 14
	// maxModelName bounds a name that is looked up and may be logged.
	maxModelName = 256
	// maxCap is above any model's output.
	maxCap = math.MaxInt32
	// maxNumber is the longest a decimal number becomes when it is written
	// again: -2.2250738585072014e-308.
	maxNumber = 24
	// maxExponent is past any window, and keeps a sum of them inside an int.
	maxExponent = 1e9
	// markGrowth is what a template can add around one bracket, comma or colon
	// of a JSON value it writes again: a line break and a run of spaces.
	markGrowth = 2
)

// ParseRequest reads a request, or says what is wrong with it. body must not
// change afterwards.
//
// It refuses what two JSON decoders may read differently, and every field it
// does not know: a field nobody judged could cost more than what is held.
//
// It also counts the tokens the text can become. A byte tokenizer makes one
// token per byte at most, of the text the template gives it, which can be
// longer than the text received:
//   - some tokenizers normalize to NFC first, which makes some characters longer;
//   - a template writes tools and the arguments of calls as JSON again, with its
//     own spacing and its own way of writing numbers;
//   - some templates repeat the name of the called function in each tool result.
func ParseRequest(body []byte) (*Request, *Problem) {
	s := scanner{b: body}
	if err := s.document(); err != nil {
		return nil, invalid("invalid_json", err.Error())
	}
	r := &Request{Size: len(body)}
	p := walkObject(body, r.field)
	if p == nil {
		p = r.complete()
	}
	if p != nil {
		if p.Param != "" {
			p.Message = p.Param + ": " + p.Message
		}
		return nil, p
	}
	r.rendered = r.growth + r.toolResults*r.longestCall
	for _, f := range r.top {
		if slices.Contains(promptFields, f.name) {
			r.rendered += normalizedLen(f.raw)
		}
	}
	return r, nil
}

// promptFields are those a server writes in the prompt. The bytes of the others
// count for nothing: held, they would hide what a template adds.
var promptFields = []string{"messages", "tools", "tool_choice", "response_format"}

// complete judges what only the whole request shows.
func (r *Request) complete() *Problem {
	for _, name := range []string{"model", "messages"} {
		if r.raw(name) == nil {
			return under(name, invalid("missing_required_parameter", "is required"))
		}
	}
	if !r.Stream { // it has no meaning there, and Body leaves it out
		r.WantsUsage = false
	}
	return nil
}

func (r *Request) raw(name string) []byte {
	for _, f := range r.top {
		if f.name == name {
			return f.raw
		}
	}
	return nil
}

// field reads one top-level field.
func (r *Request) field(name string, raw []byte) *Problem {
	c, ok := topFields[name]
	if !ok {
		return unknownField(name, refusedFields[name])
	}
	if isNull(raw) { // the same as absent, for every decoder once left out
		return nil
	}
	if p := c(r, raw); p != nil {
		return under(name, p)
	}
	r.top = append(r.top, topField{name, raw})
	return nil
}

// check judges a value and notes in the request what the bound needs of it.
type check func(r *Request, raw []byte) *Problem

// topFields are the fields a request may carry. Each one is either without
// effect on what the call costs, or bounded by its check.
var topFields = map[string]check{
	"model":    (*Request).model,
	"messages": (*Request).messages,

	"max_tokens":            (*Request).outputCap,
	"max_completion_tokens": (*Request).outputCap,
	"n":                     one,
	"stream":                (*Request).stream,
	"stream_options":        (*Request).streamOptions,

	"tools":               arrayOf((*Request).tool),
	"tool_choice":         toolChoice,
	"parallel_tool_calls": boolean,
	"response_format":     responseFormat,
	"reasoning_effort":    (*Request).reasoningEffort,

	"temperature":        number,
	"top_p":              number,
	"top_k":              integer,
	"min_p":              number,
	"frequency_penalty":  number,
	"presence_penalty":   number,
	"repetition_penalty": number,
	"seed":               integer,
	"stop":               stop,
	"logit_bias":         logitBias,
	"logprobs":           boolean,
	"top_logprobs":       integer,

	"user":  text, // Body leaves it out
	"store": never,
}

// refusedFields say why, where the name alone does not. Any other field that is
// not in topFields is refused as well.
var refusedFields = map[string]string{
	"best_of":                "it generates several answers and bills them all",
	"use_beam_search":        "it generates several answers and bills them all",
	"service_tier":           "it changes the price of the call",
	"web_search_options":     "a search is billed apart from the tokens",
	"modalities":             "only text is priced",
	"audio":                  "only text is priced",
	"prediction":             "rejected prediction tokens are billed on top of the answer",
	"extra_body":             "its fields must be at the top level, where they are judged",
	"chat_template":          "a template can make the prompt longer than what was sent",
	"chat_template_kwargs":   "a template option can make the prompt longer than what was sent",
	"documents":              "the template decides what a document becomes in the prompt",
	"mm_processor_kwargs":    "it changes how many tokens an image counts",
	"functions":              "use tools",
	"function_call":          "use tool_choice",
	"continue_final_message": "it changes how the prompt is built",
	"add_generation_prompt":  "it changes how the prompt is built",
	"ignore_eos":             "it keeps the model writing after its answer",
	"min_tokens":             "it keeps the model writing after its answer",
}

func (r *Request) model(raw []byte) *Problem {
	if p := text(r, raw); p != nil {
		return p
	}
	r.Model = unquote(raw)
	if r.Model == "" || len(r.Model) > maxModelName {
		return badValue(fmt.Sprintf("must be a name of 1 to %d bytes", maxModelName))
	}
	return nil
}

// outputCap keeps the smaller cap: providers differ on which of the two fields
// they read, and Body sends one.
func (r *Request) outputCap(raw []byte) *Problem {
	n, err := strconv.Atoi(string(raw)) // JSON has no other integer form it takes
	if err != nil || n < 1 || n > maxCap {
		return badValue(fmt.Sprintf("must be an integer from 1 to %d, written with digits only", maxCap))
	}
	if r.Output == 0 || n < r.Output {
		r.Output = n
	}
	return nil
}

func (r *Request) stream(raw []byte) *Problem {
	r.Stream = string(raw) == "true"
	return boolean(r, raw)
}

func (r *Request) streamOptions(raw []byte) *Problem {
	return readObject(r, raw, streamOptionFields)
}

func (r *Request) includeUsage(raw []byte) *Problem {
	r.WantsUsage = string(raw) == "true"
	return boolean(r, raw)
}

func (r *Request) reasoningEffort(raw []byte) *Problem {
	if p := text(r, raw); p != nil {
		return p
	}
	r.effort = unquote(raw)
	return nil
}

func (r *Request) messages(raw []byte) *Problem {
	if p := arrayOf((*Request).message)(r, raw); p != nil {
		return p
	}
	if isEmptyArray(raw) {
		return badValue("must have at least one message")
	}
	return nil
}

func (r *Request) message(raw []byte) *Problem {
	r.Items++
	if raw[0] != '{' {
		return badValue("must be an object")
	}
	var role string
	_ = walkObject(raw, func(name string, v []byte) *Problem {
		if name == "role" && v[0] == '"' {
			role = unquote(v)
		}
		return nil
	})
	fields, ok := messageFields[role]
	if !ok {
		return under("role", badValue("must be one of system, developer, user, assistant, tool"))
	}
	if role == "tool" {
		r.toolResults++
	}
	return readObject(r, raw, fields)
}

func (r *Request) imagePart(raw []byte) *Problem {
	r.Images = true
	return readObject(r, raw, imagePartFields, "type", "image_url")
}

// part demands a type: without one, vLLM infers the kind of a part from its
// other fields.
func (r *Request) part(raw []byte) *Problem {
	if raw[0] != '{' {
		return badValue("must be an object")
	}
	var kind string
	_ = walkObject(raw, func(name string, v []byte) *Problem {
		if name == "type" && v[0] == '"' {
			kind = unquote(v)
		}
		return nil
	})
	switch kind {
	case "text":
		return readObject(r, raw, textPartFields, "type", "text")
	case "refusal":
		return readObject(r, raw, refusalPartFields, "type", "refusal")
	case "image_url":
		return r.imagePart(raw)
	}
	return under("type", badValue("must be one of text, image_url, refusal"))
}

func content(r *Request, raw []byte) *Problem {
	switch raw[0] {
	case '"':
		return nil
	case '[':
		return arrayOf((*Request).part)(r, raw)
	}
	return badValue("must be a string or an array of parts")
}

func (r *Request) tool(raw []byte) *Problem {
	r.Items++
	r.growth += rewriteGrowth(raw)
	return readObject(r, raw, toolFields, "type", "function")
}

func toolCall(r *Request, raw []byte) *Problem {
	return readObject(r, raw, toolCallFields, "id", "type", "function")
}

func (r *Request) calledName(raw []byte) *Problem {
	r.longestCall = max(r.longestCall, len(raw))
	return label(r, raw)
}

// arguments are a string that holds JSON, which a template may parse and write
// again. The growth is counted whether it is valid or not.
func (r *Request) arguments(raw []byte) *Problem {
	if p := text(r, raw); p != nil {
		return p
	}
	if bytes.IndexByte(raw, '\\') < 0 {
		r.growth += rewriteGrowth(raw[1 : len(raw)-1])
	} else {
		r.growth += rewriteGrowth([]byte(unquote(raw)))
	}
	return nil
}

func toolChoice(r *Request, raw []byte) *Problem {
	if raw[0] == '{' {
		return readObject(r, raw, toolChoiceFields, "type", "function")
	}
	return oneOf("none", "auto", "required")(r, raw)
}

func responseFormat(r *Request, raw []byte) *Problem {
	r.growth += rewriteGrowth(raw) // some templates show the schema to the model
	return readObject(r, raw, responseFormatFields, "type")
}

func stop(r *Request, raw []byte) *Problem {
	if raw[0] == '[' {
		return arrayOf(text)(r, raw)
	}
	return text(r, raw)
}

// The fields of each object below the top level. A null is accepted where a
// client that sends back the message it received has one.
var (
	streamOptionFields = map[string]check{"include_usage": (*Request).includeUsage}

	plainMessage = map[string]check{
		"role": text, "name": nullable(label), "content": nullable(content),
	}
	messageFields = map[string]map[string]check{
		"system": plainMessage, "developer": plainMessage, "user": plainMessage,
		"assistant": {
			"role": text, "name": nullable(label), "content": nullable(content),
			"tool_calls":        nullable(arrayOf(toolCall)),
			"reasoning_content": nullable(text),
			"reasoning":         nullable(text), // the name vLLM gives it now
			"refusal":           nullable(text),
			"annotations":       nullable(emptyArray),
			"audio":             nullOnly,
			"function_call":     nullOnly,
		},
		"tool": {
			"role": text, "name": nullable(label), "content": nullable(content),
			"tool_call_id": label,
		},
	}

	textPartFields    = map[string]check{"type": text, "text": text}
	refusalPartFields = map[string]check{"type": text, "refusal": text}
	imagePartFields   = map[string]check{"type": text, "image_url": objectOf(imageFields, "url")}
	imageFields       = map[string]check{"url": text, "detail": oneOf("auto", "low", "high")}

	functionType   = oneOf("function")
	toolCallFields = map[string]check{
		"id": label, "type": functionType, "function": objectOf(calledFields, "name", "arguments"),
		"index": integer, // left by a client that assembled a stream
	}
	calledFields = map[string]check{"name": (*Request).calledName, "arguments": (*Request).arguments}

	toolFields       = map[string]check{"type": functionType, "function": objectOf(functionFields, "name")}
	functionFields   = map[string]check{"name": label, "description": nullable(text), "parameters": nullable(object), "strict": nullable(boolean)}
	toolChoiceFields = map[string]check{"type": functionType, "function": objectOf(chosenFields, "name")}
	chosenFields     = map[string]check{"name": label}

	responseFormatFields = map[string]check{
		"type":        oneOf("text", "json_object", "json_schema"),
		"json_schema": nullable(objectOf(schemaFields, "name")),
	}
	schemaFields = map[string]check{"name": label, "description": nullable(text), "strict": nullable(boolean), "schema": nullable(object)}
)

// The checks of a plain value.

// labelMarks are what a name or an id may hold beside letters and digits.
const labelMarks = "_-.:"

// label is a name or an id. A template writes them wherever it wants, so it has
// only what Certify measures; the function names of the API are narrower.
func label(r *Request, raw []byte) *Problem {
	if p := text(r, raw); p != nil {
		return p
	}
	for _, c := range []byte(unquote(raw)) {
		if !isDigit(c) && (c|0x20 < 'a' || c|0x20 > 'z') && strings.IndexByte(labelMarks, c) < 0 {
			return badValue("must have only letters, digits and the marks " + labelMarks)
		}
	}
	return nil
}

func text(_ *Request, raw []byte) *Problem {
	if raw[0] != '"' {
		return badValue("must be a string")
	}
	return nil
}

func boolean(_ *Request, raw []byte) *Problem {
	if raw[0] != 't' && raw[0] != 'f' {
		return badValue("must be true or false")
	}
	return nil
}

func number(_ *Request, raw []byte) *Problem {
	if raw[0] != '-' && !isDigit(raw[0]) {
		return badValue("must be a number")
	}
	return nil
}

func integer(_ *Request, raw []byte) *Problem {
	if !isDigits(bytes.TrimPrefix(raw, []byte("-"))) {
		return badValue("must be an integer, written with digits only")
	}
	return nil
}

func object(_ *Request, raw []byte) *Problem {
	if raw[0] != '{' {
		return badValue("must be an object")
	}
	return nil
}

func emptyArray(_ *Request, raw []byte) *Problem {
	if !isEmptyArray(raw) {
		return badValue("must be empty")
	}
	return nil
}

func nullOnly(_ *Request, raw []byte) *Problem {
	if !isNull(raw) {
		return badValue("is not supported")
	}
	return nil
}

func one(_ *Request, raw []byte) *Problem {
	if string(raw) != "1" {
		return badValue("must be 1: each answer is billed")
	}
	return nil
}

func never(_ *Request, raw []byte) *Problem {
	if string(raw) != "false" {
		return badValue("must be false: the gateway asks no provider to keep content")
	}
	return nil
}

func oneOf(values ...string) check {
	return func(_ *Request, raw []byte) *Problem {
		if raw[0] != '"' || !slices.Contains(values, unquote(raw)) {
			return badValue("must be one of " + strings.Join(values, ", "))
		}
		return nil
	}
}

func nullable(c check) check {
	return func(r *Request, raw []byte) *Problem {
		if isNull(raw) {
			return nil
		}
		return c(r, raw)
	}
}

func objectOf(fields map[string]check, required ...string) check {
	return func(r *Request, raw []byte) *Problem { return readObject(r, raw, fields, required...) }
}

func logitBias(r *Request, raw []byte) *Problem {
	if raw[0] != '{' {
		return badValue("must be an object")
	}
	return walkObject(raw, func(token string, v []byte) *Problem {
		if !isDigits([]byte(token)) {
			return badValue("must have the ids of tokens as names")
		}
		return number(r, v)
	})
}

func arrayOf(c check) check {
	return func(r *Request, raw []byte) *Problem {
		if raw[0] != '[' {
			return badValue("must be an array")
		}
		i, n := skipSpace(raw, 1), 0
		for raw[i] != ']' {
			end := skipValue(raw, i)
			if p := c(r, raw[i:end]); p != nil {
				return under("["+strconv.Itoa(n)+"]", p)
			}
			i, n = nextValue(raw, end), n+1
		}
		return nil
	}
}

// readObject checks every field of an object, and that the required ones are
// there.
func readObject(r *Request, raw []byte, fields map[string]check, required ...string) *Problem {
	if raw[0] != '{' {
		return badValue("must be an object")
	}
	seen := 0
	p := walkObject(raw, func(name string, v []byte) *Problem {
		c, ok := fields[name]
		if !ok {
			return unknownField(name, "")
		}
		if i := slices.Index(required, name); i >= 0 {
			seen |= 1 << i
		}
		if p := c(r, v); p != nil {
			return under(name, p)
		}
		return nil
	})
	if p != nil {
		return p
	}
	for i, name := range required {
		if seen&(1<<i) == 0 {
			return under(name, invalid("missing_required_parameter", "is required"))
		}
	}
	return nil
}

func invalid(code, message string) *Problem {
	return &Problem{Status: http.StatusBadRequest, Type: typeInvalidRequest, Code: code, Message: message}
}

func badValue(message string) *Problem { return invalid("invalid_value", message) }

func unknownField(name, why string) *Problem {
	message := "this field is not supported"
	if why != "" {
		message += ": " + why
	}
	p := invalid("unsupported_parameter", message)
	p.Param = printable(name)
	return p
}

var fieldName = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{0,31}$`)

// printable is a name the client chose, if it looks like a field's. Anything
// else may be content or a key that slipped there.
func printable(name string) string {
	if !fieldName.MatchString(name) {
		return "unknown"
	}
	return name
}

// under puts the name of the enclosing field before the one p names.
func under(parent string, p *Problem) *Problem {
	switch {
	case p.Param == "":
		p.Param = parent
	case p.Param[0] == '[':
		p.Param = parent + p.Param
	default:
		p.Param = parent + "." + p.Param
	}
	return p
}

// Bound is the most a call can use. Input+Output never passes the window once
// spent: see Cost.
type Bound struct{ Input, Output, Window int }

// Bound is the most this request can use on t, or why t does not take it.
func (r *Request) Bound(t catalog.Target) (Bound, *Problem) {
	refuse := func(param, code, message string) (Bound, *Problem) {
		p := invalid(code, message)
		p.Param = param
		return Bound{}, p
	}
	b := Bound{Input: t.Window, Output: t.MaxOutput, Window: t.Window}
	if r.Images {
		if t.Images != catalog.ImagesInWindow {
			// The words claw takes for a model that reads no image.
			return refuse("messages", "unsupported_content", "messages: image_url is only supported by certain models, not by this one")
		}
	} else {
		b.Input = min(b.Input, r.rendered+t.Allowance.Base+r.Items*t.Allowance.PerItem)
	}
	if r.Output > t.MaxOutput {
		return refuse(string(r.capField()), "max_tokens_too_large",
			fmt.Sprintf("%s: this model writes at most %d tokens", r.capField(), t.MaxOutput))
	}
	if r.Output > 0 {
		b.Output = r.Output
	}
	// An effort nobody certified may reason past the cap.
	if r.effort != "" && !slices.Contains(t.Efforts, r.effort) {
		accepts := "no reasoning effort"
		if len(t.Efforts) > 0 {
			accepts = strings.Join(t.Efforts, ", ")
		}
		return refuse("reasoning_effort", "invalid_value", "reasoning_effort: this model accepts "+accepts)
	}
	return b, nil
}

// capField is the field the client wrote its effective cap in.
func (r *Request) capField() catalog.OutputField {
	if string(r.raw(string(catalog.MaxTokens))) == strconv.Itoa(r.Output) {
		return catalog.MaxTokens
	}
	return catalog.MaxCompletionTokens
}

// passed is whether u, when somebody reported it, is outside b.
func (b Bound) passed(u *ledger.Usage) bool {
	return u != nil && (u.Input > b.Input || u.Output > b.Output || u.Input+u.Output > b.Window)
}

// Cost is the highest cost of any usage within b. The cost rises with each
// count, so the highest fills the window with the dearer side first, and the
// input is either all cached or not at all.
func (b Bound) Cost(rates catalog.Rates) ledger.Micros {
	u := catalog.Usage{Input: min(b.Input, b.Window), Output: min(b.Output, b.Window)}
	if rates.Output > max(rates.Input, rates.Cached) {
		u.Input = min(u.Input, b.Window-u.Output)
	} else {
		u.Output = min(u.Output, b.Window-u.Input)
	}
	if rates.Cached > rates.Input {
		u.Cached = u.Input
	}
	return rates.Cost(u)
}

// Body is what the target receives: the fields as received, the target's model
// id, its output cap in its own field, and the usage of a stream always asked
// for. The user stays here: it says to the provider whose call it is.
func (r *Request) Body(t catalog.Target, b Bound) ([]byte, error) {
	if t.Output != catalog.MaxTokens && t.Output != catalog.MaxCompletionTokens {
		return nil, fmt.Errorf("proxy: target %q reads its output cap in an unknown field %q", t.Upstream, t.Output)
	}
	if b.Output < 1 {
		return nil, fmt.Errorf("proxy: output bound %d of target %q is not a cap", b.Output, t.Upstream)
	}
	model, err := json.Marshal(t.Upstream)
	if err != nil {
		return nil, fmt.Errorf("proxy: model id: %w", err)
	}
	out := make([]byte, 0, r.Size+len(model)+128)
	out = append(out, `{"model":`...)
	out = append(out, model...)
	for _, f := range r.top {
		switch f.name {
		case "model", "max_tokens", "max_completion_tokens", "stream_options", "user":
			continue
		}
		out = append(out, `,"`...)
		out = append(out, f.name...) // a key of topFields, which needs no escape
		out = append(out, `":`...)
		if f.name == "stop" && f.raw[0] == '"' { // Certify measures the list
			out = append(append(append(out, '['), f.raw...), ']')
			continue
		}
		out = append(out, f.raw...)
	}
	out = append(out, `,"`...)
	out = append(out, t.Output...)
	out = append(out, `":`...)
	out = strconv.AppendInt(out, int64(b.Output), 10)
	if r.Stream {
		out = append(out, `,"stream_options":{"include_usage":true}`...)
	}
	return append(out, '}'), nil
}

// normalizedLen is the length of b, or of its NFC form when that is longer: a
// few characters are written with up to three times their bytes.
func normalizedLen(b []byte) int {
	if norm.NFC.IsNormal(b) {
		return len(b)
	}
	n := 0
	var it norm.Iter
	for it.Init(norm.NFC, b); !it.Done(); {
		n += len(it.Next())
	}
	return max(len(b), n)
}

// rewriteGrowth bounds what writing a JSON text again can add to it: spacing
// around its marks, and an exponent written out (1e15 is 1000000000000000.0
// in Python).
func rewriteGrowth(b []byte) int {
	n := 0
	for i := 0; i < len(b); {
		switch c := b[i]; {
		case c == '"':
			i = skipString(b, i)
		case strings.IndexByte("{}[],:", c) >= 0:
			n += markGrowth
			i++
		case isDigit(c):
			start := i
			for i < len(b) && isNumberByte(b[i]) {
				i++
			}
			n += max(0, writtenInFull(b[start:i])-(i-start))
		default:
			i++
		}
	}
	return n
}

// writtenInFull bounds the length of a number once a runtime writes it again:
// without its exponent for some, whatever its size.
func writtenInFull(number []byte) int {
	e := bytes.IndexAny(number, "eE")
	if e < 0 {
		return len(number)
	}
	exponent, err := strconv.Atoi(strings.TrimLeft(string(number[e+1:]), "+-"))
	if err != nil || exponent > maxExponent {
		exponent = maxExponent
	}
	return max(maxNumber, e+exponent+len("0.0"))
}

// The readers below walk JSON that scanner.document accepted.

func walkObject(raw []byte, each func(name string, value []byte) *Problem) *Problem {
	i := skipSpace(raw, 0) + 1
	for i = skipSpace(raw, i); raw[i] != '}'; {
		end := skipString(raw, i)
		name := unquote(raw[i:end])
		i = skipSpace(raw, skipSpace(raw, end)+1) // past the colon
		end = skipValue(raw, i)
		if p := each(name, raw[i:end]); p != nil {
			return p
		}
		i = nextValue(raw, end)
	}
	return nil
}

// nextValue goes from the end of a value to the next one, or to the bracket
// that closes them.
func nextValue(b []byte, i int) int {
	if i = skipSpace(b, i); b[i] == ',' {
		i = skipSpace(b, i+1)
	}
	return i
}

func skipSpace(b []byte, i int) int {
	for i < len(b) && (b[i] == ' ' || b[i] == '\n' || b[i] == '\r' || b[i] == '\t') {
		i++
	}
	return i
}

// skipString goes past the string that opens at i, or to the end of b when it
// never closes, as in arguments that are not JSON.
func skipString(b []byte, i int) int {
	for i++; i < len(b); i++ {
		switch b[i] {
		case '\\':
			i++
		case '"':
			return i + 1
		}
	}
	return len(b)
}

func skipValue(b []byte, i int) int {
	for depth := 0; i < len(b); {
		switch b[i] {
		case '"':
			i = skipString(b, i)
		case '{', '[':
			depth++
			i++
			continue
		case '}', ']':
			depth--
			i++
		case ',', ':', ' ', '\n', '\r', '\t':
			i++
			continue
		default: // a number or a word
			for i < len(b) && strings.IndexByte(",:]} \n\r\t", b[i]) < 0 {
				i++
			}
		}
		if depth == 0 {
			return i
		}
	}
	return i
}

func unquote(raw []byte) string {
	if bytes.IndexByte(raw, '\\') < 0 {
		return string(raw[1 : len(raw)-1])
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		panic("proxy: a string the scanner accepted does not decode") // never the content
	}
	return s
}

func isNull(raw []byte) bool       { return raw[0] == 'n' }
func isEmptyArray(raw []byte) bool { return raw[0] == '[' && raw[skipSpace(raw, 1)] == ']' }
func isDigit(c byte) bool          { return c >= '0' && c <= '9' }
func isNumberByte(c byte) bool {
	return isDigit(c) || c == '.' || c == 'e' || c == 'E' || c == '+' || c == '-'
}

func isDigits(b []byte) bool {
	for _, c := range b {
		if !isDigit(c) {
			return false
		}
	}
	return len(b) > 0
}

// scanner checks that a body is one JSON object that every decoder reads the
// same way.
type scanner struct {
	b     []byte
	i     int
	depth int
	// names are those of the objects being read, the innermost last.
	names []seenName
}

// seenName is where a name starts, and its hash: a copy of the names would
// take far more than the request.
type seenName struct {
	hash uint64
	at   int
}

var nameSeed = maphash.MakeSeed()

// name is the name that starts at i, without its escapes.
func (s *scanner) name(i int) []byte {
	raw := s.b[i:skipString(s.b, i)]
	if bytes.IndexByte(raw, '\\') < 0 {
		return raw[1 : len(raw)-1]
	}
	return []byte(unquote(raw))
}

// repeated is where a name comes again among those of one object, or -1. Two
// names of the same hash are all but surely the same, so it reads few again.
func (s *scanner) repeated(names []seenName) int {
	slices.SortStableFunc(names, func(a, b seenName) int { return cmp.Compare(a.hash, b.hash) })
	for i, a := range names {
		for _, b := range names[i+1:] {
			if a.hash != b.hash {
				break
			}
			if bytes.Equal(s.name(a.at), s.name(b.at)) {
				return b.at
			}
		}
	}
	return -1
}

func (s *scanner) errorf(what string) error {
	return fmt.Errorf("the body %s at byte %d", what, s.i)
}

func (s *scanner) document() error {
	if !utf8.Valid(s.b) {
		return errors.New("the body is not valid UTF-8")
	}
	s.space()
	if s.peek() != '{' {
		return errors.New("the body must be one JSON object")
	}
	if err := s.value(); err != nil {
		return err
	}
	if s.space(); s.i < len(s.b) {
		return s.errorf("has something after its JSON object")
	}
	return nil
}

func (s *scanner) space() { s.i = skipSpace(s.b, s.i) }

// peek is the next byte, or 0 at the end, which starts nothing in JSON.
func (s *scanner) peek() byte {
	if s.i < len(s.b) {
		return s.b[s.i]
	}
	return 0
}

func (s *scanner) value() error {
	switch c := s.peek(); {
	case c == '"':
		return s.text()
	case c == '{', c == '[':
		if s.depth++; s.depth > maxNesting {
			return s.errorf(fmt.Sprintf("is nested more than %d deep", maxNesting))
		}
		read := s.array
		if c == '{' {
			read = s.object
		}
		s.i++
		err := read()
		s.depth--
		return err
	case c == '-', isDigit(c):
		return s.number()
	}
	for _, word := range []string{"true", "false", "null"} {
		if bytes.HasPrefix(s.b[s.i:], []byte(word)) {
			s.i += len(word)
			return nil
		}
	}
	return s.errorf("is not valid JSON")
}

func (s *scanner) array() error {
	if s.space(); s.peek() == ']' {
		s.i++
		return nil
	}
	for {
		s.space()
		if err := s.value(); err != nil {
			return err
		}
		if done, err := s.after(']'); done || err != nil {
			return err
		}
	}
}

// after reads what follows a member: a comma, or the end of the container.
func (s *scanner) after(closing byte) (bool, error) {
	s.space()
	switch s.peek() {
	case ',':
		s.i++
		return false, nil
	case closing:
		s.i++
		return true, nil
	}
	return false, s.errorf("is not valid JSON")
}

func (s *scanner) object() error {
	if s.space(); s.peek() == '}' {
		s.i++
		return nil
	}
	first := len(s.names)
	defer func() { s.names = s.names[:first] }()
	for {
		s.space()
		start := s.i
		if s.peek() != '"' {
			return s.errorf("is not valid JSON")
		}
		if err := s.text(); err != nil {
			return err
		}
		if len(s.names) == maxNames {
			return s.errorf(fmt.Sprintf("has more than %d names in one object", maxNames))
		}
		s.names = append(s.names, seenName{maphash.Bytes(nameSeed, s.name(start)), start})
		if s.space(); s.peek() != ':' {
			return s.errorf("is not valid JSON")
		}
		s.i++
		s.space()
		if err := s.value(); err != nil {
			return err
		}
		done, err := s.after('}')
		if err != nil {
			return err
		}
		if done {
			if at := s.repeated(s.names[first:]); at >= 0 {
				s.i = at
				return s.errorf("has the same key twice in one object, the second")
			}
			return nil
		}
	}
}

func (s *scanner) text() error {
	for s.i++; s.i < len(s.b); s.i++ {
		switch c := s.b[s.i]; {
		case c == '"':
			s.i++
			return nil
		case c < ' ':
			return s.errorf("has a control character in a string")
		case c == '\\':
			if err := s.escape(); err != nil {
				return err
			}
		}
	}
	return s.errorf("ends inside a string")
}

// escape reads an escape and stops on its last byte.
func (s *scanner) escape() error {
	s.i++
	if c := s.peek(); c != 'u' {
		if c == 0 || strings.IndexByte(`"\/bfnrt`, c) < 0 {
			return s.errorf("has an unknown escape")
		}
		return nil
	}
	u, ok := s.hex(s.i + 1)
	if !ok {
		return s.errorf("has an unknown escape")
	}
	s.i += 4
	if u < 0xD800 || u > 0xDFFF {
		return nil
	}
	if u < 0xDC00 && bytes.HasPrefix(s.b[s.i+1:], []byte(`\u`)) {
		if low, ok := s.hex(s.i + 3); ok && low >= 0xDC00 && low <= 0xDFFF {
			s.i += 6
			return nil
		}
	}
	return s.errorf("has half of a surrogate pair")
}

func (s *scanner) hex(at int) (uint64, bool) {
	if at+4 > len(s.b) {
		return 0, false
	}
	u := uint64(0)
	for _, c := range s.b[at : at+4] {
		switch {
		case isDigit(c):
			u = u<<4 | uint64(c-'0')
		case c|0x20 >= 'a' && c|0x20 <= 'f':
			u = u<<4 | uint64(c|0x20-'a'+10)
		default:
			return 0, false
		}
	}
	return u, true
}

// number reads a number that fits a float64: decoders make an error, an
// infinity or a large integer of any other.
func (s *scanner) number() error {
	start := s.i
	if s.peek() == '-' {
		s.i++
	}
	if s.peek() == '0' {
		s.i++
	} else if !s.digits() {
		return s.errorf("is not valid JSON")
	}
	if s.peek() == '.' {
		if s.i++; !s.digits() {
			return s.errorf("is not valid JSON")
		}
	}
	if s.peek()|0x20 == 'e' {
		if s.i++; s.peek() == '+' || s.peek() == '-' {
			s.i++
		}
		if !s.digits() {
			return s.errorf("is not valid JSON")
		}
	}
	if _, err := strconv.ParseFloat(string(s.b[start:s.i]), 64); err != nil {
		s.i = start
		return s.errorf("has a number out of range")
	}
	return nil
}

func (s *scanner) digits() bool {
	start := s.i
	for isDigit(s.peek()) {
		s.i++
	}
	return s.i > start
}
