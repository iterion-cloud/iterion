package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
)

// The version is PROPOSED by release-it in the untrusted prepare job and
// ACCEPTED by trusted code only within bounds: the base's own version
// (package.json, carried by its release tag), its patch or minor successor,
// the dispatch's exact input, and a major only when the input is exactly
// N+1.0.0 and main's major hold releases it. Which successor the
// conventional commits ask for is release-it's call — trusted code never
// recomputes it, so the two can never disagree on a history.

// semverParts parses a release version X.Y.Z.
func semverParts(v string) ([3]uint64, bool) {
	var p [3]uint64
	if !releaseVersion.MatchString(v) {
		return p, false
	}
	for i, s := range strings.Split(v, ".") {
		n, err := strconv.ParseUint(s, 10, 64)
		if err != nil {
			return p, false
		}
		p[i] = n
	}
	return p, true
}

// semverLess orders two release versions numerically.
func semverLess(a, b string) bool {
	pa, _ := semverParts(a)
	pb, _ := semverParts(b)
	for i := range pa {
		if pa[i] != pb[i] {
			return pa[i] < pb[i]
		}
	}
	return false
}

// bump is the release after current at level: patch, minor or major.
func bump(current, level string) string {
	p, _ := semverParts(current)
	switch level {
	case "major":
		return fmt.Sprintf("%d.0.0", p[0]+1)
	case "minor":
		return fmt.Sprintf("%d.%d.0", p[0], p[1]+1)
	}
	return fmt.Sprintf("%d.%d.%d", p[0], p[1], p[2]+1)
}

// currentRelease is the version rev is released at: its package.json's
// version, which must be a release tag rev carries. A stray vX.Y.Z tag
// pushed anywhere never moves it, and a retracted release (its tag gone) is
// refused with the remedy rather than guessed past.
func (f *flow) currentRelease(rev string) (string, error) {
	v, _, err := f.releasedAt(rev, false)
	return v, err
}

// releasedAt is currentRelease; with retracted, a release retracted since
// still counts, carried by its retracted marker (which stands on its tag
// object): a later release cut over it, before the retraction, stays
// provable. carrier is the ref that carries the release.
func (f *flow) releasedAt(rev string, retracted bool) (version, carrier string, err error) {
	src, err := f.git.show(rev, "package.json")
	if err != nil {
		return "", "", err
	}
	version, err = packageVersion(src)
	if err != nil {
		return "", "", fmt.Errorf("%s: %w", rev, err)
	}
	carrier = "refs/tags/v" + version
	if _, err := f.git.line("rev-parse", "--verify", "-q", carrier+"^{commit}"); err != nil {
		marker := "refs/" + retractedRef(version)
		_, merr := f.git.line("rev-parse", "--verify", "-q", marker+"^{commit}")
		switch {
		case merr == nil && retracted:
			carrier = marker
		case merr == nil:
			return "", "", fmt.Errorf("%s's package.json says %s, a release that was retracted (refs/%s): land a commit setting package.json back to the release before it, then release again", rev, version, retractedRef(version))
		default:
			return "", "", fmt.Errorf("%s's package.json says %s, but origin has no tag v%s: the release it names was never tagged or its tag was deleted — restore the tag v%s on its release commit if it was released, or land a commit setting package.json back to the newest release the branch carries, then release again", rev, version, version, version)
		}
	}
	on, err := f.git.isAncestor(carrier+"^{commit}", rev)
	if err != nil {
		return "", "", err
	}
	if !on {
		return "", "", fmt.Errorf("%s's package.json says %s, but %s is not an ancestor of it: the tag was moved off the release — restore it on the commit that released %s", rev, version, carrier, version)
	}
	return version, carrier, nil
}

// cutPlan is what the gate decides: the commit a release is cut from and
// the version it is released at now. Base is empty when there is nothing
// to cut, with the reason in Skip.
type cutPlan struct {
	Branch, Base, Current, Skip string
}

// hold runs main's major hold over the facts and returns its verdict:
// release or skip, or an error when it refuses.
func (f *flow) hold(event, branch, input, current, recommended string) (string, error) {
	var stdout, stderr bytes.Buffer
	cmd := exec.Command("bash", f.holdScript) // #nosec G204 -- the hold's path is the workflow's
	cmd.Env = append(os.Environ(), "EVENT="+event, "REF="+branch, "INPUT="+input, "CURRENT="+current, "RECOMMENDED="+recommended)
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	f.say("%s", strings.TrimSpace(stderr.String()))
	if err != nil {
		return "", fmt.Errorf("the major hold refuses %s %q on %s (current %s, recommended %q): %v", event, input, branch, current, recommended, err)
	}
	switch strings.TrimSpace(stdout.String()) {
	case "verdict=release":
		return "release", nil
	case "verdict=skip":
		return "skip", nil
	}
	return "", fmt.Errorf("the major hold answered %q", strings.TrimSpace(stdout.String()))
}

