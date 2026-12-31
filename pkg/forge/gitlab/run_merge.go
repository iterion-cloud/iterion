package gitlab

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/iterion-cloud/iterion/pkg/forge"
)

// The merge gestures the server serves through a run's publish grant
// (forge.PullMergeStateReader, forge.PullMergerNow, forge.PullMergeQueuer,
// forge.AutoMergeDisarmer). GitLab's merge queue is the merge train; taking
// a merge request off it and disarming its auto-merge are the one cancel.

var (
	_ forge.PullMergeStateReader = (*AdminClient)(nil)
	_ forge.PullMergerNow        = (*AdminClient)(nil)
	_ forge.PullMergeQueuer      = (*AdminClient)(nil)
	_ forge.AutoMergeDisarmer    = (*AdminClient)(nil)
)

type mergeStateMRWire struct {
	State                     string `json:"state"`
	Draft                     bool   `json:"draft"`
	SHA                       string `json:"sha"`
	TargetBranch              string `json:"target_branch"`
	MergeStatus               string `json:"merge_status"`
	DetailedMergeStatus       string `json:"detailed_merge_status"`
	MergeWhenPipelineSucceeds bool   `json:"merge_when_pipeline_succeeds"`
	MergeUser                 *struct {
		Username string `json:"username"`
	} `json:"merge_user"`
}

type mergeStateProjectWire struct {
	SquashOption       string `json:"squash_option"`
	MergeTrainsEnabled bool   `json:"merge_trains_enabled"`
}

func (c *AdminClient) mrPath(repo string, number int) string {
	return "/projects/" + projectID(repo) + "/merge_requests/" + strconv.Itoa(number)
}

// PullMergeState reads the merge state of merge request number of repo: the
// merge request, the project's squash rule and merge trains, and the merge
// request's place on its train.
func (c *AdminClient) PullMergeState(ctx context.Context, repo string, number int) (forge.PullMergeState, error) {
	var mr mergeStateMRWire
	code, err := c.do(ctx, http.MethodGet, c.mrPath(repo, number), nil, &mr)
	if err != nil {
		return forge.PullMergeState{}, err
	}
	if code != http.StatusOK {
		return forge.PullMergeState{}, statusErr("get merge request", code)
	}
	var p mergeStateProjectWire
	code, err = c.do(ctx, http.MethodGet, "/projects/"+projectID(repo), nil, &p)
	if err != nil {
		return forge.PullMergeState{}, err
	}
	if code != http.StatusOK {
		return forge.PullMergeState{}, statusErr("get project", code)
	}
	state := mr.State
	if state == "opened" {
		state = "open"
	}
	out := forge.PullMergeState{
		State:            state,
		Draft:            mr.Draft,
		HeadSHA:          strings.ToLower(strings.TrimSpace(mr.SHA)),
		BaseBranch:       mr.TargetBranch,
		Mergeable:        normalizeMergeStatus(mr.MergeStatus, mr.DetailedMergeStatus),
		MergeStateStatus: mr.DetailedMergeStatus,
		MergeQueue:       p.MergeTrainsEnabled,
	}
	if mr.Draft {
		out.Mergeable = forge.MergeabilityBlocked
	}
	if mr.MergeWhenPipelineSucceeds {
		out.AutoMerge = &forge.PullAutoMerge{Method: "merge_when_pipeline_succeeds"}
		if mr.MergeUser != nil {
			out.AutoMerge.EnabledBy = mr.MergeUser.Username
		}
	}
	switch p.SquashOption {
	case "always":
		out.AllowedMethods = []forge.MergeMethod{forge.MergeSquash}
	case "never":
		out.AllowedMethods = []forge.MergeMethod{forge.MergeMerge}
	default:
		out.AllowedMethods = []forge.MergeMethod{forge.MergeMerge, forge.MergeSquash}
	}
	if p.MergeTrainsEnabled {
		var car struct {
			Status string `json:"status"`
		}
		code, err := c.do(ctx, http.MethodGet, "/projects/"+projectID(repo)+"/merge_trains/merge_requests/"+strconv.Itoa(number), nil, &car)
		// 404 is the merge request not on the train.
		switch {
		case err != nil:
			return forge.PullMergeState{}, err
		case code == http.StatusOK:
			out.QueueEntry = &forge.PullQueueEntry{State: car.Status}
		case code == http.StatusNotFound:
		default:
			return forge.PullMergeState{}, statusErr("get merge train car", code)
		}
	}
	return out, nil
}

