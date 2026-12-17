package ciguard

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/internal/gittest"
)

// landScript is the guarded merge (ADR-189 D2 and D4,
// docs/merge-policy.md#the-ci-is-the-gate).
const landScript = "../../scripts/ci/land.sh"

// landRequired are the contexts of the stand-in ruleset, main's six.
var landRequired = []string{"brand", "fmt-check", "golangci", "helm-lint", "test", "vendor-check"}

// standInLandGH is the forge land.sh talks to, over a bare origin
// ($LAND_ORIGIN) and a state directory ($LAND_GH), logging every call in
// $LAND_GH/gh.log:
//   - `pr view` answers pr.json (number, baseRefName, headRefName,
//     isCrossRepository) with the head branch's tip on origin as headRefOid,
//     MERGED and its mergeCommit once `pr merge` ran;
//   - `pr edit --body-file F` keeps F as body.md;
//   - `pr merge --squash --match-head-commit H` refuses a head branch not at
//     H, then writes on origin's main a commit of the merge-tree of main and
//     H (LAND_FAKE_TREE=main writes main's own tree instead);
//     LAND_FAKE_MERGE=refuse refuses as GitHub refuses a blocked pull
//     request, LAND_FAKE_MERGE=fail-after merges then fails as a gateway
//     error after the mutation does;
//   - `api` answers the ruleset (rules.json: one page of per_page rules,
//     30 by default, or every page with --paginate), main's ref (origin's),
//     check-runs at any sha (checks.<sha>.json, else checks.json: an array
//     of {name, status, conclusion, app: {id}}, ids given in order), either
//     release workflow's runs (release-runs.json) and main's push run of
//     tests.yml at a sha, concluded $LAND_FAKE_MAINRUN (success);
//   - `--jq` filters the answer as gh does (jq -r).
//
// Anything else fails with 64.
const standInLandGH = `#!/usr/bin/env bash
set -eu
d="$LAND_GH"
origin="$LAND_ORIGIN"
echo "$*" >>"$d/gh.log"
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
case "$1 $2" in
"pr view")
  state=OPEN; merge=""
  if [ -e "$d/merged" ]; then state=MERGED; merge="$(cat "$d/merged")"; fi
  tip="$(git -C "$origin" rev-parse "refs/heads/$(head_branch)")"
  jq --arg state "$state" --arg tip "$tip" --arg merge "$merge" \
    '. + {state: $state, headRefOid: $tip, mergeCommit: (if $merge == "" then null else {oid: $merge} end)}' "$d/pr.json" | emit
  ;;
"pr edit")
  while [ $# -gt 0 ]; do [ "$1" = --body-file ] && cp -- "$2" "$d/body.md"; shift; done
  ;;
"pr merge")
  h=""; squash=""
  while [ $# -gt 0 ]; do
    case "$1" in --match-head-commit) h="$2"; shift ;; --squash) squash=1 ;; esac
    shift
  done
  [ -n "$squash" ] && [ -n "$h" ] || { echo "stand-in gh merges only --squash --match-head-commit" >&2; exit 64; }
  [ ! -e "$d/merged" ] || { echo "Pull request is already merged" >&2; exit 1; }
  tip="$(git -C "$origin" rev-parse "refs/heads/$(head_branch)")"
  [ "$tip" = "$h" ] || { echo "Head branch was modified. Review and try the merge again." >&2; exit 1; }
  [ "${LAND_FAKE_MERGE:-}" != refuse ] || { echo "Pull request #7 is not mergeable: the base branch policy prohibits the merge." >&2; exit 1; }
  main="$(git -C "$origin" rev-parse refs/heads/main)"
  tree="$(git -C "$origin" merge-tree --write-tree "$main" "$h" | head -1)"
  [ "${LAND_FAKE_TREE:-}" != main ] || tree="$(git -C "$origin" rev-parse "$main^{tree}")"
  sq="$(GIT_AUTHOR_NAME=GitHub GIT_AUTHOR_EMAIL=noreply@github.com GIT_COMMITTER_NAME=GitHub GIT_COMMITTER_EMAIL=noreply@github.com \
    git -c commit.gpgsign=false -C "$origin" commit-tree "$tree" -p "$main" -m squash)"
  git -C "$origin" update-ref refs/heads/main "$sq" "$main"
  echo "$sq" >"$d/merged"
  [ "${LAND_FAKE_MERGE:-}" != fail-after ] || { echo "HTTP 502: Bad Gateway" >&2; exit 1; }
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
  */actions/workflows/release.yml/runs*|*/actions/workflows/desktop-release.yml/runs*) emit <"$d/release-runs.json" ;;
  *'/actions/runs?head_sha='*)
    sha="${2#*head_sha=}"; sha="${sha%%&*}"
    jq -n --arg sha "$sha" --arg c "${LAND_FAKE_MAINRUN:-success}" \
      '{workflow_runs: [{id: 1, path: ".github/workflows/tests.yml", head_sha: $sha, status: "completed", conclusion: $c, html_url: ("https://example.invalid/runs/" + $sha)}]}' | emit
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
	w.json("pr.json", map[string]any{"number": 7, "baseRefName": "main", "headRefName": "feat", "isCrossRepository": false})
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
		"HOME="+t.TempDir(), "TMPDIR="+t.TempDir(), "XDG_RUNTIME_DIR="+t.TempDir())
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

// pathEnv is the world's PATH with entry put first.
func (w *landWorld) pathEnv(entry string) string {
	for _, kv := range w.env {
		if p, ok := strings.CutPrefix(kv, "PATH="); ok {
			return "PATH=" + entry + string(os.PathListSeparator) + p
		}
	}
	w.t.Fatal("the world has no PATH")
	return ""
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

// land runs the worktree's land.sh (main's bytes) and returns its combined
// output and exit status.
func (w *landWorld) land(env []string, args ...string) (string, int) {
	w.t.Helper()
	cmd := exec.Command("bash", append([]string{filepath.Join(w.work, "scripts", "ci", "land.sh")}, args...)...)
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
// pushed); the conflict's abort dropped (worktree); the tree check dropped
// (the merge commit's content lost); --no-update-refs dropped (the stacked
// branch moved).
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
// Mutations seen red: the app pin dropped (another app's success); the
// four-context floor dropped; the ruleset read without --paginate (a rule
// past the first page, as the endpoint returns every active rule of the
// repository and the organization).
func TestLandMergesOnlyOnGitHubActionsGreenChecks(t *testing.T) {
	for _, tc := range []struct {
		name, verdict string
		bend          func(w *landWorld)
	}{
		{"a required check red", "required-check-red", func(w *landWorld) {
			w.json("checks.json", append(landChecks(15368, "success", landRequired[:5]...), landChecks(15368, "failure", "vendor-check")...))
		}},
		{"a required check still running", "checks-timeout", func(w *landWorld) {
			w.json("checks.json", append(landChecks(15368, "success", landRequired[:5]...), landChecks(15368, "", "vendor-check")...))
		}},
		{"a required check green from another app only", "required-check-red", func(w *landWorld) {
			w.json("checks.json", append(append(landChecks(15368, "success", landRequired[:5]...), landChecks(15368, "failure", "vendor-check")...), landChecks(4242, "success", "vendor-check")...))
		}},
		{"a ruleset read with two contexts", "cannot-read-required-checks", func(w *landWorld) { w.rules("test", "brand") }},
		{"a required check past the ruleset's first page", "required-check-red", func(w *landWorld) {
			rules := []any{map[string]any{"type": "required_status_checks", "parameters": map[string]any{"required_status_checks": contextsOf(landRequired...)}}}
			for range 120 {
				rules = append(rules, map[string]any{"type": "non_fast_forward"})
			}
			rules = append(rules, map[string]any{"type": "required_status_checks", "parameters": map[string]any{"required_status_checks": contextsOf("cloud-e2e")}})
			w.json("rules.json", rules)
			w.json("checks.json", append(landChecks(15368, "success", landRequired...), landChecks(15368, "failure", "cloud-e2e")...))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newLandWorld(t)
			main := w.originRef("refs/heads/main")
			tc.bend(w)
			out, code := w.land(nil, "7")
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
// Mutation seen red: a queued run counted as no run.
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
}

// TestLandRefusesWhatItCannotPin: it runs only as main's copy, from the pull
// request's own branch at its head, for a pull request of this repository
// into main.
//
// Mutation seen red: the self-pin dropped (a loosened copy runs).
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
// Mutations seen red: the tree comparison dropped; a red main run read as
// green.
func TestLandReportsWhatFollowsTheMerge(t *testing.T) {
	t.Run("a squash tree that is not the merge-tree", func(t *testing.T) {
		w := newLandWorld(t)
		out, code := w.land([]string{"LAND_FAKE_TREE=main"}, "7")
		if code != 3 || !strings.Contains(out, "TREE-DIFFERS") {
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

// TestLandRefusesAnEnvironmentTheWorktreeControls: the door is main's copy,
// and what it calls cannot be swapped through the environment it inherits —
// a gh function exported into it, which would answer the check-runs green,
// is dropped; a BASH_ENV startup file, and a PATH entry inside the
// worktree, are refused.
//
// Mutations seen red: the inherited functions kept; the BASH_ENV refusal
// dropped; the PATH check dropped.
func TestLandRefusesAnEnvironmentTheWorktreeControls(t *testing.T) {
	red := func(w *landWorld) {
		w.json("checks.json", append(landChecks(15368, "success", landRequired[:5]...), landChecks(15368, "failure", "vendor-check")...))
	}
	t.Run("an exported gh function", func(t *testing.T) {
		w := newLandWorld(t)
		main := w.originRef("refs/heads/main")
		red(w)
		green, err := json.Marshal(map[string]any{"check_runs": landChecks(15368, "success", landRequired...)})
		if err != nil {
			t.Fatal(err)
		}
		fn := `() { case "$*" in *check-runs*) echo '` + string(green) + `' ;; *) command gh "$@" ;; esac; }`
		out, code := w.land([]string{"BASH_FUNC_gh%%=" + fn}, "7")
		w.notMerged(out, code, "required-check-red", main)
	})
	t.Run("a BASH_ENV startup file", func(t *testing.T) {
		w := newLandWorld(t)
		main := w.originRef("refs/heads/main")
		startup := filepath.Join(t.TempDir(), "startup.sh")
		mustWriteFile(t, startup, ":\n")
		out, code := w.land([]string{"BASH_ENV=" + startup}, "7")
		if code != 2 || !strings.Contains(out, "BASH_ENV or ENV is set") || w.originRef("refs/heads/main") != main {
			t.Errorf("land = %d:\n%s", code, out)
		}
	})
	t.Run("a PATH entry in the worktree", func(t *testing.T) {
		w := newLandWorld(t)
		main := w.originRef("refs/heads/main")
		out, code := w.land([]string{w.pathEnv(filepath.Join(w.work, "node_modules", ".bin"))}, "7")
		if code != 2 || !strings.Contains(out, "lies in the worktree") || w.originRef("refs/heads/main") != main {
			t.Errorf("land = %d:\n%s", code, out)
		}
	})
}

// TestLandFollowsWhatGitHubDidWithTheMerge: gh can fail after GitHub merged
// (a gateway error after the mutation): the merged pull request is then
// followed like any other — tree and main's run. A merge GitHub refuses is
// no merge, said once with gh's reason, not retried.
//
// Mutations seen red: the state not read after a failed merge (exit 1 on a
// merged pull request); the refusal retried.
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