// plan decides the base of a cut of branch: its tip, which an automatic run
// releases only when it is the commit the heavy run proved, and which
// carries commits since its release. want, when set, is the base the gate
// planned: publish cuts exactly that commit, and a branch that moved since
// skips (the next run releases the new tip), and so does a cut that waits
// for its signature: one release at a time. The input's shape is judged by
// main's major hold before anything is installed.
func (f *flow) plan(ctx context.Context, branch, event, input, proven, want string) (cutPlan, error) {
	p := cutPlan{Branch: branch}
	switch event {
	case "workflow_run":
		if branch != "main" || input != "" {
			return p, fmt.Errorf("an automatic run releases main with no input, not %s with %q", branch, input)
		}
	case "workflow_dispatch":
	default:
		return p, fmt.Errorf("event %q: a release follows a Tests run or a dispatch", event)
	}
	if want != "" && !fullSHA.MatchString(want) {
		return p, fmt.Errorf("the planned base %q is not a full commit sha", want)
	}
	if v, err := f.waitingCut(ctx); err != nil {
		return p, err
	} else if v != "" {
		p.Skip = fmt.Sprintf("v%s is cut and waits for its signature, the sign job's or the operator's ("+landingCut+") — to drop it instead, delete the branch %s, and the next release run cuts again", v, cutBranch(v))
		return p, nil
	}
	head, found, err := f.gh.Ref(ctx, "heads/"+branch)
	if err != nil {
		return p, err
	}
	if !found {
		return p, fmt.Errorf("%s does not exist on origin", branch)
	}
	if want != "" && head.SHA != want {
		p.Skip = fmt.Sprintf("%s moved from %s, the base the gate planned, to %s — the next release run cuts the new tip", branch, want, head.SHA)
		return p, nil
	}
	if event == "workflow_run" && head.SHA != proven {
		p.Skip = fmt.Sprintf("%s is at %s, not %s, the commit the heavy run proved — the next green heavy run releases; a dispatch releases now", branch, head.SHA, proven)
		return p, nil
	}
	if err := f.fetch(branch); err != nil {
		return p, err
	}
	if err := f.git.ensureCommit(head.SHA); err != nil {
		return p, err
	}
	if err := f.fetchTags(); err != nil {
		return p, err
	}
	if p.Current, err = f.currentRelease(head.SHA); err != nil {
		return p, err
	}
	since, err := f.git.line("rev-list", "--count", "v"+p.Current+".."+head.SHA)
	if err != nil {
		return p, err
	}
	if since == "0" {
		p.Skip = fmt.Sprintf("no commit since v%s — nothing to release", p.Current)
		return p, nil
	}
	// The input's shape and the hold's refusals that need no
	// recommendation answer before release-it is even installed.
	if _, err := f.hold(event, branch, input, p.Current, ""); err != nil {
		return p, err
	}
	p.Base = head.SHA
	return p, nil
}

// accept judges release-it's proposal for a cut on top of current: the
// version it wrote (proposal) and the one it recommends with no increment
// (recommended, "" when nothing since current bumps). It returns the
// version to release, or "" and the reason to skip, or an error naming the
// proposal and the bounds.
func (f *flow) accept(event, branch, input, current, proposal, recommended string) (version, skip string, err error) {
	patch, minor, major := bump(current, "patch"), bump(current, "minor"), bump(current, "major")
	bounds := fmt.Sprintf("v%s's patch %s or minor %s, the dispatch's exact input, or the major %s dispatched as exactly %s", current, patch, minor, major, major)
	if !releaseVersion.MatchString(proposal) {
		return "", "", fmt.Errorf("release-it proposes %q, which is no release version X.Y.Z: the bounds are %s", proposal, bounds)
	}
	switch recommended {
	case "", patch, minor, major:
	default:
		return "", "", fmt.Errorf("release-it recommends %q over v%s, which is none of its successors %s, %s, %s: refusing the handover", recommended, current, patch, minor, major)
	}
	verdict, err := f.hold(event, branch, input, current, recommended)
	if err != nil {
		return "", "", err
	}
	if verdict == "skip" {
		return "", fmt.Sprintf("the major hold holds v%s until an operator dispatches it", recommended), nil
	}
	refuse := func() (string, string, error) {
		return "", "", fmt.Errorf("release-it proposes v%s for %s %q on %s, outside the bounds: %s", proposal, event, input, branch, bounds)
	}
	switch input {
	case "":
		if recommended == "" {
			return "", fmt.Sprintf("release-it recommends no release since v%s — nothing to release", current), nil
		}
		if proposal != recommended || (proposal != patch && proposal != minor) {
			return refuse()
		}
	case "patch", "minor":
		if proposal != bump(current, input) {
			return refuse()
		}
	default:
		if proposal != input {
			return refuse()
		}
		p, _ := semverParts(proposal)
		c, _ := semverParts(current)
		if p[0] != c[0] && proposal != major {
			return refuse()
		}
		if !semverLess(current, proposal) {
			return refuse()
		}
	}
	return proposal, "", nil
}

// admissible reports whether rc's version is the one its run could have
// cut from its parent, under the event and input the run recorded (in) —
// the event cross-checked against the run's own by intentMatches: the
// parent's release carried by its tag, commits since, and accept's bounds
// with the recorded recommendation, main's hold judging it. An automatic
// run releases a patch or minor only and is held on a major; a dispatch
// releases exactly what its input asks.
func (f *flow) admissible(rc releaseCommit, in intent) error {
	if in.Event == "workflow_run" && in.Input != "" {
		return fmt.Errorf("the run recorded an automatic release with the input %q", in.Input)
	}
	current, carrier, err := f.releasedAt(rc.Parent, true)
	if err != nil {
		return err
	}
	since, err := f.git.line("rev-list", "--count", carrier+"^{commit}.."+rc.Parent)
	if err != nil {
		return err
	}
	if since == "0" {
		return fmt.Errorf("v%s is cut on %s, which carries nothing since v%s", rc.Version, rc.Parent, current)
	}
	v, skip, err := f.accept(in.Event, rc.Branch, in.Input, current, rc.Version, in.Recommended)
	switch {
	case err != nil:
		return err
	case skip != "":
		return fmt.Errorf("v%s on %s: %s", rc.Version, rc.Branch, skip)
	case v != rc.Version:
		return fmt.Errorf("the run's %s %q releases v%s, not v%s", in.Event, in.Input, v, rc.Version)
	}
	return nil
}
