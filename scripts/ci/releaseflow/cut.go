package main

import (
	"context"
	"fmt"
	"slices"
	"strings"
)

// A cut is a release commit waiting for its signature: publish writes it on a
// branch of its own, never on the line it releases, and the commit that lands
// is written from it, by the sign job under the release key (sign.go) or by the
// operator under his own (land.go).

// cutPrefix names the cut branches. It stays outside release/*, the pattern
// of the maintenance lines and of their ruleset, and holds no slash: a branch
// named as the part before one would refuse every cut.
const cutPrefix = "release-cut-v"

// landingCut is where the operator finds the command that signs and lands a
// cut: main's page, never the file of that name in the checkout he reads it
// from, which a pull request may have rewritten.
const landingCut = "https://github.com/iterion-cloud/iterion/blob/main/docs/merge-policy.md#landing-the-cut"

func cutBranch(version string) string { return cutPrefix + version }

// signersPath lists the OpenPGP keys whose signature makes a commit of main,
// one primary key fingerprint a line; land.sh reads the same file.
const signersPath = "scripts/ci/main-signers"

// releaseSigners are the fingerprints whose signature main's tip accepts on a
// release: those of its every commit, and those of releases alone.
func (f *flow) releaseSigners() ([]string, error) {
	every, err := f.signersAt(signersPath)
	if err != nil {
		return nil, err
	}
	releases, err := f.signersAt(releaseSignersPath)
	return append(every, releases...), err
}

// signersAt are the fingerprints a signers file of main's tip lists.
func (f *flow) signersAt(path string) ([]string, error) {
	if err := f.fetch("main"); err != nil {
		return nil, err
	}
	src, err := f.git.show("refs/remotes/origin/main", path)
	if err != nil {
		return nil, fmt.Errorf("read the keys main accepts: %w", err)
	}
	var fprs []string
	for _, line := range strings.Split(string(src), "\n") {
		if fields := strings.Fields(line); len(fields) > 0 && fullFingerprint.MatchString(fields[0]) {
			fprs = append(fprs, fields[0])
		}
	}
	return fprs, nil
}

// signedBy judges where rc comes from, by what GitHub says of it. Landed, it
// belongs to no pull request and is signed by GitHub — signer is then "" —
// or by a key main lists for a release, whose fingerprint signer is. On its cut
// branch (onCut) it is GitHub's own, the publish job's, and belongs to no
// pull request but one of that branch.
func (f *flow) signedBy(ctx context.Context, rc releaseCommit, onCut bool) (signer string, err error) {
	p, err := f.gh.Provenance(ctx, rc.SHA)
	if err != nil {
		return "", fmt.Errorf("read %s's provenance: %w", rc.SHA, err)
	}
	// The pending marker stays in both cases: on a cut, reconcile deletes it
	// once the branch is gone; on a landed commit, it is what a later run
	// finishes the release from.
	remedy := fmt.Sprintf("an operator inspects it and deletes the branch %s, and the next release run cuts again", cutBranch(rc.Version))
	if !onCut {
		remedy = fmt.Sprintf("GitHub may still be reading a signature it has just received: run this again in a few minutes. If it stays so, an operator inspects the commit, its key's account and its pull requests, and keeps refs/%s, which the release is finished from", pendingRef(rc.Version))
	}
	refuse := func(why string) (string, error) {
		return "", fmt.Errorf("%s says it is the release commit of v%s, but GitHub reports signature valid=%v signed-by-GitHub=%v and %d pull request(s)%s: not adopted — %s", rc.SHA, rc.Version, p.SignatureValid, p.SignedByGitHub, p.PullRequests, why, remedy)
	}
	if !p.SignatureValid {
		return refuse("")
	}
	if onCut {
		if !p.SignedByGitHub {
			return refuse("")
		}
		if p.PullRequests == 0 {
			return "", nil
		}
		pulls, err := f.gh.CommitPulls(ctx, rc.SHA)
		if err != nil {
			return "", fmt.Errorf("read %s's pull requests: %w", rc.SHA, err)
		}
		if len(pulls) < p.PullRequests {
			return refuse(fmt.Sprintf(", of which it lists %d", len(pulls)))
		}
		for _, pr := range pulls {
			if pr.Head.Ref != cutBranch(rc.Version) || pr.Head.Repo.FullName != f.repo {
				return refuse(fmt.Sprintf(", among them #%d of %s:%s, which is not %s's own", pr.Number, pr.Head.Repo.FullName, pr.Head.Ref, cutBranch(rc.Version)))
			}
		}
		return "", nil
	}
	if p.PullRequests != 0 {
		return refuse("")
	}
	if p.SignedByGitHub {
		return "", nil
	}
	signers, err := f.releaseSigners()
	if err != nil {
		return "", err
	}
	if p.KeyID != "" {
		for _, fpr := range signers {
			if strings.EqualFold(fpr[len(fpr)-16:], p.KeyID) {
				return fpr, nil
			}
		}
	}
	return refuse(fmt.Sprintf(", by the key %q, which neither %s nor %s of main lists", p.KeyID, signersPath, releaseSignersPath))
}

