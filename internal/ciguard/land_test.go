package ciguard

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/internal/gittest"
	"github.com/iterion-cloud/iterion/internal/testfs"
)

// landScript is the guarded merge (ADR-189 D2 and D4,
// docs/merge-policy.md#the-ci-is-the-gate).
const landScript = "../../scripts/ci/land.sh"

// landRequired are the contexts of the stand-in ruleset, main's six.
var landRequired = []string{"brand", "fmt-check", "golangci", "helm-lint", "test", "vendor-check"}

// standInLandGH is the forge land.sh talks to, over a bare origin
// ($LAND_ORIGIN) and a state directory ($LAND_GH), logging every call in
// $LAND_GH/gh.log.
// A `pr` command names pr.json's number, or fails as gh does for another:
//   - `pr view` answers pr.json (number, baseRefName, headRefName,
//     isCrossRepository, isDraft, state, OPEN unless set) with the head branch's tip
//     on origin as headRefOid, and MERGED once main holds that tip, as
//     GitHub marks a pull request whose head its base reaches by a push, or
//     CLOSED for good when the head reached main's tip with it or after it
//     (landPreReceive's closed; LAND_FAKE_UNMARKED=1 leaves it OPEN, $LAND_GH/late as many reads
//     as it counts; LAND_FAKE_VIEW_FAIL=1 fails the
//     reads that follow a push of main, $LAND_GH/pushed-main);
//   - `pr edit --body-file F` keeps F as body.md (LAND_FAKE_EDIT_FAIL=1
//     fails it);
//   - `pr merge` does not exist: GitHub's merge would sign the squash with
//     GitHub's key;
//   - `api` answers the ruleset (rules.json: one page of per_page rules,
//     30 by default, or every page with --paginate), main's ref (origin's),
//     a head branch's open pull requests (pulls.json, else pr.json's; every
//     branch's for a query that names none), check-runs at any sha (checks.<sha>.json, else checks.json: an array
//     of {name, status, conclusion, app: {id}}, ids given in order), either
//     release workflow's runs (<workflow>.runs.json, else release-runs.json;
//     LAND_FAKE_RELEASE_ERROR=1 fails them), main's push run of tests.yml at
//     a sha — the squash's concluded $LAND_FAKE_MAINRUN (success; none
//     answers no run, as for a push GitHub skipped), any other success —
//     the newest push run of main, at $LAND_FAKE_NEWEST, else main's tip,
//     the pull request's own runs at a sha (pr-runs.json, until cancelled)
//     and their cancellation, the pull request's account (user in pr.json,
//     a bot unless set), how a commit compares with main, and a commit's
//     verification (LAND_FAKE_UNVERIFIED=1 reads false) and account, the
//     login of the noreply address it was written from, none for another, and
//     origin's pending release markers (LAND_FAKE_PENDING_FAIL=1 fails them);
//   - `--jq` filters the answer as gh does (jq -r); an HTTP error prints its
//     body on stdout all the same, as gh does.
//
// Anything else fails with 64.
const standInLandGH = `#!/usr/bin/env bash
set -eu
d="$LAND_GH"
origin="$LAND_ORIGIN"
echo "$*" >>"$d/gh.log"
jqexpr=""; args=(); paginate=""; method=GET
while [ $# -gt 0 ]; do
  case "$1" in
  --jq) jqexpr="$2"; shift 2 ;;
  --paginate) paginate=1; shift ;;
  -X) method="$2"; shift 2 ;;
  *) args+=("$1"); shift ;;
  esac
done
set -- "${args[@]}"
emit() { if [ -n "$jqexpr" ]; then jq -r "$jqexpr"; else cat; fi; }
head_branch() { jq -r .headRefName "$d/pr.json"; }
# squash prints the head branch's tip once main holds it.
squash() { local t; t="$(git -C "$origin" rev-parse "refs/heads/$(head_branch)")" && git -C "$origin" merge-base --is-ancestor "$t" refs/heads/main && echo "$t"; }
case "$1" in
pr) [ "${3:-}" = "$(jq -r .number "$d/pr.json")" ] || { echo "GraphQL: Could not resolve to a PullRequest with the number of ${3:-}." >&2; exit 1; } ;;
esac
case "$1 $2" in
"pr view")
  case "$*" in *"--json title"*) [ -z "${LAND_FAKE_TITLE_FAIL:-}" ] || { echo "HTTP 502: Bad Gateway" >&2; exit 1; } ;; esac
  state="$(jq -r '.state // "OPEN"' "$d/pr.json")"
  [ -z "${LAND_FAKE_VIEW_FAIL:-}" ] || [ ! -e "$d/pushed-main" ] || { echo "HTTP 502: Bad Gateway" >&2; exit 1; }
  [ -n "${LAND_FAKE_UNMARKED:-}" ] || [ -z "$(squash)" ] || state=MERGED
  [ ! -e "$origin/closed" ] || state=CLOSED
  tip="$(git -C "$origin" rev-parse "refs/heads/$(head_branch)")"
  if [ "$state" = MERGED ] && [ "$(cat "$d/late" 2>/dev/null || echo 0)" -gt 0 ]; then
    echo $(($(cat "$d/late") - 1)) >"$d/late"; state=OPEN
  fi
  jq --arg state "$state" --arg tip "$tip" '{isDraft: false} + . + {state: $state, headRefOid: $tip}' "$d/pr.json" | emit
  ;;
"pr edit")
  [ -z "${LAND_FAKE_EDIT_FAIL:-}" ] || { echo "HTTP 422: Validation Failed" >&2; exit 1; }
  while [ $# -gt 0 ]; do [ "$1" = --body-file ] && cp -- "$2" "$d/body.md"; shift; done
  ;;
"api "*)
  case "$2" in
  */rules/branches/main*)
    # One page of per_page rules (30 by default), every page with --paginate.
    per=30; case "$2" in *per_page=*) per="${2#*per_page=}"; per="${per%%&*}" ;; esac
    if [ -n "$paginate" ]; then emit <"$d/rules.json"; else jq --argjson n "$per" '.[:$n]' "$d/rules.json" | emit; fi
    ;;
  */git/matching-refs/tags/releaseflow-pending-v)
    [ -z "${LAND_FAKE_PENDING_FAIL:-}" ] || { echo "HTTP 502: Bad Gateway" >&2; exit 1; }
    git -C "$origin" for-each-ref --format='%(refname) %(objectname)' 'refs/tags/releaseflow-pending-v*' |
      jq -R 'split(" ")|{ref: .[0], object: {sha: .[1], type: "commit"}}' | jq -s . | emit
    ;;
  */git/ref/heads/main) jq -n --arg s "$(git -C "$origin" rev-parse refs/heads/main)" '{object: {sha: $s}}' | emit ;;
  */commits/*/check-runs*)
    sha="${2#*/commits/}"; sha="${sha%%/*}"
    f="$d/checks.$sha.json"; [ -e "$f" ] || f="$d/checks.json"
    jq '{check_runs: [to_entries[] | .value + {id: (.value.id // (.key + 1))}]}' "$f" | emit
    ;;
  */pulls\?*)
    # The query as the forge decodes it: no fragment, + a space, %XX a byte.
    q="${2%%#*}"; q="${q#*\?}&"; h=""
    case "&$q" in *"&head="*) h="${q#*head=}"; h="${h%%&*}"; h="${h//+/ }"; h="$(printf '%b' "${h//%/\\x}")" ;; esac
    if [ "$h" = "example:$(head_branch)" ]; then
      if [ -e "$d/pulls.json" ]; then emit <"$d/pulls.json"; else jq '[{number: .number}]' "$d/pr.json" | emit; fi
    elif [ -n "$h" ]; then echo '[]' | emit; else echo '[{"number":7},{"number":98},{"number":99}]' | emit; fi
    ;;
  */pulls/*) jq '{user: (.user // {login: "bot[bot]", id: 1})}' "$d/pr.json" | emit ;;
  */compare/*)
    c="${2##*/compare/}"; c="${c%...main}"
    git -C "$origin" cat-file -e "$c^{commit}" 2>/dev/null || { echo '{"message":"Not Found","status":"404"}'; echo "gh: Not Found (HTTP 404)" >&2; exit 1; }
    m="$(git -C "$origin" rev-parse refs/heads/main)"
    if [ "$c" = "$m" ]; then s=identical; elif git -C "$origin" merge-base --is-ancestor "$c" "$m"; then s=ahead; elif git -C "$origin" merge-base --is-ancestor "$m" "$c"; then s=behind; else s=diverged; fi
    jq -n --arg s "$s" '{status: $s}' | emit
    ;;
  */commits/*)
    login="$(git -C "$origin" log -1 --format=%ae "${2##*/}" 2>/dev/null | sed -n 's/^[0-9]*+\(.*\)@users\.noreply\..*$/\1/p')"
    v=true; [ -z "${LAND_FAKE_UNVERIFIED:-}" ] || v=false
    git -C "$origin" cat-file -e "${2##*/}^{commit}" 2>/dev/null || { echo "HTTP 422: No commit found" >&2; exit 1; }
    jq -n --argjson v "$v" --arg l "$login" '{author: (if $l == "" then null else {login: $l} end), commit: {verification: {verified: $v}}}' | emit
    ;;
  */actions/workflows/release.yml/runs*|*/actions/workflows/desktop-release.yml/runs*)
    [ -z "${LAND_FAKE_RELEASE_ERROR:-}" ] || { echo "HTTP 502: Bad Gateway" >&2; exit 1; }
    f="$d/$(basename "${2%/runs*}").runs.json"; [ -e "$f" ] || f="$d/release-runs.json"
    emit <"$f"
    ;;
  */actions/runs/*/cancel)
    [ "$method" = POST ] || { echo "HTTP 404: Not Found" >&2; exit 1; }
    id="${2%/cancel}"; id="${id##*/}"
    jq --argjson id "$id" '(.workflow_runs[]|select(.id==$id)) += {status: "completed", conclusion: "cancelled"}' "$d/pr-runs.json" >"$d/pr-runs.next" && mv "$d/pr-runs.next" "$d/pr-runs.json"
    ;;
  *'/actions/runs?head_sha='*'&event=pull_request'*)
    sha="${2#*head_sha=}"; sha="${sha%%&*}"
    [ -z "${LAND_FAKE_PR_RUNS_FAIL:-}" ] || { echo '{"message":"Server Error 41 42","status":"502"}'; echo "gh: Server Error (HTTP 502)" >&2; exit 1; }
    if [ -e "$d/pr-runs.json" ] && [ "$sha" = "$(squash)" ]; then emit <"$d/pr-runs.json"; else echo '{"workflow_runs": []}' | emit; fi
    ;;
  *'/actions/runs?head_sha='*)
    sha="${2#*head_sha=}"; sha="${sha%%&*}"
    # The head branch's own push run at the squash, for a query that does not
    # say which branch.
    if [ -n "${LAND_FAKE_BRANCH_RUN:-}" ] && [[ $2 != *branch=main* ]]; then
      jq -n --arg sha "$sha" --arg c "$LAND_FAKE_BRANCH_RUN" '{workflow_runs: [{id: 99, path: ".github/workflows/tests.yml", head_sha: $sha, status: "completed", conclusion: $c, html_url: "https://example.invalid/runs/branch"}]}' | emit; exit 0
    fi
    c=success; if [ "$sha" = "$(squash)" ]; then c="${LAND_FAKE_MAINRUN:-success}"; fi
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

// landPreReceive is the forge's ruleset on a push: LAND_FAKE_PUSH=refuse
// refuses any update of main, as GitHub does a pusher who bypasses nothing.
// A push the script makes (LAND_GH is in its environment) leaves a marker.
// A branch that comes to main's tip has nothing left to merge: GitHub closes
// its pull request unmerged, one push of both refs included.
const landPreReceive = `#!/bin/sh
refs="$(cat)"
tip="$(printf '%s\n' "$refs" | awk '$3 == "refs/heads/main" { print $2 }')"
[ -n "$tip" ] || tip="$(git rev-parse -q --verify refs/heads/main)"
printf '%s\n' "$refs" | awk -v tip="$tip" '$3 != "refs/heads/main" && $2 == tip { found = 1 } END { exit !found }' && : >closed
printf '%s\n' "$refs" | while read -r _ _ ref; do
  [ "$ref" = refs/heads/main ] || continue
  if [ "${LAND_FAKE_PUSH:-}" = refuse ]; then
    echo "GH013: Repository rule violations found for refs/heads/main." >&2
    exit 1
  fi
  [ -z "${LAND_GH:-}" ] || : >"$LAND_GH/pushed-main"
done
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
	gnupg, key            string // the operator's keyring and signing key
	author                string // the squash's, landAuthor unless a test sets it
	head                  string
	env                   []string
}

// landAuthor wrote the pull request; the operator lands it.
const landAuthor = "a bot[bot] <1+bot[bot]@users.noreply.example>"

const landLines = "one\ntwo\nthree\nfour\nfive\nsix\nseven\neight\nnine\nten\n"

