package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gofrs/flock"

	"github.com/iterion-cloud/iterion/internal/gittest"
	"github.com/iterion-cloud/iterion/internal/testfs"
)

// signedWorld is a world whose main lists the operator's key, whose GitHub
// knows it, and whose checkout is the operator's.
type signedWorld struct {
	*world
	gnupg, key string
}

func newSignedWorld(t *testing.T) *signedWorld {
	t.Helper()
	w := &signedWorld{world: newWorld(t)}
	w.gnupg, w.key = gittest.OperatorKey(t)
	w.gh.gnupg = w.gnupg
	w.baseSHA = landOnMain(t, w.world, "ci: the keys main accepts", map[string]string{signersPath: "# keys\n" + w.key + " the operator\n", releaseSignersPath: "# none yet\n"})
	w.atMain(t)
	// The operator's identity is his git configuration's: gittest's
	// environment names another. log.showSignature is a taste of his that
	// prints into every log git answers, and i18n.commitEncoding one that
	// writes a header into every commit.
	for _, kv := range [][2]string{{"user.name", "the operator"}, {"user.email", "test@iterion.invalid"}, {"user.signingkey", w.key}, {"log.showSignature", "true"}, {"i18n.commitEncoding", "ISO-8859-1"}} {
		gittest.Run(t, w.work, "config", kv[0], kv[1])
	}
	return w
}

// atMain puts the checkout on main's tip, as release-land.sh's clone is.
func (w *signedWorld) atMain(t *testing.T) {
	t.Helper()
	gittest.Run(t, w.work, "fetch", "-q", "--prune", "--force", "--no-tags", "origin", "+refs/heads/main:refs/remotes/origin/main", "+refs/tags/*:refs/tags/*")
	gittest.Run(t, w.work, "checkout", "-q", "-f", "--detach", "refs/remotes/origin/main")
}

// operator is a flow on the operator's machine.
func (w *signedWorld) operator(t *testing.T, log io.Writer) *flow {
	t.Helper()
	f := w.flow(log)
	f.gh = w.gh.clientWith(fakeOperatorToken)
	f.committer = nil
	f.runID = ""
	f.git.env = append(gittest.Env(), "GNUPGHOME="+w.gnupg)
	f.operator = &operator{lock: filepath.Join(t.TempDir(), "land.lock"), lockWait: 300 * time.Millisecond}
	return f
}

// cutMain cuts v1.1.0 of main and returns the commit that waits.
func (w *signedWorld) cutMain(t *testing.T) string {
	t.Helper()
	f, log := mustFlow(t, w.world)
	w.prepare("1.1.0", punctuated, nil)
	if err := w.cut(f, collectCut(t, w.world, f), "main", "workflow_dispatch", "", "", w.baseSHA); err != nil {
		t.Fatalf("publish: %v\n%s", err, log)
	}
	w.atMain(t)
	cut := refAt(w.world, "heads/release-cut-v1.1.0")
	if cut == "" || !strings.Contains(log.String(), "::notice::v1.1.0 is cut as "+cut) || !strings.Contains(log.String(), landingCut) {
		t.Fatalf("the cut is %q, want the branch and a notice naming the command\n%s", cut, log)
	}
	return cut
}

// untouched fails when anything of v1.1.0 landed: main at tip, no tag, no
// Release, no dispatch, no done marker.
func (w *signedWorld) untouched(t *testing.T, tip string) {
	t.Helper()
	if got := refAt(w.world, "heads/main"); got != tip {
		t.Errorf("main is at %s, want %s", got, tip)
	}
	if refAt(w.world, "tags/v1.1.0") != "" || len(w.gh.releases) != 0 || len(w.gh.dispatched) != 0 || refAt(w.world, doneRef("1.1.0")) != "" {
		t.Errorf("written: tag %q, releases %v, dispatched %v, done %q", refAt(w.world, "tags/v1.1.0"), w.gh.releases, w.gh.dispatched, refAt(w.world, doneRef("1.1.0")))
	}
}

// finished fails unless v1.1.0 is wholly released, once.
func (w *signedWorld) finished(t *testing.T, log *bytes.Buffer) {
	t.Helper()
	if refAt(w.world, doneRef("1.1.0")) == "" || refAt(w.world, doneRef("1.1.0")) != refAt(w.world, "tags/v1.1.0") || refAt(w.world, pendingRef("1.1.0")) != "" || refAt(w.world, "heads/release-cut-v1.1.0") != "" {
		t.Errorf("done %q, tag %q, pending %q, cut %q\n%s", refAt(w.world, doneRef("1.1.0")), refAt(w.world, "tags/v1.1.0"), refAt(w.world, pendingRef("1.1.0")), refAt(w.world, "heads/release-cut-v1.1.0"), log)
	}
	if w.gh.releases["v1.1.0"] == nil || w.gh.releases["v1.1.0"].Body != punctuated {
		t.Errorf("the Release is %+v", w.gh.releases["v1.1.0"])
	}
	if got := slices.Compact(slices.Sorted(slices.Values(w.gh.dispatched))); len(got) != 6 || len(w.gh.dispatched) != 6 {
		t.Errorf("dispatched %v, want each of the six targets once", w.gh.dispatched)
	}
}

// TestTheOperatorSignsAndLandsTheCut: publish writes the release commit on
// its cut branch and nothing past it; land pushes, under the operator's
// signature, a commit that differs from it by its committer and signature
// alone, and a signed tag, then finishes every stage. Every reader then
// adopts the release.
func TestTheOperatorSignsAndLandsTheCut(t *testing.T) {
	ctx := context.Background()
	w := newSignedWorld(t)
	cut := w.cutMain(t)
	w.untouched(t, w.baseSHA)
	if refAt(w.world, pendingRef("1.1.0")) != w.baseSHA {
		t.Errorf("the pending marker is %q, want the base", refAt(w.world, pendingRef("1.1.0")))
	}
	w.gh.openPull(12, fakeRepo, "release-cut-v1.1.0")
	var log bytes.Buffer
	if err := w.operator(t, &log).land(ctx, ""); err != nil {
		t.Fatalf("land: %v\n%s", err, &log)
	}
	w.finished(t, &log)
	if want := "signing v1.1.0: " + cut + ", cut from main at " + w.baseSHA + " by a dispatch, which asks for no green heavy run, https://github.com/" + fakeRepo + "/actions/runs/" + fakeRunID; !strings.Contains(log.String(), want) {
		t.Errorf("the operator is not told what he signs, %q:\n%s", want, &log)
	}

	sha := refAt(w.world, "heads/main")
	raw := func(sha string) string {
		out, err := gittest.Cmd(w.origin, "cat-file", "commit", sha).Output()
		if err != nil {
			t.Fatal(err)
		}
		return string(out)
	}
	if carriedOver(raw(sha)) != carriedOver(raw(cut)) || sha == cut {
		t.Errorf("landed\n%s\nwant the cut's but for its committer and signature\n%s", raw(sha), raw(cut))
	}
	if !strings.Contains(raw(sha), "\ncommitter the operator <test@iterion.invalid> ") {
		t.Errorf("the committer is not the operator:\n%s", raw(sha))
	}
	for _, args := range [][]string{{"verify-commit", sha}, {"verify-tag", "v1.1.0"}} {
		cmd := gittest.Cmd(w.origin, args...)
		cmd.Env = append(cmd.Env, "GNUPGHOME="+w.gnupg)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Errorf("git %v: %v\n%s", args, err, out)
		}
	}
	tag := gittest.Run(t, w.origin, "cat-file", "tag", "v1.1.0")
	if _, msg, _ := strings.Cut(tag, "\n\n"); !strings.HasPrefix(msg, tagMessage("1.1.0")+"-----BEGIN PGP") || !strings.Contains(tag, "object "+sha+"\n") || !strings.Contains(tag, "\ntagger the operator <test@iterion.invalid> ") {
		t.Errorf("the tag is\n%s", tag)
	}
	if got := gittest.Run(t, w.work, "for-each-ref", "--format=%(objectname)", "refs/tags/v1.1.0"); got != "" && got != refAt(w.world, "tags/v1.1.0") {
		t.Errorf("the checkout holds another v1.1.0: %s", got)
	}
	if pr := w.gh.prs[12]; pr.State != "closed" || len(pr.Comments) != 1 || !strings.Contains(pr.Comments[0], sha) {
		t.Errorf("the cut's pull request is %+v, want it closed under one comment naming %s", pr, sha)
	}
	ci, _ := mustFlow(t, w.world)
	if err := ci.verifyTag(ctx, "refs/tags/v1.1.0", sha, io.Discard); err != nil {
		t.Errorf("verify-tag: %v", err)
	}
	w.atMain(t)
	if err := w.operator(t, &log).land(ctx, "1.1.0"); err == nil || !strings.Contains(err.Error(), "v1.1.0 is not pending") {
		t.Errorf("landing it again: %v", err)
	}
}

// TestALineReleaseLandsOnItsLine: the line is the one the run's intent
// recorded.
func TestALineReleaseLandsOnItsLine(t *testing.T) {
	w := newSignedWorld(t)
	gittest.Run(t, w.origin, "update-ref", "refs/heads/release/v1", w.baseSHA)
	f, _ := mustFlow(t, w.world)
	w.prepare("1.1.0", punctuated, nil)
	if err := w.cut(f, collectCut(t, w.world, f), "release/v1", "workflow_dispatch", "minor", "", w.baseSHA); err != nil {
		t.Fatal(err)
	}
	tip := landOnMain(t, w.world, "feat!: the next major", nil)
	w.atMain(t)
	var log bytes.Buffer
	if err := w.operator(t, &log).land(context.Background(), ""); err != nil {
		t.Fatalf("land: %v\n%s", err, &log)
	}
	if refAt(w.world, "heads/main") != tip || refAt(w.world, "heads/release/v1") != w.originRef("refs/tags/v1.1.0^{commit}") || refAt(w.world, doneRef("1.1.0")) == "" {
		t.Errorf("main %s, release/v1 %s, tag on %s", refAt(w.world, "heads/main"), refAt(w.world, "heads/release/v1"), w.originRef("refs/tags/v1.1.0^{commit}"))
	}
}

// onCut writes a commit over the waiting cut's tip, GitHub's own as far as
// its provenance says, and moves the branch to it.
func (w *signedWorld) onCut(t *testing.T, parent, msg string) string {
	t.Helper()
	tree := gittest.Run(t, w.origin, "rev-parse", "refs/heads/release-cut-v1.1.0^{tree}")
	cmd := gittest.Cmd(w.origin, "commit-tree", tree, "-p", parent)
	cmd.Env = append(cmd.Env, "GIT_AUTHOR_NAME="+fakeAppAuthorName, "GIT_AUTHOR_EMAIL="+fakeAppAuthorEmail)
	cmd.Stdin = strings.NewReader(msg)
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	sha := strings.TrimSpace(string(out))
	w.gh.created[sha] = true
	gittest.Run(t, w.origin, "update-ref", "refs/heads/release-cut-v1.1.0", sha)
	return sha
}

