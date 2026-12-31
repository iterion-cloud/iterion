package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/gofrs/flock"
)

// operator is what land and sign have beyond a workflow's other jobs: a key.
type operator struct {
	// ci is the sign job (signJob), not the operator's machine: no other
	// release run is under way beside it, and it holds no permission on pull
	// requests.
	ci bool
	// auth is the http.extraheader value the push goes with, in place of the
	// checkout's own; empty on the operator's machine.
	auth string
	// lock is the file land.sh locks while it pushes main.
	lock string
	// lockWait bounds the wait for it.
	lockWait time.Duration
	// settle is the pause between two reads of a commit GitHub has just
	// received.
	settle time.Duration
	// answer is the pause between two reads of origin after a push whose
	// answer was lost.
	answer time.Duration
}

// landLock is land.sh's lock for a repository: one landing at a time per
// user and repository, whichever program pushes.
func landLock(ownerRepo string) string {
	dir := os.Getenv("XDG_RUNTIME_DIR")
	if dir == "" {
		dir = os.Getenv("TMPDIR")
	}
	if dir == "" {
		dir = "/tmp"
	}
	return filepath.Join(dir, "iterion-land-"+strings.ReplaceAll(ownerRepo, "/", "-")+".lock")
}

// fullFingerprint is an OpenPGP v4 fingerprint, as gpg and main-signers
// write it.
var fullFingerprint = regexp.MustCompile(`^[0-9A-F]{40}$`)

// land finishes the release that waits for the operator (want picks one of
// several). While the release has not landed, it proves the cut whole,
// writes the commit that lands — the cut's tree, parent, author line and
// message, the operator as committer, signed — and the signed tag on it, and
// pushes both at once. Then, and on every later run until the done marker
// stands, it reads the release back from its line, adopts it the way
// reconcile does, and writes whatever stage is missing.
func (f *flow) land(ctx context.Context, want string) error {
	if want != "" && !releaseVersion.MatchString(want) {
		return fmt.Errorf("land: %q is no release version X.Y.Z", want)
	}
	if err := f.mainsCheckout(ctx); err != nil {
		return err
	}
	version, base, err := f.pickPending(ctx, want)
	if err != nil {
		return err
	}
	return f.landPending(ctx, version, base)
}

// landPending lands version's cut, pending on base, or finishes the release
// once it landed.
func (f *flow) landPending(ctx context.Context, version, base string) error {
	if done, err := f.settled(ctx, version); err != nil || done {
		return err
	}
	if err := f.noReleaseRun(ctx); err != nil {
		return err
	}
	// What landed first: an earlier run's push may have gone through after
	// it stopped watching.
	rc, found, err := f.landed(ctx, version, base)
	if err != nil {
		return err
	}
	if !found {
		sha, err := f.landCut(ctx, version, base)
		if err != nil {
			if errors.Is(err, errLandingUnknown) {
				return err
			}
			// An earlier run's push, whose answer was lost, may land while
			// this one signs: what stopped it is then that very release.
			rc, found, lerr := f.landed(ctx, version, base)
			for i := 0; lerr != nil && i < 5; i++ {
				time.Sleep(f.operator.settle)
				rc, found, lerr = f.landed(ctx, version, base)
			}
			if lerr != nil {
				return fmt.Errorf("this run pushed nothing (%v), and another may have landed v%s: run this again in a few minutes, it begins with what landed: %w", err, version, lerr)
			} else if !found {
				return err
			}
			f.say("another run landed v%s as %s while this one signed", version, rc.SHA)
			if err := f.noReleaseRun(ctx); err != nil {
				return err
			}
			return f.complete(ctx, rc)
		}
		f.settleSignature(ctx, sha)
		if rc, found, err = f.landed(ctx, version, base); err != nil {
			return fmt.Errorf("v%s landed as %s, but is not adopted yet; run this again to finish it: %w", version, sha, err)
		} else if !found {
			return fmt.Errorf("v%s was pushed as %s, which no release line holds after %s", version, sha, base)
		}
	}
	f.say("finishing v%s (%s on %s)", version, rc.SHA, rc.Branch)
	return f.complete(ctx, rc)
}

