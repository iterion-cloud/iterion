package prforge

import "testing"

// githubLabeledIssue is the wire shape GitHub sends on `issues` with the
// "labeled" action: the issue plus the single .label just applied.
const githubLabeledIssue = `{
  "action": "labeled",
  "issue": {
    "number": 42,
    "title": "Add a CSV export endpoint",
    "body": "Users need to download their data as CSV.",
    "html_url": "https://github.com/acme/widgets/issues/42",
    "state": "open"
  },
  "label": {"name": "implement"},
  "repository": {
    "id": 7,
    "full_name": "acme/widgets",
    "clone_url": "https://github.com/acme/widgets.git",
    "html_url": "https://github.com/acme/widgets"
  },
  "sender": {"login": "maintainer-bob"}
}`

func TestParseIssues_GitHubLabeled(t *testing.T) {
	p, err := ParseIssues([]byte(githubLabeledIssue))
	if err != nil {
		t.Fatal(err)
	}
	if p.RepoID != 7 || p.ProjectPath != "acme/widgets" || p.CloneURL != "https://github.com/acme/widgets.git" {
		t.Fatalf("repo: %+v", p)
	}
	if p.IssueNumber != 42 || p.Action != "labeled" || p.LabelName != "implement" {
		t.Fatalf("issue/label: %+v", p)
	}
	if p.IssueTitle != "Add a CSV export endpoint" || p.IssueURL != "https://github.com/acme/widgets/issues/42" || p.IssueState != "open" {
		t.Fatalf("fields: %+v", p)
	}
	if p.SubjectID() != "issue:42" || p.SenderLogin != "maintainer-bob" {
		t.Fatalf("subject/sender: %+v", p)
	}
	if !p.IsLabeled() {
		t.Fatal("labeled issue with a label should be actionable")
	}
}

func TestParseIssues_MalformedFails(t *testing.T) {
	if _, err := ParseIssues([]byte(`{bad`)); err == nil {
		t.Fatal("malformed json should error")
	}
}

func TestIssuesIsLabeled(t *testing.T) {
	cases := []struct {
		action string
		label  string
		want   bool
	}{
		{"labeled", "implement", true},
		{"labeled", "", false}, // labeled but no label name → not actionable
		{"unlabeled", "implement", false},
		{"opened", "", false},
		{"closed", "", false},
		{"assigned", "implement", false},
	}
	for _, c := range cases {
		p := ParsedIssue{Action: c.action, LabelName: c.label}
		if got := p.IsLabeled(); got != c.want {
			t.Errorf("action=%q label=%q => %v want %v", c.action, c.label, got, c.want)
		}
	}
}

func TestParseIssues_Labels(t *testing.T) {
	body := `{"action":"opened","repository":{"full_name":"o/r"},"issue":{"number":9,"labels":[{"name":"bug"},{"name":"blocked"}]}}`
	p, err := ParseIssues([]byte(body))
	if err != nil {
		t.Fatalf("ParseIssues: %v", err)
	}
	if len(p.IssueLabels) != 2 || p.IssueLabels[0] != "bug" || p.IssueLabels[1] != "blocked" {
		t.Fatalf("issue labels = %v, want [bug blocked]", p.IssueLabels)
	}
}

// forgejoLabelUpdatedIssue is the wire shape a Forgejo or Gitea hook sends
// when an issue's labels change: the action names no label, the issue
// carries its whole resulting set, and its updated_at moved with the
// change (in the instance's own zone — never compare these as strings).
// Built as services/webhook/notifier.go does: an IssuePayload with Action,
// Index, Issue, Repository and Sender, and no Label.
const forgejoLabelUpdatedIssue = `{
  "action": "label_updated",
  "number": 42,
  "issue": {
    "id": 1234,
    "number": 42,
    "title": "Add a CSV export endpoint",
    "body": "Users need to download their data as CSV.",
    "state": "open",
    "is_locked": false,
    "comments": 0,
    "created_at": "2026-12-18T09:00:00+01:00",
    "updated_at": "2026-12-18T10:15:22+01:00",
    "labels": [{"id": 1, "name": "implement", "color": "#006b75"}],
    "user": {"login": "alice"},
    "html_url": "https://forgejo.example/acme/widgets/issues/42"
  },
  "repository": {
    "id": 7,
    "name": "widgets",
    "owner": "acme",
    "full_name": "acme/widgets",
    "clone_url": "https://forgejo.example/acme/widgets.git",
    "default_branch": "main"
  },
  "sender": {"login": "alice"}
}`