// TestLandRefusesWhatItCannotProveOrSign: each refusal leaves main, the tag
// and every later stage unwritten.
func TestLandRefusesWhatItCannotProveOrSign(t *testing.T) {
	setKey := func(t *testing.T, w *signedWorld, key string) {
		gittest.Run(t, w.work, "config", "user.signingkey", key)
	}
	for _, tc := range []struct {
		name, version string
		bend          func(t *testing.T, w *signedWorld, f *flow, cut string)
		want          string
	}{
		{name: "main moved past the base", bend: func(t *testing.T, w *signedWorld, _ *flow, _ string) {
			landOnMain(t, w.world, "fix: a merge", nil)
			w.atMain(t)
		}, want: "the cut is stale"},
		{name: "a cut GitHub did not sign", bend: func(_ *testing.T, w *signedWorld, _ *flow, cut string) { w.gh.unsigned[cut] = true }, want: "signature valid=false"},
		{name: "a cut the operator's key signed", bend: func(t *testing.T, w *signedWorld, f *flow, cut string) {
			signed, _, err := f.signCommit(releaseCommit{SHA: cut, Parent: w.baseSHA, Version: "1.1.0"})
			if err != nil {
				t.Fatal(err)
			}
			gittest.Run(t, w.work, "push", "-q", "-f", "origin", signed+":refs/heads/release-cut-v1.1.0")
		}, want: "signed-by-GitHub=false"},
		{name: "a cut under another author", bend: func(t *testing.T, w *signedWorld, _ *flow, cut string) {
			msg := gittest.Run(t, w.origin, "log", "-1", "--format=%B", cut)
			tree := gittest.Run(t, w.origin, "rev-parse", cut+"^{tree}")
			sha := gittest.Run(t, w.origin, "commit-tree", tree, "-p", w.baseSHA, "-m", msg)
			w.gh.created[sha] = true
			gittest.Run(t, w.origin, "update-ref", "refs/heads/release-cut-v1.1.0", sha)
		}, want: "none of"},
		{name: "a cut whose run recorded another change", bend: func(t *testing.T, w *signedWorld, _ *flow, _ string) {
			in := recordedOf(t, w.world)
			in.Change = strings.Repeat("a", 64)
			w.gh.artifacts[fakeRunID] = nil
			w.gh.addArtifact(fakeRunID, intentArtifact, intentFile, in.encode())
		}, want: "is not what its run recorded"},
		{name: "a cut whose run recorded another line", bend: func(t *testing.T, w *signedWorld, _ *flow, _ string) {
			in := recordedOf(t, w.world)
			in.Branch = "release/v7"
			w.gh.artifacts[fakeRunID] = nil
			w.gh.addArtifact(fakeRunID, intentArtifact, intentFile, in.encode())
		}, want: `recorded a release of "release/v7"`},
		{name: "a cut whose run lost its intent", bend: func(_ *testing.T, w *signedWorld, _ *flow, _ string) { w.gh.artifacts[fakeRunID] = nil }, want: "its run is not proven"},
		{name: "a commit over the cut", bend: func(t *testing.T, w *signedWorld, _ *flow, cut string) {
			w.onCut(t, cut, gittest.Run(t, w.origin, "log", "-1", "--format=%B", cut))
		}, want: "which is not v1.1.0's release commit"},
		{name: "a cut with another message", bend: func(t *testing.T, w *signedWorld, _ *flow, _ string) {
			w.onCut(t, w.baseSHA, "chore: release v1.1.0")
		}, want: "which is not v1.1.0's release commit"},
		{name: "a cut with a text its run did not write", bend: func(t *testing.T, w *signedWorld, _ *flow, cut string) {
			subject, rest, _ := strings.Cut(gittest.Run(t, w.origin, "log", "-1", "--format=%B", cut), "\n\n")
			w.onCut(t, w.baseSHA, subject+"\n\nFixes #1. Any text at all.\n\n"+rest)
		}, want: "which is not v1.1.0's release commit"},
		{name: "a cut with a line after its run", bend: func(t *testing.T, w *signedWorld, _ *flow, cut string) {
			w.onCut(t, w.baseSHA, gittest.Run(t, w.origin, "log", "-1", "--format=%B", cut)+"\nFixes #1. Any text at all.")
		}, want: "which is not v1.1.0's release commit"},
		{name: "a cut without its skip instruction", bend: func(t *testing.T, w *signedWorld, _ *flow, cut string) {
			w.onCut(t, w.baseSHA, strings.Replace(gittest.Run(t, w.origin, "log", "-1", "--format=%B", cut), "\n"+skipCI+"\n", "", 1))
		}, want: "which is not v1.1.0's release commit"},
		{name: "another repository's pull request, were GitHub to list it", bend: func(_ *testing.T, w *signedWorld, _ *flow, _ string) {
			w.gh.openPull(13, "mallory/iterion", "release-cut-v1.1.0")
		}, want: "#13 of mallory/iterion"},
		{name: "a pull request from another branch holds the cut", bend: func(t *testing.T, w *signedWorld, _ *flow, cut string) {
			gittest.Run(t, w.origin, "update-ref", "refs/heads/side", cut)
			w.gh.openPull(12, fakeRepo, "release-cut-v1.1.0")
			w.gh.openPull(14, fakeRepo, "side")
		}, want: "#14 of " + fakeRepo + ":side"},
		{name: "a pull request GitHub counts and does not list", bend: func(_ *testing.T, w *signedWorld, _ *flow, cut string) { w.gh.pulls[cut] = 1 }, want: "of which it lists 0"},
		{name: "a key main does not list", bend: func(t *testing.T, w *signedWorld, _ *flow, _ string) {
			setKey(t, w, gittest.NewSigningKey(t, w.gnupg, "iterion test two <test@iterion.invalid>"))
		}, want: "does not list the key"},
		{name: "a subkey of the listed key", bend: func(t *testing.T, w *signedWorld, _ *flow, _ string) {
			// gpg signs with the newest signing subkey of the key it is given.
			gittest.GPG(t, w.gnupg, "--quick-add-key", w.key, "rsa3072", "sign", "never")
		}, want: "sign with the primary one (git config user.signingkey '"},
		{name: "a committer the key does not name", bend: func(t *testing.T, w *signedWorld, _ *flow, _ string) {
			gittest.Run(t, w.work, "config", "user.email", "other@iterion.invalid")
		}, want: "no valid user id for the committer's email other@iterion.invalid"},
		{name: "a committer whose email ends the key's", bend: func(t *testing.T, w *signedWorld, _ *flow, _ string) {
			gittest.Run(t, w.work, "config", "user.email", "st@iterion.invalid")
		}, want: "no valid user id for the committer's email st@iterion.invalid"},
		{name: "a committer the key named once", bend: func(t *testing.T, w *signedWorld, _ *flow, _ string) {
			gittest.GPG(t, w.gnupg, "--quick-add-uid", w.key, "old <old@iterion.invalid>")
			gittest.GPG(t, w.gnupg, "--quick-revoke-uid", w.key, "old <old@iterion.invalid>")
			gittest.Run(t, w.work, "config", "user.email", "old@iterion.invalid")
		}, want: "no valid user id for the committer's email old@iterion.invalid"},
		{name: "a key the machine does not hold", bend: func(t *testing.T, _ *signedWorld, f *flow, _ string) {
			f.git.env = append(f.git.env, "GNUPGHOME="+gittest.GPGHome(t))
		}, want: "sign the release commit"},
		{name: "an SSH signature", bend: func(t *testing.T, w *signedWorld, _ *flow, _ string) {
			gittest.Run(t, w.work, "config", "gpg.format", "ssh")
		}, want: "gpg.format is ssh"},
		{name: "a signature of something else", bend: func(t *testing.T, w *signedWorld, _ *flow, _ string) {
			w.bendGPG(t, "*-bsau*", `echo else | "$gpg" "$@"`)
		}, want: "does not verify here"},
		{name: "a key gpg reads as expired", bend: func(t *testing.T, w *signedWorld, _ *flow, _ string) {
			w.bendGPG(t, "*--verify*", `"$gpg" "$@" | sed 's/GOODSIG/EXPKEYSIG/'`)
		}, want: `does not verify here (git reads it as "Y `},
		{name: "a commit written under another author", bend: func(t *testing.T, _ *signedWorld, _ *flow, _ string) {
			bend(t, "commit-tree", "export GIT_AUTHOR_NAME=mallory")
		}, want: "does not carry over the tree, parent, author and message"},
		{name: "a tag with another message", bend: func(t *testing.T, _ *signedWorld, _ *flow, _ string) {
			bend(t, "tag -s", `cat >/dev/null; echo 'Release 1.1.0' | "$real" "$@"; exit`)
		}, want: "does not carry v1.1.0's message"},
		{name: "a shallow checkout", bend: func(t *testing.T, w *signedWorld, f *flow, _ string) {
			f.git.dir = filepath.Join(t.TempDir(), "shallow")
			gittest.Run(t, w.work, "clone", "-q", "--depth=1", "file://"+w.origin, f.git.dir)
		}, want: "the checkout is shallow"},
		{name: "a release run in progress", bend: func(_ *testing.T, w *signedWorld, _ *flow, _ string) {
			w.gh.runs["version.yml"] = []workflowRun{{ID: 1, Status: "completed"}, {ID: 2, Status: "in_progress", HTMLURL: "https://example.invalid/2"}}
		}, want: "a release run is not completed (https://example.invalid/2)"},
		{name: "a done marker no release wrote", bend: func(t *testing.T, w *signedWorld, _ *flow, _ string) {
			gittest.Run(t, w.origin, "update-ref", "refs/"+doneRef("1.1.0"), w.baseSHA)
		}, want: "no release wrote it"},
		{name: "a done marker on a tag no release wrote", bend: func(t *testing.T, w *signedWorld, _ *flow, _ string) {
			gittest.Run(t, w.origin, "tag", "-a", "-m", tagMessage("1.1.0"), "v1.1.0", w.baseSHA)
			gittest.Run(t, w.origin, "update-ref", "refs/"+doneRef("1.1.0"), "refs/tags/v1.1.0")
			w.atMain(t)
		}, want: "its tag is on no release commit of it"},
		{name: "a done marker on another version's release", bend: func(t *testing.T, w *signedWorld, _ *flow, _ string) {
			headline, body := cutMessage("1.2.0", w.baseSHA, fakeRunID)
			sha := landOnMain(t, w.world, headline+"\n\n"+body, nil)
			gittest.Run(t, w.origin, "tag", "-a", "-m", tagMessage("1.1.0"), "v1.1.0", sha)
			gittest.Run(t, w.origin, "update-ref", "refs/"+doneRef("1.1.0"), "refs/tags/v1.1.0")
			w.atMain(t)
		}, want: "its tag is on no release commit of it"},
		{name: "a done marker on a release nobody signed the tag of", bend: func(t *testing.T, w *signedWorld, f *flow, cut string) {
			sha, _, err := f.signCommit(releaseCommit{SHA: cut, Parent: w.baseSHA, Version: "1.1.0"})
			if err != nil {
				t.Fatal(err)
			}
			gittest.Run(t, w.work, "push", "-q", "origin", sha+":refs/heads/main")
			gittest.Run(t, w.origin, "update-ref", "refs/tags/v1.1.0", sha)
			gittest.Run(t, w.origin, "update-ref", "refs/"+doneRef("1.1.0"), sha)
			w.atMain(t)
		}, want: "its tag is on no release commit of it"},
		{name: "a done marker on a tag of the waiting cut", bend: func(t *testing.T, w *signedWorld, _ *flow, cut string) {
			gittest.Run(t, w.origin, "tag", "-a", "-m", tagMessage("1.1.0"), "v1.1.0", cut)
			gittest.Run(t, w.origin, "update-ref", "refs/"+doneRef("1.1.0"), "refs/tags/v1.1.0")
			w.atMain(t)
		}, want: "its tag is on no release commit of it"},
		{name: "a tag of the version, before any signature", bend: func(t *testing.T, w *signedWorld, f *flow, _ string) {
			gittest.Run(t, w.origin, "update-ref", "refs/tags/v1.1.0", w.firstSHA)
			w.atMain(t)
			f.git.env = append(f.git.env, "GNUPGHOME="+gittest.GPGHome(t))
		}, want: "refs/tags/v1.1.0 is at"},
		{name: "a lock that does not open", bend: func(_ *testing.T, _ *signedWorld, f *flow, _ string) {
			f.operator.lock = filepath.Join(f.operator.lock, "none", "land.lock")
		}, want: "cannot lock "},
		{name: "a retracted version", bend: func(t *testing.T, w *signedWorld, _ *flow, _ string) {
			gittest.Run(t, w.origin, "update-ref", "refs/"+retractedRef("1.1.0"), w.baseSHA)
		}, want: "was retracted"},
		{name: "two pending releases and no name", bend: func(t *testing.T, w *signedWorld, _ *flow, _ string) {
			gittest.Run(t, w.origin, "update-ref", "refs/"+pendingRef("1.0.1"), w.baseSHA)
		}, want: "2 releases are pending (v1.0.1, v1.1.0): name one"},
		{name: "a version that is not pending", version: "1.0.1", want: "v1.0.1 is not pending"},
		{name: "a version that is none", version: "v1.1.0", want: "is no release version"},
		{name: "a marker with no cut", bend: func(t *testing.T, w *signedWorld, _ *flow, _ string) {
			gittest.Run(t, w.origin, "update-ref", "-d", "refs/heads/release-cut-v1.1.0")
		}, want: "with no commit on release-cut-v1.1.0"},
		{name: "a checkout behind main", bend: func(t *testing.T, w *signedWorld, _ *flow, _ string) {
			gittest.Run(t, w.work, "checkout", "-q", "--detach", w.firstSHA)
		}, want: "not at main's tip"},
		{name: "a modified checkout", bend: func(t *testing.T, w *signedWorld, _ *flow, _ string) {
			writeTree(t, w.work, map[string]string{"README.md": "edited\n"})
		}, want: "the checkout is modified"},
		{name: "a checkout holding a tag of its own", bend: func(t *testing.T, w *signedWorld, _ *flow, _ string) {
			gittest.Run(t, w.work, "tag", "mine", w.firstSHA)
		}, want: "holds refs/tags/mine, which origin does not"},
		{name: "another landing holds the lock", bend: func(t *testing.T, _ *signedWorld, f *flow, _ string) {
			l := flock.New(f.operator.lock)
			if ok, err := l.TryLock(); err != nil || !ok {
				t.Fatal(ok, err)
			}
			t.Cleanup(func() { l.Close() })
		}, want: "another landing holds"},
		{name: "a tag of the version already on origin", bend: func(t *testing.T, w *signedWorld, _ *flow, _ string) {
			bend(t, "push", "\"$real\" -C '"+w.origin+"' update-ref refs/tags/v1.1.0 "+w.firstSHA)
		}, want: "the push was refused and nothing landed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newSignedWorld(t)
			cut := w.cutMain(t)
			var log bytes.Buffer
			f := w.operator(t, &log)
			if tc.bend != nil {
				tc.bend(t, w, f, cut)
			}
			tip := refAt(w.world, "heads/main")
			err := f.land(context.Background(), tc.version)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("land = %v, want %q\n%s", err, tc.want, &log)
			}
			switch tc.name {
			case "a tag of the version already on origin", "a tag of the version, before any signature":
				gittest.Run(t, w.origin, "update-ref", "-d", "refs/tags/v1.1.0")
				_, _ = gittest.Try(w.work, "update-ref", "-d", "refs/tags/v1.1.0")
			case "a done marker on a tag no release wrote", "a done marker on a tag of the waiting cut", "a done marker on another version's release", "a done marker on a release nobody signed the tag of":
				gittest.Run(t, w.origin, "update-ref", "-d", "refs/tags/v1.1.0")
				gittest.Run(t, w.origin, "update-ref", "-d", "refs/"+doneRef("1.1.0"))
				_, _ = gittest.Try(w.work, "update-ref", "-d", "refs/tags/v1.1.0")
			case "a done marker no release wrote":
				gittest.Run(t, w.origin, "update-ref", "-d", "refs/"+doneRef("1.1.0"))
			}
			if refAt(w.world, pendingRef("1.1.0")) == "" {
				t.Errorf("the refusal deleted the pending marker")
			}
			w.untouched(t, tip)
			if got := gittest.Run(t, w.work, "tag", "-l", "mine", "v1.1.0"); got != "" && tc.name != "a checkout holding a tag of its own" {
				t.Errorf("the checkout keeps the tag %q", got)
			} else if got == "" && tc.name == "a checkout holding a tag of its own" {
				t.Errorf("the checkout lost its own tag")
			}
		})
	}
}

