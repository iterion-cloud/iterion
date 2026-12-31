package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// flowTrailers are every Release-Flow line this program ever wrote, oldest
// first; flowTrailer, the last, is the one it writes. A new version is
// appended, never substituted: a release commit or tag written under an
// older line is still this flow's, and read as anything else, a pending
// release's marker would be deleted as an attempt that never landed, and
// its tag refused publication (TestAnOlderFlowTrailerIsStillThisFlows).
var flowTrailers = []string{"Release-Flow: releaseflow/1"}

// flowTrailer is the Release-Flow line this program writes.
var flowTrailer = flowTrailers[len(flowTrailers)-1]

// isFlowTrailer reports whether a trailer line is one this program wrote.
func isFlowTrailer(line string) bool { return slices.Contains(flowTrailers, line) }

const (
	// A Release-Flow line (flowTrailer) and baseTrailer close the release
	// commit's message: the commit is found from its pending marker's base,
	// and its trailers must say so on lines of their own.
	baseTrailer = "Release-Base: "
	// runTrailer names the version.yml run whose publish job wrote the
	// commit: reconcile adopts a commit only once the Actions API proves
	// that run is main's version.yml, its publish job running when the
	// commit was written, and no other release commit names it.
	runTrailer = "Release-Run: "
	// releaseWorkflow and publishJob are that run's workflow and job.
	releaseWorkflow = ".github/workflows/version.yml"
	publishJob      = "publish"
	prepareJob      = "prepare"
	// runClockSkew is how far a commit's date may sit outside its job's
	// window: GitHub's git and Actions services keep separate clocks.
	runClockSkew = 2 * time.Minute
	// botAuthor is the job token's bot: the tagger of every release tag,
	// and the author of the release commits written before the release app.
	botAuthor = "github-actions[bot]"
	// skipCI is the release commit's own paragraph that keeps its push from
	// starting any `on: push` workflow (ADR-187): the release app's token,
	// unlike the job token, starts the runs its push matches, and the
	// workflow dispatches publish makes are the release's only runs.
	skipCI = "[skip ci]"

	// The markers. The pending marker points at the base and is created
	// before the commit; the done marker points at the release's tag object
	// and is created once every stage is complete, when the pending one
	// goes. reconcile acts on pending markers only; a done marker means
	// nothing is left to do, ever. The names are flat — no ref named
	// `releaseflow-pending` can stand in the way of one as a directory.
	pendingPrefix = "tags/releaseflow-pending-"
	donePrefix    = "tags/releaseflow-done-"
	// retractedPrefix marks a release an operator retracted.
	retractedPrefix = "tags/releaseflow-retracted-"

	workflowsDir = ".github/workflows"
)

// excludedTargets are workflows a release commit's push used to start that
// the release does not dispatch, each with why.
var excludedTargets = map[string]string{
	"trivy.yml": "its image scan follows image.yml's completion (workflow_run, which a dispatched run fires too), and a filesystem scan of a release commit, which changes no lockfile, adds nothing to the pull-request and weekly scans (ADR-187)",
}

// fixedReleasePaths are the files every cut writes, each by its declared
// writer: release-it's bump, the changelog infile, scripts/sync-chart-version.sh
// and cmd/corpus-reading --cut.
var fixedReleasePaths = []string{"package.json", "CHANGELOG.md", chartFile, corpusGolden}

