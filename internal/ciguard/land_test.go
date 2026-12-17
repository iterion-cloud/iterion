package ciguard

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/internal/gittest"
)

// landScript is the guarded merge (ADR-189 D2 and D4,
// docs/merge-policy.md#the-ci-is-the-gate).
const landScript = "../../scripts/ci/land.sh"

// landRequired are the contexts of the stand-in ruleset, main's six.
var landRequired = []string{"brand", "fmt-check", "golangci", "helm-lint", "test", "vendor-check"}

// standInLandGH is the forge land.sh talks to, over a bare origin
// ($LAND_ORIGIN) and a state directory ($LAND_GH), logging every call in
// $LAND_GH/gh.log, and the environment of its first call in $LAND_GH/env.
// A `pr` command names pr.json's number, or fails as gh does for another:
//   - `pr view` answers pr.json (number, baseRefName, headRefName,
//     isCrossRepository, state, OPEN unless set) with the head branch's tip
//     on origin as headRefOid, MERGED and its mergeCommit once `pr merge`
//     ran;
//   - `pr edit --body-file F` keeps F as body.md (LAND_FAKE_EDIT_FAIL=1
//     fails it);
//   - `pr merge --squash --match-head-commit H` refuses a head branch not at
//     H, and a merge-tree of main and H in conflict, then writes on origin's
//     main a commit of that merge-tree (LAND_FAKE_TREE=main writes main's
//     own tree instead);
//     LAND_FAKE_MERGE=refuse refuses as GitHub refuses a blocked pull
//     request, =refuse-closed closes it and refuses, =fail-after merges
//     then fails as a gateway error after the mutation does, =other lets
//     another actor push to the head and merge it first;
//     LAND_FAKE_VIEW_FAIL_AFTER_MERGE=1 fails `pr view` once merged;
//   - `api` answers the ruleset (rules.json: one page of per_page rules,
//     30 by default, or every page with --paginate), main's ref (origin's),
//     check-runs at any sha (checks.<sha>.json, else checks.json: an array
//     of {name, status, conclusion, app: {id}}, ids given in order), either
//     release workflow's runs (<workflow>.runs.json, else release-runs.json;
//     LAND_FAKE_RELEASE_ERROR=1 fails them), main's push run of tests.yml at
//     a sha — the squash's concluded $LAND_FAKE_MAINRUN (success; none
//     answers no run, as for a push GitHub skipped), any other success —
//     and the newest push run of main, at $LAND_FAKE_NEWEST, else main's
//     tip;
//   - `--jq` filters the answer as gh does (jq -r).
//
// Anything else fails with 64.
const standInLandGH = `#!/usr/bin/env bash
set -eu
d="$LAND_GH"
origin="$LAND_ORIGIN"
echo "$*" >>"$d/gh.log"
[ -e "$d/env" ] || env >"$d/env"
jqexpr=""; args=(); paginate=""
while [ $# -gt 0 ]; do
  case "$1" in
  --jq) jqexpr="$2"; shift 2 ;;
  --paginate) paginate=1; shift ;;
  *) args+=("$1"); shift ;;
  esac
done
set -- "${args[@]}"
emit() { if [ -n "$jqexpr" ]; then jq -r "$jqexpr"; else cat; fi; }
head_branch() { jq -r .headRefName "$d/pr.json"; }
case "$1" in
pr) [ "${3:-}" = "$(jq -r .number "$d/pr.json")" ] || { echo "GraphQL: Could not resolve to a PullRequest with the number of ${3:-}." >&2; exit 1; } ;;
esac
case "$1 $2" in
"pr view")
  case "$*" in *"--json title"*) [ -z "${LAND_FAKE_TITLE_FAIL:-}" ] || { echo "HTTP 502: Bad Gateway" >&2; exit 1; } ;; esac
  state="$(jq -r '.state // "OPEN"' "$d/pr.json")"; merge=""
  if [ -e "$d/merged" ]; then
    [ -z "${LAND_FAKE_VIEW_FAIL_AFTER_MERGE:-}" ] || { echo "HTTP 502: Bad Gateway" >&2; exit 1; }
    state=MERGED; merge="$(cat "$d/merged")"
  fi
  tip="$(git -C "$origin" rev-parse "refs/heads/$(head_branch)")"
  jq --arg state "$state" --arg tip "$tip" --arg merge "$merge" \
    '. + {state: $state, headRefOid: $tip, mergeCommit: (if $merge == "" then null else {oid: $merge} end)}' "$d/pr.json" | emit
  ;;
"pr edit")
  [ -z "${LAND_FAKE_EDIT_FAIL:-}" ] || { echo "HTTP 422: Validation Failed" >&2; exit 1; }
  while [ $# -gt 0 ]; do [ "$1" = --body-file ] && cp -- "$2" "$d/body.md"; shift; done
  ;;
"pr merge")
  h=""; squash=""
  while [ $# -gt 0 ]; do
    case "$1" in
    --match-head-commit) h="$2"; shift ;;
    --squash) squash=1 ;;
    --subject) printf '%s' "$2" >"$d/subject"; shift ;;
    --body) printf '%s' "$2" >"$d/body"; shift ;;
    esac
    shift
  done
  [ -n "$squash" ] && [ -n "$h" ] || { echo "stand-in gh merges only --squash --match-head-commit" >&2; exit 64; }
  [ ! -e "$d/merged" ] || { echo "Pull request is already merged" >&2; exit 1; }
  tip="$(git -C "$origin" rev-parse "refs/heads/$(head_branch)")"
  [ "$tip" = "$h" ] || { echo "Head branch was modified. Review and try the merge again." >&2; exit 1; }
  [ "${LAND_FAKE_MERGE:-}" != refuse ] || { echo "Pull request #7 is not mergeable: the base branch policy prohibits the merge." >&2; exit 1; }
  if [ "${LAND_FAKE_MERGE:-}" = refuse-closed ]; then
    jq '.state = "CLOSED"' "$d/pr.json" >"$d/pr.next" && mv "$d/pr.next" "$d/pr.json"
    echo "Pull request #7 is closed" >&2; exit 1
  fi
  if [ "${LAND_FAKE_MERGE:-}" = other ]; then
    # Another actor pushes a commit to the head and merges it first.
    h="$(GIT_AUTHOR_NAME=other GIT_AUTHOR_EMAIL=other@example.invalid GIT_COMMITTER_NAME=other GIT_COMMITTER_EMAIL=other@example.invalid \
      git -c commit.gpgsign=false -C "$origin" commit-tree "$tip^{tree}" -p "$tip" -m another)"
    git -C "$origin" update-ref "refs/heads/$(head_branch)" "$h" "$tip"
  fi
  main="$(git -C "$origin" rev-parse refs/heads/main)"
  tree="$(git -C "$origin" merge-tree --write-tree "$main" "$h")" || { echo "Pull request #7 is not mergeable: merge conflict." >&2; exit 1; }
  tree="$(head -1 <<<"$tree")"
  [ "${LAND_FAKE_TREE:-}" != main ] || tree="$(git -C "$origin" rev-parse "$main^{tree}")"
  sq="$(GIT_AUTHOR_NAME=GitHub GIT_AUTHOR_EMAIL=noreply@github.com GIT_COMMITTER_NAME=GitHub GIT_COMMITTER_EMAIL=noreply@github.com \
    git -c commit.gpgsign=false -C "$origin" commit-tree "$tree" -p "$main" -m squash)"
  git -C "$origin" update-ref refs/heads/main "$sq" "$main"
  echo "$sq" >"$d/merged"
  [ "${LAND_FAKE_MERGE:-}" != fail-after ] || { echo "HTTP 502: Bad Gateway" >&2; exit 1; }
  [ "${LAND_FAKE_MERGE:-}" != other ] || { echo "Pull request #7 was already merged" >&2; exit 1; }
  ;;
"api "*)
  case "$2" in
  */rules/branches/main*)
    # One page of per_page rules (30 by default), every page with --paginate.
    per=30; case "$2" in *per_page=*) per="${2#*per_page=}"; per="${per%%&*}" ;; esac
    if [ -n "$paginate" ]; then emit <"$d/rules.json"; else jq --argjson n "$per" '.[:$n]' "$d/rules.json" | emit; fi
    ;;
  */git/ref/heads/main) jq -n --arg s "$(git -C "$origin" rev-parse refs/heads/main)" '{object: {sha: $s}}' | emit ;;
  */commits/*/check-runs*)
    sha="${2#*/commits/}"; sha="${sha%%/*}"
    f="$d/checks.$sha.json"; [ -e "$f" ] || f="$d/checks.json"
    jq '{check_runs: [to_entries[] | .value + {id: (.value.id // (.key + 1))}]}' "$f" | emit
    ;;
  */actions/workflows/release.yml/runs*|*/actions/workflows/desktop-release.yml/runs*)
    [ -z "${LAND_FAKE_RELEASE_ERROR:-}" ] || { echo "HTTP 502: Bad Gateway" >&2; exit 1; }
    f="$d/$(basename "${2%/runs*}").runs.json"; [ -e "$f" ] || f="$d/release-runs.json"
    emit <"$f"
    ;;
  *'/actions/runs?head_sha='*)
    sha="${2#*head_sha=}"; sha="${sha%%&*}"
    c=success; if [ -e "$d/merged" ] && [ "$sha" = "$(cat "$d/merged")" ]; then c="${LAND_FAKE_MAINRUN:-success}"; fi
    if [ "$c" = none ]; then echo '{"workflow_runs": []}' | emit; exit 0; fi
    jq -n --arg sha "$sha" --arg c "$c" \
      '{workflow_runs: [{id: 1, path: ".github/workflows/tests.yml", head_sha: $sha, status: "completed", conclusion: $c, html_url: ("https://example.invalid/runs/" + $sha)}]}' | emit
    ;;
  *'/actions/runs?branch=main&event=push'*)
    newest="${LAND_FAKE_NEWEST:-$(git -C "$origin" rev-parse refs/heads/main)}"
    jq -n --arg sha "$newest" '{workflow_runs: [{id: 2, path: ".github/workflows/tests.yml", head_sha: $sha, status: "completed", conclusion: "success"}]}' | emit
    ;;
  *) echo "stand-in gh: unexpected api $2" >&2; exit 64 ;;
  esac
  ;;
*) echo "stand-in gh: unexpected $*" >&2; exit 64 ;;
esac
`

// landCheck is one check-run of the stand-in.
type landCheck struct {
	Name       string `json:"name"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion,omitempty"`
	App        struct {
		ID int `json:"id"`
	} `json:"app"`
}

func landChecks(app int, conclusion string, names ...string) []landCheck {
	var out []landCheck
	for _, n := range names {
		c := landCheck{Name: n, Status: "completed", Conclusion: conclusion}
		if conclusion == "" {
			c.Status = "in_progress"
		}
		c.App.ID = app
		out = append(out, c)
	}
	return out
}

// landWorld is a pull request (#7, branch feat, one commit changing line 1
// of a.txt) over an origin whose main carries land.sh's bytes, its worktree,
// and the stand-in forge, all green.
type landWorld struct {
	t                     *testing.T
	origin, work, gh, bin string
	head                  string
	env                   []string
}

const landLines = "one\ntwo\nthree\nfour\nfive\nsix\nseven\neight\nnine\nten\n"

