package ciguard

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/internal/gittest"
)

// scripts/brew-tap-pr.sh against a real remote, through brew_tap_test.go's
// stand-in gh, which plays the API's writes on it, and stand-in git, which
// refuses a push. Tap branches outlive their merged, closed or never-opened
// PR here (delete_branch_on_merge is off): `branch` builds on one only while
// its PR is open and rebuilds it from main otherwise, and `publish` commits
// and links only what main does not carry yet, never anything below main's
// versions, and never over a tip it did not read.

const tapBranch = "chore/brew-tap-v1.1.0"

// tapVersions is a tap's formula and cask versions.
type tapVersions struct{ formula, cask string }

func (v tapVersions) files() map[string]string {
	return map[string]string{
		"Formula/iterion.rb":      "class Iterion < Formula\n  version \"" + v.formula + "\"\nend\n",
		"Cask/iterion-desktop.rb": "cask \"iterion-desktop\" do\n  version \"" + v.cask + "\"\nend\n",
	}
}

// tapRemote is a bare origin whose main carries onMain and whose v1.1.0 tap
// branch was left at onBranch, diverged from main as a squash merge leaves
// it, and a clone of it checked out on main.
func tapRemote(t *testing.T, onMain, onBranch tapVersions) (clone, origin string) {
	t.Helper()
	seed := t.TempDir()
	gittest.InitRepo(t, seed)
	base := tapVersions{"1.0.0", "1.0.0"}.files()
	for rel, body := range tapMainScripts {
		base[rel] = body
	}
	commit(t, seed, "base", base)
	gittest.Run(t, seed, "checkout", "-q", "-b", tapBranch)
	commit(t, seed, "chore(brew): update tap to v1.1.0", onBranch.files())
	gittest.Run(t, seed, "checkout", "-q", "main")
	onMainFiles := onMain.files()
	onMainFiles["README.md"] = "main moved on\n" // never an empty commit, whatever onMain is
	commit(t, seed, "main moves on", onMainFiles)

	origin = filepath.Join(t.TempDir(), "origin.git")
	gittest.Run(t, seed, "clone", "-q", "--bare", seed, origin)
	for _, kv := range [][2]string{{"receive.autogc", "false"}, {"maintenance.auto", "false"}, {"gc.auto", "0"}} {
		gittest.Run(t, origin, "config", kv[0], kv[1])
	}
	clone = filepath.Join(t.TempDir(), "clone")
	gittest.Run(t, seed, "clone", "-q", origin, clone)
	for _, kv := range [][2]string{
		{"user.name", "fixture"}, {"user.email", "fixture@example.invalid"},
		{"commit.gpgsign", "false"}, {"maintenance.auto", "false"}, {"gc.auto", "0"},
	} {
		gittest.Run(t, clone, "config", kv[0], kv[1])
	}
	return clone, origin
}

// openPR is a pull request gh reports open; fork marks one whose head lives
// in another repository.
type openPR struct {
	number int
	head   string
	fork   bool
}

type tapPRRun struct {
	code  int
	out   string
	calls string // every gh call, one per line
}

// brewTapPR runs one subcommand of the script in clone, with open as the
// pull requests gh reports open.
func brewTapPR(t *testing.T, clone string, open []openPR, args ...string) tapPRRun {
	t.Helper()
	return brewTapPREnv(t, clone, open, nil, args...)
}

