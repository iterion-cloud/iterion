package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"strconv"
	"strings"

	"github.com/iterion-cloud/iterion/pkg/forge"
)

// The run reads the server serves through a run's publish grant
// (forge.PullThreadReader, forge.ClosingIssuesReader,
// forge.GateHistoryReader). Every method is bounded by its caller and pages
// itself: a list is read whole within its bound, or the method says it is
// not (a false complete, or forge.ErrIncompleteRead).

// runReadPerPage is the page size every run read asks for.
const runReadPerPage = 100

// threadScanPages bounds how many pages a thread read walks before it calls
// the thread incomplete: a review-thread read filters the pull request's
// whole review-comment list down to one thread.
const threadScanPages = 20

var (
	_ forge.PullThreadReader    = (*AdminClient)(nil)
	_ forge.ClosingIssuesReader = (*AdminClient)(nil)
	_ forge.GateHistoryReader   = (*AdminClient)(nil)
)

// splitRepo is repo's owner and name.
func splitRepo(repo string) (string, string, error) {
	owner, name, ok := strings.Cut(strings.TrimSpace(repo), "/")
	if !ok || owner == "" || name == "" || strings.Contains(name, "/") {
		return "", "", fmt.Errorf("github: %q is not an owner/name repository", repo)
	}
	return owner, name, nil
}

type issueCommentWire struct {
	ID        int64  `json:"id"`
	Body      string `json:"body"`
	CreatedAt string `json:"created_at"`
	User      struct {
		Login string `json:"login"`
	} `json:"user"`
}

// ListPullThread reads the pull request's conversation (issue comments), or
// with q.DiscussionID the review thread rooted at that comment id.
func (c *AdminClient) ListPullThread(ctx context.Context, repo string, number int, q forge.PullThreadQuery) ([]forge.ThreadComment, bool, error) {
	if q.MaxComments <= 0 {
		return nil, false, errors.New("github: a pull-request thread read needs a positive bound")
	}
	var root int64
	if d := strings.TrimSpace(q.DiscussionID); d != "" {
		n, err := strconv.ParseInt(d, 10, 64)
		if err != nil || n <= 0 {
			return nil, false, fmt.Errorf("github: discussion id %q is not a review comment id", d)
		}
		root = n
	}
	var out []forge.ThreadComment
	for page := 1; page <= threadScanPages; page++ {
		var got int
		if root != 0 {
			var resp []prReviewCommentWire
			path := fmt.Sprintf("/repos/%s/pulls/%d/comments?sort=created&direction=asc&per_page=%d&page=%d", repo, number, runReadPerPage, page)
			code, err := c.do(ctx, http.MethodGet, path, nil, &resp)
			if err != nil {
				return nil, false, err
			}
			if code != http.StatusOK {
				return nil, false, statusErr("GET pull review comments", code)
			}
			got = len(resp)
			for _, w := range resp {
				if w.ID != root && w.InReplyTo != root {
					continue
				}
				tc := forge.ThreadComment{
					ID: strconv.FormatInt(w.ID, 10), Kind: forge.ThreadKindReview, DiscussionID: strconv.FormatInt(root, 10),
					Path: w.Path, Body: w.Body, Author: w.User.Login, CreatedAt: w.CreatedAt,
				}
				if w.InReplyTo != 0 {
					tc.InReplyTo = strconv.FormatInt(w.InReplyTo, 10)
				}
				out = append(out, tc)
			}
		} else {
			var resp []issueCommentWire
			path := fmt.Sprintf("/repos/%s/issues/%d/comments?per_page=%d&page=%d", repo, number, runReadPerPage, page)
			code, err := c.do(ctx, http.MethodGet, path, nil, &resp)
			if err != nil {
				return nil, false, err
			}
			if code != http.StatusOK {
				return nil, false, statusErr("GET pull request comments", code)
			}
			got = len(resp)
			for _, w := range resp {
				out = append(out, forge.ThreadComment{
					ID: strconv.FormatInt(w.ID, 10), Kind: forge.ThreadKindConversation,
					Body: w.Body, Author: w.User.Login, CreatedAt: w.CreatedAt,
				})
			}
		}
		if len(out) > q.MaxComments {
			return out[:q.MaxComments], false, nil
		}
		if got < runReadPerPage {
			return out, true, nil
		}
	}
	return out, false, nil
}