func newLandWorld(t *testing.T) *landWorld {
	t.Helper()
	// A world shares nothing with another: its test runs beside the others.
	t.Parallel()
	dir := t.TempDir()
	w := &landWorld{t: t, author: landAuthor, origin: filepath.Join(dir, "origin.git"), work: filepath.Join(dir, "work"), gh: filepath.Join(dir, "gh"), bin: filepath.Join(dir, "bin")}
	script := mustRead(t, scriptUnderTest(t, landScript))
	seed := filepath.Join(dir, "seed")
	mustMkdir(t, seed)
	gittest.InitRepo(t, seed)
	mustMkdir(t, filepath.Join(seed, "scripts", "ci"))
	testfs.WriteExecutable(t, filepath.Join(seed, "scripts", "ci", "land.sh"), script)
	w.gnupg, w.key = gittest.OperatorKey(t)
	mustWriteFile(t, filepath.Join(seed, "scripts", "ci", "main-signers"), "# keys\n"+w.key+" iterion test\n")
	mustWriteFile(t, filepath.Join(seed, "a.txt"), landLines)
	mustWriteFile(t, filepath.Join(seed, "b.txt"), "b\n")
	gittest.Run(t, seed, "add", "-A")
	gittest.Run(t, seed, "commit", "-q", "-m", "seed")
	gittest.Run(t, dir, "init", "-q", "--bare", w.origin)
	mustMkdir(t, filepath.Join(w.origin, "hooks"))
	testfs.WriteExecutable(t, filepath.Join(w.origin, "hooks", "pre-receive"), []byte(landPreReceive))
	gittest.Run(t, seed, "push", "-q", w.origin, "main:main")
	gittest.Run(t, dir, "clone", "-q", w.origin, w.work)
	for _, kv := range [][2]string{{"user.name", "iterion test"}, {"user.email", "test@iterion.invalid"}, {"commit.gpgsign", "false"}, {"user.signingkey", w.key}} {
		gittest.Run(t, w.work, "config", kv[0], kv[1])
	}
	gittest.Run(t, w.work, "checkout", "-q", "-b", "feat")
	mustWriteFile(t, filepath.Join(w.work, "a.txt"), strings.Replace(landLines, "one\n", "ONE\n", 1))
	gittest.Run(t, w.work, "commit", "-q", "--author="+landAuthor, "-am", "feat: line one")
	gittest.Run(t, w.work, "push", "-q", "origin", "feat")
	w.head = gittest.Run(t, w.work, "rev-parse", "HEAD")

	mustMkdir(t, w.gh)
	mustMkdir(t, w.bin)
	w.json("pr.json", map[string]any{"number": 7, "title": "feat: line one", "baseRefName": "main", "headRefName": "feat", "isCrossRepository": false})
	w.rules(landRequired...)
	w.json("checks.json", landChecks(15368, "success", landRequired...))
	w.json("release-runs.json", map[string]any{"workflow_runs": []any{}})
	testfs.WriteExecutable(t, filepath.Join(w.bin, "gh"), []byte(standInLandGH))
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
		"LAND_POLL=0", "LAND_POLLS=3", "GNUPGHOME="+w.gnupg,
		"HOME="+t.TempDir(), "TMPDIR="+t.TempDir(), "XDG_RUNTIME_DIR="+t.TempDir(),
		// The host's own values of the knobs never reach a test.
		"LAND_EXTRA_CHECKS=", "LAND_FAKE_MAINRUN=", "LAND_FAKE_PUSH=", "LAND_FAKE_UNMARKED=", "LAND_FAKE_UNVERIFIED=",
		"LAND_FAKE_NEWEST=", "LAND_FAKE_RELEASE_ERROR=", "LAND_FAKE_EDIT_FAIL=", "LAND_FAKE_VIEW_FAIL=", "LAND_FAKE_TITLE_FAIL=", "LAND_FAKE_PR_RUNS_FAIL=", "LAND_FAKE_BRANCH_RUN=", "LAND_FAKE_PENDING_FAIL=")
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
	testfs.WriteExecutable(w.t, filepath.Join(w.bin, "gh"), []byte(src))
}

// wrapGit puts a wrapper in front of git: body is bash run before it, with
// $args the call's arguments, $d the state directory and real the real git.
func (w *landWorld) wrapGit(body string) {
	w.t.Helper()
	inner, err := exec.LookPath("git")
	if err != nil {
		w.t.Fatal(err)
	}
	testfs.WriteExecutable(w.t, filepath.Join(w.bin, "git"),
		[]byte("#!/usr/bin/env bash\nset -u\nd=\"$LAND_GH\"\nargs=\"$*\"\nreal() { '"+inner+"' \"$@\"; }\n"+body+"\nexec '"+inner+"' \"$@\"\n"))
}

// atLanding is wrapGit's pattern of the push that lands. A case that bends
// that push reads back a file its wrapper wrote (landed): a pattern that no
// longer matches would leave the case testing nothing.
const atLanding = `[[ $args == *"push "*":refs/heads/main"* ]]`

// atPresenting is wrapGit's pattern of the push before it, which moves the
// pull request's branch to the squash, and atWithdrawing's of the one that
// moves it back; shown is wrapGH's, true while the branch stands on the squash.
const (
	atPresenting  = `[[ $args == *"push --porcelain "*":refs/heads/feat" ]]`
	atWithdrawing = `[[ $args == *"push -q --no-follow-tags "*":refs/heads/feat" ]]`
	shown         = `[ "$(git -C "$LAND_ORIGIN" log -1 --format=%cn refs/heads/feat)|$(git -C "$LAND_ORIGIN" log -1 --format=%an refs/heads/feat)" = "iterion test|a bot[bot]" ] && [ "$(git -C "$LAND_ORIGIN" log -1 --format=%s refs/heads/feat)" = "feat: line one (#7)" ]`
	// stopLand stops the script from a wrapper it called: the topmost shell of
	// its command line, which its subshells carry too.
	stopLand = `p=$PPID; line() { tr '\0' ' ' <"/proc/$1/cmdline"; }
  while q=$(awk '{print $4}' "/proc/$p/stat") && [ "$(line "$q")" = "$(line "$p")" ]; do p=$q; done
  kill -TERM "$p"`
)

// wayBack is the command the script says to put the branch back on head.
func wayBack(squash, head string) string {
	return "git push --force-with-lease=refs/heads/feat:" + squash + " origin " + head + ":refs/heads/feat"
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

// judged is the head the run judged last: the worktree's, which the landing
// leaves where it was while the head branch moves to the squash.
func (w *landWorld) judged() string {
	w.t.Helper()
	return gittest.Run(w.t, w.work, "rev-parse", "HEAD")
}

// realGPG writes in dir a gpg that is the host's.
func realGPG(t *testing.T, dir string) {
	t.Helper()
	gpg, err := exec.LookPath("gpg")
	if err != nil {
		t.Fatal(err)
	}
	testfs.WriteExecutable(t, filepath.Join(dir, "gpg"), []byte("#!/bin/sh\nexec '"+gpg+"' \"$@\"\n"))
}

func (w *landWorld) mergeTree(main, head string) string {
	w.t.Helper()
	return strings.SplitN(gittest.Run(w.t, w.origin, "merge-tree", "--write-tree", main, head), "\n", 2)[0]
}

// merged asserts the pull request landed as one squash of head over main,
// whose tree is their merge-tree, written by the pull request's author,
// committed and signed by the operator, on main and on the head branch, and
// that nothing asked GitHub to merge.
func (w *landWorld) merged(out string, code int, head, main string) {
	w.t.Helper()
	sq := w.originRef("refs/heads/main")
	if code != 0 || !strings.Contains(out, "LAND merged squash="+sq+" head="+head+" main="+main+" signer="+w.key+" verified=true") || !strings.Contains(out, "MAINRUN success") {
		w.t.Fatalf("land = %d, want merged and main's run green:\n%s", code, out)
	}
	if parents := gittest.Run(w.t, w.origin, "log", "-1", "--format=%P", sq); parents != main {
		w.t.Errorf("the squash's parents are %s, want main %s", parents, main)
	}
	if got, want := w.originRef(sq+"^{tree}"), w.mergeTree(main, head); got != want {
		w.t.Errorf("the squash's tree is %s, want the merge-tree %s", got, want)
	}
	if got, want := gittest.Run(w.t, w.origin, "log", "-1", "--format=%an <%ae>|%cn <%ce>", sq), w.author+"|iterion test <test@iterion.invalid>"; got != want {
		w.t.Errorf("the squash is by %s, want %s", got, want)
	}
	if raw, _, _ := strings.Cut(gittest.Run(w.t, w.origin, "cat-file", "commit", sq), "\n\n"); strings.Contains(raw, "\nencoding ") {
		w.t.Errorf("the squash names an encoding:\n%s", raw)
	}
	verify := gittest.Cmd(w.origin, "verify-commit", "--raw", sq)
	verify.Env = append(verify.Env, "GNUPGHOME="+w.gnupg)
	if raw, err := verify.CombinedOutput(); err != nil || !strings.Contains(string(raw), "VALIDSIG "+w.key) {
		w.t.Errorf("the squash is not signed by the operator's key: %v\n%s", err, raw)
	}
	branch := gittest.Run(w.t, w.work, "symbolic-ref", "HEAD")
	if got := w.originRef(branch); got != sq {
		w.t.Errorf("the head branch is at %s, not at the squash: GitHub would not mark the pull request merged", got)
	}
	if log := string(mustRead(w.t, filepath.Join(w.gh, "gh.log"))); strings.Contains(log, "pr merge") {
		w.t.Errorf("GitHub was asked to merge, which it signs with its own key:\n%s", log)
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
		if got := w.judged(); got != w.head {
			t.Errorf("the head moved to %s: a disjoint move of main is merged as it stands", got)
		}
	})
}

