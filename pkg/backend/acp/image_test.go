package acp

import (
	"bytes"
	"compress/zlib"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"hash/crc32"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"net"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
	"github.com/iterion-cloud/iterion/pkg/errtrack"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

// imageFormats are the inline formats validInlineImage admits.
var imageFormats = []string{"png", "jpeg", "gif", "webp"}

// webpPixels are lossless 1x1 WebP files, one black and one white pixel: the
// standard library encodes no WebP.
var webpPixels = [2]string{
	"UklGRhoAAABXRUJQVlA4TA4AAAAvAAAAAAcQEf0PRET/Aw==",
	"UklGRh4AAABXRUJQVlA4TBEAAAAvAAAAAAfQ//73v/+BiOh/AAA=",
}

// Synthetic, distinct pixels make omissions and attachment swaps observable.
// Both images use format, sent as image/<format>.
func imageRequest(t *testing.T, model, format string) (api.CreateMessageRequest, [2]string) {
	t.Helper()
	var raw [2][]byte
	for i := range raw {
		pixel := image.NewGray(image.Rect(0, 0, 1, 1))
		pixel.SetGray(0, 0, color.Gray{Y: uint8(i * 255)})
		var buf bytes.Buffer
		var err error
		switch format {
		case "png":
			err = png.Encode(&buf, pixel)
		case "jpeg":
			err = jpeg.Encode(&buf, pixel, nil)
		case "gif":
			err = gif.Encode(&buf, pixel, nil)
		case "webp":
			var webp []byte
			webp, err = base64.StdEncoding.DecodeString(webpPixels[i])
			buf.Write(webp)
		default:
			t.Fatalf("no fixture for %s", format)
		}
		if err != nil {
			t.Fatal(err)
		}
		raw[i] = buf.Bytes()
	}
	return imageRequestFrom(model, format, raw)
}

// imageRequestFrom attaches raw[0] to the user's message and raw[1] to a
// tool result, both as image/<format>, and returns their base64 data.
func imageRequestFrom(model, format string, raw [2][]byte) (api.CreateMessageRequest, [2]string) {
	var data [2]string
	var blocks [2]api.ContentBlock
	for i := range raw {
		data[i] = base64.StdEncoding.EncodeToString(raw[i])
		blocks[i] = api.ContentBlock{Type: "image", Source: &api.ImageSource{Type: "base64", MediaType: "image/" + format, Data: data[i]}}
	}
	return api.CreateMessageRequest{Model: model, Messages: []api.Message{
		{Role: "user", Content: []api.ContentBlock{{Type: "text", Text: "compare"}, blocks[0]}},
		{Role: "assistant", Content: []api.ContentBlock{{Type: "tool_use", Name: "capture", ID: "shot"}}},
		{Role: "user", Content: []api.ContentBlock{{Type: "tool_result", ToolUseID: "shot", Content: []api.ContentBlock{
			{Type: "text", Text: "capture result"}, blocks[1],
		}}}},
	}}, data
}

func checkImageDecision(t *testing.T, p TurnProvider, req api.CreateMessageRequest, ctx context.Context) {
	t.Helper()
	before, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	ch, err := p.StreamResponse(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	var text string
	for event := range ch {
		text += event.Delta.Text
	}
	if text != "done" {
		t.Error("missing final text")
	}
	if after, err := json.Marshal(req); err != nil || !bytes.Equal(before, after) {
		t.Error("image submission changed the original history")
	}
}

func TestTurnImageNegotiation(t *testing.T) {
	for _, tc := range []struct {
		name, prompt, format string
	}{
		{"advertised", `{"image":{}}`, "png"},
		{"advertised_jpeg", `{"image":{}}`, "jpeg"},
		{"advertised_gif", `{"image":{}}`, "gif"},
		{"advertised_webp", `{"image":{}}`, "webp"},
		{"missing", `{}`, "png"},
		{"null", `{"image":null}`, "png"},
		{"wrong_shape", `{"image":true}`, "png"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := testContext(t)
			advertised := strings.HasPrefix(tc.name, "advertised")
			req, data := imageRequest(t, probeModel, tc.format)
			client, peer := net.Pipe()
			var sessions, prompts atomic.Int32
			submitted := make(chan json.RawMessage, 1)
			ready := make(chan *Conn, 1)
			s := NewConn(peer, ConnOptions{Request: func(ctx context.Context, method string, params json.RawMessage) (any, *RPCError) {
				switch method {
				case "initialize":
					return json.RawMessage(`{"protocolVersion":2,"info":{"name":"fixture","version":"1"},"capabilities":{"session":{"title":{},"systemPrompt":{},"prompt":` + tc.prompt + `}}}`), nil
				case "session/new":
					sessions.Add(1)
				case "session/set_title":
					return map[string]string{"title": "Iterion"}, nil
				case "session/prompt":
					prompts.Add(1)
					submitted <- params
					server := <-ready
					_ = update(ctx, server, `{"sessionUpdate":"state_update","state":"running","background":[]}`)
					_ = update(ctx, server, `{"sessionUpdate":"user_message","messageId":"u","content":[]}`)
					_ = update(ctx, server, `{"sessionUpdate":"agent_message_chunk","messageId":"a","content":{"type":"text","text":"{\"text\":\"done\"}"}}`)
					_ = update(ctx, server, probeIdle("end_turn"))
					return map[string]string{"messageId": "u"}, nil
				case "session/close":
					return struct{}{}, nil
				}
				return baseHandler(ctx, method, params)
			}})
			ready <- s
			defer s.Close()
			p := TurnProvider{Agent: Implementation{Name: "fixture", Version: "1"}, Model: probeModel, Open: func(context.Context, Limits) (TurnLaunch, error) {
				return TurnLaunch{Stream: client, Cwd: t.TempDir(), Report: func() (Receipt, error) {
					return Receipt{Model: probeModel, Input: 10, Output: 3}, nil
				}}, nil
			}}
			if !advertised {
				_, err := p.StreamResponse(ctx, req)
				var refusal *delegate.ErrCapabilityUnsupported
				if !errors.As(err, &refusal) || refusal.Capability != "session.prompt.image" || sessions.Load() != 0 || prompts.Load() != 0 {
					t.Errorf("expected pre-session image refusal, got %v sessions=%d prompts=%d", err, sessions.Load(), prompts.Load())
				}
				return
			}
			checkImageDecision(t, p, req, ctx)
			if sessions.Load() != 1 || prompts.Load() != 1 {
				t.Fatal("expected a single session and prompt")
			}
			raw := <-submitted
			checkImagePromptSchema(t, raw)
			var params struct {
				Prompt []struct{ Type, Text, MIMEType, Data string }
			}
			if err := json.Unmarshal(raw, &params); err != nil || len(params.Prompt) != 3 || params.Prompt[0].Type != "text" {
				t.Fatal("expected one text block followed by two native images")
			}
			text := params.Prompt[0].Text
			for i, want := range data {
				b := params.Prompt[i+1]
				if b.Type != "image" || b.MIMEType != "image/"+tc.format || b.Data != want || strings.Contains(text, want) {
					t.Errorf("attachment %d missing, swapped, or present in text", i+1)
				}
			}
			var input struct{ Messages []api.Message }
			if err := json.Unmarshal([]byte(text), &input); err != nil || len(input.Messages) != 3 || len(input.Messages[0].Content) != 2 || len(input.Messages[2].Content) != 1 {
				t.Fatal("malformed history")
			}
			user, result := input.Messages[0].Content[1], input.Messages[2].Content[0]
			if user.Type != "image_reference" || user.ID != "1" || result.ToolUseID != "shot" || len(result.Content) != 2 || result.Content[0].Text != "capture result" || result.Content[1].Type != "image_reference" || result.Content[1].ID != "2" {
				t.Error("lost image reference or tool-result linkage")
			}
		})
	}
}

func checkImagePromptSchema(t *testing.T, raw []byte) {
	t.Helper()
	f, err := os.Open("testdata/schema-v2.json")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	doc, err := jsonschema.UnmarshalJSON(f)
	if err != nil {
		t.Fatal(err)
	}
	compiler := jsonschema.NewCompiler()
	const uri = "https://fixture.invalid/acp-v2"
	if err := compiler.AddResource(uri, doc); err != nil {
		t.Fatal(err)
	}
	schema, err := compiler.Compile(uri + "#/$defs/PromptRequest")
	if err != nil {
		t.Fatal(err)
	}
	value, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	if err := schema.Validate(value); err != nil {
		t.Fatal(err)
	}
}

func TestTurnImageRefusedBeforeOpen(t *testing.T) {
	var launched atomic.Int32
	p := TurnProvider{Agent: Implementation{Name: "fixture", Version: "1"}, Model: probeModel, Open: func(context.Context, Limits) (TurnLaunch, error) {
		launched.Add(1)
		return TurnLaunch{}, errors.New("launched for unsupported media")
	}}
	req, data := imageRequest(t, probeModel, "png")
	raw, err := base64.StdEncoding.DecodeString(data[1])
	if err != nil {
		t.Fatal(err)
	}
	idat := bytes.Index(raw, []byte("IDAT")) - 4
	truncated := base64.StdEncoding.EncodeToString(raw[:idat])
	// IEND, then the image data a decoder never reaches.
	ended := base64.StdEncoding.EncodeToString(append(append(slices.Clone(raw[:idat]), raw[len(raw)-12:]...), raw[idat:]...))
	for name, src := range map[string]*api.ImageSource{
		"missing":          nil,
		"url":              {Type: "url", URL: "https://fixture.invalid/image"},
		"mixed":            {Type: "base64", MediaType: "image/png", Data: data[1], URL: "https://fixture.invalid/image"},
		"unsupported":      {Type: "base64", MediaType: "image/svg+xml", Data: data[1]},
		"mismatch":         {Type: "base64", MediaType: "image/jpeg", Data: data[1]},
		"bad_tail":         {Type: "base64", MediaType: "image/png", Data: data[1] + "!"},
		"bad_header":       {Type: "base64", MediaType: "image/png", Data: "YWJj"},
		"truncated_png":    {Type: "base64", MediaType: "image/png", Data: truncated},
		"iend_before_idat": {Type: "base64", MediaType: "image/png", Data: ended},
		"crlf":             {Type: "base64", MediaType: "image/png", Data: data[1][:8] + "\r\n" + data[1][8:]},
		"cr":               {Type: "base64", MediaType: "image/png", Data: data[1][:8] + "\r" + data[1][8:]},
		"lf":               {Type: "base64", MediaType: "image/png", Data: data[1][:8] + "\n" + data[1][8:]},
	} {
		t.Run(name, func(t *testing.T) {
			launched.Store(0)
			req.Messages[2].Content[0].Content[1].Source = src
			_, err := p.StreamResponse(t.Context(), req)
			var refusal *delegate.ErrCapabilityUnsupported
			if !errors.As(err, &refusal) || refusal.Backend != "acp" || launched.Load() != 0 || strings.Contains(err.Error(), "fixture.invalid") || strings.Contains(err.Error(), data[1]) {
				t.Errorf("expected redacted typed refusal before launch, got %T after %d launches", err, launched.Load())
			}
		})
	}
}

// Each pinned profile admits only the formats its CLI forwards unchanged and
// refuses another before provisioning anything.
func TestPinnedImageFormats(t *testing.T) {
	errProvisioned := errors.New("provisioned")
	for _, tc := range []struct {
		name     string
		provider func(Provision) TurnProvider
		refused  []string
	}{
		{"claude", ClaudeProvider, nil},
		{"codex", CodexProvider, []string{"gif"}},
	} {
		for _, format := range imageFormats {
			t.Run(tc.name+"/"+format, func(t *testing.T) {
				var provisioned atomic.Int32
				p := tc.provider(func(context.Context, Pair, Limits) (Sandbox, error) {
					provisioned.Add(1)
					return Sandbox{}, errProvisioned
				})
				req, data := imageRequest(t, p.Model, format)
				_, err := p.StreamResponse(t.Context(), req)
				if !slices.Contains(tc.refused, format) {
					if !errors.Is(err, errProvisioned) || provisioned.Load() != 1 {
						t.Errorf("expected the launch to proceed, got %v after %d provisions", err, provisioned.Load())
					}
					return
				}
				var refusal *delegate.ErrCapabilityUnsupported
				if !errors.As(err, &refusal) || refusal.Capability != "image/"+format+" attachment forwarded unchanged" || provisioned.Load() != 0 || strings.Contains(err.Error(), data[0]) {
					t.Errorf("expected a typed refusal before provisioning, got %T after %d provisions", err, provisioned.Load())
				}
			})
		}
	}
}

// exactPNG is a w-pixel-wide uncompressed PNG of one gray level, padded by a
// tEXt chunk to exactly size bytes: the pixel count stays put while the size
// crosses a byte threshold.
func exactPNG(t *testing.T, gray uint8, size int) []byte {
	t.Helper()
	const w = 300
	h := (size - 1024) / (1 + 3*w)
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for i := range img.Pix {
		img.Pix[i] = gray
		if i%4 == 3 {
			img.Pix[i] = 255
		}
	}
	var buf bytes.Buffer
	if err := (&png.Encoder{CompressionLevel: png.NoCompression}).Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	encoded := buf.Bytes()
	pad := size - len(encoded) - 12
	if pad < 5 || !bytes.HasSuffix(encoded, []byte("IEND\xaeB`\x82")) {
		t.Fatalf("cannot pad a %d-byte PNG to %d bytes", len(encoded), size)
	}
	text := append([]byte("tEXtpad\x00"), bytes.Repeat([]byte("x"), pad-4)...)
	var chunk bytes.Buffer
	_ = binary.Write(&chunk, binary.BigEndian, uint32(pad))
	chunk.Write(text)
	_ = binary.Write(&chunk, binary.BigEndian, crc32.ChecksumIEEE(text))
	out := append(append(slices.Clone(encoded[:len(encoded)-12]), chunk.Bytes()...), encoded[len(encoded)-12:]...)
	if len(out) != size {
		t.Fatalf("padded PNG is %d bytes, want %d", len(out), size)
	}
	return out
}

// exactGIF is a two-frame animated GIF of w x h pixels, padded by comment
// extensions after its screen descriptor to exactly size bytes when size is
// positive.
func exactGIF(t *testing.T, w, h, size int, phase int) []byte {
	t.Helper()
	anim := &gif.GIF{}
	for f := range 2 {
		frame := image.NewPaletted(image.Rect(0, 0, w, h), color.Palette{color.Black, color.White})
		for x := range w {
			frame.SetColorIndex(x, (x+f+phase)%h, 1)
		}
		anim.Image, anim.Delay = append(anim.Image, frame), append(anim.Delay, 50)
	}
	var buf bytes.Buffer
	if err := gif.EncodeAll(&buf, anim); err != nil {
		t.Fatal(err)
	}
	raw := buf.Bytes()
	if size <= 0 {
		return raw
	}
	pos := 13
	if raw[10]&0x80 != 0 {
		pos += 3 << (raw[10]&7 + 1)
	}
	// A comment extension carrying q bytes takes 3+q+ceil(q/255) bytes; a
	// length it skips is reached with one more, empty, extension.
	comment := func(q int) []byte {
		ext := []byte{0x21, 0xfe}
		for left := q; left > 0; left -= min(255, left) {
			ext = append(append(ext, byte(min(255, left))), bytes.Repeat([]byte("c"), min(255, left))...)
		}
		return append(ext, 0)
	}
	need := size - len(raw)
	var pad []byte
	for _, extra := range []int{0, 3} {
		for q := max(0, need-extra-3-need/255-1); q <= need && pad == nil; q++ {
			if 3+q+(q+254)/255 == need-extra {
				pad = comment(q)
				if extra != 0 {
					pad = append(pad, comment(0)...)
				}
			}
		}
	}
	out := append(append(slices.Clone(raw[:pos]), pad...), raw[pos:]...)
	if len(out) != size {
		t.Fatalf("padded GIF is %d bytes, want %d", len(out), size)
	}
	return out
}

// pngChunk frames one PNG chunk.
func pngChunk(kind string, data []byte) []byte {
	var out bytes.Buffer
	_ = binary.Write(&out, binary.BigEndian, uint32(len(data)))
	out.WriteString(kind)
	out.Write(data)
	_ = binary.Write(&out, binary.BigEndian, crc32.ChecksumIEEE(append([]byte(kind), data...)))
	return out.Bytes()
}

// apngFixture is a two-frame gray APNG of w x h pixels, one white pixel per
// row moving between frames. With a positive size its frames are stored
// uncompressed, w*h close to size/2 is the caller's to pick, and a tEXt
// chunk pads it to exactly size bytes.
func apngFixture(t *testing.T, w, h, size, phase int) []byte {
	t.Helper()
	level := zlib.BestCompression
	if size > 0 {
		level = zlib.NoCompression
	}
	frame := func(f int) []byte {
		var raw, out bytes.Buffer
		row := make([]byte, 1+w)
		for y := range h {
			clear(row)
			row[1+(y*w/h+f+phase)%w] = 255
			raw.Write(row)
		}
		z, _ := zlib.NewWriterLevel(&out, level)
		_, _ = z.Write(raw.Bytes())
		_ = z.Close()
		return out.Bytes()
	}
	be := func(vs ...uint32) []byte {
		var b bytes.Buffer
		for _, v := range vs {
			_ = binary.Write(&b, binary.BigEndian, v)
		}
		return b.Bytes()
	}
	control := func(seq uint32) []byte {
		return append(be(seq, uint32(w), uint32(h), 0, 0), 0, 1, 0, 2, 0, 0)
	}
	out := append([]byte("\x89PNG\r\n\x1a\n"), pngChunk("IHDR", append(be(uint32(w), uint32(h)), 8, 0, 0, 0, 0))...)
	out = append(out, pngChunk("acTL", be(2, 0))...)
	out = append(out, pngChunk("fcTL", control(0))...)
	out = append(out, pngChunk("IDAT", frame(0))...)
	out = append(out, pngChunk("fcTL", control(1))...)
	out = append(out, pngChunk("fdAT", append(be(2), frame(1)...))...)
	end := pngChunk("IEND", nil)
	if size > 0 {
		pad := size - len(out) - len(end) - 12
		if pad < 5 {
			t.Fatalf("cannot pad a %d-byte APNG to %d bytes", len(out)+len(end), size)
		}
		out = append(out, pngChunk("tEXt", append([]byte("pad\x00"), bytes.Repeat([]byte("x"), pad-4)...))...)
	}
	out = append(out, end...)
	if size > 0 && len(out) != size {
		t.Fatalf("APNG is %d bytes, want %d", len(out), size)
	}
	return out
}

// solidVP8L is a lossless VP8L chunk of a w x h image of one opaque gray
// level. Five single-symbol prefix codes make every pixel cost zero bits,
// so the chunk stays a few bytes whatever its size.
func solidVP8L(w, h int, gray uint32) []byte {
	var out []byte
	var acc uint64
	var n uint
	put := func(v uint32, bits uint) {
		acc |= uint64(v) << n
		for n += bits; n >= 8; n -= 8 {
			out = append(out, byte(acc))
			acc >>= 8
		}
	}
	put(0x2f, 8)
	put(uint32(w-1), 14)
	put(uint32(h-1), 14)
	put(0, 4) // no alpha, version 0
	put(0, 3) // no transform, no color cache, no meta prefix codes
	for _, symbol := range []uint32{gray, gray, gray, 255} {
		put(1, 1) // simple code
		put(0, 1) // one symbol
		put(1, 1) // eight-bit symbol
		put(symbol, 8)
	}
	put(1, 1)
	put(0, 2) // distance: one one-bit symbol...
	put(0, 1) // ...zero
	if n > 0 {
		out = append(out, byte(acc))
	}
	return riffChunk("VP8L", out)
}

func riffChunk(kind string, data []byte) []byte {
	out := append([]byte(kind), byte(len(data)), byte(len(data)>>8), byte(len(data)>>16), byte(len(data)>>24))
	out = append(out, data...)
	if len(data)%2 == 1 {
		out = append(out, 0)
	}
	return out
}

// animatedWebP is a two-frame animated WebP of w x h pixels whose frames are
// solid black and white, in phase order. With a positive size an XMP chunk
// pads it to exactly size bytes, which RIFF keeps even.
func animatedWebP(t *testing.T, w, h, size, phase int) []byte {
	t.Helper()
	le24 := func(v int) []byte { return []byte{byte(v), byte(v >> 8), byte(v >> 16)} }
	flags := byte(0x02)
	if size > 0 {
		flags |= 0x04
	}
	body := []byte("WEBP")
	body = append(body, riffChunk("VP8X", append(append([]byte{flags, 0, 0, 0}, le24(w-1)...), le24(h-1)...))...)
	body = append(body, riffChunk("ANIM", []byte{0, 0, 0, 0, 0, 0})...)
	for f := range 2 {
		frame := append(append(append(le24(0), le24(0)...), le24(w-1)...), le24(h-1)...)
		frame = append(append(frame, le24(500)...), 0)
		body = append(body, riffChunk("ANMF", append(frame, solidVP8L(w, h, uint32((f+phase)%2*255))...))...)
	}
	if size > 0 {
		pad := size - 8 - len(body) - 8
		if pad < 0 || pad%2 == 1 {
			t.Fatalf("cannot pad a %d-byte WebP to %d bytes", 8+len(body), size)
		}
		body = append(body, riffChunk("XMP ", bytes.Repeat([]byte(" "), pad))...)
	}
	out := append([]byte("RIFF"), byte(len(body)), byte(len(body)>>8), byte(len(body)>>16), byte(len(body)>>24))
	out = append(out, body...)
	if size > 0 && len(out) != size {
		t.Fatalf("WebP is %d bytes, want %d", len(out), size)
	}
	return out
}

// imageCase is one attachment pair against a profile's resampling bound:
// animated says the bytes carry an animation, over that they sit past the
// bound.
type imageCase struct {
	name, format   string
	raw            func(t *testing.T, i int) []byte
	animated, over bool
}

// claudeImageCases sit on each side of Claude Code's bounds: 512,000
// decoded bytes (512,002 for WebP, whose RIFF size is even) and 2000 px on
// the longest side, both wide and tall.
var claudeImageCases = []imageCase{
	{"gif_at_bytes", "gif", func(t *testing.T, i int) []byte { return exactGIF(t, 300, 300, 512_000, i) }, true, false},
	{"gif_over_bytes", "gif", func(t *testing.T, i int) []byte { return exactGIF(t, 300, 300, 512_001, i) }, true, true},
	{"gif_at_side", "gif", func(t *testing.T, i int) []byte { return exactGIF(t, 2000, 40, 0, i) }, true, false},
	{"gif_over_side", "gif", func(t *testing.T, i int) []byte { return exactGIF(t, 2001, 40, 0, i) }, true, true},
	{"gif_tall_at_side", "gif", func(t *testing.T, i int) []byte { return exactGIF(t, 40, 2000, 0, i) }, true, false},
	{"gif_tall_over_side", "gif", func(t *testing.T, i int) []byte { return exactGIF(t, 40, 2001, 0, i) }, true, true},
	{"apng_at_bytes", "png", func(t *testing.T, i int) []byte { return apngFixture(t, 500, 508, 512_000, i) }, true, false},
	{"apng_over_bytes", "png", func(t *testing.T, i int) []byte { return apngFixture(t, 500, 508, 512_001, i) }, true, true},
	{"apng_at_side", "png", func(t *testing.T, i int) []byte { return apngFixture(t, 2000, 40, 0, i) }, true, false},
	{"apng_over_side", "png", func(t *testing.T, i int) []byte { return apngFixture(t, 2001, 40, 0, i) }, true, true},
	{"webp_at_bytes", "webp", func(t *testing.T, i int) []byte { return animatedWebP(t, 300, 300, 512_000, i) }, true, false},
	{"webp_over_bytes", "webp", func(t *testing.T, i int) []byte { return animatedWebP(t, 300, 300, 512_002, i) }, true, true},
	{"webp_at_side", "webp", func(t *testing.T, i int) []byte { return animatedWebP(t, 2000, 40, 0, i) }, true, false},
	{"webp_over_side", "webp", func(t *testing.T, i int) []byte { return animatedWebP(t, 2001, 40, 0, i) }, true, true},
	{"png_still_over_bytes", "png", func(t *testing.T, i int) []byte { return exactPNG(t, uint8(i*255), 512_001) }, false, true},
	{"png_still_over_side", "png", func(t *testing.T, i int) []byte { return stillPNG(t, 2001, 40, i) }, false, true},
	{"gif_one_frame_over_side", "gif", func(t *testing.T, i int) []byte { return oneFrameGIF(t, 2001, 40, i) }, false, true},
	{"apng_one_frame_over_side", "png", func(t *testing.T, i int) []byte { return apngLayout(t, 2001, 40, i, "acTL1", "fcTL", "IDAT") }, false, true},
}

// codexImageCases sit on each side of Codex's bounds: 2048 px on the
// longest side and 2,500 patches of 32x32 px (1312x1952 covers 2,501).
var codexImageCases = []imageCase{
	{"apng_at_side", "png", func(t *testing.T, i int) []byte { return apngFixture(t, 2048, 40, 0, i) }, true, false},
	{"apng_over_side", "png", func(t *testing.T, i int) []byte { return apngFixture(t, 2049, 40, 0, i) }, true, true},
	{"apng_at_patches", "png", func(t *testing.T, i int) []byte { return apngFixture(t, 1600, 1600, 0, i) }, true, false},
	{"apng_over_patches", "png", func(t *testing.T, i int) []byte { return apngFixture(t, 1600, 1601, 0, i) }, true, true},
	{"apng_one_patch_over", "png", func(t *testing.T, i int) []byte { return apngFixture(t, 1312, 1952, 0, i) }, true, true},
	{"webp_at_side", "webp", func(t *testing.T, i int) []byte { return animatedWebP(t, 2048, 40, 0, i) }, true, false},
	{"webp_over_side", "webp", func(t *testing.T, i int) []byte { return animatedWebP(t, 2049, 40, 0, i) }, true, true},
	{"webp_at_patches", "webp", func(t *testing.T, i int) []byte { return animatedWebP(t, 1632, 1568, 0, i) }, true, false},
	{"webp_over_patches", "webp", func(t *testing.T, i int) []byte { return animatedWebP(t, 1601, 1599, 0, i) }, true, true},
	{"png_still_over_patches", "png", func(t *testing.T, i int) []byte { return stillPNG(t, 1600, 1601, i) }, false, true},
	{"jpeg_still_over_side", "jpeg", func(t *testing.T, i int) []byte { return stillJPEG(t, 2049, 40, i) }, false, true},
	{"apng_one_frame_over_side", "png", func(t *testing.T, i int) []byte { return apngLayout(t, 2049, 40, i, "acTL1", "fcTL", "IDAT") }, false, true},
}

// apngLayout is a gray w x h PNG, one white pixel per row placed by phase,
// whose chunks between IHDR and IEND follow layout: "acTLn" announces n
// frames, "acTLlong" is an acTL of 12 bytes announcing one, "fcTL" is a
// frame control, "IDAT" the default image and "fdAT" a frame's data.
func apngLayout(t *testing.T, w, h, phase int, layout ...string) []byte {
	t.Helper()
	be := func(vs ...uint32) []byte {
		var b bytes.Buffer
		for _, v := range vs {
			_ = binary.Write(&b, binary.BigEndian, v)
		}
		return b.Bytes()
	}
	var raw, z bytes.Buffer
	row := make([]byte, 1+w)
	for y := range h {
		clear(row)
		row[1+(y*w/h+phase)%w] = 255
		raw.Write(row)
	}
	zw := zlib.NewWriter(&z)
	_, _ = zw.Write(raw.Bytes())
	_ = zw.Close()
	out := append([]byte("\x89PNG\r\n\x1a\n"), pngChunk("IHDR", append(be(uint32(w), uint32(h)), 8, 0, 0, 0, 0))...)
	var seq uint32
	for _, c := range layout {
		switch {
		case c == "acTLlong":
			out = append(out, pngChunk("acTL", be(1, 0, 0))...)
		case strings.HasPrefix(c, "acTL"):
			n, err := strconv.Atoi(c[4:])
			if err != nil {
				t.Fatal(err)
			}
			out = append(out, pngChunk("acTL", be(uint32(n), 0))...)
		case c == "fcTL":
			out = append(out, pngChunk("fcTL", append(be(seq, uint32(w), uint32(h), 0, 0), 0, 1, 0, 2, 0, 0))...)
			seq++
		case c == "IDAT":
			out = append(out, pngChunk("IDAT", z.Bytes())...)
		case c == "fdAT":
			out = append(out, pngChunk("fdAT", append(be(seq), z.Bytes()...))...)
			seq++
		default:
			t.Fatalf("unknown APNG layout token %q", c)
		}
	}
	return append(out, pngChunk("IEND", nil)...)
}

// oneFrameGIF is a still GIF of w x h pixels: one image descriptor, one
// white pixel per row placed by phase.
func oneFrameGIF(t *testing.T, w, h, phase int) []byte {
	t.Helper()
	frame := image.NewPaletted(image.Rect(0, 0, w, h), color.Palette{color.Black, color.White})
	for y := range h {
		frame.SetColorIndex((y*w/h+phase)%w, y, 1)
	}
	var buf bytes.Buffer
	if err := gif.Encode(&buf, frame, nil); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// stillPNG and stillJPEG are single-frame images of w x h pixels, one
// white pixel per row placed by phase.
func stillImage(w, h, phase int) *image.Gray {
	img := image.NewGray(image.Rect(0, 0, w, h))
	for y := range h {
		img.SetGray((y*w/h+phase)%w, y, color.Gray{Y: 255})
	}
	return img
}

func stillPNG(t *testing.T, w, h, phase int) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, stillImage(w, h, phase)); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func stillJPEG(t *testing.T, w, h, phase int) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, stillImage(w, h, phase), nil); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// Each pinned profile refuses, before provisioning, an animated attachment
// past the bound where its CLI flattens it, and admits one at the bound and
// every still image whatever its size.
func TestPinnedImageLimits(t *testing.T) {
	errProvisioned := errors.New("provisioned")
	for _, profile := range []struct {
		name     string
		provider func(Provision) TurnProvider
		cases    []imageCase
	}{{"claude", ClaudeProvider, claudeImageCases}, {"codex", CodexProvider, codexImageCases}} {
		for _, tc := range profile.cases {
			t.Run(profile.name+"/"+tc.name, func(t *testing.T) {
				raw := [2][]byte{tc.raw(t, 0), tc.raw(t, 1)}
				info, ok := inlineImage(&api.ImageSource{Type: "base64", MediaType: "image/" + tc.format, Data: base64.StdEncoding.EncodeToString(raw[0])})
				if !ok || info.animated != tc.animated {
					t.Fatalf("fixture read as valid=%v animated=%v, want animated=%v", ok, info.animated, tc.animated)
				}
				var provisioned atomic.Int32
				p := profile.provider(func(context.Context, Pair, Limits) (Sandbox, error) {
					provisioned.Add(1)
					return Sandbox{}, errProvisioned
				})
				req, _ := imageRequestFrom(p.Model, tc.format, raw)
				_, err := p.StreamResponse(t.Context(), req)
				var refusal *delegate.ErrCapabilityUnsupported
				if tc.animated && tc.over {
					if !errors.As(err, &refusal) || refusal.Capability != "animated image/"+tc.format+" attachment past the CLI's resampling bound forwarded unchanged" || provisioned.Load() != 0 {
						t.Errorf("expected a typed refusal before provisioning, got %v after %d provisions", err, provisioned.Load())
					}
					return
				}
				if !errors.Is(err, errProvisioned) || provisioned.Load() != 1 {
					t.Errorf("expected the launch to proceed, got %v after %d provisions", err, provisioned.Load())
				}
			})
		}
	}
}