// bend puts in front of git a script that runs body, with $real the real
// git, on the calls whose arguments include call; they then go on unless body
// exits. The test fails when no call matched: a pattern that stops matching
// would leave it testing nothing.
func bend(t *testing.T, call, body string) {
	t.Helper()
	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	marked(t, dir)
	testfs.WriteExecutable(t, filepath.Join(dir, "git"), []byte("#!/bin/sh\nreal='"+real+"'\ncase \" $* \" in *\" "+call+" \"*) echo x >>'"+dir+"/bent'\n"+body+"\n;; esac\nexec \"$real\" \"$@\"\n"))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// marked fails the test, once it ran, unless dir/bent was written.
func marked(t *testing.T, dir string) {
	t.Cleanup(func() {
		if _, err := os.Stat(filepath.Join(dir, "bent")); err != nil {
			t.Errorf("the simulated fault never happened: %v", err)
		}
	})
}

// bendGPG has git run, for the gpg calls whose arguments match the shell
// pattern call, body instead of gpg, with $gpg the real one.
func (w *signedWorld) bendGPG(t *testing.T, call, body string) {
	t.Helper()
	gpg, err := exec.LookPath("gpg")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	marked(t, dir)
	program := filepath.Join(dir, "gpg")
	testfs.WriteExecutable(t, program, []byte("#!/bin/sh\ngpg='"+gpg+"'\ncase \"$*\" in "+call+") echo x >>'"+dir+"/bent'\n"+body+"\nexit ;; esac\nexec \"$gpg\" \"$@\"\n"))
	gittest.Run(t, w.work, "config", "gpg.program", program)
}

// TestAFailedPushIsJudgedOnOrigin: a push git reports as failed landed when
// origin holds the commit and the tag, whatever git says, at once or while
// it is watched. Only a refusal git names is said one, and the next run lands
// it. Anything else is not known: said so, with an exit status of its own,
// and the next run begins with what landed.
func TestAFailedPushIsJudgedOnOrigin(t *testing.T) {
	ctx := context.Background()
	lands := func(t *testing.T, w *signedWorld) *bytes.Buffer {
		t.Helper()
		var log bytes.Buffer
		if err := w.operator(t, &log).land(ctx, ""); err != nil {
			t.Fatalf("land: %v\n%s", err, &log)
		}
		return &log
	}
	unknown := func(t *testing.T, w *signedWorld, want string) {
		t.Helper()
		var log bytes.Buffer
		err := w.operator(t, &log).land(ctx, "")
		if err == nil || exitStatus(err) != 3 || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), "is not known") || strings.Contains(err.Error(), "nothing landed") {
			t.Fatalf("land = %v, want %q and an outcome that is not known\n%s", err, want, &log)
		}
		if len(w.gh.dispatched) != 0 || len(w.gh.releases) != 0 {
			t.Errorf("written past an unknown push: %v, %v", w.gh.dispatched, w.gh.releases)
		}
	}
	const dead = "\necho 'fatal: the remote end hung up unexpectedly' >&2; exit 128"
	t.Run("the answer was lost", func(t *testing.T) {
		w := newSignedWorld(t)
		w.cutMain(t)
		bend(t, "push", `"$real" "$@" >/dev/null`+dead)
		log := lands(t, w)
		w.finished(t, log)
		if !strings.Contains(log.String(), "but origin holds the release") {
			t.Errorf("the lost answer is not said:\n%s", log)
		}
	})
	t.Run("the answer was lost and main moved on", func(t *testing.T) {
		w := newSignedWorld(t)
		w.cutMain(t)
		bend(t, "push", `"$real" "$@" >/dev/null; s=$("$real" -C '`+w.origin+`' commit-tree -p main -m after 'main^{tree}'); "$real" -C '`+w.origin+`' update-ref refs/heads/main "$s"`+dead)
		if log := lands(t, w); refAt(w.world, doneRef("1.1.0")) == "" {
			t.Errorf("not finished:\n%s", log)
		}
	})
	t.Run("git names a refusal of what landed", func(t *testing.T) {
		w := newSignedWorld(t)
		w.cutMain(t)
		bend(t, "push", `"$real" "$@" >/dev/null; for u; do case $u in *:refs/heads/main) printf '!\t%s\t[remote rejected] (internal error)\n' "$u" ;; esac; done; exit 1`)
		w.finished(t, lands(t, w))
	})
	// taken keeps the objects of a push whose client dies unanswered, for the
	// forge to land them later.
	const taken = `for u; do case $u in *:refs/heads/main) c=${u%%:*} ;; *:refs/tags/*) g=${u%%:*} ;; esac; done; "$real" push -q origin "$c:refs/aside/commit" "$g:refs/aside/tag"`
	take := func(t *testing.T, w *signedWorld) {
		gittest.Run(t, w.origin, "update-ref", "refs/heads/main", "refs/aside/commit")
		gittest.Run(t, w.origin, "update-ref", "refs/tags/v1.1.0", "refs/aside/tag")
	}
	t.Run("the forge takes the push after the connection is lost", func(t *testing.T) {
		w := newSignedWorld(t)
		w.cutMain(t)
		bend(t, "push", taken+dead)
		reads := 0
		w.gh.beforeRef = func(ref string) bool {
			if ref == "refs/heads/main" && w.originRef("refs/aside/tag") != "" {
				if reads++; reads == 3 {
					take(t, w)
				}
			}
			return true
		}
		w.finished(t, lands(t, w))
		if reads < 3 {
			t.Errorf("main was read %d times: the forge never took the push", reads)
		}
	})
	t.Run("the connection is lost, and the forge takes the push later", func(t *testing.T) {
		w := newSignedWorld(t)
		w.cutMain(t)
		t.Run("the lost push", func(t *testing.T) {
			bend(t, "push", taken+dead)
			unknown(t, w, "origin holds 0 of the 2 refs")
		})
		w.untouched(t, w.baseSHA)
		take(t, w)
		sha := refAt(w.world, "heads/main")
		w.atMain(t)
		w.finished(t, lands(t, w))
		if refAt(w.world, "heads/main") != sha {
			t.Errorf("main moved from %s, what the first run pushed, to %s", sha, refAt(w.world, "heads/main"))
		}
	})
	t.Run("the connection is lost, and the forge takes the push while the next run signs", func(t *testing.T) {
		w := newSignedWorld(t)
		w.cutMain(t)
		t.Run("the lost push", func(t *testing.T) {
			bend(t, "push", taken+dead)
			unknown(t, w, "origin holds 0 of the 2 refs")
		})
		sha := w.originRef("refs/aside/commit")
		bend(t, "tag -s", `[ -e "$0.took" ] || { : >"$0.took"; "$real" -C '`+w.origin+`' update-ref refs/heads/main refs/aside/commit; "$real" -C '`+w.origin+`' update-ref refs/tags/v1.1.0 refs/aside/tag; }`)
		w.gh.unread = 2 // GitHub takes a moment to read the first run's signature
		log := lands(t, w)
		w.finished(t, log)
		if refAt(w.world, "heads/main") != sha || !strings.Contains(log.String(), "another run landed v1.1.0 as "+sha) {
			t.Errorf("main is at %s, want the first run's %s\n%s", refAt(w.world, "heads/main"), sha, log)
		}
	})
	t.Run("the forge never reports the refs", func(t *testing.T) {
		w := newSignedWorld(t)
		w.cutMain(t)
		bend(t, "push", `for u; do case $u in *:refs/heads/main) printf '!\t%s\t[remote failure] (remote failed to report status)\n' "$u" ;; esac; done; exit 1`)
		unknown(t, w, "origin holds 0 of the 2 refs")
	})
	t.Run("the forge refused, then takes it", func(t *testing.T) {
		w := newSignedWorld(t)
		w.cutMain(t)
		hook := filepath.Join(w.origin, "hooks", "pre-receive")
		testfs.WriteExecutable(t, hook, []byte("#!/bin/sh\necho 'GH013: Repository rule violations' >&2\nexit 1\n"))
		err := w.operator(t, io.Discard).land(ctx, "")
		if err == nil || exitStatus(err) != 1 || !strings.Contains(err.Error(), "nothing landed") || !strings.Contains(err.Error(), "GH013") {
			t.Fatalf("land = %v, want the forge's refusal", err)
		}
		w.untouched(t, w.baseSHA)
		testfs.WriteExecutable(t, hook, []byte("#!/bin/sh\nexit 0\n"))
		w.finished(t, lands(t, w))
	})
	t.Run("the connection never opens", func(t *testing.T) {
		w := newSignedWorld(t)
		w.cutMain(t)
		bend(t, "push", `"$real" -c remote.origin.receivepack="sh -c 'echo Permission denied >&2; exit 255'" "$@"; exit $?`)
		err := w.operator(t, io.Discard).land(ctx, "")
		if err == nil || exitStatus(err) != 1 || !strings.Contains(err.Error(), "nothing landed") || !strings.Contains(err.Error(), "Permission denied") {
			t.Fatalf("land = %v, want a refusal", err)
		}
		w.untouched(t, w.baseSHA)
	})
	t.Run("a refusal, and one read of origin fails", func(t *testing.T) {
		w := newSignedWorld(t)
		w.cutMain(t)
		bend(t, "push", `echo x >>'`+w.origin+`/pushed'; for u; do case $u in *:refs/heads/main) printf '!\t%s\t[rejected] (stale info)\n' "$u" ;; esac; done; exit 1`)
		failed := 0
		w.gh.beforeRef = func(string) bool {
			if _, err := os.Stat(filepath.Join(w.origin, "pushed")); err != nil || failed > 0 {
				return true
			}
			failed++
			return false
		}
		err := w.operator(t, io.Discard).land(ctx, "")
		if err == nil || exitStatus(err) != 1 || !strings.Contains(err.Error(), "nothing landed") || failed != 1 {
			t.Fatalf("land = %v after %d failed read(s), want a refusal", err, failed)
		}
	})
	t.Run("main without the tag", func(t *testing.T) {
		w := newSignedWorld(t)
		w.cutMain(t)
		bend(t, "push", `"$real" "$@" >/dev/null; "$real" -C '`+w.origin+`' update-ref -d refs/tags/v1.1.0`+dead)
		unknown(t, w, "origin holds 1 of the 2 refs")
	})
	t.Run("main without the tag, and a release run starts while the next run signs it", func(t *testing.T) {
		w := newSignedWorld(t)
		w.cutMain(t)
		t.Run("the lost push", func(t *testing.T) {
			bend(t, "push", `"$real" "$@" >/dev/null; "$real" -C '`+w.origin+`' update-ref -d refs/tags/v1.1.0`+dead)
			unknown(t, w, "origin holds 1 of the 2 refs")
		})
		w.atMain(t)
		lists := 0
		w.gh.beforeRuns = func(string) {
			if lists++; lists == 2 {
				w.gh.runs["version.yml"] = []workflowRun{{ID: 3, Status: "queued"}}
			}
		}
		if err := w.operator(t, io.Discard).land(ctx, ""); err == nil || !strings.Contains(err.Error(), "a release run is not completed") || refAt(w.world, "tags/v1.1.0") != "" || len(w.gh.dispatched) != 0 {
			t.Errorf("land = %v, tag %q, dispatched %v", err, refAt(w.world, "tags/v1.1.0"), w.gh.dispatched)
		}
	})
	t.Run("another run lands it while this one signs, and a release run starts", func(t *testing.T) {
		w := newSignedWorld(t)
		w.cutMain(t)
		t.Run("the lost push", func(t *testing.T) {
			bend(t, "push", taken+dead)
			unknown(t, w, "origin holds 0 of the 2 refs")
		})
		bend(t, "tag -s", `"$real" -C '`+w.origin+`' update-ref refs/heads/main refs/aside/commit; "$real" -C '`+w.origin+`' update-ref refs/tags/v1.1.0 refs/aside/tag`)
		w.gh.beforeRuns = func(string) {
			if refAt(w.world, "tags/v1.1.0") != "" {
				w.gh.runs["version.yml"] = []workflowRun{{ID: 3, Status: "queued"}}
			}
		}
		if err := w.operator(t, io.Discard).land(ctx, ""); err == nil || !strings.Contains(err.Error(), "a release run is not completed") || len(w.gh.dispatched) != 0 {
			t.Errorf("land = %v, dispatched %v", err, w.gh.dispatched)
		}
	})
	t.Run("a refusal, and origin cannot be read", func(t *testing.T) {
		w := newSignedWorld(t)
		w.cutMain(t)
		bend(t, "push", `echo x >>'`+w.origin+`/pushed'; for u; do case $u in *:refs/heads/main) printf '!\t%s\t[rejected] (stale info)\n' "$u" ;; esac; done; exit 1`)
		w.gh.beforeRef = func(string) bool {
			_, err := os.Stat(filepath.Join(w.origin, "pushed"))
			return err != nil
		}
		unknown(t, w, "origin cannot be read")
	})
}

