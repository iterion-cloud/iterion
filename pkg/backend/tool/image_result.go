package tool

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
	clawtools "github.com/iterion-cloud/iterion/pkg/claw/pkg/api/tools"
)

// reducibleImageProducers are the tools whose image the tool loop may decode
// to reduce it: screenshot, a PNG the tool itself encodes from the display.
// Every other producer's bytes — read_image's are any workspace file — are
// never decoded: a crafted JPEG costs minutes of uncancellable CPU or
// gigabytes to decode under any pixel bound. computer_use is not reduced
// either: the model clicks in the coordinate space of the capture it sees,
// and the tool executes its coordinates on the display unscaled.
var reducibleImageProducers = map[string]bool{"screenshot": true}

// reductionNote is the text block that follows a reduced image; the request
// builder drops it with the image (IsReductionNote).
const reductionNote = "[image %d was reduced to fit this model route's per-image limits: %s]"

// IsReductionNote reports whether text is the note ImageResultContent puts
// after a reduced image.
func IsReductionNote(text string) bool {
	return strings.HasPrefix(text, "[image ") && strings.Contains(text, " was reduced to fit this model route's per-image limits: ")
}

// DecodeImageResult decodes the output of a tool registered with an image
// result (read_image, screenshot, computer_use: clawImageResultAdapter's
// JSON) into the blocks it encodes — once, for a caller that reads the
// result more than once: the content the receiver gets (ImageResultContentOf)
// and the record of what it read.
func DecodeImageResult(output string) (*clawtools.ReadImageResult, error) {
	var res clawtools.ReadImageResult
	if err := json.Unmarshal([]byte(output), &res); err != nil {
		return nil, fmt.Errorf("decode image result: %w", err)
	}
	return &res, nil
}

// ImageBlocks is how many image blocks a decoded image result carries —
// every one of them a refusing route replaced with its refusal (the
// refusal fires at the result's first image and refuses it whole).
// ImageBlocks is how many blocks of the result are images; nothing is 0.
func ImageBlocks(res *clawtools.ReadImageResult) int {
	n := 0
	if res == nil {
		return 0
	}
	for _, b := range res.Blocks {
		if b.Type == "image" {
			n++
		}
	}
	return n
}

// ImageResultContent decodes the output of a tool registered with an image
// result and shapes it into the content of its tool_result
// (ImageResultContentOf).
func ImageResultContent(toolName, output string, policy ImagePolicy) ([]api.ContentBlock, error) {
	res, err := DecodeImageResult(output)
	if err != nil {
		return nil, err
	}
	return ImageResultContentOf(toolName, res, policy)
}