// A still APNG-shaped file, a one-frame APNG whose frame is the default
// image, a one-frame GIF and a still WebP read as stills; a PNG whose acTL
// follows IDAT is no APNG. Any other announced frame count, a frame other
// than the default image, a malformed or repeated acTL, and a GIF whose
// blocks do not reach the trailer read as animated.
func TestInlineImageAnimation(t *testing.T) {
	late := apngFixture(t, 4, 4, 0, 0)
	idat := bytes.Index(late, []byte("acTL")) - 4
	actl := late[idat : idat+20]
	moved := append(append(slices.Clone(late[:idat]), late[idat+20:len(late)-12]...), append(slices.Clone(actl), late[len(late)-12:]...)...)
	still := oneFrameGIF(t, 4, 4, 0)
	for name, tc := range map[string]struct {
		format   string
		raw      []byte
		animated bool
	}{
		"apng":               {"png", late, true},
		"actl_after_idat":    {"png", moved, false},
		"still_png":          {"png", stillPNG(t, 4, 4, 0), false},
		"apng_one_frame":     {"png", apngLayout(t, 4, 4, 0, "acTL1", "fcTL", "IDAT"), false},
		"apng_hidden_frame":  {"png", apngLayout(t, 4, 4, 0, "acTL1", "IDAT", "fcTL", "fdAT"), true},
		"apng_zero_frames":   {"png", apngLayout(t, 4, 4, 0, "acTL0", "fcTL", "IDAT"), true},
		"apng_long_actl":     {"png", apngLayout(t, 4, 4, 0, "acTLlong", "fcTL", "IDAT"), true},
		"apng_second_actl":   {"png", apngLayout(t, 4, 4, 0, "acTL1", "fcTL", "acTL1", "IDAT"), true},
		"animated_webp":      {"webp", animatedWebP(t, 4, 4, 0, 0), true},
		"still_webp":         {"webp", func() []byte { b, _ := base64.StdEncoding.DecodeString(webpPixels[0]); return b }(), false},
		"gif":                {"gif", exactGIF(t, 4, 4, 0, 0), true},
		"gif_one_frame":      {"gif", still, false},
		"gif_no_trailer":     {"gif", still[:len(still)-1], true},
		"gif_unknown_block":  {"gif", append(slices.Clone(still[:len(still)-1]), 0x00, 0x3b), true},
		"gif_cut_in_a_block": {"gif", still[:len(still)-3], true},
	} {
		t.Run(name, func(t *testing.T) {
			info, ok := inlineImage(&api.ImageSource{Type: "base64", MediaType: "image/" + tc.format, Data: base64.StdEncoding.EncodeToString(tc.raw)})
			if !ok || info.animated != tc.animated || info.size != int64(len(tc.raw)) {
				t.Errorf("valid=%v animated=%v size=%d, want animated=%v size=%d", ok, info.animated, info.size, tc.animated, len(tc.raw))
			}
		})
	}
}

