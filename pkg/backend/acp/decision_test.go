package acp

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
)

func TestDecisionValidatesWholeBatchBeforeDispatch(t *testing.T) {
	// Both sides of the comparison have to remain exact, including the
	// schema's const. Adjacent integers above 2^53 collapse through float64.
	const exact = `{"n":9007199254740993}`
	const call = `{"name":"read","arguments":` + exact + `}`
	const one = `{"calls":[` + call + `]}`
	const two = `{"calls":[` + call + `,` + call + `]}`
	const text = `{"text":"answer"}`
	var schema api.InputSchema
	if err := json.Unmarshal([]byte(`{"type":"object","required":["n"],"properties":{"n":{"type":"integer","const":9007199254740993}},"additionalProperties":false}`), &schema); err != nil {
		t.Fatal(err)
	}
	read := api.Tool{Name: "read", InputSchema: schema}
	tools := []api.Tool{read, {Name: "other", InputSchema: schema}}
	named := &api.ToolChoice{Type: "tool", Name: "read"}
	anyTool := &api.ToolChoice{Type: "any"}
	none := &api.ToolChoice{Type: "none"}

	for _, tc := range []struct {
		name   string
		choice *api.ToolChoice
		answer string
		want   int
	}{
		{"exact", nil, one, 1},
		{"named", named, one, 1},
		{"named_requires_one", named, two, 0},
		{"named_excludes_other_offered_tool", named, `{"calls":[{"name":"other","arguments":` + exact + `}]}`, 0},
		{"named_excludes_text", named, text, 0},
		{"any_requires_tool", anyTool, text, 0},
		{"any_allows_batch", anyTool, two, 2},
		{"auto_allows_batch", &api.ToolChoice{Type: "auto"}, two, 2},
		{"none_requires_text", none, one, 0},
		{"none_accepts_text", none, text, 1},
		{"unknown_choice", &api.ToolChoice{Type: "unknown"}, one, 0},
		{"off_by_one", nil, `{"calls":[{"name":"read","arguments":{"n":9007199254740992}}]}`, 0},
		{"required", nil, `{"calls":[{"name":"read","arguments":{}}]}`, 0},
		{"wrong_type", nil, `{"calls":[{"name":"read","arguments":{"n":"9007199254740993"}}]}`, 0},
		{"extra_property", nil, `{"calls":[{"name":"read","arguments":{"n":9007199254740993,"other":true}}]}`, 0},
		{"invalid_second", nil, `{"calls":[` + call + `,{"name":"read","arguments":{}}]}`, 0},
		{"unoffered_second", nil, `{"calls":[` + call + `,{"name":"absent","arguments":` + exact + `}]}`, 0},
		{"duplicate_argument", nil, `{"calls":[{"name":"read","arguments":{"n":0,"n":9007199254740993}}]}`, 0},
		{"duplicate_name", nil, `{"calls":[{"name":"other","name":"read","arguments":` + exact + `}]}`, 0},
		{"duplicate_text", nil, `{"text":"first","text":"answer"}`, 0},
		{"supplied_id", nil, `{"calls":[{"id":"mine","name":"read","arguments":` + exact + `}]}`, 0},
		{"both", nil, `{"calls":[` + call + `],"text":"answer"}`, 0},
		{"multiple_answers", nil, text + one, 0},
		{"empty_text", nil, `{"text":" "}`, 0},
		{"empty_batch", nil, `{"calls":[]}`, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := api.CreateMessageRequest{Tools: tools, ToolChoice: tc.choice,
				Messages: []api.Message{{Content: []api.ContentBlock{{ID: "acp_1"}, {ToolUseID: "acp_2"}}}}}
			blocks, err := turnBlocks(t.Context(), req, tc.answer)
			if tc.want == 0 {
				if !errors.Is(err, ErrProtocol) || len(blocks) != 0 {
					t.Fatalf("refusal exposed %d blocks, err=%v", len(blocks), err)
				}
				return
			}
			if err != nil || len(blocks) != tc.want {
				t.Fatalf("got %d blocks, err=%v", len(blocks), err)
			}
			if tc.answer == text {
				if blocks[0] != (decisionBlock{data: "answer"}) {
					t.Fatal("text changed or acquired a tool identity")
				}
				return
			}
			seen := map[string]bool{"acp_1": true, "acp_2": true}
			for _, b := range blocks {
				if b.name != "read" || b.data != exact || b.id == "" || seen[b.id] {
					t.Fatal("call identity reused or exact argument changed")
				}
				seen[b.id] = true
			}
		})
	}
	if blocks, err := turnBlocks(t.Context(), api.CreateMessageRequest{Tools: []api.Tool{read, read}}, one); !errors.Is(err, ErrProtocol) || len(blocks) != 0 {
		t.Fatal("duplicate tool declarations admitted")
	}
}