var (
	// releaseVersion is the one shape of a release: X.Y.Z, no prerelease,
	// no leading zero. Every tag reader of the release flow uses it, so a
	// `vscode-ext` or a `releaseflow/…` tag is never mistaken for one.
	releaseVersion = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`)
	fullSHA        = regexp.MustCompile(`^[0-9a-f]{40}$`)
	// tokenBureauStep is a step minting an App token from token-bureau, the
	// previous organisation's OIDC exchange (ADR-187).
	tokenBureauStep = regexp.MustCompile(`(?im)^\s*(?:-\s+)?uses:\s*["']?SocialGouv/token-bureau@`)
)

// flow writes a release through the API. Every stage reads the remote state
// first and writes only what is missing; what a run leaves incomplete, the
// next run's reconcile finishes from the pending marker.
type flow struct {
	gh *client
	// committer writes the release commit on its cut branch, and the tag's
	// ref of a release commit GitHub signed on main, nothing else: a client
	// on the release app's installation token, whose commits carry the
	// identity a release is adopted by (ADR-187, #4427). Every other call
	// goes through gh: the job token, or the operator's own under land.
	committer *client
	git       repo
	repo      string // owner/name
	// operator is set where a key signs: by land on the operator's machine,
	// by sign in its job.
	operator *operator
	// latestScript is main's copy of scripts/ci/release-line-latest.sh.
	latestScript string
	// holdScript is main's copy of scripts/ci/release-major-hold.sh.
	holdScript string
	// floors is the syntax-floor registry the derivation realigns; nil is
	// bundle.SyntaxFloors (tests inject a fixture's). Its names say which
	// pins; each value is the derived tree's own (floorsalign.ResolvePins),
	// so a build of another tree — main's, cutting a release line, or
	// re-deriving a landed release whose run lost its intent, with the pins
	// the release commit rewrote — derives what that tree pins.
	floors func() map[string]string
	// cutCorpus re-pins the corpus golden in a tree; nil is main's
	// corpusreading cut (tests inject a fixture's).
	cutCorpus func(root string) error
	// header is the CHANGELOG header main's scripts/changelog-writer.mjs
	// configures the plugin with.
	header string
	// runID is this run's GITHUB_RUN_ID, the release commit's Release-Run.
	runID string
	log   io.Writer
	now   func() time.Time
}

func (f *flow) say(format string, a ...any) {
	fmt.Fprintf(f.log, format+"\n", a...)
}

// releaseCommit is a release commit this program wrote or proved.
type releaseCommit struct {
	SHA, Parent, Version, Branch string
	// Signer is the fingerprint, of a key main lists, that signed the commit,
	// "" when GitHub signed it.
	Signer string
	// intent is what its run recorded, once the commit is proven.
	intent intent
}

func (rc releaseCommit) tag() string { return "v" + rc.Version }

func pendingRef(version string) string { return pendingPrefix + "v" + version }
func doneRef(version string) string    { return donePrefix + "v" + version }

// retractedRef is the marker an operator writes on a retracted release
// (`releaseflow retract`): no run finishes, publishes or cuts that version
// again, whatever tag is pushed back.
func retractedRef(version string) string { return retractedPrefix + "v" + version }

// tagMessage is the annotated tag's message: release-it's annotation, and
// the trailer on a line of its own.
func tagMessage(version string) string {
	return "Release " + version + "\n\n" + flowTrailer + "\n"
}

// packageVersion reads package.json's top-level version.
func packageVersion(src []byte) (string, error) {
	var pkg struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal(src, &pkg); err != nil {
		return "", fmt.Errorf("package.json: %w", err)
	}
	if !releaseVersion.MatchString(pkg.Version) {
		return "", fmt.Errorf("package.json's version is %q, not a release X.Y.Z", pkg.Version)
	}
	return pkg.Version, nil
}

// releaseAuthors are the identities a release commit may carry, by the
// noreply address GitHub writes for a bot's commit: the release app's, whose
// installation token writes the commit (ADR-187), and the job token's, which
// wrote every release before it. The address carries the bot account's id,
// which a name does not. It is read raw (`%ae`, which no .mailmap rewrites);
// the identity alone proves nothing more than who wrote the commit — GitHub's
// signature, the single parent, the run, its intent and the recorded
// change findRelease checks next decide whether it is the release.
var releaseAuthors = map[string]bool{
	"368886220+iterion-cloud-release[bot]@users.noreply.github.com": true,
	"41898282+github-actions[bot]@users.noreply.github.com":         true,
}

// releaseAuthor refuses a commit whose author is none of releaseAuthors.
func (f *flow) releaseAuthor(sha, version string) error {
	author, err := f.git.line("log", "-1", "--format=%ae", sha)
	if err != nil {
		return err
	}
	if !releaseAuthors[author] {
		return fmt.Errorf("%s says it is the release commit of v%s, but its author is <%s>, none of %s: not adopted", sha, version, author, strings.Join(slices.Sorted(maps.Keys(releaseAuthors)), ", "))
	}
	return nil
}

// trailerLines is the last paragraph of a message, line by line: where git
// trailers live.
func trailerLines(msg string) []string {
	paragraphs := strings.Split(strings.TrimSpace(strings.ReplaceAll(msg, "\r\n", "\n")), "\n\n")
	return strings.Split(paragraphs[len(paragraphs)-1], "\n")
}

// releaseMessage reports whether msg is exactly the release commit's
// message for version on base: the subject, then the two trailers as lines
// of its trailer block.
func releaseMessage(msg, version, base string) bool {
	subject, _, _ := strings.Cut(msg, "\n")
	if subject != "chore: release v"+version {
		return false
	}
	lines := trailerLines(msg)
	return slices.ContainsFunc(lines, isFlowTrailer) && slices.Contains(lines, baseTrailer+base)
}

// cutMessage is the whole message of the release commit publish writes for
// version on base in run.
func cutMessage(version, base, run string) (headline, body string) {
	return "chore: release v" + version, skipCI + "\n\n" + flowTrailer + "\n" + baseTrailer + base + "\n" + runTrailer + run
}

var runID = regexp.MustCompile(`^[1-9][0-9]{0,19}$`)

// releaseRunOf is the run a release commit's message names: exactly one
// Release-Run line in its trailers.
func releaseRunOf(msg string) (string, error) {
	var ids []string
	for _, l := range trailerLines(msg) {
		if id, ok := strings.CutPrefix(l, runTrailer); ok {
			ids = append(ids, id)
		}
	}
	if len(ids) != 1 || !runID.MatchString(ids[0]) {
		return "", fmt.Errorf("the message names %d Release-Run trailers (%q), want exactly one run id", len(ids), ids)
	}
	return ids[0], nil
}

// writtenAt is when the publish job wrote a release commit, by its author
// date: GitHub dates both fields of the commit it signs at that moment, and
// the commit that lands carries the author line unchanged while its
// committer date is the landing's.
func (f *flow) writtenAt(sha string) (time.Time, error) {
	dated, err := f.git.line("log", "-1", "--format=%aI", sha)
	if err != nil {
		return time.Time{}, err
	}
	at, err := time.Parse(time.RFC3339, dated)
	if err != nil {
		return time.Time{}, fmt.Errorf("%s's author date %q: %w", sha, dated, err)
	}
	return at, nil
}

// publishJobsAt are the publish jobs of a run that were running at at:
// started, not skipped or cancelled, a window of positive length or still
// in progress, at inside it. Every attempt that matches is kept, sorted by
// start then attempt: which one recorded the intent is the intent's
// creation date to say (runWindow.recorder), never the listing's order.
func publishJobsAt(jobs []actionsJob, at time.Time) []actionsJob {
	var found []actionsJob
	for _, j := range jobs {
		switch {
		case j.Name != publishJob || j.StartedAt == nil:
		case j.Conclusion == "skipped" || j.Conclusion == "cancelled":
		case j.CompletedAt == nil && j.Status != "in_progress":
		case j.CompletedAt != nil && !j.StartedAt.Before(*j.CompletedAt):
		case at.Before(j.StartedAt.Add(-runClockSkew)):
		case j.CompletedAt != nil && at.After(j.CompletedAt.Add(runClockSkew)):
		default:
			found = append(found, j)
		}
	}
	slices.SortFunc(found, func(a, b actionsJob) int {
		return cmp.Or(a.StartedAt.Compare(*b.StartedAt), cmp.Compare(a.RunAttempt, b.RunAttempt))
	})
	return found
}

// runWindow is what a release run's jobs say about its intent: the publish
// jobs that were running when the release was written — one per attempt
// whose window holds that time — and every job of the run, every attempt,
// from which an attempt's prepare job is read.
type runWindow struct {
	id        string
	publishes []actionsJob
	jobs      []actionsJob
}

// recorder is the publish job that wrote an intent created at created: the
// one job of publishes whose window holds it — started strictly before,
// completed at or after it, or still running. Windows of a job's attempts
// are disjoint, since an attempt starts once the previous one ended; the
// same window listed under several attempts is one execution, judged on its
// lowest attempt. A single publish job is the recorder whatever the date:
// recordedIntent's bounds then refuse an intent outside its window, naming
// the bound.
func (w runWindow) recorder(created time.Time) (actionsJob, error) {
	if len(w.publishes) == 1 {
		return w.publishes[0], nil
	}
	var holding []actionsJob
	for _, j := range w.publishes {
		if created.After(*j.StartedAt) && (j.CompletedAt == nil || !created.After(*j.CompletedAt)) {
			holding = append(holding, j)
		}
	}
	if len(holding) == 0 {
		return actionsJob{}, fmt.Errorf("run %s's %s artifact was created at %v, inside no window of the publish jobs running then (attempts %s): no publish step wrote it", w.id, intentArtifact, created, attemptsOf(w.publishes))
	}
	slices.SortFunc(holding, func(a, b actionsJob) int { return cmp.Compare(a.RunAttempt, b.RunAttempt) })
	for _, j := range holding[1:] {
		if !j.StartedAt.Equal(*holding[0].StartedAt) || (j.CompletedAt == nil) != (holding[0].CompletedAt == nil) || (j.CompletedAt != nil && !j.CompletedAt.Equal(*holding[0].CompletedAt)) {
			return actionsJob{}, fmt.Errorf("run %s's %s artifact was created at %v, inside the windows of publish jobs of several attempts (%s): refusing to pick one", w.id, intentArtifact, created, attemptsOf(holding))
		}
	}
	return holding[0], nil
}

// attemptsOf names jobs by attempt and window, for an error.
func attemptsOf(jobs []actionsJob) string {
	var names []string
	for _, j := range jobs {
		end := "running"
		if j.CompletedAt != nil {
			end = j.CompletedAt.Format(time.RFC3339)
		}
		names = append(names, fmt.Sprintf("%d [%s, %s]", j.RunAttempt, j.StartedAt.Format(time.RFC3339), end))
	}
	return strings.Join(names, ", ")
}

// prepareDone is when the prepare job of publish's own attempt completed:
// a later attempt — a re-run, its prepare skipped or still queued — says
// nothing about the intent this attempt recorded.
func (w runWindow) prepareDone(publish actionsJob) (time.Time, error) {
	var prepares []actionsJob
	for _, j := range w.jobs {
		if j.Name == prepareJob && j.RunAttempt == publish.RunAttempt {
			prepares = append(prepares, j)
		}
	}
	if len(prepares) != 1 {
		return time.Time{}, fmt.Errorf("run %s's attempt %d has %d prepare jobs, want exactly one", w.id, publish.RunAttempt, len(prepares))
	}
	if prepares[0].CompletedAt == nil || prepares[0].Conclusion != "success" {
		return time.Time{}, fmt.Errorf("run %s's attempt %d has no completed prepare job (status %s, conclusion %q)", w.id, publish.RunAttempt, prepares[0].Status, prepares[0].Conclusion)
	}
	return *prepares[0].CompletedAt, nil
}

// releaseRun reads run id and its publish jobs running at at: a run of
// main's version.yml on this repository, by a workflow_run or a dispatch,
// whose head is on main. Whatever the API cannot prove is a refusal.
func (f *flow) releaseRun(ctx context.Context, id string, at time.Time) (actionsRun, runWindow, error) {
	win := runWindow{id: id}
	run, err := f.gh.Run(ctx, id)
	if err != nil {
		return run, win, fmt.Errorf("read run %s: %w", id, err)
	}
	if run.Path != releaseWorkflow || run.HeadBranch != "main" || run.Repository.FullName != f.repo || (run.Event != "workflow_run" && run.Event != "workflow_dispatch") || strconv.FormatInt(run.ID, 10) != id {
		return run, win, fmt.Errorf("run %s is %s on %s (%s, %s), not %s on main of %s", id, run.Path, run.HeadBranch, run.Event, run.Repository.FullName, releaseWorkflow, f.repo)
	}
	// The run's definition is main's: its head is a commit of main.
	if !fullSHA.MatchString(run.HeadSHA) {
		return run, win, fmt.Errorf("run %s has no head commit %q", id, run.HeadSHA)
	}
	if err := f.fetch("main"); err != nil {
		return run, win, err
	}
	if err := f.git.ensureCommit(run.HeadSHA); err != nil {
		return run, win, fmt.Errorf("run %s's head %s: %w", id, run.HeadSHA, err)
	}
	if on, err := f.git.isAncestor(run.HeadSHA, "refs/remotes/origin/main"); err != nil {
		return run, win, err
	} else if !on {
		return run, win, fmt.Errorf("run %s ran %s, which is not on main", id, run.HeadSHA)
	}
	jobs, err := f.gh.RunJobs(ctx, id)
	if err != nil {
		return run, win, fmt.Errorf("read run %s's jobs: %w", id, err)
	}
	// Every judgement below reads a job's attempt: a job the API lists
	// with none (a missing run_attempt decodes as 0) proves nothing.
	for _, j := range jobs {
		if j.RunAttempt < 1 {
			return run, win, fmt.Errorf("run %s lists its %s job with run_attempt %d: a job's attempt is what the intent is judged on, and the API gives none", id, j.Name, j.RunAttempt)
		}
	}
	win.jobs = jobs
	win.publishes = publishJobsAt(jobs, at)
	if len(win.publishes) == 0 {
		return run, win, fmt.Errorf("run %s has no publish job running at %s", id, at.Format(time.RFC3339))
	}
	return run, win, nil
}

// provenRun proves through the Actions API that rc was written by the run
// its Release-Run names, while that run's publish job ran, and that no other
// release commit on main or any release/vN line names the same run. It
// returns the run, its publish job and the intent the run recorded.
func (f *flow) provenRun(ctx context.Context, rc releaseCommit, msg string) (actionsRun, intent, error) {
	id, err := releaseRunOf(msg)
	if err != nil {
		return actionsRun{}, intent{}, err
	}
	at, err := f.writtenAt(rc.SHA)
	if err != nil {
		return actionsRun{}, intent{}, err
	}
	run, win, err := f.releaseRun(ctx, id, at)
	if err != nil {
		return run, intent{}, err
	}
	if err := f.runUsedOnce(ctx, id, rc.SHA); err != nil {
		return run, intent{}, err
	}
	in, err := f.recordedIntent(ctx, id, win, at)
	return run, in, err
}

// runUsedOnce refuses a run named by another release commit — a `chore:
// release v…` commit's Release-Run trailer — on main or any release/vN
// line: a run writes one release.
func (f *flow) runUsedOnce(ctx context.Context, id, sha string) error {
	lines, err := f.gh.MatchingRefs(ctx, "heads/release/v")
	if err != nil {
		return err
	}
	branches := []string{"main"}
	for _, l := range lines {
		if b := strings.TrimPrefix(l.Ref, "refs/heads/"); validBranch(b) == nil {
			branches = append(branches, b)
		}
	}
	var tips []string
	for _, b := range branches {
		if err := f.fetch(b); err != nil {
			return err
		}
		tips = append(tips, "refs/remotes/origin/"+b)
	}
	out, err := f.git.run(append([]string{"log", "--format=%H%x1f%B%x1e"}, tips...)...)
	if err != nil {
		return err
	}
	var others []string
	for _, entry := range strings.Split(out, "\x1e") {
		commit, msg, ok := strings.Cut(strings.TrimLeft(entry, "\n"), "\x1f")
		if !ok || commit == sha || !strings.HasPrefix(msg, "chore: release v") {
			continue
		}
		if named, err := releaseRunOf(strings.TrimRight(msg, "\n")); err == nil && named == id && !slices.Contains(others, commit) {
			others = append(others, commit)
		}
	}
	if len(others) > 0 {
		slices.Sort(others)
		return fmt.Errorf("run %s is named by the release commit %s too: a run writes one release", id, strings.Join(others, ", "))
	}
	return nil
}

// fetchTags makes the checkout's tags origin's, exactly: the last
// release is read from them.
func (f *flow) fetchTags() error {
	_, err := f.git.run("fetch", "--quiet", "--force", "--prune", "--no-tags", "origin", "+refs/tags/*:refs/tags/*")
	return err
}

// fetch brings origin's branch into refs/remotes/origin/<branch>.
func (f *flow) fetch(branch string) error {
	_, err := f.git.run("fetch", "--quiet", "--no-tags", "origin", "+refs/heads/"+branch+":refs/remotes/origin/"+branch)
	return err
}

// findRelease finds the release commit a pending marker on base stands for:
// the first-parent child of base on origin's branch, which the commit's
// compare-and-swap made it. found is false when that child is not the
// release commit — the attempt never landed. A child whose message says it
// is, but whose author, bump or provenance say otherwise, is an error: it is
// never adopted. A found child is proven whole (prove).
func (f *flow) findRelease(ctx context.Context, version, base, branch string) (rc releaseCommit, found bool, err error) {
	if err := f.fetch(branch); err != nil {
		return rc, false, err
	}
	tip := "refs/remotes/origin/" + branch
	if err := f.git.ensureCommit(base); err != nil {
		return rc, false, err
	}
	if on, err := f.git.isAncestor(base, tip); err != nil || !on {
		return rc, false, err
	}
	list, err := f.git.line("rev-list", "--first-parent", "--reverse", base+".."+tip)
	if err != nil {
		return rc, false, err
	}
	child, _, _ := strings.Cut(list, "\n")
	if child == "" {
		return rc, false, nil
	}
	parent, err := f.git.line("rev-parse", child+"^1")
	if err != nil {
		return rc, false, err
	}
	msg, err := f.git.run("log", "-1", "--format=%B", child)
	if err != nil {
		return rc, false, err
	}
	if parent != base || !releaseMessage(strings.TrimRight(msg, "\n"), version, base) {
		return rc, false, nil
	}
	parents, err := f.git.line("rev-list", "--parents", "-n", "1", child)
	if err != nil {
		return rc, false, err
	}
	if n := len(strings.Fields(parents)) - 1; n != 1 {
		return rc, false, fmt.Errorf("%s follows %s on %s with v%s's release message but has %d parents: a release commit has exactly one, and another parent carries a history no derivation checks: not adopted — an operator inspects it", child, base, branch, version, n)
	}
	rc = releaseCommit{SHA: child, Parent: base, Version: version, Branch: branch}
	if err := f.prove(ctx, &rc, msg, false); err != nil {
		return rc, false, err
	}
	return rc, true, nil
}

// prove holds a commit that says it is rc to everything a release is: its
// author, its bump, its provenance (signedBy), its run and the intent the
// run recorded, the version's admissibility, and its change, the one the
// intent's digest names, in the shape a release writes. onCut says the
// commit is read on its cut branch, where it waits for its signature: the line it lands on is then the one the intent recorded.
func (f *flow) prove(ctx context.Context, rc *releaseCommit, msg string, onCut bool) error {
	child, version, base := rc.SHA, rc.Version, rc.Parent
	if err := f.releaseAuthor(child, version); err != nil {
		return err
	}
	if err := f.bumped(*rc); err != nil {
		return err
	}
	var err error
	if rc.Signer, err = f.signedBy(ctx, *rc, onCut); err != nil {
		return err
	}
	run, in, err := f.provenRun(ctx, *rc, msg)
	rc.intent = in
	if err == nil && onCut {
		if !slices.Contains(linesOf(version), in.Branch) {
			return fmt.Errorf("%s says it is the release commit of v%s, but its run recorded a release of %q, which carries none: not adopted", child, version, in.Branch)
		}
		rc.Branch = in.Branch
	}
	if err != nil {
		// A run with no intent proves nothing: the recovery reconcile names
		// for it is only for a commit that is, byte for byte, the fresh
		// derivation of a successor of its base's release, in the shape a
		// release writes.
		if errors.Is(err, errNoIntent) && !onCut {
			if derr := f.derivedWithoutIntent(ctx, *rc, msg); errors.Is(derr, errDiffers) {
				return fmt.Errorf("%s says it is the release commit of v%s, but %v, and the commit is not the release that run could have written (%v): not adopted — an operator inspects it and never publishes it", child, version, err, derr)
			} else if derr != nil {
				return fmt.Errorf("%s says it is the release commit of v%s, but %v; whether it is the release that run could have written could not be checked (%v): the next reconcile retries", child, version, err, derr)
			}
		}
		if errors.Is(err, errNoIntent) && onCut {
			return fmt.Errorf("%s says it is the release commit of v%s, but its run is not proven: not adopted: %w — nobody can sign it any more: delete the branch %s, and the next release run cuts again", child, version, err, cutBranch(version))
		}
		return fmt.Errorf("%s says it is the release commit of v%s, but its run is not proven: not adopted: %w", child, version, err)
	}
	// Any writer with contents: write can create a marker and a signed bot
	// commit: the commit is adopted only when its change is exactly the
	// change the run derived and recorded, of a version admissible for that
	// run's event and input, in the shape a release writes (releaseShape).
	// The commit is held to the recorded digest, not re-derived: this
	// helper is main's of its own moment, and a change on main since the cut
	// to what derives — the floor registry's names, the aligner, the corpus
	// reader, the changelog header — would refuse the release the cut
	// derived (ADR-187, amended by #4402).
	if err := f.fetchTags(); err != nil {
		return err
	}
	if err := f.admissible(*rc, in); err != nil {
		return fmt.Errorf("%s: not adopted: %w", child, err)
	}
	carried, err := f.committedChange(base, child)
	if err != nil {
		return fmt.Errorf("not adopted: %w", err)
	}
	if err := intentMatches(in, *rc, run, carried); err != nil {
		return fmt.Errorf("%s is not what its run recorded: not adopted: %w", child, err)
	}
	if err := f.releaseShape(base, version, carried); errors.Is(err, errShapeUnread) {
		return fmt.Errorf("%s could not be checked against the shape a release writes: not adopted: %w", child, err)
	} else if err != nil {
		return fmt.Errorf("%s is not a release's change: not adopted: %w", child, err)
	}
	return nil
}

// errDiffers marks a commit checked and found not to be the release its
// run, which recorded no intent, could have written.
var errDiffers = errors.New("not the release its run could have written")

// derivedWithoutIntent checks a release commit whose run recorded no
// intent against everything that needs none. The run must show the loss
// the recovery is for — a publish job running when the commit was written
// that concluded failure, or whose commit a key of main's signed since, which
// takes the intent, then a later attempt of the run (a "Re-run all
// jobs" deletes the earlier attempts' artifacts): a publish job that
// skipped green, or still runs, records no intent by design. The version
// must be the base's release's patch or minor successor, or its major only
// for a dispatch main's major hold releases; the base must carry commits
// since that release; the section must be the plugin's, the commit's
// change the fresh derivation, and that change in the shape a release
// writes (releaseShape). A refusal wraps errDiffers; any other error is a
// check that could not run.
func (f *flow) derivedWithoutIntent(ctx context.Context, rc releaseCommit, msg string) error {
	id, err := releaseRunOf(msg)
	if err != nil {
		return err
	}
	at, err := f.writtenAt(rc.SHA)
	if err != nil {
		return err
	}
	run, win, err := f.releaseRun(ctx, id, at)
	if err != nil {
		return err
	}
	lost := slices.ContainsFunc(win.publishes, func(p actionsJob) bool {
		// Whoever signed a landed commit, the sign job or the operator, proved
		// its cut by the intent first: the intent was there, whatever the jobs
		// of the run that recorded it concluded.
		return (rc.Signer != "" || p.Status == "completed" && p.Conclusion == "failure") &&
			slices.ContainsFunc(win.jobs, func(j actionsJob) bool { return j.RunAttempt > p.RunAttempt })
	})
	if !lost {
		return fmt.Errorf("%w: run %s shows no lost intent — no publish job running when the commit was written failed, or wrote a commit a key of main's signed since, and was followed by a later attempt", errDiffers, id)
	}
	if err := f.fetchTags(); err != nil {
		return err
	}
	current, carrier, err := f.releasedAt(rc.Parent, true)
	if err != nil {
		return err
	}
	switch rc.Version {
	case bump(current, "patch"), bump(current, "minor"):
	case bump(current, "major"):
		if run.Event != "workflow_dispatch" {
			return fmt.Errorf("%w: v%s is a major, which a %s run never cuts", errDiffers, rc.Version, run.Event)
		}
		if v, err := f.hold(run.Event, rc.Branch, rc.Version, current, ""); err != nil || v != "release" {
			return fmt.Errorf("%w: main's major hold does not release v%s as a dispatch (%q, %v)", errDiffers, rc.Version, v, err)
		}
	default:
		return fmt.Errorf("%w: v%s succeeds no level of v%s", errDiffers, rc.Version, current)
	}
	if since, err := f.git.line("rev-list", "--count", carrier+"^{commit}.."+rc.Parent); err != nil {
		return err
	} else if since == "0" {
		return fmt.Errorf("%w: %s carries nothing since v%s", errDiffers, rc.Parent, current)
	}
	// The commit's change, read once: a change no release writes is a
	// verdict, a read that failed is none.
	carried, err := f.committedChange(rc.Parent, rc.SHA)
	var refused notInPlace
	if errors.As(err, &refused) {
		return fmt.Errorf("%w: %v", errDiffers, err)
	} else if err != nil {
		return err
	}
	newer, ok := carried["CHANGELOG.md"]
	if !ok {
		return fmt.Errorf("%w: %s does not change CHANGELOG.md, which a release does", errDiffers, rc.SHA)
	}
	older, err := f.git.show(rc.Parent, "CHANGELOG.md")
	if err != nil {
		return err
	}
	section, err := sectionFrom(newer, older, f.header, rc.Version)
	if err != nil {
		return fmt.Errorf("%w: %v", errDiffers, err)
	}
	derived, err := f.derive(rc.Parent, rc.Branch, rc.Version, section)
	if err != nil {
		return err
	}
	if err := sameChange(rc.SHA, carried, derived); err != nil {
		return err
	}
	// The derivation is main's of this moment, and its run's cut judged its
	// own by the shape before recording anything (decide): a change outside
	// that shape is none the run could have written, whatever derives now.
	if err := f.releaseShape(rc.Parent, rc.Version, carried); errors.Is(err, errShapeUnread) {
		return err
	} else if err != nil {
		return fmt.Errorf("%w: %v", errDiffers, err)
	}
	return nil
}

// bumped checks the release commit moves package.json from another version
// to its own.
func (f *flow) bumped(rc releaseCommit) error {
	versions := map[string]string{}
	for _, rev := range []string{rc.SHA, rc.Parent} {
		src, err := f.git.show(rev, "package.json")
		if err != nil {
			return err
		}
		v, err := packageVersion(src)
		if err != nil {
			v = "(" + err.Error() + ")"
		}
		versions[rev] = v
	}
	if versions[rc.SHA] != rc.Version || versions[rc.Parent] == rc.Version {
		return fmt.Errorf("%s says it releases v%s, but package.json is %s there and %s at its parent", rc.SHA, rc.Version, versions[rc.SHA], versions[rc.Parent])
	}
	return nil
}

// collect hands the cut release-it made in the prepare job's working tree
// over to the publish job: its CHANGELOG.md — read for the new section's
// text — the version release-it wrote, and the version it recommends with
// no increment (recommended, "" when nothing bumps). Nothing here is
// trusted: the publish job accepts the version only within its bounds and
// derives the release itself.
func (f *flow) collect(out, recommended string, stdout io.Writer) error {
	if recommended != "" && !releaseVersion.MatchString(recommended) {
		return fmt.Errorf("release-it recommends %q, no release version X.Y.Z", recommended)
	}
	src, err := os.ReadFile(filepath.Join(f.git.dir, "package.json"))
	if err != nil {
		return err
	}
	version, err := packageVersion(src)
	if err != nil {
		return err
	}
	changelog, err := os.ReadFile(filepath.Join(f.git.dir, "CHANGELOG.md"))
	if err != nil {
		return err
	}
	if err := os.MkdirAll(out, 0o755); err != nil {
		return err
	}
	for name, content := range map[string][]byte{"CHANGELOG.md": changelog, "version": []byte(version + "\n"), "recommended": []byte(recommended + "\n")} {
		if err := os.WriteFile(filepath.Join(out, name), content, 0o644); err != nil {
			return err
		}
	}
	fmt.Fprintf(stdout, "version=%s\n", version)
	return nil
}

func validBranch(b string) error {
	if b == "main" || regexp.MustCompile(`^release/v[1-9][0-9]{0,3}$`).MatchString(b) {
		return nil
	}
	return fmt.Errorf("branch %q: a release lands on main or on a release/vN line", b)
}

// handedOver reads one line the prepare job handed over.
func handedOver(dir, name string) (string, error) {
	b, err := readArtifactFile(dir, name, 64)
	if err != nil {
		return "", err
	}
	v, ok := strings.CutSuffix(string(b), "\n")
	if !ok || strings.ContainsAny(v, "\r\n") {
		return "", fmt.Errorf("the handed-over %s is not one line", name)
	}
	return v, nil
}

// publish writes a release: it decides again exactly what the intent step
// decided — the plan of the gate's base, release-it's proposal within its
// bounds, the section, the derivation — and requires that intent, byte for
// byte, both in the file the intent step wrote and as the release-intent
// artifact this run's publish job uploaded. Then it writes the pending
// marker and the release commit, on a cut branch of its own (cutBranch), and
// stops: GitHub signs that commit, which no other forge can verify, so the
// sign job signs the commit that lands and its tag, and writes every later
// stage (sign); without its key, the operator does (land). A branch that moved since the gate, a hold, or nothing to
// release ends the run green with a notice.
func (f *flow) publish(ctx context.Context, dir, branch, event, input, proven, base, intentPath string) error {
	want, files, skip, err := f.decide(ctx, dir, branch, event, input, proven, base)
	if err != nil {
		return err
	}
	if skip != "" {
		f.say("::notice::No release: %s", skip)
		return nil
	}
	if f.committer == nil {
		return errors.New("publish writes the release commit with the release app's installation token (RELEASE_COMMIT_TOKEN), and none was given: refusing to write anything")
	}
	written, err := os.ReadFile(intentPath)
	if err != nil {
		return fmt.Errorf("read the intent step's decision: %w", err)
	}
	if !bytes.Equal(written, want.encode()) {
		return fmt.Errorf("the intent step decided %s, publish decides %s: refusing to write", written, want.encode())
	}
	now := time.Now()
	run, win, err := f.releaseRun(ctx, f.runID, now)
	if err != nil {
		return fmt.Errorf("this run's publish job: %w", err)
	}
	if run.Event != event {
		return fmt.Errorf("publish judges a %s, but run %s is a %s: refusing to write", event, f.runID, run.Event)
	}
	if err := f.runUsedOnce(ctx, f.runID, ""); err != nil {
		return err
	}
	recorded, err := f.recordedIntent(ctx, f.runID, win, now)
	if err != nil {
		return fmt.Errorf("the release is written only once its intent is recorded in this run: %w", err)
	}
	if recorded != want {
		return fmt.Errorf("this run recorded the intent %+v, publish decides %+v: refusing to write", recorded, want)
	}
	version := want.Version
	tag := "v" + version
	for _, ref := range []string{"tags/" + tag, doneRef(version), pendingRef(version), retractedRef(version), "heads/" + cutBranch(version)} {
		if _, found, err := f.gh.Ref(ctx, ref); err != nil {
			return err
		} else if found {
			return fmt.Errorf("refs/%s already exists: v%s was cut or is being cut — reconcile finishes a pending one, a done or tagged one is never cut again", ref, version)
		}
		// A ref below the name, as a directory, would make the name
		// uncreatable after the commit: refused before anything is written.
		if under, err := f.gh.MatchingRefs(ctx, ref+"/"); err != nil {
			return err
		} else if len(under) > 0 {
			return fmt.Errorf("%s exists below refs/%s: the name cannot be created — an operator deletes it, then releases again", under[0].Ref, ref)
		}
	}
	if err := f.gh.CreateRef(ctx, "refs/"+pendingRef(version), want.Base); err != nil {
		return fmt.Errorf("create the pending marker refs/%s: %w", pendingRef(version), err)
	}
	cut := cutBranch(version)
	if err := f.gh.CreateRef(ctx, "refs/heads/"+cut, want.Base); err != nil {
		return fmt.Errorf("create the cut branch %s: %w — the pending marker stays, and the next run's reconcile deletes both", cut, err)
	}
	var in commitInput
	in.Branch.RepositoryNameWithOwner = f.repo
	in.Branch.BranchName = cut
	in.ExpectedHeadOid = want.Base
	in.Message.Headline, in.Message.Body = cutMessage(version, want.Base, f.runID)
	in.FileChanges.Additions = []fileAddition{}
	in.FileChanges.Deletions = []fileDeletion{}
	for _, rel := range slices.Sorted(maps.Keys(files)) {
		in.FileChanges.Additions = append(in.FileChanges.Additions, fileAddition{Path: rel, Contents: base64.StdEncoding.EncodeToString(files[rel])})
	}
	sha, err := f.committer.CreateCommitOnBranch(ctx, in)
	var ge *graphqlError
	var he *httpError
	var rc releaseCommit
	switch {
	case err == nil:
		rc = releaseCommit{SHA: sha, Parent: want.Base, Version: version, Branch: branch}
		if err := f.git.ensureCommit(sha); err != nil {
			return err
		}
		// The commit just written carries the identity every later reader
		// adopts: a release written under another one stops here, pending,
		// rather than wait for a landing that refuses it.
		if err := f.releaseAuthor(sha, version); err != nil {
			return fmt.Errorf("%w — the pending marker stays; an operator inspects it", err)
		}
	case !ambiguous(err) && (errors.As(err, &ge) && strings.Contains(err.Error(), casRefused) ||
		errors.As(err, &he) && he.Status >= 400 && he.Status < 500):
		// An ambiguous answer — data with errors, a timeout's null — is
		// never read as a refusal, even when it quotes the
		// compare-and-swap: it falls to the adoption below.
		// GitHub decided and wrote nothing, so the branch and the marker go
		// too.
		if derr := f.dropCut(ctx, version); derr != nil {
			return fmt.Errorf("createCommitOnBranch refused v%s (%v), and dropping its cut failed: %w — reconcile drops it", version, err, derr)
		}
		if ge != nil {
			return fmt.Errorf("%s moved from %s, where this run created it: the compare-and-swap refused the release commit and nothing was written — the next release run cuts again (%w)", cut, want.Base, err)
		}
		return fmt.Errorf("createCommitOnBranch refused the release commit of %s on %s: %w", tag, cut, err)
	default:
		// No answer, a server error, a GraphQL error other than the
		// compare-and-swap's (a timeout answers `data: null` with an
		// error): the write may have landed. Look, never drop the marker.
		f.say("::warning::the release commit's answer is not a decision (%v): reading %s to learn whether it was written", err, cut)
		var found bool
		rc, found, err = f.findCut(ctx, version, want.Base)
		if err != nil {
			return err
		}
		if !found {
			return fmt.Errorf("the release commit of %s is not on %s after an undecided answer; the pending marker stays and the next run's reconcile judges it", tag, cut)
		}
		f.say("the write landed: %s is the release commit", rc.SHA)
	}
	f.say("::notice::%s is cut as %s on %s and waits for its signature, the sign job's or the operator's ("+landingCut+"), which lands it on %s while %s is still at %s. To read it as a pull request, open https://github.com/%s/compare/%s...%s?expand=1 — never merge it with GitHub's button", tag, rc.SHA, cut, branch, branch, want.Base, f.repo, branch, cut)
	return nil
}

// complete writes every stage after the commit, drops the cut branch, then
// writes the done marker: whatever stops before it leaves the pending marker
// for the next run.
func (f *flow) complete(ctx context.Context, rc releaseCommit) error {
	if err := f.tagRelease(ctx, rc); err != nil {
		return err
	}
	if err := f.publishRelease(ctx, rc); err != nil {
		return err
	}
	if err := f.dispatch(ctx, rc); err != nil {
		return err
	}
	if err := f.retireCut(ctx, rc); err != nil {
		return err
	}
	return f.finish(ctx, rc)
}

// finish records the release done and drops its pending marker.
func (f *flow) finish(ctx context.Context, rc releaseCommit) error {
	tag, found, err := f.gh.Ref(ctx, "tags/"+rc.tag())
	if err != nil || !found || tag.Type != "tag" {
		return fmt.Errorf("read %s's tag object before recording it done: found=%v %s, %v", rc.tag(), found, tag.Type, err)
	}
	if err := f.gh.CreateRef(ctx, "refs/"+doneRef(rc.Version), tag.SHA); err != nil {
		obj, found, rerr := f.gh.Ref(ctx, doneRef(rc.Version))
		if rerr != nil || !found || obj.SHA != tag.SHA {
			return fmt.Errorf("create refs/%s: %v (read back: found=%v %s, %v)", doneRef(rc.Version), err, found, obj.SHA, rerr)
		}
	}
	if err := f.dropRef(ctx, pendingRef(rc.Version)); err != nil {
		return err
	}
	f.say("v%s is done: refs/%s -> its tag object %s on %s", rc.Version, doneRef(rc.Version), tag.SHA, rc.SHA)
	return nil
}

// dropRef deletes a ref; one another run deleted first is dropped too, by
// GitHub's own words for it: a read may still answer a ref just deleted. GitHub
// answers 422 as well for one a ruleset keeps, and 404 to a token that may not
// write, so the ref itself says which it was.
func (f *flow) dropRef(ctx context.Context, ref string) error {
	err := f.gh.DeleteRef(ctx, ref)
	var he *httpError
	if err == nil || (errors.As(err, &he) && he.Status == http.StatusUnprocessableEntity && strings.Contains(he.Body, "Reference does not exist")) {
		return nil
	}
	if statusIs(err, http.StatusUnprocessableEntity) || statusIs(err, http.StatusNotFound) {
		if _, found, rerr := f.gh.Ref(ctx, ref); rerr == nil && !found {
			return nil
		}
	}
	return fmt.Errorf("delete refs/%s: %w", ref, err)
}

// ownTag reads refs/tags/<tag> and reports whether it exists and is this
// program's annotated tag of rc; any other tag of that name is an error.
func (f *flow) ownTag(ctx context.Context, rc releaseCommit) (bool, error) {
	obj, found, err := f.gh.Ref(ctx, "tags/"+rc.tag())
	if err != nil || !found {
		return false, err
	}
	if obj.Type != "tag" {
		return false, fmt.Errorf("%s exists as a %s, not an annotated tag: not this program's tag (the daily cap reads an annotated tag's date)", rc.tag(), obj.Type)
	}
	to, err := f.gh.TagObject(ctx, obj.SHA)
	if err != nil {
		return false, err
	}
	if to.Object.SHA != rc.SHA {
		return false, fmt.Errorf("%s points at %s, not at the release commit %s", rc.tag(), to.Object.SHA, rc.SHA)
	}
	if !slices.ContainsFunc(trailerLines(withoutSignature(to.Message)), isFlowTrailer) {
		return false, fmt.Errorf("%s is not this program's tag (its message has none of the Release-Flow lines %q)", rc.tag(), flowTrailers)
	}
	if rc.Signer != "" && !to.Verification.Verified {
		return false, fmt.Errorf("%s tags %s, which is signed by a key of main's, but GitHub does not verify the tag's own signature (%s): an operator deletes the tag, then signs it again ("+landingCut+")", rc.tag(), rc.SHA, to.Verification.Reason)
	}
	return true, nil
}

// signatureBlock is a signature GitHub may append to a tag's message.
var signatureBlock = regexp.MustCompile(`(?s)\n?-----BEGIN (?:PGP|SSH) SIGNATURE-----.*\z`)

// withoutSignature is a tag message without the trailing signature block.
func withoutSignature(msg string) string {
	return signatureBlock.ReplaceAllString(msg, "")
}

// errTagNeedsApp is a release commit GitHub signed on main whose tag is
// still to write, in a run that holds no release app token: reconcile leaves
// the tag, and every stage after it, to the reconcile-tag job, which mints
// that token (#4427).
var errTagNeedsApp = errors.New("the tag is written with the release app's token, and this run holds none")

// tagRelease creates the annotated tag object of rc and refs/tags/vX on it,
// unless this program's tag is already there. A commit a key of main's signed
// lands with its tag: a missing one is the operator's alone to sign (pushTag),
// the sign job included, and an error naming his command elsewhere. For a
// commit GitHub signed, the ref is created with the release app's token (the
// committer); the tag object is no ref, and the job token writes it.
func (f *flow) tagRelease(ctx context.Context, rc releaseCommit) error {
	if ok, err := f.ownTag(ctx, rc); err != nil {
		return err
	} else if ok {
		f.say("%s already tags %s", rc.tag(), rc.SHA)
		return nil
	}
	if f.operator != nil && !f.operator.ci {
		return f.pushTag(ctx, rc)
	}
	if rc.Signer != "" {
		return fmt.Errorf("%s has no tag, and its commit %s is signed by a key of main's: no run writes an unsigned tag on it — the operator signs it ("+landingCut+")", rc.tag(), rc.SHA)
	}
	if f.committer == nil {
		return fmt.Errorf("create refs/tags/%s: %w", rc.tag(), errTagNeedsApp)
	}
	who := tagger{Name: botAuthor, Email: "41898282+github-actions[bot]@users.noreply.github.com", Date: f.now().UTC().Format(time.RFC3339)}
	obj, err := f.gh.CreateTagObject(ctx, rc.tag(), tagMessage(rc.Version), rc.SHA, who)
	if err != nil {
		return fmt.Errorf("create the tag object of %s: %w", rc.tag(), err)
	}
	err = f.committer.CreateRef(ctx, "refs/tags/"+rc.tag(), obj)
	if err == nil {
		f.say("tagged %s as %s (tag object %s)", rc.SHA, rc.tag(), obj)
		return nil
	}
	if !statusIs(err, http.StatusUnprocessableEntity) && !ambiguous(err) {
		return fmt.Errorf("create refs/tags/%s: %w", rc.tag(), err)
	}
	// The ref exists — a lost answer of this very call, or a tag somebody
	// else created: only this program's tag of rc is accepted.
	ok, verr := f.ownTag(ctx, rc)
	if verr != nil {
		return fmt.Errorf("create refs/tags/%s: %v; reading it back: %w", rc.tag(), err, verr)
	}
	if !ok {
		return fmt.Errorf("create refs/tags/%s: %w (and the tag does not exist)", rc.tag(), err)
	}
	f.say("%s exists and tags %s (the create's answer was %v)", rc.tag(), rc.SHA, err)
	return nil
}

// latest asks main's copy of the release-line predicate whether version is
// the repository's latest release, over origin's release tags as they are.
func (f *flow) latest(ctx context.Context, version string) (string, error) {
	refs, err := f.gh.MatchingRefs(ctx, "tags/v")
	if err != nil {
		return "", err
	}
	var tags []string
	for _, r := range refs {
		if name := strings.TrimPrefix(r.Ref, "refs/tags/v"); releaseVersion.MatchString(name) {
			tags = append(tags, r.Ref)
		}
	}
	var stdout, stderr bytes.Buffer
	cmd := exec.Command("bash", f.latestScript) // #nosec G204 -- the predicate's path is the workflow's
	cmd.Env = append(os.Environ(), "VERSION="+version)
	cmd.Stdin = strings.NewReader(strings.Join(tags, "\n") + "\n")
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("%s: %w: %s", f.latestScript, err, strings.TrimSpace(stderr.String()))
	}
	f.say("%s", strings.TrimSpace(stderr.String()))
	switch strings.TrimSpace(stdout.String()) {
	case "latest=true":
		return "true", nil
	case "latest=false":
		return "false", nil
	}
	return "", fmt.Errorf("%s answered %q, want latest=true or latest=false", f.latestScript, strings.TrimSpace(stdout.String()))
}