// headerPNG is a structurally valid w x h PNG of one bit per pixel whose
// tiny IDAT does not hold its pixels: the profile reads only the header.
func headerPNG(w, h int) []byte {
	ihdr := make([]byte, 13)
	binary.BigEndian.PutUint32(ihdr[0:], uint32(w))
	binary.BigEndian.PutUint32(ihdr[4:], uint32(h))
	ihdr[8] = 1
	out := append([]byte("\x89PNG\r\n\x1a\n"), pngChunk("IHDR", ihdr)...)
	out = append(out, pngChunk("IDAT", []byte{0x78, 0x9c, 0x03, 0x00, 0x00, 0x00, 0x00, 0x01})...)
	return append(out, pngChunk("IEND", nil)...)
}

// The Claude profile refuses, before provisioning, an attachment of more
// pixels than its CLI decodes (16383 x 16383) and admits one at the limit;
// Codex, which resizes such an image, admits it.
func TestPinnedImagePixelLimit(t *testing.T) {
	errProvisioned := errors.New("provisioned")
	for _, tc := range []struct {
		name     string
		provider func(Provision) TurnProvider
		w, h     int
		refused  bool
	}{
		{"claude/at_limit", ClaudeProvider, 16383, 16383, false},
		{"claude/wide_at_limit", ClaudeProvider, 16383 * 16383, 1, false},
		{"claude/one_row_over", ClaudeProvider, 16383, 16384, true},
		{"claude/square_2_28", ClaudeProvider, 16384, 16384, true},
		{"claude/huge", ClaudeProvider, 30000, 30000, true},
		{"codex/square_2_28", CodexProvider, 16384, 16384, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var provisioned atomic.Int32
			p := tc.provider(func(context.Context, Pair, Limits) (Sandbox, error) {
				provisioned.Add(1)
				return Sandbox{}, errProvisioned
			})
			raw := headerPNG(tc.w, tc.h)
			req, _ := imageRequestFrom(p.Model, "png", [2][]byte{raw, raw})
			_, err := p.StreamResponse(t.Context(), req)
			var refusal *delegate.ErrCapabilityUnsupported
			if tc.refused {
				if !errors.As(err, &refusal) || refusal.Capability != "image/png attachment past the pixel count the CLI decodes" || provisioned.Load() != 0 {
					t.Errorf("expected a typed refusal before provisioning, got %v after %d provisions", err, provisioned.Load())
				}
				return
			}
			if !errors.Is(err, errProvisioned) || provisioned.Load() != 1 {
				t.Errorf("expected the launch to proceed, got %v after %d provisions", err, provisioned.Load())
			}
		})
	}
}

