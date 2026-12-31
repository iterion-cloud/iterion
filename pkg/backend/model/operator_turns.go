package model

import (
	"slices"

	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
)

// operatorTurns records, in order, the operator turns the inbox delivered to
// one Execute. The inbox hands a message out once, and a retry can start from
// a history that does not hold it: the node's carried conversation, its prompt
// alone, or a capture made before the message arrived. Such a retry presents
// the missing turns again (missing), or the next completed call would
// acknowledge a message no completed conversation holds.
//
// The compaction that answers a refused request can also fold a turn into a
// summary that drops its text (unfold).
//
// An Execute is sequential, so the record takes no lock. A nil record, that of
// a node without an inbox, holds nothing.
type operatorTurns struct {
	turns []api.Message
	// session and progress are how many turns the run's session store and the
	// ACP tool progress hold, as this Execute last wrote them.
	session, progress int
}

func (t *operatorTurns) add(turn api.Message) {
	if t != nil {
		t.turns = append(t.turns, turn)
	}
}

func (t *operatorTurns) inSession() int {
	if t == nil {
		return 0
	}
	return t.session
}

func (t *operatorTurns) inProgress() int {
	if t == nil {
		return 0
	}
	return t.progress
}

// missing is opts, whose conversation holds the first held turns, completed
// with the others. The attempt that drained them had its prompt screened, and
// the operator's turns are not the node's prompt: the UserPromptSubmit hook
// does not run on them.
func (t *operatorTurns) missing(opts GenerationOptions, held int) GenerationOptions {
	if t != nil && held < len(t.turns) {
		opts.SkipUserPromptSubmit = true
	}
	opts.Messages = t.completed(opts.Messages, held)
	return opts
}

// completed is messages, which holds the first held turns, with the others
// appended.
func (t *operatorTurns) completed(messages []api.Message, held int) []api.Message {
	if t == nil || held >= len(t.turns) {
		return messages
	}
	return append(slices.Clone(messages), t.turns[held:]...)
}

// unfold puts back whole the turns that messages did not answer and that its
// compaction folded. An answered turn has done its work and stays folded: sent
// again, it could have its action done twice. A compaction keeps the end of a
// conversation, so the folded turns come before the ones it kept; with none
// kept, they end the conversation.
func (t *operatorTurns) unfold(messages, compacted []api.Message) []api.Message {
	if t == nil {
		return compacted
	}
	owed, _ := t.unanswered(messages)
	kept, at := t.unanswered(compacted)
	last := len(t.turns)
	return slices.Insert(slices.Clone(compacted), at, t.turns[last-owed:last-kept]...)
}

// unanswered counts the turns messages holds after its last reply, the last
// ones recorded, and says where the first of them is: past the end with none.
// A reply the conversation does not hold answers nothing. A turn is known by
// the text that opens it: a loop joins its own instructions after that text
// (withToolUseInstruction, tool.EnsureNarrowingNotice).
func (t *operatorTurns) unanswered(messages []api.Message) (n, at int) {
	at = len(messages)
	for i := len(messages) - 1; i >= 0 && n < len(t.turns) && messages[i].Role != "assistant"; i-- {
		if content := messages[i].Content; len(content) > 0 && content[0].Text == t.turns[len(t.turns)-1-n].Content[0].Text {
			n, at = n+1, i
		}
	}
	return n, at
}

// heldOperatorTurns says that a conversation holds the first n turns of a
// record.
type heldOperatorTurns struct {
	of *operatorTurns
	n  int
}

// held is for the conversation going on, which holds every turn recorded so
// far.
func (t *operatorTurns) held() heldOperatorTurns {
	if t == nil {
		return heldOperatorTurns{}
	}
	return heldOperatorTurns{of: t, n: len(t.turns)}
}

func (h heldOperatorTurns) storedInSession() {
	if h.of != nil {
		h.of.session = h.n
	}
}

func (h heldOperatorTurns) keptInProgress() {
	if h.of != nil {
		h.of.progress = h.n
	}
}