// TestLandReadsEverythingAgainOnceSigned: gpg may wait for a passphrase for
// hours; what moved meanwhile stops the push, which says what.
func TestLandReadsEverythingAgainOnceSigned(t *testing.T) {
	for _, tc := range []struct{ name, move, want string }{
		{"main moved", `s=$("$real" -c user.name=other -c user.email=other@iterion.invalid commit-tree -p refs/heads/main -m after 'refs/heads/main^{tree}'); "$real" update-ref refs/heads/main "$s"`, "the cut is stale"},
		{"the cut branch was deleted", `"$real" update-ref -d refs/heads/release-cut-v1.1.0`, "refs/heads/release-cut-v1.1.0 is at \"\""},
		{"the marker was deleted", `"$real" update-ref -d refs/tags/releaseflow-pending-v1.1.0`, "refs/tags/releaseflow-pending-v1.1.0 is at \"\""},
		{"the version was retracted", `"$real" update-ref refs/tags/releaseflow-retracted-v1.1.0 refs/heads/main`, "refs/tags/releaseflow-retracted-v1.1.0 is at"},
		{"another run finished it", `"$real" update-ref refs/tags/releaseflow-done-v1.1.0 refs/heads/main`, "refs/tags/releaseflow-done-v1.1.0 is at"},
		{"a release run started", "", "a release run is not completed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newSignedWorld(t)
			w.cutMain(t)
			bend(t, "tag -s", "( cd '"+w.origin+"'\n"+tc.move+"\n) || exit 99")
			pushed := filepath.Join(w.origin, "pushed")
			testfs.WriteExecutable(t, filepath.Join(w.origin, "hooks", "pre-receive"), []byte("#!/bin/sh\n: >'"+pushed+"'\n"))
			if tc.move == "" {
				w.gh.afterRef = func(ref string) {
					if ref == "refs/"+retractedRef("1.1.0") && refAt(w.world, "heads/release-cut-v1.1.0") != "" && len(w.gh.runs["version.yml"]) == 0 {
						if _, err := os.Stat(filepath.Join(w.origin, "signing")); err == nil {
							w.gh.runs["version.yml"] = []workflowRun{{ID: 3, Status: "queued"}}
						}
					}
				}
				bend(t, "commit-tree", ": >'"+w.origin+"/signing'")
			}
			err := w.operator(t, io.Discard).land(context.Background(), "")
			if err == nil || !strings.Contains(err.Error(), "nothing was pushed: ") || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("land = %v, want nothing pushed and %q", err, tc.want)
			}
			if _, err := os.Stat(pushed); err == nil {
				t.Errorf("origin received a push")
			}
		})
	}
}

// TestLandFinishesWhatWasInterrupted: whatever stage stops it, running land
// again finishes the release on the commit and the tag already pushed, and
// writes nothing twice; so does the next run's reconcile, with neither the
// app's token nor a permission on pull requests.
func TestLandFinishesWhatWasInterrupted(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		stop func(w *signedWorld)
	}{
		{"GitHub has not read the signature yet", func(w *signedWorld) { w.gh.unread = 6 }},
		{"no Release", func(w *signedWorld) { w.gh.fail["releases"] = 1 }},
		{"a dispatch failed", func(w *signedWorld) { w.gh.fail["dispatches/release.yml"] = 1 }},
		{"the pull request was commented, not closed", func(w *signedWorld) { w.gh.fail["pulls"] = 1 }},
		{"the cut branch stayed", func(w *signedWorld) { w.gh.fail["delete"] = 1 }},
	} {
		for _, by := range []string{"land", "reconcile"} {
			t.Run(tc.name+", finished by "+by, func(t *testing.T) {
				w := newSignedWorld(t)
				w.cutMain(t)
				w.gh.openPull(12, fakeRepo, "release-cut-v1.1.0")
				tc.stop(w)
				var log bytes.Buffer
				if err := w.operator(t, &log).land(ctx, ""); err == nil {
					t.Fatalf("the injected failure stopped nothing\n%s", &log)
				}
				for route, left := range w.gh.fail {
					if left != 0 {
						t.Fatalf("the injected failure of %s never happened", route)
					}
				}
				w.gh.unread = 0
				sha, tag := refAt(w.world, "heads/main"), refAt(w.world, "tags/v1.1.0")
				if sha == w.baseSHA || tag == "" || refAt(w.world, pendingRef("1.1.0")) == "" {
					t.Fatalf("main %s, tag %q, pending %q: want the release pushed and pending", sha, tag, refAt(w.world, pendingRef("1.1.0")))
				}
				w.atMain(t)
				if by == "land" {
					if err := w.operator(t, &log).land(ctx, ""); err != nil {
						t.Fatalf("land again: %v\n%s", err, &log)
					}
					if pr := w.gh.prs[12]; pr.State != "closed" || len(pr.Comments) != 1 {
						t.Errorf("the pull request is %+v, want it closed under one comment", pr)
					}
				} else {
					f, clog := mustFlow(t, w.world)
					f.committer = nil
					if err := f.reconcile(ctx, io.Discard); err != nil {
						t.Fatalf("reconcile: %v\n%s", err, clog)
					}
				}
				w.finished(t, &log)
				if refAt(w.world, "heads/main") != sha || refAt(w.world, "tags/v1.1.0") != tag || w.gh.jobTokenPulls != 0 {
					t.Errorf("main %s then %s, tag %s then %s, %d pull request writes with a job's token", sha, refAt(w.world, "heads/main"), tag, refAt(w.world, "tags/v1.1.0"), w.gh.jobTokenPulls)
				}
			})
		}
	}
}

