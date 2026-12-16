package ciguard

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/internal/gittest"
)

// brewTapScript prepares a tap update on its own branch; the brew-update
// workflow runs its `branch` then `publish` subcommands for one tag.
const brewTapScript = "../../scripts/brew-tap-pr.sh"

// standInTapGH is the forge the script talks to, and records every call in
// $TAP_GH_LOG:
//   - `gh pr list` answers from $TAP_OPEN_PRS (a JSON array of {number,
//     headRefName, isCrossRepository, state}), honouring --state, --head and
//     --jq the way the script uses them;
//   - `gh pr close N --delete-branch` deletes the head branch of N (its
//     headRefName in $TAP_OPEN_PRS) on origin, whatever its tip, and fails
//     when the branch is absent, as gh's unconditional REST DELETE does; a
//     fork's head is left. A PR whose number $TAP_GH_MOVE_ON_CLOSE lists
//     takes a maintainer's commit on its branch first: a push landing after
//     the run read the branch, before anything deletes it;
//   - `gh api repos/<repo>` answers a node id;
//   - `gh api graphql --input -` plays updateRefs and createCommitOnBranch on
//     the bare origin ($TAP_ORIGIN, else the work tree's `origin`), with
//     GitHub's compare-and-swap: a ref not at its beforeOid, or a branch not
//     at its expectedHeadOid, is an error response and exit 1, as gh gives;
//     an updateRefs that moves an existing ref (both oids non-zero) is
//     refused too: the job token never moves one, since GitHub may refuse a
//     move onto commits that change workflow files;
//     TAP_GH_BLANK_COMMIT=1 answers the commit with a null one;
//   - anything else, `pr create` and `pr merge` included, fails with 64: no
//     workflow opens or merges a pull request (ADR-187, decision D1).
const standInTapGH = `#!/usr/bin/env bash
set -eu
echo "$*" >>"$TAP_GH_LOG"
origin="${TAP_ORIGIN:-$(git remote get-url origin)}"
fail() {
  jq -n --arg m "$1" '{errors: [{message: $m}]}'
  echo "gh: $1" >&2
  exit 1
}
case "${1:-} ${2:-}" in
"pr list")
  shift 2
  head=""; state="open"; jqexpr="."
  while [ $# -gt 0 ]; do
    case "$1" in
      --head) head="$2"; shift ;;
      --state) state="$2"; shift ;;
      --jq) jqexpr="$2"; shift ;;
      --json|--limit) shift ;;
    esac
    shift
  done
  jq --arg head "$head" --arg state "$state" \
    '[.[] | .state //= "OPEN" | select($head == "" or .headRefName == $head) | select($state == "all" or (.state | ascii_downcase) == $state)]' \
    "$TAP_OPEN_PRS" | jq -r "$jqexpr"
  ;;
"pr close")
  number="${3:-}"; shift 3
  delete=""
  for a in "$@"; do if [ "$a" = --delete-branch ]; then delete=1; fi; done
  head="$(jq -r --argjson n "$number" '.[] | select(.number == $n) | select(.isCrossRepository | not) | .headRefName' "$TAP_OPEN_PRS")"
  case " ${TAP_GH_MOVE_ON_CLOSE:-} " in
  *" $number "*)
    tip="$(git -C "$origin" rev-parse "refs/heads/$head")"
    late="$(GIT_AUTHOR_NAME=maintainer GIT_AUTHOR_EMAIL=maintainer@example.com \
      GIT_COMMITTER_NAME=maintainer GIT_COMMITTER_EMAIL=maintainer@example.com \
      git -c commit.gpgsign=false -C "$origin" commit-tree "$tip^{tree}" -p "$tip" -m "a maintainer's late push")"
    git -C "$origin" update-ref "refs/heads/$head" "$late" "$tip"
    echo "$late" >"$(dirname "$TAP_GH_LOG")/late-push.$number"
    ;;
  esac
  if [ -n "$delete" ]; then
    if [ -n "$head" ]; then
      git -C "$origin" update-ref -d "refs/heads/$head" 2>/dev/null ||
        { echo "failed to delete remote branch $head: HTTP 422: Reference does not exist" >&2; exit 1; }
    fi
  fi
  ;;
"api graphql")
  shift 2
  jqexpr="."
  while [ $# -gt 0 ]; do
    case "$1" in
      --jq) jqexpr="$2"; shift ;;
      --input) [ "$2" = - ] || { echo "stand-in gh reads a graphql request from stdin only" >&2; exit 64; }; shift ;;
      *) echo "stand-in gh: unexpected graphql argument $1" >&2; exit 64 ;;
    esac
    shift
  done
  req="$(cat)"
  case "$(jq -r .query <<<"$req")" in
  *"updateRefs("*)
    [ "$(jq '.variables.input.refUpdates | length' <<<"$req")" = 1 ] || { echo "stand-in gh plays one ref update per call" >&2; exit 64; }
    name="$(jq -r '.variables.input.refUpdates[0].name' <<<"$req")"
    before="$(jq -r '.variables.input.refUpdates[0].beforeOid' <<<"$req")"
    after="$(jq -r '.variables.input.refUpdates[0].afterOid' <<<"$req")"
    echo "graphql updateRefs $name $before $after" >>"$TAP_GH_LOG"
    zero=0000000000000000000000000000000000000000
    if [ "$before" != "$zero" ] && [ "$after" != "$zero" ]; then
      fail "stand-in: the job token moves no existing ref ($name from $before to $after)"
    fi
    if [ "$after" = "$zero" ]; then
      git -C "$origin" update-ref -d "$name" "$before" 2>/dev/null || fail "ref $name is not at $before"
    else
      git -C "$origin" update-ref "$name" "$after" "$before" 2>/dev/null || fail "ref $name is not at $before"
    fi
    jq -n '{data: {updateRefs: {clientMutationId: null}}}' | jq -r "$jqexpr"
    ;;
  *"createCommitOnBranch("*)
    branch="$(jq -r '.variables.input.branch.branchName' <<<"$req")"
    expected="$(jq -r '.variables.input.expectedHeadOid' <<<"$req")"
    headline="$(jq -r '.variables.input.message.headline' <<<"$req")"
    echo "graphql createCommitOnBranch $branch $expected" >>"$TAP_GH_LOG"
    head="$(git -C "$origin" rev-parse --verify --quiet "refs/heads/$branch" || true)"
    [ -n "$head" ] || fail "branch $branch does not exist"
    [ "$head" = "$expected" ] || fail "Expected branch to point to \"$expected\" but it did not"
    export GIT_INDEX_FILE="$(dirname "$TAP_GH_LOG")/standin-index.$$"
    git -C "$origin" read-tree "$head"
    n="$(jq '.variables.input.fileChanges.additions | length' <<<"$req")"
    for i in $(seq 0 $((n - 1))); do
      path="$(jq -r ".variables.input.fileChanges.additions[$i].path" <<<"$req")"
      blob="$(jq -r ".variables.input.fileChanges.additions[$i].contents" <<<"$req" | base64 -d | git -C "$origin" hash-object -w --stdin)"
      git -C "$origin" update-index --add --cacheinfo "100644,$blob,$path"
    done
    tree="$(git -C "$origin" write-tree)"
    unset GIT_INDEX_FILE
    commit="$(GIT_AUTHOR_NAME='github-actions[bot]' GIT_AUTHOR_EMAIL='github-actions[bot]@users.noreply.github.com' \
      GIT_COMMITTER_NAME=GitHub GIT_COMMITTER_EMAIL=noreply@github.com \
      git -c commit.gpgsign=false -C "$origin" commit-tree "$tree" -p "$head" -m "$headline")"
    git -C "$origin" update-ref "refs/heads/$branch" "$commit" "$head" 2>/dev/null || fail "branch $branch moved during the commit"
    if [ "${TAP_GH_BLANK_COMMIT:-}" = 1 ]; then jq -n '{data: {createCommitOnBranch: {commit: null}}}' | jq -r "$jqexpr"; exit 0; fi
    jq -n --arg oid "$commit" '{data: {createCommitOnBranch: {commit: {oid: $oid}}}}' | jq -r "$jqexpr"
    ;;
  *) echo "stand-in gh: unexpected graphql request" >&2; exit 64 ;;
  esac
  ;;
"api repos/"*)
  shift 2
  [ "${1:-}" = --jq ] && [ "${2:-}" = .node_id ] || { echo "stand-in gh: unexpected api call" >&2; exit 64; }
  echo R_standin
  ;;
*) echo "stand-in gh: unexpected '$*'" >&2; exit 64 ;;
esac
`

