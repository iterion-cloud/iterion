package main

import (
	"slices"
	"strings"
	"testing"
)

// TestARealReleaseIsStillReadAsOne: v7.57.1's commit and tag, as the flow
// wrote them on 2026-12-16, are read as this flow's release by main's
// helper — its subject and trailers, its run, its tag's line, its author.
// Every name below is frozen in releases already written: the trailers, the
// workflow and job names a run proof matches, the artifact an intent lives
// in, the markers' prefixes. Renaming one refuses every older release, so
// a change here is a migration that keeps reading the older name (#4402
// sister, round 1).
//
// Mutations seen red: the Release-Run trailer renamed; the publish job
// renamed; the release app's author dropped.
func TestARealReleaseIsStillReadAsOne(t *testing.T) {
	const base = "d630f2bd9f39b1be4e67b03f3522ffdf59369b76"
	// The bytes of `git log -1 --format=%B v7.57.1`, literally — never
	// rebuilt from this program's constants, which may move.
	commit := "chore: release v7.57.1\n\n[skip ci]\n\nRelease-Flow: releaseflow/1\nRelease-Base: d630f2bd9f39b1be4e67b03f3522ffdf59369b76\nRelease-Run: 49778280296\n"
	tag := "Release 7.57.1\n\nRelease-Flow: releaseflow/1\n"
	if !releaseMessage(strings.TrimRight(commit, "\n"), "7.57.1", base) {
		t.Errorf("v7.57.1's commit message is not read as its release")
	}
	if id, err := releaseRunOf(commit); err != nil || id != "49778280296" {
		t.Errorf("v7.57.1's run = %q, %v", id, err)
	}
	if !slices.ContainsFunc(trailerLines(withoutSignature(tag)), isFlowTrailer) {
		t.Errorf("v7.57.1's tag is not read as this flow's")
	}
	if !releaseAuthors["368886220+iterion-cloud-release[bot]@users.noreply.github.com"] || !releaseAuthors["41898282+github-actions[bot]@users.noreply.github.com"] {
		t.Errorf("an author of the releases written since v7.56.0 is no longer a release author")
	}
	for name, pinned := range map[string][2]string{
		"releaseWorkflow": {releaseWorkflow, ".github/workflows/version.yml"},
		"publishJob":      {publishJob, "publish"},
		"prepareJob":      {prepareJob, "prepare"},
		"intentArtifact":  {intentArtifact, "release-intent"},
		"intentFile":      {intentFile, "intent.json"},
		"pendingPrefix":   {pendingPrefix, "tags/releaseflow-pending-"},
		"donePrefix":      {donePrefix, "tags/releaseflow-done-"},
		"retractedPrefix": {retractedPrefix, "tags/releaseflow-retracted-"},
	} {
		if pinned[0] != pinned[1] {
			t.Errorf("%s = %q, but releases already written carry %q", name, pinned[0], pinned[1])
		}
	}
}
