package recovery

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/backend/model"
	"github.com/iterion-cloud/iterion/pkg/retrypolicy"
	"github.com/iterion-cloud/iterion/pkg/runtime"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// A run fork's replay the claw backend refused is the resume spec's failure:
// it classifies RESUME_INVALID in process and as the sandbox crossing relays
// it, the recipe never retries it in-run — the retry would run the node
// without the pinned conversation its first execution spent — and no
// automatic resume re-drives it. The same words without the type are an
// ordinary failure.
func TestForkReplayRefusalIsResumeInvalidAndNeverRetried(t *testing.T) {
	const words = `claw backend: node "work": resume conversation names no pending tool_use ID and does not replay as is: it ends on a "assistant" message`
	for name, err := range map[string]error{
		"in process": fmt.Errorf("model: node %q: %w", "work",
			&model.ForkReplayRefusal{Kind: model.ForkReplayCommandTool, Err: fmt.Errorf("claw backend: node %q: %w", "work", model.ErrForkReplayDropsCommandNarrowing)}),
		"relayed by the sandbox runner": fmt.Errorf("claw backend: runner: %w (exit: %w)",
			&model.ForkReplayRefusal{Kind: model.ForkReplayConversation, Err: errors.New(words)}, errors.New("exit status 1")),
	} {
		t.Run(name, func(t *testing.T) {
			if got := Classify(err); got != runtime.ErrCodeResumeInvalid {
				t.Fatalf("classification = %s, want %s", got, runtime.ErrCodeResumeInvalid)
			}
			for _, attempts := range []int{0, 1, 10} {
				action, code := Dispatch(DefaultRecipes())(context.Background(), err, func(runtime.ErrorCode) int { return attempts })
				if action.Kind != runtime.RecoveryFailTerminal || code != runtime.ErrCodeResumeInvalid {
					t.Fatalf("attempt %d: action=%+v code=%s, want a terminal RESUME_INVALID", attempts, action, code)
				}
			}
		})
	}
	if !retrypolicy.IsDeterministic(store.FailureResumeInvalid) || retrypolicy.AutoResumable(store.FailureResumeInvalid) {
		t.Fatal("RESUME_INVALID must park the run for an operator")
	}
	if got := Classify(errors.New(words)); got == runtime.ErrCodeResumeInvalid {
		t.Errorf("an untyped error classified %s on its words alone", got)
	}
}

// The type is read before every needle: a refusal's words are the backend's
// or the runner's relayed text, which can quote anything — a node named
// after an HTTP status, a runner's stderr. Each case's words alone classify
// as another code, so a refusal arm read after that needle would hand the
// refusal to a retrying or pausing recipe.
func TestForkReplayRefusalIsReadBeforeTheNeedlesItsWordsMatch(t *testing.T) {
	for _, words := range []string{
		`claw backend: runner: read: connection reset by peer`,
		`claw backend: node "fetch": i/o timeout`,
		`claw backend: runner: openai: API error 401: Provided authentication token is expired`,
		`claw backend: node "parse explicitschema": the replay is refused`,
	} {
		t.Run(words, func(t *testing.T) {
			untyped := Classify(errors.New(words))
			if untyped == runtime.ErrCodeResumeInvalid || untyped == runtime.ErrCodeExecutionFailed {
				t.Fatalf("fixture: %q alone classifies %s, which does not prove the order", words, untyped)
			}
			refusal := fmt.Errorf("claw backend: runner: %w", &model.ForkReplayRefusal{Kind: model.ForkReplayConversation, Err: errors.New(words)})
			if got := Classify(refusal); got != runtime.ErrCodeResumeInvalid {
				t.Errorf("a refusal whose words read %s classifies %s, want %s", untyped, got, runtime.ErrCodeResumeInvalid)
			}
		})
	}
}

// What the operator reads is true of the refusal it explains: a conversation
// refused at one turn may replay at another, while a node that holds the
// `command` tool or persists its session is refused at every turn. The
// recipe's reason and the run's remedy (RemedyOf: the run document, the
// run_failed event, the runner's run_retry_skipped) say the same.
func TestForkReplayRefusalRemedyNamesWhatWasRefused(t *testing.T) {
	for _, tc := range []struct {
		kind      model.ForkReplayRefusalKind
		want      string
		forbidden string
	}{
		{model.ForkReplayConversation, "another turn of the node", "any of its turns"},
		{model.ForkReplayCommandTool, "`command` tool, at any of its turns", "another turn"},
		{model.ForkReplayPersistedSession, "`session: persist` node resumes only on a pending call", "another turn"},
	} {
		t.Run(string(tc.kind), func(t *testing.T) {
			err := fmt.Errorf("model: node %q: %w", "work", &model.ForkReplayRefusal{Kind: tc.kind, Err: errors.New("refused")})
			action, _ := Dispatch(DefaultRecipes())(context.Background(), err, nil)
			rtErr := &runtime.RuntimeError{Code: runtime.ErrCodeResumeInvalid, NodeID: "work", Message: `node "work" execution failed: ` + err.Error(), Cause: err}
			hint := runtime.RemedyOf(rtErr).Hint
			for what, text := range map[string]string{"recipe reason": action.Reason, "remedy": hint} {
				if !strings.Contains(text, tc.want) || strings.Contains(text, tc.forbidden) || !strings.Contains(text, "iterion will not retry this by itself") {
					t.Errorf("%s = %q, want it to say %q and not %q", what, text, tc.want, tc.forbidden)
				}
			}
		})
	}
	// The remedy follows the recorded code: a refusal another verdict
	// decided (an undecided effect) keeps that verdict's remedy.
	refusal := &model.ForkReplayRefusal{Kind: model.ForkReplayConversation, Err: errors.New("refused")}
	if hint := runtime.RemedyOf(&runtime.RuntimeError{Code: runtime.ErrCodeAmbiguousEffect, Cause: refusal}).Hint; strings.Contains(hint, "fork") {
		t.Errorf("an AMBIGUOUS_EFFECT carrying a refusal reads the fork's remedy: %q", hint)
	}
	// A RESUME_INVALID that is no fork's refusal reads no fork's remedy.
	if hint := runtime.RemedyOf(&runtime.RuntimeError{Code: runtime.ErrCodeResumeInvalid, Cause: errors.New("quota change not applied")}).Hint; hint != "" {
		t.Errorf("a RESUME_INVALID without a refusal reads a remedy: %q", hint)
	}
	if action := ResumeInvalidRecipe().Apply(context.Background(), &runtime.RuntimeError{Code: runtime.ErrCodeResumeInvalid}, 0); action.Kind != ActionFailTerminal || strings.Contains(action.Reason, "fork") {
		t.Errorf("a RESUME_INVALID without a refusal: %+v, want a terminal action naming no fork", action)
	}
}