// mergeRefusal types a refused merge gesture.
func mergeRefusal(op string, code int, body []byte, sha string) error {
	detail := strings.TrimSpace(string(body))
	switch code {
	case http.StatusConflict:
		return fmt.Errorf("%w: %s: audited %q is no longer the head: %s", forge.ErrStaleHead, op, sha, detail)
	case http.StatusMethodNotAllowed, http.StatusNotAcceptable, http.StatusUnprocessableEntity:
		return fmt.Errorf("%w: %s: %s", forge.ErrNotMergeable, op, detail)
	case http.StatusForbidden:
		return &forge.PermissionError{
			Provider: forge.ProviderGitLab, Op: op,
			Missing: []string{"api: merge"},
			Remedy:  "the token's role must be able to merge this merge request (typically Maintainer, or Developer where the project allows)",
			Cause:   fmt.Errorf("%w: %s", forge.ErrForbidden, detail),
		}
	default:
		return statusErr(op, code)
	}
}

// MergePullNow merges merge request number now, pinned to sha (GitLab
// answers 409 when the source branch's head is another commit). GitLab's
// merge endpoint merges or squashes; a rebase is not one of its methods.
func (c *AdminClient) MergePullNow(ctx context.Context, repo string, number int, sha string, method forge.MergeMethod) error {
	if strings.TrimSpace(sha) == "" {
		return errors.New("gitlab: MergePullNow without sha: an unpinned merge is refused by contract")
	}
	body := map[string]any{"sha": sha}
	switch method {
	case forge.MergeSquash:
		body["squash"] = true
	case forge.MergeMerge:
		body["squash"] = false
	case forge.MergeRebase:
		return fmt.Errorf("%w: gitlab: the merge endpoint cannot rebase — the project's merge method decides how commits land", forge.ErrUnsupportedMergeMethod)
	default:
		return fmt.Errorf("%w: gitlab: merge method %q is not merge or squash", forge.ErrUnsupportedMergeMethod, method)
	}
	code, errBody, err := c.http().DoErrBody(ctx, http.MethodPut, c.mrPath(repo, number)+"/merge", body, nil)
	if err != nil {
		return err
	}
	if code/100 != 2 {
		return mergeRefusal("merge merge request", code, errBody, sha)
	}
	return nil
}

// EnqueuePull adds merge request number to its merge train, pinned to sha.
func (c *AdminClient) EnqueuePull(ctx context.Context, repo string, number int, sha string) error {
	if strings.TrimSpace(sha) == "" {
		return errors.New("gitlab: EnqueuePull without sha: an unpinned enqueue is refused by contract")
	}
	code, errBody, err := c.http().DoErrBody(ctx, http.MethodPost, "/projects/"+projectID(repo)+"/merge_trains/merge_requests/"+strconv.Itoa(number),
		map[string]any{"sha": sha}, nil)
	if err != nil {
		return err
	}
	if code/100 != 2 {
		return mergeRefusal("add merge request to merge train", code, errBody, sha)
	}
	return nil
}

// cancelAutoMerge cancels the merge request's auto-merge, which also takes it
// off its merge train.
func (c *AdminClient) cancelAutoMerge(ctx context.Context, repo string, number int, op string) error {
	code, errBody, err := c.http().DoErrBody(ctx, http.MethodPost, c.mrPath(repo, number)+"/cancel_merge_when_pipeline_succeeds", nil, nil)
	if err != nil {
		return err
	}
	if code/100 != 2 {
		return mergeRefusal(op, code, errBody, "")
	}
	return nil
}

// DequeuePull takes merge request number off its merge train.
func (c *AdminClient) DequeuePull(ctx context.Context, repo string, number int) error {
	return c.cancelAutoMerge(ctx, repo, number, "remove merge request from merge train")
}

// DisarmAutoMerge cancels merge request number's merge when pipeline
// succeeds.
func (c *AdminClient) DisarmAutoMerge(ctx context.Context, repo string, number int) error {
	return c.cancelAutoMerge(ctx, repo, number, "cancel merge when pipeline succeeds")
}