// A Forgejo/Gitea label change parses as a set change and as nothing else:
// it is neither GitHub's `labeled` (no .label is sent) nor an open.
func TestParseIssues_ForgejoLabelUpdated(t *testing.T) {
	p, err := ParseIssues([]byte(forgejoLabelUpdatedIssue))
	if err != nil {
		t.Fatal(err)
	}
	if p.ProjectPath != "acme/widgets" || p.CloneURL != "https://forgejo.example/acme/widgets.git" ||
		p.IssueNumber != 42 || p.IssueAuthorLogin != "alice" || p.SenderLogin != "alice" {
		t.Fatalf("repo/issue/actors: %+v", p)
	}
	if !p.IsLabelSetChanged() {
		t.Fatalf("action %q is a label set change", p.Action)
	}
	if p.IsLabeled() || p.IsOpened() || p.LabelName != "" {
		t.Fatalf("a set change names no added label: IsLabeled=%v IsOpened=%v label=%q", p.IsLabeled(), p.IsOpened(), p.LabelName)
	}
	if !p.HasIssueLabels || len(p.IssueLabels) != 1 || p.IssueLabels[0] != "implement" {
		t.Fatalf("label set: known=%v labels=%v, want the one the issue carries", p.HasIssueLabels, p.IssueLabels)
	}
	if p.UpdatedAt != "2026-12-18T10:15:22+01:00" {
		t.Fatalf("updated_at = %q, want the forge's own stamp verbatim", p.UpdatedAt)
	}
	if p.CreatedAt != "2026-12-18T09:00:00+01:00" {
		t.Fatalf("created_at = %q, want the forge's own stamp verbatim", p.CreatedAt)
	}
}

// A payload that omits created_at says nothing of the issue's creation: the
// stamp is empty, never the event's own.
func TestParseIssues_AnAbsentCreationStampIsAnEmptyOne(t *testing.T) {
	p, err := ParseIssues([]byte(`{"action":"label_updated","repository":{"full_name":"o/r"},
	  "issue":{"number":9,"updated_at":"2026-12-18T10:15:22+01:00","labels":[]}}`))
	if err != nil {
		t.Fatal(err)
	}
	if p.CreatedAt != "" || p.UpdatedAt != "2026-12-18T10:15:22+01:00" {
		t.Fatalf("created_at = %q, updated_at = %q, want the first empty and the second verbatim", p.CreatedAt, p.UpdatedAt)
	}
}

// `labels: []` (the issue has none) and an omitted `labels` (the forge said
// nothing) are not the same fact: a lane that remembers label sets must
// store the first and leave the second alone.
func TestParseIssues_AnEmptyLabelSetIsNotAnAbsentOne(t *testing.T) {
	for name, body := range map[string]string{
		"empty":   `{"action":"label_cleared","repository":{"full_name":"o/r"},"issue":{"number":9,"labels":[]}}`,
		"omitted": `{"action":"opened","repository":{"full_name":"o/r"},"issue":{"number":9}}`,
		"null":    `{"action":"opened","repository":{"full_name":"o/r"},"issue":{"number":9,"labels":null}}`,
	} {
		p, err := ParseIssues([]byte(body))
		if err != nil {
			t.Fatalf("%s: ParseIssues: %v", name, err)
		}
		want := name == "empty"
		if len(p.IssueLabels) != 0 || p.HasIssueLabels != want {
			t.Errorf("%s: labels=%v known=%v, want no label and known=%v", name, p.IssueLabels, p.HasIssueLabels, want)
		}
	}
}

func TestIssuesIsLabelSetChanged(t *testing.T) {
	for action, want := range map[string]bool{
		"label_updated": true, "label_cleared": true,
		"labeled": false, "unlabeled": false, "opened": false, "edited": false, "closed": false,
	} {
		if got := (ParsedIssue{Action: action}).IsLabelSetChanged(); got != want {
			t.Errorf("action %q: IsLabelSetChanged = %v, want %v", action, got, want)
		}
	}
}