// findCut finds the release commit waiting on version's cut branch, proven
// whole (prove). found is false when the branch does not exist or holds
// nothing over base: the publish job stopped before its commit.
func (f *flow) findCut(ctx context.Context, version, base string) (rc releaseCommit, found bool, err error) {
	cut := cutBranch(version)
	tip, found, err := f.gh.Ref(ctx, "heads/"+cut)
	if err != nil || !found || tip.SHA == base {
		return rc, false, err
	}
	if err := f.fetch(cut); err != nil {
		return rc, false, err
	}
	if err := f.git.ensureCommit(tip.SHA); err != nil {
		return rc, false, err
	}
	parents, err := f.git.line("rev-list", "--parents", "-n", "1", tip.SHA)
	if err != nil {
		return rc, false, err
	}
	msg, err := f.git.run("log", "-1", "--format=%B", tip.SHA)
	if err != nil {
		return rc, false, err
	}
	// The operator signs this message as it is: it must be publish's own, to
	// the byte, not only one that carries the trailers.
	run, _ := releaseRunOf(strings.TrimRight(msg, "\n"))
	headline, body := cutMessage(version, base, run)
	if parents != tip.SHA+" "+base || strings.TrimRight(msg, "\n") != headline+"\n\n"+body {
		return rc, false, fmt.Errorf("%s is at %s, which is not v%s's release commit on %s alone: not adopted — an operator inspects it, and deletes the branch to drop the cut", cut, tip.SHA, version, base)
	}
	rc = releaseCommit{SHA: tip.SHA, Parent: base, Version: version}
	if err := f.prove(ctx, &rc, msg, true); err != nil {
		return rc, false, err
	}
	return rc, true, nil
}

// waits reports whether version's cut can still be signed: its branch holds
// a commit over base, and a line it can land on still stands on base.
func (f *flow) waits(ctx context.Context, version, base string, lines []string) (bool, error) {
	cut, found, err := f.gh.Ref(ctx, "heads/"+cutBranch(version))
	if err != nil || !found || cut.SHA == base {
		return false, err
	}
	for _, b := range lines {
		if tip, found, err := f.gh.Ref(ctx, "heads/"+b); err != nil {
			return false, err
		} else if found && tip.SHA == base {
			return true, nil
		}
	}
	return false, nil
}

// waitingCut is a version whose cut waits for its signature, "" when none
// does. The gate reads it after reconcile, which drops a cut that can no
// longer land.
func (f *flow) waitingCut(ctx context.Context) (string, error) {
	pending, err := f.gh.MatchingRefs(ctx, pendingPrefix)
	if err != nil {
		return "", err
	}
	slices.SortFunc(pending, func(a, b namedRef) int { return strings.Compare(a.Ref, b.Ref) })
	for _, marker := range pending {
		version, ok := pendingVersion(marker)
		if !ok {
			continue
		}
		if cut, found, err := f.gh.Ref(ctx, "heads/"+cutBranch(version)); err != nil {
			return "", err
		} else if found && cut.SHA != marker.Object.SHA {
			return version, nil
		}
	}
	return "", nil
}

// deleteCutBranch deletes version's cut branch, if it exists.
func (f *flow) deleteCutBranch(ctx context.Context, version string) error {
	ref := "heads/" + cutBranch(version)
	if _, found, err := f.gh.Ref(ctx, ref); err != nil || !found {
		return err
	}
	return f.dropRef(ctx, ref)
}

// dropCut deletes a release that never landed: its cut branch, then its
// pending marker, which a run that stops in between finds again. A pull
// request somebody opened from the branch is theirs to close: this program
// holds no permission on it in a workflow.
func (f *flow) dropCut(ctx context.Context, version string) error {
	if err := f.deleteCutBranch(ctx, version); err != nil {
		return err
	}
	return f.dropRef(ctx, pendingRef(version))
}

// retireCut deletes the cut branch of a release that landed. On the
// operator's machine it first closes the pull requests opened from it, with
// one comment naming the commit that landed in their place.
func (f *flow) retireCut(ctx context.Context, rc releaseCommit) error {
	if f.operator != nil && !f.operator.ci {
		pulls, err := f.gh.OpenPullsOf(ctx, cutBranch(rc.Version))
		if err != nil {
			return fmt.Errorf("list %s's pull requests: %w", cutBranch(rc.Version), err)
		}
		note := fmt.Sprintf("Released as %s, tagged %s: the same tree, message and author, signed by the operator ("+landingCut+").", rc.SHA, rc.tag())
		for _, pr := range pulls {
			said, err := f.gh.Comments(ctx, pr.Number)
			if err != nil {
				return fmt.Errorf("read pull request #%d's comments: %w", pr.Number, err)
			}
			if !slices.Contains(said, note) {
				if err := f.gh.Comment(ctx, pr.Number, note); err != nil {
					return fmt.Errorf("comment pull request #%d: %w", pr.Number, err)
				}
			}
			if err := f.gh.ClosePull(ctx, pr.Number); err != nil {
				return fmt.Errorf("close pull request #%d: %w", pr.Number, err)
			}
			f.say("closed pull request #%d", pr.Number)
		}
	}
	return f.deleteCutBranch(ctx, rc.Version)
}

// dropOrphanCuts deletes the cut branches no pending marker stands for: a
// marker deleted by hand leaves one, and publish refuses to cut a version whose
// cut branch exists.
func (f *flow) dropOrphanCuts(ctx context.Context) error {
	cuts, err := f.gh.MatchingRefs(ctx, "heads/"+cutPrefix)
	if err != nil {
		return err
	}
	for _, c := range cuts {
		version := strings.TrimPrefix(c.Ref, "refs/heads/"+cutPrefix)
		if !releaseVersion.MatchString(version) {
			continue
		}
		// Read once the branch is known: publish writes the marker first.
		if _, pending, err := f.gh.Ref(ctx, pendingRef(version)); err != nil {
			return err
		} else if pending {
			continue
		}
		if err := f.dropRef(ctx, "heads/"+cutBranch(version)); err != nil {
			return err
		}
		f.say("::notice::%s stood for no pending release: deleted", cutBranch(version))
	}
	return nil
}