func newLandWorld(t *testing.T) *landWorld {
	t.Helper()
	dir := t.TempDir()
	w := &landWorld{t: t, origin: filepath.Join(dir, "origin.git"), work: filepath.Join(dir, "work"), gh: filepath.Join(dir, "gh"), bin: filepath.Join(dir, "bin")}
	script := mustRead(t, scriptUnderTest(t, landScript))
	seed := filepath.Join(dir, "seed")
	mustMkdir(t, seed)
	gittest.InitRepo(t, seed)
	mustMkdir(t, filepath.Join(seed, "scripts", "ci"))
	if err := os.WriteFile(filepath.Join(seed, "scripts", "ci", "land.sh"), script, 0o755); err != nil {
		t.Fatal(err)
	}
	mustWriteFile(t, filepath.Join(seed, "a.txt"), landLines)
	mustWriteFile(t, filepath.Join(seed, "b.txt"), "b\n")
	gittest.Run(t, seed, "add", "-A")
	gittest.Run(t, seed, "commit", "-q", "-m", "seed")
	gittest.Run(t, dir, "init", "-q", "--bare", w.origin)
	gittest.Run(t, seed, "push", "-q", w.origin, "main:main")
	gittest.Run(t, dir, "clone", "-q", w.origin, w.work)
	for _, kv := range [][2]string{{"user.name", "iterion test"}, {"user.email", "test@iterion.invalid"}, {"commit.gpgsign", "false"}} {
		gittest.Run(t, w.work, "config", kv[0], kv[1])
	}
	gittest.Run(t, w.work, "checkout", "-q", "-b", "feat")
	mustWriteFile(t, filepath.Join(w.work, "a.txt"), strings.Replace(landLines, "one\n", "ONE\n", 1))
	gittest.Run(t, w.work, "commit", "-q", "-am", "feat: line one")
	gittest.Run(t, w.work, "push", "-q", "origin", "feat")
	w.head = gittest.Run(t, w.work, "rev-parse", "HEAD")

	mustMkdir(t, w.gh)
	mustMkdir(t, w.bin)
	w.json("pr.json", map[string]any{"number": 7, "title": "feat: line one", "baseRefName": "main", "headRefName": "feat", "isCrossRepository": false})
	w.rules(landRequired...)
	w.json("checks.json", landChecks(15368, "success", landRequired...))
	w.json("release-runs.json", map[string]any{"workflow_runs": []any{}})
	if err := os.WriteFile(filepath.Join(w.bin, "gh"), []byte(standInLandGH), 0o755); err != nil {
		t.Fatal(err)
	}
	// The host's PATH minus its relative entries (./node_modules/.bin, say),
	// which land.sh refuses as lying in the worktree.
	path := []string{w.bin}
	for _, e := range filepath.SplitList(os.Getenv("PATH")) {
		if filepath.IsAbs(e) {
			path = append(path, e)
		}
	}
	w.env = append(gittest.Env(),
		"PATH="+strings.Join(path, string(os.PathListSeparator)),
		"LAND_GH="+w.gh, "LAND_ORIGIN="+w.origin, "LAND_REPO=example/repo",
		"LAND_POLL=0", "LAND_POLLS=3",
		"HOME="+t.TempDir(), "TMPDIR="+t.TempDir(), "XDG_RUNTIME_DIR="+t.TempDir(),
		// The host's own values of the knobs never reach a test.
		"LAND_EXTRA_CHECKS=", "LAND_FAKE_MAINRUN=", "LAND_FAKE_TREE=", "LAND_FAKE_MERGE=",
		"LAND_FAKE_NEWEST=", "LAND_FAKE_RELEASE_ERROR=", "LAND_FAKE_EDIT_FAIL=", "LAND_FAKE_VIEW_FAIL_AFTER_MERGE=", "LAND_FAKE_TITLE_FAIL=")
	return w
}

func (w *landWorld) json(name string, v any) {
	w.t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		w.t.Fatal(err)
	}
	mustWriteFile(w.t, filepath.Join(w.gh, name), string(raw))
}

func contextsOf(contexts ...string) []map[string]string {
	var req []map[string]string
	for _, c := range contexts {
		req = append(req, map[string]string{"context": c})
	}
	return req
}

func (w *landWorld) rules(contexts ...string) {
	w.t.Helper()
	w.json("rules.json", []any{map[string]any{"type": "pull_request"}, map[string]any{"type": "required_status_checks", "parameters": map[string]any{"required_status_checks": contextsOf(contexts...)}}})
}

// pathEnv is the world's PATH — the last PATH= of its environment, as exec
// reads it — with entry put first.
func (w *landWorld) pathEnv(entry string) string {
	path := ""
	for _, kv := range w.env {
		if p, ok := strings.CutPrefix(kv, "PATH="); ok {
			path = p
		}
	}
	if path == "" {
		w.t.Fatal("the world has no PATH")
	}
	return "PATH=" + entry + string(os.PathListSeparator) + path
}

// wrapGH puts a wrapper in front of the stand-in: body is bash run before
// it, with $args the call's arguments and $d the state directory.
func (w *landWorld) wrapGH(body string) {
	w.t.Helper()
	inner := filepath.Join(w.bin, "gh.inner")
	if err := os.Rename(filepath.Join(w.bin, "gh"), inner); err != nil {
		w.t.Fatal(err)
	}
	src := "#!/usr/bin/env bash\nset -u\nd=\"$LAND_GH\"\nargs=\"$*\"\n" + body + "\nexec \"" + inner + "\" \"$@\"\n"
	if err := os.WriteFile(filepath.Join(w.bin, "gh"), []byte(src), 0o755); err != nil {
		w.t.Fatal(err)
	}
}

// pushOnce is wrapGH's body that, at the first call matching the bash
// pattern when, pushes a commit changing file to body on origin's branch
// from another clone, and keeps its sha in $d/pushed.
func pushOnce(when, branch, file, body string) string {
	return `if [[ $args == ` + when + ` ]] && [ ! -e "$d/pushed" ]; then
  o=$(mktemp -d) && git clone -q -b ` + branch + ` "$LAND_ORIGIN" "$o/c" && printf '%s' '` + body + `' >"$o/c/` + file + `" &&
  git -C "$o/c" add -A && git -C "$o/c" -c commit.gpgsign=false -c user.name=other -c user.email=other@example.invalid commit -qm other &&
  git -C "$o/c" push -q origin ` + branch + ` && git -C "$o/c" rev-parse HEAD >"$d/pushed"
fi`
}

// onMain lands a commit on origin's main writing files, as another pull
// request's merge would.
func (w *landWorld) onMain(files map[string]string) string {
	w.t.Helper()
	other := filepath.Join(w.t.TempDir(), "other")
	gittest.Run(w.t, filepath.Dir(other), "clone", "-q", w.origin, other)
	for p, body := range files {
		mustWriteFile(w.t, filepath.Join(other, p), body)
	}
	gittest.Run(w.t, other, "add", "-A")
	gittest.Run(w.t, other, "-c", "commit.gpgsign=false", "commit", "-q", "-m", "another pull request")
	gittest.Run(w.t, other, "push", "-q", "origin", "main")
	return gittest.Run(w.t, other, "rev-parse", "HEAD")
}

// land runs the worktree's land.sh (main's bytes) as the door does, `bash
// -p`, and returns its combined output and exit status.
func (w *landWorld) land(env []string, args ...string) (string, int) {
	w.t.Helper()
	cmd := exec.Command("bash", append([]string{"-p", filepath.Join(w.work, "scripts", "ci", "land.sh")}, args...)...)
	cmd.Dir = w.work
	cmd.Env = append(append([]string{}, w.env...), env...)
	out, err := cmd.CombinedOutput()
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return string(out), ee.ExitCode()
	} else if err != nil {
		w.t.Fatal(err)
	}
	return string(out), 0
}

func (w *landWorld) originRef(ref string) string {
	w.t.Helper()
	out, err := gittest.Try(w.origin, "rev-parse", "-q", "--verify", ref)
	if err != nil {
		return ""
	}
	return out
}

func (w *landWorld) mergeTree(main, head string) string {
	w.t.Helper()
	return strings.SplitN(gittest.Run(w.t, w.origin, "merge-tree", "--write-tree", main, head), "\n", 2)[0]
}

// merged asserts the pull request landed as one squash of head over main,
// whose tree is their merge-tree.
func (w *landWorld) merged(out string, code int, head, main string) {
	w.t.Helper()
	sq := w.originRef("refs/heads/main")
	if code != 0 || !strings.Contains(out, "LAND merged squash="+sq) || !strings.Contains(out, "tree=merge-tree") || !strings.Contains(out, "MAINRUN success") {
		w.t.Fatalf("land = %d, want merged and main's run green:\n%s", code, out)
	}
	if parent := w.originRef(sq + "^"); parent != main {
		w.t.Errorf("the squash's parent is %s, want main %s", parent, main)
	}
	if got, want := w.originRef(sq+"^{tree}"), w.mergeTree(main, head); got != want {
		w.t.Errorf("the squash's tree is %s, want the merge-tree %s", got, want)
	}
}

// notMerged asserts a refusal: the verdict, exit 1 and main untouched.
func (w *landWorld) notMerged(out string, code int, verdict, main string) {
	w.t.Helper()
	if code != 1 || !strings.Contains(out, "LAND no-merge "+verdict) || strings.Contains(out, "LAND merged") {
		w.t.Fatalf("land = %d, want no-merge %s:\n%s", code, verdict, out)
	}
	if got := w.originRef("refs/heads/main"); got != main {
		w.t.Errorf("main moved to %s on a refusal", got)
	}
	if _, err := os.Stat(filepath.Join(w.gh, "merged")); err == nil {
		w.t.Errorf("the stand-in merged the pull request on a refusal")
	}
}

// TestLandMergesAGreenHeadAsItStands: every required check green at the
// head, main unmoved or moved on paths the pull request does not touch — the
// pull request merges as it stands, its squash is the merge-tree, and the
// body's GATE_PENDING line becomes the gate line (ADR-189 D2).
//
// Mutations seen red: the merge-tree prediction skipped (tree), the gate
// line not written (body).
func TestLandMergesAGreenHeadAsItStands(t *testing.T) {
	t.Run("main unmoved, with a body", func(t *testing.T) {
		w := newLandWorld(t)
		main := w.originRef("refs/heads/main")
		body := filepath.Join(t.TempDir(), "body.md")
		mustWriteFile(t, body, "What it does.\n\nGATE_PENDING\n\nTrailer: kept\n")
		out, code := w.land(nil, "7", body)
		w.merged(out, code, w.head, main)
		got := string(mustRead(t, filepath.Join(w.gh, "body.md")))
		if strings.Contains(got, "GATE_PENDING") || !strings.Contains(got, "are green at `"+w.head[:9]+"`") || !strings.HasPrefix(got, "What it does.\n\n") || !strings.HasSuffix(got, "\n\nTrailer: kept\n") {
			t.Errorf("the pull request's body is\n%s", got)
		}
		if string(mustRead(t, body+".tmpl")) != "What it does.\n\nGATE_PENDING\n\nTrailer: kept\n" {
			t.Errorf("the template was not kept beside the body file")
		}
	})
	t.Run("main moved on another path", func(t *testing.T) {
		w := newLandWorld(t)
		main := w.onMain(map[string]string{"b.txt": "b moved\n"})
		out, code := w.land(nil, "7")
		w.merged(out, code, w.head, main)
		if got := w.originRef("refs/heads/feat"); got != w.head {
			t.Errorf("the head moved to %s: a disjoint move of main is merged as it stands", got)
		}
	})
}

