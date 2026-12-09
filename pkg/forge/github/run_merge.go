package github

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/SocialGouv/iterion/pkg/forge"
)

// The merge gestures the server serves through a run's publish grant
// (forge.PullMergeStateReader, forge.PullMergerNow, forge.PullMergeQueuer,
// forge.AutoMergeDisarmer), spoken in GraphQL: the merge queue and the
// pinned merge (expectedHeadOid) live there.

var (
	_ forge.PullMergeStateReader = (*AdminClient)(nil)
	_ forge.PullMergerNow        = (*AdminClient)(nil)
	_ forge.PullMergeQueuer      = (*AdminClient)(nil)
	_ forge.AutoMergeDisarmer    = (*AdminClient)(nil)
)

// mergeInfoPreview is the media type mergeStateStatus is served under:
// without it the field is refused and the whole query fails.
const mergeInfoPreview = "application/vnd.github.merge-info-preview+json"

const pullMergeStateQuery = `query($owner: String!, $name: String!, $number: Int!) {
  repository(owner: $owner, name: $name) {
    mergeCommitAllowed squashMergeAllowed rebaseMergeAllowed autoMergeAllowed
    pullRequest(number: $number) {
      id state isDraft headRefOid baseRefName mergeable mergeStateStatus
      autoMergeRequest { enabledAt mergeMethod enabledBy { login } }
      mergeQueueEntry { position state }
    }
  }
}`

const baseMergeQueueQuery = `query($owner: String!, $name: String!, $branch: String!) {
  repository(owner: $owner, name: $name) { mergeQueue(branch: $branch) { id } }
}`

const pullNodeIDQuery = `query($owner: String!, $name: String!, $number: Int!) {
  repository(owner: $owner, name: $name) { pullRequest(number: $number) { id } }
}`

const mergePullMutation = `mutation($id: ID!, $method: PullRequestMergeMethod!, $oid: GitObjectID!) {
  mergePullRequest(input: {pullRequestId: $id, mergeMethod: $method, expectedHeadOid: $oid}) { clientMutationId }
}`

const enqueuePullMutation = `mutation($id: ID!, $oid: GitObjectID!) {
  enqueuePullRequest(input: {pullRequestId: $id, expectedHeadOid: $oid}) { clientMutationId }
}`

// dequeuePullRequest names the pull request by `id`, not pullRequestId.
const dequeuePullMutation = `mutation($id: ID!) {
  dequeuePullRequest(input: {id: $id}) { clientMutationId }
}`

const disarmAutoMergeMutation = `mutation($id: ID!) {
  disablePullRequestAutoMerge(input: {pullRequestId: $id}) { clientMutationId }
}`

type pullMergeStateWire struct {
	Repository *struct {
		MergeCommitAllowed bool  `json:"mergeCommitAllowed"`
		SquashMergeAllowed bool  `json:"squashMergeAllowed"`
		RebaseMergeAllowed bool  `json:"rebaseMergeAllowed"`
		AutoMergeAllowed   *bool `json:"autoMergeAllowed"`
		PullRequest        *struct {
			ID               string `json:"id"`
			State            string `json:"state"`
			IsDraft          bool   `json:"isDraft"`
			HeadRefOid       string `json:"headRefOid"`
			BaseRefName      string `json:"baseRefName"`
			Mergeable        string `json:"mergeable"`
			MergeStateStatus string `json:"mergeStateStatus"`
			AutoMergeRequest *struct {
				EnabledAt   string `json:"enabledAt"`
				MergeMethod string `json:"mergeMethod"`
				EnabledBy   *struct {
					Login string `json:"login"`
				} `json:"enabledBy"`
			} `json:"autoMergeRequest"`
			MergeQueueEntry *struct {
				Position int    `json:"position"`
				State    string `json:"state"`
			} `json:"mergeQueueEntry"`
		} `json:"pullRequest"`
	} `json:"repository"`
}

