//go:build clilive

package acp

import (
	"bytes"
	"compress/zlib"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io/fs"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/internal/acprunnertest"
	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
	"github.com/iterion-cloud/iterion/pkg/errtrack"
)

func TestCodexACPTurnImages(t *testing.T) {
	testTurnImages(t, CodexProvider(nil), Implementation{Name: "@agentclientprotocol/codex-acp", Version: "2.16.1"},
		Receipt{Model: codexFixtureModel, Input: 9, CacheRead: 2, Output: 5, Thinking: 1},
		func(url string) Command { return codexCommand(t, url) })
}

func TestClaudeACPTurnImages(t *testing.T) {
	node, adapter, cli := claudeBinaries(t)
	testTurnImages(t, ClaudeProvider(nil), Implementation{Name: "@agentclientprotocol/claude-agent-acp", Version: "0.115.0"},
		Receipt{Model: mainClaudeModel, Input: 10, Output: 3},
		func(url string) Command {
			return Command{Path: node, Args: []string{adapter}, Dir: t.TempDir(), Env: claudeEnv(t, url, cli)}
		})
}

// Inspect the actual Messages or Responses request, with no external model.
// Each format the pinned profile admits reaches it under its own media type,
// byte for byte; each format the profile refuses is one the CLI alters. The
// launch here bypasses the profile's refusal to observe the CLI.
func testTurnImages(t *testing.T, profile TurnProvider, agent Implementation, receipt Receipt, command func(string) Command) {
	t.Helper()
	for _, format := range imageFormats {
		t.Run(format, func(t *testing.T) {
			req, data := imageRequest(t, receipt.Model, format)
			forwarded := ""
			if !slices.Contains(profile.ImageFormats, format) {
				forwarded = "*"
			}
			testTurnImage(t, agent, receipt, command, req, data, format, forwarded)
		})
	}
}

// Claude Code 2.1.282 forwards an inline image byte for byte up to 512,000
// decoded bytes and 2000 px on its longest side. Past the byte bound it
// re-encodes an image it decodes as JPEG; past the side bound it resizes
// it, writing a GIF as PNG. Either flattens an animation.
func TestClaudeACPImageBounds(t *testing.T) {
	node, adapter, cli := claudeBinaries(t)
	testImageBounds(t, ClaudeProvider(nil), claudeImageCases, Implementation{Name: "@agentclientprotocol/claude-agent-acp", Version: "0.115.0"},
		Receipt{Model: mainClaudeModel, Input: 10, Output: 3},
		func(url string) Command {
			return Command{Path: node, Args: []string{adapter}, Dir: t.TempDir(), Env: claudeEnv(t, url, cli)}
		},
		func(tc imageCase) string {
			switch {
			case strings.Contains(tc.name, "over_bytes"):
				return "image/jpeg"
			case tc.format == "gif":
				return "image/png"
			}
			return "image/" + tc.format
		})
}

// Codex 0.178.0 forwards an inline image byte for byte up to 2048 px on its
// longest side and 2,500 patches of 32x32 px. Past either it resizes the
// image, keeping JPEG and WebP and writing PNG and GIF as PNG, and flattens
// an animation.
func TestCodexACPImageBounds(t *testing.T) {
	testImageBounds(t, CodexProvider(nil), codexImageCases, Implementation{Name: "@agentclientprotocol/codex-acp", Version: "2.16.1"},
		Receipt{Model: codexFixtureModel, Input: 9, CacheRead: 2, Output: 5, Thinking: 1},
		func(url string) Command { return codexCommand(t, url) },
		func(tc imageCase) string {
			if tc.format == "gif" {
				return "image/png"
			}
			return "image/" + tc.format
		})
}

