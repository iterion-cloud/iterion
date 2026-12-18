package webhooks

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"
)

// The label memory. GitHub says, per event, which label an issue gained
// (`labeled`, one event per label) and GitLab sends the before/after pair
// (`changes.labels`). A Forgejo or Gitea hook sends neither: a label change
// is one `label_updated` event carrying the issue's whole resulting label
// set. The labels such an event ADDED are the difference between that set
// and the one the previous issues event of the same issue showed — which
// has to be remembered, since a payload never repeats itself.

// IssueLabels is the label set a forge showed on one issue at one issues
// event, kept for the next event of that issue.
type IssueLabels struct {
	// ID is IssueLabelsKey of the four fields below.
	ID          string `bson:"_id" json:"id"`
	TenantID    string `bson:"tenant_id" json:"tenant_id"`
	WebhookID   string `bson:"webhook_id" json:"webhook_id"`
	ProjectPath string `bson:"project_path" json:"project_path"`
	SubjectID   string `bson:"subject_id" json:"subject_id"`
	// Labels is the set as the forge showed it, normalized: trimmed, sorted,
	// without duplicates. Empty means the issue carried no label.
	Labels []string `bson:"labels" json:"labels"`
	// IssueUpdatedAt is the forge's own `issue.updated_at` at the event that
	// showed the set — the only ordering signal an issues delivery carries.
	// Zero when the payload stamped none: it then orders against nothing.
	IssueUpdatedAt time.Time `bson:"issue_updated_at" json:"issue_updated_at"`
	// SeenAt is when iterion remembered the set.
	SeenAt time.Time `bson:"seen_at" json:"seen_at"`
}

// IssueLabelsKey names the memory of one issue under one webhook. Each part
// is length-prefixed, so no separator inside a value can be read as the
// start of the next one.
func IssueLabelsKey(tenantID, webhookID, projectPath, subjectID string) string {
	return fmt.Sprintf("%d:%s|%d:%s|%d:%s|%d:%s",
		len(tenantID), tenantID, len(webhookID), webhookID, len(projectPath), projectPath, len(subjectID), subjectID)
}

// NormalizeIssueLabels returns a label set as it is remembered and
// compared: each name trimmed, empty names dropped, sorted, without
// duplicates. nil stays nil — an absent set is not a set.
func NormalizeIssueLabels(labels []string) []string {
	if labels == nil {
		return nil
	}
	out := make([]string, 0, len(labels))
	for _, l := range labels {
		if l = strings.TrimSpace(l); l != "" {
			out = append(out, l)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// AddedIssueLabels returns the labels of `current` that `previous` does not
// hold, in current's order. Names compare exactly: two labels of one
// repository are two names, whatever their case.
func AddedIssueLabels(current, previous []string) []string {
	var added []string
	for _, l := range current {
		if !slices.Contains(previous, l) {
			added = append(added, l)
		}
	}
	return added
}

// IssueLabelsStale reports whether an INCOMING record is older than the
// remembered one, by the forge's own `issue.updated_at` of the issue. Forges
// do not guarantee delivery order, and a replayed or late delivery carries
// the issue as it was: remembered over a newer event, it would make a later
// change look like it added a label that never left.
//
// The stamps compare as instants, never as bytes: a Forgejo instance stamps
// its own zone. A side without a stamp orders against nothing and is never
// stale. Equal stamps are not stale either — two events the forge stamped
// in the same second keep the arrival-order outcome.
func IssueLabelsStale(incoming, stored time.Time) bool {
	if incoming.IsZero() || stored.IsZero() {
		return false
	}
	return incoming.Before(stored)
}

// IssueLabelStore remembers, per issue under one webhook, the label set the
// forge last showed on it. It serves the hooks that report a label change
// as a whole resulting set with no diff.
type IssueLabelStore interface {
	// Get returns the set remembered for key. ErrNotFound when no issues
	// event of that issue was ever remembered: the caller then cannot know
	// which labels a change added, and guesses nothing.
	Get(ctx context.Context, key string) (IssueLabels, error)
	// Remember records the set an event showed, keyed by IssueLabels.ID.
	// accepted is false — with a nil error — when the remembered set comes
	// from a NEWER event of the issue (IssueLabelsStale): the memory is left
	// untouched. Any other failure is returned.
	Remember(ctx context.Context, rec IssueLabels) (accepted bool, err error)
}