// brewTapPREnv is brewTapPR with extra environment, and a `git` that fails
// `ls-remote` when env carries FAIL_LS_REMOTE=1.
func brewTapPREnv(t *testing.T, clone string, open []openPR, env []string, args ...string) tapPRRun {
	t.Helper()
	dir := t.TempDir()
	bin := tapStandIns(t, dir)
	prs := []map[string]any{}
	for _, pr := range open {
		prs = append(prs, map[string]any{"number": pr.number, "headRefName": pr.head, "isCrossRepository": pr.fork, "state": "OPEN"})
	}
	raw, err := json.Marshal(prs)
	if err != nil {
		t.Fatal(err)
	}
	openFile, ghLog := filepath.Join(dir, "open-prs.json"), filepath.Join(dir, "gh.log")
	writeFiles(t, dir, map[string]string{"open-prs.json": string(raw)})
	script, err := filepath.Abs(brewTapScript)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", append([]string{scriptUnderTest(t, script)}, args...)...)
	cmd.Dir = clone
	cmd.Env = scriptEnv(t)
	for i, kv := range cmd.Env {
		if strings.HasPrefix(kv, "PATH=") {
			cmd.Env[i] = "PATH=" + bin + string(os.PathListSeparator) + strings.TrimPrefix(kv, "PATH=")
		}
	}
	cmd.Env = append(cmd.Env, "TAP_OPEN_PRS="+openFile, "TAP_GH_LOG="+ghLog, "GITHUB_REPOSITORY=iterion-cloud/iterion")
	cmd.Env = append(cmd.Env, env...)
	out, err := cmd.CombinedOutput()
	r := tapPRRun{out: string(out)}
	if err != nil {
		ee, ok := err.(*exec.ExitError)
		if !ok {
			t.Fatalf("run %s: %v", script, err)
		}
		r.code = ee.ExitCode()
	}
	calls, _ := os.ReadFile(ghLog)
	r.calls = string(calls)
	return r
}

func mustSucceed(t *testing.T, what string, r tapPRRun) {
	t.Helper()
	if r.code != 0 {
		t.Fatalf("%s: exit %d\n%s", what, r.code, r.out)
	}
}

// remoteTap reads the versions origin's tap branch carries.
func remoteTap(t *testing.T, origin string) tapVersions {
	t.Helper()
	read := func(path string) string {
		m := regexpVersion.FindStringSubmatch(gittest.Run(t, origin, "show", tapBranch+":"+path))
		if m == nil {
			t.Fatalf("%s on %s carries no version", path, tapBranch)
		}
		return m[1]
	}
	return tapVersions{read("Formula/iterion.rb"), read("Cask/iterion-desktop.rb")}
}

func TestTapPRPreparesNothingFromALeftoverMainAlreadyCarries(t *testing.T) {
	clone, _ := tapRemote(t, tapVersions{"1.1.0", "1.0.0"}, tapVersions{"1.1.0", "1.0.0"})
	mustSucceed(t, "branch", brewTapPR(t, clone, nil, "branch", "v1.1.0"))
	r := brewTapPR(t, clone, nil, "publish", "v1.1.0")
	mustSucceed(t, "publish", r)
	if strings.Contains(r.calls, "graphql") || strings.Contains(r.out, "/compare/") {
		t.Fatalf("publish prepared a branch main already carries:\n%s\n%s", r.calls, r.out)
	}
	if !strings.Contains(r.out, "main already carries") {
		t.Fatalf("publish did not say why it opened nothing:\n%s", r.out)
	}
}

func TestTapPRPreparesWhatMainDoesNotCarry(t *testing.T) {
	// The late desktop ZIP's catch-up: main carries the formula, not the cask.
	clone, origin := tapRemote(t, tapVersions{"1.1.0", "1.0.0"}, tapVersions{"1.1.0", "1.0.0"})
	mustSucceed(t, "branch", brewTapPR(t, clone, nil, "branch", "v1.1.0"))
	writeFiles(t, clone, map[string]string{"Cask/iterion-desktop.rb": tapVersions{"1.1.0", "1.1.0"}.files()["Cask/iterion-desktop.rb"]})
	r := brewTapPR(t, clone, nil, "publish", "v1.1.0")
	mustSucceed(t, "publish", r)
	if !strings.Contains(r.out, tapLink("v1.1.0")) {
		t.Fatalf("publish printed no compare link for the cask:\n%s\n%s", r.calls, r.out)
	}
	if got := remoteTap(t, origin); got != (tapVersions{"1.1.0", "1.1.0"}) {
		t.Fatalf("origin's tap branch carries %+v, want formula and cask at 1.1.0", got)
	}
}

