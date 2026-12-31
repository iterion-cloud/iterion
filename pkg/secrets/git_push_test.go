package secrets

import (
	"errors"
	"testing"
)

// Check accepts exactly the allowances the server derives and refuses every
// other shape: one case per rule, each refused on its own.
func TestGitPushAllowanceCheck(t *testing.T) {
	for name, a := range map[string]GitPushAllowance{
		"none":                       {Mode: GitPushNone},
		"branches":                   {Mode: GitPushBranches, DefaultBranch: "main"},
		"pr_head":                    {Mode: GitPushPRHead, Ref: "refs/heads/renovate/npm-(non-major)", DefaultBranch: "main"},
		"state_ref":                  {Mode: GitPushStateRef, Ref: "refs/heads/iterion/state/feed-watch"},
		"pr_head without a default":  {Mode: GitPushPRHead, Ref: "refs/heads/feature"},
		"none naming a default only": {Mode: GitPushNone, DefaultBranch: "trunk"},
	} {
		if err := a.Check(); err != nil {
			t.Errorf("%s: Check(%+v) = %v, want accepted", name, a, err)
		}
	}
	for name, a := range map[string]GitPushAllowance{
		"unknown mode":                     {Mode: "everything"},
		"empty mode":                       {},
		"branches naming a ref":            {Mode: GitPushBranches, Ref: "refs/heads/x"},
		"none naming a ref":                {Mode: GitPushNone, Ref: "refs/heads/x"},
		"pr_head without a ref":            {Mode: GitPushPRHead},
		"pr_head on a tag":                 {Mode: GitPushPRHead, Ref: "refs/tags/v1"},
		"pr_head bare branch name":         {Mode: GitPushPRHead, Ref: "feature"},
		"pr_head invalid branch":           {Mode: GitPushPRHead, Ref: "refs/heads/a..b"},
		"pr_head on the default branch":    {Mode: GitPushPRHead, Ref: "refs/heads/main", DefaultBranch: "main"},
		"pr_head in the state namespace":   {Mode: GitPushPRHead, Ref: "refs/heads/iterion/state/feed-watch"},
		"pr_head in the run-bank space":    {Mode: GitPushPRHead, Ref: "refs/heads/iterion/run-abc"},
		"state_ref outside its namespace":  {Mode: GitPushStateRef, Ref: "refs/heads/feature"},
		"state_ref nested below a slug":    {Mode: GitPushStateRef, Ref: "refs/heads/iterion/state/a/b"},
		"default branch spelled as a ref":  {Mode: GitPushBranches, DefaultBranch: "refs/heads/main"},
		"default branch not a branch name": {Mode: GitPushBranches, DefaultBranch: "ma in"},
	} {
		if err := a.Check(); !errors.Is(err, ErrGitPushMalformed) {
			t.Errorf("%s: Check(%+v) = %v, want ErrGitPushMalformed", name, a, err)
		}
	}
}

// A bot's state branch is its slug under iterion/state/: one level, a valid
// branch name.
func TestStateRefFor(t *testing.T) {
	if got, err := StateRefFor("security-posture"); err != nil || got != "refs/heads/iterion/state/security-posture" {
		t.Fatalf("StateRefFor(security-posture) = %q, %v", got, err)
	}
	for _, slug := range []string{"", " ", "a/b", "a..b", "x.lock"} {
		if got, err := StateRefFor(slug); !errors.Is(err, ErrGitPushMalformed) {
			t.Errorf("StateRefFor(%q) = %q, %v; want ErrGitPushMalformed", slug, got, err)
		}
	}
}

// The seal refuses a malformed allowance, and an allowance that would push
// with no clone credential to push with; a well-formed one beside its
// credential seals, and a none allowance needs no credential.
func TestSealRunBundleChecksTheGitPushAllowance(t *testing.T) {
	sealer, err := NewAESGCMSealer(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	cc := &CloneCredential{Name: "forge_token", Token: "tok", Origins: []string{"https://github.com"}}
	if _, _, err := SealRunBundle(sealer, "team", "", "run", RunBundle{CloneCredential: cc, GitPush: &GitPushAllowance{Mode: GitPushPRHead, Ref: "refs/tags/v1"}}); !errors.Is(err, ErrGitPushMalformed) {
		t.Errorf("malformed allowance: SealRunBundle = %v, want ErrGitPushMalformed", err)
	}
	if _, _, err := SealRunBundle(sealer, "team", "", "run", RunBundle{GitPush: &GitPushAllowance{Mode: GitPushBranches}}); !errors.Is(err, ErrGitPushMalformed) {
		t.Errorf("an allowance without its clone credential: SealRunBundle = %v, want ErrGitPushMalformed", err)
	}
	if _, _, err := SealRunBundle(sealer, "team", "", "run", RunBundle{CloneCredential: cc, GitPush: &GitPushAllowance{Mode: GitPushBranches, DefaultBranch: "main"}}); err != nil {
		t.Errorf("a well-formed allowance beside its credential was refused: %v", err)
	}
	if _, _, err := SealRunBundle(sealer, "team", "", "run", RunBundle{GitPush: &GitPushAllowance{Mode: GitPushNone}}); err != nil {
		t.Errorf("a none allowance was refused: %v", err)
	}
}

// The runner maps a bundle without an allowance to none.
func TestCredentialsPushAllowanceDefaultsToNone(t *testing.T) {
	if got := (Credentials{}).PushAllowance(); got.Mode != GitPushNone || got.Ref != "" {
		t.Fatalf("PushAllowance() of a bundle sealing none = %+v, want mode none", got)
	}
	sealed := &GitPushAllowance{Mode: GitPushStateRef, Ref: "refs/heads/iterion/state/x"}
	if got := (Credentials{GitPush: sealed}).PushAllowance(); got != *sealed {
		t.Fatalf("PushAllowance() = %+v, want the sealed %+v", got, *sealed)
	}
}