// noReleaseRun refuses beside a run of version.yml: they go one at a time,
// and their first job finishes pending releases, so two writers could both
// dispatch a stage. The sign job is such a run itself, and the others wait for
// its end.
func (f *flow) noReleaseRun(ctx context.Context) error {
	if f.operator.ci {
		return nil
	}
	running, err := f.gh.UnfinishedRuns(ctx, filepath.Base(releaseWorkflow))
	if err != nil {
		return err
	}
	if len(running) > 0 {
		return fmt.Errorf("a release run is not completed (%s): run this again once it ends", running[0].HTMLURL)
	}
	return nil
}

// mainsCheckout refuses a checkout land must not run in. The helper it is
// built from, the predicates and the changelog header are the checkout's, so
// it stands on main's tip, unmodified. And fetchTags makes the local tags
// origin's exactly, so a checkout holding a tag of its own is somebody's
// working repository: it would lose it.
func (f *flow) mainsCheckout(ctx context.Context) error {
	const remedy = "run main's scripts/ci/release-land.sh, which works in a clone of its own (" + landingCut + ")"
	if shallow, err := f.git.line("rev-parse", "--is-shallow-repository"); err != nil {
		return err
	} else if shallow != "false" {
		return fmt.Errorf("the checkout is shallow: %s", remedy)
	}
	if err := f.fetch("main"); err != nil {
		return err
	}
	head, err := f.git.line("rev-parse", "HEAD")
	if err != nil {
		return err
	}
	tip, err := f.git.line("rev-parse", "refs/remotes/origin/main")
	if err != nil {
		return err
	}
	if head != tip {
		return fmt.Errorf("the checkout is at %s, not at main's tip %s: %s", head, tip, remedy)
	}
	if dirty, err := f.git.line("status", "--porcelain", "--untracked-files=no"); err != nil {
		return err
	} else if dirty != "" {
		return fmt.Errorf("the checkout is modified: %s", remedy)
	}
	refs, err := f.gh.MatchingRefs(ctx, "tags/")
	if err != nil {
		return err
	}
	local, err := f.git.run("for-each-ref", "--format=%(refname)", "refs/tags")
	if err != nil {
		return err
	}
	for _, tag := range strings.Fields(local) {
		if !slices.ContainsFunc(refs, func(r namedRef) bool { return r.Ref == tag }) {
			return fmt.Errorf("the checkout holds %s, which origin does not, and this command would delete it: %s", tag, remedy)
		}
	}
	return nil
}

// pickPending is the pending release to land: want's, or the only one.
func (f *flow) pickPending(ctx context.Context, want string) (version, base string, err error) {
	markers, err := f.gh.MatchingRefs(ctx, pendingPrefix)
	if err != nil {
		return "", "", err
	}
	bases := map[string]string{}
	var versions []string
	for _, m := range markers {
		if v, ok := pendingVersion(m); ok && (want == "" || v == want) {
			versions = append(versions, v)
			bases[v] = m.Object.SHA
		}
	}
	slices.Sort(versions)
	switch {
	case len(versions) == 1:
		return versions[0], bases[versions[0]], nil
	case len(versions) > 1:
		return "", "", fmt.Errorf("%d releases are pending (v%s): name one with -version", len(versions), strings.Join(versions, ", v"))
	case want != "":
		return "", "", fmt.Errorf("v%s is not pending: nothing to land", want)
	}
	return "", "", errors.New("no release is pending: nothing to land. One an earlier run pushed may be finished since, by a release run")
}

// landed finds the release commit of version on any line it can land on.
func (f *flow) landed(ctx context.Context, version, base string) (releaseCommit, bool, error) {
	lines, err := f.releaseLines(ctx, version)
	if err != nil {
		return releaseCommit{}, false, err
	}
	for _, b := range lines {
		if rc, found, err := f.findRelease(ctx, version, base, b); err != nil || found {
			return rc, found, err
		}
	}
	return releaseCommit{}, false, nil
}