func TestTapPRRebuildsALeftoverBranchFromMain(t *testing.T) {
	// The branch was pushed but its PR never opened, and main's cask has
	// moved past it since (a desktop-only release dispatched into it).
	// Building on it would refuse every night, or walk the cask back.
	clone, origin := tapRemote(t, tapVersions{"1.0.0", "1.2.0"}, tapVersions{"1.1.0", "1.1.0"})
	mustSucceed(t, "branch", brewTapPR(t, clone, nil, "branch", "v1.1.0"))
	if got := versionIn(t, clone, "Cask/iterion-desktop.rb"); got != "1.2.0" {
		t.Fatalf("branch built on the leftover: the cask reads %s, main's is 1.2.0", got)
	}
	writeFiles(t, clone, map[string]string{"Formula/iterion.rb": tapVersions{"1.1.0", "1.2.0"}.files()["Formula/iterion.rb"]})
	r := brewTapPR(t, clone, nil, "publish", "v1.1.0")
	mustSucceed(t, "publish", r)
	if !strings.Contains(r.out, tapLink("v1.1.0")) {
		t.Fatalf("publish printed no compare link for the formula:\n%s\n%s", r.calls, r.out)
	}
	if got := remoteTap(t, origin); got != (tapVersions{"1.1.0", "1.2.0"}) {
		t.Fatalf("origin's tap branch carries %+v, want formula 1.1.0 over main's cask 1.2.0", got)
	}
}

func TestTapPRBuildsOnTheBranchOfAnOpenPR(t *testing.T) {
	clone, _ := tapRemote(t, tapVersions{"1.0.0", "1.0.0"}, tapVersions{"1.1.0", "1.0.0"})
	mustSucceed(t, "branch", brewTapPR(t, clone, []openPR{{7, tapBranch, false}}, "branch", "v1.1.0"))
	if got := versionIn(t, clone, "Formula/iterion.rb"); got != "1.1.0" {
		t.Fatalf("with PR #7 open, branch did not build on its branch: the formula reads %s", got)
	}
}

func TestTapPRRefusesAWalkBackWithoutSweeping(t *testing.T) {
	// PR #7's branch still carries cask 1.0.0; main's moved to 1.2.0 since.
	// PR #5, for an older tag, must survive a run that lands nothing.
	clone, origin := tapRemote(t, tapVersions{"1.0.0", "1.2.0"}, tapVersions{"1.1.0", "1.0.0"})
	open := []openPR{{7, tapBranch, false}, {5, "chore/brew-tap-v1.0.1", false}}
	before := gittest.Run(t, origin, "rev-parse", tapBranch)
	mustSucceed(t, "branch", brewTapPR(t, clone, open, "branch", "v1.1.0"))
	r := brewTapPR(t, clone, open, "publish", "v1.1.0")
	mustSucceed(t, "publish", r)
	if !strings.Contains(r.out, "walk the tap back") {
		t.Fatalf("publish did not refuse the walk-back:\n%s", r.out)
	}
	if strings.Contains(r.calls, "pr close") || strings.Contains(r.calls, "graphql") {
		t.Fatalf("a run that lands nothing still wrote or closed something:\n%s", r.calls)
	}
	if after := gittest.Run(t, origin, "rev-parse", tapBranch); after != before {
		t.Fatalf("a refused run pushed %s over %s", after, before)
	}
}

func TestTapPRIgnoresAForkPRNamedLikeANewerTap(t *testing.T) {
	// Anyone can open a pull request from a fork branch named
	// chore/brew-tap-v999.0.0: it is no newer tap work, and must not freeze
	// the tap.
	clone, _ := tapRemote(t, tapVersions{"1.0.0", "1.0.0"}, tapVersions{"1.1.0", "1.0.0"})
	open := []openPR{{900, "chore/brew-tap-v999.0.0", true}}
	mustSucceed(t, "branch", brewTapPR(t, clone, open, "branch", "v1.1.0"))
	writeFiles(t, clone, map[string]string{"Formula/iterion.rb": tapVersions{"1.1.0", "1.0.0"}.files()["Formula/iterion.rb"]})
	r := brewTapPR(t, clone, open, "publish", "v1.1.0")
	mustSucceed(t, "publish", r)
	if !strings.Contains(r.out, tapLink("v1.1.0")) || strings.Contains(r.calls, "pr close 900") {
		t.Fatalf("a fork PR froze the tap or was swept as a tap PR:\n%s\n%s", r.calls, r.out)
	}
}

