package forgejo

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/iterion-cloud/iterion/pkg/forge"
)

// The run reads the server serves through a run's publish grant. Forgejo
// serves a pull request's conversation (forge.PullThreadReader); it has no
// closing-issues endpoint and no gate history reader, so the server answers
// those typed "unsupported".

// runReadPerPage is the page size every run read asks for.
const runReadPerPage = 50

// threadScanPages bounds how many pages a thread read walks before it calls
// the thread incomplete.
const threadScanPages = 40

var _ forge.PullThreadReader = (*AdminClient)(nil)

// ListPullThread reads the pull request's conversation comments, oldest
// first. Forgejo names no review thread through this endpoint, so a
// discussion id is refused rather than ignored.
func (c *AdminClient) ListPullThread(ctx context.Context, repo string, number int, q forge.PullThreadQuery) ([]forge.ThreadComment, bool, error) {
	if q.MaxComments <= 0 {
		return nil, false, errors.New("forgejo: a pull-request thread read needs a positive bound")
	}
	if strings.TrimSpace(q.DiscussionID) != "" {
		return nil, false, fmt.Errorf("%w: forgejo: a pull request's review threads are not read by discussion id; read its conversation", forge.ErrUnsupportedRead)
	}
	var out []forge.ThreadComment
	for page := 1; page <= threadScanPages; page++ {
		var comments []forgejoComment
		path := fmt.Sprintf("/repos/%s/issues/%d/comments?limit=%d&page=%d", repo, number, runReadPerPage, page)
		code, err := c.do(ctx, http.MethodGet, path, nil, &comments)
		if err != nil {
			return nil, false, err
		}
		if code != http.StatusOK {
			return nil, false, statusErr("GET pull request comments", code)
		}
		for _, fc := range comments {
			tc := forge.ThreadComment{ID: strconv.FormatInt(fc.ID, 10), Kind: forge.ThreadKindConversation, Body: fc.Body}
			if fc.Poster != nil {
				tc.Author = fc.Poster.Login
			}
			if !fc.CreatedAt.IsZero() {
				tc.CreatedAt = fc.CreatedAt.UTC().Format(time.RFC3339)
			}
			out = append(out, tc)
		}
		if len(out) > q.MaxComments {
			return out[:q.MaxComments], false, nil
		}
		if len(comments) < runReadPerPage {
			return out, true, nil
		}
	}
	return out, false, nil
}