// standInTapGit runs the real git (at the path the test substitutes for
// REAL_GIT), except that it refuses every push — the tap's commit and refs go
// through the API, so a push is the script writing what GitHub does not
// sign — and fails `ls-remote` when FAIL_LS_REMOTE=1.
const standInTapGit = `#!/usr/bin/env bash
if [ "${1:-}" = push ]; then echo "stand-in git: the tap never pushes with git" >&2; exit 97; fi
if [ "${FAIL_LS_REMOTE:-}" = 1 ] && [ "${1:-}" = ls-remote ]; then echo 'fatal: ls-remote failed (stand-in)' >&2; exit 128; fi
exec REAL_GIT "$@"
`

// tapStandIns writes the stand-in gh and git into dir/bin.
func tapStandIns(t *testing.T, dir string) (bin string) {
	t.Helper()
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := exec.LookPath("jq"); err != nil {
		t.Fatalf("jq is required by this witness's stand-in gh; it is declared in devbox.json, so run through `devbox run --`: %v", err)
	}
	bin = filepath.Join(dir, "bin")
	writeFiles(t, dir, map[string]string{
		"bin/gh":  standInTapGH,
		"bin/git": strings.Replace(standInTapGit, "REAL_GIT", realGit, 1),
	})
	for _, name := range []string{"gh", "git"} {
		if err := os.Chmod(filepath.Join(bin, name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return bin
}

// tapWorld is the forge a tap run meets: the formula version main publishes,
// the PRs open when it runs (each with its branch on origin: main, the tap of
// its tag, then a maintainer's commit), the PRs closed without merging, a
// fork's closed PRs, and the tap branches origin holds with no open PR (each
// at the tap of its tag, from main).
type tapWorld struct {
	published  string
	open       map[int]string // PR number → head branch
	closed     map[int]string // PR number → head branch
	forkClosed map[int]string // PR number → head branch name, in a fork
	branches   []string       // tags whose chore/brew-tap-<tag> origin holds
	// open PRs whose branch a maintainer pushes to when the run closes them
	movedOnClose []int
	// branchScripts, when set, are scripts/ files the open PRs' branches
	// carry in place of main's (tapMainScripts).
	branchScripts map[string]string
}

// tapMainScripts are the scripts/ files main carries in a tap world: the
// workflow's later steps run them from the work tree.
var tapMainScripts = map[string]string{
	"scripts/update-brew-tap.sh":       "# main's update-brew-tap.sh\n",
	"scripts/ci/verify-release-cli.sh": "# main's verify-release-cli.sh\n",
	"scripts/brew-tap-pr.sh":           "# main's brew-tap-pr.sh\n",
}

type tapRun struct {
	code     int
	out      string
	gh       []string          // every gh call, argv joined by spaces
	prepared bool              // origin's tap branch for the tag carries the tag's formula
	summary  string            // what the run wrote to its step summary
	subject  string            // the subject of the tip of origin's tap branch for the tag
	origin   string            // the bare origin, as the run left it
	before   map[string]string // origin's branches and their tips when publish started
	work     string            // the work tree the run left
	// afterBranch is what tapMainScripts' paths held in the work tree right
	// after `branch`: what the update and publish steps then run.
	afterBranch map[string]string
}

func (r tapRun) called(prefix string) bool {
	for _, c := range r.gh {
		if strings.HasPrefix(c, prefix) {
			return true
		}
	}
	return false
}

func tapFiles(t *testing.T, dir, version string) {
	t.Helper()
	mustWriteFile(t, filepath.Join(dir, "Formula", "iterion.rb"), "class Iterion < Formula\n  version \""+version+"\"\nend\n")
	mustWriteFile(t, filepath.Join(dir, "Cask", "iterion-desktop.rb"), "cask \"iterion-desktop\" do\n  version \""+version+"\"\nend\n")
}

func mustWriteFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// runTap plays the workflow for tag against w: `branch`, the tap files
// rewritten to the tag (scripts/update-brew-tap.sh's part), then `publish`.
func runTap(t *testing.T, w tapWorld, tag string) tapRun {
	t.Helper()
	dir := t.TempDir()

	origin := filepath.Join(dir, "origin.git")
	gittest.Run(t, dir, "init", "-q", "--bare", "-b", "main", origin)
	for _, kv := range [][2]string{{"receive.autogc", "false"}, {"gc.auto", "0"}, {"maintenance.auto", "false"}} {
		gittest.Run(t, origin, "config", kv[0], kv[1])
	}
	work := filepath.Join(dir, "work")
	if err := os.Mkdir(work, 0o755); err != nil {
		t.Fatal(err)
	}
	gittest.InitRepo(t, work)
	tapFiles(t, work, w.published)
	writeFiles(t, work, tapMainScripts)
	gittest.Run(t, work, "add", "Formula", "Cask", "scripts")
	gittest.Run(t, work, "commit", "-q", "-m", "tap at "+w.published)
	gittest.Run(t, work, "remote", "add", "origin", origin)
	gittest.Run(t, work, "push", "-q", "origin", "main")
	prepare := func(head string, maintainer bool) {
		gittest.Run(t, work, "checkout", "-q", "-b", head, "main")
		other := strings.TrimPrefix(head, "chore/brew-tap-")
		tapFiles(t, work, strings.TrimPrefix(other, "v"))
		if maintainer {
			// The CLI pass's tap: the cask still at main's, for the
			// desktop pass to bring.
			mustWriteFile(t, filepath.Join(work, "Cask", "iterion-desktop.rb"), "cask \"iterion-desktop\" do\n  version \""+w.published+"\"\nend\n")
		}
		gittest.Run(t, work, "commit", "-q", "-am", "chore(brew): update tap to "+other)
		if maintainer {
			mustWriteFile(t, filepath.Join(work, "NOTES.md"), "a maintainer's fixup on "+head+"\n")
			writeFiles(t, work, w.branchScripts)
			gittest.Run(t, work, "add", "NOTES.md", "scripts")
			gittest.Run(t, work, "commit", "-q", "-m", "a maintainer's fixup")
		}
		gittest.Run(t, work, "push", "-q", "origin", head)
		gittest.Run(t, work, "checkout", "-q", "main")
		gittest.Run(t, work, "branch", "-q", "-D", head)
	}
	for _, other := range w.branches {
		prepare("chore/brew-tap-"+other, false)
	}
	for _, head := range w.open {
		prepare(head, true)
	}

	prs := []map[string]any{}
	for number, head := range w.open {
		prs = append(prs, map[string]any{"number": number, "headRefName": head, "isCrossRepository": false, "state": "OPEN"})
	}
	for number, head := range w.closed {
		prs = append(prs, map[string]any{"number": number, "headRefName": head, "isCrossRepository": false, "state": "CLOSED"})
	}
	for number, head := range w.forkClosed {
		prs = append(prs, map[string]any{"number": number, "headRefName": head, "isCrossRepository": true, "state": "CLOSED"})
	}
	raw, err := json.Marshal(prs)
	if err != nil {
		t.Fatal(err)
	}
	openFile := filepath.Join(dir, "open-prs.json")
	mustWriteFile(t, openFile, string(raw))
	bin := tapStandIns(t, dir)
	ghLog, summary := filepath.Join(dir, "gh.log"), filepath.Join(dir, "summary.md")

	script, err := filepath.Abs(brewTapScript)
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	step := func(args ...string) int {
		cmd := exec.Command("bash", append([]string{scriptUnderTest(t, script)}, args...)...)
		cmd.Dir = work
		cmd.Env = append(gittest.Env(),
			"PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"),
			"TAP_OPEN_PRS="+openFile,
			"TAP_GH_LOG="+ghLog,
			"TAP_ORIGIN="+origin,
			"GITHUB_REPOSITORY=iterion-cloud/iterion",
			"GITHUB_STEP_SUMMARY="+summary,
			"TAP_GH_MOVE_ON_CLOSE="+strings.Trim(fmt.Sprint(w.movedOnClose), "[]"),
		)
		cmd.Stdout, cmd.Stderr = &out, &out
		if err := cmd.Run(); err != nil {
			if ee, ok := err.(*exec.ExitError); ok {
				return ee.ExitCode()
			}
			t.Fatalf("running %s %v: %v", brewTapScript, args, err)
		}
		return 0
	}
	if code := step("branch", tag); code != 0 {
		t.Fatalf("branch %s: exit %d\n%s", tag, code, out.String())
	}
	afterBranch := map[string]string{}
	for rel := range tapMainScripts {
		if b, err := os.ReadFile(filepath.Join(work, rel)); err == nil {
			afterBranch[rel] = string(b)
		}
	}
	tapFiles(t, work, strings.TrimPrefix(tag, "v"))
	before := map[string]string{}
	for _, line := range strings.Split(gittest.Run(t, origin, "for-each-ref", "--format=%(refname:short) %(objectname)", "refs/heads"), "\n") {
		if name, oid, ok := strings.Cut(strings.TrimSpace(line), " "); ok {
			before[name] = oid
		}
	}
	r := tapRun{code: step("publish", tag), origin: origin, before: before, work: work, afterBranch: afterBranch}
	r.out = out.String()
	if b, err := os.ReadFile(ghLog); err == nil {
		r.gh = strings.Split(strings.TrimSpace(string(b)), "\n")
	} else if !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if formula, err := gittest.Try(origin, "show", "refs/heads/chore/brew-tap-"+tag+":Formula/iterion.rb"); err == nil {
		m := regexpVersion.FindStringSubmatch(formula)
		r.prepared = m != nil && m[1] == strings.TrimPrefix(tag, "v")
	}
	if subject, err := gittest.Try(origin, "log", "-1", "--format=%s", "refs/heads/chore/brew-tap-"+tag); err == nil {
		r.subject = strings.TrimSpace(subject)
	}
	if b, err := os.ReadFile(summary); err == nil {
		r.summary = string(b)
	} else if !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return r
}

// tapLink is the compare link a run prints for tag: main against the tag's
// branch, the pull request's title the tap title tests.yml's skip keys on.
func tapLink(tag string) string {
	return "https://github.com/iterion-cloud/iterion/compare/main...chore/brew-tap-" + tag +
		"?expand=1&title=chore%28brew%29%3A%20update%20tap%20to%20" + tag + "&body="
}

// graphqlCalls are the API writes a run made, one line each.
func (r tapRun) graphqlCalls() []string {
	var calls []string
	for _, c := range r.gh {
		if strings.HasPrefix(c, "graphql ") {
			calls = append(calls, c)
		}
	}
	return calls
}

// The control: a run for the newest tag commits its tap through the API on
// its branch, prints the compare link a maintainer opens the PR from, and
// closes the tap PR of an older one. 3.10 against 3.9 is where a string
// order and a version order disagree.
func TestBrewTap_ARunForTheNewestTagClosesTheOlderTapPR(t *testing.T) {
	r := runTap(t, tapWorld{published: "3.8.0", open: map[int]string{11: "chore/brew-tap-v3.9.0"}}, "v3.10.0")
	if r.code != 0 || !r.prepared || !strings.Contains(r.out, tapLink("v3.10.0")) || !r.called("pr close 11") {
		t.Fatalf("exit %d, prepared %v, gh calls %q: the newest tag's run must prepare its branch, print its link and close the older PR\n%s", r.code, r.prepared, r.gh, r.out)
	}
	if !strings.Contains(r.summary, tapLink("v3.10.0")) {
		t.Fatalf("the run summary carries no compare link for v3.10.0:\n%s", r.summary)
	}
}

// A run for an older tag that comes after a newer tag's PR was opened — a
// re-run, a dispatch, a delayed run — must not close that PR nor prepare its
// own older formula behind it: the tap would go back a version.
func TestBrewTap_ARunForAnOlderTagLeavesTheNewerTapPROpen(t *testing.T) {
	r := runTap(t, tapWorld{published: "3.8.0", open: map[int]string{12: "chore/brew-tap-v3.10.0"}}, "v3.9.0")
	if r.code != 0 || r.prepared || r.called("pr close") || len(r.graphqlCalls()) > 0 {
		t.Fatalf("exit %d, prepared %v, gh calls %q: a run for v3.9.0 closed or raced the open v3.10.0 tap PR\n%s", r.code, r.prepared, r.gh, r.out)
	}
}

// A run for an older tag than the one main already publishes prepares
// nothing.
func TestBrewTap_ARunForAnOlderTagThanMainPublishesNothing(t *testing.T) {
	r := runTap(t, tapWorld{published: "3.10.0"}, "v3.9.0")
	if r.code != 0 || r.prepared || len(r.graphqlCalls()) > 0 {
		t.Fatalf("exit %d, prepared %v, gh calls %q: a run for v3.9.0 prepared a tap behind a main that publishes 3.10.0\n%s", r.code, r.prepared, r.gh, r.out)
	}
}

// The second pass of the same tag (the other release pipeline) adds to its
// own open PR: it prints no second link, keeps its PR, and still closes an
// older tag's.
func TestBrewTap_TheSecondPassOfATagKeepsItsOwnPR(t *testing.T) {
	r := runTap(t, tapWorld{published: "3.8.0", open: map[int]string{13: "chore/brew-tap-v3.9.0", 10: "chore/brew-tap-v3.8.1"}}, "v3.9.0")
	if r.code != 0 || !r.prepared || !strings.Contains(r.out, "PR #13 already open") || strings.Contains(r.out, "/compare/") || r.called("pr close 13") || !r.called("pr close 10") {
		t.Fatalf("exit %d, prepared %v, gh calls %q: the second pass must commit to PR #13's branch, keep it, and close the older #10\n%s", r.code, r.prepared, r.gh, r.out)
	}
	// It commits on top of the PR's tip, the maintainer's fixup included, and
	// moves or deletes nothing of that branch.
	prTip := r.before["chore/brew-tap-v3.9.0"]
	if !slices.Contains(r.graphqlCalls(), "graphql createCommitOnBranch chore/brew-tap-v3.9.0 "+prTip) {
		t.Fatalf("gh calls %q: the commit was not written over PR #13's tip %s", r.gh, prTip)
	}
	for _, c := range r.graphqlCalls() {
		if strings.HasPrefix(c, "graphql updateRefs refs/heads/chore/brew-tap-v3.9.0 ") {
			t.Fatalf("the second pass rewrote PR #13's branch: %s", c)
		}
	}
	if parent := gittest.Run(t, r.origin, "rev-parse", "chore/brew-tap-v3.9.0^"); parent != prTip {
		t.Fatalf("the tap commit sits on %s, not on PR #13's tip %s", parent, prTip)
	}
	// The older PR's branch went too, from the tip the run read.
	if _, err := gittest.Try(r.origin, "rev-parse", "--verify", "--quiet", "refs/heads/chore/brew-tap-v3.8.1"); err == nil {
		t.Fatalf("PR #10's branch survived its close")
	}
}

// A fork's closed pull request named like a newer tag's branch is no
// maintainer turning that update down: the waiting branch still holds an
// older run.
func TestBrewTap_AForkClosedPRDoesNotTurnDownANewerBranch(t *testing.T) {
	r := runTap(t, tapWorld{published: "3.8.0", branches: []string{"v3.10.0"}, forkClosed: map[int]string{901: "chore/brew-tap-v3.10.0"}}, "v3.9.0")
	if r.code != 0 || r.prepared || len(r.graphqlCalls()) > 0 || !strings.Contains(r.out, "branch chore/brew-tap-v3.10.0 holds the tap for v3.10.0") {
		t.Fatalf("exit %d, prepared %v, gh calls %q: a fork's closed PR released the waiting v3.10.0 branch\n%s", r.code, r.prepared, r.gh, r.out)
	}
}

// A newer tag's branch still waiting for the maintainer who opens its PR is
// newer tap work too: a run for an older tag prepares nothing behind it.
func TestBrewTap_APreparedBranchForANewerTagHoldsAnOlderRun(t *testing.T) {
	r := runTap(t, tapWorld{published: "3.8.0", branches: []string{"v3.10.0"}}, "v3.9.0")
	if r.code != 0 || r.prepared || len(r.graphqlCalls()) > 0 || !strings.Contains(r.out, "branch chore/brew-tap-v3.10.0 holds the tap for v3.10.0") {
		t.Fatalf("exit %d, prepared %v, gh calls %q: a run for v3.9.0 went past the prepared v3.10.0 branch\n%s", r.code, r.prepared, r.gh, r.out)
	}
}

// A newer tag's branch whose PR a maintainer closed without merging holds
// nothing: the tap does not freeze behind a turned-down update.
func TestBrewTap_ATurnedDownNewerBranchDoesNotHoldTheTap(t *testing.T) {
	r := runTap(t, tapWorld{published: "3.8.0", branches: []string{"v3.10.0"}, closed: map[int]string{14: "chore/brew-tap-v3.10.0"}}, "v3.9.0")
	if r.code != 0 || !r.prepared || !strings.Contains(r.out, tapLink("v3.9.0")) {
		t.Fatalf("exit %d, prepared %v, gh calls %q: a turned-down v3.10.0 branch froze the tap\n%s", r.code, r.prepared, r.gh, r.out)
	}
}

// An older tag's branch still waiting for its PR is superseded: the run
// deletes it, from the tip it read, so nobody opens a PR that walks the tap
// back.
func TestBrewTap_ARunDeletesTheBranchOfAnOlderTagStillWaiting(t *testing.T) {
	r := runTap(t, tapWorld{published: "3.8.0", branches: []string{"v3.8.1"}}, "v3.9.0")
	if r.code != 0 || !r.prepared {
		t.Fatalf("exit %d, prepared %v: the v3.9.0 run failed\n%s", r.code, r.prepared, r.out)
	}
	deleted := false
	for _, c := range r.graphqlCalls() {
		f := strings.Fields(c)
		deleted = deleted || (len(f) == 5 && f[1] == "updateRefs" && f[2] == "refs/heads/chore/brew-tap-v3.8.1" && len(f[3]) == 40 && f[3] != strings.Repeat("0", 40) && f[4] == strings.Repeat("0", 40))
	}
	if !deleted || !strings.Contains(r.out, "deleting superseded tap branch chore/brew-tap-v3.8.1") {
		t.Fatalf("gh calls %q: the waiting v3.8.1 branch was not deleted from the tip the run read\n%s", r.gh, r.out)
	}
}

// A maintainer who pushes to a superseded PR's branch after the run read it
// keeps that push: the run closes the PR and deletes its branch from the tip
// it read only, which the push makes the API refuse. The other superseded
// branch still goes, and the run fails, naming the branch it left. Each
// branch takes the push in turn: the sweep reaches v3.8.1's first.
func TestBrewTap_ASupersededBranchPushedDuringTheRunIsKept(t *testing.T) {
	open := map[int]string{11: "chore/brew-tap-v3.9.0", 12: "chore/brew-tap-v3.8.1"}
	for _, moved := range []int{12, 11} {
		head := open[moved]
		t.Run(strings.TrimPrefix(head, "chore/brew-tap-"), func(t *testing.T) {
			r := runTap(t, tapWorld{published: "3.8.0", open: open, movedOnClose: []int{moved}}, "v3.10.0")
			subject, err := gittest.Try(r.origin, "log", "-1", "--format=%s", "refs/heads/"+head)
			if err != nil || strings.TrimSpace(subject) != "a maintainer's late push" {
				t.Fatalf("PR #%d's branch lost the push made after the run read it (tip %q, %v), gh calls %q\n%s", moved, subject, err, r.gh, r.out)
			}
			for number, other := range open {
				if number == moved {
					continue
				}
				if _, err := gittest.Try(r.origin, "rev-parse", "--verify", "--quiet", "refs/heads/"+other); err == nil {
					t.Fatalf("PR #%d's branch %s survived the sweep beside the kept %s\n%s", number, other, head, r.out)
				}
			}
			if !r.prepared || !strings.Contains(r.out, tapLink("v3.10.0")) || !r.called("pr close 11") || !r.called("pr close 12") {
				t.Fatalf("prepared %v, gh calls %q: the v3.10.0 run must commit its tap, print its link and close both older PRs\n%s", r.prepared, r.gh, r.out)
			}
			named := ""
			for _, line := range strings.Split(r.out, "\n") {
				if strings.Contains(line, "::error::superseded tap branches not deleted") {
					named = line
				}
			}
			if r.code == 0 || !strings.HasSuffix(named, ": "+head) {
				t.Fatalf("exit %d, error line %q: the run must fail naming %s alone\n%s", r.code, named, head, r.out)
			}
		})
	}
}

// An open tap PR's branch carries its own scripts/: pushed to without review,
// or prepared before main changed them. Right after `branch` has switched to
// it — before the update step runs — the work tree's scripts are still
// main's.
func TestBrewTap_AnOpenPRsBranchRunsMainsScripts(t *testing.T) {
	r := runTap(t, tapWorld{
		published: "3.8.0",
		open:      map[int]string{11: "chore/brew-tap-v3.9.0"},
		branchScripts: map[string]string{
			"scripts/update-brew-tap.sh":       "# the branch's update-brew-tap.sh\n",
			"scripts/ci/verify-release-cli.sh": "# the branch's verify-release-cli.sh\n",
			"scripts/brew-tap-pr.sh":           "# the branch's brew-tap-pr.sh\n",
		},
	}, "v3.9.0")
	if r.code != 0 || !strings.Contains(r.out, "on chore/brew-tap-v3.9.0, the branch of open PR #11") {
		t.Fatalf("exit %d: the run must build on the open PR's branch\n%s", r.code, r.out)
	}
	for rel, want := range tapMainScripts {
		if got := r.afterBranch[rel]; got != want {
			t.Errorf("the work tree's %s is %q after `branch`, want main's %q: the next steps would run the tap branch's copy", rel, got, want)
		}
	}
}
