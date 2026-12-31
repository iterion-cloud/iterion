package github

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/iterion-cloud/iterion/pkg/forge"
)

// The run writes the server serves through a run's publish grant
// (forge.PullThreadReplier, forge.PullOpener).

var (
	_ forge.PullThreadReplier = (*AdminClient)(nil)
	_ forge.PullOpener        = (*AdminClient)(nil)
)

// ReplyPullThread replies inside the review thread rooted at review comment
// discussionID, or comments on the pull request's conversation when
// discussionID is empty.
func (c *AdminClient) ReplyPullThread(ctx context.Context, repo string, number int, discussionID, body string) (forge.CommentRef, error) {
	d := strings.TrimSpace(discussionID)
	if d == "" {
		return c.CommentIssue(ctx, repo, number, body)
	}
	root, err := strconv.ParseInt(d, 10, 64)
	if err != nil || root <= 0 {
		return forge.CommentRef{}, fmt.Errorf("github: discussion id %q is not a review comment id", d)
	}
	var gc githubComment
	path := fmt.Sprintf("/repos/%s/pulls/%d/comments/%d/replies", repo, number, root)
	code, errBody, err := c.doErr(ctx, http.MethodPost, path, map[string]any{"body": body}, &gc)
	if err != nil {
		return forge.CommentRef{}, err
	}
	if code/100 != 2 {
		return forge.CommentRef{}, refusal("reply in review thread", code, errBody, "pull_requests:write")
	}
	return forge.CommentRef{
		ID: strconv.FormatInt(gc.ID, 10), URL: gc.HTMLURL, Body: gc.Body,
		Author: gc.User.Login, CreatedAt: gc.CreatedAt,
	}, nil
}

// DefaultBranch reads the repository's default branch.
func (c *AdminClient) DefaultBranch(ctx context.Context, repo string) (string, error) {
	var info struct {
		DefaultBranch string `json:"default_branch"`
	}
	code, errBody, err := c.doErr(ctx, http.MethodGet, "/repos/"+repo, nil, &info)
	if err != nil {
		return "", err
	}
	if code != http.StatusOK {
		return "", refusal("GET repository", code, errBody, "metadata:read")
	}
	if b := strings.TrimSpace(info.DefaultBranch); b != "" {
		return b, nil
	}
	return "", fmt.Errorf("github: repository %s names no default branch", repo)
}

// FindOpenPull returns the open pull request whose head is branch head of
// repo itself, onto base. GitHub filters by "owner:branch", so a fork's
// branch of the same name is never returned; the answer is checked anyway.
func (c *AdminClient) FindOpenPull(ctx context.Context, repo, head, base string) (forge.PullRef, bool, error) {
	owner, _, err := splitRepo(repo)
	if err != nil {
		return forge.PullRef{}, false, err
	}
	vals := url.Values{}
	vals.Set("state", "open")
	vals.Set("head", owner+":"+head)
	vals.Set("base", base)
	vals.Set("per_page", "10")
	var raw []githubPull
	code, errBody, err := c.doErr(ctx, http.MethodGet, "/repos/"+repo+"/pulls?"+vals.Encode(), nil, &raw)
	if err != nil {
		return forge.PullRef{}, false, err
	}
	if code != http.StatusOK {
		return forge.PullRef{}, false, refusal("GET pulls by head", code, errBody, "pull_requests:read")
	}
	for _, gp := range raw {
		ref := gp.toRef()
		if ref.State == "open" && ref.SourceBranch == head && ref.TargetBranch == base && strings.EqualFold(ref.HeadRepoFullName, repo) {
			return ref, true, nil
		}
	}
	return forge.PullRef{}, false, nil
}
