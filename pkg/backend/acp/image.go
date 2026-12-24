package acp

import (
	"bufio"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strconv"
	"strings"

	"github.com/iterion-cloud/iterion/pkg/backend/tool"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
)

type promptImage struct {
	Type     string `json:"type"`
	MIMEType string `json:"mimeType"`
	Data     string `json:"data"`
}

func (r InitializeResponse) supportsImages() bool {
	var session, prompt Entity
	return json.Unmarshal(r.Capabilities["session"], &session) == nil &&
		json.Unmarshal(session["prompt"], &prompt) == nil && capabilityObject(prompt["image"])
}

// attachImages keeps each reference in its original message or tool result.
// Only the separate ACP image blocks carry the payload. The caller's history
// remains intact for persistence and subsequent turns.
func (p TurnProvider) attachImages(messages []api.Message) ([]api.Message, []promptImage, error) {
	out := slices.Clone(messages)
	var images []promptImage
	for i, m := range out {
		blocks, err := p.imageReferences(m.Content, false, &images)
		if err != nil {
			return nil, nil, err
		}
		out[i].Content = blocks
	}
	return out, images, nil
}

func (p TurnProvider) imageReferences(blocks []api.ContentBlock, inResult bool, images *[]promptImage) ([]api.ContentBlock, error) {
	out := slices.Clone(blocks)
	for i, b := range out {
		if b.Type != "image" && b.Source != nil {
			return nil, p.unsupported("image source on a non-image block")
		}
		if len(b.Content) != 0 {
			if b.Type != "tool_result" || inResult {
				return nil, p.unsupported("nested content outside a tool result")
			}
			nested, err := p.imageReferences(b.Content, true, images)
			if err != nil {
				return nil, err
			}
			out[i].Content = nested
		}
		if b.Type != "image" {
			continue
		}
		src := b.Source
		if src == nil || src.Type != "base64" || src.URL != "" {
			return nil, p.unsupported("inline image required (no URLs)")
		}
		info, ok := inlineImage(src)
		if !ok {
			return nil, p.unsupported("image format, MIME type or malformed image data")
		}
		if len(p.ImageFormats) != 0 && !slices.Contains(p.ImageFormats, strings.TrimPrefix(src.MediaType, "image/")) {
			return nil, p.unsupported(src.MediaType + " attachment forwarded unchanged")
		}
		if p.ImagePixelLimit > 0 && int64(info.width)*int64(info.height) > p.ImagePixelLimit {
			return nil, p.unsupported(src.MediaType + " attachment past the pixel count the CLI decodes")
		}
		if info.animated && p.AnimationBound.exceeded(info) {
			return nil, p.unsupported("animated " + src.MediaType + " attachment past the CLI's resampling bound forwarded unchanged")
		}
		*images = append(*images, promptImage{Type: "image", MIMEType: src.MediaType, Data: src.Data})
		out[i] = api.ContentBlock{Type: "image_reference", ID: strconv.Itoa(len(*images))}
	}
	return out, nil
}

// ImageBound is where a CLI resamples an inline image: past MaxBytes
// decoded bytes, past MaxSide pixels on its longest side, or past MaxPatches
// 32x32-pixel patches covering it, a partial patch counted whole. A zero
// field bounds nothing.
type ImageBound struct {
	MaxBytes   int64
	MaxSide    int
	MaxPatches int64
}

func (b ImageBound) exceeded(i imageInfo) bool {
	patches := (int64(i.width) + 31) / 32 * ((int64(i.height) + 31) / 32)
	return b.MaxBytes > 0 && i.size > b.MaxBytes ||
		b.MaxSide > 0 && max(i.width, i.height) > b.MaxSide ||
		b.MaxPatches > 0 && patches > b.MaxPatches
}

// imageInfo is what an inline image's bytes say without decoding pixels.
// animated holds for an APNG whose acTL, before IDAT, announces any frame
// count but one, or one frame other than the default image (see
// pngAnimated); a WebP whose VP8X header sets the animation flag, whatever
// its frames; and a GIF with two image descriptors or more, or whose blocks
// do not reach the trailer. A one-frame APNG or GIF is a still.
type imageInfo struct {
	width, height int
	size          int64
	animated      bool
}

