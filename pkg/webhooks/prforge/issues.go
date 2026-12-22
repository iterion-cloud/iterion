package prforge

import (
	"encoding/json"
	"fmt"
	"strconv"
)

// EventHeaderIssues is the X-{GitHub,Forgejo,Gitea}-Event value for an
// issue *lifecycle* event (opened, labeled, label_updated, closed, …) — as
// opposed to issue_comment, which fires on a comment. GitHub's labeled
// delivery carries the single label just added under .label, which is what
// the "label X to launch a bot" flow keys on. Forgejo and Gitea report a
// label change differently: one `label_updated` (or `label_cleared`) action
// carrying the issue's whole resulting label set and no diff — see
// ParsedIssue.IsLabelSetChanged. The handler filters on this constant.
const EventHeaderIssues = "issues"

// IssueActionLabelUpdated and IssueActionLabelCleared are the actions a
// Forgejo or Gitea hook sends for a label change: the first for any change
// to the issue's labels, the second when the last of them was removed at
// once. Neither names the labels that were added or removed.
const (
	IssueActionLabelUpdated = "label_updated"
	IssueActionLabelCleared = "label_cleared"
)

// IssuesEvent is the subset of the issues webhook payload we decode. The
// wire shape is shared between GitHub and Forgejo/Gitea for the fields we
// read; .label carries the single label added/removed on a
// labeled/unlabeled action (absent/empty on opened/closed).
type IssuesEvent struct {
	Action     string     `json:"action"` // "opened" | "labeled" | "label_updated" | "label_cleared" | "closed" | …
	Repository Repository `json:"repository"`
	Issue      struct {
		Number  int64  `json:"number"`
		Title   string `json:"title"`
		Body    string `json:"body"`
		HTMLURL string `json:"html_url"`
		State   string `json:"state"` // "open" | "closed"
		User    Sender `json:"user"`
		// UpdatedAt is the forge's own timestamp of the issue at this event.
		// A label change moves it, so a second application of one label
		// carries other bytes than its first, while a redelivery repeats
		// them. Empty when the payload omits it.
		UpdatedAt string `json:"updated_at"`
		// CreatedAt is the forge's timestamp of the issue's creation.
		CreatedAt string `json:"created_at"`
		// AuthorAssociation is GitHub's relationship of the issue author to
		// the repo (OWNER|MEMBER|COLLABORATOR|CONTRIBUTOR|NONE|…); Forgejo
		// omits it (empty).
		AuthorAssociation string `json:"author_association"`
		// Labels is the issue's current label set. GitHub/Gitea include it;
		// nil when omitted (the hold-label gate fail-opens).
		Labels []Label `json:"labels"`
	} `json:"issue"`
	Label  Label  `json:"label"`
	Sender Sender `json:"sender"`
}

// Label is the single label carried on a labeled/unlabeled issues event.
type Label struct {
	Name string `json:"name"`
}

// ParsedIssue is the normalized issue-lifecycle view the inbound handler
// consumes — the repo to clone, the issue to implement + back-link, and
// the label that triggered the delivery.
type ParsedIssue struct {
	RepoID      int64
	ProjectPath string // "owner/repo"
	CloneURL    string
	IssueNumber int64
	Action      string // "labeled" | "unlabeled" | "opened" | …
	LabelName   string // the label added/removed on this event (labeled/unlabeled)
	IssueTitle  string
	IssueBody   string
	IssueURL    string // the issue's own web URL (html_url) — the back-link target
	IssueState  string // "open" | "closed"
	SenderLogin string
	// IssueAuthorLogin is the login that OPENED the issue (== SenderLogin on
	// an "opened" action; distinct on "labeled", where the sender is the
	// labeler). The author-trust gate classifies this identity.
	IssueAuthorLogin string
	// AuthorAssociation is GitHub's author↔repo relationship for the issue
	// author (empty on Forgejo) — the no-API-call trust fast path.
	AuthorAssociation string
	// IssueLabels is the issue's current label set (names). Empty when the
	// payload omits it — the hold-label gate fail-opens. HasIssueLabels says
	// which of the two an empty set is.
	IssueLabels []string
	// HasIssueLabels reports whether the payload CARRIED the issue's label
	// set: true for `labels: []` (the issue has none), false for a payload
	// that omits the key. Only a lane that diffs two sets may treat the two
	// alike, and none does.
	HasIssueLabels bool
	// UpdatedAt is the forge's own `issue.updated_at` at this event, verbatim.
	// It is the only ordering signal an issues delivery carries: forges do
	// not guarantee delivery order. Empty when the payload omits it.
	UpdatedAt string
	// CreatedAt is the forge's own `issue.created_at`, verbatim. An issue's
	// creation notifies its label change in the same second: a label change
	// stamped in that second is the creation's own. Empty when the payload
	// omits it.
	CreatedAt string
}