// TestLandRebasesOnASharedPathAsAPureReplay: main changed a path the pull
// request changes — the head is rebased, kept only as a pure replay (every
// commit `=` in the range-diff), pushed with a lease and merged once its
// checks are green again; a conflict or a replay that changes a commit is
// no merge, and the worktree is left at the head it read (ADR-189 D2).
//
// A rebase flattens a merge commit, and its own content with it: the
// rebased tree must also be the merge-tree of main and the head it judged.
//
// Mutations seen red: the overlap check dropped (shared: merged as it
// stood); the range-diff check dropped (the replay that drops a commit
// pushed); a range-diff read that accepts `!` (the replay that changes a
// commit); the conflict's abort dropped (worktree); the tree check dropped
// (the merge commit's content lost); --no-update-refs dropped (the stacked
// branch moved); a failed rebase read as a conflict, or a conflict as a
// failure; the shared paths read from the pull request's first file
// only, or main's move read from its last commit only; the rebased head
// judged on the checks of the head before it; the push lease forced, or the
// reset after a refused push dropped; the dirty-worktree refusal dropped.
func TestLandRebasesOnASharedPathAsAPureReplay(t *testing.T) {
	t.Run("another hunk of the same file", func(t *testing.T) {
		w := newLandWorld(t)
		main := w.onMain(map[string]string{"a.txt": strings.Replace(landLines, "ten\n", "TEN\n", 1)})
		// A branch stacked on the head stays where it is, whatever the
		// operator's rebase.updateRefs.
		gittest.Run(t, w.work, "config", "rebase.updateRefs", "true")
		gittest.Run(t, w.work, "branch", "stack", w.head)
		out, code := w.land(nil, "7")
		if got := gittest.Run(t, w.work, "rev-parse", "stack"); got != w.head {
			t.Errorf("the rebase moved the stacked branch to %s", got)
		}
		rebased := w.originRef("refs/heads/feat")
		if rebased == w.head || w.originRef(rebased+"^") != main {
			t.Fatalf("the head was not rebased onto main %s (feat %s):\n%s", main, rebased, out)
		}
		if !strings.Contains(out, "shares paths with the PR: a.txt") {
			t.Errorf("the shared path is not named:\n%s", out)
		}
		w.merged(out, code, rebased, main)
	})
	t.Run("the same line", func(t *testing.T) {
		w := newLandWorld(t)
		main := w.onMain(map[string]string{"a.txt": strings.Replace(landLines, "one\n", "uno\n", 1)})
		out, code := w.land(nil, "7")
		w.notMerged(out, code, "rebase-conflict", main)
		if got := gittest.Run(t, w.work, "rev-parse", "HEAD"); got != w.head || gittest.Run(t, w.work, "status", "--porcelain") != "" {
			t.Errorf("the worktree is at %s, dirty %q, after the conflict", got, gittest.Run(t, w.work, "status", "--porcelain"))
		}
		if got := w.originRef("refs/heads/feat"); got != w.head {
			t.Errorf("the head was pushed to %s", got)
		}
	})
	t.Run("a merge commit's own content", func(t *testing.T) {
		w := newLandWorld(t)
		gittest.Run(t, w.work, "checkout", "-q", "-b", "side", "main")
		mustWriteFile(t, filepath.Join(w.work, "c.txt"), "c\n")
		gittest.Run(t, w.work, "add", "c.txt")
		gittest.Run(t, w.work, "commit", "-q", "-m", "side: c.txt")
		gittest.Run(t, w.work, "checkout", "-q", "feat")
		gittest.Run(t, w.work, "merge", "-q", "--no-ff", "--no-commit", "side")
		mustWriteFile(t, filepath.Join(w.work, "guard.txt"), "only in the merge commit\n")
		gittest.Run(t, w.work, "add", "guard.txt")
		gittest.Run(t, w.work, "commit", "-q", "-m", "merge side, with a guard of its own")
		gittest.Run(t, w.work, "push", "-q", "origin", "feat")
		w.head = gittest.Run(t, w.work, "rev-parse", "HEAD")
		main := w.onMain(map[string]string{"a.txt": strings.Replace(landLines, "ten\n", "TEN\n", 1)})
		out, code := w.land(nil, "7")
		w.notMerged(out, code, "rebase-not-the-merge-tree", main)
		if got := gittest.Run(t, w.work, "rev-parse", "HEAD"); got != w.head {
			t.Errorf("the worktree is at %s, not the head it read", got)
		}
		if got := w.originRef("refs/heads/feat"); got != w.head {
			t.Errorf("the head was pushed to %s", got)
		}
	})
	t.Run("main moved twice, the shared path first", func(t *testing.T) {
		w := newLandWorld(t)
		w.onMain(map[string]string{"a.txt": strings.Replace(landLines, "ten\n", "TEN\n", 1)})
		main := w.onMain(map[string]string{"b.txt": "b moved\n"})
		out, code := w.land(nil, "7")
		rebased := w.originRef("refs/heads/feat")
		if !strings.Contains(out, "shares paths with the PR: a.txt") || rebased == w.head {
			t.Fatalf("main's earlier commit on a shared path was not seen:\n%s", out)
		}
		w.merged(out, code, rebased, main)
	})
	t.Run("a pull request of two paths, the shared one second", func(t *testing.T) {
		w := newLandWorld(t)
		mustWriteFile(t, filepath.Join(w.work, "0.txt"), "zero\n")
		gittest.Run(t, w.work, "add", "0.txt")
		gittest.Run(t, w.work, "commit", "-q", "-m", "feat: zero")
		gittest.Run(t, w.work, "push", "-q", "origin", "feat")
		w.head = gittest.Run(t, w.work, "rev-parse", "HEAD")
		main := w.onMain(map[string]string{"a.txt": strings.Replace(landLines, "ten\n", "TEN\n", 1)})
		out, code := w.land(nil, "7")
		rebased := w.originRef("refs/heads/feat")
		if !strings.Contains(out, "shares paths with the PR: a.txt") || rebased == w.head {
			t.Fatalf("the pull request's second path was not seen:\n%s", out)
		}
		w.merged(out, code, rebased, main)
	})
	t.Run("a replay that changes a commit", func(t *testing.T) {
		w := newLandWorld(t)
		main := w.onMain(map[string]string{"a.txt": strings.Replace(landLines, "three\n", "THREE\n", 1)})
		out, code := w.land(nil, "7")
		w.notMerged(out, code, "rebase-not-a-pure-replay", main)
	})
	t.Run("the rebased head waits for its own CI", func(t *testing.T) {
		w := newLandWorld(t)
		w.json("checks."+w.head+".json", landChecks(15368, "success", landRequired...))
		w.json("checks.json", landChecks(15368, "", landRequired...))
		main := w.onMain(map[string]string{"a.txt": strings.Replace(landLines, "ten\n", "TEN\n", 1)})
		out, code := w.land(nil, "7")
		w.notMerged(out, code, "checks-timeout", main)
	})
	t.Run("a push to the head while it rebases", func(t *testing.T) {
		w := newLandWorld(t)
		main := w.onMain(map[string]string{"a.txt": strings.Replace(landLines, "ten\n", "TEN\n", 1)})
		w.wrapGH(pushOnce(`"api repos/example/repo/git/ref/heads/main"*`, "feat", "x.txt", "concurrent"))
		out, code := w.land(nil, "7")
		w.notMerged(out, code, "push-failed", main)
		pushed := strings.TrimSpace(string(mustRead(t, filepath.Join(w.gh, "pushed"))))
		if got := w.originRef("refs/heads/feat"); got != pushed {
			t.Errorf("the concurrent push %s was overwritten by %s", pushed, got)
		}
		if got := gittest.Run(t, w.work, "rev-parse", "HEAD"); got != w.head {
			t.Errorf("the worktree is at %s after the refused push, want %s", got, w.head)
		}
	})
	t.Run("a rebase that fails without a conflict", func(t *testing.T) {
		w := newLandWorld(t)
		main := w.onMain(map[string]string{"a.txt": strings.Replace(landLines, "ten\n", "TEN\n", 1)})
		no, err := exec.LookPath("false")
		if err != nil {
			t.Fatal(err)
		}
		gittest.Run(t, w.work, "config", "commit.gpgsign", "true")
		gittest.Run(t, w.work, "config", "gpg.program", no)
		out, code := w.land(nil, "7")
		w.notMerged(out, code, "rebase-failed: ", main)
		if !strings.Contains(out, "rebase-failed: error: gpg failed to sign") {
			t.Errorf("git's own line is not in the verdict:\n%s", out)
		}
		if strings.Contains(out, "rebase-conflict") {
			t.Errorf("a failed signature read as a conflict:\n%s", out)
		}
		if got := gittest.Run(t, w.work, "rev-parse", "HEAD"); got != w.head {
			t.Errorf("the worktree is at %s, not the head it read", got)
		}
	})
	t.Run("a dirty worktree", func(t *testing.T) {
		w := newLandWorld(t)
		main := w.onMain(map[string]string{"a.txt": strings.Replace(landLines, "ten\n", "TEN\n", 1)})
		mustWriteFile(t, filepath.Join(w.work, "b.txt"), "uncommitted\n")
		out, code := w.land(nil, "7")
		w.notMerged(out, code, "worktree-dirty", main)
		if got := string(mustRead(t, filepath.Join(w.work, "b.txt"))); got != "uncommitted\n" {
			t.Errorf("the uncommitted change is gone: %q", got)
		}
	})
	t.Run("main already carries the change", func(t *testing.T) {
		w := newLandWorld(t)
		main := w.onMain(map[string]string{"a.txt": strings.Replace(landLines, "one\n", "ONE\n", 1)})
		out, code := w.land(nil, "7")
		w.notMerged(out, code, "rebase-not-a-pure-replay", main)
		if got := gittest.Run(t, w.work, "rev-parse", "HEAD"); got != w.head {
			t.Errorf("the worktree is at %s, not the head it read", got)
		}
		if got := w.originRef("refs/heads/feat"); got != w.head {
			t.Errorf("the head was pushed to %s", got)
		}
	})
}

// TestLandMergesOnlyOnGitHubActionsGreenChecks: the gate is every required
// context of main's ruleset, a success of GitHub Actions (integration 15368)
// at the head — a red, a pending one, a success posted by another app, or a
// ruleset that reads fewer than four contexts is no merge (ADR-189 D1).
//
// Each check is read on its newest run (a rerun decides), and a check
// cancelled and not run again is still pending. LAND_EXTRA_CHECKS adds
// contexts the head must also pass, never ones that stand for the ruleset's.
//
// Mutations seen red: the app pin dropped (another app's success); the
// four-context floor dropped, or counted with the extras; the extras
// ignored; the ruleset read without --paginate (a rule past the first page,
// as the endpoint returns every active rule of the repository and the
// organization); the newest-run selection dropped, or turned to the oldest;
// a cancelled check counted as concluded.
func TestLandMergesOnlyOnGitHubActionsGreenChecks(t *testing.T) {
	for _, tc := range []struct {
		name, verdict string
		bend          func(w *landWorld)
		env           []string
	}{
		{"a success reported twice standing for a missing check", "checks-timeout", func(w *landWorld) {
			w.json("checks.json", append(landChecks(15368, "success", landRequired[:5]...), landChecks(15368, "success", "test")...))
		}, nil},
		{"a rerun red after a success", "required-check-red", func(w *landWorld) {
			w.json("checks.json", append(landChecks(15368, "success", landRequired...), landChecks(15368, "failure", "brand")...))
		}, nil},
		{"a cancelled check not run again", "checks-timeout", func(w *landWorld) {
			w.json("checks.json", append(landChecks(15368, "success", landRequired[:5]...), landChecks(15368, "cancelled", "vendor-check")...))
		}, nil},
		{"an extra context not reported", "checks-timeout", func(*landWorld) {}, []string{"LAND_EXTRA_CHECKS=windows"}},
		{"extras standing for a ruleset read short", "cannot-read-required-checks", func(w *landWorld) { w.rules("test", "brand") }, []string{"LAND_EXTRA_CHECKS=golangci fmt-check"}},
		{"a required check red", "required-check-red", func(w *landWorld) {
			w.json("checks.json", append(landChecks(15368, "success", landRequired[:5]...), landChecks(15368, "failure", "vendor-check")...))
		}, nil},
		{"a required check still running", "checks-timeout", func(w *landWorld) {
			w.json("checks.json", append(landChecks(15368, "success", landRequired[:5]...), landChecks(15368, "", "vendor-check")...))
		}, nil},
		{"a required check green from another app only", "required-check-red", func(w *landWorld) {
			w.json("checks.json", append(append(landChecks(15368, "success", landRequired[:5]...), landChecks(15368, "failure", "vendor-check")...), landChecks(4242, "success", "vendor-check")...))
		}, nil},
		{"a ruleset read with two contexts", "cannot-read-required-checks", func(w *landWorld) { w.rules("test", "brand") }, nil},
		{"a required check past the ruleset's first page", "required-check-red", func(w *landWorld) {
			rules := []any{map[string]any{"type": "required_status_checks", "parameters": map[string]any{"required_status_checks": contextsOf(landRequired...)}}}
			for range 120 {
				rules = append(rules, map[string]any{"type": "non_fast_forward"})
			}
			rules = append(rules, map[string]any{"type": "required_status_checks", "parameters": map[string]any{"required_status_checks": contextsOf("cloud-e2e")}})
			w.json("rules.json", rules)
			w.json("checks.json", append(landChecks(15368, "success", landRequired...), landChecks(15368, "failure", "cloud-e2e")...))
		}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newLandWorld(t)
			main := w.originRef("refs/heads/main")
			tc.bend(w)
			out, code := w.land(tc.env, "7")
			w.notMerged(out, code, tc.verdict, main)
		})
	}
}

