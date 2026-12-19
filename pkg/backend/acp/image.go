package acp

import (
	"encoding/base64"
	"encoding/json"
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
		w, h, format, ok := tool.ImageHeader(src)
		if !ok || w <= 0 || h <= 0 || src.MediaType != "image/"+format {
			return nil, p.unsupported("image format or MIME type")
		}
		// Header inspection alone cannot detect malformed base64 after the
		// first bytes. Stream the full encoding without allocating pixels.
		decoder := base64.NewDecoder(base64.StdEncoding.Strict(), strings.NewReader(src.Data))
		if _, err := io.Copy(io.Discard, decoder); err != nil || strings.ContainsAny(src.Data, "\r\n") {
			return nil, p.unsupported("malformed image data")
		}
		*images = append(*images, promptImage{Type: "image", MIMEType: src.MediaType, Data: src.Data})
		out[i] = api.ContentBlock{Type: "image_reference", ID: strconv.Itoa(len(*images))}
	}
	return out, nil
}