// publishRelease creates rc's GitHub Release, or edits the one that exists
// (a draft included): the body is the section the release commit added to
// CHANGELOG.md cut to the Release body's bound (releaseBodyAt, which
// `releaseflow notes` prints too), written on the create or into a Release
// that has none, and make_latest is the predicate's answer on every create
// and every edit.
func (f *flow) publishRelease(ctx context.Context, rc releaseCommit) error {
	if ok, err := f.ownTag(ctx, rc); err != nil {
		return err
	} else if !ok {
		return fmt.Errorf("%s does not exist: the Release is published on the tag, after it", rc.tag())
	}
	notes, err := f.releaseBodyAt(rc.SHA, rc.Parent, rc.Version)
	if err != nil {
		return err
	}
	makeLatest, err := f.latest(ctx, rc.Version)
	if err != nil {
		return err
	}
	want := releaseWrite{TagName: rc.tag(), Name: rc.tag(), Body: notes, MakeLatest: makeLatest}
	rel, found, err := f.gh.ReleaseByTag(ctx, rc.tag())
	if err != nil {
		return err
	}
	if !found {
		created, err := f.gh.CreateRelease(ctx, want)
		if err == nil {
			f.say("published the Release of %s (make_latest=%s): %s", rc.tag(), makeLatest, created.HTMLURL)
			return nil
		}
		if !statusIs(err, http.StatusUnprocessableEntity) && !ambiguous(err) {
			return fmt.Errorf("create the Release of %s: %w", rc.tag(), err)
		}
		var rerr error
		rel, found, rerr = f.gh.ReleaseByTag(ctx, rc.tag())
		if rerr != nil || !found {
			return fmt.Errorf("create the Release of %s: %w (read back: found=%v, %v)", rc.tag(), err, found, rerr)
		}
		f.say("the Release of %s exists (the create's answer was %v): editing it", rc.tag(), err)
	}
	edit := releaseEdit{Name: want.Name, MakeLatest: makeLatest}
	if rel.Body == "" {
		// Created by an asset upload before this stage ran: it gets its
		// body. A body already written — this program's, or an operator's
		// hand edit (the 8.0.0 migration summary) — is left as is.
		edit.Body = &notes
	}
	if _, err := f.gh.UpdateRelease(ctx, rel.ID, edit); err != nil {
		return fmt.Errorf("edit the Release of %s: %w", rc.tag(), err)
	}
	f.say("the Release of %s is published (make_latest=%s, body written: %v, was a draft: %v)", rc.tag(), makeLatest, edit.Body != nil, rel.Draft)
	return nil
}