// ClosingIssueNumbers names the issues of repo the pull request closes
// (closingIssuesReferences, GraphQL only). complete is false when the pull
// request closes more than max issues.
func (c *AdminClient) ClosingIssueNumbers(ctx context.Context, repo string, number, max int) ([]int, bool, error) {
	if max <= 0 {
		return nil, false, errors.New("github: a closing-issues read needs a positive bound")
	}
	owner, name, err := splitRepo(repo)
	if err != nil {
		return nil, false, err
	}
	const q = `query($owner: String!, $name: String!, $number: Int!, $first: Int!) { repository(owner: $owner, name: $name) { pullRequest(number: $number) { closingIssuesReferences(first: $first) { totalCount nodes { number repository { nameWithOwner } } } } } }`
	var data struct {
		Repository *struct {
			PullRequest *struct {
				Closing *struct {
					TotalCount int `json:"totalCount"`
					Nodes      []struct {
						Number     int `json:"number"`
						Repository struct {
							NameWithOwner string `json:"nameWithOwner"`
						} `json:"repository"`
					} `json:"nodes"`
				} `json:"closingIssuesReferences"`
			} `json:"pullRequest"`
		} `json:"repository"`
	}
	if err := c.graphQLOp(ctx, "closing issues", q, map[string]any{"owner": owner, "name": name, "number": number, "first": max}, &data); err != nil {
		return nil, false, err
	}
	if data.Repository == nil || data.Repository.PullRequest == nil || data.Repository.PullRequest.Closing == nil {
		return nil, false, fmt.Errorf("%w: github: pull request %s#%d: no closing references served", forge.ErrNotFound, repo, number)
	}
	cl := data.Repository.PullRequest.Closing
	var out []int
	for _, n := range cl.Nodes {
		if strings.EqualFold(n.Repository.NameWithOwner, repo) && n.Number > 0 {
			out = append(out, n.Number)
		}
	}
	return out, cl.TotalCount <= len(cl.Nodes), nil
}

// GateViewer is the account the client's credential speaks as.
func (c *AdminClient) GateViewer(ctx context.Context) (forge.GateViewer, error) {
	var data struct {
		Viewer *struct {
			Login      string `json:"login"`
			DatabaseID *int64 `json:"databaseId"`
		} `json:"viewer"`
	}
	if err := c.graphQLOp(ctx, "viewer", `query { viewer { login databaseId } }`, nil, &data); err != nil {
		return forge.GateViewer{}, err
	}
	if data.Viewer == nil {
		return forge.GateViewer{}, fmt.Errorf("%w: github: the viewer was not served", forge.ErrIncompleteRead)
	}
	return forge.GateViewer{Login: data.Viewer.Login, ID: data.Viewer.DatabaseID}, nil
}

type pageInfoWire struct {
	HasNextPage *bool  `json:"hasNextPage"`
	EndCursor   string `json:"endCursor"`
}

// next decides a cursor walk's step: done, or the cursor of the next page.
// A page that does not say whether another follows, or names none, is an
// unreadable walk.
func (p *pageInfoWire) next() (done bool, after string, err error) {
	if p == nil || p.HasNextPage == nil {
		return false, "", fmt.Errorf("%w: a page does not say whether another follows", forge.ErrIncompleteRead)
	}
	if !*p.HasNextPage {
		return true, "", nil
	}
	if strings.TrimSpace(p.EndCursor) == "" {
		return false, "", fmt.Errorf("%w: a page names no next one", forge.ErrIncompleteRead)
	}
	return false, p.EndCursor, nil
}

