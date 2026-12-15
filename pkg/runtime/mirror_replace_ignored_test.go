package runtime

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/bundle"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// replacedKindFixture lays a repository that force-tracks `.claude/skills`
// as a link into `.claude/shared-skills` under the given .gitignore, then
// runs an untrusted resume pass: the mirror replaces the link by a directory
// of its own and records the replace in its manifest.
func replacedKindFixture(t *testing.T, gitignore string) string {
	t.Helper()
	workDir := t.TempDir()
	layoutGit(t, workDir, "init", "-q", "-b", "main", ".")
	writeSkill(t, workDir, ".claude/shared-skills/mine/SKILL.md", "REPO mine\n")
	if err := os.Symlink("shared-skills", filepath.Join(workDir, ".claude", "skills")); err != nil {
		t.Fatal(err)
	}
	writeSkill(t, workDir, "README.md", "repo\n")
	writeSkill(t, workDir, ".gitignore", gitignore)
	layoutGit(t, workDir, "add", "-A", "-f")
	layoutGit(t, workDir, "commit", "-q", "-m", "init")
	if tracked := layoutGit(t, workDir, "ls-files", "--", ".claude/skills"); tracked != ".claude/skills\n" {
		t.Fatalf("ls-files .claude/skills = %q: the fixture does not track the kind entry", tracked)
	}

	bundleSkills := t.TempDir()
	writeSkill(t, bundleSkills, "review/SKILL.md", "BUNDLE review\n")
	e, _ := layoutEngine(t, &recordingChannelExecutor{}, WithBundle(&bundle.Bundle{SkillsDir: bundleSkills}),
		WithContributions(&Contributions{Library: []LibrarySkillFile{{Name: "format", Content: []byte("LIBRARY format\n")}}}))
	if err := e.restoreResumeWorkspace(context.Background(), &store.Run{ID: "r1", WorkDir: workDir}); err != nil {
		t.Fatalf("restoreResumeWorkspace: %v", err)
	}
	assertRealDir(t, filepath.Join(workDir, ".claude", "skills"))
	porcelain := layoutGit(t, workDir, "status", "--porcelain", "-z")
	if !strings.Contains(porcelain, " D .claude/skills\x00") {
		t.Fatalf("porcelain %q lacks the tracked link's deletion — the scenario does not exercise the replace", porcelain)
	}
	return workDir
}

// A repository that ignores the WHOLE `.claude` directory leaves the mirror
// exclusion unspelled, so the whole-tree `git add -A` of both staging
// consumers — the wip bank and the merge-destined commit-and-finalize —
// would carry the engine's own ` D .claude/skills` beside the run's real
// work. Each commit carries the run's work and nothing of the replace. The
// `.claude/*` + `!.claude/skills` row is the control where the kind entry is
// not under an ignored directory.
func TestMirrorReplacedKind_IgnoredClaudeDirCommitsCarryOnlyTheRunsWork(t *testing.T) {
	consumers := []struct {
		name  string
		probe func(dir, porcelain string) []string
		stage func(dir string, work []string) error
	}{
		{"wip bank", runOutputPaths, stageRunWork},
		{"commit-and-finalize", commitWorkPaths, stageCommitWork},
	}
	ignores := []string{".claude\n", ".claude/\n", "**/.claude/\n", ".claude/*\n!.claude/skills\n"}
	for _, gitignore := range ignores {
		for _, otherWork := range []bool{true, false} {
			for _, c := range consumers {
				name := strings.ReplaceAll(strings.TrimSpace(gitignore), "\n", "+") + "/other=" + map[bool]string{true: "yes", false: "no"}[otherWork] + "/" + c.name
				t.Run(name, func(t *testing.T) {
					workDir := replacedKindFixture(t, gitignore)
					if otherWork {
						writeSkill(t, workDir, "README.md", "edited by the run\n")
					}
					porcelain := layoutGit(t, workDir, "status", "--porcelain", "-z")
					work := c.probe(workDir, porcelain)
					if !otherWork {
						// The consumer stages nothing: an empty probe is its
						// "nothing of the run's" branch.
						if len(work) != 0 {
							t.Errorf("work paths = %v, want none: the engine's own replace reads as the run's work", work)
						}
						return
					}
					if !slices.Equal(work, []string{"README.md"}) {
						t.Fatalf("work paths = %v, want [README.md]", work)
					}
					if err := c.stage(workDir, work); err != nil {
						t.Fatalf("stage: %v", err)
					}
					layoutGit(t, workDir, "commit", "-q", "-m", "staged by "+c.name)
					got := layoutGit(t, workDir, "show", "--name-status", "--format=", "HEAD")
					if got != "M\tREADME.md\n" {
						t.Errorf("the %s commit carries %q, want only %q", c.name, got, "M\tREADME.md\n")
					}
					if tracked := layoutGit(t, workDir, "ls-tree", "--name-only", "HEAD", "--", ".claude/skills"); tracked != ".claude/skills\n" {
						t.Errorf("ls-tree HEAD .claude/skills = %q: the commit dropped the repository's tracked link", tracked)
					}
				})
			}
		}
	}
}