// releaseBodyAt is the Release body of version, released by sha over
// parent: the section sha added to CHANGELOG.md (releaseNotes), cut to the
// Release body's bound (releaseBody). publishRelease writes it, and
// `releaseflow notes` prints it for an operator's hand-made Release.
func (f *flow) releaseBodyAt(sha, parent, version string) (string, error) {
	newer, err := f.git.show(sha, "CHANGELOG.md")
	if err != nil {
		return "", err
	}
	older, err := f.git.show(parent, "CHANGELOG.md")
	if err != nil {
		return "", err
	}
	section, err := releaseNotes(newer, older, version)
	if err != nil {
		return "", fmt.Errorf("CHANGELOG.md at %s: %w", sha, err)
	}
	return releaseBody(section, "v"+version, f.repo), nil
}

// notes prints the Release body of the tag vX.Y.Z from the checkout, for an
// operator who creates its Release by hand: the same body publishRelease
// writes.
func (f *flow) notes(version string, stdout io.Writer) error {
	if !releaseVersion.MatchString(version) {
		return fmt.Errorf("notes: %q is no release version X.Y.Z", version)
	}
	sha, err := f.git.line("rev-parse", "--verify", "refs/tags/v"+version+"^{commit}")
	if err != nil {
		return fmt.Errorf("notes: the checkout has no tag v%s: %w", version, err)
	}
	parent, err := f.git.line("rev-parse", "--verify", sha+"^1")
	if err != nil {
		return err
	}
	body, err := f.releaseBodyAt(sha, parent, version)
	if err != nil {
		return err
	}
	_, err = io.WriteString(stdout, body)
	return err
}