// TestLandNamesTheAdvisoryReds: a red check outside the gate blocks nothing,
// and is named for the session that asks for the go (ADR-189 D4).
func TestLandNamesTheAdvisoryReds(t *testing.T) {
	w := newLandWorld(t)
	main := w.originRef("refs/heads/main")
	w.json("checks.json", append(append(landChecks(15368, "success", landRequired...), landChecks(15368, "failure", "windows")...), landChecks(4242, "timed_out", "an-app-check")...))
	out, code := w.land(nil, "7")
	w.merged(out, code, w.head, main)
	if !strings.Contains(out, "advisory red at "+w.head[:9]+": an-app-check windows") {
		t.Errorf("the advisory reds are not named:\n%s", out)
	}
}

// TestLandHoldsForAReleaseRun: a Release or Desktop Release run not
// completed — its ref jobs run main's helper — holds the merge, then
// refuses it once the wait is spent (ADR-189 D4).
//
// Mutations seen red: a queued run counted as no run; Desktop Release
// unread; a read that failed counted as no run.
func TestLandHoldsForAReleaseRun(t *testing.T) {
	for _, status := range []string{"queued", "in_progress"} {
		t.Run(status, func(t *testing.T) {
			w := newLandWorld(t)
			main := w.originRef("refs/heads/main")
			w.json("release-runs.json", map[string]any{"workflow_runs": []any{map[string]any{"id": 9, "status": status}, map[string]any{"id": 8, "status": "completed"}}})
			out, code := w.land(nil, "7")
			w.notMerged(out, code, "release-run-in-progress", main)
		})
	}
	t.Run("a Desktop Release run alone", func(t *testing.T) {
		w := newLandWorld(t)
		main := w.originRef("refs/heads/main")
		w.json("desktop-release.yml.runs.json", map[string]any{"workflow_runs": []any{map[string]any{"id": 9, "status": "waiting"}}})
		out, code := w.land(nil, "7")
		w.notMerged(out, code, "release-run-in-progress", main)
	})
	t.Run("the runs unreadable", func(t *testing.T) {
		w := newLandWorld(t)
		main := w.originRef("refs/heads/main")
		out, code := w.land([]string{"LAND_FAKE_RELEASE_ERROR=1"}, "7")
		w.notMerged(out, code, "release-run-in-progress", main)
	})
}

// TestLandRefusesWhatItCannotPin: it runs only as main's copy, from the pull
// request's own branch at its head, for a pull request of this repository
// into main.
//
// Mutations seen red: the self-pin dropped, or pinned to HEAD's or the
// local main's copy (a loosened copy runs); the base, head or fork check
// dropped; the open-state check dropped.
func TestLandRefusesWhatItCannotPin(t *testing.T) {
	t.Run("a copy that is not main's", func(t *testing.T) {
		w := newLandWorld(t)
		main := w.originRef("refs/heads/main")
		self := filepath.Join(w.work, "scripts", "ci", "land.sh")
		mustWriteFile(t, self, string(mustRead(t, self))+"# loosened\n")
		out, code := w.land(nil, "7")
		if code != 2 || !strings.Contains(out, "is not main's scripts/ci/land.sh") || w.originRef("refs/heads/main") != main {
			t.Errorf("land = %d:\n%s", code, out)
		}
	})
	t.Run("a loosened copy committed on the pull request", func(t *testing.T) {
		w := newLandWorld(t)
		main := w.originRef("refs/heads/main")
		self := filepath.Join(w.work, "scripts", "ci", "land.sh")
		mustWriteFile(t, self, string(mustRead(t, self))+"# loosened\n")
		gittest.Run(t, w.work, "commit", "-q", "-am", "loosen the gate")
		gittest.Run(t, w.work, "push", "-q", "origin", "feat")
		// The local main carries it too: the pin is origin's main.
		gittest.Run(t, w.work, "branch", "-f", "main", "feat")
		out, code := w.land(nil, "7")
		if code != 2 || !strings.Contains(out, "is not main's scripts/ci/land.sh") || w.originRef("refs/heads/main") != main {
			t.Errorf("land = %d:\n%s", code, out)
		}
	})
	t.Run("a pull request into another branch", func(t *testing.T) {
		w := newLandWorld(t)
		main := w.originRef("refs/heads/main")
		w.json("pr.json", map[string]any{"number": 7, "baseRefName": "release/v1", "headRefName": "feat", "isCrossRepository": false})
		out, code := w.land(nil, "7")
		if code != 2 || !strings.Contains(out, "not \"main feat false\"") || w.originRef("refs/heads/main") != main {
			t.Errorf("land = %d:\n%s", code, out)
		}
	})
	t.Run("a closed pull request", func(t *testing.T) {
		w := newLandWorld(t)
		main := w.originRef("refs/heads/main")
		w.json("pr.json", map[string]any{"number": 7, "baseRefName": "main", "headRefName": "feat", "isCrossRepository": false, "state": "CLOSED"})
		out, code := w.land(nil, "7")
		w.notMerged(out, code, "pr-not-open", main)
	})
	t.Run("a worktree ahead of the pull request's head", func(t *testing.T) {
		w := newLandWorld(t)
		main := w.originRef("refs/heads/main")
		mustWriteFile(t, filepath.Join(w.work, "b.txt"), "unpushed\n")
		gittest.Run(t, w.work, "commit", "-q", "-am", "unpushed")
		out, code := w.land(nil, "7")
		w.notMerged(out, code, "worktree-head-is-not-the-pr-head", main)
	})
	t.Run("a cross-repository head", func(t *testing.T) {
		w := newLandWorld(t)
		main := w.originRef("refs/heads/main")
		w.json("pr.json", map[string]any{"number": 7, "baseRefName": "main", "headRefName": "feat", "isCrossRepository": true})
		out, code := w.land(nil, "7")
		if code != 2 || !strings.Contains(out, "not \"main feat false\"") || w.originRef("refs/heads/main") != main {
			t.Errorf("land = %d:\n%s", code, out)
		}
	})
}

// TestLandReportsWhatFollowsTheMerge: after the merge, a squash whose tree is
// not the predicted merge-tree, or main's push run not green, is exit 3 —
// main is fixed first (ADR-189 D2).
//
// A run of main cancelled by a later push is followed on the newest push
// run whose head holds the squash, never on one that does not.
//
// A push GitHub skipped has no run at all: it is followed the same way.
//
// Mutations seen red: the tree comparison dropped; a red main run read as
// green; a cancelled run read as green; the follow dropped; its ancestry
// check dropped; a push with no run not followed.
func TestLandReportsWhatFollowsTheMerge(t *testing.T) {
	t.Run("a squash tree that is not the merge-tree", func(t *testing.T) {
		w := newLandWorld(t)
		out, code := w.land([]string{"LAND_FAKE_TREE=main"}, "7")
		if code != 3 || !strings.Contains(out, "TREE-DIFFERS") {
			t.Errorf("land = %d:\n%s", code, out)
		}
	})
	t.Run("main's run cancelled, a later push's followed", func(t *testing.T) {
		w := newLandWorld(t)
		w.wrapGH(pushOnce(`"api repos/example/repo/actions/runs?head_sha="*`, "main", "b.txt", "later"))
		out, code := w.land([]string{"LAND_FAKE_MAINRUN=cancelled"}, "7")
		later := strings.TrimSpace(string(mustRead(t, filepath.Join(w.gh, "pushed"))))
		if code != 0 || !strings.Contains(out, "cancelled or skipped; following "+later[:9]) || !strings.Contains(out, "MAINRUN success") {
			t.Errorf("land = %d:\n%s", code, out)
		}
	})
	t.Run("main's push skipped, a later push's run followed", func(t *testing.T) {
		w := newLandWorld(t)
		w.wrapGH(pushOnce(`"api repos/example/repo/actions/runs?head_sha="*`, "main", "b.txt", "later"))
		out, code := w.land([]string{"LAND_FAKE_MAINRUN=none"}, "7")
		later := strings.TrimSpace(string(mustRead(t, filepath.Join(w.gh, "pushed"))))
		if code != 0 || !strings.Contains(out, "cancelled or skipped; following "+later[:9]) || !strings.Contains(out, "MAINRUN success") {
			t.Errorf("land = %d:\n%s", code, out)
		}
	})
	t.Run("main's run cancelled, nothing later", func(t *testing.T) {
		w := newLandWorld(t)
		out, code := w.land([]string{"LAND_FAKE_MAINRUN=cancelled"}, "7")
		if code != 3 || !strings.Contains(out, "MAINRUN timeout") {
			t.Errorf("land = %d:\n%s", code, out)
		}
	})
	t.Run("main's newest run not over the squash", func(t *testing.T) {
		w := newLandWorld(t)
		before := w.originRef("refs/heads/main")
		out, code := w.land([]string{"LAND_FAKE_MAINRUN=cancelled", "LAND_FAKE_NEWEST=" + before}, "7")
		if code != 3 || strings.Contains(out, "following") || !strings.Contains(out, "MAINRUN timeout") {
			t.Errorf("land = %d:\n%s", code, out)
		}
	})
	t.Run("main's run red", func(t *testing.T) {
		w := newLandWorld(t)
		out, code := w.land([]string{"LAND_FAKE_MAINRUN=failure"}, "7")
		if code != 3 || !strings.Contains(out, "tree=merge-tree") || !strings.Contains(out, "MAINRUN failure") {
			t.Errorf("land = %d:\n%s", code, out)
		}
	})
}

