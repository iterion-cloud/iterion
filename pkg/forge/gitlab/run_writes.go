package gitlab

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

// ReplyPullThread adds a note to the merge request's discussion
// discussionID, or a note on the merge request itself when discussionID is
// empty. Quick actions in the body are made inert, like every note iterion
// posts.
func (c *AdminClient) ReplyPullThread(ctx context.Context, repo string, number int, discussionID, body string) (forge.CommentRef, error) {
	d := strings.TrimSpace(discussionID)
	if d == "" {
		return c.CommentPullRequest(ctx, repo, number, body)
	}
	var n gitlabNote
	path := "/projects/" + projectID(repo) + "/merge_requests/" + strconv.Itoa(number) + "/discussions/" + url.PathEscape(d) + "/notes"
	code, err := c.do(ctx, http.MethodPost, path, map[string]any{"body": forge.InertGitLabQuickActions(body)}, &n)
	if err != nil {
		return forge.CommentRef{}, err
	}
	if code/100 != 2 {
		return forge.CommentRef{}, statusErr("reply in merge request discussion", code)
	}
	return forge.CommentRef{ID: strconv.FormatInt(n.ID, 10), Body: n.Body, Author: n.Author.Username, CreatedAt: n.CreatedAt}, nil
}

// DefaultBranch reads the project's default branch.
func (c *AdminClient) DefaultBranch(ctx context.Context, repo string) (string, error) {
	var p struct {
		DefaultBranch string `json:"default_branch"`
	}
	code, err := c.do(ctx, http.MethodGet, "/projects/"+projectID(repo), nil, &p)
	if err != nil {
		return "", err
	}
	if code != http.StatusOK {
		return "", statusErr("get project", code)
	}
	if b := strings.TrimSpace(p.DefaultBranch); b != "" {
		return b, nil
	}
	return "", fmt.Errorf("gitlab: project %s names no default branch", repo)
}

// FindOpenPull returns the open merge request from branch head of the
// project itself onto base; a merge request from a fork's branch of the same
// name (source project other than the target) is not this project's.
func (c *AdminClient) FindOpenPull(ctx context.Context, repo, head, base string) (forge.PullRef, bool, error) {
	vals := url.Values{}
	vals.Set("state", "opened")
	vals.Set("source_branch", head)
	vals.Set("target_branch", base)
	vals.Set("per_page", "20")
	var mrs []gitlabMR
	code, err := c.do(ctx, http.MethodGet, "/projects/"+projectID(repo)+"/merge_requests?"+vals.Encode(), nil, &mrs)
	if err != nil {
		return forge.PullRef{}, false, err
	}
	if code != http.StatusOK {
		return forge.PullRef{}, false, statusErr("list merge requests by source branch", code)
	}
	for _, mr := range mrs {
		if mr.SourceProjectID == 0 || mr.SourceProjectID != mr.TargetProjectID || mr.SourceBranch != head || mr.TargetBranch != base {
			continue
		}
		ref := mr.toRef(headProject{path: strings.TrimSpace(repo), declared: true})
		if ref.State != "open" {
			continue
		}
		return ref, true, nil
	}
	return forge.PullRef{}, false, nil
}