// testImageBounds launches each case through the real pair, bypassing the
// profile's refusal to observe the CLI: an attachment past the bound comes
// out altered, under the media type resampled names. The profile refuses
// exactly the animated attachments the CLI alters, and admits stills.
func testImageBounds(t *testing.T, profile TurnProvider, cases []imageCase, agent Implementation, receipt Receipt, command func(string) Command, resampled func(imageCase) string) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req, data := imageRequestFrom(receipt.Model, tc.format, [2][]byte{tc.raw(t, 0), tc.raw(t, 1)})
			if _, _, err := profile.attachImages(req.Messages); (err != nil) != (tc.animated && tc.over) {
				t.Errorf("the profile refused=%v (%v), want a refusal exactly for an animated image the CLI alters", err != nil, err)
			}
			forwarded := ""
			if tc.over {
				forwarded = resampled(tc)
			}
			testTurnImage(t, agent, receipt, command, req, data, tc.format, forwarded)
		})
	}
}

// imageProvider launches command for each turn behind the profiles'
// one-request gateway, which expects one image block per attachment, and
// serves its only admitted request with infer. The profile's own refusals
// are bypassed to observe the CLI. launched receives each command.
func imageProvider(t *testing.T, agent Implementation, model string, command func(string) Command, infer Infer, launched *Command) TurnProvider {
	t.Helper()
	claude := model == mainClaudeModel
	path := "/v1/responses"
	if claude {
		path = "/v1/messages"
	}
	return TurnProvider{Agent: agent, Model: model, Open: func(ctx context.Context, limits Limits) (TurnLaunch, error) {
		gate := &turnGateway{path: path, limits: limits, infer: infer}
		server := httptest.NewServer(gate)
		cmd := command(server.URL)
		*launched = cmd
		stream, err := StartStdio(ctx, cmd)
		if err != nil {
			server.Close()
			return TurnLaunch{}, err
		}
		launch := TurnLaunch{Stream: stream, Cwd: cmd.Dir, gateway: gate, Report: gate.report, Release: server.Close}
		if claude {
			launch.Meta = claudeTextSession(cmd.Dir, 1, 0.10).Meta
			launch.Configure = func(ctx context.Context, c *Client, id string) error { return c.SetConfig(ctx, id, "mode", "default") }
		}
		return launch, nil
	}}
}

// commandDirs lists the HOME and TMPDIR a command's environment names.
func commandDirs(cmd Command) []string {
	var dirs []string
	for _, kv := range cmd.Env {
		if dir, ok := strings.CutPrefix(kv, "HOME="); ok {
			dirs = append(dirs, dir)
		}
		if dir, ok := strings.CutPrefix(kv, "TMPDIR="); ok {
			dirs = append(dirs, dir)
		}
	}
	return dirs
}