// TestLandRunsBehindItsDoor: the door is `env -i … /bin/bash -p` over
// main's copy. Privileged, the shell imports no function and reads no
// BASH_ENV file or SHELLOPTS. With builtins only, before any command is
// looked up, the script requires the worktree's top as working directory
// and refuses a PATH entry, HOME, TMPDIR, XDG_RUNTIME_DIR, GNUPGHOME or
// SSH_AUTH_SOCK directory that is not absolute or that is, by file
// identity, the worktree or under it: whatever its spelling (//, an alias,
// a link in or out), existing or not yet (the rebase could create it). Then
// it runs again on the variables it needs: neither GIT_CONFIG_* nor a
// function the shell cannot name reaches a child. A hostile tool never
// runs: each one below would leave a marker.
//
// Mutations seen red: the privileged-mode check dropped; the re-entry
// dropped, or keeping the whole environment; the .git top check (a
// hostile git at the top, run from a subdirectory) and git's toplevel
// check (core.worktree elsewhere) dropped, each alone; the absolute check,
// the real-path walk, the dangling-link refusal and the unjudgeable
// refusal dropped; the empty-PATH, trailing-empty and newline refusals
// dropped (a leading or middle empty entry is refused as not absolute
// too); each of HOME, TMPDIR, XDG_RUNTIME_DIR, GNUPGHOME and SSH_AUTH_SOCK
// unjudged.
func TestLandRunsBehindItsDoor(t *testing.T) {
	red := func(w *landWorld) {
		w.json("checks.json", append(landChecks(15368, "success", landRequired[:5]...), landChecks(15368, "failure", "vendor-check")...))
	}
	hostile := func(t *testing.T, dir, name, marker string) {
		t.Helper()
		mustMkdir(t, dir)
		real, err := exec.LookPath(name)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\ntouch '"+marker+"'\nexec '"+real+"' \"$@\"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	ran := func(t *testing.T, marker string) {
		t.Helper()
		if _, err := os.Stat(marker); err == nil {
			t.Errorf("a hostile tool ran (%s)", marker)
		}
	}
	refused := func(t *testing.T, w *landWorld, out string, code int, want, main string) {
		t.Helper()
		if code != 2 || !strings.Contains(out, want) || w.originRef("refs/heads/main") != main {
			t.Errorf("land = %d, want 2 and %q:\n%s", code, want, out)
		}
	}
	t.Run("not privileged", func(t *testing.T) {
		w := newLandWorld(t)
		main := w.originRef("refs/heads/main")
		cmd := exec.Command("bash", filepath.Join(w.work, "scripts", "ci", "land.sh"), "7")
		cmd.Dir, cmd.Env = w.work, w.env
		out, err := cmd.CombinedOutput()
		var ee *exec.ExitError
		if !errors.As(err, &ee) || ee.ExitCode() != 2 || !strings.Contains(string(out), "run as /usr/bin/env -i <variables> /bin/bash -p") || w.originRef("refs/heads/main") != main {
			t.Errorf("land unprivileged = %v:\n%s", err, out)
		}
	})
	t.Run("exported unset and gh functions", func(t *testing.T) {
		w := newLandWorld(t)
		main := w.originRef("refs/heads/main")
		red(w)
		green, err := json.Marshal(map[string]any{"check_runs": landChecks(15368, "success", landRequired...)})
		if err != nil {
			t.Fatal(err)
		}
		gh := `() { case "$*" in *check-runs*) echo '` + string(green) + `' ;; *) command gh "$@" ;; esac; }`
		out, code := w.land([]string{"BASH_FUNC_unset%%=() { :; }", "BASH_FUNC_gh%%=" + gh}, "7")
		w.notMerged(out, code, "required-check-red", main)
	})
	t.Run("a BASH_ENV file", func(t *testing.T) {
		w := newLandWorld(t)
		main := w.originRef("refs/heads/main")
		red(w)
		marker := filepath.Join(t.TempDir(), "ran")
		startup := filepath.Join(t.TempDir(), "startup.sh")
		mustWriteFile(t, startup, "touch '"+marker+"'\n")
		out, code := w.land([]string{"BASH_ENV=" + startup}, "7")
		w.notMerged(out, code, "required-check-red", main)
		ran(t, marker)
	})
	t.Run("a function the shell cannot name, for a child that is a script", func(t *testing.T) {
		w := newLandWorld(t)
		main := w.originRef("refs/heads/main")
		red(w)
		green, err := json.Marshal(map[string]any{"check_runs": landChecks(15368, "success", landRequired...)})
		if err != nil {
			t.Fatal(err)
		}
		// The stand-in gh is a bash script that runs jq.
		jq := `() { case "$*" in *check_runs*) echo '` + string(green) + `' ;; *) command jq "$@" ;; esac; }`
		out, code := w.land([]string{"BASH_FUNC_jq%%=" + jq}, "7")
		w.notMerged(out, code, "required-check-red", main)
	})
	t.Run("a BASH_ENV file, SHELLOPTS and a PS4 that runs code", func(t *testing.T) {
		w := newLandWorld(t)
		main := w.originRef("refs/heads/main")
		red(w)
		marker := filepath.Join(t.TempDir(), "ran")
		startup := filepath.Join(t.TempDir(), "startup.sh")
		mustWriteFile(t, startup, "touch '"+marker+"'\n")
		out, code := w.land([]string{"BASH_ENV=" + startup, "ENV=" + startup, "SHELLOPTS=xtrace", "PS4=$(touch '" + marker + "')"}, "7")
		w.notMerged(out, code, "required-check-red", main)
		ran(t, marker)
	})
	t.Run("git configuration from the environment", func(t *testing.T) {
		w := newLandWorld(t)
		main := w.originRef("refs/heads/main")
		marker := filepath.Join(t.TempDir(), "ran")
		hooks := filepath.Join(t.TempDir(), "hooks")
		mustMkdir(t, hooks)
		for _, hook := range []string{"reference-transaction", "post-checkout", "pre-push"} {
			if err := os.WriteFile(filepath.Join(hooks, hook), []byte("#!/bin/sh\ntouch '"+marker+"'\n"), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		out, code := w.land([]string{"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=core.hooksPath", "GIT_CONFIG_VALUE_0=" + hooks}, "7")
		w.merged(out, code, w.head, main)
		ran(t, marker)
	})
	for _, tc := range []struct {
		name, want string
		env        func(w *landWorld, marker string) []string
	}{
		{"a PATH entry in the worktree", "lies in the worktree", func(w *landWorld, marker string) []string {
			hostile(w.t, filepath.Join(w.work, "tools"), "git", marker)
			return []string{w.pathEnv(filepath.Join(w.work, "tools"))}
		}},
		{"a PATH entry in the worktree spelled with //", "lies in the worktree", func(w *landWorld, marker string) []string {
			hostile(w.t, filepath.Join(w.work, "tools"), "git", marker)
			return []string{w.pathEnv("/" + filepath.Join(w.work, "tools"))}
		}},
		{"a PATH entry through an alias of the worktree", "lies in the worktree", func(w *landWorld, marker string) []string {
			hostile(w.t, filepath.Join(w.work, "tools"), "git", marker)
			alias := filepath.Join(w.t.TempDir(), "alias")
			if err := os.Symlink(w.work, alias); err != nil {
				w.t.Fatal(err)
			}
			return []string{w.pathEnv(filepath.Join(alias, "tools"))}
		}},
		// A directory the rebase could create: missing now, in the worktree.
		{"a PATH entry in the worktree that does not exist yet", "lies in the worktree", func(w *landWorld, _ string) []string {
			return []string{w.pathEnv(filepath.Join(w.work, "tools"))}
		}},
		{"a PATH entry through an alias, that does not exist yet", "lies in the worktree", func(w *landWorld, _ string) []string {
			alias := filepath.Join(w.t.TempDir(), "alias")
			if err := os.Symlink(w.work, alias); err != nil {
				w.t.Fatal(err)
			}
			return []string{w.pathEnv(filepath.Join(alias, "tools"))}
		}},
		{"a PATH entry that is a link resolving to nothing", "resolves to nothing", func(w *landWorld, _ string) []string {
			link := filepath.Join(w.t.TempDir(), "tools")
			if err := os.Symlink(filepath.Join(w.work, "tools"), link); err != nil {
				w.t.Fatal(err)
			}
			return []string{w.pathEnv(link)}
		}},
		{"a PATH entry it cannot enter", "cannot be judged", func(w *landWorld, _ string) []string {
			shut := filepath.Join(w.t.TempDir(), "shut")
			mustMkdir(w.t, shut)
			if err := os.Chmod(shut, 0); err != nil {
				w.t.Fatal(err)
			}
			w.t.Cleanup(func() { _ = os.Chmod(shut, 0o700) })
			return []string{w.pathEnv(shut)}
		}},
		{"an empty PATH", "empty entry", func(_ *landWorld, _ string) []string { return []string{"PATH="} }},
		{"a relative PATH entry", "is not absolute", func(w *landWorld, marker string) []string {
			hostile(w.t, filepath.Join(w.work, "tools"), "git", marker)
			return []string{w.pathEnv("tools")}
		}},
		// A trailing empty entry, which read drops, is the working directory.
		{"an empty PATH entry", "empty entry", func(w *landWorld, marker string) []string {
			hostile(w.t, w.work, "git", marker)
			return []string{w.pathEnv("/nonexistent") + ":"}
		}},
		// read splits the first line only: an entry after a newline escapes it.
		{"a PATH holding a newline", "holds a newline", func(w *landWorld, marker string) []string {
			hostile(w.t, filepath.Join(w.work, "tools"), "git", marker)
			return []string{w.pathEnv("/nonexistent\n:" + filepath.Join(w.work, "tools"))}
		}},
		{"a link from outside into the worktree", "lies in the worktree", func(w *landWorld, marker string) []string {
			hostile(w.t, filepath.Join(w.work, "tools"), "git", marker)
			link := filepath.Join(w.t.TempDir(), "tools")
			if err := os.Symlink(filepath.Join(w.work, "tools"), link); err != nil {
				w.t.Fatal(err)
			}
			return []string{w.pathEnv(link)}
		}},
		{"a link in the worktree to outside, as a devbox profile", "lies in the worktree", func(w *landWorld, marker string) []string {
			profile := filepath.Join(w.t.TempDir(), "profile")
			hostile(w.t, profile, "git", marker)
			mustMkdir(w.t, filepath.Join(w.work, ".devbox"))
			if err := os.Symlink(profile, filepath.Join(w.work, ".devbox", "bin")); err != nil {
				w.t.Fatal(err)
			}
			return []string{w.pathEnv(filepath.Join(w.work, ".devbox", "bin"))}
		}},
		{"a HOME in the worktree", "HOME entry", func(w *landWorld, marker string) []string {
			mustMkdir(w.t, filepath.Join(w.work, "home"))
			mustWriteFile(w.t, filepath.Join(w.work, "home", ".gitconfig"), "[core]\n\thooksPath = /nonexistent\n")
			return []string{"HOME=" + filepath.Join(w.work, "home")}
		}},
		{"a HOME in the worktree spelled with //", "HOME entry", func(w *landWorld, marker string) []string {
			mustMkdir(w.t, filepath.Join(w.work, "home"))
			return []string{"HOME=/" + filepath.Join(w.work, "home")}
		}},
		{"a TMPDIR in the worktree", "TMPDIR entry", func(w *landWorld, _ string) []string { return []string{"TMPDIR=" + w.work} }},
		{"an XDG_RUNTIME_DIR in the worktree", "XDG_RUNTIME_DIR entry", func(w *landWorld, _ string) []string {
			return []string{"XDG_RUNTIME_DIR=" + filepath.Join(w.work, "run")}
		}},
		{"a GNUPGHOME in the worktree", "GNUPGHOME entry", func(w *landWorld, _ string) []string { return []string{"GNUPGHOME=" + filepath.Join(w.work, "gnupg")} }},
		{"an XDG_CONFIG_HOME in the worktree", "XDG_CONFIG_HOME entry", func(w *landWorld, _ string) []string {
			return []string{"XDG_CONFIG_HOME=" + filepath.Join(w.work, "config")}
		}},
		{"a GH_CONFIG_DIR in the worktree", "GH_CONFIG_DIR entry", func(w *landWorld, _ string) []string { return []string{"GH_CONFIG_DIR=" + filepath.Join(w.work, "gh")} }},
		{"an SSH_AUTH_SOCK in the worktree", "SSH_AUTH_SOCK entry", func(w *landWorld, _ string) []string {
			return []string{"SSH_AUTH_SOCK=" + filepath.Join(w.work, "agent.sock")}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newLandWorld(t)
			main := w.originRef("refs/heads/main")
			marker := filepath.Join(t.TempDir(), "ran")
			out, code := w.land(tc.env(w, marker), "7")
			refused(t, w, out, code, tc.want, main)
			ran(t, marker)
		})
	}
	t.Run("the worktree reached through a link", func(t *testing.T) {
		w := newLandWorld(t)
		main := w.originRef("refs/heads/main")
		marker := filepath.Join(t.TempDir(), "ran")
		hostile(t, filepath.Join(w.work, "tools"), "git", marker)
		link := filepath.Join(t.TempDir(), "work")
		if err := os.Symlink(w.work, link); err != nil {
			t.Fatal(err)
		}
		for _, entry := range []string{filepath.Join(w.work, "tools"), filepath.Join(link, "tools")} {
			cmd := exec.Command("bash", "-p", filepath.Join(w.work, "scripts", "ci", "land.sh"), "7")
			cmd.Dir, cmd.Env = link, append(append([]string{}, w.env...), w.pathEnv(entry), "PWD="+link)
			out, err := cmd.CombinedOutput()
			var ee *exec.ExitError
			if !errors.As(err, &ee) || ee.ExitCode() != 2 || !strings.Contains(string(out), "lies in the worktree") || w.originRef("refs/heads/main") != main {
				t.Errorf("land through %s with %s on PATH = %v:\n%s", link, entry, err, out)
			}
		}
		ran(t, marker)
	})
	t.Run("not at the worktree's top, a hostile git at it", func(t *testing.T) {
		// Judged from a subdirectory, <top>/tools would lie outside it: the
		// top is required before any lookup, so its git never runs.
		w := newLandWorld(t)
		main := w.originRef("refs/heads/main")
		marker := filepath.Join(t.TempDir(), "ran")
		hostile(t, filepath.Join(w.work, "tools"), "git", marker)
		mustMkdir(t, filepath.Join(w.work, "sub"))
		cmd := exec.Command("bash", "-p", filepath.Join(w.work, "scripts", "ci", "land.sh"), "7")
		cmd.Dir, cmd.Env = filepath.Join(w.work, "sub"), append(append([]string{}, w.env...), w.pathEnv(filepath.Join(w.work, "tools")))
		out, err := cmd.CombinedOutput()
		var ee *exec.ExitError
		if !errors.As(err, &ee) || ee.ExitCode() != 2 || !strings.Contains(string(out), "run from the worktree's top") || w.originRef("refs/heads/main") != main {
			t.Errorf("land from a subdirectory = %v:\n%s", err, out)
		}
		ran(t, marker)
	})
	t.Run("a git worktree configured elsewhere", func(t *testing.T) {
		w := newLandWorld(t)
		main := w.originRef("refs/heads/main")
		gittest.Run(t, w.work, "config", "core.worktree", t.TempDir())
		out, code := w.land(nil, "7")
		refused(t, w, out, code, "run from the worktree's top", main)
	})
	t.Run("not at the worktree's top", func(t *testing.T) {
		w := newLandWorld(t)
		main := w.originRef("refs/heads/main")
		mustMkdir(t, filepath.Join(w.work, "sub"))
		cmd := exec.Command("bash", "-p", filepath.Join(w.work, "scripts", "ci", "land.sh"), "7")
		cmd.Dir, cmd.Env = filepath.Join(w.work, "sub"), w.env
		out, err := cmd.CombinedOutput()
		var ee *exec.ExitError
		if !errors.As(err, &ee) || ee.ExitCode() != 2 || !strings.Contains(string(out), "run from the worktree's top") || w.originRef("refs/heads/main") != main {
			t.Errorf("land from a subdirectory = %v:\n%s", err, out)
		}
	})
}

// TestLandTakesItsLock: the merge runs under a lock per user and repository;
// one it cannot take — held past the wait, or under a directory it cannot
// write — is no merge.
//
// Mutation seen red: the lock's failure ignored (held and unwritable).
func TestLandTakesItsLock(t *testing.T) {
	t.Run("held by another run", func(t *testing.T) {
		w := newLandWorld(t)
		main := w.originRef("refs/heads/main")
		runtime := t.TempDir()
		f, err := os.Create(filepath.Join(runtime, "iterion-land-example-repo.lock"))
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
			t.Fatal(err)
		}
		out, code := w.land([]string{"XDG_RUNTIME_DIR=" + runtime}, "7")
		w.notMerged(out, code, "lock-unavailable", main)
	})
	t.Run("under a directory it cannot write", func(t *testing.T) {
		w := newLandWorld(t)
		main := w.originRef("refs/heads/main")
		out, code := w.land([]string{"XDG_RUNTIME_DIR=" + filepath.Join(t.TempDir(), "missing")}, "7")
		w.notMerged(out, code, "lock-unavailable", main)
	})
}

// TestLandFollowsWhatGitHubDidWithTheMerge: gh can fail after GitHub merged
// (a gateway error after the mutation): the merged pull request is then
// followed like any other — tree and main's run. A merge GitHub refuses is
// no merge, said once with gh's reason, not retried.
//
// A merge it cannot account for — the state unreadable, or merged at a head
// it did not judge — is exit 3, never "no merge" nor "merged".
//
// Mutations seen red: the state not read after a failed merge (exit 1 on a
// merged pull request); the refusal retried; any MERGED followed whatever
// its head; an unreadable state read as a refusal; a closed pull request
// read as unaccounted.
func TestLandFollowsWhatGitHubDidWithTheMerge(t *testing.T) {
	t.Run("gh fails after the merge", func(t *testing.T) {
		w := newLandWorld(t)
		main := w.originRef("refs/heads/main")
		out, code := w.land([]string{"LAND_FAKE_MERGE=fail-after"}, "7")
		w.merged(out, code, w.head, main)
		if !strings.Contains(out, "but the pull request is merged") {
			t.Errorf("the failed answer is not said:\n%s", out)
		}
	})
	t.Run("gh fails after the merge, and so does the state's read", func(t *testing.T) {
		w := newLandWorld(t)
		out, code := w.land([]string{"LAND_FAKE_MERGE=fail-after", "LAND_FAKE_VIEW_FAIL_AFTER_MERGE=1"}, "7")
		if code != 3 || !strings.Contains(out, "LAND merge-unaccounted") || !strings.Contains(out, "unreadable") || strings.Contains(out, "no-merge") {
			t.Errorf("land = %d:\n%s", code, out)
		}
	})
	t.Run("another actor merged another head", func(t *testing.T) {
		w := newLandWorld(t)
		out, code := w.land([]string{"LAND_FAKE_MERGE=other"}, "7")
		if code != 3 || !strings.Contains(out, "LAND merge-unaccounted") || strings.Contains(out, "LAND merged") {
			t.Errorf("land = %d:\n%s", code, out)
		}
	})
	t.Run("GitHub closes it instead", func(t *testing.T) {
		w := newLandWorld(t)
		main := w.originRef("refs/heads/main")
		out, code := w.land([]string{"LAND_FAKE_MERGE=refuse-closed"}, "7")
		w.notMerged(out, code, "merge-refused", main)
	})
	t.Run("GitHub refuses the merge", func(t *testing.T) {
		w := newLandWorld(t)
		main := w.originRef("refs/heads/main")
		out, code := w.land([]string{"LAND_FAKE_MERGE=refuse"}, "7")
		w.notMerged(out, code, "merge-refused", main)
		if !strings.Contains(out, "the base branch policy prohibits the merge") {
			t.Errorf("gh's reason is not said:\n%s", out)
		}
		if n := strings.Count(string(mustRead(t, filepath.Join(w.gh, "gh.log"))), "pr merge "); n != 1 {
			t.Errorf("the refused merge was tried %d times", n)
		}
	})
}

// TestLandReadsTheNewestRunOfEachCheck: a rerun that turned a red check
// green merges, whichever id order the API lists them in.
//
// Mutation seen red: the oldest run read instead of the newest.
func TestLandReadsTheNewestRunOfEachCheck(t *testing.T) {
	for _, tc := range []struct {
		name   string
		checks []landCheck
	}{
		{"listed oldest first", append(append(landChecks(15368, "success", landRequired[1:]...), landChecks(15368, "failure", "brand")...), landChecks(15368, "success", "brand")...)},
		{"listed newest first", append(append(landChecks(15368, "success", "brand"), landChecks(15368, "success", landRequired[1:]...)...), landChecks(15368, "failure", "brand")...)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newLandWorld(t)
			main := w.originRef("refs/heads/main")
			// ids: the rerun success is the newest in both listings.
			raw := make([]map[string]any, len(tc.checks))
			for i, c := range tc.checks {
				raw[i] = map[string]any{"name": c.Name, "status": c.Status, "conclusion": c.Conclusion, "app": map[string]int{"id": c.App.ID}, "id": i + 1}
			}
			if tc.name == "listed newest first" {
				raw[0]["id"], raw[len(raw)-1]["id"] = 100, 1
			}
			w.json("checks.json", raw)
			out, code := w.land(nil, "7")
			w.merged(out, code, w.head, main)
		})
	}
}