// target is one workflow dispatch a release owes.
type target struct {
	Workflow string
	Ref      string
	// DispatchInputs are the workflow_dispatch inputs the dispatch sends.
	DispatchInputs map[string]string
	// Branch is true for a dispatch on the released branch, which
	// reproduces the push of the release commit: it is moot once the
	// branch moved past it.
	Branch bool
}

func (t target) String() string { return t.Workflow + "@" + t.Ref }

// workflowsAt reads every workflow of the tree at rev with its triggers.
func (f *flow) workflowsAt(rev string) (map[string]triggers, map[string]string, error) {
	paths, err := f.git.lsTree(rev, workflowsDir)
	if err != nil {
		return nil, nil, err
	}
	trig, texts := map[string]triggers{}, map[string]string{}
	for _, p := range paths {
		if ext := path.Ext(p); ext != ".yml" && ext != ".yaml" {
			continue
		}
		src, err := f.git.show(rev, p)
		if err != nil {
			return nil, nil, err
		}
		t, err := parseTriggers(src)
		if err != nil {
			return nil, nil, fmt.Errorf("%s at %s: %w", p, rev, err)
		}
		name := path.Base(p)
		trig[name], texts[name] = t, string(src)
	}
	return trig, texts, nil
}

// targets is every dispatch a release owes: each workflow at the release
// commit that the tag's push would start, at the tag, and each that the
// release commit's push onto branch would start, on branch — trivy aside.
// A branch dispatch carries the commit as each input the workflow declares:
// source_sha, which the run builds exactly, and release_sha, which the
// run's tip must contain. changed nil means unknown: every workflow the
// branch's pushes start counts (compat).
func targets(trig map[string]triggers, tag, branch string, sha string, changed []string) ([]target, error) {
	var out []target
	for _, name := range slices.Sorted(maps.Keys(trig)) {
		t := trig[name]
		if t.Push == nil {
			continue
		}
		forTag, err := t.Push.startsForTag(tag)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		filter := *t.Push
		if changed == nil {
			// No diff yet: a path-filtered workflow counts when its branch
			// filter alone would start it.
			filter.Paths, filter.PathsIgnore = nil, nil
		}
		forBranch, err := filter.startsForBranch(branch, changed)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		if (forTag || forBranch) && excludedTargets[name] != "" {
			continue
		}
		if forTag {
			out = append(out, target{Workflow: name, Ref: tag})
		}
		if forBranch {
			tg := target{Workflow: name, Ref: branch, Branch: true}
			for _, in := range []string{exactInput, containedInput} {
				if t.DispatchInputs[in] {
					if tg.DispatchInputs == nil {
						tg.DispatchInputs = map[string]string{}
					}
					tg.DispatchInputs[in] = sha
				}
			}
			out = append(out, tg)
		}
	}
	return out, nil
}