func TestTapPRIgnoresAForkPRForTheSameTag(t *testing.T) {
	clone, _ := tapRemote(t, tapVersions{"1.0.0", "1.0.0"}, tapVersions{"1.1.0", "1.0.0"})
	open := []openPR{{900, tapBranch, true}}
	b := brewTapPR(t, clone, open, "branch", "v1.1.0")
	mustSucceed(t, "branch", b)
	if strings.Contains(b.out, "open PR #900") {
		t.Fatalf("branch built on a fork PR's branch name:\n%s", b.out)
	}
	writeFiles(t, clone, map[string]string{"Formula/iterion.rb": tapVersions{"1.1.0", "1.0.0"}.files()["Formula/iterion.rb"]})
	r := brewTapPR(t, clone, open, "publish", "v1.1.0")
	mustSucceed(t, "publish", r)
	if !strings.Contains(r.out, tapLink("v1.1.0")) {
		t.Fatalf("publish took the fork's PR #900 for its own and printed no link:\n%s\n%s", r.calls, r.out)
	}
}

func TestTapPRNeverOverwritesAPushMadeDuringTheRun(t *testing.T) {
	clone, origin := tapRemote(t, tapVersions{"1.0.0", "1.0.0"}, tapVersions{"1.1.0", "1.0.0"})
	open := []openPR{{7, tapBranch, false}}
	mustSucceed(t, "branch", brewTapPR(t, clone, open, "branch", "v1.1.0"))

	// A maintainer pushes to the PR's branch while the run downloads.
	other := filepath.Join(t.TempDir(), "other")
	gittest.Run(t, clone, "clone", "-q", "--branch", tapBranch, origin, other)
	gittest.Run(t, other, "config", "maintenance.auto", "false")
	commit(t, other, "a maintainer's fix", map[string]string{"NOTES.md": "by hand\n"})
	gittest.Run(t, other, "push", "-q", "origin", tapBranch)
	theirs := gittest.Run(t, other, "rev-parse", "HEAD")

	writeFiles(t, clone, map[string]string{"Cask/iterion-desktop.rb": tapVersions{"1.1.0", "1.1.0"}.files()["Cask/iterion-desktop.rb"]})
	r := brewTapPR(t, clone, open, "publish", "v1.1.0")
	if r.code == 0 {
		t.Fatalf("publish succeeded over a push it never saw:\n%s", r.out)
	}
	if tip := gittest.Run(t, origin, "rev-parse", tapBranch); tip != theirs {
		t.Fatalf("the maintainer's commit %s was overwritten by %s", theirs, tip)
	}
}

func TestTapPRTellsItsBranchFromOneThatEndsLikeIt(t *testing.T) {
	// origin holds backup/refs/heads/chore/brew-tap-v1.1.0 and no
	// chore/brew-tap-v1.1.0: `git ls-remote` matches a pattern against ref
	// tails, so even the full ref name finds the backup.
	clone, _ := tapRemote(t, tapVersions{"1.0.0", "1.0.0"}, tapVersions{"1.1.0", "1.0.0"})
	gittest.Run(t, clone, "push", "-q", "origin", "origin/"+tapBranch+":refs/heads/backup/refs/heads/"+tapBranch)
	gittest.Run(t, clone, "push", "-q", "origin", "--delete", tapBranch)
	mustSucceed(t, "branch", brewTapPR(t, clone, nil, "branch", "v1.1.0"))
	writeFiles(t, clone, map[string]string{"Formula/iterion.rb": tapVersions{"1.1.0", "1.0.0"}.files()["Formula/iterion.rb"]})
	r := brewTapPR(t, clone, nil, "publish", "v1.1.0")
	mustSucceed(t, "publish", r)
	if !strings.Contains(r.out, tapLink("v1.1.0")) {
		t.Fatalf("publish printed no compare link:\n%s\n%s", r.calls, r.out)
	}
}