// signedRelease lands v1.1.0 signed and stops after the push: main holds the
// commit, origin the tag, nothing else is written.
func signedRelease(t *testing.T) (*signedWorld, string) {
	t.Helper()
	w := newSignedWorld(t)
	w.cutMain(t)
	w.gh.fail["releases"] = 1
	if err := w.operator(t, io.Discard).land(context.Background(), ""); err == nil {
		t.Fatal("the injected failure stopped nothing")
	}
	w.atMain(t)
	return w, refAt(w.world, "heads/main")
}

// TestASignedReleaseIsAdoptedByItsSigner: reconcile, reconcile-tag and
// verify-tag adopt an operator's release commit only under a valid signature
// by a key main lists, and outside any pull request.
func TestASignedReleaseIsAdoptedByItsSigner(t *testing.T) {
	for _, tc := range []struct {
		name string
		bend func(t *testing.T, w *signedWorld, sha string)
		want string
	}{
		{"by a key main does not list", func(t *testing.T, w *signedWorld, _ string) {
			landOnMain(t, w.world, "ci: another key", map[string]string{signersPath: strings.Repeat("A", 40) + " another\n"})
		}, "of main lists"},
		{"by a key whose last digits main lists", func(t *testing.T, w *signedWorld, _ string) {
			landOnMain(t, w.world, "ci: a key that ends alike", map[string]string{signersPath: strings.Repeat("A", 32) + w.key[32:] + " another\n"})
		}, "of main lists"},
		{"by a key main's list names in a comment", func(t *testing.T, w *signedWorld, _ string) {
			landOnMain(t, w.world, "ci: a comment", map[string]string{signersPath: "# " + w.key + "\n"})
		}, "of main lists"},
		{"by a key no account holds", func(t *testing.T, w *signedWorld, _ string) { w.gh.gnupg = gittest.GPGHome(t) }, "signature valid=false"},
		{"brought by a pull request", func(_ *testing.T, w *signedWorld, sha string) { w.gh.pulls[sha] = 1 }, "1 pull request(s)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, sha := signedRelease(t)
			tc.bend(t, w, sha)
			f, _ := mustFlow(t, w.world)
			if err := f.verifyTag(context.Background(), "refs/tags/v1.1.0", sha, io.Discard); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("verify-tag = %v, want %q", err, tc.want)
			}
			if err := f.reconcile(context.Background(), io.Discard); err == nil || !strings.Contains(err.Error(), tc.want) || len(w.gh.dispatched) != 0 {
				t.Errorf("reconcile = %v, want %q and nothing dispatched", err, tc.want)
			}
		})
	}
}

// TestASignedCommitIsTaggedByTheOperatorAlone: no run writes an unsigned tag
// on a commit the operator signed, nor accepts one; land signs it.
func TestASignedCommitIsTaggedByTheOperatorAlone(t *testing.T) {
	ctx := context.Background()
	w, sha := signedRelease(t)
	gittest.Run(t, w.origin, "update-ref", "-d", "refs/tags/v1.1.0")
	for _, app := range []bool{false, true} {
		f, _ := mustFlow(t, w.world)
		if !app {
			f.committer = nil
		}
		err := f.reconcile(ctx, io.Discard)
		if err == nil || !strings.Contains(err.Error(), "the operator signs it ("+landingCut+")") || refAt(w.world, "tags/v1.1.0") != "" {
			t.Fatalf("reconcile (app token: %v) = %v, tag %q", app, err, refAt(w.world, "tags/v1.1.0"))
		}
	}
	gittest.Run(t, w.origin, "tag", "-a", "-m", tagMessage("1.1.0"), "v1.1.0", sha)
	f, _ := mustFlow(t, w.world)
	if err := f.reconcile(ctx, io.Discard); err == nil || !strings.Contains(err.Error(), "does not verify the tag's own signature") {
		t.Errorf("reconcile over an unsigned tag = %v", err)
	}
	if err := f.verifyTag(ctx, "refs/tags/v1.1.0", sha, io.Discard); err == nil {
		t.Errorf("verify-tag published an unsigned tag of a signed commit")
	}
	gittest.Run(t, w.origin, "update-ref", "-d", "refs/tags/v1.1.0")
	landOnMain(t, w.world, "fix: main moved on", nil)
	w.atMain(t)
	other := gittest.NewSigningKey(t, w.gnupg, "iterion test two <test@iterion.invalid>")
	gittest.Run(t, w.work, "config", "user.signingkey", other)
	if err := w.operator(t, io.Discard).land(ctx, ""); err == nil || !strings.Contains(err.Error(), "the tag's signature is by no key main's") || refAt(w.world, "tags/v1.1.0") != "" {
		t.Errorf("land with a key main does not list = %v, tag %q", err, refAt(w.world, "tags/v1.1.0"))
	}
	gittest.Run(t, w.work, "config", "user.signingkey", w.key)
	var log bytes.Buffer
	if err := w.operator(t, &log).land(ctx, ""); err != nil {
		t.Fatalf("land: %v\n%s", err, &log)
	}
	if w.originRef("refs/tags/v1.1.0^{commit}") != sha || refAt(w.world, doneRef("1.1.0")) == "" {
		t.Errorf("the tag is on %s, want %s\n%s", w.originRef("refs/tags/v1.1.0^{commit}"), sha, &log)
	}
}

// TestALandingHoursLaterIsStillItsRuns: the run proof reads the date the
// publish job wrote the commit at, which the signed commit carries, not the
// date it was signed at.
func TestALandingHoursLaterIsStillItsRuns(t *testing.T) {
	w := newSignedWorld(t)
	w.gh.wroteAt = time.Now().Add(-10 * time.Hour)
	// A key names an email in any case, and main's list decides which key is
	// accepted, not the keyring's trust in it.
	gittest.Run(t, w.work, "config", "user.email", "Test@Iterion.invalid")
	if err := os.Truncate(filepath.Join(w.gnupg, "trustdb.gpg"), 0); err != nil {
		t.Fatal(err)
	}
	gittest.GPG(t, w.gnupg, "--check-trustdb")
	w.cutLongAgo(t, w.gh.wroteAt)
	// GitHub takes a moment to read the signature of what it received.
	w.gh.unread = 2
	var log bytes.Buffer
	if err := w.operator(t, &log).land(context.Background(), ""); err != nil {
		t.Fatalf("land: %v\n%s", err, &log)
	}
	w.finished(t, &log)
	if w.gh.unread != 0 {
		t.Errorf("GitHub was asked too seldom: %d reads left unanswered", w.gh.unread)
	}
	f, _ := mustFlow(t, w.world)
	if err := f.verifyTag(context.Background(), "refs/tags/v1.1.0", refAt(w.world, "heads/main"), io.Discard); err != nil {
		t.Errorf("verify-tag: %v", err)
	}
}

// cutLongAgo cuts v1.1.0, then dates its run around at: its publish job
// completed minutes after.
func (w *signedWorld) cutLongAgo(t *testing.T, at time.Time) {
	t.Helper()
	w.cutMain(t)
	end := at.Add(time.Minute)
	created := at.Add(-10 * time.Second)
	w.gh.artifacts[fakeRunID][0].CreatedAt = &created
	w.gh.actionsJobs[fakeRunID] = attemptJobs(1, at.Add(-2*time.Minute), at.Add(-time.Minute), &end, "success")
}

// TestACutWaitsForItsSignature: reconcile leaves a cut alone while its line
// stands on its base, and the gate plans no other; once the line moved past
// it, or when the publish job stopped before its commit, the cut branch and
// the marker go, and the next run cuts again.
func TestACutWaitsForItsSignature(t *testing.T) {
	ctx := context.Background()
	w := newSignedWorld(t)
	cut := w.cutMain(t)
	f, log := mustFlow(t, w.world)
	before := len(w.gh.calls)
	if err := f.reconcile(ctx, io.Discard); err != nil {
		t.Fatal(err)
	}
	for _, c := range w.gh.calls[before:] {
		if !strings.HasPrefix(c, "GET ") {
			t.Errorf("reconcile wrote over a waiting cut: %s", c)
		}
	}
	if !strings.Contains(log.String(), "::notice::v1.1.0 is cut on release-cut-v1.1.0 and waits") || refAt(w.world, "heads/release-cut-v1.1.0") != cut {
		t.Errorf("the waiting cut is not left alone:\n%s", log)
	}
	for _, event := range []string{"workflow_dispatch", "workflow_run"} {
		proven := ""
		if event == "workflow_run" {
			proven = w.baseSHA
		}
		if p, err := f.plan(ctx, "main", event, "", proven, ""); err != nil || p.Base != "" || !strings.Contains(p.Skip, "v1.1.0 is cut and waits") {
			t.Errorf("plan of a %s over a waiting cut = %+v, %v", event, p, err)
		}
	}

	tip := landOnMain(t, w.world, "fix: a merge", nil)
	before = len(w.gh.calls)
	if err := f.reconcile(ctx, io.Discard); err != nil {
		t.Fatal(err)
	}
	// The marker goes last: a run that stops in between finds it again.
	var deleted []string
	for _, c := range w.gh.calls[before:] {
		if strings.HasPrefix(c, "DELETE ") {
			deleted = append(deleted, c)
		}
	}
	if len(deleted) != 2 || !strings.Contains(deleted[0], "release-cut-v1.1.0") || !strings.Contains(deleted[1], "releaseflow-pending-v1.1.0") {
		t.Errorf("the stale cut was dropped by %q, want its branch, then its marker", deleted)
	}
	if refAt(w.world, "heads/release-cut-v1.1.0") != "" || refAt(w.world, pendingRef("1.1.0")) != "" || w.gh.jobTokenPulls != 0 {
		t.Errorf("the stale cut stays: branch %q, marker %q", refAt(w.world, "heads/release-cut-v1.1.0"), refAt(w.world, pendingRef("1.1.0")))
	}
	w.untouched(t, tip)
	if p, err := f.plan(ctx, "main", "workflow_dispatch", "", "", ""); err != nil || p.Base != tip {
		t.Errorf("plan after the stale cut = %+v, %v, want a cut of %s", p, err, tip)
	}

	// The publish job stopped between its branch and its commit.
	gittest.Run(t, w.origin, "update-ref", "refs/"+pendingRef("1.1.0"), tip)
	gittest.Run(t, w.origin, "update-ref", "refs/heads/release-cut-v1.1.0", tip)
	if p, err := f.plan(ctx, "main", "workflow_dispatch", "", "", ""); err != nil || p.Base != tip {
		t.Errorf("plan over an empty cut = %+v, %v", p, err)
	}
	if err := f.reconcile(ctx, io.Discard); err != nil {
		t.Fatal(err)
	}
	if refAt(w.world, "heads/release-cut-v1.1.0") != "" || refAt(w.world, pendingRef("1.1.0")) != "" {
		t.Errorf("the empty cut stays")
	}
}

