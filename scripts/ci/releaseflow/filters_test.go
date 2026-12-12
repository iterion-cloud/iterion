package main

import "testing"

func TestPushFiltersFollowGitHubsSemantics(t *testing.T) {
	for _, tc := range []struct {
		name    string
		src     string
		tag     string
		branch  string
		changed []string
		wantTag bool
		wantBr  bool
	}{
		{name: "tags only: the tag, not the branch", src: "on:\n  push:\n    tags: [\"v*\"]\n", tag: "v7.1.0", branch: "main", changed: []string{"a"}, wantTag: true},
		{name: "branches only: the branch, not the tag", src: "on:\n  push:\n    branches: [main]\n", tag: "v7.1.0", branch: "main", changed: []string{"a"}, wantBr: true},
		{name: "a bare push: both", src: "on: push\n", tag: "v7.1.0", branch: "release/v7", changed: []string{"a"}, wantTag: true, wantBr: true},
		{name: "a list with push: both", src: "on: [push, workflow_dispatch]\n", tag: "v7.1.0", branch: "main", changed: []string{"a"}, wantTag: true, wantBr: true},
		{name: "another branch", src: "on:\n  push:\n    branches: [main]\n", tag: "x", branch: "release/v7", changed: []string{"a"}},
		{name: "a tag pattern's star stops at a slash", src: "on:\n  push:\n    tags: [\"v*\"]\n", tag: "v7/x", branch: "main", changed: []string{"a"}},
		{name: "paths: one match starts it", src: "on:\n  push:\n    branches: [main]\n    paths: [\"docs/**\", CHANGELOG.md]\n", branch: "main", changed: []string{"package.json", "CHANGELOG.md"}, wantBr: true},
		{name: "paths: a double star spans directories", src: "on:\n  push:\n    branches: [main]\n    paths: [\"docs/**\"]\n", branch: "main", changed: []string{"docs/a/b/c.md"}, wantBr: true},
		{name: "paths: no match", src: "on:\n  push:\n    branches: [main]\n    paths: [\"docs/**\"]\n", branch: "main", changed: []string{"documents.md"}},
		{name: "paths-ignore: all ignored", src: "on:\n  push:\n    branches: [main]\n    paths-ignore: [CHANGELOG.md, package.json]\n", branch: "main", changed: []string{"CHANGELOG.md", "package.json"}},
		{name: "paths-ignore: one beyond", src: "on:\n  push:\n    branches: [main]\n    paths-ignore: [CHANGELOG.md, package.json]\n", branch: "main", changed: []string{"CHANGELOG.md", "bots/x/manifest.yaml"}, wantBr: true},
		{name: "a negation after a match excludes", src: "on:\n  push:\n    branches: [main]\n    paths: [\"docs/**\", \"!docs/drafts/**\"]\n", branch: "main", changed: []string{"docs/drafts/a.md"}},
		{name: "branches-ignore", src: "on:\n  push:\n    branches-ignore: [\"release/**\"]\n", branch: "release/v7", changed: []string{"a"}},
		{name: "tag paths are not evaluated", src: "on:\n  push:\n    tags: [\"v*\"]\n    paths: [\"docs/**\"]\n", tag: "v7.1.0", branch: "main", changed: []string{"a"}, wantTag: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			trig, err := parseTriggers([]byte(tc.src))
			if err != nil {
				t.Fatal(err)
			}
			if trig.Push == nil {
				t.Fatal("no push trigger read")
			}
			gotTag, err := trig.Push.startsForTag(tc.tag)
			if err != nil {
				t.Fatal(err)
			}
			gotBr, err := trig.Push.startsForBranch(tc.branch, tc.changed)
			if err != nil {
				t.Fatal(err)
			}
			if gotTag != tc.wantTag || gotBr != tc.wantBr {
				t.Errorf("tag %v branch %v, want tag %v branch %v", gotTag, gotBr, tc.wantTag, tc.wantBr)
			}
		})
	}
}

func TestDispatchInputsAreRead(t *testing.T) {
	trig, err := parseTriggers([]byte("on:\n  workflow_dispatch:\n    inputs:\n      source_sha:\n        required: false\n"))
	if err != nil {
		t.Fatal(err)
	}
	if !trig.Dispatch || !trig.DispatchInputs["source_sha"] {
		t.Errorf("triggers = %+v", trig)
	}
}

// TestASecondWorkflowDocumentIsRefused (low): a plain Unmarshal reads the
// first document only.
func TestASecondWorkflowDocumentIsRefused(t *testing.T) {
	if _, err := parseTriggers([]byte("on: push\n---\non: workflow_dispatch\n")); err == nil {
		t.Error("a second document was read past")
	}
	if _, err := parseTriggers([]byte("on: push\n")); err != nil {
		t.Errorf("one document: %v", err)
	}
}