const reviewHistoryQuery = `query($owner: String!, $name: String!, $number: Int!, $after: String) { repository(owner: $owner, name: $name) { pullRequest(number: $number) { reviews(first: 100, after: $after) { pageInfo { hasNextPage endCursor } nodes { url body lastEditedAt editor { login } author { login ... on Bot { databaseId } ... on User { databaseId } } } } } } }`

// PullReviewHistory reads every review of the pull request with its edit
// record, within maxPages pages of 100.
func (c *AdminClient) PullReviewHistory(ctx context.Context, repo string, number, maxPages int) ([]forge.GateReview, error) {
	owner, name, err := splitRepo(repo)
	if err != nil {
		return nil, err
	}
	var out []forge.GateReview
	var after any
	for page := 1; page <= maxPages; page++ {
		var data struct {
			Repository *struct {
				PullRequest *struct {
					Reviews *struct {
						PageInfo *pageInfoWire `json:"pageInfo"`
						Nodes    []struct {
							URL          string          `json:"url"`
							Body         string          `json:"body"`
							LastEditedAt json.RawMessage `json:"lastEditedAt"`
							Editor       *struct {
								Login string `json:"login"`
							} `json:"editor"`
							Author *struct {
								Login      string `json:"login"`
								DatabaseID *int64 `json:"databaseId"`
							} `json:"author"`
						} `json:"nodes"`
					} `json:"reviews"`
				} `json:"pullRequest"`
			} `json:"repository"`
		}
		if err := c.graphQLOp(ctx, "review history", reviewHistoryQuery, map[string]any{"owner": owner, "name": name, "number": number, "after": after}, &data); err != nil {
			return nil, err
		}
		if data.Repository == nil || data.Repository.PullRequest == nil || data.Repository.PullRequest.Reviews == nil {
			return nil, fmt.Errorf("%w: github: the reviews of %s#%d were not served", forge.ErrIncompleteRead, repo, number)
		}
		rv := data.Repository.PullRequest.Reviews
		for _, n := range rv.Nodes {
			if len(n.LastEditedAt) == 0 {
				return nil, fmt.Errorf("%w: github: a review of %s#%d came without its edit record", forge.ErrIncompleteRead, repo, number)
			}
			r := forge.GateReview{URL: n.URL, Body: n.Body}
			if string(n.LastEditedAt) != "null" {
				var at string
				if err := json.Unmarshal(n.LastEditedAt, &at); err != nil {
					return nil, fmt.Errorf("%w: github: a review edit time is unreadable: %v", forge.ErrIncompleteRead, err)
				}
				r.LastEditedAt = &at
			}
			if n.Editor != nil {
				r.EditorLogin = n.Editor.Login
			}
			if n.Author != nil {
				r.AuthorLogin, r.AuthorID = n.Author.Login, n.Author.DatabaseID
			}
			out = append(out, r)
		}
		done, cursor, err := rv.PageInfo.next()
		if err != nil {
			return nil, err
		}
		if done {
			return out, nil
		}
		after = cursor
	}
	return nil, fmt.Errorf("%w: github: the reviews of %s#%d run past %d pages", forge.ErrIncompleteRead, repo, number, maxPages)
}

type statusWire struct {
	ID          *int64 `json:"id"`
	Context     string `json:"context"`
	State       string `json:"state"`
	Description string `json:"description"`
	TargetURL   string `json:"target_url"`
	Creator     *struct {
		ID *int64 `json:"id"`
	} `json:"creator"`
}

func (w statusWire) gate() forge.GateStatus {
	st := forge.GateStatus{ID: w.ID, Context: w.Context, State: w.State, Description: w.Description, TargetURL: w.TargetURL}
	if w.Creator != nil {
		st.CreatorID = w.Creator.ID
	}
	return st
}