func TestTapPRFailsWhenTheCommitReturnsNoOid(t *testing.T) {
	// The link names the commit the API wrote; a response without one is no
	// commit to point a maintainer at, and the run must say so rather than
	// end green.
	clone, _ := tapRemote(t, tapVersions{"1.0.0", "1.0.0"}, tapVersions{"1.1.0", "1.0.0"})
	mustSucceed(t, "branch", brewTapPR(t, clone, nil, "branch", "v1.1.0"))
	writeFiles(t, clone, map[string]string{"Formula/iterion.rb": tapVersions{"1.1.0", "1.0.0"}.files()["Formula/iterion.rb"]})
	r := brewTapPREnv(t, clone, nil, []string{"TAP_GH_BLANK_COMMIT=1"}, "publish", "v1.1.0")
	if r.code == 0 || !strings.Contains(r.out, "not a commit oid") || strings.Contains(r.out, "/compare/") {
		t.Fatalf("publish ended %d without a commit oid:\n%s", r.code, r.out)
	}
}

func TestTapPRWritesNothingWhenItCannotReadTheTapBranches(t *testing.T) {
	// Which tap branches origin holds decides what is newer work and what is
	// superseded: a failed read must stop the run before any write, never
	// pass for "none".
	clone, _ := tapRemote(t, tapVersions{"1.0.0", "1.0.0"}, tapVersions{"1.1.0", "1.0.0"})
	mustSucceed(t, "branch", brewTapPR(t, clone, nil, "branch", "v1.1.0"))
	writeFiles(t, clone, map[string]string{"Formula/iterion.rb": tapVersions{"1.1.0", "1.0.0"}.files()["Formula/iterion.rb"]})
	r := brewTapPREnv(t, clone, nil, []string{"FAIL_LS_REMOTE=1"}, "publish", "v1.1.0")
	if r.code == 0 || strings.Contains(r.calls, "graphql") {
		t.Fatalf("publish went on without reading origin's tap branches (exit %d):\n%s\n%s", r.code, r.calls, r.out)
	}
}

func TestTapPRNeverResetsALeftoverPushedDuringTheRun(t *testing.T) {
	// No PR names the branch, so `branch` rebuilt it from main; a maintainer
	// pushes to it while the run downloads. Moving it to main would drop
	// that commit.
	clone, origin := tapRemote(t, tapVersions{"1.0.0", "1.0.0"}, tapVersions{"1.1.0", "1.0.0"})
	mustSucceed(t, "branch", brewTapPR(t, clone, nil, "branch", "v1.1.0"))

	other := filepath.Join(t.TempDir(), "other")
	gittest.Run(t, clone, "clone", "-q", "--branch", tapBranch, origin, other)
	gittest.Run(t, other, "config", "maintenance.auto", "false")
	commit(t, other, "a maintainer's fix", map[string]string{"NOTES.md": "by hand\n"})
	gittest.Run(t, other, "push", "-q", "origin", tapBranch)
	theirs := gittest.Run(t, other, "rev-parse", "HEAD")

	writeFiles(t, clone, map[string]string{"Formula/iterion.rb": tapVersions{"1.1.0", "1.0.0"}.files()["Formula/iterion.rb"]})
	r := brewTapPR(t, clone, nil, "publish", "v1.1.0")
	if r.code == 0 {
		t.Fatalf("publish succeeded over a push it never saw:\n%s", r.out)
	}
	if tip := gittest.Run(t, origin, "rev-parse", tapBranch); tip != theirs {
		t.Fatalf("the maintainer's commit %s was replaced by %s", theirs, tip)
	}
}