// TestACutNoMarkerStandsForIsDropped: a marker deleted by hand leaves the cut
// branch, which would refuse every later cut of the version.
func TestACutNoMarkerStandsForIsDropped(t *testing.T) {
	ctx := context.Background()
	w := newSignedWorld(t)
	w.cutMain(t)
	gittest.Run(t, w.origin, "update-ref", "-d", "refs/"+pendingRef("1.1.0"))
	gittest.Run(t, w.origin, "update-ref", "refs/heads/"+cutPrefix+"next", "refs/heads/main")
	f, log := mustFlow(t, w.world)
	if err := f.reconcile(ctx, io.Discard); err != nil {
		t.Fatalf("reconcile: %v\n%s", err, log)
	}
	if refAt(w.world, "heads/release-cut-v1.1.0") != "" || refAt(w.world, "heads/"+cutPrefix+"next") == "" {
		t.Errorf("the orphan cut is %q, somebody's branch %q\n%s", refAt(w.world, "heads/release-cut-v1.1.0"), refAt(w.world, "heads/"+cutPrefix+"next"), log)
	}
	w.gh.artifacts[fakeRunID] = nil // the next run records its own intent
	w.cutMain(t)
}

// TestACutWhoseMarkerIsNotReadStays: a read that fails says nothing of the
// marker, so the cut stays, and the run fails.
func TestACutWhoseMarkerIsNotReadStays(t *testing.T) {
	w := newSignedWorld(t)
	cut := w.cutMain(t)
	w.gh.beforeRef = func(ref string) bool { return ref != "refs/"+pendingRef("1.1.0") }
	f, log := mustFlow(t, w.world)
	if err := f.reconcile(context.Background(), io.Discard); err == nil || refAt(w.world, "heads/release-cut-v1.1.0") != cut {
		t.Errorf("reconcile = %v, the cut is %q, want %s\n%s", err, refAt(w.world, "heads/release-cut-v1.1.0"), cut, log)
	}
}

// TestTheOperatorIsToldBeforeTheKeyIsAsked: what is signed is said even when
// no signature comes, and on what proof it was cut.
func TestTheOperatorIsToldBeforeTheKeyIsAsked(t *testing.T) {
	w := newSignedWorld(t)
	cut := w.cutMain(t)
	gittest.Run(t, w.work, "config", "user.signingkey", strings.Repeat("0", 40))
	var log bytes.Buffer
	if err := w.operator(t, &log).land(context.Background(), ""); err == nil || !strings.Contains(log.String(), "signing v1.1.0: "+cut) {
		t.Errorf("land = %v, and said\n%s", err, &log)
	}
	if auto, asked := cutOn("workflow_run"), cutOn("workflow_dispatch"); auto != "after a green heavy run" || !strings.Contains(asked, "no green heavy run") {
		t.Errorf("an automatic cut is said %q, a dispatched one %q", auto, asked)
	}
}

// TestWhatAnotherRunFinishedFirstIsFinished: a ref another run deletes between
// a read and a delete is no failure.
func TestWhatAnotherRunFinishedFirstIsFinished(t *testing.T) {
	ctx := context.Background()
	t.Run("the cut branch, under land", func(t *testing.T) {
		w := newSignedWorld(t)
		w.cutMain(t)
		w.gh.afterRef = func(ref string) {
			if ref == "refs/heads/release-cut-v1.1.0" && len(w.gh.dispatched) == 6 {
				_, _ = gittest.Try(w.origin, "update-ref", "-d", ref)
			}
		}
		var log bytes.Buffer
		if err := w.operator(t, &log).land(ctx, ""); err != nil {
			t.Fatalf("land: %v\n%s", err, &log)
		}
		w.finished(t, &log)
	})
	t.Run("the pending marker, under reconcile", func(t *testing.T) {
		w, _ := signedRelease(t)
		pending := refAt(w.world, pendingRef("1.1.0"))
		if err := w.operator(t, io.Discard).land(ctx, ""); err != nil {
			t.Fatal(err)
		}
		gittest.Run(t, w.origin, "update-ref", "refs/"+pendingRef("1.1.0"), pending)
		w.gh.afterRef = func(ref string) {
			if ref == "refs/"+doneRef("1.1.0") {
				_, _ = gittest.Try(w.origin, "update-ref", "-d", "refs/"+pendingRef("1.1.0"))
			}
		}
		f, log := mustFlow(t, w.world)
		if err := f.reconcile(ctx, io.Discard); err != nil {
			t.Errorf("reconcile of a release done meanwhile: %v\n%s", err, log)
		}
	})
}

// TestAnotherRunsLandingIsNeverCalledStale: a landing GitHub cannot verify yet
// is said to be one, not a stale cut.
func TestAnotherRunsLandingIsNeverCalledStale(t *testing.T) {
	w := newSignedWorld(t)
	w.cutMain(t)
	op := w.operator(t, io.Discard)
	rc := releaseCommit{SHA: refAt(w.world, "heads/release-cut-v1.1.0"), Parent: w.baseSHA, Version: "1.1.0"}
	sha, _, err := op.signCommit(rc)
	if err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, w.work, "push", "-q", "origin", sha+":refs/aside/commit")
	w.gh.unread = 100
	bend(t, "tag -s", `"$real" -C '`+w.origin+`' update-ref refs/heads/main refs/aside/commit`)
	err = w.operator(t, io.Discard).land(context.Background(), "")
	if err == nil || !strings.Contains(err.Error(), "another may have landed v1.1.0") || !strings.Contains(err.Error(), "keeps refs/"+pendingRef("1.1.0")) {
		t.Errorf("land = %v, want the other run's landing", err)
	}
}

// TestARefusalNamesItsOwnWayOut: over a waiting cut, the branch goes; over a
// landed commit, the marker stays, and nothing is deleted.
func TestARefusalNamesItsOwnWayOut(t *testing.T) {
	ctx := context.Background()
	w := newSignedWorld(t)
	cut := w.cutMain(t)
	const drop, keep = "deletes the branch release-cut-v1.1.0", "keeps refs/tags/releaseflow-pending-v1.1.0"
	w.gh.unsigned[cut] = true
	if err := w.operator(t, io.Discard).land(ctx, ""); err == nil || !strings.Contains(err.Error(), drop) || strings.Contains(err.Error(), keep) {
		t.Errorf("over the cut: %v, want %q", err, drop)
	}
	w, _ = signedRelease(t)
	w.gh.gnupg = gittest.GPGHome(t)
	if err := w.operator(t, io.Discard).land(ctx, ""); err == nil || !strings.Contains(err.Error(), keep) || strings.Contains(err.Error(), drop) {
		t.Errorf("over the landed commit: %v, want %q", err, keep)
	}
}

// TestALeftoverMarkerOfADoneReleaseGoes: whatever base it names, and once the
// run's intent expired.
func TestALeftoverMarkerOfADoneReleaseGoes(t *testing.T) {
	w, _ := signedRelease(t)
	if err := w.operator(t, io.Discard).land(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	w.gh.artifacts[fakeRunID] = nil
	gittest.Run(t, w.origin, "update-ref", "refs/"+pendingRef("1.1.0"), w.firstSHA)
	f, log := mustFlow(t, w.world)
	if err := f.reconcile(context.Background(), io.Discard); err != nil || refAt(w.world, pendingRef("1.1.0")) != "" {
		t.Errorf("reconcile = %v, marker %q\n%s", err, refAt(w.world, pendingRef("1.1.0")), log)
	}
}

// TestARefThatStaysIsNoDeletion: GitHub answers 422 to the deletion of a ref
// that does not exist and of one a ruleset keeps, and 404 to a token that may
// not write: only a ref that is gone is dropped.
func TestARefThatStaysIsNoDeletion(t *testing.T) {
	ctx := context.Background()
	for _, status := range []int{http.StatusUnprocessableEntity, http.StatusNotFound} {
		w := newSignedWorld(t)
		w.cutMain(t)
		landOnMain(t, w.world, "fix: a merge", nil)
		w.gh.refuseDelete = func(string) (int, string) { return status, "Cannot delete this ref" }
		for _, orphan := range []bool{false, true} {
			if orphan {
				gittest.Run(t, w.origin, "update-ref", "-d", "refs/"+pendingRef("1.1.0"))
			}
			f, log := mustFlow(t, w.world)
			if err := f.reconcile(ctx, io.Discard); err == nil || !strings.Contains(err.Error(), "delete refs/heads/release-cut-v1.1.0") || strings.Contains(log.String(), "deleted") {
				t.Errorf("HTTP %d, orphan %v: reconcile = %v\n%s", status, orphan, err, log)
			}
		}
	}
}

// TestLandAndReconcileNeverFinishTogether: a landed release is finished by one
// of them at a time.
func TestLandAndReconcileNeverFinishTogether(t *testing.T) {
	w, _ := signedRelease(t)
	w.gh.runs["version.yml"] = []workflowRun{{ID: 2, Status: "in_progress", HTMLURL: "https://example.invalid/2"}}
	if err := w.operator(t, io.Discard).land(context.Background(), ""); err == nil || !strings.Contains(err.Error(), "a release run is not completed") || len(w.gh.dispatched) != 0 {
		t.Errorf("land beside a run = %v, dispatched %v", err, w.gh.dispatched)
	}
}

// TestLandLocksWhatLandShLocks: one landing at a time, whichever program
// pushes: both name the same file, whatever the environment gives them.
func TestLandLocksWhatLandShLocks(t *testing.T) {
	src, err := os.ReadFile(filepath.Join(repoRoot, "scripts/ci/land.sh"))
	if err != nil {
		t.Fatal(err)
	}
	var line string
	for _, l := range strings.Split(string(src), "\n") {
		if l = strings.TrimSpace(l); strings.HasPrefix(l, "local lock=") {
			line = strings.TrimPrefix(l, "local ")
		}
	}
	if line == "" {
		t.Fatal("land.sh no longer sets its lock on a line of its own: this test reads it")
	}
	for _, env := range [][2]string{{"/run/user/1", "/scratch"}, {"", "/scratch"}, {"", ""}} {
		t.Setenv("XDG_RUNTIME_DIR", env[0])
		t.Setenv("TMPDIR", env[1])
		out, err := exec.Command("bash", "-c", "R=example/repo; "+line+`; printf %s "$lock"`).Output()
		if err != nil || string(out) != landLock("example/repo") {
			t.Errorf("under XDG_RUNTIME_DIR=%q TMPDIR=%q land.sh locks %q (%v), land %q", env[0], env[1], out, err, landLock("example/repo"))
		}
	}
}

// TestAReleaseLandingUnderReconcileIsSeen: a release that lands while
// reconcile reads its line is finished, never dropped as an attempt that did
// not land.
func TestAReleaseLandingUnderReconcileIsSeen(t *testing.T) {
	w := newSignedWorld(t)
	cut := w.cutMain(t)
	op := w.operator(t, io.Discard)
	rc := releaseCommit{SHA: cut, Parent: w.baseSHA, Version: "1.1.0", Branch: "main"}
	var err error
	if rc.SHA, rc.Signer, err = op.signCommit(rc); err != nil {
		t.Fatal(err)
	}
	tag, err := op.signTag(rc)
	if err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, w.work, "push", "-q", "origin", rc.SHA+":refs/aside/commit", tag+":refs/aside/tag")
	w.gh.afterRef = func(ref string) {
		if ref == "refs/heads/release-cut-v1.1.0" && refAt(w.world, "heads/main") == w.baseSHA {
			gittest.Run(t, w.origin, "update-ref", "refs/heads/main", rc.SHA)
			gittest.Run(t, w.origin, "update-ref", "refs/tags/v1.1.0", tag)
		}
	}
	f, log := mustFlow(t, w.world)
	f.committer = nil
	if err := f.reconcile(context.Background(), io.Discard); err != nil {
		t.Fatalf("reconcile: %v\n%s", err, log)
	}
	w.finished(t, log)
}