// CombinedCommitStatus reads the forge's current status per check on sha,
// whole: a combined status listing fewer statuses than it counts is refused.
func (c *AdminClient) CombinedCommitStatus(ctx context.Context, repo, sha string) (forge.CombinedStatus, error) {
	var w struct {
		State      string       `json:"state"`
		TotalCount *int         `json:"total_count"`
		Statuses   []statusWire `json:"statuses"`
	}
	code, err := c.do(ctx, http.MethodGet, fmt.Sprintf("/repos/%s/commits/%s/status?per_page=%d", repo, url.PathEscape(sha), runReadPerPage), nil, &w)
	if err != nil {
		return forge.CombinedStatus{}, err
	}
	if code != http.StatusOK {
		return forge.CombinedStatus{}, statusErr("GET combined commit status", code)
	}
	if w.Statuses == nil || w.TotalCount == nil {
		return forge.CombinedStatus{}, fmt.Errorf("%w: github: the combined status of %s@%s came without its list or its count", forge.ErrIncompleteRead, repo, sha)
	}
	if *w.TotalCount > len(w.Statuses) {
		return forge.CombinedStatus{}, fmt.Errorf("%w: github: the combined status of %s@%s counts %d statuses and lists %d", forge.ErrIncompleteRead, repo, sha, *w.TotalCount, len(w.Statuses))
	}
	out := forge.CombinedStatus{State: w.State, TotalCount: *w.TotalCount, Statuses: make([]forge.GateStatus, 0, len(w.Statuses))}
	for _, s := range w.Statuses {
		out.Statuses = append(out.Statuses, s.gate())
	}
	return out, nil
}

// CommitStatusHistory reads every status ever posted on sha, with its
// author, within maxPages pages of 100.
func (c *AdminClient) CommitStatusHistory(ctx context.Context, repo, sha string, maxPages int) ([]forge.GateStatus, error) {
	var out []forge.GateStatus
	for page := 1; page <= maxPages+1; page++ {
		var resp []statusWire
		code, err := c.do(ctx, http.MethodGet, fmt.Sprintf("/repos/%s/commits/%s/statuses?per_page=%d&page=%d", repo, url.PathEscape(sha), runReadPerPage, page), nil, &resp)
		if err != nil {
			return nil, err
		}
		if code != http.StatusOK {
			return nil, statusErr("GET commit statuses", code)
		}
		if page > maxPages {
			if len(resp) == 0 {
				return out, nil
			}
			return nil, fmt.Errorf("%w: github: the statuses of %s@%s run past %d pages", forge.ErrIncompleteRead, repo, sha, maxPages)
		}
		for _, s := range resp {
			out = append(out, s.gate())
		}
		if len(resp) < runReadPerPage {
			return out, nil
		}
	}
	return out, nil
}

const checkRollupQuery = `query($owner: String!, $name: String!, $number: Int!, $after: String) { repository(owner: $owner, name: $name) { pullRequest(number: $number) { commits(last: 1) { nodes { commit { oid statusCheckRollup { contexts(first: 100, after: $after) { totalCount pageInfo { hasNextPage endCursor } nodes { __typename ... on StatusContext { context state isRequired(pullRequestNumber: $number) } ... on CheckRun { name status conclusion databaseId isRequired(pullRequestNumber: $number) checkSuite { app { databaseId } } } } } } } } } } } }`

// PullCheckRollup reads the check rollup of the pull request's head commit
// whole: every page about one commit, one total, and as many contexts as it
// counts. A read of several pages counts only when a second pass gives the
// same rollup — GitHub's cursors are offsets into a list it re-sorts per
// request, so a context can slide across a page boundary and be skipped.
func (c *AdminClient) PullCheckRollup(ctx context.Context, repo string, number, maxPages int) (forge.CheckRollup, error) {
	once, pages, err := c.readCheckRollup(ctx, repo, number, maxPages)
	if err != nil {
		return forge.CheckRollup{}, err
	}
	if pages > 1 {
		again, _, err := c.readCheckRollup(ctx, repo, number, maxPages)
		if err != nil {
			return forge.CheckRollup{}, err
		}
		if !reflect.DeepEqual(once, again) {
			return forge.CheckRollup{}, fmt.Errorf("%w: github: the check rollup of %s#%d changed between two reads", forge.ErrIncompleteRead, repo, number)
		}
	}
	return once, nil
}