func TestTapPRTheDesktopPassKeepsTheCLIPassFormula(t *testing.T) {
	// Release attaches the CLI binaries, the run prepares the formula; no
	// maintainer has opened the PR when Desktop Release attaches the ZIP. That
	// pass rebuilds the branch from main, and its tap is both files, since it
	// reads every artefact the tag's release holds by then: the branch ends
	// with the formula and the cask, in one commit the API wrote.
	clone, origin := tapRemote(t, tapVersions{"1.0.0", "1.0.0"}, tapVersions{"1.0.1", "1.0.0"})
	mustSucceed(t, "CLI branch", brewTapPR(t, clone, nil, "branch", "v1.1.0"))
	writeFiles(t, clone, map[string]string{"Formula/iterion.rb": tapVersions{"1.1.0", "1.0.0"}.files()["Formula/iterion.rb"]})
	mustSucceed(t, "CLI publish", brewTapPR(t, clone, nil, "publish", "v1.1.0"))
	if got := remoteTap(t, origin); got != (tapVersions{"1.1.0", "1.0.0"}) {
		t.Fatalf("after the CLI pass origin's tap branch carries %+v", got)
	}

	gittest.Run(t, clone, "checkout", "-q", "--force", "main") // the next run's fresh checkout
	mustSucceed(t, "desktop branch", brewTapPR(t, clone, nil, "branch", "v1.1.0"))
	writeFiles(t, clone, tapVersions{"1.1.0", "1.1.0"}.files())
	r := brewTapPR(t, clone, nil, "publish", "v1.1.0")
	mustSucceed(t, "desktop publish", r)
	if got := remoteTap(t, origin); got != (tapVersions{"1.1.0", "1.1.0"}) {
		t.Fatalf("after the desktop pass origin's tap branch carries %+v, want formula and cask at 1.1.0", got)
	}
	if parent, main := gittest.Run(t, origin, "rev-parse", tapBranch+"^"), gittest.Run(t, origin, "rev-parse", "main"); parent != main {
		t.Fatalf("the tap commit sits on %s, not on main %s: the branch was not rebuilt", parent, main)
	}
	if !strings.Contains(r.out, tapLink("v1.1.0")) {
		t.Fatalf("the desktop pass printed no compare link:\n%s", r.out)
	}
}

func TestTapPRCreatesTheBranchAFullCheckoutStillTracks(t *testing.T) {
	// The checkout fetched every branch, the tag's leftover included, which
	// is deleted on origin before the run reads it: the branch is created
	// afresh, not refused for a tip that no longer exists.
	clone, origin := tapRemote(t, tapVersions{"1.0.0", "1.0.0"}, tapVersions{"1.0.1", "1.0.0"})
	gittest.Run(t, origin, "update-ref", "-d", "refs/heads/"+tapBranch)
	mustSucceed(t, "branch", brewTapPR(t, clone, nil, "branch", "v1.1.0"))
	writeFiles(t, clone, map[string]string{"Formula/iterion.rb": tapVersions{"1.1.0", "1.0.0"}.files()["Formula/iterion.rb"]})
	r := brewTapPR(t, clone, nil, "publish", "v1.1.0")
	mustSucceed(t, "publish", r)
	if got := remoteTap(t, origin); got != (tapVersions{"1.1.0", "1.0.0"}) {
		t.Fatalf("origin's tap branch carries %+v, want the formula at 1.1.0", got)
	}
}

func TestTapPRIgnoresABranchThatEndsLikeANewerTap(t *testing.T) {
	// `git ls-remote` matches its pattern against ref tails: a
	// backup/refs/heads/chore/brew-tap-v9.0.0 is no newer tap work.
	clone, origin := tapRemote(t, tapVersions{"1.0.0", "1.0.0"}, tapVersions{"1.1.0", "1.0.0"})
	tip := gittest.Run(t, origin, "rev-parse", "main")
	gittest.Run(t, origin, "update-ref", "refs/heads/backup/refs/heads/chore/brew-tap-v9.0.0", tip)
	mustSucceed(t, "branch", brewTapPR(t, clone, nil, "branch", "v1.1.0"))
	writeFiles(t, clone, map[string]string{"Formula/iterion.rb": tapVersions{"1.1.0", "1.0.0"}.files()["Formula/iterion.rb"]})
	r := brewTapPR(t, clone, nil, "publish", "v1.1.0")
	mustSucceed(t, "publish", r)
	if !strings.Contains(r.out, tapLink("v1.1.0")) {
		t.Fatalf("a backup ref ending like a v9.0.0 tap branch held the tap:\n%s\n%s", r.calls, r.out)
	}
}