// ImageResultContentOf is ImageResultContent on a result already decoded
// (DecodeImageResult): the description as a text block, then the image
// blocks, so a vision model reads the image itself rather than its base64
// as text.
//
// policy is what the receiver accepts. A text-only receiver gets
// TextOnlyImageMarker in place of each image, unbounded, the image bytes
// dropped. Otherwise a route that refuses images makes any image an
// *ImagesRefusedError. An image's media type is the one its header declares
// (ImageHeader), the producer's kept where the header is unreadable. An
// image over one of the route's per-image
// bounds — its base64 size, or its longer side read from the header alone
// (ImageHeader) — is reduced to fit when toolName is a producer the tool
// loop controls (reducibleImageProducers), a text block saying so following
// it; any other producer's image, or one a reduction cannot fit, is an
// *ImageTooLargeError advising toolName's producer.
//
// A computer_use action other than a capture returns its description alone.
// The output is the tool's own encoding, so a block that is neither text
// nor image, or an empty result, is a defect of the producer, reported as
// an error rather than passed on as text.
func ImageResultContentOf(toolName string, res *clawtools.ReadImageResult, policy ImagePolicy) ([]api.ContentBlock, error) {
	content := make([]api.ContentBlock, 0, len(res.Blocks)+1)
	if res.Description != "" {
		content = append(content, api.ContentBlock{Type: "text", Text: res.Description})
	}
	for i, b := range res.Blocks {
		switch b.Type {
		case "text":
			if b.Text != "" {
				content = append(content, api.ContentBlock{Type: "text", Text: b.Text})
			}
		case "image":
			if b.Source == nil {
				return nil, fmt.Errorf("image result block %d has no source", i)
			}
			if policy.TextOnly {
				content = append(content, api.ContentBlock{Type: "text", Text: TextOnlyImageMarker})
				continue
			}
			if policy.Acceptance == ImagesRefused {
				return nil, &ImagesRefusedError{Tool: toolName, Route: policy.Route, Description: res.Description}
			}
			src, note := b.Source, ""
			w, h, format, headerOK := ImageHeader(src)
			if mt := "image/" + format; format != "" && src.MediaType != mt {
				fixed := *src
				fixed.MediaType = mt
				src = &fixed
			}
			var over, env string
			if max, knobs := policy.EffectiveMaxImageBytes(); max > 0 && len(src.Data) > max {
				over, env = fmt.Sprintf("is %d bytes of base64, over the %d this model route accepts per image", len(src.Data), max), knobs
			} else if side := policy.MaxImageSide; side > 0 && headerOK && (w > side || h > side) {
				over, env = fmt.Sprintf("is %dx%d pixels, over the %d-pixel side this model route accepts", w, h, side), EnvImageMaxSide
			} else if side > 0 && !headerOK && format != "" {
				over, env = fmt.Sprintf("is a %s whose size its header does not give within %d bytes, so it cannot be held to the %d-pixel side this model route accepts", format, headerPrefixBytes, side), EnvImageMaxSide
			}
			if over != "" {
				if !reducibleImageProducers[toolName] {
					return nil, &ImageTooLargeError{Tool: toolName, Block: i, Over: over, Env: env}
				}
				max, _ := policy.EffectiveMaxImageBytes()
				fitted, desc, err := fitImageBase64(src, max, policy.MaxImageSide, policy.MaxDecodePixels)
				if err != nil {
					return nil, &ImageTooLargeError{Tool: toolName, Block: i, Over: over, Env: env, Cause: err}
				}
				src = fitted
				note = fmt.Sprintf(reductionNote, i, desc)
			}
			content = append(content, api.ContentBlock{Type: "image", Source: src})
			if note != "" {
				content = append(content, api.ContentBlock{Type: "text", Text: note})
			}
		default:
			return nil, fmt.Errorf("image result block %d has type %q, want text or image", i, b.Type)
		}
	}
	if len(content) == 0 {
		return nil, fmt.Errorf("image result carries neither a description nor a block")
	}
	return content, nil
}

// ImageResultAsRead is the tool's own encoding of the answer a receiver that
// takes images reads — the answer the conversation keeps, and so the one a
// record of the call shows. content is ImageResultContentOf's shaping of
// res. Where the door reduced an image, the result is returned with the
// reduced image in place of the original and its note after it: the original
// reaches no one. Where nothing was reduced, the result is "": the tool's
// own output already is that answer. A reduction is known by the image's
// bytes, never by the shape of a text block: a producer's own text, a media
// type set from the header, or a text block the door dropped change no
// image, and the record stays the tool's output as it returned it.
func ImageResultAsRead(res *clawtools.ReadImageResult, content []api.ContentBlock) string {
	if res == nil || !imageResultReduced(res.Blocks, content) {
		return ""
	}
	blocks := content
	if res.Description != "" {
		if len(blocks) == 0 {
			return ""
		}
		blocks = blocks[1:]
	}
	asRead, err := json.Marshal(clawtools.ReadImageResult{Description: res.Description, Blocks: blocks})
	if err != nil {
		return ""
	}
	return string(asRead)
}

// imageResultReduced reports whether read — what a receiver holds of
// produced — carries an image whose bytes are not the producer's: the door
// reduced it. The images are paired in order and the answer is given at the
// first pair whose bytes differ. Where no pair differed and the read images
// run out before the produced ones, nothing was reduced: a text-only
// receiver holds no image at all. A pair whose source is missing on either
// side is passed over, its bytes beyond compare.
func imageResultReduced(produced, read []api.ContentBlock) bool {
	var readImages []*api.ImageSource
	for _, c := range read {
		if c.Type == "image" {
			readImages = append(readImages, c.Source)
		}
	}
	k := 0
	for _, b := range produced {
		if b.Type != "image" {
			continue
		}
		if k == len(readImages) {
			return false
		}
		if b.Source != nil && readImages[k] != nil && b.Source.Data != readImages[k].Data {
			return true
		}
		k++
	}
	return false
}
