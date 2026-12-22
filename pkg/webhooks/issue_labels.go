package webhooks

import (
	"context"
	"errors"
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
// and the one the issue carried when the event's second started — which has
// to be remembered, since a payload never repeats itself.

// IssueLabels is the label set a forge showed on one issue at one issues
// event, kept for the next event of that issue.
type IssueLabels struct {
	// ID is IssueLabelsKey of the four fields below.
	ID          string `bson:"_id" json:"id"`
	TenantID    string `bson:"tenant_id" json:"tenant_id"`
	WebhookID   string `bson:"webhook_id" json:"webhook_id"`
	ProjectPath string `bson:"project_path" json:"project_path"`
	SubjectID   string `bson:"subject_id" json:"subject_id"`
	// Labels is the set as the forge showed it at the last remembered event —
	// within one second, every label an event of that second showed —
	// normalized: trimmed, sorted, without duplicates. Empty means the issue
	// carried no label.
	Labels []string `bson:"labels" json:"labels"`
	// IssueUpdatedAt is the forge's own `issue.updated_at` at the event that
	// showed the set — the only ordering signal an issues delivery carries.
	// Zero when the payload stamped none, or one too far ahead of the server
	// to be believed: it then orders against nothing.
	IssueUpdatedAt time.Time `bson:"issue_updated_at" json:"issue_updated_at"`
	// SeenAt is when iterion remembered the set.
	SeenAt time.Time `bson:"seen_at" json:"seen_at"`
	// Seen is what the last remembered event made the issue gain.
	Seen IssueLabelGain `bson:"seen" json:"seen"`
	// Change is the last label CHANGE judged, kept across the other issues
	// events remembered after it: a delivery of its own bytes is its replay,
	// and adds what it added.
	Change IssueLabelGain `bson:"change" json:"change"`
	// Second is the memory's bookkeeping for the second of IssueUpdatedAt.
	Second IssueLabelSecond `bson:"second" json:"second"`
	// Rev is the record's revision: each write increments it, and a write
	// names the revision its event was judged against (0: no record was
	// read). Two deliveries of one issue handled at once cannot both write
	// what each judged against the same record.
	Rev int64 `bson:"rev" json:"rev"`
}

// IssueLabelSecond is what the memory holds about one second of an issue. A
// forge stamps an issue at second precision and does not keep the delivery
// order of one second's events, so a label change of a second is read
// against where the second started — never against the event remembered just
// before it, which may be older.
type IssueLabelSecond struct {
	// Base is the issue's label set as the second started. Meaningless
	// unless Known.
	Base []string `bson:"base,omitempty" json:"base,omitempty"`
	// Known says whether Base could be told: false while the second began
	// with a first sight and the issue's opening has not come.
	Known bool `bson:"known" json:"known"`
	// Credited is the labels the label changes of the second were credited
	// with, so that none launches twice in one second.
	Credited []string `bson:"credited,omitempty" json:"credited,omitempty"`
	// Gone is the labels the second showed absent from the issue, so that
	// one applied again is read as applied, not as still there.
	Gone []string `bson:"gone,omitempty" json:"gone,omitempty"`
	// Opened says the second holds the issue's opening.
	Opened bool `bson:"opened,omitempty" json:"opened,omitempty"`
}

// IssueLabelGain is what one issues event made an issue gain.
type IssueLabelGain struct {
	// IsChange says the event was a label change (`label_updated`,
	// `label_cleared`), not an opening, an edit, a close.
	IsChange bool `bson:"is_change" json:"is_change"`
	// Added is the labels the event made the issue gain, in the issue's
	// label order. Meaningless unless Known.
	Added []string `bson:"added" json:"added"`
	// Known says whether Added could be told: false when the set the issue
	// had before the event was never seen (the event was a first sight).
	Known bool `bson:"known" json:"known"`
	// Hash is the SHA-256 of the event's body, for a label change: a
	// delivery of the same bytes is the same event, whatever delivery id it
	// carries. Empty for any other event.
	Hash string `bson:"hash,omitempty" json:"hash,omitempty"`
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

// UnionIssueLabels is every label of a and b, normalized as the memory
// keeps them. Two empty sets stay empty.
func UnionIssueLabels(a, b []string) []string {
	return NormalizeIssueLabels(append(slices.Clone(a), b...))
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
	// Remember records the set an event showed, keyed by IssueLabels.ID, if
	// the record is still at revision rec.Rev — the one the event was judged
	// against, 0 when there was none — and stores it at the next revision.
	// A record that moved since is left untouched and answers
	// ErrIssueLabelsMoved: the caller reads it again and judges again.
	// accepted is false — with a nil error — when the remembered set comes
	// from a NEWER event of the issue (IssueLabelsStale): the memory is left
	// untouched. Any other failure is returned.
	Remember(ctx context.Context, rec IssueLabels) (accepted bool, err error)
}

// ErrIssueLabelsMoved is Remember's answer for a record written by another
// delivery since it was read.
var ErrIssueLabelsMoved = errors.New("webhooks: the issue's label memory moved since it was read")