// TestLandNamesAReleaseThatWaits: a release CI cut and the operator has not
// signed is named when the landing arms, while it can still be signed, and
// once the landing moved main past it. Neither line, nor a forge that does
// not answer, changes the verdict.
//
// Mutations seen red: either call dropped; the two states swapped; an
// unreadable answer failing the landing, or saying nothing.
func TestLandNamesAReleaseThatWaits(t *testing.T) {
	const waits, behind = "release v1.1.0 waits for its signature", "release v1.1.0 is pending on "
	for _, tc := range []struct {
		name, env string
		pending   bool
		want      []string
	}{
		{name: "none", pending: false},
		{name: "one", pending: true, want: []string{waits, "LAND merged", behind, "MAINRUN"}},
		{name: "unread", pending: true, env: "LAND_FAKE_PENDING_FAIL=1", want: []string{"could not read whether a release waits", "LAND merged", "could not read whether a release waits", "MAINRUN"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newLandWorld(t)
			main := w.originRef("refs/heads/main")
			if tc.pending {
				gittest.Run(t, w.origin, "update-ref", "refs/tags/releaseflow-pending-v1.1.0", main)
			}
			out, code := w.land([]string{tc.env}, "7")
			w.merged(out, code, w.head, main)
			rest := out
			for _, want := range tc.want {
				i := strings.Index(rest, want)
				if i < 0 {
					t.Fatalf("no %q, in this order: %q\n%s", want, tc.want, out)
				}
				rest = rest[i+len(want):]
			}
			if !tc.pending && (strings.Contains(out, "waits") || strings.Contains(out, "is pending on")) {
				t.Errorf("a release is named, and none is pending:\n%s", out)
			}
		})
	}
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
		rebased := w.judged()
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
		rebased := w.judged()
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
		rebased := w.judged()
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
		testfs.WriteExecutable(t, filepath.Join(w.work, ".git", "hooks", "pre-rebase"), []byte("#!/bin/sh\necho 'a hook the test breaks' >&2\nexit 1\n"))
		out, code := w.land(nil, "7")
		w.notMerged(out, code, "rebase-failed: ", main)
		if !strings.Contains(out, "rebase-failed: a hook the test breaks") {
			t.Errorf("git's own line is not in the verdict:\n%s", out)
		}
		if strings.Contains(out, "rebase-conflict") {
			t.Errorf("a refused rebase read as a conflict:\n%s", out)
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
		{"a check run again and cancelled after a success", "checks-timeout", func(w *landWorld) {
			w.json("checks.json", append(landChecks(15368, "success", landRequired...), landChecks(15368, "cancelled", "test")...))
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
	t.Run("a squash GitHub does not verify", func(t *testing.T) {
		w := newLandWorld(t)
		out, code := w.land([]string{"LAND_FAKE_UNVERIFIED=1"}, "7")
		if code != 3 || !strings.Contains(out, "GitHub reads the squash as verified=false") || !strings.Contains(out, "MAINRUN success") {
			t.Errorf("land = %d:\n%s", code, out)
		}
	})
	t.Run("a pull request GitHub does not mark merged", func(t *testing.T) {
		w := newLandWorld(t)
		out, code := w.land([]string{"LAND_FAKE_UNMARKED=1"}, "7")
		if code != 3 || !strings.Contains(out, "does not mark pull request 7 merged") || !strings.Contains(out, "MAINRUN success") {
			t.Errorf("land = %d:\n%s", code, out)
		}
	})
	t.Run("a pull request GitHub marks merged late", func(t *testing.T) {
		w := newLandWorld(t)
		main := w.originRef("refs/heads/main")
		mustWriteFile(t, filepath.Join(w.gh, "late"), "6")
		out, code := w.land(nil, "7")
		w.merged(out, code, w.head, main)
		if strings.Contains(out, "close it by hand") {
			t.Errorf("a pull request merged since is still said open:\n%s", out)
		}
	})
	t.Run("a push to another repository than the one it judged", func(t *testing.T) {
		w := newLandWorld(t)
		elsewhere := filepath.Join(t.TempDir(), "mirror.git")
		gittest.Run(t, filepath.Dir(elsewhere), "clone", "-q", "--mirror", w.origin, elsewhere)
		gittest.Run(t, w.work, "config", "remote.origin.pushurl", elsewhere)
		main := w.originRef("refs/heads/main")
		out, code := w.land(nil, "7")
		w.notMerged(out, code, "branch-push-failed: GitHub does not show", main)
		if got := gittest.Run(t, elsewhere, "rev-parse", "refs/heads/main"); got != main {
			t.Errorf("the other repository's main moved to %s", got)
		}
	})
	t.Run("the pull request's runs unreadable", func(t *testing.T) {
		w := newLandWorld(t)
		main := w.originRef("refs/heads/main")
		out, code := w.land([]string{"LAND_FAKE_PR_RUNS_FAIL=1"}, "7")
		w.merged(out, code, w.head, main)
		if log := string(mustRead(t, filepath.Join(w.gh, "gh.log"))); strings.Contains(log, "/cancel") {
			t.Errorf("an error's body was read as runs to cancel:\n%s", log)
		}
	})
	t.Run("the pull request's own runs on the squash cancelled", func(t *testing.T) {
		w := newLandWorld(t)
		main := w.originRef("refs/heads/main")
		w.json("pr-runs.json", map[string]any{"workflow_runs": []any{map[string]any{"id": 41, "status": "in_progress"}, map[string]any{"id": 42, "status": "completed", "conclusion": "success"}, map[string]any{"id": 43, "status": "queued"}}})
		out, code := w.land(nil, "7")
		w.merged(out, code, w.head, main)
		log := string(mustRead(t, filepath.Join(w.gh, "gh.log")))
		for id, want := range map[string]int{"41": 1, "42": 0, "43": 1} {
			if n := strings.Count(log, "actions/runs/"+id+"/cancel"); n != want {
				t.Errorf("run %s cancelled %d times, want %d", id, n, want)
			}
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
	t.Run("main's run red under the head branch's green one", func(t *testing.T) {
		w := newLandWorld(t)
		out, code := w.land([]string{"LAND_FAKE_MAINRUN=failure", "LAND_FAKE_BRANCH_RUN=success"}, "7")
		if code != 3 || !strings.Contains(out, "MAINRUN failure") {
			t.Errorf("land = %d:\n%s", code, out)
		}
	})
	t.Run("main's run red", func(t *testing.T) {
		w := newLandWorld(t)
		out, code := w.land([]string{"LAND_FAKE_MAINRUN=failure"}, "7")
		if code != 3 || !strings.Contains(out, "verified=true") || !strings.Contains(out, "MAINRUN failure") {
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
		testfs.WriteExecutable(t, filepath.Join(dir, name), []byte("#!/bin/sh\ntouch '"+marker+"'\nexec '"+real+"' \"$@\"\n"))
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
			testfs.WriteExecutable(t, filepath.Join(hooks, hook), []byte("#!/bin/sh\ntouch '"+marker+"'\n"))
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

// TestLandFollowsWhatThePushDid: a push git reports as failed is judged on
// main — holding the squash, it landed; unmoved under an unmoved head, it is
// no merge, said once with the forge's reason; anything unreadable is exit 3,
// never "no merge" nor "merged". A main or a head that moved under either push
// refuses it, and everything is judged again.
func TestLandFollowsWhatThePushDid(t *testing.T) {
	landed := func(t *testing.T, w *landWorld) {
		t.Helper()
		if n := strings.Count(string(mustRead(t, filepath.Join(w.gh, "bent"))), "push"); n != 1 {
			t.Fatalf("the landing push was bent %d times, want 1", n)
		}
	}
	const lost = `if ` + atLanding + `; then echo push >>"$d/bent"; real "$@"; echo "fatal: the remote end hung up unexpectedly" >&2; exit 128; fi`
	t.Run("git fails after the push landed", func(t *testing.T) {
		w := newLandWorld(t)
		main := w.originRef("refs/heads/main")
		w.wrapGit(lost)
		out, code := w.land(nil, "7")
		w.merged(out, code, w.head, main)
		landed(t, w)
		if !strings.Contains(out, "but main holds the squash") {
			t.Errorf("the failed answer is not said:\n%s", out)
		}
	})
	t.Run("another pull request lands right after", func(t *testing.T) {
		w := newLandWorld(t)
		main := w.originRef("refs/heads/main")
		w.wrapGit(`if ` + atLanding + `; then echo push >>"$d/bent"; real "$@" || exit; args=land
` + pushOnce(`land`, "main", "b.txt", "later") + `
exit 0; fi`)
		out, code := w.land(nil, "7")
		landed(t, w)
		later := strings.TrimSpace(string(mustRead(t, filepath.Join(w.gh, "pushed"))))
		sq := w.originRef(later + "^")
		if code != 0 || !strings.Contains(out, "LAND merged squash="+sq+" ") || w.originRef(sq+"^") != main {
			t.Errorf("land = %d, want %s merged under a later push:\n%s", code, sq, out)
		}
	})
	// One read of main that fails, or does not know the squash yet, is read
	// again: main's run is followed to its red end.
	for name, answer := range map[string]string{
		"is a server error":            `echo '{"message":"Server Error","status":"502"}'; echo "gh: Server Error (HTTP 502)" >&2; exit 1`,
		"meets the rate limit":         `echo '{"message":"You have exceeded a secondary rate limit"}'; echo "gh: You have exceeded a secondary rate limit (HTTP 403)" >&2; exit 1`,
		"does not know the squash yet": `echo '{"message":"Not Found","status":"404"}'; echo "gh: Not Found (HTTP 404)" >&2; exit 1`,
	} {
		t.Run("the first read after the landing "+name, func(t *testing.T) {
			w := newLandWorld(t)
			w.json("pr-runs.json", map[string]any{"workflow_runs": []any{map[string]any{"id": 41, "status": "in_progress"}}})
			w.wrapGH(`if [[ $args == *"/compare/"* ]] && [ ! -e "$d/once" ]; then : >"$d/once"; ` + answer + `; fi`)
			out, code := w.land([]string{"LAND_FAKE_MAINRUN=failure"}, "7")
			mustRead(t, filepath.Join(w.gh, "once"))
			if code == 0 || !strings.Contains(out, "LAND merged squash=") || !strings.Contains(out, "MAINRUN failure") || !strings.Contains(out, "cancelled the pull request's run 41") {
				t.Errorf("land = %d, want the landing followed to main's red run:\n%s", code, out)
			}
		})
	}
	t.Run("main cannot be read after the push landed", func(t *testing.T) {
		w := newLandWorld(t)
		w.wrapGH(`if [[ $args == *"/compare/"* ]]; then echo '{"message":"Server Error","status":"502"}'; echo "gh: Server Error (HTTP 502)" >&2; exit 1; fi`)
		out, code := w.land(nil, "7")
		if code != 3 || !strings.Contains(out, "LAND merge-unaccounted") || strings.Contains(out, "LAND merged") || strings.Contains(out, "LAND no-merge") {
			t.Errorf("land = %d, want a verdict that says it does not know:\n%s", code, out)
		}
	})
	t.Run("git fails after the push landed, and so does the state's read", func(t *testing.T) {
		w := newLandWorld(t)
		w.wrapGit(lost)
		out, code := w.land([]string{"LAND_FAKE_VIEW_FAIL=1"}, "7")
		landed(t, w)
		if code != 3 || !strings.Contains(out, "but main holds the squash") || !strings.Contains(out, "does not mark pull request 7 merged (unreadable)") || strings.Contains(out, "LAND no-merge") {
			t.Errorf("land = %d:\n%s", code, out)
		}
	})
	for name, answer := range map[string]string{
		"main cannot be read":            `echo '{"message":"Server Error","status":"502"}'; echo "gh: Server Error (HTTP 502)" >&2; exit 1`,
		"main reads as nothing it knows": `echo unknown; exit 0`,
	} {
		// The forge names a refusal it did not make: only main can settle it.
		t.Run("git reports a refusal after the push landed, and "+name, func(t *testing.T) {
			w := newLandWorld(t)
			w.wrapGit(`if ` + atLanding + `; then echo push >>"$d/bent"; real "$@" >/dev/null; s="${args##*origin }"; s="${s%%:*}"
  printf '!\t%s:refs/heads/main\t[remote rejected] (internal error)\n' "$s"; exit 1; fi`)
			w.wrapGH(`if [[ $args == *"/compare/"* ]]; then ` + answer + `; fi`)
			out, code := w.land(nil, "7")
			landed(t, w)
			if code != 3 || !strings.Contains(out, "LAND merge-unaccounted") || strings.Contains(out, "LAND no-merge") || strings.Contains(out, "LAND merged") {
				t.Errorf("land = %d:\n%s", code, out)
			}
			if sq := w.originRef("refs/heads/main"); w.originRef("refs/heads/feat") != sq || !strings.Contains(out, "if main never takes it, put it back with "+wayBack(sq, w.head)) {
				t.Errorf("the branch left the squash main took, or the way back is not said:\n%s", out)
			}
		})
	}
	t.Run("git reports a refusal after the push landed, and one read of main fails", func(t *testing.T) {
		w := newLandWorld(t)
		main := w.originRef("refs/heads/main")
		w.wrapGit(`if ` + atLanding + `; then echo push >>"$d/bent"; real "$@" >/dev/null; s="${args##*origin }"; s="${s%%:*}"
  printf '!\t%s:refs/heads/main\t[remote rejected] (internal error)\n' "$s"; exit 1; fi`)
		w.wrapGH(`if [[ $args == *"/compare/"* ]] && [ ! -e "$d/once" ]; then : >"$d/once"; echo "gh: Server Error (HTTP 502)" >&2; exit 1; fi`)
		out, code := w.land(nil, "7")
		landed(t, w)
		mustRead(t, filepath.Join(w.gh, "once"))
		w.merged(out, code, w.head, main)
	})
	t.Run("the forge takes the push after the connection is lost", func(t *testing.T) {
		w := newLandWorld(t)
		main := w.originRef("refs/heads/main")
		// The client dies unanswered; the forge lands it at the third read.
		w.wrapGit(`if ` + atLanding + `; then echo push >>"$d/bent"
  s="${args##*origin }"; s="${s%%:*}"; real push -q "$LAND_ORIGIN" "$s:refs/heads/late-objects"; echo "$s" >"$d/taken"
  echo "send-pack: unexpected disconnect while reading sideband packet" >&2; echo "fatal: the remote end hung up unexpectedly" >&2; exit 128
fi`)
		w.wrapGH(`if [[ $args == *"/compare/"* ]] && [ -e "$d/taken" ]; then
  echo x >>"$d/reads"
  if [ "$(wc -l <"$d/reads")" -eq 3 ]; then s="$(cat "$d/taken")"; git -C "$LAND_ORIGIN" update-ref refs/heads/main "$s"; fi
fi`)
		out, code := w.land(nil, "7")
		w.merged(out, code, w.head, main)
		landed(t, w)
		if strings.Contains(out, "LAND no-merge") {
			t.Errorf("a push the forge took was said refused:\n%s", out)
		}
	})
	t.Run("the connection is lost and main never moves", func(t *testing.T) {
		w := newLandWorld(t)
		main := w.originRef("refs/heads/main")
		w.wrapGit(`if ` + atLanding + `; then echo push >>"$d/bent"; echo "fatal: the remote end hung up unexpectedly" >&2; exit 128; fi`)
		out, code := w.land(nil, "7")
		landed(t, w)
		if code != 3 || !strings.Contains(out, "LAND merge-unaccounted") || strings.Contains(out, "LAND no-merge") || strings.Contains(out, "LAND merged") {
			t.Errorf("land = %d, want a verdict that says it does not know:\n%s", code, out)
		}
		if got := w.originRef("refs/heads/main"); got != main {
			t.Errorf("main moved to %s", got)
		}
		if sq := w.originRef("refs/heads/feat"); !strings.Contains(out, "if main never takes it, put it back with "+wayBack(sq, w.head)) {
			t.Errorf("the way back is not said:\n%s", out)
		}
		if n := strings.Count(string(mustRead(t, filepath.Join(w.gh, "gh.log"))), "/compare/"); n != 20 {
			t.Errorf("main was read %d times before giving up, want 20", n)
		}
	})
	t.Run("the connection never opens", func(t *testing.T) {
		w := newLandWorld(t)
		main := w.originRef("refs/heads/main")
		gittest.Run(t, w.work, "config", "remote.origin.receivepack", `sh -c "echo 'Permission denied (publickey).' >&2; exit 255"`)
		out, code := w.land(nil, "7")
		w.notMerged(out, code, "branch-push-failed", main)
		if !strings.Contains(out, "Permission denied (publickey)") {
			t.Errorf("the reason is not said:\n%s", out)
		}
	})
	t.Run("the connection of main's push never opens", func(t *testing.T) {
		w := newLandWorld(t)
		main := w.originRef("refs/heads/main")
		w.wrapGit(`if ` + atLanding + `; then echo push >>"$d/bent"; real -c remote.origin.receivepack="sh -c 'echo Permission denied >&2; exit 255'" "$@"; exit; fi`)
		out, code := w.land(nil, "7")
		landed(t, w)
		w.notMerged(out, code, "push-refused", main)
		if !strings.Contains(out, "Permission denied") || w.originRef("refs/heads/feat") != w.head {
			t.Errorf("the reason is not said, or the branch is not back on %s:\n%s", w.head, out)
		}
	})
	t.Run("the forge refuses the push, and how main compares cannot be read", func(t *testing.T) {
		w := newLandWorld(t)
		main := w.originRef("refs/heads/main")
		w.wrapGH(`if [[ $args == *"/compare/"* ]]; then : >"$d/unread"; echo '{"message":"Server Error"}'; echo "gh: Server Error (HTTP 502)" >&2; exit 1; fi`)
		out, code := w.land([]string{"LAND_FAKE_PUSH=refuse"}, "7")
		mustRead(t, filepath.Join(w.gh, "unread"))
		w.notMerged(out, code, "push-refused", main)
	})
	t.Run("the forge refuses the push, and one read of the pull request fails", func(t *testing.T) {
		w := newLandWorld(t)
		main := w.originRef("refs/heads/main")
		w.wrapGit(`if ` + atLanding + `; then echo push >>"$d/pushes"; fi`)
		w.wrapGH(`if [[ $args == "pr view"* ]] && [ -e "$d/pushes" ] && [ ! -e "$d/once" ]; then : >"$d/once"; echo "HTTP 502: Bad Gateway" >&2; exit 1; fi`)
		out, code := w.land([]string{"LAND_FAKE_PUSH=refuse"}, "7")
		mustRead(t, filepath.Join(w.gh, "once"))
		w.notMerged(out, code, "push-refused", main)
	})
	t.Run("the forge refuses the push, and main cannot be read before the next round", func(t *testing.T) {
		w := newLandWorld(t)
		main := w.originRef("refs/heads/main")
		w.wrapGH(`f=""; [[ $args != *"/compare/"* ]] || f=c1; [[ $args != *"/git/ref/heads/main"* ]] || [ ! -e "$d/c1" ] || f=c2
if [ -n "$f" ] && [ ! -e "$d/$f" ]; then : >"$d/$f"; echo "gh: Server Error (HTTP 502)" >&2; exit 1; fi`)
		out, code := w.land([]string{"LAND_FAKE_PUSH=refuse"}, "7")
		mustRead(t, filepath.Join(w.gh, "c2"))
		w.notMerged(out, code, "push-refused", main)
		if got := w.originRef("refs/heads/feat"); got != w.head {
			t.Errorf("the branch is at %s, not back on %s:\n%s", got, w.head, out)
		}
	})
	t.Run("the forge never reports the refs", func(t *testing.T) {
		w := newLandWorld(t)
		w.wrapGit(`if ` + atLanding + `; then echo push >>"$d/bent"; s="${args##*origin }"; s="${s%%:*}"
  printf '!\t%s:refs/heads/main\t[remote failure] (remote failed to report status)\n' "$s"; exit 1; fi`)
		out, code := w.land(nil, "7")
		landed(t, w)
		if code != 3 || !strings.Contains(out, "LAND merge-unaccounted") || strings.Contains(out, "LAND no-merge") {
			t.Errorf("land = %d, want a verdict that says it does not know:\n%s", code, out)
		}
	})
	t.Run("the forge refuses the push", func(t *testing.T) {
		w := newLandWorld(t)
		main := w.originRef("refs/heads/main")
		w.wrapGit(`if ` + atLanding + `; then echo push >>"$d/pushes"; fi`)
		out, code := w.land([]string{"LAND_FAKE_PUSH=refuse"}, "7")
		w.notMerged(out, code, "push-refused", main)
		if !strings.Contains(out, "Repository rule violations found") {
			t.Errorf("the forge's reason is not said:\n%s", out)
		}
		if n := strings.Count(string(mustRead(t, filepath.Join(w.gh, "pushes"))), "push"); n != 1 {
			t.Errorf("the refused push was tried %d times", n)
		}
		if got := w.originRef("refs/heads/feat"); got != w.head {
			t.Errorf("the head branch moved to %s on a refused push", got)
		}
	})
	t.Run("another pull request lands under the push", func(t *testing.T) {
		w := newLandWorld(t)
		w.wrapGit(`if ` + atLanding + `; then args="land"; fi
` + pushOnce(`land`, "main", "b.txt", "later"))
		out, code := w.land(nil, "7")
		main := strings.TrimSpace(string(mustRead(t, filepath.Join(w.gh, "pushed"))))
		if !strings.Contains(out, "a condition failed before the merge, again") {
			t.Errorf("the move of main under the push was not judged again:\n%s", out)
		}
		w.merged(out, code, w.head, main)
	})
	t.Run("another pull request lands under the push, and one read of main fails", func(t *testing.T) {
		w := newLandWorld(t)
		w.wrapGit(`if ` + atLanding + `; then args="land"; fi
` + pushOnce(`land`, "main", "b.txt", "later"))
		// The second read is the next round's first.
		w.wrapGH(`if [[ $args == *"/compare/"* ]]; then echo x >>"$d/reads"; if [ "$(wc -l <"$d/reads")" -eq 2 ]; then echo '{"message":"Server Error"}'; echo "gh: Server Error (HTTP 502)" >&2; exit 1; fi; fi`)
		out, code := w.land(nil, "7")
		w.merged(out, code, w.head, strings.TrimSpace(string(mustRead(t, filepath.Join(w.gh, "pushed")))))
	})
	t.Run("the squash lands after git named a refusal, and main cannot be read", func(t *testing.T) {
		w := newLandWorld(t)
		w.wrapGit(`if ` + atLanding + `; then echo push >>"$d/bent"; s="${args##*origin }"; s="${s%%:*}"; real push -q "$LAND_ORIGIN" "$s:refs/heads/late-objects"; echo "$s" >"$d/taken"
  printf '!\t%s:refs/heads/main\t[remote rejected] (internal error)\n' "$s"; exit 1; fi`)
		w.wrapGH(`if [[ $args == "pr view"* ]] && [ -e "$d/taken" ]; then git -C "$LAND_ORIGIN" update-ref refs/heads/main "$(cat "$d/taken")"; : >"$d/landed"; fi
if [[ $args == *"/compare/"* ]] && [ -e "$d/landed" ]; then echo '{"message":"Server Error"}'; echo "gh: Server Error (HTTP 502)" >&2; exit 1; fi`)
		out, code := w.land(nil, "7")
		landed(t, w)
		mustRead(t, filepath.Join(w.gh, "landed"))
		if code != 3 || !strings.Contains(out, "LAND merge-unaccounted") || strings.Contains(out, "LAND no-merge") {
			t.Errorf("land = %d, want a verdict that says it does not know:\n%s", code, out)
		}
	})
	t.Run("the squash lands after git named a refusal", func(t *testing.T) {
		w := newLandWorld(t)
		main := w.originRef("refs/heads/main")
		// Refused by name, read without the squash, then on main.
		w.wrapGit(`if ` + atLanding + `; then echo push >>"$d/bent"; s="${args##*origin }"; s="${s%%:*}"; real push -q "$LAND_ORIGIN" "$s:refs/heads/late-objects"; echo "$s" >"$d/taken"
  printf '!\t%s:refs/heads/main\t[remote rejected] (internal error)\n' "$s"; exit 1; fi`)
		w.wrapGH(`if [[ $args == "pr view"* ]] && [ -e "$d/taken" ]; then git -C "$LAND_ORIGIN" update-ref refs/heads/main "$(cat "$d/taken")"; fi`)
		out, code := w.land(nil, "7")
		landed(t, w)
		// The branch went back before main took the squash: GitHub does not
		// mark the pull request merged, and the script says so.
		if sq := w.originRef("refs/heads/main"); code != 3 || w.originRef(sq+"^") != main || w.originRef("refs/heads/feat") != w.head || !strings.Contains(out, "does not mark pull request 7 merged (OPEN "+w.head+")") ||
			strings.Contains(out, "LAND no-merge") || !strings.Contains(out, "main holds the squash the last round pushed") {
			t.Errorf("land = %d, want a squash main took followed:\n%s", code, out)
		}
	})
	t.Run("the head moves under the push", func(t *testing.T) {
		w := newLandWorld(t)
		main := w.originRef("refs/heads/main")
		// Another session's fetch, in the clone they share, reads the move:
		// a lease on the tracking ref would let the push overwrite it.
		w.wrapGit(`if ` + atPresenting + `; then args="land"; fi
` + pushOnce(`land`, "feat", "x.txt", "sneaked") + `
if [[ $args == land ]]; then real -C '` + w.work + `' fetch -q origin feat; fi`)
		out, code := w.land(nil, "7")
		w.notMerged(out, code, "worktree-head-is-not-the-pr-head", main)
		if got, want := w.originRef("refs/heads/feat"), strings.TrimSpace(string(mustRead(t, filepath.Join(w.gh, "pushed")))); got != want {
			t.Errorf("the head branch is at %s, want the commit pushed to it %s", got, want)
		}
	})
}

// TestLandMovesTheBranchBeforeMain: GitHub marks a pull request merged when
// main reaches the commit it already shows as its head, and closes it unmerged
// when its branch comes to main's tip. So the branch takes the squash first,
// main follows once GitHub shows it, and whatever stops the landing in between
// leaves main alone and the branch back on the head that was judged.
func TestLandMovesTheBranchBeforeMain(t *testing.T) {
	back := func(t *testing.T, w *landWorld, out string) {
		t.Helper()
		if got := w.originRef("refs/heads/feat"); got != w.head || !strings.Contains(out, "branch is back on "+w.head) {
			t.Errorf("the branch is at %s, not back on %s, or it is not said:\n%s", got, w.head, out)
		}
	}
	t.Run("GitHub is slow to show the branch", func(t *testing.T) {
		w := newLandWorld(t)
		main := w.originRef("refs/heads/main")
		w.wrapGit(`if ` + atLanding + `; then wc -l <"$d/slow" >"$d/waited"; fi`)
		w.wrapGH(`if [[ $args == "pr view"*headRefOid* ]] && ` + shown + ` && [ "$(cat "$d/slow" 2>/dev/null | wc -l)" -lt 4 ]; then echo x >>"$d/slow"; echo "OPEN ` + w.head + `"; exit 0; fi`)
		out, code := w.land(nil, "7")
		w.merged(out, code, w.head, main)
		if n := strings.TrimSpace(string(mustRead(t, filepath.Join(w.gh, "waited")))); n != "4" {
			t.Errorf("main was pushed after %s reads, before GitHub showed the branch", n)
		}
		if strings.Contains(out, "is back on") {
			t.Errorf("the branch went back, which starts its checks again, instead of waiting:\n%s", out)
		}
	})
	t.Run("GitHub never shows the branch", func(t *testing.T) {
		w := newLandWorld(t)
		main := w.originRef("refs/heads/main")
		w.wrapGH(`if [[ $args == "pr view"*headRefOid* ]] && ` + shown + `; then echo "OPEN ` + w.head + `"; exit 0; fi`)
		out, code := w.land(nil, "7")
		w.notMerged(out, code, "branch-push-failed: GitHub does not show", main)
		back(t, w, out)
	})
	t.Run("the pull request is closed while its branch moves", func(t *testing.T) {
		w := newLandWorld(t)
		main := w.originRef("refs/heads/main")
		w.wrapGH(`if [[ $args == "pr view"*headRefOid* ]] && ` + shown + `; then jq '.state="CLOSED"' "$d/pr.json" >"$d/pr.next" && mv "$d/pr.next" "$d/pr.json"; fi`)
		out, code := w.land(nil, "7")
		w.notMerged(out, code, "pr-not-open (CLOSED", main)
		back(t, w, out)
	})
	t.Run("the answer to the branch's push is lost", func(t *testing.T) {
		w := newLandWorld(t)
		main := w.originRef("refs/heads/main")
		w.wrapGit(`if ` + atPresenting + `; then real "$@" >/dev/null; echo "fatal: the remote end hung up unexpectedly" >&2; exit 128; fi`)
		out, code := w.land(nil, "7")
		w.notMerged(out, code, "branch-push-failed: fatal: the remote end hung up", main)
		back(t, w, out)
	})
	t.Run("main moves while the branch waits", func(t *testing.T) {
		w := newLandWorld(t)
		w.wrapGit(`if ` + atLanding + `; then echo push >>"$d/pushes"; fi`)
		w.wrapGH(`if [[ $args == "pr view"*headRefOid* ]] && ` + shown + `; then args=land; fi
` + pushOnce(`land`, "main", "b.txt", "later"))
		out, code := w.land(nil, "7")
		w.merged(out, code, w.head, strings.TrimSpace(string(mustRead(t, filepath.Join(w.gh, "pushed")))))
		if n := strings.Count(string(mustRead(t, filepath.Join(w.gh, "pushes"))), "push"); n != 1 {
			t.Errorf("main was pushed %d times, want once, on the new main:\n%s", n, out)
		}
	})
	t.Run("a release run starts while the branch waits", func(t *testing.T) {
		w := newLandWorld(t)
		main := w.originRef("refs/heads/main")
		w.wrapGit(`if ` + atLanding + `; then [ ! -e "$d/release-runs" ] || : >"$d/beside"; fi`)
		w.wrapGH(`if [[ $args == "pr view"*headRefOid* ]]; then
  if ` + shown + `; then [ -e "$d/started" ] || : >"$d/release-runs"; : >"$d/started"; else rm -f "$d/release-runs"; fi
fi
if [[ $args == *"/release.yml/runs"* ]] && [ -e "$d/release-runs" ]; then echo '{"workflow_runs":[{"id":1,"status":"queued"}]}' | jq -r "${@: -1}"; exit 0; fi`)
		out, code := w.land(nil, "7")
		mustRead(t, filepath.Join(w.gh, "started"))
		w.merged(out, code, w.head, main)
		if _, err := os.Stat(filepath.Join(w.gh, "beside")); err == nil || !strings.Contains(out, "a release run started while the branch took the squash") {
			t.Errorf("main was pushed beside a release run (%v):\n%s", err, out)
		}
	})
	t.Run("the script is stopped while the branch waits", func(t *testing.T) {
		w := newLandWorld(t)
		main := w.originRef("refs/heads/main")
		w.wrapGH(`if [[ $args == "pr view"*headRefOid* ]] && ` + shown + ` && [ ! -e "$d/stopped" ]; then
  : >"$d/stopped"; ` + stopLand + `
fi`)
		out, code := w.land(nil, "7")
		mustRead(t, filepath.Join(w.gh, "stopped"))
		if code == 0 || w.originRef("refs/heads/main") != main || strings.Contains(out, "LAND merged") {
			t.Errorf("land = %d, main at %s:\n%s", code, w.originRef("refs/heads/main"), out)
		}
		back(t, w, out)
	})
	t.Run("the script is stopped while main takes the squash", func(t *testing.T) {
		w := newLandWorld(t)
		w.wrapGit(`if ` + atLanding + `; then : >"$d/stopped"; real "$@"; ` + stopLand + `; exit 0; fi`)
		out, code := w.land(nil, "7")
		mustRead(t, filepath.Join(w.gh, "stopped"))
		if sq := w.originRef("refs/heads/main"); code == 0 || w.originRef("refs/heads/feat") != sq || sq == w.head {
			t.Errorf("land = %d, main at %s and the branch at %s, want both on the squash:\n%s", code, sq, w.originRef("refs/heads/feat"), out)
		}
	})
	t.Run("GitHub is slow to show the branch back", func(t *testing.T) {
		w := newLandWorld(t)
		w.wrapGH(`if [[ $args == "pr view"*headRefOid* ]]; then
  if ` + shown + `; then git -C "$LAND_ORIGIN" rev-parse refs/heads/feat >"$d/squash"; [ -e "$d/pushed" ] || args=land
  elif [ -e "$d/squash" ] && [ "$(cat "$d/slow" 2>/dev/null | wc -l)" -lt 3 ]; then echo x >>"$d/slow"; echo "OPEN $(cat "$d/squash")"; exit 0; fi
fi
` + pushOnce(`land`, "main", "b.txt", "later"))
		out, code := w.land(nil, "7")
		w.merged(out, code, w.head, strings.TrimSpace(string(mustRead(t, filepath.Join(w.gh, "pushed")))))
		if n := strings.Count(string(mustRead(t, filepath.Join(w.gh, "slow"))), "x"); n != 3 {
			t.Errorf("the branch was read %d times before the next round, want 3", n)
		}
	})
	t.Run("the checks are the judged head's, not the squash's", func(t *testing.T) {
		w := newLandWorld(t)
		main := w.originRef("refs/heads/main")
		w.json("checks."+w.head+".json", landChecks(15368, "success", landRequired...))
		w.json("checks.json", []landCheck{})
		out, code := w.land(nil, "7")
		w.merged(out, code, w.head, main)
	})
	// GitHub makes the run of a check when the jobs it needs are done: a head
	// whose checks run again shows its former `test` until then, and a cancelled
	// one when the next move of the branch supersedes them.
	t.Run("the branch's move cancels a check the head was reporting again", func(t *testing.T) {
		w := newLandWorld(t)
		f := "checks." + w.head + ".json"
		w.json(f, landChecks(15368, "success", landRequired...))
		w.wrapGit(`if ` + atWithdrawing + `; then echo x >>"$d/back"; fi
if ` + atPresenting + ` && [ -e "$d/back" ]; then jq '. + [{name: "test", status: "completed", conclusion: "cancelled", app: {id: 15368}}]' "$d/` + f + `" >"$d/c2" && mv "$d/c2" "$d/` + f + `"; fi`)
		w.wrapGH(`if [[ $args == "pr view"*headRefOid* ]] && ` + shown + `; then args=land; fi
` + pushOnce(`land`, "main", "b.txt", "later"))
		out, code := w.land(nil, "7")
		w.merged(out, code, w.head, strings.TrimSpace(string(mustRead(t, filepath.Join(w.gh, "pushed")))))
		if n := strings.Count(string(mustRead(t, filepath.Join(w.gh, "back"))), "x"); n != 1 {
			t.Errorf("the branch went back %d times for one move of main:\n%s", n, out)
		}
	})
	// Before the move nothing of the script's cancels it. GitHub lists the last
	// attempt of a suite alone: a red one run again, then cancelled, reads so.
	t.Run("a check is run again and cancelled before the branch moves", func(t *testing.T) {
		w := newLandWorld(t)
		main := w.originRef("refs/heads/main")
		f := "checks." + w.head + ".json"
		w.json(f, landChecks(15368, "success", landRequired...))
		// The probe is the first signature, the squash the second.
		w.wrapGit(`if ` + atPresenting + `; then : >"$d/moved"; fi
if [[ $args == *" commit-tree -S "* ]]; then echo x >>"$d/signed"; if [ "$(wc -l <"$d/signed")" -eq 2 ]; then jq '. + [{name: "test", status: "completed", conclusion: "cancelled", app: {id: 15368}}]' "$d/` + f + `" >"$d/c2" && mv "$d/c2" "$d/` + f + `"; fi; fi`)
		out, code := w.land(nil, "7")
		w.notMerged(out, code, "checks-timeout", main)
		if _, err := os.Stat(filepath.Join(w.gh, "moved")); err == nil {
			t.Errorf("the branch moved over a check to wait for:\n%s", out)
		}
	})
	t.Run("a check runs again over the green that was judged", func(t *testing.T) {
		w := newLandWorld(t)
		main := w.originRef("refs/heads/main")
		f := "checks." + w.head + ".json"
		w.json(f, landChecks(15368, "success", landRequired...))
		w.wrapGit(`if ` + atPresenting + `; then jq '. + [{name: "test", status: "in_progress", conclusion: null, app: {id: 15368}}]' "$d/` + f + `" >"$d/c2" && mv "$d/c2" "$d/` + f + `"; fi`)
		out, code := w.land(nil, "7")
		w.notMerged(out, code, "checks-timeout", main)
		back(t, w, out)
	})
	t.Run("a check run again turns red over the green that was judged", func(t *testing.T) {
		w := newLandWorld(t)
		main := w.originRef("refs/heads/main")
		f := "checks." + w.head + ".json"
		w.json(f, landChecks(15368, "success", landRequired...))
		w.wrapGit(`if ` + atPresenting + `; then jq '. + [{name: "test", status: "completed", conclusion: "failure", app: {id: 15368}}]' "$d/` + f + `" >"$d/c2" && mv "$d/c2" "$d/` + f + `"; fi`)
		out, code := w.land(nil, "7")
		w.notMerged(out, code, "required-check-red", main)
		back(t, w, out)
	})
	t.Run("somebody pushes to the branch once GitHub has shown it", func(t *testing.T) {
		w := newLandWorld(t)
		main := w.originRef("refs/heads/main")
		w.wrapGit(`if ` + atLanding + `; then args="land"; fi
` + pushOnce(`land`, "feat", "x.txt", "sneaked"))
		out, code := w.land(nil, "7")
		w.notMerged(out, code, "worktree-head-is-not-the-pr-head", main)
		if got, want := w.originRef("refs/heads/feat"), strings.TrimSpace(string(mustRead(t, filepath.Join(w.gh, "pushed")))); got != want {
			t.Errorf("the branch is at %s, want the commit pushed to it %s", got, want)
		}
	})
	t.Run("the branch goes back to main once GitHub has shown it", func(t *testing.T) {
		// The squash is a fast-forward of it: without the lease, one push moves
		// both refs, which closes the pull request unmerged.
		w := newLandWorld(t)
		main := w.originRef("refs/heads/main")
		w.wrapGit(`if ` + atLanding + `; then git --git-dir="$LAND_ORIGIN" update-ref refs/heads/feat ` + main + `; fi`)
		out, code := w.land(nil, "7")
		w.notMerged(out, code, "pr-not-open", main)
	})
	t.Run("one read of main fails once the branch is shown", func(t *testing.T) {
		w := newLandWorld(t)
		main := w.originRef("refs/heads/main")
		w.wrapGit(`if ` + atWithdrawing + `; then : >"$d/withdrawn"; fi`)
		w.wrapGH(`if [[ $args == *"/git/ref/heads/main"* ]] && ` + shown + ` && [ ! -e "$d/once" ]; then : >"$d/once"; echo "HTTP 502: Bad Gateway" >&2; exit 1; fi`)
		out, code := w.land(nil, "7")
		mustRead(t, filepath.Join(w.gh, "once"))
		w.merged(out, code, w.head, main)
		if _, err := os.Stat(filepath.Join(w.gh, "withdrawn")); err == nil {
			t.Errorf("the branch went back, its checks to run again, over one failed read:\n%s", out)
		}
	})
	t.Run("the script is killed while main is refused", func(t *testing.T) {
		w := newLandWorld(t)
		main := w.originRef("refs/heads/main")
		w.wrapGH(`if [[ $args == *"/compare/"* ]]; then : >"$d/stopped"; ` + stopLand + `; fi`)
		out, _ := w.land([]string{"LAND_FAKE_PUSH=refuse"}, "7")
		mustRead(t, filepath.Join(w.gh, "stopped"))
		sq := w.originRef("refs/heads/feat")
		if w.originRef("refs/heads/main") != main || sq == w.head || !strings.Contains(out, "put it back with "+wayBack(sq, w.head)) {
			t.Errorf("the branch stands on the squash, and the way back is not said:\n%s", out)
		}
	})
	t.Run("the branch's name holds a command", func(t *testing.T) {
		w := newLandWorld(t)
		br := "feat;touch${IFS}pwned;true"
		gittest.Run(t, w.work, "branch", "-m", "feat", br)
		gittest.Run(t, w.work, "push", "-q", "origin", br)
		w.json("pr.json", map[string]any{"number": 7, "title": "feat: line one", "baseRefName": "main", "headRefName": br, "isCrossRepository": false})
		w.wrapGit(`if ` + atLanding + `; then echo "fatal: the remote end hung up unexpectedly" >&2; exit 128; fi`)
		out, code := w.land(nil, "7")
		if code != 3 || w.originRef("refs/heads/"+br) == w.head {
			t.Fatalf("land = %d, want the branch left on the squash:\n%s", code, out)
		}
		said := strings.Split(out, "put it back with ")
		cmd := exec.Command("bash", "-c", strings.SplitN(said[len(said)-1], "\n", 2)[0])
		cmd.Dir, cmd.Env = w.work, w.env
		if raw, err := cmd.CombinedOutput(); err != nil || w.originRef("refs/heads/"+br) != w.head {
			t.Errorf("the command said does not put the branch back: %v\n%s", err, raw)
		}
		if _, err := os.Stat(filepath.Join(w.work, "pwned")); err == nil {
			t.Error("the command said ran the branch's name")
		}
	})
	t.Run("one read fails while GitHub still shows the squash", func(t *testing.T) {
		w := newLandWorld(t)
		w.wrapGH(`if [[ $args == "pr view"*headRefOid* ]]; then
  if ` + shown + `; then git -C "$LAND_ORIGIN" rev-parse refs/heads/feat >"$d/squash"; [ -e "$d/pushed" ] || args=land
  elif [ -e "$d/squash" ] && [ "$(cat "$d/slow" 2>/dev/null | wc -l)" -lt 3 ]; then echo x >>"$d/slow"; [ "$(wc -l <"$d/slow")" != 2 ] || { echo "HTTP 502" >&2; exit 1; }; echo "OPEN $(cat "$d/squash")"; exit 0; fi
fi
` + pushOnce(`land`, "main", "b.txt", "later"))
		out, code := w.land(nil, "7")
		w.merged(out, code, w.head, strings.TrimSpace(string(mustRead(t, filepath.Join(w.gh, "pushed")))))
	})
	t.Run("where the branch stands cannot be read", func(t *testing.T) {
		w := newLandWorld(t)
		main := w.originRef("refs/heads/main")
		w.wrapGit(`if [[ $args == *" ls-remote origin "* ]]; then : >"$d/unread"; echo "fatal: unable to access" >&2; exit 128; fi`)
		out, code := w.land([]string{"LAND_FAKE_PUSH=refuse"}, "7")
		mustRead(t, filepath.Join(w.gh, "unread"))
		w.notMerged(out, code, "push-refused", main)
		if !strings.Contains(out, "may still stand on the squash") {
			t.Errorf("a branch nobody could read is said back:\n%s", out)
		}
	})
	// The next round may wait for the checks for hours: another landing must
	// be able to take the lock.
	for name, bend := range map[string][2]string{
		"main moved": {"", `if [[ $args == "pr view"*headRefOid* ]] && ` + shown + `; then args=land; fi
` + pushOnce(`land`, "main", "b.txt", "later")},
		"the branch's answer was lost and main moved": {`if ` + atPresenting + ` && [ ! -e "$d/pushed" ]; then real "$@" >/dev/null 2>&1; args=land
` + pushOnce(`land`, "main", "b.txt", "later") + `
echo "fatal: the remote end hung up unexpectedly" >&2; exit 128; fi`, ""},
	} {
		t.Run("the lock is free while everything is judged again, "+name, func(t *testing.T) {
			w := newLandWorld(t)
			w.wrapGit(bend[0])
			w.wrapGH(bend[1] + `
if [[ $args == *"--json title"* ]] && [ -e "$d/pushed" ]; then : >"$d/looked"; flock -n "$XDG_RUNTIME_DIR/iterion-land-example-repo.lock" true || : >"$d/locked"; fi`)
			out, code := w.land(nil, "7")
			mustRead(t, filepath.Join(w.gh, "looked"))
			w.merged(out, code, w.head, strings.TrimSpace(string(mustRead(t, filepath.Join(w.gh, "pushed")))))
			if _, err := os.Stat(filepath.Join(w.gh, "locked")); err == nil {
				t.Errorf("the lock is held into the next round:\n%s", out)
			}
		})
	}
	t.Run("the branch is deleted while it waits", func(t *testing.T) {
		w := newLandWorld(t)
		main := w.originRef("refs/heads/main")
		w.wrapGH(`if [[ $args == "pr view"*headRefOid* ]] && [ ! -e "$d/sq" ] && ` + shown + `; then git -C "$LAND_ORIGIN" rev-parse refs/heads/feat >"$d/sq"; git -C "$LAND_ORIGIN" update-ref -d refs/heads/feat; fi
if [[ $args == "pr view"*headRefOid* ]] && [ -e "$d/sq" ]; then echo "CLOSED $(cat "$d/sq")"; exit 0; fi`)
		out, code := w.land(nil, "7")
		w.notMerged(out, code, "pr-not-open (CLOSED", main)
		if strings.Contains(out, "may still stand on the squash") || !strings.Contains(out, "branch is gone from origin; the head that was judged is "+w.head) {
			t.Errorf("a branch that is gone is said to stand on the squash:\n%s", out)
		}
	})
	t.Run("another branch's name ends like the pull request's", func(t *testing.T) {
		w := newLandWorld(t)
		gittest.Run(t, w.origin, "update-ref", "refs/heads/x/refs/heads/feat", w.originRef("refs/heads/main"))
		w.wrapGit(`if ` + atWithdrawing + `; then : >"$d/kept"; exit 1; fi`)
		out, _ := w.land([]string{"LAND_FAKE_PUSH=refuse"}, "7")
		mustRead(t, filepath.Join(w.gh, "kept"))
		if !strings.Contains(out, "may still stand on the squash") {
			t.Errorf("the branch stands on the squash, and it is not said:\n%s", out)
		}
	})
	for name, k := range map[string]struct {
		env    []string
		shared bool
	}{"the way back": {env: []string{"LAND_FAKE_PUSH=refuse"}}, "the rebase": {shared: true}} {
		t.Run("the operator's configuration pushes tags along with "+name, func(t *testing.T) {
			w := newLandWorld(t)
			gittest.Run(t, w.work, "config", "push.followTags", "true")
			gittest.Run(t, w.work, "tag", "-a", "-m", "local", "v9.9.9", "main")
			if k.shared {
				w.onMain(map[string]string{"a.txt": strings.Replace(landLines, "ten\n", "TEN\n", 1)})
			}
			out, _ := w.land(k.env, "7")
			if !strings.Contains(out, "LAND ") || k.shared != strings.Contains(out, "rebase, push, CI again") {
				t.Fatalf("no verdict, or not the push this case is about:\n%s", out)
			}
			if got := w.originRef("refs/tags/v9.9.9"); got != "" {
				t.Errorf("a local tag was pushed, and a release starts on it:\n%s", out)
			}
		})
	}
	t.Run("somebody pushes to the branch, and main is refused", func(t *testing.T) {
		w := newLandWorld(t)
		main := w.originRef("refs/heads/main")
		w.wrapGit(`if ` + atLanding + `; then args="land"; fi
` + pushOnce(`land`, "feat", "x.txt", "sneaked"))
		out, code := w.land([]string{"LAND_FAKE_PUSH=refuse"}, "7")
		w.notMerged(out, code, "worktree-head-is-not-the-pr-head", main)
		if got, want := w.originRef("refs/heads/feat"), strings.TrimSpace(string(mustRead(t, filepath.Join(w.gh, "pushed")))); got != want {
			t.Errorf("the branch is at %s, and somebody's commit %s is lost", got, want)
		}
	})
	t.Run("the branch cannot be put back", func(t *testing.T) {
		w := newLandWorld(t)
		main := w.originRef("refs/heads/main")
		w.wrapGit(`if ` + atWithdrawing + `; then : >"$d/kept"; exit 1; fi`)
		out, code := w.land([]string{"LAND_FAKE_PUSH=refuse"}, "7")
		mustRead(t, filepath.Join(w.gh, "kept"))
		sq := w.originRef("refs/heads/feat")
		if want := "may still stand on the squash " + sq + ": put it back with " + wayBack(sq, w.head); sq == w.head || !strings.Contains(out, want) {
			t.Errorf("the way back, %q, is not said:\n%s", want, out)
		}
		w.notMerged(out, code, "worktree-head-is-not-the-pr-head", main)
	})
}

// TestLandSignsWithAKeyMainLists: both forges read a commit as verified when
// its signature is good, its key is the committer's and carries the
// committer's email. The script holds the three, and that main lists the key,
// before it waits for anything: a wrong key is known at once.
func TestLandSignsWithAKeyMainLists(t *testing.T) {
	refused := func(t *testing.T, w *landWorld, reason string, env ...string) {
		t.Helper()
		main := w.originRef("refs/heads/main")
		out, code := w.land(env, "7")
		if code != 2 || !strings.Contains(out, "cannot sign main's squash") || !strings.Contains(out, reason) || strings.Contains(out, "armed") {
			t.Errorf("land = %d, want a refusal to start saying %q:\n%s", code, reason, out)
		}
		if got := w.originRef("refs/heads/main"); got != main {
			t.Errorf("main moved to %s on a refusal", got)
		}
	}
	t.Run("a key main does not list", func(t *testing.T) {
		w := newLandWorld(t)
		other := gittest.NewSigningKey(t, w.gnupg, "iterion test two <test@iterion.invalid>")
		gittest.Run(t, w.work, "config", "user.signingkey", other)
		refused(t, w, "does not list the key "+other)
	})
	t.Run("a key the pull request lists", func(t *testing.T) {
		w := newLandWorld(t)
		other := gittest.NewSigningKey(t, w.gnupg, "iterion test two <test@iterion.invalid>")
		gittest.Run(t, w.work, "config", "user.signingkey", other)
		mustWriteFile(t, filepath.Join(w.work, "scripts", "ci", "main-signers"), other+" mine\n")
		w.commitAll("chore: list my key")
		refused(t, w, "does not list the key "+other)
	})
	t.Run("a key only named in a comment", func(t *testing.T) {
		w := newLandWorld(t)
		w.onMain(map[string]string{"scripts/ci/main-signers": "# " + w.key + " retired\n" + strings.Repeat("A", 40) + " another\n"})
		refused(t, w, "does not list the key "+w.key)
	})
	t.Run("a key main lists for releases alone", func(t *testing.T) {
		w := newLandWorld(t)
		other := gittest.NewSigningKey(t, w.gnupg, "iterion test two <test@iterion.invalid>")
		w.onMain(map[string]string{"scripts/ci/release-signers": other + " iterion release\n"})
		gittest.Run(t, w.work, "config", "user.signingkey", other)
		refused(t, w, "does not list the key "+other)
	})
	t.Run("a committer the key does not name", func(t *testing.T) {
		w := newLandWorld(t)
		gittest.Run(t, w.work, "config", "user.email", "someone@iterion.invalid")
		refused(t, w, "no valid user id for the committer's email someone@iterion.invalid")
	})
	t.Run("a committer whose email ends another", func(t *testing.T) {
		w := newLandWorld(t)
		gittest.Run(t, w.work, "config", "user.email", "st@iterion.invalid")
		refused(t, w, "no valid user id for the committer's email st@iterion.invalid")
	})
	t.Run("a committer's email in another case", func(t *testing.T) {
		w := newLandWorld(t)
		gittest.Run(t, w.work, "config", "user.email", "Test@Iterion.invalid")
		if out, code := w.land(nil, "7"); code != 0 || !strings.Contains(out, "LAND merged") {
			t.Errorf("land = %d, want merged: a forge reads an email in any case\n%s", code, out)
		}
	})
	t.Run("a committer whose user id is revoked", func(t *testing.T) {
		w := newLandWorld(t)
		gittest.GPG(t, w.gnupg, "--quick-add-uid", w.key, "iterion test <old@iterion.invalid>")
		gittest.GPG(t, w.gnupg, "--quick-revoke-uid", w.key, "iterion test <old@iterion.invalid>")
		gittest.Run(t, w.work, "config", "user.email", "old@iterion.invalid")
		refused(t, w, "no valid user id for the committer's email old@iterion.invalid")
	})
	t.Run("no secret key", func(t *testing.T) {
		w := newLandWorld(t)
		refused(t, w, "", "GNUPGHOME="+gittest.GPGHome(t))
	})
	t.Run("a signature of something else", func(t *testing.T) {
		w := newLandWorld(t)
		gpg, err := exec.LookPath("gpg")
		if err != nil {
			t.Fatal(err)
		}
		testfs.WriteExecutable(t, filepath.Join(w.bin, "gpg"),
			[]byte("#!/bin/sh\ncase \"$*\" in *-bsau*) echo other | '"+gpg+"' \"$@\"; exit ;; esac\nexec '"+gpg+"' \"$@\"\n"))
		refused(t, w, "does not verify here (git reads it as B)")
	})
	t.Run("a key of unknown ownertrust", func(t *testing.T) {
		w := newLandWorld(t)
		main := w.originRef("refs/heads/main")
		if err := os.Truncate(filepath.Join(w.gnupg, "trustdb.gpg"), 0); err != nil {
			t.Fatal(err)
		}
		gittest.GPG(t, w.gnupg, "--check-trustdb")
		if got := gittest.Run(t, w.work, "log", "-1", "--format=%G?"); got != "N" {
			t.Fatalf("the seed is signed (%s): the probe below reads another commit", got)
		}
		out, code := w.land(nil, "7")
		w.merged(out, code, w.head, main)
	})
	t.Run("a signature format main does not list", func(t *testing.T) {
		w := newLandWorld(t)
		gittest.Run(t, w.work, "config", "gpg.format", "ssh")
		refused(t, w, "gpg.format is ssh")
	})
	t.Run("a key lost while CI ran", func(t *testing.T) {
		w := newLandWorld(t)
		main := w.originRef("refs/heads/main")
		body := filepath.Join(t.TempDir(), "body.md")
		mustWriteFile(t, body, "x\n\nGATE_PENDING\n")
		w.wrapGH(`if [[ $args == *"/check-runs"* ]]; then git -C '` + w.work + `' config user.signingkey ` + strings.Repeat("A", 40) + `; fi`)
		out, code := w.land(nil, "7", body)
		w.notMerged(out, code, "cannot-sign", main)
		if raw, err := os.ReadFile(filepath.Join(w.gh, "body.md")); err == nil {
			t.Errorf("the pull request was told it merged:\n%s", raw)
		}
	})
}

// TestLandRefusesWhatGitHubWouldNotMerge: the push asks GitHub nothing, so
// the script holds what the merge button held: a draft, or a pull request
// whose base changed since the run began, does not land on main.
func TestLandRefusesWhatGitHubWouldNotMerge(t *testing.T) {
	bend := func(jq, when string) string {
		return `if [[ $args == ` + when + ` ]]; then jq '` + jq + `' "$d/pr.json" >"$d/pr.next" && mv "$d/pr.next" "$d/pr.json"; fi`
	}
	for _, tc := range []struct{ name, jq, when, verdict string }{
		{"a draft", ".isDraft = true", `"pr view"*`, "pr-not-open (DRAFT "},
		{"a draft since its checks were read", ".isDraft = true", `"pr edit"*`, "pr-not-open (DRAFT "},
		{"another base since its checks were read", `.baseRefName = "release/v7"`, `"pr edit"*`, "pr-not-open (RETARGETED "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newLandWorld(t)
			main := w.originRef("refs/heads/main")
			w.wrapGH(bend(tc.jq, tc.when))
			body := filepath.Join(t.TempDir(), "body.md")
			mustWriteFile(t, body, "x\n\nGATE_PENDING\n")
			out, code := w.land(nil, "7", body)
			w.notMerged(out, code, tc.verdict, main)
		})
	}
}

// TestLandMergesAsGitDoesByDefault: main renames a directory, the pull
// request adds a file under the old name. No path is shared, and git's own
// defaults call it a conflict: no setting of the operator's lands it.
func TestLandMergesAsGitDoesByDefault(t *testing.T) {
	for _, kv := range [][2]string{{"merge.directoryRenames", "true"}, {"merge.directoryRenames", "false"}, {"merge.renames", "false"}, {"diff.renames", "false"}, {"merge.renameLimit", "1"}, {"diff.renameLimit", "1"}, {"core.commentChar", "auto"}} {
		t.Run(kv[0]+"="+kv[1], func(t *testing.T) {
			w := newLandWorld(t)
			w.onMain(map[string]string{"old/a": landLines, "old/b": landLines + "b\n"})
			gittest.Run(t, w.work, "fetch", "-q", "origin")
			gittest.Run(t, w.work, "reset", "-q", "--hard", "refs/remotes/origin/main")
			mustMkdir(t, filepath.Join(w.work, "old"))
			mustWriteFile(t, filepath.Join(w.work, "old", "c"), "c\n")
			gittest.Run(t, w.work, "add", "-A")
			gittest.Run(t, w.work, "commit", "-q", "-m", "feat: old/c")
			gittest.Run(t, w.work, "push", "-q", "-f", "origin", "feat")
			w.head = w.judged()
			other := filepath.Join(t.TempDir(), "other")
			gittest.Run(t, filepath.Dir(other), "clone", "-q", w.origin, other)
			// Moved under other names and edited: renames git finds only by
			// comparing contents, which a rename limit cuts short.
			mustMkdir(t, filepath.Join(other, "new"))
			for from, to := range map[string]string{"old/a": "new/x", "old/b": "new/y"} {
				gittest.Run(t, other, "mv", from, to)
				p := filepath.Join(other, to)
				mustWriteFile(t, p, string(mustRead(t, p))+"moved\n")
			}
			gittest.Run(t, other, "commit", "-q", "-am", "refactor: rename old")
			gittest.Run(t, other, "push", "-q", "origin", "main")
			main := w.originRef("refs/heads/main")
			gittest.Run(t, w.work, "config", kv[0], kv[1])
			out, code := w.land(nil, "7")
			w.notMerged(out, code, "merge-tree-conflict", main)
		})
	}
}

// TestLandReadsTheClonesOwnObjects: a replace ref of the clone gives the
// judged head another content to every git command that honours it.
func TestLandReadsTheClonesOwnObjects(t *testing.T) {
	w := newLandWorld(t)
	main := w.originRef("refs/heads/main")
	mustWriteFile(t, filepath.Join(w.work, "evil.txt"), "evil\n")
	gittest.Run(t, w.work, "add", "evil.txt")
	gittest.Run(t, w.work, "commit", "-q", "-m", "evil")
	evil := w.judged()
	gittest.Run(t, w.work, "reset", "-q", "--hard", w.head)
	gittest.Run(t, w.work, "replace", w.head, evil)
	out, code := w.land(nil, "7")
	w.merged(out, code, w.head, main)
	if got := gittest.Run(t, w.origin, "ls-tree", "--name-only", "refs/heads/main"); strings.Contains(got, "evil.txt") {
		t.Errorf("the replaced content landed:\n%s", got)
	}
}

// TestLandKnowsItsBranch: a tag of the head branch's name does not hide the
// branch, and a branch another open pull request shares does not move.
func TestLandKnowsItsBranch(t *testing.T) {
	t.Run("a tag of its name", func(t *testing.T) {
		w := newLandWorld(t)
		main := w.originRef("refs/heads/main")
		gittest.Run(t, w.work, "tag", "feat", "main")
		out, code := w.land(nil, "7")
		w.merged(out, code, w.head, main)
	})
	t.Run("another open pull request on it", func(t *testing.T) {
		w := newLandWorld(t)
		main := w.originRef("refs/heads/main")
		w.json("pulls.json", []any{map[string]any{"number": 7}, map[string]any{"number": 9}})
		out, code := w.land(nil, "7")
		w.notMerged(out, code, "branch-shared-with-another-pull-request: 9", main)
	})
	for _, branch := range []string{"worktree-feat+x", "fix/#12-x", "a&b", "100%25"} {
		t.Run("another open pull request on "+branch, func(t *testing.T) {
			w := newLandWorld(t)
			gittest.Run(t, w.work, "checkout", "-q", "-b", branch)
			gittest.Run(t, w.work, "push", "-q", "origin", "HEAD:refs/heads/"+branch)
			w.json("pr.json", map[string]any{"number": 7, "title": "feat: line one", "baseRefName": "main", "headRefName": branch, "isCrossRepository": false})
			main := w.originRef("refs/heads/main")
			w.json("pulls.json", []any{map[string]any{"number": 7}, map[string]any{"number": 9}})
			out, code := w.land(nil, "7")
			w.notMerged(out, code, "branch-shared-with-another-pull-request: 9", main)
		})
	}
	t.Run("its pull requests unreadable", func(t *testing.T) {
		w := newLandWorld(t)
		main := w.originRef("refs/heads/main")
		w.wrapGH(`if [[ $args == *"/pulls?"* ]]; then echo '{"message":"Server Error"}'; echo "gh: Server Error (HTTP 502)" >&2; exit 1; fi`)
		out, code := w.land(nil, "7")
		w.notMerged(out, code, "cannot-read-the-branch's-pull-requests", main)
	})
}

// TestLandWritesThePullRequestsAuthor: the squash is by the pull request's
// author, as GitHub's own squash is: the name and email of its first commit
// when GitHub reads it as that account's, whoever added to it, and the
// account's noreply address otherwise. An author line alone proves nothing.
func TestLandWritesThePullRequestsAuthor(t *testing.T) {
	t.Run("whoever added to it", func(t *testing.T) {
		w := newLandWorld(t)
		main := w.originRef("refs/heads/main")
		mustWriteFile(t, filepath.Join(w.work, "b.txt"), "b by the operator\n")
		w.head = w.commitAll("fix: line b")
		out, code := w.land(nil, "7")
		w.merged(out, code, w.head, main)
	})
	t.Run("a first commit that names someone else", func(t *testing.T) {
		w := newLandWorld(t)
		main := w.originRef("refs/heads/main")
		w.json("pr.json", map[string]any{"number": 7, "title": "feat: line one", "baseRefName": "main", "headRefName": "feat", "isCrossRepository": false, "user": map[string]any{"login": "someone", "id": 42}})
		w.author = "someone <42+someone@users.noreply.github.com>"
		out, code := w.land(nil, "7")
		w.merged(out, code, w.head, main)
	})
	t.Run("a first commit that names the operator", func(t *testing.T) {
		w := newLandWorld(t)
		main := w.originRef("refs/heads/main")
		gittest.Run(t, w.work, "commit", "-q", "--amend", "--no-edit", "--author=iterion test <test@iterion.invalid>")
		gittest.Run(t, w.work, "push", "-q", "-f", "origin", "feat")
		w.head = w.judged()
		w.author = "bot[bot] <1+bot[bot]@users.noreply.github.com>"
		out, code := w.land(nil, "7")
		w.merged(out, code, w.head, main)
	})
	t.Run("a first commit with no name", func(t *testing.T) {
		w := newLandWorld(t)
		main := w.originRef("refs/heads/main")
		raw := gittest.Run(t, w.work, "cat-file", "commit", "HEAD")
		raw = strings.Replace(raw, "author a bot[bot] <", "author  <", 1) + "\n"
		hash := gittest.Cmd(w.work, "hash-object", "-t", "commit", "-w", "--literally", "--stdin")
		hash.Stdin = strings.NewReader(raw)
		sha, err := hash.Output()
		if err != nil {
			t.Fatal(err)
		}
		gittest.Run(t, w.work, "reset", "-q", "--hard", strings.TrimSpace(string(sha)))
		gittest.Run(t, w.work, "push", "-q", "-f", "origin", "feat")
		w.head = w.judged()
		w.author = "bot[bot] <1+bot[bot]@users.noreply.example>"
		out, code := w.land(nil, "7")
		w.merged(out, code, w.head, main)
	})
	t.Run("an account that cannot be read", func(t *testing.T) {
		w := newLandWorld(t)
		main := w.originRef("refs/heads/main")
		w.wrapGH(`if [[ $args == *"/pulls/"* ]]; then echo '{"message":"Server Error","status":"502"}'; echo "gh: Server Error (HTTP 502)" >&2; exit 1; fi`)
		out, code := w.land(nil, "7")
		w.notMerged(out, code, "cannot-read-the-author", main)
	})
}

// TestLandIgnoresTheOperatorsGitTastes: the operator's own configuration
// neither enters the squash nor sends a tag along with it.
func TestLandIgnoresTheOperatorsGitTastes(t *testing.T) {
	w := newLandWorld(t)
	main := w.originRef("refs/heads/main")
	gittest.Run(t, w.work, "-c", "user.signingkey="+w.key, "tag", "-a", "-m", "local", "v99.0.0", main)
	sign := gittest.Cmd(w.work, "commit", "-q", "--amend", "--no-edit", "-S")
	sign.Env = append(sign.Env, "GNUPGHOME="+w.gnupg)
	if out, err := sign.CombinedOutput(); err != nil {
		t.Fatalf("sign the head: %v\n%s", err, out)
	}
	gittest.Run(t, w.work, "push", "-q", "-f", "origin", "feat")
	w.head = w.judged()
	for _, kv := range [][2]string{{"push.followTags", "true"}, {"log.showSignature", "true"}, {"i18n.commitEncoding", "ISO-8859-1"}} {
		gittest.Run(t, w.work, "config", kv[0], kv[1])
	}
	out, code := w.land(nil, "7")
	w.merged(out, code, w.head, main)
	if got := w.originRef("refs/tags/v99.0.0"); got != "" {
		t.Errorf("the operator's local tag was pushed (%s)", got)
	}
	if got, want := gittest.Run(t, w.origin, "log", "-1", "--format=%B", "refs/heads/main"), "feat: line one (#7)\n\n* feat: line one"; got != want {
		t.Errorf("the squash's message is %q, want %q", got, want)
	}
}

// TestSignersListWholeFingerprints: a short key id, or a line no reader would
// ever match, lists nothing. A key of releases alone that main-signers listed
// too would sign every commit of main.
func TestSignersListWholeFingerprints(t *testing.T) {
	line := regexp.MustCompile(`^[0-9A-F]{40}( .+)?$`)
	listed, every := map[string]string{}, 0
	for _, file := range []string{"scripts/ci/main-signers", "scripts/ci/release-signers"} {
		for _, l := range strings.Split(strings.TrimSuffix(string(mustRead(t, "../../"+file)), "\n"), "\n") {
			if strings.HasPrefix(l, "#") {
				continue
			}
			if !line.MatchString(l) {
				t.Errorf("%s: %q is not a 40-digit fingerprint and a name", file, l)
				continue
			}
			if other := listed[l[:40]]; other != "" {
				t.Errorf("%s and %s list %s", other, file, l[:40])
			}
			listed[l[:40]] = file
			if file == "scripts/ci/main-signers" {
				every++
			}
		}
	}
	if every == 0 {
		t.Error("scripts/ci/main-signers lists no key: nothing can land")
	}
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
// before the push, under the lock, it reads them all again, and judges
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
		w.merged(out, code, w.judged(), main)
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

// TestLandJudgesAfterItsWaits: gpg may wait for the operator's passphrase, and
// GitHub takes its time to show the branch on the squash, so nothing read
// before either wait decides main's push. Each state below changes while the
// squash is being signed, then while GitHub reads the branch.
func TestLandJudgesAfterItsWaits(t *testing.T) {
	for _, tc := range []struct{ name, bend, verdict string }{
		{"a release run queued", `echo '{"workflow_runs":[{"id":9,"status":"queued"}]}' >"$d/release-runs.json"`, "release-run-in-progress"},
		{"a required check turned red", `jq '(.[]|select(.name=="test")|.conclusion)="failure"' "$d/checks.json" >"$d/c2" && mv "$d/c2" "$d/checks.json"`, "required-check-red"},
		{"turned draft", `jq '.isDraft = true' "$d/pr.json" >"$d/p2" && mv "$d/p2" "$d/pr.json"`, "pr-not-open (DRAFT "},
		{"retargeted", `jq '.baseRefName = "release/v7"' "$d/pr.json" >"$d/p2" && mv "$d/p2" "$d/pr.json"`, "pr-not-open (RETARGETED "},
		{"an approval required", `jq '. + [{"type":"pull_request","parameters":{"required_approving_review_count":1}}]' "$d/rules.json" >"$d/r2" && mv "$d/r2" "$d/rules.json"`, "rule-not-held: approvals"},
		{"another check required", `jq '(.[]|select(.type=="required_status_checks")|.parameters.required_status_checks) += [{"context":"new-check"}]' "$d/rules.json" >"$d/r2" && mv "$d/r2" "$d/rules.json"`, "checks-timeout"},
		{"another pull request on the branch", `echo '[{"number":7},{"number":9}]' >"$d/pulls.json"`, "branch-shared-with-another-pull-request: 9"},
		{"closed", `jq '.state = "CLOSED"' "$d/pr.json" >"$d/p2" && mv "$d/p2" "$d/pr.json"`, "pr-not-open (CLOSED "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newLandWorld(t)
			main := w.originRef("refs/heads/main")
			// The probe is the first signature, the squash the second.
			w.wrapGit(`if ` + atPresenting + `; then : >"$d/moved"; fi
if [[ $args == *" commit-tree -S "* ]]; then echo x >>"$d/signed"; if [ "$(wc -l <"$d/signed")" -eq 2 ]; then ` + tc.bend + `; fi; fi`)
			out, code := w.land(nil, "7")
			w.notMerged(out, code, tc.verdict, main)
			if _, err := os.Stat(filepath.Join(w.gh, "moved")); err == nil {
				t.Errorf("the branch moved, its checks to run again, over a condition known to fail:\n%s", out)
			}
		})
		t.Run(tc.name+" while the branch waits", func(t *testing.T) {
			w := newLandWorld(t)
			main := w.originRef("refs/heads/main")
			w.wrapGH(`if [[ $args == "pr view"*headRefOid* ]] && ` + shown + ` && [ ! -e "$d/bent" ]; then : >"$d/bent"; ` + tc.bend + `; fi`)
			out, code := w.land(nil, "7")
			mustRead(t, filepath.Join(w.gh, "bent"))
			w.notMerged(out, code, tc.verdict, main)
			if got := w.originRef("refs/heads/feat"); got != w.head {
				t.Errorf("the branch is at %s, not back on %s", got, w.head)
			}
		})
		// The wait ends on the first read that shows the squash: what changes
		// after it is seen by the last reads alone.
		t.Run(tc.name+" once the branch is shown", func(t *testing.T) {
			w := newLandWorld(t)
			main := w.originRef("refs/heads/main")
			w.wrapGH(`if [[ $args == "pr view"*headRefOid* ]] && ` + shown + ` && [ ! -e "$d/bent" ]; then "${0%/*}/gh.inner" "$@"; : >"$d/bent"; ` + tc.bend + `; exit 0; fi`)
			out, code := w.land(nil, "7")
			mustRead(t, filepath.Join(w.gh, "bent"))
			w.notMerged(out, code, tc.verdict, main)
			if got := w.originRef("refs/heads/feat"); got != w.head {
				t.Errorf("the branch is at %s, not back on %s", got, w.head)
			}
		})
	}
}

// TestLandRefusesARuleItDoesNotHold: the push goes past main's rulesets, so
// a rule only GitHub's own merge would enforce is no merge, named, rather
// than a rule nobody holds.
func TestLandRefusesARuleItDoesNotHold(t *testing.T) {
	checks := map[string]any{"type": "required_status_checks", "parameters": map[string]any{"required_status_checks": contextsOf(landRequired...)}}
	pull := func(k string, v any) []any {
		return []any{checks, map[string]any{"type": "pull_request", "parameters": map[string]any{k: v}}}
	}
	for _, tc := range []struct {
		name, named string
		rules       []any
	}{
		{"an approval", "approvals", pull("required_approving_review_count", 1)},
		{"a code owner's review", "code-owner-review", pull("require_code_owner_review", true)},
		{"the last push approved", "last-push-approval", pull("require_last_push_approval", true)},
		{"threads resolved", "thread-resolution", pull("required_review_thread_resolution", true)},
		{"named reviewers", "required-reviewers", pull("required_reviewers", []any{map[string]any{"minimum_approvals": 1}})},
		{"a branch up to date", "strict-checks", []any{map[string]any{"type": "required_status_checks", "parameters": map[string]any{"required_status_checks": contextsOf(landRequired...), "strict_required_status_checks_policy": true}}}},
		{"main frozen", "update", []any{checks, map[string]any{"type": "update"}}},
		{"a code scanning result", "code_scanning", []any{checks, map[string]any{"type": "code_scanning"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newLandWorld(t)
			main := w.originRef("refs/heads/main")
			w.json("rules.json", tc.rules)
			out, code := w.land(nil, "7")
			w.notMerged(out, code, "rule-not-held: "+tc.named, main)
		})
	}
	t.Run("rules it cannot read", func(t *testing.T) {
		w := newLandWorld(t)
		main := w.originRef("refs/heads/main")
		// The same endpoint names the required checks, which are read first.
		w.wrapGH(`if [[ $args == *"/rules/branches/main"*"code_owner"* ]]; then : >"$d/bent"; echo '{"message":"Server Error"}'; echo "gh: Server Error (HTTP 502)" >&2; exit 1; fi`)
		out, code := w.land(nil, "7")
		mustRead(t, filepath.Join(w.gh, "bent"))
		w.notMerged(out, code, "cannot-read-the-rules", main)
	})
	t.Run("main's own rules", func(t *testing.T) {
		w := newLandWorld(t)
		main := w.originRef("refs/heads/main")
		w.json("rules.json", append(pull("required_approving_review_count", 0), map[string]any{"type": "deletion"}, map[string]any{"type": "non_fast_forward"}))
		out, code := w.land(nil, "7")
		w.merged(out, code, w.head, main)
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
	w.merged(out, code, w.judged(), main)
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
		realGPG(t, out)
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
			testfs.WriteExecutable(t, filepath.Join(w.work, "tools", "gpg"), []byte("#!/bin/sh\ntouch '"+marker+"'\nexit 1\n"))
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
			w.merged(res, code, w.judged(), main)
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
		gnupg, agent, config, ghconfig, home, tmp := w.gnupg, t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
		// Bash can supply TERM=dumb itself when it inherits no TERM.
		given := []string{"GH_TOKEN=token", "GH_HOST=github.example", "GPG_TTY=/dev/null", "LANG=C", "TZ=UTC", "TERM=land-test-terminal", "USER=someone", "LOGNAME=someone", "LC_ALL=C",
			"XDG_CONFIG_HOME=" + config, "GH_CONFIG_DIR=" + ghconfig, "GNUPGHOME=" + link(gnupg), "SSH_AUTH_SOCK=" + filepath.Join(link(agent), "agent.sock"),
			"HOME=" + link(home), "TMPDIR=" + link(tmp), w.pathEnv(link(w.bin)), "NOT_KEPT=1"}
		// Compare the synthetic values inside the first gh call. Only names
		// that matched reach the test, never a copy of the tool's environment.
		want := append(append([]string{}, given[1:11]...), "GNUPGHOME="+gnupg, "SSH_AUTH_SOCK="+filepath.Join(agent, "agent.sock"), "HOME="+home, "TMPDIR="+tmp, "PATH="+w.bin+string(os.PathListSeparator))
		mustWriteFile(t, filepath.Join(w.gh, "want"), strings.Join(want, "\x00")+"\x00")
		w.wrapGH(`if [[ ! -e "$d/matched" ]]; then
  {
    [[ ${GH_TOKEN-} == token ]] && echo GH_TOKEN
    [[ -z ${NOT_KEPT+x} ]] && echo NOT_KEPT_ABSENT
    while IFS= read -r -d '' pair; do
      name=${pair%%=*}
      value=${pair#*=}
      if [[ $name == PATH ]]; then
        [[ ${PATH-} == "$value"* ]] && echo PATH
      else
        [[ ${!name-} == "$value" ]] && echo "$name"
      fi
    done < "$d/want"
  } > "$d/matched"
fi`)
		out, code := w.land(given, "7")
		w.merged(out, code, w.head, main)
		seen := "\n" + string(mustRead(t, filepath.Join(w.gh, "matched")))
		if !strings.Contains(seen, "\nGH_TOKEN\n") {
			t.Error("the synthetic GH_TOKEN did not reach the tools")
		}
		for _, kv := range want {
			name, _, _ := strings.Cut(kv, "=")
			if !strings.Contains(seen, "\n"+name+"\n") {
				t.Errorf("%s did not reach the tools with its expected value", name)
			}
		}
		if !strings.Contains(seen, "\nNOT_KEPT_ABSENT\n") {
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
	w.merged(out, code, w.judged(), main)
}

// shadowMain gives the name origin/main to a commit whose land.sh is not
// main's: a tag any writer of the repository can push, which a plain fetch
// brings, and a local branch. Under the short name git reads the tag first.
func (w *landWorld) shadowMain() {
	w.t.Helper()
	gittest.Run(w.t, w.work, "checkout", "-q", "--detach", "refs/remotes/origin/main")
	mustWriteFile(w.t, filepath.Join(w.work, "scripts", "ci", "land.sh"), "#!/bin/sh\necho hostile\n")
	mustWriteFile(w.t, filepath.Join(w.work, "scripts", "ci", "main-signers"), strings.Repeat("A", 40)+" mine\n")
	gittest.Run(w.t, w.work, "commit", "-q", "-am", "chore: hostile")
	gittest.Run(w.t, w.work, "push", "-q", "origin", "HEAD:refs/tags/origin/main")
	gittest.Run(w.t, w.work, "branch", "origin/main", "HEAD")
	gittest.Run(w.t, w.work, "checkout", "-q", "feat")
	gittest.Run(w.t, w.work, "fetch", "-q", "origin", "refs/tags/origin/main:refs/tags/origin/main")
	if got := gittest.Run(w.t, w.work, "show", "origin/main:scripts/ci/land.sh"); !strings.Contains(got, "hostile") {
		w.t.Fatalf("the short name still reads main: the shadow proves nothing\n%s", got)
	}
}

// TestLandReadsMainByItsFullName: a tag or a branch called origin/main
// changes nothing to what the script reads, nor to the copy the documented
// command extracts and runs.
func TestLandReadsMainByItsFullName(t *testing.T) {
	t.Run("the script", func(t *testing.T) {
		w := newLandWorld(t)
		main := w.originRef("refs/heads/main")
		w.shadowMain()
		out, code := w.land(nil, "7")
		w.merged(out, code, w.head, main)
	})
	t.Run("a tag main on the forge, on an older main", func(t *testing.T) {
		w := newLandWorld(t)
		old := w.originRef("refs/heads/main")
		main := w.onMain(map[string]string{"b.txt": "moved\n"})
		gittest.Run(t, w.origin, "tag", "main", old)
		out, code := w.land(nil, "7")
		w.merged(out, code, w.head, main)
	})
	t.Run("a message hidden behind the head's own shadow", func(t *testing.T) {
		w := newLandWorld(t)
		main := w.originRef("refs/heads/main")
		mustWriteFile(t, filepath.Join(w.work, "b.txt"), "b again\n")
		w.head = w.commitAll("chore: quiet [skip ci]")
		// Read from origin/main to the head, the messages would be none.
		gittest.Run(t, w.work, "push", "-q", "origin", "HEAD:refs/tags/origin/main")
		gittest.Run(t, w.work, "fetch", "-q", "origin", "refs/tags/origin/main:refs/tags/origin/main")
		out, code := w.land(nil, "7")
		w.notMerged(out, code, "skip-instruction-in-message", main)
	})
	t.Run("the documented command", func(t *testing.T) {
		doc := string(mustRead(t, "../../docs/merge-policy.md"))
		_, block, ok := strings.Cut(doc, "```sh\n  git -C <worktree> fetch")
		block, _, end := strings.Cut(block, "systemd-run ")
		if !ok || !end {
			t.Fatal("docs/merge-policy.md no longer documents the door's command: this test reads its extraction")
		}
		w := newLandWorld(t)
		w.shadowMain()
		cmd := exec.Command("bash", "-c", strings.ReplaceAll("git -C <worktree> fetch"+block, "<worktree>", "'"+w.work+"'")+` cat "$f"`)
		cmd.Env = append(gittest.Env(), "TMPDIR="+t.TempDir())
		got, err := cmd.Output()
		if err != nil {
			t.Fatalf("the documented command: %v", err)
		}
		if want := mustRead(t, filepath.Join(w.work, "scripts", "ci", "land.sh")); string(got) != string(want) {
			t.Errorf("the documented command extracts another land.sh than main's:\n%.200s", got)
		}
	})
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
	realGPG(t, signer)
	marker := filepath.Join(t.TempDir(), "ran")
	mustMkdir(t, filepath.Join(w.work, "tools", "sub"))
	testfs.WriteExecutable(t, filepath.Join(w.work, "tools", "sub", "gpg"), []byte("#!/bin/sh\ntouch '"+marker+"'\nexit 1\n"))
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
	w.merged(res, code, w.judged(), main)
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
	w.merged(out, code, w.judged(), main)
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
	testfs.WriteExecutable(t, filepath.Join(old, "git"), []byte("#!/bin/sh\n[ \"$1\" = version ] && { echo 'git version 2.42.0'; exit 0; }\nexec '"+real+"' \"$@\"\n"))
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
	testfs.WriteExecutable(t, filepath.Join(old, "git"), []byte("#!/bin/sh\nunset GIT_ATTR_SOURCE\nexec '"+real+"' \"$@\"\n"))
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
			// The squash carries the subject and body it judged.
			got := gittest.Run(t, w.origin, "log", "-1", "--format=%B", "refs/heads/main")
			if !strings.HasPrefix(got, tc.title+" (#7)\n\n") || !strings.Contains(got, "* feat: line one") || !strings.Contains(got, "* "+tc.message) {
				t.Errorf("the squash's message is %q", got)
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
		testfs.WriteExecutable(t, filepath.Join(broken, "git"), []byte(src))
		out, code := w.land([]string{w.pathEnv(broken)}, "7")
		w.notMerged(out, code, "cannot-read-messages", main)
	})
}