// PullMergeState reads the merge state of pull request number of repo, and
// whether its base merges through a queue.
func (c *AdminClient) PullMergeState(ctx context.Context, repo string, number int) (forge.PullMergeState, error) {
	owner, name, err := splitRepo(repo)
	if err != nil {
		return forge.PullMergeState{}, err
	}
	var w pullMergeStateWire
	if err := c.graphQLOpAccept(ctx, "pull merge state", mergeInfoPreview, pullMergeStateQuery,
		map[string]any{"owner": owner, "name": name, "number": number}, &w); err != nil {
		return forge.PullMergeState{}, mapGestureError("read pull merge state", "", []string{"pull_requests:read"}, err)
	}
	if w.Repository == nil || w.Repository.PullRequest == nil {
		return forge.PullMergeState{}, fmt.Errorf("%w: github: pull request %s#%d", forge.ErrNotFound, repo, number)
	}
	pr := w.Repository.PullRequest
	out := forge.PullMergeState{
		State:            strings.ToLower(pr.State),
		Draft:            pr.IsDraft,
		HeadSHA:          strings.ToLower(strings.TrimSpace(pr.HeadRefOid)),
		BaseBranch:       pr.BaseRefName,
		MergeStateStatus: pr.MergeStateStatus,
		Mergeable:        githubMergeVerdict(pr.Mergeable, pr.MergeStateStatus, pr.IsDraft),
		AutoMergeAllowed: w.Repository.AutoMergeAllowed,
	}
	if a := pr.AutoMergeRequest; a != nil {
		out.AutoMerge = &forge.PullAutoMerge{EnabledAt: a.EnabledAt, Method: a.MergeMethod}
		if a.EnabledBy != nil {
			out.AutoMerge.EnabledBy = a.EnabledBy.Login
		}
	}
	if q := pr.MergeQueueEntry; q != nil {
		out.QueueEntry = &forge.PullQueueEntry{Position: q.Position, State: q.State}
	}
	if w.Repository.MergeCommitAllowed {
		out.AllowedMethods = append(out.AllowedMethods, forge.MergeMerge)
	}
	if w.Repository.SquashMergeAllowed {
		out.AllowedMethods = append(out.AllowedMethods, forge.MergeSquash)
	}
	if w.Repository.RebaseMergeAllowed {
		out.AllowedMethods = append(out.AllowedMethods, forge.MergeRebase)
	}
	if out.BaseBranch == "" {
		return forge.PullMergeState{}, fmt.Errorf("github: pull request %s#%d names no base branch", repo, number)
	}
	var q struct {
		Repository *struct {
			MergeQueue *struct {
				ID string `json:"id"`
			} `json:"mergeQueue"`
		} `json:"repository"`
	}
	if err := c.graphQLOp(ctx, "base merge queue", baseMergeQueueQuery,
		map[string]any{"owner": owner, "name": name, "branch": out.BaseBranch}, &q); err != nil {
		return forge.PullMergeState{}, mapGestureError("read base merge queue", "", []string{"contents:read"}, err)
	}
	out.MergeQueue = q.Repository != nil && q.Repository.MergeQueue != nil
	return out, nil
}

// githubMergeVerdict normalizes GitHub's (mergeable, mergeStateStatus): a
// merge is taken now, bypassing nothing, only when the pull request is
// MERGEABLE and its state CLEAN, UNSTABLE (a non-required check not passing)
// or HAS_HOOKS. BLOCKED, BEHIND, DIRTY and DRAFT block; a state GitHub is
// still computing is pending.
func githubMergeVerdict(mergeable, status string, draft bool) string {
	switch {
	case draft:
		return forge.MergeabilityBlocked
	case strings.EqualFold(mergeable, "UNKNOWN") || strings.EqualFold(status, "UNKNOWN"):
		return forge.MergeabilityPending
	case !strings.EqualFold(mergeable, "MERGEABLE"):
		return forge.MergeabilityBlocked
	}
	switch strings.ToUpper(status) {
	case "CLEAN", "UNSTABLE", "HAS_HOOKS":
		return forge.MergeabilityMergeable
	case "":
		return forge.MergeabilityUnknown
	default:
		return forge.MergeabilityBlocked
	}
}

