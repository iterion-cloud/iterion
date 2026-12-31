package forgejo

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/iterion-cloud/iterion/pkg/forge"
)

// The run writes the server serves through a run's publish grant
// (forge.PullThreadReplier, forge.PullOpener). Forgejo has no reply inside a
// review thread through its API: a discussion id is refused rather than the
// reply posted on the conversation.

var (
	_ forge.PullThreadReplier = (*AdminClient)(nil)
	_ forge.PullOpener        = (*AdminClient)(nil)
)

// ReplyPullThread comments on the pull request's conversation; a discussion
// id is refused with forge.ErrUnsupportedWrite.
func (c *AdminClient) ReplyPullThread(ctx context.Context, repo string, number int, discussionID, body string) (forge.CommentRef, error) {
	if strings.TrimSpace(discussionID) != "" {
		return forge.CommentRef{}, fmt.Errorf("%w: forgejo: no reply inside a review thread; reply on the pull request's conversation", forge.ErrUnsupportedWrite)
	}
	return c.CommentIssue(ctx, repo, number, body)
}

// DefaultBranch reads the repository's default branch.
func (c *AdminClient) DefaultBranch(ctx context.Context, repo string) (string, error) {
	var info struct {
		DefaultBranch string `json:"default_branch"`
	}
	code, err := c.do(ctx, http.MethodGet, "/repos/"+repo, nil, &info)
	if err != nil {
		return "", err
	}
	if code != http.StatusOK {
		return "", statusErr("GET repository", code)
	}
	if b := strings.TrimSpace(info.DefaultBranch); b != "" {
		return b, nil
	}
	return "", fmt.Errorf("forgejo: repository %s names no default branch", repo)
}

// FindOpenPull reads the pull request from branch head onto base
// (GET /repos/{repo}/pulls/{base}/{head}); a closed one, or one whose head
// lives in another repository, is not an open pull request of this head.
func (c *AdminClient) FindOpenPull(ctx context.Context, repo, head, base string) (forge.PullRef, bool, error) {
	var p forgejoPull
	// The head is the route's trailing wildcard: a branch with slashes keeps
	// them, each segment escaped.
	segs := strings.Split(head, "/")
	for i, seg := range segs {
		segs[i] = url.PathEscape(seg)
	}
	path := "/repos/" + repo + "/pulls/" + url.PathEscape(base) + "/" + strings.Join(segs, "/")
	code, err := c.do(ctx, http.MethodGet, path, nil, &p)
	if err != nil {
		return forge.PullRef{}, false, err
	}
	switch {
	case code == http.StatusNotFound:
		return forge.PullRef{}, false, nil
	case code != http.StatusOK:
		return forge.PullRef{}, false, statusErr("GET pull by base and head", code)
	}
	ref := p.toRef()
	if ref.State != "open" || ref.SourceBranch != head || ref.TargetBranch != base ||
		(ref.HeadRepoFullName != "" && !strings.EqualFold(ref.HeadRepoFullName, repo)) {
		return forge.PullRef{}, false, nil
	}
	return ref, true, nil
}
