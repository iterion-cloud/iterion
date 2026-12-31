package gitgateway

import (
	"strings"
	"testing"
)

func TestJudge(t *testing.T) {
	known := forgeView{defaults: []string{"refs/heads/main"}}
	unknown := forgeView{}
	empty := forgeView{defaults: []string{"refs/heads/main"}, empty: true}
	branches := Allowance{Mode: ModeBranches}
	prHead := Allowance{Mode: ModePRHead, Ref: "refs/heads/feature"}
	stateRef := Allowance{Mode: ModeStateRef, Ref: "refs/heads/iterion/state/feed-watch"}
	none := Allowance{Mode: ModeNone}
	create := func(ref string) Command { return Command{Old: zero, New: oidA, Ref: ref} }
	update := func(ref string) Command { return Command{Old: oidA, New: oidB, Ref: ref} }
	del := func(ref string) Command { return Command{Old: oidA, New: zero, Ref: ref} }
	// ran holds the branches the run created; feature is one.
	ran := map[string]bool{"refs/heads/feature": true}

	for _, tc := range []struct {
		name  string
		a     Allowance
		view  forgeView
		cmd   Command
		allow bool
		// reason is a fragment of the refusal reason.
		reason string
	}{
		// none
		{"none refuses a creation", none, known, create("refs/heads/feature"), false, "may not push"},
		{"none refuses an update", none, known, update("refs/heads/feature"), false, "may not push"},
		{"none refuses when the default is unknown", none, unknown, create("refs/heads/feature"), false, "may not push"},

		// branches
		{"branches creates a branch", branches, known, create("refs/heads/feature"), true, ""},
		{"branches updates a branch", branches, known, update("refs/heads/feature"), true, ""},
		{"branches refuses updating a deploy branch it did not create", branches, known, update("refs/heads/gh-pages"), false, "did not create"},
		{"branches refuses updating a release branch it did not create", branches, known, update("refs/heads/production"), false, "did not create"},
		{"branches refuses updating a dependabot head", branches, known, update("refs/heads/dependabot/npm_and_yarn/lodash-4.17.21"), false, "did not create"},
		{"branches refuses updating another contributor's head", branches, known, update("refs/heads/alice/feature-login"), false, "did not create"},
		{"branches refuses updating a renovate head", branches, known, update("refs/heads/renovate/all-minor-patch"), false, "did not create"},
		{"branches refuses updating a child of a branch it created", branches, known, update("refs/heads/feature/x"), false, "did not create"},
		{"branches creates a branch it did not create before", branches, known, create("refs/heads/gh-pages"), true, ""},
		{"branches refuses a delete", branches, known, del("refs/heads/feature"), false, "deleting"},
		{"branches refuses updating the default", branches, known, update("refs/heads/main"), false, "default branch"},
		{"branches refuses creating the default", branches, known, create("refs/heads/main"), false, "default branch"},
		{"branches refuses deleting the default", branches, known, del("refs/heads/main"), false, "deleting"},
		{"branches allows a sibling of the default", branches, known, create("refs/heads/main2"), true, ""},
		{"branches allows a branch under the default's name", branches, known, create("refs/heads/main/x"), true, ""},
		{"branches refuses a tag", branches, known, create("refs/tags/v1"), false, "only branches"},
		{"branches refuses refs/pull", branches, known, create("refs/pull/1/head"), false, "only branches"},
		{"branches refuses refs/merge-requests", branches, known, create("refs/merge-requests/1/head"), false, "only branches"},
		{"branches refuses refs/notes", branches, known, create("refs/notes/commits"), false, "only branches"},
		{"branches refuses refs/for", branches, known, create("refs/for/main"), false, "only branches"},
		{"branches refuses HEAD", branches, known, create("HEAD"), false, "only branches"},
		{"branches refuses a malformed branch", branches, known, create("refs/heads/a..b"), false, "must not contain"},
		{"branches refuses the state namespace", branches, known, create("refs/heads/iterion/state/x"), false, "reserves"},
		{"branches refuses updating the state namespace", branches, known, update("refs/heads/iterion/state/x"), false, "reserves"},
		{"branches refuses the bank namespace", branches, known, create("refs/heads/iterion/run-123"), false, "reserves"},
		{"branches allows a sibling of the state namespace", branches, known, create("refs/heads/iterion/statex"), true, ""},
		{"branches allows a sibling of the bank namespace", branches, known, create("refs/heads/iterion/run"), true, ""},
		{"branches refuses everything when the default is unknown", branches, unknown, create("refs/heads/feature"), false, "unknown"},
		{"branches bootstraps an empty forge's default", branches, empty, create("refs/heads/main"), true, ""},
		{"branches refuses updating an empty forge's default", branches, empty, update("refs/heads/main"), false, "default branch"},
		{"branches bootstraps nothing when the default is unknown", branches, forgeView{empty: true}, create("refs/heads/main"), false, "unknown"},

		// pr_head
		{"pr_head updates its ref", prHead, known, update("refs/heads/feature"), true, ""},
		{"pr_head refuses creating its ref", prHead, known, create("refs/heads/feature"), false, "not create"},
		{"pr_head refuses deleting its ref", prHead, known, del("refs/heads/feature"), false, "deleting"},
		{"pr_head refuses a prefix sibling", prHead, known, update("refs/heads/feature-2"), false, "only update"},
		{"pr_head refuses a prefix of its ref", prHead, known, update("refs/heads/feat"), false, "only update"},
		{"pr_head refuses a child of its ref", prHead, known, update("refs/heads/feature/x"), false, "only update"},
		{"pr_head refuses another branch", prHead, known, update("refs/heads/other"), false, "only update"},
		{"pr_head refuses the default", prHead, known, update("refs/heads/main"), false, "only update"},
		{"pr_head refuses its ref when it is the default", prHead, forgeView{defaults: []string{"refs/heads/feature"}}, update("refs/heads/feature"), false, "default branch"},
		{"pr_head refuses a tag of its name", prHead, known, update("refs/tags/feature"), false, "only branches"},
		{"pr_head refuses everything when the default is unknown", prHead, unknown, update("refs/heads/feature"), false, "unknown"},
		{"pr_head refuses the forge's head ref when the default is unknown", prHead, unknown, update("refs/heads/main"), false, "unknown"},

		// state_ref
		{"state_ref creates its ref", stateRef, known, create("refs/heads/iterion/state/feed-watch"), true, ""},
		{"state_ref updates its ref", stateRef, known, update("refs/heads/iterion/state/feed-watch"), true, ""},
		{"state_ref refuses deleting its ref", stateRef, known, del("refs/heads/iterion/state/feed-watch"), false, "deleting"},
		{"state_ref refuses another bot's state", stateRef, known, create("refs/heads/iterion/state/prod-watch"), false, "only push"},
		{"state_ref refuses a prefix sibling", stateRef, known, create("refs/heads/iterion/state/feed-watch2"), false, "only push"},
		{"state_ref refuses the default", stateRef, known, update("refs/heads/main"), false, "only push"},
		{"state_ref refuses a feature branch", stateRef, known, create("refs/heads/feature"), false, "only push"},
		{"state_ref refuses everything when the default is unknown", stateRef, unknown, create("refs/heads/iterion/state/feed-watch"), false, "unknown"},
		{"state_ref refuses updating its ref when the default is unknown", stateRef, unknown, update("refs/heads/iterion/state/feed-watch"), false, "unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reason := judge(tc.a, tc.view, ran, tc.cmd)
			if tc.allow {
				if reason != "" {
					t.Fatalf("refused (%s), want allowed", reason)
				}
				return
			}
			if reason == "" {
				t.Fatal("allowed, want refused")
			}
			if !strings.Contains(reason, tc.reason) {
				t.Fatalf("reason %q, want it to mention %q", reason, tc.reason)
			}
		})
	}
}