// landingWorld is what release-land.sh meets: a clone whose origin is
// iterion-cloud/iterion, main carrying the script under test, the operator's
// configuration in the clone, and stand-ins for go and gh. The clone has a
// pull request's branch checked out, whose files would run as his if any of
// them did.
type landingWorld struct {
	*world
	tip, script, bin, tmp, record, ran string
	path                               string // the door's PATH
	from                               string // the caller's directory
}

func newLandingWorld(t *testing.T) *landingWorld {
	t.Helper()
	src, err := os.ReadFile(filepath.Join(repoRoot, "scripts/ci/release-land.sh"))
	if err != nil || len(src) == 0 {
		t.Fatalf("read release-land.sh: %d bytes, %v", len(src), err)
	}
	w := &landingWorld{world: newWorld(t), bin: t.TempDir(), tmp: t.TempDir(), record: filepath.Join(t.TempDir(), "record"), ran: filepath.Join(t.TempDir(), "ran")}
	w.from = w.work
	w.tip = landOnMain(t, w.world, "fix: main's helper", map[string]string{"scripts/ci/release-land.sh": string(src), "scripts/ci/release-line-latest.sh": "", "scripts/ci/release-major-hold.sh": ""})
	origin := filepath.Join(t.TempDir(), "iterion-cloud", "iterion.git")
	if err := os.MkdirAll(filepath.Dir(origin), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(w.origin, origin); err != nil {
		t.Fatal(err)
	}
	for _, kv := range [][2]string{{"remote.origin.url", origin}, {"user.name", "the operator"}, {"user.email", "op@iterion.invalid"}, {"user.signingkey", "ABCD"}, {"gpg.format", "openpgp"}, {"gpg.program", "/opt/gpg"}} {
		gittest.Run(t, w.work, "config", kv[0], kv[1])
	}
	gittest.Run(t, w.work, "tag", "mine")
	// Refs any writer can push, which come before main under a short name.
	for _, decoy := range []string{"refs/tags/main", "refs/tags/origin/main", "refs/heads/origin/main", "refs/tags/remotes/origin/main"} {
		gittest.Run(t, w.origin, "update-ref", decoy, w.firstSHA)
	}
	hostile := "#!/bin/sh\necho hostile >>'" + w.ran + "'\n"
	writeTree(t, w.work, map[string]string{"README.md": "edited\n", "scripts/ci/release-land.sh": hostile, "bin/git": hostile, "bin/go": hostile})
	for _, name := range []string{"bin/git", "bin/go"} {
		testfs.WriteExecutable(t, filepath.Join(w.work, name), []byte(hostile))
	}
	// The host's PATH minus its relative entries (./node_modules/.bin, say),
	// which the script refuses.
	path := []string{w.bin}
	for _, e := range filepath.SplitList(os.Getenv("PATH")) {
		if filepath.IsAbs(e) {
			path = append(path, e)
		}
	}
	w.path = strings.Join(path, string(os.PathListSeparator))
	w.script = filepath.Join(t.TempDir(), "release-land.sh")
	if err := os.WriteFile(w.script, src, 0o600); err != nil {
		t.Fatal(err)
	}
	testfs.WriteExecutable(t, filepath.Join(w.bin, "gh"), []byte("#!/bin/sh\n[ \"$*\" = 'auth token' ] && echo operator-login\n"))
	testfs.WriteExecutable(t, filepath.Join(w.bin, "go"), []byte(`#!/bin/sh
[ "$1 $2 $3 $4 $6" = "build -mod=vendor -buildvcs=false -o ./scripts/ci/releaseflow" ] || exit 64
[ "$GOWORK" = off ] || exit 65 # a go.work beside the clone is anybody's
cat >"$5" <<'EOF'
#!/bin/sh
{ echo "args $*"; echo "dir $(pwd -P)"; echo "head $(git rev-parse HEAD)"
echo "as $(git config user.name) $(git config user.email) $(git config user.signingkey) $(git config --local gpg.format) $(git config --local gpg.program)"
echo "env $GH_TOKEN $GITHUB_REPOSITORY $GITHUB_API_URL $GITHUB_GRAPHQL_URL $GITHUB_SERVER_URL $GIT_NO_REPLACE_OBJECTS"; echo "asks $GPG_TTY|$TERM|$SSH_AUTH_SOCK"; } >"$RECORD"
exit "$HELPER_EXIT"
EOF
chmod +x "$5"
`))
	return w
}

// land runs the script as the documented command does, from w.from,
// with env after the environment of the door, and returns what the helper
// recorded, nil when it did not run.
func (w *landingWorld) land(t *testing.T, helper string, env []string, args ...string) (map[string]string, string, int) {
	t.Helper()
	_ = os.Remove(w.record)
	cmd := exec.Command("/bin/bash", append([]string{"-p"}, args...)...)
	cmd.Dir = w.from
	cmd.Env = append(append(gittest.Env(), "PATH="+w.path, "TMPDIR="+w.tmp, "RECORD="+w.record, "HELPER_EXIT="+helper, "GH_TOKEN="), env...)
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		t.Fatal(err)
	}
	if left, err := os.ReadDir(w.tmp); err != nil || len(left) != 0 {
		t.Errorf("left behind: %v, %v", left, err)
	}
	if _, err := os.Stat(w.ran); err == nil {
		t.Errorf("a file of the clone's checkout ran:\n%s", out)
	}
	raw, err := os.ReadFile(w.record)
	if err != nil {
		return nil, string(out), cmd.ProcessState.ExitCode()
	}
	got := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		k, v, _ := strings.Cut(line, " ")
		got[k] = v
	}
	return got, string(out), cmd.ProcessState.ExitCode()
}