func TestTapPRLeavesBranchesThatOnlyLookLikeTapBranches(t *testing.T) {
	// Only chore/brew-tap-vX.Y.Z is a tap branch. A maintainer's branch that
	// merely starts like one, sorting below the tag or above it, is neither
	// superseded (deleted) nor newer tap work (holding every run), and an own
	// PR from one is no tap PR to close.
	clone, origin := tapRemote(t, tapVersions{"1.0.0", "1.0.0"}, tapVersions{"1.0.1", "1.0.0"})
	tip := gittest.Run(t, origin, "rev-parse", "main")
	lookalikes := []string{
		"chore/brew-tap-1-cleanup", "chore/brew-tap-v1.0.0-fix", "chore/brew-tap-v1.0.0.1", // below v1.1.0
		"chore/brew-tap-cleanup", "chore/brew-tap-v1.2.0-rc1", "chore/brew-tap-v9/notes", "chore/brew-tap-notes", // above it
	}
	for _, b := range lookalikes {
		gittest.Run(t, origin, "update-ref", "refs/heads/"+b, tip)
	}
	open := []openPR{{8, "chore/brew-tap-notes", false}, {9, "chore/brew-tap-v1.0.0-fix", false}}
	mustSucceed(t, "branch", brewTapPR(t, clone, open, "branch", "v1.1.0"))
	writeFiles(t, clone, map[string]string{"Formula/iterion.rb": tapVersions{"1.1.0", "1.0.0"}.files()["Formula/iterion.rb"]})
	r := brewTapPR(t, clone, open, "publish", "v1.1.0")
	mustSucceed(t, "publish", r)
	if !strings.Contains(r.out, tapLink("v1.1.0")) {
		t.Fatalf("a lookalike branch held the tap:\n%s\n%s", r.calls, r.out)
	}
	if strings.Contains(r.calls, "pr close") {
		t.Fatalf("a PR from a lookalike branch was closed as a tap PR:\n%s", r.calls)
	}
	for _, b := range lookalikes {
		if _, err := gittest.Try(origin, "rev-parse", "--verify", "--quiet", "refs/heads/"+b); err != nil {
			t.Errorf("%s was deleted:\n%s", b, r.out)
		}
	}
}

func TestTapPRFailsWhenNothingWasWrittenForTheTag(t *testing.T) {
	// The download failed, or the release holds no artefact: the tap files did
	// not move and main is not at the tag. That run lands nothing, so it
	// supersedes nothing — no PR closed, no branch deleted — and it must not
	// end green.
	clone, origin := tapRemote(t, tapVersions{"1.0.0", "1.0.0"}, tapVersions{"1.0.1", "1.0.0"})
	tip := gittest.Run(t, origin, "rev-parse", "main")
	for _, b := range []string{"chore/brew-tap-v1.0.1", "chore/brew-tap-v1.0.2"} {
		gittest.Run(t, origin, "update-ref", "refs/heads/"+b, tip)
	}
	open := []openPR{{5, "chore/brew-tap-v1.0.2", false}}
	mustSucceed(t, "branch", brewTapPR(t, clone, open, "branch", "v1.1.0"))
	r := brewTapPR(t, clone, open, "publish", "v1.1.0")
	if r.code == 0 || !strings.Contains(r.out, "the release's artefacts were not read") {
		t.Fatalf("publish ended %d with nothing written for v1.1.0:\n%s", r.code, r.out)
	}
	if strings.Contains(r.calls, "pr close") || strings.Contains(r.calls, "graphql") {
		t.Fatalf("a run that wrote nothing still closed or deleted:\n%s", r.calls)
	}
	for _, b := range []string{"chore/brew-tap-v1.0.1", "chore/brew-tap-v1.0.2"} {
		if _, err := gittest.Try(origin, "rev-parse", "--verify", "--quiet", "refs/heads/"+b); err != nil {
			t.Errorf("%s was deleted by a run that wrote nothing", b)
		}
	}
}