// dispatchable refuses targets whose definition at the release cannot run
// under the job token: no workflow_dispatch trigger (a dispatch is the only
// event a GITHUB_TOKEN write starts), or a token-bureau step.
func dispatchable(ts []target, trig map[string]triggers, texts map[string]string, where string) error {
	var problems []string
	for _, t := range ts {
		if !trig[t.Workflow].Dispatch {
			problems = append(problems, fmt.Sprintf("%s has no workflow_dispatch trigger", t.Workflow))
		}
		if tokenBureauStep.MatchString(texts[t.Workflow]) {
			problems = append(problems, fmt.Sprintf("%s still calls token-bureau", t.Workflow))
		}
	}
	if len(problems) > 0 {
		slices.Sort(problems)
		problems = slices.Compact(problems)
		return fmt.Errorf("%s cannot be released under the job token: %s — backport the ADR-187 release workflows first (docs/agents/workflow/release-line.md)", where, strings.Join(problems, "; "))
	}
	return nil
}

// The branch dispatch inputs a workflow declares to say what it builds.
const (
	// exactInput is the release commit the run builds, and nothing else.
	exactInput = "source_sha"
	// containedInput is the release commit the run's tip must contain: the
	// run builds the branch's tip, which carries the release however far the
	// branch moved.
	containedInput = "release_sha"
)

// dispatch starts every workflow rc's pushes used to start. It runs while
// the release is pending only, so the run listings it reads to skip a target
// already dispatched are never consulted once the release is done. A branch
// target is a signal about the release commit — it builds it (exactInput)
// or tests it (no input) — and is skipped once the branch moved past it,
// since a dispatch would run another commit; only a target that declares
// containedInput builds the tip however far the branch moved
// (dispatchContained). Every target is tried; the error lists those that
// failed, which the next run's reconcile dispatches.
func (f *flow) dispatch(ctx context.Context, rc releaseCommit) error {
	if ok, err := f.ownTag(ctx, rc); err != nil {
		return fmt.Errorf("refusing to dispatch for %s: %w", rc.tag(), err)
	} else if !ok {
		return fmt.Errorf("%s does not exist: the tag's workflows are dispatched at it, after it", rc.tag())
	}
	trig, texts, err := f.workflowsAt(rc.SHA)
	if err != nil {
		return err
	}
	changed, err := f.git.changedPaths(rc.Parent, rc.SHA)
	if err != nil {
		return err
	}
	ts, err := targets(trig, rc.tag(), rc.Branch, rc.SHA, changed)
	if err != nil {
		return err
	}
	if err := dispatchable(ts, trig, texts, rc.tag()); err != nil {
		return err
	}
	var failed []string
	var branchHead string
	for _, t := range ts {
		if t.Branch && t.DispatchInputs[containedInput] != "" {
			if err := f.dispatchContained(ctx, rc, t); err != nil {
				failed = append(failed, fmt.Sprintf("%s (%v)", t, err))
			}
			continue
		}
		runs, err := f.gh.DispatchedRuns(ctx, t.Workflow, rc.SHA)
		if err != nil {
			failed = append(failed, fmt.Sprintf("%s (listing its runs: %v)", t, err))
			continue
		}
		if i := slices.IndexFunc(runs, func(r workflowRun) bool { return r.HeadSHA == rc.SHA && r.HeadBranch == t.Ref }); i >= 0 {
			f.say("%s is already dispatched on %s: %s", t, rc.SHA, runs[i].HTMLURL)
			continue
		}
		if t.Branch {
			if branchHead == "" {
				obj, found, err := f.gh.Ref(ctx, "heads/"+rc.Branch)
				if err != nil || !found {
					failed = append(failed, fmt.Sprintf("%s (reading %s's head: found=%v, %v)", t, rc.Branch, found, err))
					continue
				}
				branchHead = obj.SHA
			}
			if branchHead != rc.SHA {
				f.say("::notice::%s not dispatched: it runs on the release commit %s, and %s moved to %s past it", t, rc.SHA, rc.Branch, branchHead)
				continue
			}
		}
		if err := f.gh.Dispatch(ctx, t.Workflow, t.Ref, t.DispatchInputs); err != nil {
			failed = append(failed, fmt.Sprintf("%s (%v)", t, err))
			continue
		}
		f.say("dispatched %s", t)
	}
	if len(failed) > 0 {
		return fmt.Errorf("%d of %d dispatches for %s failed, the next release run retries them: %s", len(failed), len(ts), rc.tag(), strings.Join(failed, "; "))
	}
	return nil
}

// dispatchContained dispatches t, a branch target that builds the branch's
// tip, which must contain rc (containedInput), unless a dispatched run of it
// already holds the release: a workflow_dispatch run on rc's branch, created
// no earlier than rc (clock skew allowed), whose head is rc or descends from
// it, and queued, in progress or concluded success. Matching on the head
// commit alone would miss every run on a tip past rc, and each reconcile
// would dispatch again. A dispatch runs the tip's definition, so the inputs
// sent are those the tip's workflow declares; a tip whose workflow takes no
// dispatch is skipped with a notice, and a tip that does not contain rc is
// an error.
func (f *flow) dispatchContained(ctx context.Context, rc releaseCommit, t target) error {
	at, err := f.writtenAt(rc.SHA)
	if err != nil {
		return err
	}
	since := at.Add(-runClockSkew)
	runs, err := f.gh.BranchDispatchedRuns(ctx, t.Workflow, rc.Branch, since)
	if err != nil {
		return fmt.Errorf("listing its runs: %w", err)
	}
	for _, r := range runs {
		// A cancelled or failed run built nothing: only a run queued, in
		// progress or concluded success holds the release.
		if r.HeadBranch != rc.Branch || r.CreatedAt == nil || r.CreatedAt.Before(since) || !fullSHA.MatchString(r.HeadSHA) || (r.Status == "completed" && r.Conclusion != "success") {
			continue
		}
		// A head this checkout cannot fetch (a branch rewritten since) holds
		// nothing it can prove: the run is passed over.
		if err := f.git.ensureCommit(r.HeadSHA); err != nil {
			f.say("::notice::%s: run %s's head %s cannot be fetched (%v): passed over", t, r.HTMLURL, r.HeadSHA, err)
			continue
		}
		if holds, err := f.git.isAncestor(rc.SHA, r.HeadSHA); err != nil {
			return err
		} else if holds {
			f.say("%s is already dispatched on %s, which holds %s: %s", t, r.HeadSHA, rc.SHA, r.HTMLURL)
			return nil
		}
	}
	obj, found, err := f.gh.Ref(ctx, "heads/"+rc.Branch)
	if err != nil || !found {
		return fmt.Errorf("reading %s's head: found=%v, %v", rc.Branch, found, err)
	}
	head := obj.SHA
	if err := f.git.ensureCommit(head); err != nil {
		return fmt.Errorf("%s's head: %w", rc.Branch, err)
	}
	// A tip without the release commit is a rewritten branch: an error, so
	// the release stays pending and the next reconcile judges it again,
	// rather than finish with a site that never shows it.
	if holds, err := f.git.isAncestor(rc.SHA, head); err != nil {
		return err
	} else if !holds {
		return fmt.Errorf("%s is at %s, which does not contain the release commit %s", rc.Branch, head, rc.SHA)
	}
	inputs := t.DispatchInputs
	if head != rc.SHA {
		trig, _, err := f.workflowsAt(head)
		if err != nil {
			return err
		}
		tip, ok := trig[t.Workflow]
		if !ok || !tip.Dispatch {
			f.say("::notice::%s not dispatched: at %s's tip %s it takes no workflow_dispatch", t, rc.Branch, head)
			return nil
		}
		for _, in := range slices.Sorted(maps.Keys(tip.DispatchRequired)) {
			if _, sent := t.DispatchInputs[in]; !sent {
				f.say("::notice::%s not dispatched: at %s's tip %s it requires the input %s, which the release does not know", t, rc.Branch, head, in)
				return nil
			}
		}
		inputs = map[string]string{}
		for k, v := range t.DispatchInputs {
			if tip.DispatchInputs[k] {
				inputs[k] = v
			}
		}
	}
	if err := f.gh.Dispatch(ctx, t.Workflow, t.Ref, inputs); err != nil {
		return err
	}
	f.say("dispatched %s at %s, which holds %s", t, head, rc.SHA)
	return nil
}