// landCut signs version's cut and pushes it, with its tag, and returns the
// commit that landed.
func (f *flow) landCut(ctx context.Context, version, base string) (string, error) {
	cut, found, err := f.findCut(ctx, version, base)
	if err != nil {
		return "", err
	}
	if !found {
		return "", fmt.Errorf("v%s is pending on %s with no commit on %s: nothing to sign — the next release run drops it and cuts again", version, base, cutBranch(version))
	}
	// Read before the signature, to ask for none in vain, and again after it.
	if err := f.stillWaits(ctx, cut); err != nil {
		return "", err
	}
	f.say("signing v%s: %s, cut from %s at %s %s, https://github.com/%s/actions/runs/%s", version, cut.SHA, cut.Branch, base, cutOn(cut.intent.Event), f.repo, cut.intent.Run)
	rc := cut
	if rc.SHA, rc.Signer, err = f.signCommit(cut); err != nil {
		return "", err
	}
	tag, err := f.signTag(rc)
	if err != nil {
		return "", err
	}
	// Never the cut branch: the commit that lands belongs to no pull
	// request, which its adoption and the release verifiers require.
	if err := f.push(ctx, []refUpdate{
		{Ref: "refs/heads/" + rc.Branch, Old: base, New: rc.SHA},
		{Ref: "refs/tags/" + rc.tag(), New: tag},
	}, func() error {
		if err := f.stillWaits(ctx, cut); err != nil {
			return err
		}
		return f.noReleaseRun(ctx)
	}); err != nil {
		return "", err
	}
	f.say("landed %s as %s on %s, signed by %s", rc.tag(), rc.SHA, rc.Branch, rc.Signer)
	return rc.SHA, nil
}

// cutOn says on what proof a run started by event cuts a release.
func cutOn(event string) string {
	if event == "workflow_run" {
		return "after a green heavy run"
	}
	return "by a dispatch, which asks for no green heavy run"
}

// stillWaits reads whether cut can land as it was proven: its line stands on
// its base, the pending marker too, its branch holds that very commit, and
// the version is neither tagged, done nor retracted.
func (f *flow) stillWaits(ctx context.Context, cut releaseCommit) error {
	line, _, err := f.gh.Ref(ctx, "heads/"+cut.Branch)
	if err != nil {
		return err
	}
	if line.SHA != cut.Parent {
		return fmt.Errorf("v%s was cut on %s, and %s is at %q: %w — the next release run drops it, and a release is cut again after the next green heavy run, or by a dispatch of %s", cut.Version, cut.Parent, cut.Branch, line.SHA, errStale, releaseWorkflow)
	}
	for _, r := range []struct{ ref, want string }{
		{pendingRef(cut.Version), cut.Parent},
		{"heads/" + cutBranch(cut.Version), cut.SHA},
		{"tags/" + cut.tag(), ""},
		{doneRef(cut.Version), ""},
		{retractedRef(cut.Version), ""},
	} {
		if at, _, err := f.gh.Ref(ctx, r.ref); err != nil {
			return err
		} else if at.SHA != r.want {
			return fmt.Errorf("refs/%s is at %q, not at %q as when v%s's cut was proven: another writer moved it", r.ref, at.SHA, r.want, cut.Version)
		}
	}
	return nil
}

// settleSignature waits, a few reads long, for GitHub to verify a commit it
// has just received; the adoption that follows judges what it says.
func (f *flow) settleSignature(ctx context.Context, sha string) {
	for range 5 {
		if p, err := f.gh.Provenance(ctx, sha); err == nil && p.SignatureValid {
			return
		}
		time.Sleep(f.operator.settle)
	}
}