// pullNodeID reads the GraphQL id the mutations name a pull request by.
func (c *AdminClient) pullNodeID(ctx context.Context, repo string, number int) (string, error) {
	owner, name, err := splitRepo(repo)
	if err != nil {
		return "", err
	}
	var w struct {
		Repository *struct {
			PullRequest *struct {
				ID string `json:"id"`
			} `json:"pullRequest"`
		} `json:"repository"`
	}
	if err := c.graphQLOp(ctx, "pull node id", pullNodeIDQuery, map[string]any{"owner": owner, "name": name, "number": number}, &w); err != nil {
		return "", mapGestureError("read pull node id", "", []string{"pull_requests:read"}, err)
	}
	if w.Repository == nil || w.Repository.PullRequest == nil || w.Repository.PullRequest.ID == "" {
		return "", fmt.Errorf("%w: github: pull request %s#%d", forge.ErrNotFound, repo, number)
	}
	return w.Repository.PullRequest.ID, nil
}

// MergePullNow merges pull request number with method, pinned to sha
// (expectedHeadOid): GitHub merges that commit or nothing.
func (c *AdminClient) MergePullNow(ctx context.Context, repo string, number int, sha string, method forge.MergeMethod) error {
	if strings.TrimSpace(sha) == "" {
		return errors.New("github: MergePullNow without sha: an unpinned merge is refused by contract")
	}
	wire := map[forge.MergeMethod]string{forge.MergeMerge: "MERGE", forge.MergeSquash: "SQUASH", forge.MergeRebase: "REBASE"}[method]
	if wire == "" {
		return fmt.Errorf("github: merge method %q is not merge, squash or rebase", method)
	}
	id, err := c.pullNodeID(ctx, repo, number)
	if err != nil {
		return err
	}
	if err := c.graphQLOp(ctx, "merge pull request", mergePullMutation, map[string]any{"id": id, "method": wire, "oid": sha}, nil); err != nil {
		return mapGestureError("merge pull request", sha, []string{"contents:write", "pull_requests:write"}, err)
	}
	return nil
}

// EnqueuePull puts pull request number in its base's merge queue, pinned to
// sha (expectedHeadOid).
func (c *AdminClient) EnqueuePull(ctx context.Context, repo string, number int, sha string) error {
	if strings.TrimSpace(sha) == "" {
		return errors.New("github: EnqueuePull without sha: an unpinned enqueue is refused by contract")
	}
	id, err := c.pullNodeID(ctx, repo, number)
	if err != nil {
		return err
	}
	if err := c.graphQLOp(ctx, "enqueue pull request", enqueuePullMutation, map[string]any{"id": id, "oid": sha}, nil); err != nil {
		return mapGestureError("enqueue pull request", sha, []string{"pull_requests:write"}, err)
	}
	return nil
}

// DequeuePull takes pull request number out of its base's merge queue.
func (c *AdminClient) DequeuePull(ctx context.Context, repo string, number int) error {
	id, err := c.pullNodeID(ctx, repo, number)
	if err != nil {
		return err
	}
	if err := c.graphQLOp(ctx, "dequeue pull request", dequeuePullMutation, map[string]any{"id": id}, nil); err != nil {
		return mapGestureError("dequeue pull request", "", []string{"pull_requests:write"}, err)
	}
	return nil
}

// DisarmAutoMerge takes down the auto-merge armed on pull request number.
func (c *AdminClient) DisarmAutoMerge(ctx context.Context, repo string, number int) error {
	id, err := c.pullNodeID(ctx, repo, number)
	if err != nil {
		return err
	}
	if err := c.graphQLOp(ctx, "disable auto-merge", disarmAutoMergeMutation, map[string]any{"id": id}, nil); err != nil {
		return mapGestureError("disable auto-merge", "", []string{"pull_requests:write"}, err)
	}
	return nil
}