// noIntentRecovery is the refusal of a pending release whose run carries no
// intent but whose commit is the fresh derivation (derivedWithoutIntent),
// naming the operator's recovery by how far the release got. Before its
// tag, the release commit is undone: delete the pending marker, revert the
// release commit, and release the version again by a dispatch naming it.
// Once tagged, the version stands — reverting would leave a tag no release
// can pass and cut the next release below it: delete the pending marker
// only, and finish by hand what the run did not write. Without the intent
// no workflow that runs verify-tag publishes the version, so it ships no
// binaries: when main's predicate would make it Latest, the release before
// it stays Latest (install.sh, the Windows one-liner and the desktop updater
// download Latest's binaries); otherwise Latest does not change. The
// dispatches named are those the release owes (targets) but the ones that
// run verify-tag, which refuse it.
func (f *flow) noIntentRecovery(ctx context.Context, rc releaseCommit, cause error) error {
	version := rc.Version
	_, tagged, err := f.gh.Ref(ctx, "tags/v"+version)
	if err != nil {
		return fmt.Errorf("reconcile v%s: %w (and reading its tag: %v)", version, cause, err)
	}
	if !tagged {
		return fmt.Errorf("reconcile v%s: %w — recovery (ADR-187): delete refs/%s, revert the release commit on its branch, then release v%s again by a dispatch naming it", version, cause, pendingRef(version), version)
	}
	latest, err := f.latest(ctx, version)
	if err != nil {
		return fmt.Errorf("reconcile v%s: %w (and asking main's predicate whether it is Latest: %v)", version, cause, err)
	}
	owed, err := f.owedByHand(rc)
	if err != nil {
		return fmt.Errorf("reconcile v%s: %w (and listing the dispatches it owes: %v)", version, cause, err)
	}
	rel, found, err := f.gh.ReleaseByTag(ctx, rc.tag())
	if err != nil {
		return fmt.Errorf("reconcile v%s: %w (and reading its Release: %v)", version, cause, err)
	}
	var release string
	switch {
	case !found:
		release = fmt.Sprintf("its GitHub Release, titled v%s, not Latest, with the body `releaseflow notes -version %s` prints (Latest does not change)", version, version)
	case len(rel.Assets) > 0:
		release = fmt.Sprintf("nothing for its Release, which carries %d assets uploaded while the run's intent existed (Latest stays as main's predicate set it)", len(rel.Assets))
	case latest == "true":
		previous, err := f.currentRelease(rc.Parent)
		if err != nil {
			return fmt.Errorf("reconcile v%s: %w (and reading the release before it at %s: %v)", version, cause, rc.Parent, err)
		}
		release = fmt.Sprintf("v%s marked Latest again, since the run made v%s's Release Latest and it carries no assets", previous, version)
	default:
		release = "nothing for its Release, which carries no assets and is not Latest (Latest does not change)"
	}
	return fmt.Errorf("reconcile v%s: %w — v%s is tagged, so never revert it; recovery (ADR-187): delete refs/%s only, and create by hand what the run did not write: %s; the dispatches %s. The commands are in ADR-187, under 'A re-run keeps or loses the intent by its kind'", version, cause, version, pendingRef(version), release, strings.Join(owed, ", "))
}

// owedByHand are the dispatches rc's release owes (targets) that an
// operator can make by hand: not those of a workflow that runs verify-tag,
// which refuses a release whose run recorded no intent, and, on a branch
// that moved past rc, only the one that builds the tip (containedInput).
func (f *flow) owedByHand(rc releaseCommit) ([]string, error) {
	trig, texts, err := f.workflowsAt(rc.SHA)
	if err != nil {
		return nil, err
	}
	changed, err := f.git.changedPaths(rc.Parent, rc.SHA)
	if err != nil {
		return nil, err
	}
	ts, err := targets(trig, rc.tag(), rc.Branch, rc.SHA, changed)
	if err != nil {
		return nil, err
	}
	head, err := f.git.line("rev-parse", "--verify", "refs/remotes/origin/"+rc.Branch+"^{commit}")
	if err != nil {
		return nil, err
	}
	var owed []string
	for _, t := range ts {
		switch {
		case strings.Contains(texts[t.Workflow], "releaseflow verify-tag"):
		case t.Branch && head != rc.SHA && t.DispatchInputs[containedInput] == "":
		default:
			d := t.String()
			for _, k := range slices.Sorted(maps.Keys(t.DispatchInputs)) {
				d += fmt.Sprintf(" with %s=%s", k, t.DispatchInputs[k])
			}
			owed = append(owed, d)
		}
	}
	return owed, nil
}

// linesOf names the branches a release of version can land on.
func linesOf(version string) []string {
	return []string{"main", "release/v" + strings.SplitN(version, ".", 2)[0]}
}

// releaseLines are the branches a release of version can land on: main
// and its major's maintenance line, those that exist.
func (f *flow) releaseLines(ctx context.Context, version string) ([]string, error) {
	var lines []string
	for _, b := range linesOf(version) {
		if _, found, err := f.gh.Ref(ctx, "heads/"+b); err != nil {
			return nil, err
		} else if found {
			lines = append(lines, b)
		}
	}
	return lines, nil
}

// reconcile finishes every release a run left pending. It reads the
// pending markers only — never the history's messages — and adopts the
// commit a marker stands for, on whichever release line carries it, only
// once it proved that commit is the change its run derived and recorded,
// of an admissible version, written by a proven run. A cut that waits for its
// signature while its line still stands on its base is left alone, and
// printed; any other marker whose attempt landed on no line is deleted, its cut
// branch with it; a done release is never touched; a ref that merely looks like a
// marker is skipped. A marker it cannot finish is reported as an error and
// the others are still reconciled; the run fails once all were tried.
// reconcile finishes every pending release it can, and prints on stdout
// `tags=` followed by the tags it left to write (comma-separated, empty when
// none): a run without the release app's token defers a release whose tag
// is missing, and the reconcile-tag job finishes it with that token.
func (f *flow) reconcile(ctx context.Context, stdout io.Writer) error {
	pending, err := f.gh.MatchingRefs(ctx, pendingPrefix)
	if err != nil {
		return err
	}
	slices.SortFunc(pending, func(a, b namedRef) int { return strings.Compare(a.Ref, b.Ref) })
	if len(pending) == 0 {
		f.say("nothing pending")
	}
	var stuck []error
	if err := f.dropOrphanCuts(ctx); err != nil {
		stuck = append(stuck, err)
	}
	var deferred []string
	for _, marker := range pending {
		err := f.reconcileOne(ctx, marker)
		switch {
		case err == nil:
		case f.committer == nil && errors.Is(err, errTagNeedsApp):
			f.say("::notice::%s waits for its tag, which the reconcile-tag job writes with the release app's token", marker.Ref)
			deferred = append(deferred, "v"+strings.TrimPrefix(marker.Ref, "refs/"+pendingPrefix+"v"))
		default:
			f.say("::error::%s is stuck: %v", marker.Ref, err)
			stuck = append(stuck, fmt.Errorf("%s: %w", marker.Ref, err))
		}
	}
	if len(stuck) > 0 {
		return fmt.Errorf("%d release(s) could not be reconciled: %w", len(stuck), errors.Join(stuck...))
	}
	// The sign job runs on a cut an earlier run left waiting.
	waiting, err := f.waitingCut(ctx)
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "tags=%s\nwaiting=%s\n", strings.Join(deferred, ","), waiting)
	return nil
}

// settled reports whether version needs nothing more: a done release, whose
// leftover pending marker it deletes. A retracted one is an error, and so is a
// done marker that is not on the tag of the version's release: finish writes
// no other, and any writer can create both refs.
func (f *flow) settled(ctx context.Context, version string) (bool, error) {
	if _, retracted, err := f.gh.Ref(ctx, retractedRef(version)); err != nil {
		return false, err
	} else if retracted {
		return false, fmt.Errorf("v%s was retracted (refs/%s): its pending marker is never finished — an operator deletes it", version, retractedRef(version))
	}
	at, done, err := f.gh.Ref(ctx, doneRef(version))
	if err != nil || !done {
		return false, err
	}
	if tag, _, err := f.gh.Ref(ctx, "tags/v"+version); err != nil {
		return false, err
	} else if tag.SHA != at.SHA {
		return false, fmt.Errorf("refs/%s stands on %s, not on the tag object of v%s (%q): no release wrote it — an operator inspects it and deletes it", doneRef(version), at.SHA, version, tag.SHA)
	} else if released, err := f.tagsItsRelease(ctx, version, tag); err != nil {
		return false, err
	} else if !released {
		return false, fmt.Errorf("refs/%s says v%s is done, but its tag is on no release commit of it a line holds — an operator inspects both: those of a release whose line was retired or rewritten since stay, and he deletes refs/%s alone; those no release wrote, he deletes", doneRef(version), version, pendingRef(version))
	}
	if err := f.dropRef(ctx, pendingRef(version)); err != nil {
		return false, err
	}
	f.say("::notice::v%s is done; its leftover pending marker is deleted", version)
	return true, nil
}