// pushTag signs the tag of a release commit already on its line, and pushes
// it alone.
func (f *flow) pushTag(ctx context.Context, rc releaseCommit) error {
	tag, err := f.signTag(rc)
	if err != nil {
		return err
	}
	if err := f.push(ctx, []refUpdate{{Ref: "refs/tags/" + rc.tag(), New: tag}}, func() error { return f.noReleaseRun(ctx) }); err != nil {
		return err
	}
	f.say("tagged %s as %s (tag object %s)", rc.SHA, rc.tag(), tag)
	return nil
}

// authorLine is a raw commit's author header.
var authorLine = regexp.MustCompile(`(?m)^author (.*) <([^<>\n]*)> ([0-9]+ [+-][0-9]{4})$`)

// signCommit writes the commit that lands from its cut: every byte the
// cut's but the committer, the operator now, and the signature, his. It
// returns the commit and the fingerprint of the key that signed it.
func (f *flow) signCommit(cut releaseCommit) (sha, signer string, err error) {
	raw, err := f.git.run("cat-file", "commit", cut.SHA)
	if err != nil {
		return "", "", err
	}
	header, msg, _ := strings.Cut(raw, "\n\n")
	author := authorLine.FindStringSubmatch(header)
	if author == nil {
		return "", "", fmt.Errorf("%s has no author line this program reads", cut.SHA)
	}
	if format, err := f.git.line("config", "--default", "openpgp", "--get", "gpg.format"); err != nil {
		return "", "", err
	} else if format != "openpgp" {
		return "", "", fmt.Errorf("gpg.format is %s, and main's signers are OpenPGP keys", format)
	}
	sha, err = f.git.runAs([]string{"GIT_AUTHOR_NAME=" + author[1], "GIT_AUTHOR_EMAIL=" + author[2], "GIT_AUTHOR_DATE=@" + author[3]}, msg,
		"-c", "i18n.commitEncoding=UTF-8", "commit-tree", "-S", cut.SHA+"^{tree}", "-p", cut.Parent)
	if err != nil {
		return "", "", fmt.Errorf("sign the release commit: %w", err)
	}
	sha = strings.TrimSpace(sha)
	written, err := f.git.run("cat-file", "commit", sha)
	if err != nil {
		return "", "", err
	}
	if carriedOver(written) != carriedOver(raw) {
		return "", "", fmt.Errorf("%s does not carry over the tree, parent, author and message of %s: refusing to land it", sha, cut.SHA)
	}
	if signer, err = f.acceptedSigner(sha); err != nil {
		return "", "", err
	}
	return sha, signer, nil
}

// carriedOver is a raw commit without what signing it again replaces: the
// committer line and the signature.
func carriedOver(raw string) string {
	header, msg, _ := strings.Cut(raw, "\n\n")
	var kept []string
	dropping := false
	for _, line := range strings.Split(header, "\n") {
		if !strings.HasPrefix(line, " ") {
			dropping = strings.HasPrefix(line, "committer ") || strings.HasPrefix(line, "gpgsig ")
		}
		if !dropping {
			kept = append(kept, line)
		}
	}
	return strings.Join(kept, "\n") + "\n\n" + msg
}

// acceptedSigner is the fingerprint of the key that signed sha, once both
// forges can verify it: the signature is good, main lists the key, and the
// key names the committer's email — land.sh's `sign` conditions — and the
// key is the primary one, whose id is the one GitHub reports and adoption
// looks up in main's lists.
func (f *flow) acceptedSigner(sha string) (string, error) {
	out, err := f.git.line("log", "-1", "--format=%G? %GP %GF %ce", sha)
	if err != nil {
		return "", err
	}
	fields := strings.Fields(out)
	// U is a good signature by a key of unknown ownertrust: main's list
	// decides which key is accepted, not the keyring's trust.
	if len(fields) != 4 || (fields[0] != "G" && fields[0] != "U") {
		return "", fmt.Errorf("the signature of %s does not verify here (git reads it as %q)", sha, out)
	}
	primary, used, email := fields[1], fields[2], fields[3]
	signers, err := f.releaseSigners()
	if err != nil {
		return "", err
	}
	if !slices.Contains(signers, primary) {
		return "", fmt.Errorf("main's %s does not list the key %s, nor does %s", signersPath, primary, releaseSignersPath)
	}
	if used != primary {
		return "", fmt.Errorf("the subkey %s of %s signed, and GitHub reports the id of the key that signed, while main lists primary keys: sign with the primary one (git config user.signingkey '%s!')", used, primary, primary)
	}
	return primary, f.namesEmail(primary, email)
}