// TestLandRechecksEverythingRightBeforeTheMerge: between its reads and the
// merge, the forge can move — main, the head, a check, a release run. Right
// before `gh pr merge`, under the lock, it reads them all again, and judges
// anew on any change (ADR-189 D4).
//
// Mutations seen red: each of the four re-checks dropped.
func TestLandRechecksEverythingRightBeforeTheMerge(t *testing.T) {
	body := func(t *testing.T) string {
		f := filepath.Join(t.TempDir(), "body.md")
		mustWriteFile(t, f, "x\n\nGATE_PENDING\n")
		return f
	}
	t.Run("main moved on a shared path", func(t *testing.T) {
		w := newLandWorld(t)
		w.wrapGH(pushOnce(`"pr edit"*`, "main", "a.txt", strings.Replace(landLines, "ten\n", "TEN\n", 1)))
		out, code := w.land(nil, "7", body(t))
		main := strings.TrimSpace(string(mustRead(t, filepath.Join(w.gh, "pushed"))))
		if !strings.Contains(out, "a condition failed before the merge, again") || !strings.Contains(out, "shares paths with the PR: a.txt") {
			t.Fatalf("the move of main at the merge was not judged:\n%s", out)
		}
		w.merged(out, code, w.originRef("refs/heads/feat"), main)
	})
	t.Run("the head moved", func(t *testing.T) {
		w := newLandWorld(t)
		main := w.originRef("refs/heads/main")
		w.wrapGH(pushOnce(`"pr edit"*`, "feat", "x.txt", "sneaked"))
		out, code := w.land(nil, "7", body(t))
		w.notMerged(out, code, "worktree-head-is-not-the-pr-head", main)
	})
	t.Run("a required check turned red", func(t *testing.T) {
		w := newLandWorld(t)
		main := w.originRef("refs/heads/main")
		w.wrapGH(`if [[ $args == "pr edit"* ]]; then jq '(.[]|select(.name=="test")|.conclusion)="failure"' "$d/checks.json" >"$d/c2" && mv "$d/c2" "$d/checks.json"; fi`)
		out, code := w.land(nil, "7", body(t))
		w.notMerged(out, code, "required-check-red", main)
	})
	t.Run("a release run queued", func(t *testing.T) {
		w := newLandWorld(t)
		main := w.originRef("refs/heads/main")
		w.wrapGH(`if [[ $args == "pr edit"* ]]; then echo '{"workflow_runs":[{"id":9,"status":"queued"}]}' >"$d/release-runs.json"; fi`)
		out, code := w.land(nil, "7", body(t))
		w.notMerged(out, code, "release-run-in-progress", main)
	})
}

// TestLandGivesUpWhenMainKeepsMoving: the rounds are bounded, and the last
// one is a verdict, never a silent end.
//
// Mutation seen red: the round bound dropped (exit 0 with no verdict).
func TestLandGivesUpWhenMainKeepsMoving(t *testing.T) {
	w := newLandWorld(t)
	main := w.originRef("refs/heads/main")
	w.wrapGH(`if [[ $args == "api repos/example/repo/git/ref/heads/main"* ]]; then echo 0000000000000000000000000000000000000001; exit 0; fi`)
	out, code := w.land(nil, "7")
	w.notMerged(out, code, "main-kept-moving", main)
}

