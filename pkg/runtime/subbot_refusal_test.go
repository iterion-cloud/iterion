package runtime

import (
	"errors"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/retrypolicy"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// A structural refusal of a subbot child is IR_UNLOADABLE, a code no retry
// layer re-drives, reads as the untyped `message: cause` error it types, and
// keeps its cause for errors.Is.
func TestSubbotChildRefusal(t *testing.T) {
	cause := errors.New("the child workflow declares `worktree: none`")
	err := SubbotChildRefusal(`subbot "child.bot"`, cause)
	var re *RuntimeError
	if !errors.As(err, &re) || re.Code != store.FailureIRUnloadable {
		t.Fatalf("refusal = %#v, want a RuntimeError coded IR_UNLOADABLE", err)
	}
	if !retrypolicy.IsDeterministic(re.Code) {
		t.Fatalf("%s is not deterministic in pkg/retrypolicy: a retry layer would re-drive the refusal", re.Code)
	}
	if want := "[IR_UNLOADABLE] subbot \"child.bot\": the child workflow declares `worktree: none`"; err.Error() != want {
		t.Fatalf("refusal reads %q, want %q", err.Error(), want)
	}
	if !errors.Is(err, cause) {
		t.Fatal("the refusal dropped its cause from the chain")
	}
	if got := SubbotChildRefusal("subbot recursion too deep (>8)", nil).Error(); got != "[IR_UNLOADABLE] subbot recursion too deep (>8)" {
		t.Fatalf("a causeless refusal reads %q", got)
	}
}