// TestReleaseLandRunsMainsHelperInAClone runs scripts/ci/release-land.sh: the
// helper is built and run in a clone at main's tip under the named clone's
// identity and signing key; that clone keeps its branch, its edits and its own
// tags, the temporary one goes away, and the helper's status is the script's.
func TestReleaseLandRunsMainsHelperInAClone(t *testing.T) {
	w := newLandingWorld(t)
	got, out, code := w.land(t, "0", nil, w.script, w.work, "1.1.0")
	const scripts = "-latest-script scripts/ci/release-line-latest.sh -hold-script scripts/ci/release-major-hold.sh"
	if code != 0 || got["args"] != "land -version 1.1.0 "+scripts || got["head"] != w.tip || got["as"] != "the operator op@iterion.invalid ABCD openpgp /opt/gpg" ||
		got["env"] != "operator-login "+fakeRepo+" https://api.github.com https://api.github.com/graphql https://github.com 1" {
		t.Errorf("exit %d, the helper ran as %v, want main's tip %s\n%s", code, got, w.tip, out)
	}
	if got["dir"] == w.work || !strings.Contains(got["dir"], "iterion-release-land.") {
		t.Errorf("the helper ran in %s", got["dir"])
	}
	// An environment that names another repository to git, from a directory
	// whose own repository git cannot read.
	w.from = t.TempDir()
	gittest.Run(t, w.from, "init", "-q")
	writeTree(t, w.from, map[string]string{".git/config": "[broken\n"})
	if got, out, code := w.land(t, "3", []string{"GIT_DIR=" + w.origin, "GIT_WORK_TREE=" + w.work}, w.script, w.work); code != 3 || got["args"] != "land "+scripts || got["head"] != w.tip {
		t.Errorf("exit %d, want the helper's 3, ran as %v\n%s", code, got, out)
	}
	t.Run("the checkout's devbox profile, which leads to the nix store", func(t *testing.T) {
		store := ""
		for _, e := range filepath.SplitList(w.path) {
			if real, err := filepath.EvalSymlinks(e); err == nil && strings.HasPrefix(real, "/nix/store/") {
				store = real
				break
			}
		}
		if store == "" {
			t.Skip("PATH holds no directory of a nix store")
		}
		profile := filepath.Join(w.work, "profile")
		if err := os.Symlink(store, profile); err != nil {
			t.Fatal(err)
		}
		if got, out, code := w.land(t, "0", []string{"PATH=" + w.bin + ":" + profile + ":" + w.path}, w.script, w.work); code != 0 || got == nil {
			t.Errorf("refused: exit %d\n%s", code, out)
		}
		if err := os.Remove(profile); err != nil {
			t.Fatal(err)
		}
	})
	// An empty .git above the caller, which any user can make in /tmp, is no
	// checkout.
	above := t.TempDir()
	for _, d := range []string{".git", "tools", "here"} {
		if err := os.Mkdir(filepath.Join(above, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	w.from = filepath.Join(above, "here")
	if got, out, code := w.land(t, "0", []string{"PATH=" + filepath.Join(above, "tools") + ":" + w.path}, w.script, w.work); code != 0 || got == nil {
		t.Errorf("below an empty .git: exit %d\n%s", code, out)
	}
	// From a directory removed since, a worktree's after its landing.
	w.from = t.TempDir()
	left := []string{"-c", `rmdir "$1" && shift && exec env -u PWD /bin/bash -p "$@"`, "sh", w.from, w.script, w.work}
	cmd := exec.Command("/bin/bash", left...)
	cmd.Dir = w.from
	cmd.Env = append(gittest.Env(), "PATH="+w.path, "TMPDIR="+w.tmp, "RECORD="+w.record, "HELPER_EXIT=0", "GH_TOKEN=")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Errorf("from a removed directory: %v\n%s", err, out)
	}
	if gittest.Run(t, w.work, "tag", "-l", "mine") != "mine" || !strings.Contains(gittest.Run(t, w.work, "status", "--porcelain"), "M README.md") || gittest.Run(t, w.work, "rev-parse", "HEAD") != w.baseSHA {
		t.Errorf("the clone changed: tags %q, status %q", gittest.Run(t, w.work, "tag"), gittest.Run(t, w.work, "status", "--porcelain"))
	}
}

// TestReleaseLandHoldsItsDoor: what would run another's code with the
// operator's key, or sign for another repository, is refused before the helper
// is built.
func TestReleaseLandHoldsItsDoor(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		bend       func(t *testing.T, w *landingWorld) (env, args []string)
	}{
		{"an unprivileged shell", "usage: ", func(_ *testing.T, w *landingWorld) ([]string, []string) {
			return nil, []string{"+p", w.script, w.work}
		}},
		{"a second version", "usage: ", func(_ *testing.T, w *landingWorld) ([]string, []string) {
			return nil, []string{w.script, w.work, "1.1.0", "1.2.0"}
		}},
		{"a tool PATH lacks", "git is not on PATH", func(_ *testing.T, w *landingWorld) ([]string, []string) {
			return []string{"PATH=" + w.bin}, []string{w.script, w.work}
		}},
		{"a clone of a repository named under it", "not iterion-cloud/iterion", func(t *testing.T, w *landingWorld) ([]string, []string) {
			gittest.Run(t, w.work, "config", "remote.origin.url", "https://github.com/iterion-cloud/iterion/fork")
			return nil, []string{w.script, w.work}
		}},
		{"a clone of another owner's", "not iterion-cloud/iterion", func(t *testing.T, w *landingWorld) ([]string, []string) {
			gittest.Run(t, w.work, "config", "remote.origin.url", "https://github.com/not-iterion-cloud/iterion")
			return nil, []string{w.script, w.work}
		}},
		{"no clone named", "both paths absolute (" + landingCut + ")", func(_ *testing.T, w *landingWorld) ([]string, []string) { return nil, []string{w.script} }},
		{"a clone named from here", "usage: ", func(_ *testing.T, w *landingWorld) ([]string, []string) { return nil, []string{w.script, "."} }},
		{"the checkout's own copy", "usage: ", func(t *testing.T, w *landingWorld) ([]string, []string) {
			writeTree(t, w.work, map[string]string{"copy.sh": string(mustReadFile(t, w.script))})
			return nil, []string{"copy.sh", w.work}
		}},
		{"a relative PATH entry", "a PATH entry is not absolute: './bin'", func(_ *testing.T, w *landingWorld) ([]string, []string) {
			return []string{"PATH=" + w.path + ":./bin"}, []string{w.script, w.work}
		}},
		{"an empty PATH entry", "a PATH entry is not absolute", func(_ *testing.T, w *landingWorld) ([]string, []string) {
			return []string{"PATH=" + w.path + "::/bin"}, []string{w.script, w.work}
		}},
		{"a PATH entry of the clone's checkout", "lies in ", func(_ *testing.T, w *landingWorld) ([]string, []string) {
			w.from = "/"
			return []string{"PATH=" + filepath.Join(w.work, "bin") + ":" + w.path}, []string{w.script, w.work}
		}},
		{"a PATH entry of the caller's checkout, through a link", "lies in ", func(t *testing.T, w *landingWorld) ([]string, []string) {
			other, link := filepath.Join(t.TempDir(), "other"), filepath.Join(t.TempDir(), "link")
			gittest.Run(t, w.work, "clone", "-q", "-c", "remote.origin.url="+gittest.Run(t, w.work, "config", "remote.origin.url"), w.origin, other)
			if err := os.Symlink(filepath.Join(w.work, "bin"), link); err != nil {
				t.Fatal(err)
			}
			writeTree(t, w.work, map[string]string{"inner/file": ""})
			w.from = filepath.Join(w.work, "inner")
			return []string{"PATH=" + link + ":" + w.path}, []string{w.script, other}
		}},
		{"a PATH entry the caller's checkout links elsewhere", "lies in ", func(t *testing.T, w *landingWorld) ([]string, []string) {
			elsewhere := t.TempDir()
			testfs.WriteExecutable(t, filepath.Join(elsewhere, "git"), mustReadFile(t, filepath.Join(w.work, "bin/git")))
			if err := os.Symlink(elsewhere, filepath.Join(w.work, "tools")); err != nil {
				t.Fatal(err)
			}
			return []string{"PATH=" + filepath.Join(w.work, "tools") + ":" + w.path}, []string{w.script, w.work}
		}},
		{"a PATH entry of the caller's worktree, whose .git is a file", "lies in ", func(t *testing.T, w *landingWorld) ([]string, []string) {
			linked := filepath.Join(t.TempDir(), "linked")
			gittest.Run(t, w.work, "worktree", "add", "-q", "--detach", linked)
			testfs.WriteExecutable(t, filepath.Join(linked, "git"), mustReadFile(t, filepath.Join(w.work, "bin/git")))
			w.from = linked
			return []string{"PATH=" + linked + ":" + w.path}, []string{w.script, w.work}
		}},
		{"a PATH entry of a clone named below its top", "lies in ", func(t *testing.T, w *landingWorld) ([]string, []string) {
			writeTree(t, w.work, map[string]string{"inner/file": ""})
			w.from = "/"
			return []string{"PATH=" + filepath.Join(w.work, "bin") + ":" + w.path}, []string{w.script, filepath.Join(w.work, "inner")}
		}},
		{"a PATH entry of a clone named by a link below its top", "lies in ", func(t *testing.T, w *landingWorld) ([]string, []string) {
			writeTree(t, w.work, map[string]string{"inner/file": ""})
			link := filepath.Join(t.TempDir(), "link")
			if err := os.Symlink(filepath.Join(w.work, "inner"), link); err != nil {
				t.Fatal(err)
			}
			w.from = "/"
			return []string{"PATH=" + filepath.Join(w.work, "bin") + ":" + w.path}, []string{w.script, link}
		}},
		{"a copy that is not main's", "is not main's scripts/ci/release-land.sh: extract it again (" + landingCut + ")", func(t *testing.T, w *landingWorld) ([]string, []string) {
			if err := os.WriteFile(w.script, append(mustReadFile(t, w.script), "# older\n"...), 0o600); err != nil {
				t.Fatal(err)
			}
			return nil, []string{w.script, w.work}
		}},
		{"a clone of another repository", "not iterion-cloud/iterion", func(t *testing.T, w *landingWorld) ([]string, []string) {
			gittest.Run(t, w.work, "config", "remote.origin.url", w.origin)
			return nil, []string{w.script, w.work}
		}},
		{"a shallow clone", "is shallow", func(t *testing.T, w *landingWorld) ([]string, []string) {
			shallow := filepath.Join(t.TempDir(), "shallow")
			gittest.Run(t, w.work, "clone", "-q", "--depth=1", "file://"+w.origin, shallow)
			gittest.Run(t, shallow, "config", "remote.origin.url", gittest.Run(t, w.work, "config", "remote.origin.url"))
			return nil, []string{w.script, shallow}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newLandingWorld(t)
			env, args := tc.bend(t, w)
			if got, out, code := w.land(t, "0", env, args...); got != nil || code != 2 || !strings.Contains(out, tc.want) {
				t.Errorf("exit %d, the helper ran as %v, want exit 2 and %q\n%s", code, got, tc.want, out)
			}
		})
	}
}

// TestTheDocumentedCommandRunsMainsCopy: the command of docs/merge-policy.md,
// typed as written in a clone where any writer's refs shadow main's short
// name, runs main's script.
func TestTheDocumentedCommandRunsMainsCopy(t *testing.T) {
	doc := string(mustReadFile(t, filepath.Join(repoRoot, "docs/merge-policy.md")))
	_, section, ok := strings.Cut(doc, "\n#### Landing the cut\n")
	_, command, begin := strings.Cut(section, "```sh\n")
	command, _, end := strings.Cut(command, "```")
	if !ok || !begin || !end {
		t.Fatal("docs/merge-policy.md no longer gives the landing's command: this test types it")
	}
	w := newLandingWorld(t)
	for from, to := range map[string]string{"<clone>": "'" + w.work + "'", "<absolute directories>": "'" + w.path + "'", " [X.Y.Z]": " 1.1.0",
		"/usr/bin/env -i ": "/usr/bin/env -i TMPDIR='" + w.tmp + "' RECORD='" + w.record + "' HELPER_EXIT=0 GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_SYSTEM=/dev/null "} {
		if !strings.Contains(command, from) {
			t.Fatalf("the documented command holds no %q:\n%s", from, command)
		}
		command = strings.ReplaceAll(command, from, to)
	}
	cmd := exec.Command("bash", "-c", command)
	cmd.Dir = w.work
	cmd.Env = append(gittest.Env(), "HOME="+t.TempDir(), "XDG_RUNTIME_DIR="+t.TempDir(), "TERM=his-terminal", "SSH_AUTH_SOCK=/run/his agent")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("the documented command: %v\n%s\n%s", err, command, out)
	}
	if got := string(mustReadFile(t, w.record)); !strings.Contains(got, "args land -version 1.1.0 ") || !strings.Contains(got, "head "+w.tip+"\n") {
		t.Errorf("the documented command ran\n%s\nwant main's tip %s", got, w.tip)
	}
	// tty(1)'s words where there is none: gpg-agent asks on what these name.
	if got := string(mustReadFile(t, w.record)); !strings.Contains(got, "asks not a tty|his-terminal|/run/his agent\n") {
		t.Errorf("the documented command hides the terminal or the ssh agent:\n%s", got)
	}
}

func mustReadFile(t *testing.T, path string) []byte {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

// TestARetiredLinesReleaseIsNotToldToGo: a line's branch goes when it is
// retired, and its tags stay (docs/agents/workflow/release-line.md): a marker
// put back over its done release is refused by a remedy that keeps them.
func TestARetiredLinesReleaseIsNotToldToGo(t *testing.T) {
	ctx := context.Background()
	w := newSignedWorld(t)
	gittest.Run(t, w.origin, "update-ref", "refs/heads/release/v1", w.baseSHA)
	f, _ := mustFlow(t, w.world)
	w.prepare("1.1.0", punctuated, nil)
	if err := w.cut(f, collectCut(t, w.world, f), "release/v1", "workflow_dispatch", "minor", "", w.baseSHA); err != nil {
		t.Fatal(err)
	}
	landOnMain(t, w.world, "feat!: the next major", nil)
	w.atMain(t)
	if err := w.operator(t, io.Discard).land(ctx, ""); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, w.origin, "update-ref", "-d", "refs/heads/release/v1")
	gittest.Run(t, w.origin, "update-ref", "refs/"+pendingRef("1.1.0"), w.baseSHA)
	g, _ := mustFlow(t, w.world)
	if err := g.reconcile(ctx, io.Discard); err == nil || !strings.Contains(err.Error(), "whose line was retired or rewritten since stay, and he deletes refs/"+pendingRef("1.1.0")+" alone") {
		t.Errorf("reconcile = %v", err)
	}
}

// TestADeletionIsJudgedOnWhatGitHubSays: a ref GitHub says does not exist is
// dropped while a read still answers it; one it refuses to delete, and that
// cannot be read back, is not.
func TestADeletionIsJudgedOnWhatGitHubSays(t *testing.T) {
	ctx := context.Background()
	w := newSignedWorld(t)
	w.cutMain(t)
	const ref = "heads/release-cut-v1.1.0"
	f, _ := mustFlow(t, w.world)
	w.gh.refuseDelete = func(string) (int, string) { return http.StatusUnprocessableEntity, "Reference does not exist" }
	if err := f.dropRef(ctx, ref); err != nil || refAt(w.world, ref) == "" {
		t.Errorf("a ref another run deleted, which a read still answers: %v", err)
	}
	w.gh.refuseDelete = func(string) (int, string) { return http.StatusUnprocessableEntity, "Cannot delete this branch" }
	w.gh.beforeRef = func(string) bool { return false }
	if err := f.dropRef(ctx, ref); err == nil {
		t.Error("a ref GitHub kept, and that could not be read back, is said dropped")
	}
	w.gh.beforeRef = nil
	gittest.Run(t, w.origin, "update-ref", "-d", "refs/"+ref)
	for _, status := range []int{http.StatusUnprocessableEntity, http.StatusNotFound} {
		w.gh.refuseDelete = func(string) (int, string) { return status, "some other words" }
		if err := f.dropRef(ctx, ref); err != nil {
			t.Errorf("a ref that is gone, HTTP %d: %v", status, err)
		}
	}
}

// TestEveryMessageNamesMainsPage: a path is read in the checkout the operator
// stands in, which a pull request may have rewritten.
func TestEveryMessageNamesMainsPage(t *testing.T) {
	const page = "https://github.com/iterion-cloud/iterion/blob/main/docs/merge-policy.md#landing-the-cut"
	if landingCut != page {
		t.Errorf("the helper names %q", landingCut)
	}
	for file, says := range map[string]string{"scripts/ci/release-land.sh": "page=" + page + "\n", "scripts/ci/land.sh": "which a landing makes stale: https://github.com/$R/blob/main/docs/merge-policy.md#landing-the-cut"} {
		src := string(mustReadFile(t, filepath.Join(repoRoot, file)))
		if !strings.Contains(src, says) {
			t.Errorf("%s does not name %q", file, says)
		}
		for _, line := range strings.Split(src, "\n") {
			if !strings.HasPrefix(strings.TrimSpace(line), "#") && strings.Contains(strings.ReplaceAll(line, "/blob/main/docs/", ""), "docs/merge-policy.md#landing-the-cut") {
				t.Errorf("%s gives a path: %s", file, line)
			}
		}
	}
}
