package forge

import (
	"context"
	"errors"
)

// ErrUnsupportedWrite marks a run write the provider does not serve in the
// shape asked (Forgejo has no reply inside a review thread). The server
// answers it typed "unsupported", like a provider without the interface.
var ErrUnsupportedWrite = errors.New("forge: write not supported by this provider")

// The optional WRITE capabilities the server serves a run through its
// per-run publish grant (pkg/server forge_run_writes.go), on top of
// IssueClient and PullClient: a reply in a pull request's discussion, and the
// two reads opening a pull request decides on. A run holds no forge
// credential for them; the server writes with the connection's own client.
// Like the run reads they are separate, type-asserted interfaces.

// PullThreadReplier posts in the discussion of pull request number: inside
// the review thread discussionID names (a GitHub review comment id, a GitLab
// discussion id), or on the pull request's conversation when discussionID is
// empty. A provider without threads refuses a discussion id with
// ErrUnsupportedWrite rather than posting elsewhere.
type PullThreadReplier interface {
	ReplyPullThread(ctx context.Context, repo string, number int, discussionID, body string) (CommentRef, error)
}

// PullOpener holds the reads opening a pull request decides on: the
// repository's default branch (the one target a run opens onto), and the open
// pull request whose head is branch head of repo itself onto base — never a
// fork's branch of the same name.
type PullOpener interface {
	DefaultBranch(ctx context.Context, repo string) (string, error)
	FindOpenPull(ctx context.Context, repo, head, base string) (PullRef, bool, error)
}
