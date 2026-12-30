package fakeprovider

import (
	"encoding/json"
	"fmt"
	"net/http"
	"time"
	"unicode/utf8"
)

// complete generates the answer, sends it and bills it.
func (s *Server) complete(w http.ResponseWriter, r *http.Request, call Call, input int, reply Reply) {
	finish := "stop"
	if len(reply.Tools) > 0 {
		finish = "tool_calls"
	}
	pieces, whole := split(reply, s.limit(call, input), s.opt.BytesPerToken)
	if !whole {
		finish = "length"
	}
	bill := Bill{N: call.N, Model: call.Model, Used: Usage{Input: input}}
	defer func() { s.bill(bill) }()
	if call.Stream {
		s.stream(w, r, call, reply, pieces, finish, &bill)
		return
	}

	for name, v := range reply.Header {
		w.Header().Set(name, v)
	}
	message := map[string]any{"role": "assistant", "content": nil}
	var text string
	var tools []map[string]any
	size := 0
	for _, p := range pieces {
		size += p.size
		switch {
		case p.tool < 0:
			text += p.bytes
			message["content"] = text
		case p.first:
			tools = append(tools, toolDelta(reply.Tools[p.tool], p))
		default:
			f := tools[len(tools)-1]["function"].(map[string]any)
			f["arguments"] = f["arguments"].(string) + p.bytes
		}
	}
	if tools != nil {
		message["tool_calls"] = tools
	}
	bill.Used.Output = s.tokens(size)
	answer := map[string]any{
		"id": id(call), "object": "chat.completion", "created": time.Now().Unix(), "model": call.Model,
		"choices": []any{map[string]any{"index": 0, "message": message, "finish_reason": finish}},
	}
	if !reply.NoUsage {
		answer["usage"] = bill.report(reply)
	}
	if !pause(r, reply.Every) {
		return
	}
	w.Header().Set("Content-Type", "application/json")
	bill.Completed = json.NewEncoder(w).Encode(answer) == nil
}

// stream sends one frame per piece. Only what was generated before the end is
// billed: the pieces sent, or all of them.
func (s *Server) stream(w http.ResponseWriter, r *http.Request, call Call, reply Reply, pieces []piece, finish string, bill *Bill) {
	for name, v := range reply.Header {
		w.Header().Set(name, v)
	}
	w.Header().Set("Content-Type", "text/event-stream")
	flusher := w.(http.Flusher) // net/http's own writer
	send := func(data string) bool {
		_, err := fmt.Fprintf(w, "data: %s\n\n", data)
		flusher.Flush()
		return err == nil && r.Context().Err() == nil
	}
	frame := func(delta map[string]any, finish any) string {
		f := map[string]any{
			"id": id(call), "object": "chat.completion.chunk", "created": time.Now().Unix(), "model": call.Model,
			"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}},
		}
		if reply.RunningUsage && !reply.NoUsage {
			f["usage"] = bill.report(reply)
		}
		return encode(f)
	}

	size := 0
	for i, p := range pieces {
		if !pause(r, reply.Every) {
			return
		}
		if reply.Break != nil && i >= reply.Break.After {
			break
		}
		size += p.size
		bill.Used.Output = s.tokens(size)
		delta := map[string]any{"content": p.bytes}
		if p.tool >= 0 {
			delta = map[string]any{"tool_calls": []any{toolDelta(reply.Tools[p.tool], p)}}
		}
		if i == 0 {
			delta["role"] = "assistant"
		}
		if !send(frame(delta, nil)) {
			return
		}
	}
	if b := reply.Break; b != nil {
		if b.Frame != "" {
			send(b.Frame)
			return
		}
		if b.Inside {
			whole := "data: " + frame(map[string]any{"content": "lost"}, nil)
			_, _ = w.Write([]byte(whole[:len(whole)/2]))
			flusher.Flush()
		}
		panic(http.ErrAbortHandler) // net/http drops the connection, silently
	}
	if !send(frame(map[string]any{}, finish)) {
		return
	}
	if call.StreamUsage && !reply.NoUsage {
		if !send(encode(map[string]any{
			"id": id(call), "object": "chat.completion.chunk", "created": time.Now().Unix(), "model": call.Model,
			"choices": []any{}, "usage": bill.report(reply),
		})) {
			return
		}
	}
	bill.Completed = send("[DONE]")
}

// report is the usage block the client receives, kept on the bill.
func (b *Bill) report(reply Reply) map[string]any {
	u := b.Used
	if reply.Usage != nil {
		u = *reply.Usage
	}
	b.Reported = &u
	return map[string]any{
		"prompt_tokens": u.Input, "completion_tokens": u.Output, "total_tokens": u.Input + u.Output,
		"prompt_tokens_details": map[string]any{"cached_tokens": u.Cached},
	}
}

// piece is what one chunk carries: text when tool is -1, else a part of the
// arguments of that tool, with its id and name when first. size is what the
// model generated of it: the id is the server's.
type piece struct {
	tool  int
	first bool
	bytes string
	size  int
}

// split cuts an answer into chunks, tokens at most when it is not negative,
// and says whether all of it fits.
func split(reply Reply, tokens, bytesPerToken int) (pieces []piece, whole bool) {
	left := -1
	if tokens >= 0 {
		left = tokens * bytesPerToken
	}
	size := reply.Chunk
	if size <= 0 {
		size = 16
	}
	whole = true
	add := func(tool int, s string) {
		if left >= 0 && len(s) > left {
			s, whole = s[:boundary(s, left)], false
		}
		if left >= 0 {
			left -= len(s)
		}
		for first := true; s != "" || first && tool >= 0; first = false {
			n := len(s)
			if n > size {
				n = boundary(s, size)
				if n == 0 { // a character longer than a chunk
					_, n = utf8.DecodeRuneInString(s)
				}
			}
			pieces = append(pieces, piece{tool: tool, first: first, bytes: s[:n], size: n})
			s = s[n:]
		}
	}
	if reply.Text != "" {
		add(-1, reply.Text)
	}
	for i, tool := range reply.Tools {
		if !whole {
			break
		}
		// A cap that comes inside the name leaves no call.
		if left >= 0 && len(tool.Name) > left {
			return pieces, false
		}
		if left >= 0 {
			left -= len(tool.Name)
		}
		start := len(pieces)
		add(i, tool.Arguments)
		pieces[start].size += len(tool.Name)
	}
	return pieces, whole
}

// boundary is the longest cut of s, n bytes at most, that splits no character.
func boundary(s string, n int) int {
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return n
}

func toolDelta(tool Tool, p piece) map[string]any {
	function := map[string]any{"arguments": p.bytes}
	delta := map[string]any{"index": p.tool, "function": function}
	if p.first {
		function["name"] = tool.Name
		delta["id"], delta["type"] = tool.ID, "function"
	}
	return delta
}

// pause waits, and says whether the client is still there.
func pause(r *http.Request, d time.Duration) bool {
	if d <= 0 {
		return r.Context().Err() == nil
	}
	select {
	case <-time.After(d):
		return true
	case <-r.Context().Done():
		return false
	}
}

func id(call Call) string { return fmt.Sprintf("chatcmpl-fake-%d", call.N) }

func encode(v map[string]any) string {
	b, err := json.Marshal(v)
	if err != nil { // strings and numbers always marshal
		panic("fakeprovider: " + err.Error())
	}
	return string(b)
}