// tagsItsRelease reports whether tag, v<version>'s, is an annotated tag of a
// commit one of the version's lines holds with its release message: only a
// release writes that commit there. The run is not proven again: its intent
// expires, and the release was proven when it was done.
func (f *flow) tagsItsRelease(ctx context.Context, version string, tag gitObject) (bool, error) {
	if tag.Type != "tag" {
		return false, nil
	}
	to, err := f.gh.TagObject(ctx, tag.SHA)
	if err != nil {
		return false, err
	}
	if to.Object.Type != "commit" || !fullSHA.MatchString(to.Object.SHA) {
		return false, nil
	}
	sha := to.Object.SHA
	lines, err := f.releaseLines(ctx, version)
	if err != nil {
		return false, err
	}
	for _, b := range lines {
		if err := f.fetch(b); err != nil {
			return false, err
		}
		if err := f.git.ensureCommit(sha); err != nil {
			return false, err
		}
		if on, err := f.git.isAncestor(sha, "refs/remotes/origin/"+b); err != nil {
			return false, err
		} else if !on {
			continue
		}
		parents, err := f.git.line("log", "-1", "--format=%P", sha)
		if err != nil {
			return false, err
		}
		msg, err := f.git.run("log", "-1", "--format=%B", sha)
		if err != nil {
			return false, err
		}
		return releaseMessage(strings.TrimRight(msg, "\n"), version, parents), nil
	}
	return false, nil
}

// pendingVersion is the version a marker names, ok false for a ref that
// merely looks like a pending marker.
func pendingVersion(marker namedRef) (version string, ok bool) {
	version, ok = strings.CutPrefix(marker.Ref, "refs/"+pendingPrefix+"v")
	return version, ok && releaseVersion.MatchString(version) && marker.Object.Type == "commit" && fullSHA.MatchString(marker.Object.SHA)
}

// reconcileOne finishes, deletes, leaves waiting or skips one pending marker.
func (f *flow) reconcileOne(ctx context.Context, marker namedRef) error {
	version, ok := pendingVersion(marker)
	if !ok {
		f.say("::notice::%s is no pending marker this program writes (a %s at %s): skipped", marker.Ref, marker.Object.Type, marker.Object.SHA)
		return nil
	}
	base := marker.Object.SHA
	if done, err := f.settled(ctx, version); err != nil || done {
		return err
	}
	lines, err := f.releaseLines(ctx, version)
	if err != nil {
		return err
	}
	// Read before the lines are searched: a line on the base carries no
	// release now, and one that left it never comes back, so the search
	// below sees whatever landed.
	if waits, err := f.waits(ctx, version, base, lines); err != nil {
		return err
	} else if waits {
		f.say("::notice::v%s is cut on %s and waits for its signature, the sign job's or the operator's ("+landingCut+")", version, cutBranch(version))
		return nil
	}
	var rc releaseCommit
	found := false
	for _, b := range lines {
		if rc, found, err = f.findRelease(ctx, version, base, b); err != nil {
			if errors.Is(err, errNoIntent) {
				return f.noIntentRecovery(ctx, rc, err)
			}
			return fmt.Errorf("reconcile v%s: %w", version, err)
		} else if found {
			break
		}
	}
	if !found {
		if err := f.dropCut(ctx, version); err != nil {
			return err
		}
		f.say("::notice::the attempt to release v%s on %s never landed on %v: its pending marker is deleted, with its cut branch if it had one", version, base, lines)
		return nil
	}
	f.say("reconciling v%s (%s on %s)", version, rc.SHA, rc.Branch)
	return f.complete(ctx, rc)
}

// verifyTag is the publication gate of release.yml and desktop-release.yml:
// the run publishes ref, at sha, only when ref is a release tag vX.Y.Z —
// this flow's annotated tag of sha — whose release is recorded (a pending
// marker on sha's parent, or a done marker on this very tag object), never
// retracted, and whose COMMIT passes the whole adoption reconcile applies:
// the first-parent child of its parent on main or release/vX, signed by
// GitHub or by a key main lists for a release, outside any pull request, written
// by a proven run that recorded exactly this intent, at a version admissible for that run's event and input, its
// change the one the intent recorded (package.json and Chart.yaml at X.Y.Z
// among it). A
// marker only says the release finished; the commit is judged itself. It
// prints version= for $GITHUB_OUTPUT.
func (f *flow) verifyTag(ctx context.Context, ref, sha string, stdout io.Writer) error {
	tag, ok := strings.CutPrefix(ref, "refs/tags/v")
	if !ok || !releaseVersion.MatchString(tag) {
		return fmt.Errorf("the run is on %q: only a release tag refs/tags/vX.Y.Z publishes, and a dispatch on a branch publishes nothing", ref)
	}
	version := tag
	if !fullSHA.MatchString(sha) {
		return fmt.Errorf("the run's sha %q is not a full commit sha", sha)
	}
	// A shallow clone answers "not an ancestor" for history it lacks: the
	// ref job checks out with fetch-depth: 0, and anything else is refused.
	if shallow, err := f.git.line("rev-parse", "--is-shallow-repository"); err != nil {
		return err
	} else if shallow != "false" {
		return fmt.Errorf("the checkout is shallow: verify-tag reads the release lines' whole history (check out with fetch-depth: 0)")
	}
	if _, retracted, err := f.gh.Ref(ctx, retractedRef(version)); err != nil {
		return err
	} else if retracted {
		return fmt.Errorf("v%s was retracted (refs/%s): no tag of it publishes again", version, retractedRef(version))
	}
	obj, found, err := f.gh.Ref(ctx, "tags/v"+version)
	if err != nil {
		return err
	}
	if !found || obj.Type != "tag" {
		return fmt.Errorf("v%s is not an annotated tag (found=%v, %s)", version, found, obj.Type)
	}
	to, err := f.gh.TagObject(ctx, obj.SHA)
	if err != nil {
		return err
	}
	if to.Object.SHA != sha {
		return fmt.Errorf("v%s points at %s, but this run is at %s: the tag moved", version, to.Object.SHA, sha)
	}
	if err := f.git.ensureCommit(sha); err != nil {
		return err
	}
	base, err := f.git.line("rev-parse", "--verify", sha+"^1")
	if err != nil {
		return fmt.Errorf("%s has no parent: no release commit: %w", sha, err)
	}
	// Pending first: finish writes the done marker before it deletes the
	// pending one, so a release completing between the two reads is seen
	// under one or the other, never under neither.
	if pending, found, err := f.gh.Ref(ctx, pendingRef(version)); err != nil {
		return err
	} else if found {
		if pending.SHA != base {
			return fmt.Errorf("v%s's pending marker stands on %s, not on %s, the tag's parent", version, pending.SHA, base)
		}
	} else if done, found, err := f.gh.Ref(ctx, doneRef(version)); err != nil {
		return err
	} else if !found {
		return fmt.Errorf("v%s has no release this flow recorded (no pending or done marker): refusing to publish it", version)
	} else if done.SHA != obj.SHA {
		// A tag deleted and pushed again is another object.
		return fmt.Errorf("v%s is the tag object %s, not %s, the one its release recorded done: refusing to publish it", version, obj.SHA, done.SHA)
	}
	lines, err := f.releaseLines(ctx, version)
	if err != nil {
		return err
	}
	proven := false
	for _, b := range lines {
		rc, ok, err := f.findRelease(ctx, version, base, b)
		if err != nil {
			return fmt.Errorf("v%s: %w", version, err)
		}
		if !ok || rc.SHA != sha {
			continue
		}
		if own, err := f.ownTag(ctx, rc); err != nil || !own {
			return fmt.Errorf("v%s is not the release flow's tag of %s (%v)", version, rc.SHA, err)
		}
		proven = true
		break
	}
	if !proven {
		return fmt.Errorf("%s is not the release commit of v%s on its parent %s on %v: refusing to publish it", sha, version, base, lines)
	}
	f.say("v%s at %s is the release this flow proved: publishing", version, sha)
	fmt.Fprintf(stdout, "version=%s\n", version)
	return nil
}

// retract records an operator's retraction of version: the retracted
// marker, on the done marker's tag object. No run finishes, publishes or
// cuts that version again; deleting its Release and tag is the operator's,
// by hand.
func (f *flow) retract(ctx context.Context, version string) error {
	if !releaseVersion.MatchString(version) {
		return fmt.Errorf("retract: %q is no release version X.Y.Z", version)
	}
	done, found, err := f.gh.Ref(ctx, doneRef(version))
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("v%s has no done marker: only a finished release is retracted (a pending one is deleted)", version)
	}
	if err := f.gh.CreateRef(ctx, "refs/"+retractedRef(version), done.SHA); err != nil {
		return fmt.Errorf("create refs/%s: %w", retractedRef(version), err)
	}
	f.say("v%s is retracted: refs/%s -> %s", version, retractedRef(version), done.SHA)
	return nil
}

// compat refuses to cut a release from a tree whose release would not finish
// under the job token: a tag-pushed or branch-pushed workflow there that
// cannot be dispatched (ADR-187: a release/vN line cut before the migration).
func (f *flow) compat(rev, branch string) error {
	sha, err := f.git.line("rev-parse", "--verify", rev+"^{commit}")
	if err != nil {
		return err
	}
	trig, texts, err := f.workflowsAt(sha)
	if err != nil {
		return err
	}
	ts, err := targets(trig, "v0.0.0", branch, sha, nil)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(ts, func(t target) bool { return t.Workflow == "release.yml" && !t.Branch }) {
		return fmt.Errorf("%s at %s: no release.yml starts on a v* tag — nothing would publish the release", branch, sha)
	}
	if err := dispatchable(ts, trig, texts, fmt.Sprintf("%s at %s", branch, sha)); err != nil {
		return err
	}
	f.say("%s at %s: every workflow its release starts is dispatchable (%d)", branch, sha, len(ts))
	return nil
}