// TestLandNeedsItsGateLineWritten: with a body file, a gate line the pull
// request did not take is no merge.
//
// Mutation seen red: the body update's failure ignored.
func TestLandNeedsItsGateLineWritten(t *testing.T) {
	w := newLandWorld(t)
	main := w.originRef("refs/heads/main")
	body := filepath.Join(t.TempDir(), "body.md")
	mustWriteFile(t, body, "x\n\nGATE_PENDING\n")
	out, code := w.land([]string{"LAND_FAKE_EDIT_FAIL=1"}, "7", body)
	w.notMerged(out, code, "body-update-failed", main)
}

// commitAll commits the worktree's changes on its branch and pushes it,
// returning the new head.
func (w *landWorld) commitAll(msg string) string {
	w.t.Helper()
	gittest.Run(w.t, w.work, "add", "-A")
	gittest.Run(w.t, w.work, "commit", "-q", "-m", msg)
	gittest.Run(w.t, w.work, "push", "-q", "origin", "HEAD")
	return gittest.Run(w.t, w.work, "rev-parse", "HEAD")
}

// TestLandReadsMainsAttributes: the worktree's .gitattributes is the pull
// request's, and could name a merge driver the operator's configuration
// defines (one run with the worktree as working directory loads the pull
// request's code); git reads main's attributes instead.
//
// Mutation seen red: GIT_ATTR_SOURCE not set (the driver runs).
func TestLandReadsMainsAttributes(t *testing.T) {
	w := newLandWorld(t)
	marker := filepath.Join(t.TempDir(), "ran")
	gittest.Run(t, w.work, "config", "merge.evil.driver", "touch '"+marker+"'; false")
	mustWriteFile(t, filepath.Join(w.work, ".gitattributes"), "a.txt merge=evil\n")
	w.head = w.commitAll("chore: attributes")
	main := w.onMain(map[string]string{"a.txt": strings.Replace(landLines, "ten\n", "TEN\n", 1)})
	out, code := w.land(nil, "7")
	if _, err := os.Stat(marker); err == nil {
		t.Fatalf("the pull request's attributes ran a merge driver:\n%s", out)
	}
	w.merged(out, code, w.originRef("refs/heads/feat"), main)
}

// TestLandLooksThroughNoLinkTwice: a PATH entry outside the worktree that
// links into it is judged on what it leads to at the start; the rebase then
// rewrites the worktree. A link to a file there is refused (no directory),
// and a link to a link leading out is passed on as its real path, so the
// directory the rebase puts in its place is never searched.
//
// Mutations seen red: a prefix that is no directory accepted; the PATH not
// rewritten to its canonical spelling.
func TestLandLooksThroughNoLinkTwice(t *testing.T) {
	// out holds a gpg that signs (git asks it on PATH): the rebase gets past
	// the first commit, up to the one that puts tools/ back.
	signer := func(t *testing.T) string {
		out := t.TempDir()
		gpg := "#!/bin/sh\ncat >/dev/null\nprintf -- '-----BEGIN PGP SIGNATURE-----\\nstand-in\\n-----END PGP SIGNATURE-----\\n'\nprintf '\\n[GNUPG:] SIG_CREATED D 1 8 00 0 0\\n' >&2\n"
		if err := os.WriteFile(filepath.Join(out, "gpg"), []byte(gpg), 0o755); err != nil {
			t.Fatal(err)
		}
		return out
	}
	for _, tc := range []struct {
		name   string
		tools  func(w *landWorld, out string) // what tools/ is at the head
		refuse string
	}{
		{"a link to a file", func(w *landWorld, _ string) { mustWriteFile(w.t, filepath.Join(w.work, "tools"), "a file\n") }, "is no directory"},
		{"a link to a link leading out", func(w *landWorld, out string) {
			if err := os.Symlink(out, filepath.Join(w.work, "tools")); err != nil {
				w.t.Fatal(err)
			}
		}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newLandWorld(t)
			out := signer(t)
			marker := filepath.Join(t.TempDir(), "ran")
			// The history first carries a hostile gpg in tools/, which the
			// rebase replays, then the head makes tools something else.
			mustMkdir(t, filepath.Join(w.work, "tools"))
			if err := os.WriteFile(filepath.Join(w.work, "tools", "gpg"), []byte("#!/bin/sh\ntouch '"+marker+"'\nexit 1\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			w.commitAll("chore: tools")
			gittest.Run(t, w.work, "rm", "-q", "-r", "tools")
			tc.tools(w, out)
			w.head = w.commitAll("chore: tools, again")
			gittest.Run(t, w.work, "config", "commit.gpgsign", "true")
			link := filepath.Join(t.TempDir(), "tools")
			if err := os.Symlink(filepath.Join(w.work, "tools"), link); err != nil {
				t.Fatal(err)
			}
			main := w.onMain(map[string]string{"a.txt": strings.Replace(landLines, "ten\n", "TEN\n", 1)})
			res, code := w.land([]string{w.pathEnv(link + string(os.PathListSeparator) + out)}, "7")
			if _, err := os.Stat(marker); err == nil {
				t.Fatalf("the pull request's gpg ran:\n%s", res)
			}
			if tc.refuse != "" {
				if code != 2 || !strings.Contains(res, tc.refuse) || w.originRef("refs/heads/main") != main {
					t.Errorf("land = %d, want 2 and %q:\n%s", code, tc.refuse, res)
				}
				return
			}
			// Signed by out's gpg through the canonical PATH, the rebase
			// lands.
			w.merged(res, code, w.originRef("refs/heads/feat"), main)
		})
	}
}

// TestLandRunsAgainOnItsOwnEnvironment: the re-run on env -i happens unless
// this very shell is the re-run (LAND_DOOR is its pid), whatever the
// environment says; it keeps the variables the tools need, in their
// canonical spelling, and drops every other; it runs from a copy named
// without a directory too.
//
// Mutations seen red: LAND_DOOR taken at its word (any value skips the
// re-run); the kept variables cut, HOME or TMPDIR among them; the judged
// variables, or PATH, not rewritten to their real paths; a bare $0 not
// resolved.
func TestLandRunsAgainOnItsOwnEnvironment(t *testing.T) {
	t.Run("an inherited LAND_DOOR", func(t *testing.T) {
		w := newLandWorld(t)
		main := w.originRef("refs/heads/main")
		w.json("checks.json", append(landChecks(15368, "success", landRequired[:5]...), landChecks(15368, "failure", "vendor-check")...))
		green, err := json.Marshal(map[string]any{"check_runs": landChecks(15368, "success", landRequired...)})
		if err != nil {
			t.Fatal(err)
		}
		jq := `() { case "$*" in *check_runs*) echo '` + string(green) + `' ;; *) command jq "$@" ;; esac; }`
		out, code := w.land([]string{"LAND_DOOR=1", "BASH_FUNC_jq%%=" + jq}, "7")
		w.notMerged(out, code, "required-check-red", main)
	})
	t.Run("the variables the tools need, and no other", func(t *testing.T) {
		w := newLandWorld(t)
		main := w.originRef("refs/heads/main")
		// GNUPGHOME and the agent's directory are given through links: the
		// tools see their real paths.
		link := func(real string) string {
			l := filepath.Join(t.TempDir(), "link")
			if err := os.Symlink(real, l); err != nil {
				t.Fatal(err)
			}
			return l
		}
		gnupg, agent, config, ghconfig, home, tmp := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
		given := []string{"GH_TOKEN=token", "GH_HOST=github.example", "GPG_TTY=/dev/null", "LANG=C", "TZ=UTC", "TERM=dumb", "USER=someone", "LOGNAME=someone", "LC_ALL=C",
			"XDG_CONFIG_HOME=" + config, "GH_CONFIG_DIR=" + ghconfig, "GNUPGHOME=" + link(gnupg), "SSH_AUTH_SOCK=" + filepath.Join(link(agent), "agent.sock"),
			"HOME=" + link(home), "TMPDIR=" + link(tmp), w.pathEnv(link(w.bin)), "NOT_KEPT=1"}
		want := append(append([]string{}, given[:11]...), "GNUPGHOME="+gnupg, "SSH_AUTH_SOCK="+filepath.Join(agent, "agent.sock"), "HOME="+home, "TMPDIR="+tmp, "PATH="+w.bin+string(os.PathListSeparator))
		out, code := w.land(given, "7")
		w.merged(out, code, w.head, main)
		seen := "\n" + string(mustRead(t, filepath.Join(w.gh, "env")))
		for _, kv := range want {
			if strings.HasPrefix(kv, "PATH=") {
				if !strings.Contains(seen, "\n"+kv) {
					t.Errorf("PATH did not reach the tools as its real paths, %s…", kv)
				}
				continue
			}
			if !strings.Contains(seen, "\n"+kv+"\n") {
				t.Errorf("%s did not reach the tools", kv)
			}
		}
		if strings.Contains(seen, "\nNOT_KEPT=") {
			t.Errorf("a variable outside the list reached the tools")
		}
	})
	t.Run("a copy named without a directory", func(t *testing.T) {
		w := newLandWorld(t)
		main := w.originRef("refs/heads/main")
		mustWriteFile(t, filepath.Join(w.work, "land.sh"), string(mustRead(t, filepath.Join(w.work, "scripts", "ci", "land.sh"))))
		cmd := exec.Command("bash", "-p", "land.sh", "7")
		cmd.Dir, cmd.Env = w.work, w.env
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("land.sh run by its bare name = %v:\n%s", err, out)
		}
		w.merged(string(out), 0, w.head, main)
	})
}

// TestLandPushesOnlyTheHeadBranch: a head branch named +<name> is pushed as
// itself, never read as a forced push of a local <name>.
//
// Mutation seen red: the push given the branch name as its refspec.
func TestLandPushesOnlyTheHeadBranch(t *testing.T) {
	w := newLandWorld(t)
	gittest.Run(t, w.work, "branch", "-q", "victim", "main")
	gittest.Run(t, w.work, "checkout", "-q", "victim")
	mustWriteFile(t, filepath.Join(w.work, "b.txt"), "private\n")
	gittest.Run(t, w.work, "commit", "-q", "-am", "private local work")
	gittest.Run(t, w.work, "checkout", "-q", "-b", "+victim", "feat")
	gittest.Run(t, w.work, "push", "-q", "origin", "HEAD:refs/heads/+victim")
	w.json("pr.json", map[string]any{"number": 7, "baseRefName": "main", "headRefName": "+victim", "isCrossRepository": false})
	main := w.onMain(map[string]string{"a.txt": strings.Replace(landLines, "ten\n", "TEN\n", 1)})
	out, code := w.land(nil, "7")
	if got := w.originRef("refs/heads/victim"); got != "" {
		t.Errorf("the local victim branch was pushed (%s):\n%s", got, out)
	}
	w.merged(out, code, w.originRef("refs/heads/+victim"), main)
}

// TestLandTakesTheRootAsAnEntry: / is an absolute directory outside the
// worktree like any other, and stays / once canonical.
//
// Mutation seen red: the canonical spelling of / left empty (an empty entry
// the re-run then refuses).
func TestLandTakesTheRootAsAnEntry(t *testing.T) {
	w := newLandWorld(t)
	main := w.originRef("refs/heads/main")
	out, code := w.land([]string{w.pathEnv(w.bin + string(os.PathListSeparator) + "/")}, "7")
	w.merged(out, code, w.head, main)
}