func (c *AdminClient) readCheckRollup(ctx context.Context, repo string, number, maxPages int) (forge.CheckRollup, int, error) {
	owner, name, err := splitRepo(repo)
	if err != nil {
		return forge.CheckRollup{}, 0, err
	}
	incomplete := func(why string) (forge.CheckRollup, int, error) {
		return forge.CheckRollup{}, 0, fmt.Errorf("%w: github: the check rollup of %s#%d: %s", forge.ErrIncompleteRead, repo, number, why)
	}
	var out forge.CheckRollup
	total := -1
	var after any
	for page := 1; page <= maxPages; page++ {
		var data struct {
			Repository *struct {
				PullRequest *struct {
					Commits *struct {
						Nodes []struct {
							Commit *struct {
								OID    string `json:"oid"`
								Rollup *struct {
									Contexts *struct {
										TotalCount *int          `json:"totalCount"`
										PageInfo   *pageInfoWire `json:"pageInfo"`
										Nodes      []struct {
											Typename   string `json:"__typename"`
											Context    string `json:"context"`
											State      string `json:"state"`
											Name       string `json:"name"`
											Status     string `json:"status"`
											Conclusion string `json:"conclusion"`
											DatabaseID *int64 `json:"databaseId"`
											IsRequired *bool  `json:"isRequired"`
											CheckSuite *struct {
												App *struct {
													DatabaseID *int64 `json:"databaseId"`
												} `json:"app"`
											} `json:"checkSuite"`
										} `json:"nodes"`
									} `json:"contexts"`
								} `json:"statusCheckRollup"`
							} `json:"commit"`
						} `json:"nodes"`
					} `json:"commits"`
				} `json:"pullRequest"`
			} `json:"repository"`
		}
		if err := c.graphQLOp(ctx, "check rollup", checkRollupQuery, map[string]any{"owner": owner, "name": name, "number": number, "after": after}, &data); err != nil {
			return forge.CheckRollup{}, 0, err
		}
		if data.Repository == nil || data.Repository.PullRequest == nil || data.Repository.PullRequest.Commits == nil ||
			len(data.Repository.PullRequest.Commits.Nodes) != 1 || data.Repository.PullRequest.Commits.Nodes[0].Commit == nil {
			return incomplete("the head commit was not served")
		}
		commit := data.Repository.PullRequest.Commits.Nodes[0].Commit
		oid := strings.ToLower(strings.TrimSpace(commit.OID))
		if oid == "" || (out.OID != "" && oid != out.OID) {
			return incomplete("a page is about another commit (the head moved mid-read)")
		}
		out.OID = oid
		if commit.Rollup == nil || commit.Rollup.Contexts == nil || commit.Rollup.Contexts.TotalCount == nil {
			return incomplete("a page came without its contexts or their count")
		}
		ctxs := commit.Rollup.Contexts
		if total >= 0 && *ctxs.TotalCount != total {
			return incomplete("two pages state different totals")
		}
		total = *ctxs.TotalCount
		for _, n := range ctxs.Nodes {
			rc := forge.RollupContext{
				Typename: n.Typename, Context: n.Context, State: n.State, Name: n.Name,
				Status: n.Status, Conclusion: n.Conclusion, DatabaseID: n.DatabaseID, IsRequired: n.IsRequired,
			}
			if n.CheckSuite != nil && n.CheckSuite.App != nil {
				rc.AppID = n.CheckSuite.App.DatabaseID
			}
			out.Contexts = append(out.Contexts, rc)
		}
		done, cursor, err := ctxs.PageInfo.next()
		if err != nil {
			return forge.CheckRollup{}, 0, err
		}
		if done {
			if len(out.Contexts) != total {
				return incomplete(fmt.Sprintf("it counts %d contexts and lists %d", total, len(out.Contexts)))
			}
			out.TotalCount = total
			return out, page, nil
		}
		after = cursor
	}
	return incomplete(fmt.Sprintf("it runs past %d pages", maxPages))
}
