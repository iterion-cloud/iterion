package model

import (
	"context"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/backend/tool"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api/hooks"
)

// imageOutcome.eventOutput, receiver by receiver (#3805): on a refusing
// route the event records the text shapeToolOutcome hands the model and the
// images the route replaced; to a text-only program the text toolResultText
// hands it, never the image bytes; on a taking route the tool's output as it
// returned it. The end-to-end witnesses stand the three doors up (a
// generation, a relay, a program); this table pins each answer on its own,
// and that one decode serves the event and the tool_result: the content the
// model gets is the outcome's, not a second shaping.
func TestImageOutcome_EventOutput(t *testing.T) {
	t.Parallel()
	const picture = `{"description":"diagram.png","blocks":[{"type":"text","text":"a caption"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"QUJD"}}]}`
	refusing := tool.ImagePolicy{Route: "openai_compatible/scaleway/glm-5.3", Acceptance: tool.ImagesRefused}
	taking := tool.ImagePolicy{Route: "openai_compatible/scaleway/mistral-small-3.2-24b-instruct-2506"}
	textOnly := taking
	textOnly.TextOnly = true
	for _, tc := range []struct {
		name     string
		output   string
		policy   tool.ImagePolicy
		wantText []string
		banned   []string
		refused  int
	}{
		{"a refusing route: the refusal, every image counted", picture, refusing,
			[]string{"tool error: read_image returned an image result the model cannot receive", "does not accept images", "diagram.png"},
			[]string{"QUJD", "a caption"}, 1},
		{"a text-only program: the description, the caption and the marker", picture, textOnly,
			[]string{"diagram.png", "a caption", tool.TextOnlyImageMarker}, []string{"QUJD", "tool error"}, 0},
		{"a route that takes images: the tool's output as it returned it", picture, taking,
			[]string{`"type":"image"`, "QUJD", "a caption"}, nil, 0},
		{"a route that takes images, a captioned output not in Go's own encoding: as it returned it, byte for byte",
			`{"description":"diagram.png", "blocks": [ {"type":"text","text":"a caption"}, {"type":"image","source":{"type":"base64","media_type":"image/png","data":"QUJD"}} ]}`,
			taking, []string{`"blocks": [ {"type":"text"`, "QUJD"}, nil, 0},
		{"a route that takes images, a note-shaped caption the producer wrote: as it returned it, byte for byte",
			`{"description":"diagram.png","blocks": [ {"type":"text","text":"[image 0 was reduced to fit this model route's per-image limits: x]"}, {"type":"image","source":{"type":"base64","media_type":"image/png","data":"QUJD"}} ]}`,
			taking, []string{`"blocks": [ {"type":"text"`, "QUJD"}, nil, 0},
		{"an undecodable output: the tool error, no image refused", `{oops`, taking,
			[]string{"tool error: read_image", "decode image result"}, []string{"tool error: read_image returned an image result the model cannot receive: {oops"}, 0},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			out := shapeImageOutcome("read_image", tc.output, tc.policy)
			got, n := out.eventOutput(tc.output)
			for _, want := range tc.wantText {
				if !strings.Contains(got, want) {
					t.Errorf("the event's output %.200q does not carry %q", got, want)
				}
			}
			for _, banned := range tc.banned {
				if strings.Contains(got, banned) {
					t.Errorf("the event's output carries %q: %.200q", banned, got)
				}
			}
			if n != tc.refused {
				t.Errorf("images refused = %d, want %d", n, tc.refused)
			}
			// The same shaping is the tool_result's: the model (or the
			// program) reads the text the event names, and the content is
			// not shaped a second time.
			block, err := shapeToolOutcome(context.Background(), hooks.NewRunner(), toolUseBlock{ID: "img-1", Name: "read_image"}, nil, tc.output, nil, out)
			if err != nil {
				t.Fatalf("shape outcome: %v", err)
			}
			if out.err == nil {
				if len(block.Content) == 0 || len(block.Content) != len(out.content) {
					t.Fatalf("the tool_result's content is not the outcome's: %+v vs %+v", block.Content, out.content)
				}
			}
			read := toolResultText(block)
			if out.err != nil {
				read = charToolResultText(t, block)
			}
			if !tc.policy.TextOnly && out.err == nil {
				// a route that takes images: the model reads the blocks, the event the tool's output as it returned it
				if got != tc.output {
					t.Errorf("the event's output %.200q is not the tool's output as it returned it: %.200q", got, tc.output)
				}
				return
			}
			if read != got {
				t.Errorf("the event's output %.200q is not what the receiver read: %.200q", got, read)
			}
		})
	}
}

// A refusal fires at the result's first image and refuses the whole result:
// the count is the images it replaced — the text blocks beside them are
// not images. Mutant — ImageBlocks counting every block: 3 here.
func TestImageOutcome_ARefusalCountsTheImagesAlone(t *testing.T) {
	t.Parallel()
	out := shapeImageOutcome("read_image", `{"description":"d","blocks":[{"type":"text","text":"one"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"QUJD"}},{"type":"text","text":"two"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"QUJD"}}]}`,
		tool.ImagePolicy{Acceptance: tool.ImagesRefused})
	if out.err == nil {
		t.Fatal("a refusing route shaped an image result without an error")
	}
	if out.refused != 2 {
		t.Errorf("images refused = %d, want the two images, not the two text blocks", out.refused)
	}
}