// testTurnImage launches req and checks each attachment the vendor gets:
// byte for byte when forwarded is empty, otherwise altered, under the
// forwarded media type unless forwarded is "*". The gateway admits the
// request, one image block per attachment and no processing note. Claude
// cites no path where it would store an image and stores none.
func testTurnImage(t *testing.T, agent Implementation, receipt Receipt, command func(string) Command, req api.CreateMessageRequest, data [2]string, format, forwarded string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	claude := receipt.Model == mainClaudeModel
	var calls atomic.Int32
	const decision = `{"text":"done"}`
	infer := func(_ context.Context, w http.ResponseWriter, input ModelInput) (ModelReply, error) {
		var messages []struct {
			Content []struct {
				Type, Text string
				ImageURL   string `json:"image_url"`
				Source     *api.ImageSource
			}
		}
		if calls.Add(1) != 1 || json.Unmarshal(input.Messages, &messages) != nil || input.Model != receipt.Model {
			t.Error("unexpected request or model")
			return ModelReply{}, ErrProtocol
		}
		var images []string
		var text strings.Builder
		for _, m := range messages {
			for _, c := range m.Content {
				if claude && c.Type == "image" && c.Source != nil && c.Source.Type == "base64" {
					images = append(images, "data:"+c.Source.MediaType+";base64,"+c.Source.Data)
				}
				if !claude && c.Type == "input_image" {
					images = append(images, c.ImageURL)
				}
				text.WriteString(c.Text)
			}
		}
		if len(images) != 2 || !strings.Contains(text.String(), "image_reference") || !strings.Contains(text.String(), "capture result") {
			t.Errorf("missing image or conversation content, got %d images", len(images))
		} else {
			for i, want := range data {
				same := images[i] == "data:image/"+format+";base64,"+want
				mediaType, _, _ := strings.Cut(strings.TrimPrefix(images[i], "data:"), ";")
				if same != (forwarded == "") || (forwarded != "" && forwarded != "*" && mediaType != forwarded) || strings.Contains(text.String(), want) {
					t.Errorf("attachment %d forwarded unchanged=%v as %s, want %q (empty: unchanged), or present in text", i+1, same, mediaType, forwarded)
				}
			}
		}
		if strings.Contains(text.String(), "[Image: source:") {
			t.Error("the request cites the path where the CLI stored an attached image")
		}
		if claude {
			acprunnertest.ScriptedDecision(w, decision)
		} else {
			acprunnertest.CodexReply(w, 1, decision)
		}
		return ModelReply{Receipt: receipt, Text: decision}, nil
	}
	var cmd Command
	checkImageDecision(t, imageProvider(t, agent, receipt.Model, command, infer, &cmd), req, ctx)
	if calls.Load() != 1 {
		t.Errorf("%d vendor requests, want 1", calls.Load())
	}
	for _, dir := range commandDirs(cmd) {
		_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err == nil && !d.IsDir() && filepath.Base(filepath.Dir(path)) == "images" {
				t.Errorf("the CLI stored an attached image at %s", path)
			}
			return nil
		})
	}
}

// testImageUnprocessed launches req, whose attachments the CLI cannot
// process, and requires the gateway's typed refusal with no vendor call.
func testImageUnprocessed(t *testing.T, agent Implementation, model string, command func(string) Command, req api.CreateMessageRequest) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	var calls atomic.Int32
	infer := func(context.Context, http.ResponseWriter, ModelInput) (ModelReply, error) {
		calls.Add(1)
		t.Error("vendor call for a request carrying a processing note")
		return ModelReply{}, ErrProtocol
	}
	var cmd Command
	_, err := imageProvider(t, agent, model, command, infer, &cmd).StreamResponse(ctx, req)
	var refusal *delegate.ErrCapabilityUnsupported
	if !errors.As(err, &refusal) || refusal.Capability != "image the CLI could not process, forwarded as a note" || errtrack.IsAmbiguousEffect(err) || calls.Load() != 0 {
		t.Errorf("got %v after %d vendor calls, want the gateway's typed refusal before any vendor call", err, calls.Load())
	}
}