func validInlineImage(src *api.ImageSource) bool {
	_, ok := inlineImage(src)
	return ok
}

// inlineImage checks an inline image's header and full encoding without
// allocating pixels.
func inlineImage(src *api.ImageSource) (imageInfo, bool) {
	w, h, format, ok := tool.ImageHeader(src)
	if !ok || w <= 0 || h <= 0 || src.MediaType != "image/"+format || strings.ContainsAny(src.Data, "\r\n") {
		return imageInfo{}, false
	}
	decoded := &countingReader{r: base64.NewDecoder(base64.StdEncoding.Strict(), strings.NewReader(src.Data))}
	r := bufio.NewReader(decoded)
	info := imageInfo{width: w, height: h}
	switch format {
	case "png":
		animated, err := pngAnimated(r)
		if err != nil {
			return imageInfo{}, false
		}
		info.animated = animated
	case "gif":
		info.animated = gifFrames(r) != 1
	case "webp":
		head, err := r.Peek(21)
		info.animated = err == nil && string(head[12:16]) == "VP8X" && head[20]&0x02 != 0
	}
	if _, err := io.Copy(io.Discard, r); err != nil {
		return imageInfo{}, false
	}
	info.size = decoded.n
	return info, true
}

// errNoImageData marks a PNG whose chunks end before its first IDAT.
var errNoImageData = errors.New("acp: PNG without image data")

// pngAnimated walks the chunks before the first IDAT. An APNG animates when
// its acTL announces any frame count but one, or a single frame that is not
// the default image: no fcTL precedes IDAT then. A second acTL counts as
// animated. A PNG whose data or IEND comes before the first IDAT is
// malformed.
func pngAnimated(r *bufio.Reader) (bool, error) {
	var header [8]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return false, err
	}
	frames, defaultFrame := -1, false
	for {
		if _, err := io.ReadFull(r, header[:]); err != nil {
			return false, err
		}
		size := int64(binary.BigEndian.Uint32(header[:4]))
		switch string(header[4:]) {
		case "IDAT":
			return frames >= 0 && (frames != 1 || !defaultFrame), nil
		case "IEND":
			return false, errNoImageData
		case "fcTL":
			defaultFrame = true
		case "acTL":
			announced := 0
			if size == 8 && frames < 0 {
				var data [4]byte
				if _, err := io.ReadFull(r, data[:]); err != nil {
					return false, err
				}
				announced, size = int(binary.BigEndian.Uint32(data[:])), 4
			}
			frames = announced
		}
		if _, err := io.CopyN(io.Discard, r, size+4); err != nil {
			return false, err
		}
	}
}

// gifFrames counts a GIF's image descriptors up to its trailer. A block it
// cannot walk, or data that ends before the trailer, yields zero.
func gifFrames(r *bufio.Reader) int {
	// The header and the logical screen descriptor, then its color table.
	var screen [13]byte
	if _, err := io.ReadFull(r, screen[:]); err != nil || !skipColorTable(r, screen[10]) {
		return 0
	}
	frames := 0
	for {
		introducer, err := r.ReadByte()
		if err != nil {
			return 0
		}
		switch introducer {
		case 0x3b:
			return frames
		case 0x21:
			if _, err := r.ReadByte(); err != nil {
				return 0
			}
		case 0x2c:
			var descriptor [9]byte
			if _, err := io.ReadFull(r, descriptor[:]); err != nil || !skipColorTable(r, descriptor[8]) {
				return 0
			}
			// The LZW minimum code size precedes the data sub-blocks.
			if _, err := r.ReadByte(); err != nil {
				return 0
			}
			frames++
		default:
			return 0
		}
		for {
			n, err := r.ReadByte()
			if err != nil {
				return 0
			}
			if n == 0 {
				break
			}
			if _, err := r.Discard(int(n)); err != nil {
				return 0
			}
		}
	}
}

// skipColorTable skips the color table a GIF descriptor's packed field
// announces.
func skipColorTable(r *bufio.Reader, packed byte) bool {
	if packed&0x80 == 0 {
		return true
	}
	_, err := r.Discard(3 << (packed&7 + 1))
	return err == nil
}

type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}
