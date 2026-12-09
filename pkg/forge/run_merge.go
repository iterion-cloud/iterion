package forge

import "context"

// The merge GESTURES the server serves a run through its per-run publish
// grant (pkg/server forge_run_merge.go): read a pull request's merge state,
// merge it now pinned to a head, put it in or take it out of the base's merge
// queue, take down its auto-merge. A run holds no forge credential for them;
// the server decides whether a gesture may run (the grant's pull request, the
// head the run's gate verdict landed on, the forge's own mergeability) and
// calls with the connection's client. Like the run reads and writes they are
// separate, type-asserted interfaces: a provider that does not implement one
// is answered typed "unsupported".

// PullAutoMerge is the auto-merge armed on a pull request.
type PullAutoMerge struct {
	// EnabledBy is the account that armed it, when the forge names one.
	EnabledBy string `json:"enabled_by,omitempty"`
	EnabledAt string `json:"enabled_at,omitempty"`
	// Method is the provider-native merge method the arming merges with.
	Method string `json:"method,omitempty"`
}

// PullQueueEntry is a pull request's place in its base's merge queue (a
// GitLab merge train).
type PullQueueEntry struct {
	Position int    `json:"position,omitempty"`
	State    string `json:"state,omitempty"`
}

// PullMergeState is a pull request's merge state as a run reads it and as the
// server decides a merge gesture on.
type PullMergeState struct {
	// State is "open", "closed" or "merged".
	State string `json:"state"`
	Draft bool   `json:"draft"`
	// HeadSHA is the full head commit id; BaseBranch the branch it merges
	// into.
	HeadSHA    string `json:"head_sha"`
	BaseBranch string `json:"base_branch"`
	// Mergeable is the normalized verdict (MergeabilityMergeable, Blocked,
	// Pending, Unknown): mergeable means the forge takes a merge NOW without
	// bypassing anything — no conflict, every required check and review
	// satisfied, the base not behind a rule the merge would break.
	Mergeable string `json:"mergeable"`
	// MergeStateStatus is the provider-native detail the verdict is read
	// from: GitHub's mergeStateStatus, GitLab's detailed_merge_status.
	MergeStateStatus string `json:"merge_state_status"`
	// AutoMerge is the armed auto-merge (GitLab: merge when pipeline
	// succeeds); nil when none is armed.
	AutoMerge *PullAutoMerge `json:"auto_merge"`
	// MergeQueue says the base merges through a queue (a GitLab merge
	// train): a direct merge is refused there, the queue is the door.
	MergeQueue bool `json:"merge_queue"`
	// QueueEntry is the pull request's entry in that queue; nil when it is
	// not queued.
	QueueEntry *PullQueueEntry `json:"queue_entry"`
	// AllowedMethods are the merge methods the repository allows, in the
	// MergeMethod vocabulary.
	AllowedMethods []MergeMethod `json:"allowed_methods"`
	// AutoMergeAllowed is the repository's own auto-merge switch (GitHub's
	// autoMergeAllowed); nil when the provider does not say. A gating bot
	// whose arming the forge refused reads it before merging in the
	// arming's place: where the owner switched auto-merge off, nothing is
	// merged instead.
	AutoMergeAllowed *bool `json:"auto_merge_allowed"`
}

// PullMergeStateReader reads a pull request's merge state.
type PullMergeStateReader interface {
	PullMergeState(ctx context.Context, repo string, number int) (PullMergeState, error)
}

// PullMergerNow merges a pull request now, pinned: the forge merges the head
// sha or nothing (ErrStaleHead), with method.
type PullMergerNow interface {
	MergePullNow(ctx context.Context, repo string, number int, sha string, method MergeMethod) error
}

// PullMergeQueuer puts a pull request in its base's merge queue pinned to the
// head sha, or takes it out.
type PullMergeQueuer interface {
	EnqueuePull(ctx context.Context, repo string, number int, sha string) error
	DequeuePull(ctx context.Context, repo string, number int) error
}

// AutoMergeDisarmer takes down the auto-merge armed on a pull request.
type AutoMergeDisarmer interface {
	DisarmAutoMerge(ctx context.Context, repo string, number int) error
}