// pixelPNG is a w x h PNG of one bit per pixel, black but for the pixel at
// phase in its first row, compressed to a few tens of kilobytes.
func pixelPNG(t *testing.T, w, h, phase int) []byte {
	t.Helper()
	ihdr := make([]byte, 13)
	binary.BigEndian.PutUint32(ihdr[0:], uint32(w))
	binary.BigEndian.PutUint32(ihdr[4:], uint32(h))
	ihdr[8] = 1
	var z bytes.Buffer
	zw, err := zlib.NewWriterLevel(&z, zlib.BestCompression)
	if err != nil {
		t.Fatal(err)
	}
	row := make([]byte, 1+(w+7)/8)
	for y := range h {
		clear(row)
		if y == 0 {
			row[1+phase/8] = 0x80 >> (phase % 8)
		}
		if _, err := zw.Write(row); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	out := append([]byte("\x89PNG\r\n\x1a\n"), pngChunk("IHDR", ihdr)...)
	out = append(out, pngChunk("IDAT", z.Bytes())...)
	return append(out, pngChunk("IEND", nil)...)
}

// undecodablePNG is a structurally valid w x h PNG whose IDAT holds size
// random bytes instead of a zlib stream: its chunks walk, its pixels do not
// decode.
func undecodablePNG(w, h, size, phase int) []byte {
	ihdr := make([]byte, 13)
	binary.BigEndian.PutUint32(ihdr[0:], uint32(w))
	binary.BigEndian.PutUint32(ihdr[4:], uint32(h))
	ihdr[8] = 8
	noise := make([]byte, size)
	_, _ = rand.NewChaCha8([32]byte{byte(phase)}).Read(noise)
	noise[0] = 0xff // never a zlib header
	out := append([]byte("\x89PNG\r\n\x1a\n"), pngChunk("IHDR", ihdr)...)
	out = append(out, pngChunk("IDAT", noise)...)
	return append(out, pngChunk("IEND", nil)...)
}

// An image Claude Code 2.1.282 cannot process reaches the vendor as a text
// note in place of the image block: a 16384 x 16384 still, past the pixels
// it decodes, and an undecodable image past 2000 px. The gateway refuses
// that request, typed, before any vendor call; the profile refuses the
// first before launch already. An undecodable image within 2000 px, over
// 512,000 bytes or not, is forwarded unchanged: the gateway admits it.
func TestClaudeACPImageUnprocessed(t *testing.T) {
	node, adapter, cli := claudeBinaries(t)
	agent := Implementation{Name: "@agentclientprotocol/claude-agent-acp", Version: "0.115.0"}
	command := func(url string) Command {
		return Command{Path: node, Args: []string{adapter}, Dir: t.TempDir(), Env: claudeEnv(t, url, cli)}
	}
	for _, tc := range []struct {
		name               string
		raw                func(t *testing.T, i int) []byte
		profile, forwarded bool
	}{
		{"png_16384x16384", func(t *testing.T, i int) []byte { return pixelPNG(t, 16384, 16384, i) }, true, false},
		{"png_16383x16384", func(t *testing.T, i int) []byte { return pixelPNG(t, 16383, 16384, i) }, true, false},
		{"png_undecodable_over_side", func(_ *testing.T, i int) []byte { return undecodablePNG(2001, 40, 400, i) }, false, false},
		{"png_undecodable_within_side", func(_ *testing.T, i int) []byte { return undecodablePNG(100, 40, 400, i) }, false, true},
		{"png_undecodable_over_bytes", func(_ *testing.T, i int) []byte { return undecodablePNG(100, 40, 600_000, i) }, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, data := imageRequestFrom(mainClaudeModel, "png", [2][]byte{tc.raw(t, 0), tc.raw(t, 1)})
			if _, _, err := ClaudeProvider(nil).attachImages(req.Messages); (err != nil) != tc.profile {
				t.Errorf("the profile refused=%v (%v), want %v", err != nil, err, tc.profile)
			}
			if tc.forwarded {
				testTurnImage(t, agent, Receipt{Model: mainClaudeModel, Input: 10, Output: 3}, command, req, data, "png", "")
				return
			}
			testImageUnprocessed(t, agent, mainClaudeModel, command, req)
		})
	}
}

// Codex 0.178.0 replaces an image it cannot decode with a text note, even
// within its resampling bound. The gateway refuses that request, typed,
// before any vendor call.
func TestCodexACPImageUnprocessed(t *testing.T) {
	agent := Implementation{Name: "@agentclientprotocol/codex-acp", Version: "2.16.1"}
	req, _ := imageRequestFrom(codexFixtureModel, "png", [2][]byte{undecodablePNG(100, 40, 400, 0), undecodablePNG(100, 40, 400, 1)})
	if _, _, err := CodexProvider(nil).attachImages(req.Messages); err != nil {
		t.Errorf("the profile refused an undecodable image within the bound: %v", err)
	}
	testImageUnprocessed(t, agent, codexFixtureModel, func(url string) Command { return codexCommand(t, url) }, req)
}
