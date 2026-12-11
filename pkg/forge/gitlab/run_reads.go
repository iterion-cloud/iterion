package gitlab

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/iterion-cloud/iterion/pkg/forge"
)

// The run reads the server serves through a run's publish grant
// (forge.PullThreadReader, forge.ClosingIssuesReader). GitLab has no gate
// history reader: the dependency guard's continuity is GitHub-only.

// runReadPerPage is the page size every run read asks for.
const runReadPerPage = 100

// threadScanPages bounds how many pages a thread read walks before it calls
// the thread incomplete.
const threadScanPages = 20

var (
	_ forge.PullThreadReader    = (*AdminClient)(nil)
	_ forge.ClosingIssuesReader = (*AdminClient)(nil)
)

type gitlabThreadNote struct {
	ID        int64      `json:"id"`
	Type      string     `json:"type"`
	Body      string     `json:"body"`
	System    bool       `json:"system"`
	Author    gitlabUser `json:"author"`
	CreatedAt string     `json:"created_at"`
	Position  *struct {
		NewPath string `json:"new_path"`
	} `json:"position"`
}

func (n gitlabThreadNote) thread(discussion string) forge.ThreadComment {
	tc := forge.ThreadComment{
		ID: strconv.FormatInt(n.ID, 10), Kind: forge.ThreadKindConversation, DiscussionID: discussion,
		Body: n.Body, Author: n.Author.Username, CreatedAt: n.CreatedAt,
	}
	if n.Type == "DiffNote" {
		tc.Kind = forge.ThreadKindReview
		if n.Position != nil {
			tc.Path = n.Position.NewPath
		}
	}
	return tc
}

// ListPullThread reads the merge request's notes, oldest first, or with
// q.DiscussionID that one discussion's notes. System notes (pushes, label
// changes) are not part of the discussion and are left out.
func (c *AdminClient) ListPullThread(ctx context.Context, repo string, number int, q forge.PullThreadQuery) ([]forge.ThreadComment, bool, error) {
	if q.MaxComments <= 0 {
		return nil, false, errors.New("gitlab: a merge-request thread read needs a positive bound")
	}
	mr := "/projects/" + projectID(repo) + "/merge_requests/" + strconv.Itoa(number)
	if d := strings.TrimSpace(q.DiscussionID); d != "" {
		var disc struct {
			ID    string             `json:"id"`
			Notes []gitlabThreadNote `json:"notes"`
		}
		code, err := c.do(ctx, http.MethodGet, mr+"/discussions/"+url.PathEscape(d), nil, &disc)
		if err != nil {
			return nil, false, err
		}
		if code != http.StatusOK {
			return nil, false, statusErr("get merge request discussion", code)
		}
		var out []forge.ThreadComment
		for _, n := range disc.Notes {
			if n.System {
				continue
			}
			out = append(out, n.thread(d))
		}
		if len(out) > q.MaxComments {
			return out[:q.MaxComments], false, nil
		}
		return out, true, nil
	}
	var out []forge.ThreadComment
	for page := 1; page <= threadScanPages; page++ {
		var notes []gitlabThreadNote
		path := fmt.Sprintf("%s/notes?sort=asc&order_by=created_at&per_page=%d&page=%d", mr, runReadPerPage, page)
		code, err := c.do(ctx, http.MethodGet, path, nil, &notes)
		if err != nil {
			return nil, false, err
		}
		if code != http.StatusOK {
			return nil, false, statusErr("list merge request notes", code)
		}
		for _, n := range notes {
			if !n.System {
				out = append(out, n.thread(""))
			}
		}
		if len(out) > q.MaxComments {
			return out[:q.MaxComments], false, nil
		}
		if len(notes) < runReadPerPage {
			return out, true, nil
		}
	}
	return out, false, nil
}

// ClosingIssueNumbers names the issues of repo the merge request closes
// (closes_issues). An issue of another project is left out.
func (c *AdminClient) ClosingIssueNumbers(ctx context.Context, repo string, number, max int) ([]int, bool, error) {
	if max <= 0 || max >= runReadPerPage {
		return nil, false, fmt.Errorf("gitlab: a closing-issues read needs a bound within 1..%d", runReadPerPage-1)
	}
	var issues []struct {
		IID    int    `json:"iid"`
		WebURL string `json:"web_url"`
	}
	path := fmt.Sprintf("/projects/%s/merge_requests/%d/closes_issues?per_page=%d", projectID(repo), number, max+1)
	code, err := c.do(ctx, http.MethodGet, path, nil, &issues)
	if err != nil {
		return nil, false, err
	}
	if code != http.StatusOK {
		return nil, false, statusErr("list merge request closing issues", code)
	}
	complete := len(issues) <= max
	if !complete {
		issues = issues[:max]
	}
	own := "/" + strings.ToLower(strings.Trim(strings.TrimSpace(repo), "/")) + "/-/issues/"
	var out []int
	for _, is := range issues {
		if is.IID > 0 && strings.Contains(strings.ToLower(is.WebURL), own) {
			out = append(out, is.IID)
		}
	}
	return out, complete, nil
}