// namesEmail refuses a key with no valid user id for email: neither forge
// verifies a commit whose committer the key does not name.
func (f *flow) namesEmail(fpr, email string) error {
	var stdout, stderr bytes.Buffer
	cmd := exec.Command("gpg", "--batch", "--with-colons", "--list-keys", fpr) // #nosec G204 -- a fingerprint main lists
	cmd.Env = f.git.env
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("gpg --list-keys %s: %w: %s", fpr, err, strings.TrimSpace(stderr.String()))
	}
	for _, line := range strings.Split(stdout.String(), "\n") {
		c := strings.Split(line, ":")
		if len(c) < 10 || c[0] != "uid" || c[1] == "r" || c[1] == "e" {
			continue
		}
		if uid := strings.ToLower(c[9]); uid == strings.ToLower(email) || strings.Contains(uid, "<"+strings.ToLower(email)+">") {
			return nil
		}
	}
	return fmt.Errorf("the key %s has no valid user id for the committer's email %s", fpr, email)
}

// signTag writes the annotated tag object of rc, signed by the key at hand,
// and returns it; no local ref stays on it.
func (f *flow) signTag(rc releaseCommit) (string, error) {
	ref := "refs/tags/" + rc.tag()
	if _, err := f.git.runAs(nil, tagMessage(rc.Version), "tag", "-s", "--cleanup=verbatim", "-F", "-", rc.tag(), rc.SHA); err != nil {
		return "", fmt.Errorf("sign the tag: %w", err)
	}
	obj, err := f.git.line("rev-parse", "--verify", ref)
	if err != nil {
		return "", err
	}
	if _, err := f.git.run("update-ref", "-d", ref, obj); err != nil {
		return "", err
	}
	raw, err := f.git.run("cat-file", "tag", obj)
	if err != nil {
		return "", err
	}
	_, msg, _ := strings.Cut(raw, "\n\n")
	if msg, _, _ = strings.Cut(msg, "-----BEGIN PGP SIGNATURE-----"); msg != tagMessage(rc.Version) {
		return "", fmt.Errorf("the tag object %s does not carry %s's message", obj, rc.tag())
	}
	signers, err := f.releaseSigners()
	if err != nil {
		return "", err
	}
	var status bytes.Buffer
	cmd := f.git.cmd("verify-tag", "--raw", obj)
	cmd.Stderr = &status
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("the tag's signature does not verify here: %w: %s", err, strings.TrimSpace(status.String()))
	}
	// VALIDSIG ends with the primary key's fingerprint.
	for _, line := range strings.Split(status.String(), "\n") {
		if c := strings.Fields(line); len(c) > 2 && c[1] == "VALIDSIG" && slices.Contains(signers, c[len(c)-1]) {
			return obj, nil
		}
	}
	return "", fmt.Errorf("the tag's signature is by no key main's %s or %s lists: %s", signersPath, releaseSignersPath, strings.TrimSpace(status.String()))
}

// refUpdate moves a ref from Old, "" for a ref that must not exist, to New.
type refUpdate struct{ Ref, Old, New string }

// spec is the refspec git push names the update by.
func (u refUpdate) spec() string { return u.New + ":" + u.Ref }

// errLandingUnknown is a push nobody can tell the outcome of: GitHub may
// still take it. It is never said refused, and main exits with a status of
// its own on it.
var errLandingUnknown = errors.New("whether origin takes the release is not known: run this again in a few minutes, it begins with what landed")

