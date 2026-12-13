package ciguard

import (
	"strings"
	"testing"
)

// formerOrgOwners are the GitHub owners this repository left after the
// security incident of 2026-12: SocialGouv is now an unrelated organisation,
// where anyone it admits can create a repository named like one a workflow
// calls, and SocialGouv-historique is the renamed, compromised organisation
// the project moved out of. An action of either runs with a job's token, so
// no workflow calls one; their actions this repository still needs live
// under iterion-cloud.
var formerOrgOwners = []string{"socialgouv", "socialgouv-historique"}

// formerOrgActionsLeft are the former-organisation actions a workflow may
// still call, each until the change that removes it lands: token-bureau,
// whose App token the workflows ADR-187's decision 1 has not reached yet
// still mint. An entry no workflow calls fails the guard, so it leaves with
// its last call.
var formerOrgActionsLeft = map[string]bool{
	"SocialGouv/token-bureau 1ff14fd08c4972ea9c65a2b958c7ce41d4f28036": true,
}

// TestNoWorkflowCallsAnActionOfTheFormerOrganisation reads every `uses:` of
// the workflows through the generator the runner image's manifest comes from
// (scripts/ci/baked-actions-manifest.sh), which keys each call as
// `<owner>/<repo> <sha> <subpath>`, reusable workflows included.
//
// Mutations seen red: _build-image.yml's buildkit-operator call back under
// SocialGouv; the same call under SocialGouv-historique; the token-bureau
// entry kept once no workflow calls it.
func TestNoWorkflowCallsAnActionOfTheFormerOrganisation(t *testing.T) {
	manifest, stderr, code := runScript(t, bakedManifestScript, workflowDir)
	if code != 0 {
		t.Fatalf("%s refused the workflows of this tree (exit %d): %s", bakedManifestScript, code, stderr)
	}
	used := map[string]bool{}
	lines := 0
	for _, line := range strings.Split(strings.TrimSpace(manifest), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 3 {
			t.Fatalf("%s printed %q, not `<owner>/<repo> <sha> <subpath>`", bakedManifestScript, line)
		}
		lines++
		owner, _, _ := strings.Cut(fields[0], "/")
		key := fields[0] + " " + fields[1]
		for _, former := range formerOrgOwners {
			if !strings.EqualFold(owner, former) {
				continue
			}
			if formerOrgActionsLeft[key] {
				used[key] = true
				continue
			}
			t.Errorf("a workflow calls %s at %s, an action of the former %s organisation: call its iterion-cloud copy", fields[0], fields[1], owner)
		}
	}
	if lines < 10 {
		t.Fatalf("the manifest holds %d action(s): this tree pins far more, so the generator read the wrong files", lines)
	}
	for key := range formerOrgActionsLeft {
		if !used[key] {
			t.Errorf("no workflow calls %s any more: remove it from formerOrgActionsLeft", key)
		}
	}
}

// TestTheShipRecognizersNameTheOwnerTheWorkflowsCall: when an action moves
// to another owner, every list exact_release_source_test.go recognises
// actions by moves with it. A list left on the old owner no longer sees the
// calls: the guard then reads an image build as shipping nothing, in silence,
// since its own tests still pass on the workflows other markers classify.
//
// Mutation seen red: exactShipActions, exactImageShipActions and
// exactDockerfileBuildActions left on SocialGouv/buildkit-operator while
// _build-image.yml calls iterion-cloud/buildkit-operator.
func TestTheShipRecognizersNameTheOwnerTheWorkflowsCall(t *testing.T) {
	manifest, stderr, code := runScript(t, bakedManifestScript, workflowDir)
	if code != 0 {
		t.Fatalf("%s refused the workflows of this tree (exit %d): %s", bakedManifestScript, code, stderr)
	}
	called := map[string]string{} // lower-cased repository name → the owner/repo the workflows call
	for _, line := range strings.Split(strings.TrimSpace(manifest), "\n") {
		action := strings.Fields(line)[0]
		_, repo, _ := strings.Cut(action, "/")
		called[strings.ToLower(repo)] = action
	}
	lists := map[string][]string{
		"exactShipActions":            exactShipActions,
		"exactImageShipActions":       exactImageShipActions,
		"exactDockerfileBuildActions": exactDockerfileBuildActions,
		"exactBinaryShipActions":      exactBinaryShipActions,
		"exactBinaryQuietActions":     exactBinaryQuietActions,
	}
	for name, list := range lists {
		for _, entry := range list {
			named := strings.TrimSuffix(entry, "@")
			_, repo, _ := strings.Cut(named, "/")
			if action, ok := called[strings.ToLower(repo)]; ok && !strings.EqualFold(action, named) {
				t.Errorf("%s names %s, but the workflows call %s: move the entry with the action", name, named, action)
			}
		}
	}
}