func TestAllowanceValidate(t *testing.T) {
	for _, tc := range []struct {
		a  Allowance
		ok bool
	}{
		{Allowance{Mode: ModeNone}, true},
		{Allowance{Mode: ModeBranches}, true},
		{Allowance{Mode: ModePRHead, Ref: "refs/heads/feature"}, true},
		{Allowance{Mode: ModeStateRef, Ref: "refs/heads/iterion/state/x"}, true},
		{Allowance{Mode: ""}, false},
		{Allowance{Mode: "all"}, false},
		{Allowance{Mode: ModeNone, Ref: "refs/heads/x"}, false},
		{Allowance{Mode: ModeBranches, Ref: "refs/heads/x"}, false},
		{Allowance{Mode: ModePRHead}, false},
		{Allowance{Mode: ModePRHead, Ref: "feature"}, false},
		{Allowance{Mode: ModePRHead, Ref: "refs/tags/v1"}, false},
		{Allowance{Mode: ModePRHead, Ref: "refs/heads/a..b"}, false},
		{Allowance{Mode: ModeStateRef, Ref: "refs/heads/feature"}, false},
		{Allowance{Mode: ModeStateRef, Ref: "refs/heads/iterion/statex"}, false},
	} {
		if err := tc.a.validate(); (err == nil) != tc.ok {
			t.Errorf("%+v: validate = %v, want ok=%v", tc.a, err, tc.ok)
		}
	}
}
