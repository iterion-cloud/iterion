package forge

import (
	"context"
	"errors"
)

// ErrUnsupportedRead marks a run read the provider does not serve in the
// shape asked (Forgejo has no review thread by discussion id). The server
// answers it typed "unsupported", like a provider without the interface.
var ErrUnsupportedRead = errors.New("forge: read not supported by this provider")

// The optional READ capabilities the server serves a run through its
// per-run publish grant (pkg/server forge_run_reads.go): the discussion of a
// pull request, the issues a pull request closes, and the gate history a
// dependency guard decides a carry on. A run holds no forge credential for
// them; the server reads with the connection's own client, bounded, and a
// provider that does not implement one answers typed "unsupported". Like
// IssueClient and PullClient they are separate, type-asserted interfaces.

// Thread comment kinds.
const (
	// ThreadKindReview is an inline comment on the diff, or a reply in its
	// thread (GitHub review comments).
	ThreadKindReview = "review"
	// ThreadKindConversation is a comment on the pull request's own
	// conversation (GitHub and Forgejo issue comments, GitLab MR notes).
	ThreadKindConversation = "conversation"
)

// ThreadComment is one comment of a pull request's discussion as a run
// reads it.
type ThreadComment struct {
	ID string `json:"id"`
	// Kind is ThreadKindReview or ThreadKindConversation.
	Kind string `json:"kind"`
	// DiscussionID is the thread the comment belongs to, when the provider
	// names one: a GitLab discussion id, a GitHub review thread's root id.
	DiscussionID string `json:"discussion_id,omitempty"`
	// InReplyTo is the comment this one answers, when the provider says.
	InReplyTo string `json:"in_reply_to,omitempty"`
	// Path is the file an inline comment anchors on.
	Path      string `json:"path,omitempty"`
	Body      string `json:"body"`
	Author    string `json:"author,omitempty"`
	CreatedAt string `json:"created_at,omitempty"`
	// BodyTruncated says the server cut Body to its per-comment bound.
	BodyTruncated bool `json:"body_truncated,omitempty"`
}

// PullThreadQuery selects what ListPullThread reads.
type PullThreadQuery struct {
	// DiscussionID narrows the read to one thread: a GitLab discussion, or a
	// GitHub review thread named by its root comment id. Empty reads the
	// pull request's conversation.
	DiscussionID string
	// MaxComments bounds the read; the provider stops once it holds more
	// than this many and reports the thread incomplete. Must be positive.
	MaxComments int
}

// PullThreadReader reads a pull request's discussion, oldest first. complete
// is false when the thread holds more than q.MaxComments comments: comments
// then carries the first q.MaxComments.
type PullThreadReader interface {
	ListPullThread(ctx context.Context, repo string, number int, q PullThreadQuery) (comments []ThreadComment, complete bool, err error)
}

// ClosingIssuesReader names the issues of repo a pull request formally
// closes (GitHub closingIssuesReferences, GitLab closes_issues), at most max
// of them. Issues of another repository are left out: a run's grant reads
// its own repository only. complete is false when the pull request closes
// more than max issues.
type ClosingIssuesReader interface {
	ClosingIssueNumbers(ctx context.Context, repo string, number, max int) (numbers []int, complete bool, err error)
}

// GateViewer is the identity a connection's credential speaks as: the
// account a gate status and a review the server publishes are authored by.
type GateViewer struct {
	Login string `json:"login"`
	// ID is the account's numeric id; nil when the forge names none.
	ID *int64 `json:"id"`
}

// GateReview is one review of a pull request with its edit record.
type GateReview struct {
	URL  string `json:"url"`
	Body string `json:"body"`
	// LastEditedAt is when the review was last edited; nil when never.
	LastEditedAt *string `json:"last_edited_at"`
	EditorLogin  string  `json:"editor_login,omitempty"`
	AuthorLogin  string  `json:"author_login,omitempty"`
	// AuthorID is the author's numeric id; nil when the forge names none.
	AuthorID *int64 `json:"author_id"`
}

// GateStatus is one commit status: its id, check, state, description, link
// and the numeric id of the account that wrote it (nil when not served).
type GateStatus struct {
	ID          *int64 `json:"id"`
	Context     string `json:"context"`
	State       string `json:"state"`
	Description string `json:"description"`
	TargetURL   string `json:"target_url"`
	CreatorID   *int64 `json:"creator_id"`
}

// CombinedStatus is the forge's current status per check on one commit.
type CombinedStatus struct {
	State      string       `json:"state"`
	TotalCount int          `json:"total_count"`
	Statuses   []GateStatus `json:"statuses"`
}

// RollupContext is one entry of a commit's check rollup: a StatusContext
// (Context, State) or a CheckRun (Name, Status, Conclusion, DatabaseID,
// AppID). IsRequired is nil when the forge does not say.
type RollupContext struct {
	Typename   string `json:"typename"`
	Context    string `json:"context,omitempty"`
	State      string `json:"state,omitempty"`
	Name       string `json:"name,omitempty"`
	Status     string `json:"status,omitempty"`
	Conclusion string `json:"conclusion,omitempty"`
	DatabaseID *int64 `json:"database_id,omitempty"`
	AppID      *int64 `json:"app_id,omitempty"`
	IsRequired *bool  `json:"is_required"`
}

// CheckRollup is the check rollup of a pull request's head commit, read
// whole.
type CheckRollup struct {
	OID        string          `json:"oid"`
	TotalCount int             `json:"total_count"`
	Contexts   []RollupContext `json:"contexts"`
}

// GateHistoryReader reads what a gating bot decides a verdict carry on: who
// the credential speaks as, a pull request's reviews with their edit record,
// a commit's statuses with their authors, and the head's check rollup. Every
// list is read whole or refused with ErrIncompleteRead, never truncated.
type GateHistoryReader interface {
	GateViewer(ctx context.Context) (GateViewer, error)
	PullReviewHistory(ctx context.Context, repo string, number, maxPages int) ([]GateReview, error)
	CombinedCommitStatus(ctx context.Context, repo, sha string) (CombinedStatus, error)
	CommitStatusHistory(ctx context.Context, repo, sha string, maxPages int) ([]GateStatus, error)
	PullCheckRollup(ctx context.Context, repo string, number, maxPages int) (CheckRollup, error)
}