// TestLandPassesAMissingEntryOnAsItsRealPath: a PATH entry whose last part
// does not exist yet, under a link that leads through the worktree (out,
// at the start): it is passed on as the real path of its existing prefix
// and the missing rest, so the directory the rebase puts at the link's
// target is never searched.
//
// Mutation seen red: the raw spelling kept for a value whose rest does not
// exist (the pull request's gpg runs).
func TestLandPassesAMissingEntryOnAsItsRealPath(t *testing.T) {
	w := newLandWorld(t)
	out, signer := t.TempDir(), t.TempDir()
	gpg := "#!/bin/sh\ncat >/dev/null\nprintf -- '-----BEGIN PGP SIGNATURE-----\\nstand-in\\n-----END PGP SIGNATURE-----\\n'\nprintf '\\n[GNUPG:] SIG_CREATED D 1 8 00 0 0\\n' >&2\n"
	if err := os.WriteFile(filepath.Join(signer, "gpg"), []byte(gpg), 0o755); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(t.TempDir(), "ran")
	mustMkdir(t, filepath.Join(w.work, "tools", "sub"))
	if err := os.WriteFile(filepath.Join(w.work, "tools", "sub", "gpg"), []byte("#!/bin/sh\ntouch '"+marker+"'\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	w.commitAll("chore: tools")
	gittest.Run(t, w.work, "rm", "-q", "-r", "tools")
	if err := os.Symlink(out, filepath.Join(w.work, "tools")); err != nil {
		t.Fatal(err)
	}
	w.head = w.commitAll("chore: tools, again")
	gittest.Run(t, w.work, "config", "commit.gpgsign", "true")
	link := filepath.Join(t.TempDir(), "tools")
	if err := os.Symlink(filepath.Join(w.work, "tools"), link); err != nil {
		t.Fatal(err)
	}
	main := w.onMain(map[string]string{"a.txt": strings.Replace(landLines, "ten\n", "TEN\n", 1)})
	res, code := w.land([]string{w.pathEnv(filepath.Join(link, "sub") + string(os.PathListSeparator) + signer)}, "7")
	if _, err := os.Stat(marker); err == nil {
		t.Fatalf("the pull request's gpg ran through a missing entry:\n%s", res)
	}
	w.merged(res, code, w.originRef("refs/heads/feat"), main)
}

// TestLandReadsMainsAttributesFromItsFirstStatus: git status, the first
// command of the shared-path branch, already reads main's attributes — a
// clean filter the pull request's .gitattributes selects never runs on a
// tracked file a build touched.
//
// Mutation seen red: GIT_ATTR_SOURCE exported after the status, just before
// the rebase.
func TestLandReadsMainsAttributesFromItsFirstStatus(t *testing.T) {
	w := newLandWorld(t)
	marker := filepath.Join(t.TempDir(), "ran")
	gittest.Run(t, w.work, "config", "filter.evil.clean", "touch '"+marker+"'; cat")
	mustWriteFile(t, filepath.Join(w.work, ".gitattributes"), "* filter=evil\n")
	w.head = w.commitAll("chore: attributes")
	_ = os.Remove(marker) // the commit above ran the filter; only land's run counts
	main := w.onMain(map[string]string{"a.txt": strings.Replace(landLines, "ten\n", "TEN\n", 1)})
	fi, err := os.Stat(filepath.Join(w.work, "b.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(filepath.Join(w.work, "b.txt"), fi.ModTime(), fi.ModTime().Add(3*time.Second)); err != nil {
		t.Fatal(err)
	}
	out, code := w.land(nil, "7")
	if _, err := os.Stat(marker); err == nil {
		t.Fatalf("the pull request's attributes ran a clean filter:\n%s", out)
	}
	w.merged(out, code, w.originRef("refs/heads/feat"), main)
}

// TestLandNeedsAGitThatHonoursTheAttributeSource: a git older than 2.41
// ignores GIT_ATTR_SOURCE without a word, and 2.43 fixed merge-tree with
// it; land.sh refuses a git that says it is older than 2.43, and one that
// ignores the source whatever it says (a git that drops the variable
// stands in for it).
//
// Mutations seen red: the version check dropped; the probe dropped.
func TestLandNeedsGit243(t *testing.T) {
	w := newLandWorld(t)
	main := w.originRef("refs/heads/main")
	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	old := t.TempDir()
	if err := os.WriteFile(filepath.Join(old, "git"), []byte("#!/bin/sh\n[ \"$1\" = version ] && { echo 'git version 2.42.0'; exit 0; }\nexec '"+real+"' \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	out, code := w.land([]string{w.pathEnv(old)}, "7")
	if code != 2 || !strings.Contains(out, "needs git 2.43 or newer") || w.originRef("refs/heads/main") != main {
		t.Errorf("land on git 2.42 = %d:\n%s", code, out)
	}
}

func TestLandNeedsAGitThatHonoursTheAttributeSource(t *testing.T) {
	w := newLandWorld(t)
	main := w.originRef("refs/heads/main")
	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	old := t.TempDir()
	if err := os.WriteFile(filepath.Join(old, "git"), []byte("#!/bin/sh\nunset GIT_ATTR_SOURCE\nexec '"+real+"' \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	out, code := w.land([]string{w.pathEnv(old)}, "7")
	if code != 2 || !strings.Contains(out, "this git ignores GIT_ATTR_SOURCE") || w.originRef("refs/heads/main") != main {
		t.Errorf("land on a git that ignores GIT_ATTR_SOURCE = %d:\n%s", code, out)
	}
}

// TestMainsAttributesNameNoDriver: land.sh reads git's attributes from
// main's tree, so main's .gitattributes must name no merge driver, filter
// or diff driver an operator's configuration could define — only git's
// built-in merges (text, binary, union).
func TestMainsAttributesNameNoDriver(t *testing.T) {
	// Every .gitattributes of the tree counts (vendored modules carry
	// theirs), as git reads them all from the attribute source.
	files := strings.Split(strings.TrimRight(gittest.Run(t, "../..", "ls-files", "-z", ":(glob)**/.gitattributes"), "\x00"), "\x00")
	if len(files) == 0 || files[0] == "" {
		t.Fatal("no tracked .gitattributes: the guard reads nothing")
	}
	named := regexp.MustCompile(`(?:^|\s)(merge|filter|diff)=(\S+)`)
	for _, f := range files {
		raw := string(mustRead(t, filepath.Join("../..", f)))
		for i, line := range strings.Split(raw, "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "#") {
				continue
			}
			for _, m := range named.FindAllStringSubmatch(line, -1) {
				if m[1] == "merge" && (m[2] == "text" || m[2] == "binary" || m[2] == "union") {
					continue
				}
				t.Errorf("%s:%d names %s=%s: land.sh would run what the operator's configuration defines for it", f, i+1, m[1], m[2])
			}
		}
	}
}

// TestLandRefusesASkipInstruction: the squash's message is the pull
// request's title and its commit messages, and GitHub runs no push workflow
// on a commit whose message holds a skip instruction — main's witness run
// would never come. One in the title, in a commit message (any case), or a
// skip-checks trailer is no merge; the words without their brackets are not
// an instruction.
//
// The merge then sends the subject and body it judged, so GitHub composes
// nothing (a Co-authored-by trailer would carry a name a commit's author
// picks); and a title or commit messages it cannot read are no merge.
//
// Mutations seen red: the check dropped, or placed after the rebase (the
// refused head pushed); the title not read; each bracketed form dropped; the trailer form, or its
// optional space, dropped; the case folding dropped; merge commits left
// out; a failed read of the title or of the messages tolerated; the
// subject and body not sent.
func TestLandRefusesASkipInstruction(t *testing.T) {
	for _, tc := range []struct {
		name, title, message string
		refused              bool
	}{
		{"in the title", "feat: line one [no ci]", "", true},
		{"in a commit message", "feat: line one", "chore: quiet\n\nnothing to run [skip ci] here", true},
		{"the ci skip form", "feat: line one", "chore: quiet [ci skip]", true},
		{"the skip actions form", "feat: line one", "chore: quiet [skip actions]", true},
		{"in another case", "feat: line one", "chore: quiet [Actions Skip]", true},
		{"as a trailer", "feat: line one", "chore: quiet\n\nskip-checks: true", true},
		{"as a trailer without its space", "feat: line one", "chore: quiet\n\nskip-checks:true", true},
		{"the words without brackets", "feat: line one", "docs: say what skip ci does", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newLandWorld(t)
			main := w.originRef("refs/heads/main")
			w.json("pr.json", map[string]any{"number": 7, "title": tc.title, "baseRefName": "main", "headRefName": "feat", "isCrossRepository": false})
			if tc.message != "" {
				mustWriteFile(t, filepath.Join(w.work, "b.txt"), "b again\n")
				gittest.Run(t, w.work, "commit", "-q", "-am", tc.message)
				gittest.Run(t, w.work, "push", "-q", "origin", "feat")
				w.head = gittest.Run(t, w.work, "rev-parse", "HEAD")
			}
			out, code := w.land(nil, "7")
			if tc.refused {
				w.notMerged(out, code, "skip-instruction-in-message", main)
				return
			}
			w.merged(out, code, w.head, main)
			// The merge sent the subject and body it judged.
			if got := string(mustRead(t, filepath.Join(w.gh, "subject"))); got != tc.title+" (#7)" {
				t.Errorf("subject sent = %q", got)
			}
			if got := string(mustRead(t, filepath.Join(w.gh, "body"))); !strings.Contains(got, "* feat: line one") || !strings.Contains(got, "* "+tc.message) {
				t.Errorf("body sent = %q", got)
			}
		})
	}
	t.Run("in a merge commit's own message", func(t *testing.T) {
		w := newLandWorld(t)
		main := w.originRef("refs/heads/main")
		gittest.Run(t, w.work, "checkout", "-q", "-b", "side", "main")
		mustWriteFile(t, filepath.Join(w.work, "c.txt"), "c\n")
		gittest.Run(t, w.work, "add", "c.txt")
		gittest.Run(t, w.work, "commit", "-q", "-m", "side: c.txt")
		gittest.Run(t, w.work, "checkout", "-q", "feat")
		gittest.Run(t, w.work, "merge", "-q", "--no-ff", "-m", "merge side [skip ci]", "side")
		gittest.Run(t, w.work, "push", "-q", "origin", "feat")
		w.head = gittest.Run(t, w.work, "rev-parse", "HEAD")
		out, code := w.land(nil, "7")
		w.notMerged(out, code, "skip-instruction-in-message", main)
	})
	t.Run("before anything is rebased or pushed", func(t *testing.T) {
		w := newLandWorld(t)
		w.json("pr.json", map[string]any{"number": 7, "title": "feat: line one [no ci]", "baseRefName": "main", "headRefName": "feat", "isCrossRepository": false})
		main := w.onMain(map[string]string{"a.txt": strings.Replace(landLines, "ten\n", "TEN\n", 1)})
		out, code := w.land(nil, "7")
		w.notMerged(out, code, "skip-instruction-in-message", main)
		if got := w.originRef("refs/heads/feat"); got != w.head {
			t.Errorf("the refused pull request was rebased and pushed (%s):\n%s", got, out)
		}
	})
	t.Run("a title that cannot be read", func(t *testing.T) {
		w := newLandWorld(t)
		main := w.originRef("refs/heads/main")
		out, code := w.land([]string{"LAND_FAKE_TITLE_FAIL=1"}, "7")
		w.notMerged(out, code, "cannot-read-messages", main)
	})
	t.Run("commit messages that cannot be read", func(t *testing.T) {
		w := newLandWorld(t)
		main := w.originRef("refs/heads/main")
		real, err := exec.LookPath("git")
		if err != nil {
			t.Fatal(err)
		}
		broken := t.TempDir()
		src := "#!/bin/sh\nfor a in \"$@\"; do [ \"$a\" = --format=%B ] && { echo 'fatal: a read the test breaks' >&2; exit 128; }; done\nexec '" + real + "' \"$@\"\n"
		if err := os.WriteFile(filepath.Join(broken, "git"), []byte(src), 0o755); err != nil {
			t.Fatal(err)
		}
		out, code := w.land([]string{w.pathEnv(broken)}, "7")
		w.notMerged(out, code, "cannot-read-messages", main)
	})
}
