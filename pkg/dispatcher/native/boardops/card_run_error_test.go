package boardops

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/dispatcher/native"
)

const toolParkKey = "fp-tool-capped"

// The board tools are the path that reaches an LLM: a card's copy of its
// run's Error, stamped by a runner that named a capped key, reaches it
// unnamed.
func TestNoBoardToolResultCarriesACardsRunErrorKey(t *testing.T) {
	s := newStore(t)
	iss, err := s.Create(native.Issue{Title: "a card whose run parked", State: "ready"})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := s.SetLastRun(iss.ID, "run-1", ""); err != nil {
		t.Fatalf("SetLastRun: %v", err)
	}
	legacy := "parked: the capacity place its admission reserved on " + toolParkKey + " was taken while the queue redelivered it"
	if err := s.SetRunOutcome(iss.ID, "run-1", "failed_resumable", legacy, "CRED_SLOT_WAIT", time.Now()); err != nil {
		t.Fatalf("SetRunOutcome: %v", err)
	}
	caps := NewCapabilities(strings.Join(AllCapabilities(), ","))
	for _, call := range []struct{ tool, args string }{
		{"get_issue", `{"id":"` + iss.ID + `"}`},
		{"list_issues", `{}`},
	} {
		res, err := Call(s, caps, call.tool, json.RawMessage(call.args))
		if err != nil {
			t.Fatalf("%s: %v", call.tool, err)
		}
		if strings.Contains(string(res), toolParkKey) {
			t.Fatalf("%s hands the capped key to its caller: %s", call.tool, res)
		}
		if !strings.Contains(string(res), "one of its capped credentials") {
			t.Fatalf("%s lost the park's sentence: %s", call.tool, res)
		}
	}
}