// The expected image count reaches the gateway through Limits. A request
// that carries every attachment as an image block is decided; one in which
// the CLI put its processing note in place of an image is refused before
// any vendor call, typed, without the ambiguity of an effect.
func TestTurnImageUnprocessedRefusal(t *testing.T) {
	for _, tc := range []struct {
		name   string
		blocks []string
	}{
		{"forwarded", []string{claudeImageBlock, claudeImageBlock}},
		{"noted", []string{claudeImageBlock, claudeImageNote}},
		{"dropped", []string{claudeImageBlock}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := testContext(t)
			req, _ := imageRequest(t, probeModel, "png")
			body := strings.Replace(claudeTurn(tc.blocks...), `"pinned"`, `"`+probeModel+`"`, 1)
			var expected, inferences atomic.Int32
			expected.Store(-1)
			var gate *turnGateway
			client, peer := net.Pipe()
			var server *Conn
			server = NewConn(peer, ConnOptions{Request: func(ctx context.Context, method string, params json.RawMessage) (any, *RPCError) {
				switch method {
				case "initialize":
					return json.RawMessage(`{"protocolVersion":2,"info":{"name":"fixture","version":"1"},"capabilities":{"session":{"title":{},"systemPrompt":{},"prompt":{"image":{}}}}}`), nil
				case "session/set_title":
					return map[string]string{"title": "Iterion"}, nil
				case "session/prompt":
					// The CLI's one request, then its reaction to the answer.
					if serveGate(gate, body) != http.StatusOK {
						return nil, &RPCError{Code: -32603, Message: "API Error: 400"}
					}
					_ = update(ctx, server, `{"sessionUpdate":"state_update","state":"running","background":[]}`)
					_ = update(ctx, server, `{"sessionUpdate":"user_message","messageId":"u","content":[]}`)
					_ = update(ctx, server, `{"sessionUpdate":"agent_message_chunk","messageId":"a","content":{"type":"text","text":"{\"text\":\"done\"}"}}`)
					_ = update(ctx, server, probeIdle("end_turn"))
					return map[string]string{"messageId": "u"}, nil
				case "session/close":
					return struct{}{}, nil
				}
				return baseHandler(ctx, method, params)
			}})
			defer server.Close()
			p := TurnProvider{Agent: Implementation{Name: "fixture", Version: "1"}, Model: probeModel, Open: func(_ context.Context, limits Limits) (TurnLaunch, error) {
				expected.Store(int32(limits.Images))
				gate = &turnGateway{path: "/v1/messages", limits: limits, infer: func(context.Context, http.ResponseWriter, ModelInput) (ModelReply, error) {
					inferences.Add(1)
					return ModelReply{Receipt: Receipt{Model: probeModel, Input: 10, Output: 3}, Text: `{"text":"done"}`}, nil
				}}
				return TurnLaunch{Stream: client, Cwd: t.TempDir(), gateway: gate, Report: gate.report}, nil
			}}
			if tc.name == "forwarded" {
				checkImageDecision(t, p, req, ctx)
				if expected.Load() != 2 || inferences.Load() != 1 {
					t.Errorf("expected count %d, %d inferences, want 2 and 1", expected.Load(), inferences.Load())
				}
				return
			}
			armed, released := 0, 0
			ctx = delegate.WithModelEffectGuard(ctx, func(context.Context) error { armed++; return nil }, func(context.Context) error { released++; return nil })
			_, err := p.StreamResponse(ctx, req)
			if armed != 1 || released != 1 {
				t.Errorf("the effect of a call that never left is armed %d times and released %d", armed, released)
			}
			var refusal *delegate.ErrCapabilityUnsupported
			if !errors.As(err, &refusal) || refusal.Capability != "image the CLI could not process, forwarded as a note" || errtrack.IsAmbiguousEffect(err) || inferences.Load() != 0 || expected.Load() != 2 {
				t.Errorf("got %v after %d inferences, expected count %d; want a typed refusal before any vendor call", err, inferences.Load(), expected.Load())
			}
		})
	}
}