// ParseIssues decodes an issues webhook body from GitHub or Forgejo/Gitea
// (one shared wire shape). We reject malformed bodies early so the handler
// returns a clean 400 instead of crashing on a nil deref.
func ParseIssues(body []byte) (ParsedIssue, error) {
	var e IssuesEvent
	if err := json.Unmarshal(body, &e); err != nil {
		return ParsedIssue{}, fmt.Errorf("prforge: decode issues event: %w", err)
	}
	return ParsedIssue{
		RepoID:            e.Repository.ID,
		ProjectPath:       e.Repository.FullName,
		CloneURL:          e.Repository.CloneURL,
		IssueNumber:       e.Issue.Number,
		Action:            e.Action,
		LabelName:         e.Label.Name,
		IssueTitle:        e.Issue.Title,
		IssueBody:         e.Issue.Body,
		IssueURL:          e.Issue.HTMLURL,
		IssueState:        e.Issue.State,
		SenderLogin:       e.Sender.Login,
		IssueAuthorLogin:  e.Issue.User.Login,
		AuthorAssociation: e.Issue.AuthorAssociation,
		IssueLabels:       labelNames(e.Issue.Labels),
		HasIssueLabels:    e.Issue.Labels != nil,
		UpdatedAt:         e.Issue.UpdatedAt,
		CreatedAt:         e.Issue.CreatedAt,
	}, nil
}

// IsLabeled reports whether this is a "labeled" action carrying a
// non-empty label name — the issues action that names the label it added,
// and so the only one that triggers by itself. GitHub sends it; a Forgejo
// or Gitea hook never does (IsLabelSetChanged is what it sends instead).
// Other actions (opened/closed/edited/assigned/…) are filtered;
// re-labeling is the explicit operator gesture the flow keys on.
func (p ParsedIssue) IsLabeled() bool {
	return p.Action == "labeled" && p.LabelName != ""
}

// IsLabelSetChanged reports whether a Forgejo or Gitea hook says the issue's
// labels changed — `label_updated`, or `label_cleared` when the last one was
// removed at once. The payload carries the whole resulting set under
// IssueLabels and does NOT say which labels were added or which removed, so
// the added ones are the difference against the set the previous issues
// event of this issue showed. A cleared set adds nothing.
func (p ParsedIssue) IsLabelSetChanged() bool {
	return p.Action == IssueActionLabelUpdated || p.Action == IssueActionLabelCleared
}

// IsOpened reports whether this is the "opened" action — a freshly created
// issue. The zero-touch path (webhook AutoImplementOnOpen) keys on it to
// dispatch the implementer without waiting for a label.
func (p ParsedIssue) IsOpened() bool {
	return p.Action == "opened"
}

// SubjectID is the stable per-issue identifier used in delivery records.
func (p ParsedIssue) SubjectID() string {
	return "issue:" + strconv.FormatInt(p.IssueNumber, 10)
}