func TestTapPRWritesNothingWithoutBothTapFiles(t *testing.T) {
	// The commit carries both files whole: a missing or empty one would be
	// committed empty, and `brand` would refuse the PR a green run linked to.
	for _, c := range []struct {
		name  string
		spoil func(path string) error
	}{
		{"missing", os.Remove},
		{"empty", func(path string) error { return os.WriteFile(path, nil, 0o644) }},
	} {
		t.Run(c.name, func(t *testing.T) {
			clone, _ := tapRemote(t, tapVersions{"1.0.0", "1.0.0"}, tapVersions{"1.0.1", "1.0.0"})
			mustSucceed(t, "branch", brewTapPR(t, clone, nil, "branch", "v1.1.0"))
			writeFiles(t, clone, map[string]string{"Formula/iterion.rb": tapVersions{"1.1.0", "1.0.0"}.files()["Formula/iterion.rb"]})
			if err := c.spoil(filepath.Join(clone, "Cask", "iterion-desktop.rb")); err != nil {
				t.Fatal(err)
			}
			r := brewTapPR(t, clone, nil, "publish", "v1.1.0")
			if r.code == 0 || !strings.Contains(r.out, "Cask/iterion-desktop.rb is missing or empty") || strings.Contains(r.calls, "graphql") {
				t.Fatalf("publish ended %d with the cask %s (gh calls %q):\n%s", r.code, c.name, r.calls, r.out)
			}
		})
	}
}

func TestTapPRLeavesAPullRequestOpenedDuringTheRun(t *testing.T) {
	// `branch` saw no PR and rebuilt from main; a maintainer opens one from
	// the waiting branch while the run downloads. Deleting that branch would
	// close their pull request.
	clone, origin := tapRemote(t, tapVersions{"1.0.0", "1.0.0"}, tapVersions{"1.0.1", "1.0.0"})
	before := gittest.Run(t, origin, "rev-parse", tapBranch)
	mustSucceed(t, "branch", brewTapPR(t, clone, nil, "branch", "v1.1.0"))
	writeFiles(t, clone, map[string]string{"Formula/iterion.rb": tapVersions{"1.1.0", "1.0.0"}.files()["Formula/iterion.rb"]})
	r := brewTapPR(t, clone, []openPR{{7, tapBranch, false}}, "publish", "v1.1.0")
	if r.code == 0 || !strings.Contains(r.out, "PR #7 opened on "+tapBranch+" during this run") || strings.Contains(r.calls, "graphql") {
		t.Fatalf("publish ended %d over a PR opened during the run (gh calls %q):\n%s", r.code, r.calls, r.out)
	}
	if after := gittest.Run(t, origin, "rev-parse", tapBranch); after != before {
		t.Fatalf("PR #7's branch moved from %s to %s", before, after)
	}
}

func TestTapPRRefusesATagThatIsNotARelease(t *testing.T) {
	// A dispatch takes any text as its tag, and the tag names a branch and
	// goes into the link's URL.
	clone, _ := tapRemote(t, tapVersions{"1.0.0", "1.0.0"}, tapVersions{"1.1.0", "1.0.0"})
	for _, tag := range []string{"v1.1", "v1.1.0/x", "v1.1.0?expand=0", "1.1.0", "v1.1.0 "} {
		r := brewTapPR(t, clone, nil, "publish", tag)
		if r.code == 0 || !strings.Contains(r.out, "a tap update takes a release tag vX.Y.Z") || r.calls != "" {
			t.Errorf("publish %q: exit %d, gh calls %q:\n%s", tag, r.code, r.calls, r.out)
		}
	}
}