// push moves every ref at once or none, each leased on the value it was
// judged at, under the lock land.sh takes. still reads, once the lock is
// held, everything the push was decided on: what it pushes is signed by now,
// and gpg may have waited for a passphrase, so nothing read before stands. A
// push that failed is judged on the refs themselves, as GitHub reads them.
func (f *flow) push(ctx context.Context, updates []refUpdate, still func() error) error {
	lctx, cancel := context.WithTimeout(ctx, f.operator.lockWait)
	defer cancel()
	lock := flock.New(f.operator.lock)
	if ok, err := lock.TryLockContext(lctx, 200*time.Millisecond); errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("another landing holds %s: nothing was pushed", f.operator.lock)
	} else if err != nil || !ok {
		return fmt.Errorf("cannot lock %s: nothing was pushed: %w", f.operator.lock, err)
	}
	defer lock.Close()
	if err := still(); err != nil {
		return fmt.Errorf("nothing was pushed: %w", err)
	}
	args := []string{"push", "--porcelain", "--atomic", "--no-follow-tags"}
	for _, u := range updates {
		args = append(args, "--force-with-lease="+u.Ref+":"+u.Old)
	}
	args = append(args, "origin")
	for _, u := range updates {
		args = append(args, u.spec())
	}
	as := f.git
	if f.operator.auth != "" {
		as.auth = f.operator.auth
	}
	cmd := as.cmd(args...)
	cmd.Env = append(cmd.Env, "LC_ALL=C") // refusedPush reads git's English
	out, perr := cmd.CombinedOutput()
	if perr == nil {
		return nil
	}
	answer := strings.Join(strings.Fields(string(out)), " ")
	// git names a refusal ref by ref, its own lease's or the forge's.
	// Without that line the connection was lost before the forge answered: it
	// may take the push after these reads, so they last a while, under the
	// lock, and refs that stay put prove nothing.
	refused := refusedPush(string(out), updates[0])
	reads := 20
	if refused {
		reads = 10
	}
	var held int
	var err error
	for i := range reads {
		if i > 0 {
			time.Sleep(f.operator.answer)
		}
		if held, err = f.held(ctx, updates); err != nil {
			continue // one read may fail
		}
		if held == len(updates) {
			f.say("git answered %q (%v), but origin holds the release", answer, perr)
			return nil
		}
		if refused {
			break
		}
	}
	switch {
	case err != nil:
		return fmt.Errorf("git answered %q (%w) and origin cannot be read (%v): %w", answer, perr, err, errLandingUnknown)
	case refused && held == 0:
		return fmt.Errorf("the push was refused and nothing landed: %s", answer)
	}
	return fmt.Errorf("git answered %q (%w) and origin holds %d of the %d refs: %w", answer, perr, held, len(updates), errLandingUnknown)
}

// refusedPush reports whether git push's porcelain output says u was
// refused: its line starts with `!` and gives `[rejected]`, git's own
// verdict, or `[remote rejected]`, the forge's. A `[remote failure]` is a
// forge that did not report. A connection that never opened refused it too:
// git says it could not read from the remote before it sends anything.
func refusedPush(out string, u refUpdate) bool {
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "fatal: Could not read from remote repository") {
			return true
		}
		if c := strings.Split(line, "\t"); len(c) == 3 && c[0] == "!" && c[1] == u.spec() && (strings.HasPrefix(c[2], "[rejected]") || strings.HasPrefix(c[2], "[remote rejected]")) {
			return true
		}
	}
	return false
}

// held counts the updates GitHub's refs hold: at their new value or, for a
// branch, at a commit that descends from it.
func (f *flow) held(ctx context.Context, updates []refUpdate) (int, error) {
	n := 0
	for _, u := range updates {
		obj, found, err := f.gh.Ref(ctx, strings.TrimPrefix(u.Ref, "refs/"))
		if err != nil {
			return 0, err
		}
		in := found && obj.SHA == u.New
		if found && !in && obj.SHA != u.Old && strings.HasPrefix(u.Ref, "refs/heads/") {
			if in, err = f.gh.Contains(ctx, obj.SHA, u.New); err != nil {
				return 0, err
			}
		}
		if in {
			n++
		}
	}
	return n, nil
}
