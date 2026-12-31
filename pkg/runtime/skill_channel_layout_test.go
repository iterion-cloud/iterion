package runtime

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/internal/gittest"
	"github.com/iterion-cloud/iterion/pkg/bundle"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// readPin returns the bytes behind a pinned path, or the read error's text.
func readPin(t *testing.T, allowlist map[string]string, name string) string {
	t.Helper()
	p, ok := allowlist[name]
	if !ok {
		return "<unpinned>"
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return "<" + err.Error() + ">"
	}
	return string(b)
}

// A child sub-bot running in place on an untrusted run resets the channel
// root with its own mirror; the scope beginRunResources opens restores the
// parent's channel with the rest of the borrowed `.claude` entries, so every
// pin the parent armed still reads the parent's bytes once the child is done.
// Both owned shapes ride: a bundle directory skill and a library
// <name>/SKILL.md file.
func TestChildInPlace_RestoresTheParentsSkillChannel(t *testing.T) {
	workDir := t.TempDir()
	parentBundle := t.TempDir()
	writeSkill(t, parentBundle, "parent-only/SKILL.md", "PARENT ONLY\n")
	writeSkill(t, parentBundle, "shared/SKILL.md", "PARENT SHARED\n")
	childBundle := t.TempDir()
	writeSkill(t, childBundle, "shared/SKILL.md", "CHILD SHARED\n")

	parentRec := &recordingChannelExecutor{}
	parent := &Engine{executor: parentRec, workDir: workDir, trust: store.RunTrustFork}
	ppass := testMirrorPass(t, workDir, store.RunTrustFork)
	if err := ClearMirroredTierMarkers(workDir, ppass, nil); err != nil {
		t.Fatalf("parent layout: %v", err)
	}
	pOwned, err := mirrorBundleSkills(workDir, &bundle.Bundle{SkillsDir: parentBundle}, ppass, nil)
	if err != nil {
		t.Fatalf("parent bundle mirror: %v", err)
	}
	_, pLib, err := mirrorInjectedLibrarySkills(workDir, []LibrarySkillFile{{Name: "parent-lib", Content: []byte("PARENT LIB\n")}}, ppass, nil)
	if err != nil {
		t.Fatalf("parent library mirror: %v", err)
	}
	parent.applyMirroredSkills(append(pOwned, pLib...), ppass)
	want := map[string]string{"parent-only": "PARENT ONLY\n", "shared": "PARENT SHARED\n", "parent-lib": "PARENT LIB\n"}
	if len(parentRec.allowlist) != len(want) {
		t.Fatalf("parent allowlist = %v, want the %d owned names", parentRec.allowlist, len(want))
	}
	parentPins := map[string]string{}
	for name := range want {
		parentPins[name] = parentRec.allowlist[name]
	}

	childRec := &recordingChannelExecutor{}
	child := &Engine{executor: childRec, workDir: workDir, trust: store.RunTrustFork, workflow: &ir.Workflow{}, bundle: &bundle.Bundle{SkillsDir: childBundle}}
	_, finish, err := child.beginRunResources(context.Background(), "child-run", true)
	if err != nil {
		t.Fatalf("beginRunResources: %v", err)
	}
	cpass := testMirrorPass(t, workDir, store.RunTrustFork)
	if err := ClearMirroredTierMarkers(workDir, cpass, nil); err != nil {
		t.Fatalf("child layout: %v", err)
	}
	cOwned, err := mirrorBundleSkills(workDir, child.bundle, cpass, nil)
	if err != nil {
		t.Fatalf("child bundle mirror: %v", err)
	}
	child.applyMirroredSkills(cOwned, cpass)
	if got := readPin(t, childRec.allowlist, "shared"); got != "CHILD SHARED\n" {
		t.Fatalf("the child's own pin reads %q — the child mirror did not run as the scenario needs", got)
	}
	if err := finish(nil); err != nil {
		t.Fatalf("finish (restore): %v", err)
	}

	for name, body := range want {
		if got := readPin(t, parentRec.allowlist, name); got != body {
			t.Errorf("after the child, the parent's pin %s -> %s reads %q, want %q", name, parentPins[name], got, body)
		}
	}
}

// plantKindLink commits `.claude/<kind>` as a symlink into the skill
// channel's root, the shape that routes a tier's writes into the tree
// mirrorSkillChannel resets.
func plantKindLink(t *testing.T, workDir, kind string) string {
	t.Helper()
	target := filepath.Join(skillChannelDirName, ".claude", kind)
	if err := os.MkdirAll(filepath.Join(workDir, ".claude", target), 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(workDir, ".claude", kind)
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	return link
}

func assertRealDir(t *testing.T, path string) {
	t.Helper()
	fi, err := os.Lstat(path)
	if err != nil {
		t.Errorf("%s: %v", path, err)
		return
	}
	if !fi.IsDir() {
		t.Errorf("%s is still %v, want a real directory", path, fi.Mode().Type())
	}
}

// An untrusted checkout that commits `.claude/skills` as a symlink into the
// channel root: the head of the mirror sequence removes the link, so the
// tiers write into a directory of their own and the channel pins every owned
// skill with its bytes.
func TestUntrustedMirror_SkillsDirLinkedIntoTheChannelIsReplaced(t *testing.T) {
	workDir := t.TempDir()
	bundleSkills := t.TempDir()
	writeSkill(t, bundleSkills, "review/SKILL.md", "BUNDLE review\n")
	writeSkill(t, bundleSkills, "deploy.md", "BUNDLE deploy\n")
	link := plantKindLink(t, workDir, "skills")

	rec := &recordingChannelExecutor{}
	e := &Engine{executor: rec, workDir: workDir, trust: store.RunTrustFork}
	pass := testMirrorPass(t, workDir, store.RunTrustFork)
	if err := ClearMirroredTierMarkers(workDir, pass, nil); err != nil {
		t.Fatalf("ClearMirroredTierMarkers: %v", err)
	}
	owned, err := mirrorBundleSkills(workDir, &bundle.Bundle{SkillsDir: bundleSkills}, pass, nil)
	if err != nil {
		t.Fatalf("bundle mirror: %v", err)
	}
	pOwned, _, err := mirrorInjectedPluginFiles(workDir, []ContributionFile{{Kind: "skills", Name: "lint.md", Content: []byte("PLUGIN lint\n")}}, pass, nil)
	if err != nil {
		t.Fatalf("plugin mirror: %v", err)
	}
	_, lOwned, err := mirrorInjectedLibrarySkills(workDir, []LibrarySkillFile{{Name: "format", Content: []byte("LIBRARY format\n")}}, pass, nil)
	if err != nil {
		t.Fatalf("library mirror: %v", err)
	}
	owned = append(append(owned, pOwned...), lOwned...)
	e.applyMirroredSkills(owned, pass)

	want := map[string]string{"review": "BUNDLE review\n", "deploy": "BUNDLE deploy\n", "lint": "PLUGIN lint\n", "format": "LIBRARY format\n"}
	for name, body := range want {
		if got := readPin(t, rec.allowlist, name); got != body {
			t.Errorf("pin %s reads %q, want %q (allowlist %v)", name, got, body, rec.allowlist)
		}
	}
	assertRealDir(t, link)
	// pi's --skill paths are the owned list itself: each must still exist.
	for _, p := range owned {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("owned path %s is gone: %v", p, err)
		}
	}
}

// The same replacement holds for the other mirrored kinds: a `.claude/commands`
// or `.claude/agents` linked into the channel root would lose the plugin's file
// to the channel reset.
func TestUntrustedMirror_CommandsAndAgentsLinkedIntoTheChannelAreReplaced(t *testing.T) {
	for _, kind := range []string{"commands", "agents"} {
		t.Run(kind, func(t *testing.T) {
			workDir := t.TempDir()
			link := plantKindLink(t, workDir, kind)
			rec := &recordingChannelExecutor{}
			e := &Engine{executor: rec, workDir: workDir, trust: store.RunTrustFork}
			pass := testMirrorPass(t, workDir, store.RunTrustFork)
			if err := ClearMirroredTierMarkers(workDir, pass, nil); err != nil {
				t.Fatalf("ClearMirroredTierMarkers: %v", err)
			}
			body := "PLUGIN " + kind + "\n"
			if _, _, err := mirrorInjectedPluginFiles(workDir, []ContributionFile{{Kind: kind, Name: "tool.md", Content: []byte(body)}}, pass, nil); err != nil {
				t.Fatalf("plugin mirror: %v", err)
			}
			e.applyMirroredSkills(nil, pass)

			assertRealDir(t, link)
			got, err := os.ReadFile(filepath.Join(workDir, ".claude", kind, "tool.md"))
			if err != nil || string(got) != body {
				t.Errorf(".claude/%s/tool.md = (%q, %v), want %q", kind, got, err, body)
			}
		})
	}
}

// A regular file in place of `.claude/skills` is replaced the same way on an
// untrusted pass; on a TRUSTED pass the operator's symlinked kind directory
// stays exactly as arranged.
func TestClearMirroredTierMarkers_NonDirKindByTrust(t *testing.T) {
	t.Run("untrusted file", func(t *testing.T) {
		workDir := t.TempDir()
		writeSkill(t, workDir, ".claude/skills", "not a directory\n")
		pass := testMirrorPass(t, workDir, store.RunTrustFork)
		if err := ClearMirroredTierMarkers(workDir, pass, nil); err != nil {
			t.Fatalf("ClearMirroredTierMarkers: %v", err)
		}
		assertRealDir(t, filepath.Join(workDir, ".claude", "skills"))
	})
	t.Run("trusted link", func(t *testing.T) {
		workDir := t.TempDir()
		shared := t.TempDir()
		writeSkill(t, shared, "review/SKILL.md", "OPERATOR review\n")
		if err := os.MkdirAll(filepath.Join(workDir, ".claude"), 0o755); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(workDir, ".claude", "skills")
		if err := os.Symlink(shared, link); err != nil {
			t.Fatal(err)
		}
		pass := testMirrorPass(t, workDir, store.RunTrustDefault)
		if err := ClearMirroredTierMarkers(workDir, pass, nil); err != nil {
			t.Fatalf("ClearMirroredTierMarkers: %v", err)
		}
		if target, err := os.Readlink(link); err != nil || target != shared {
			t.Errorf("the operator's link = (%q, %v), want it kept on %q", target, err, shared)
		}
	})
}

// A non-directory kind that cannot be removed fails the head of the mirror
// sequence, naming the path, and the link survives, never followed. The
// failure is injected through the filesystem: `.claude` is read-only, so
// unlinking the planted link is refused. The call sites' handling is
// TestFailedReplace_EverySiteStopsBeforeATierWrites.
func TestClearMirroredTierMarkers_FailedReplaceIsFatal(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions; the injected failure needs an unprivileged user")
	}
	workDir := t.TempDir()
	link := plantKindLink(t, workDir, "skills")
	claudeDir := filepath.Join(workDir, ".claude")
	if err := os.Chmod(claudeDir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(claudeDir, 0o755) })

	pass := testMirrorPass(t, workDir, store.RunTrustFork)
	err := ClearMirroredTierMarkers(workDir, pass, nil)
	if err == nil {
		t.Fatalf("ClearMirroredTierMarkers succeeded on an irreplaceable %s", link)
	}
	if !strings.Contains(err.Error(), link) {
		t.Errorf("error %q does not name %s", err, link)
	}
	if fi, lerr := os.Lstat(link); lerr != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Errorf("the planted link changed: (%v, %v)", fi, lerr)
	}
}

// layoutGit runs git in dir through gittest (auto-maintenance refused, the
// operator's config cut off) with no hooks, and returns the output untrimmed:
// porcelain records start with a status column a trim would eat.
func layoutGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := gittest.Cmd(dir, append([]string{"-c", "core.hooksPath=/dev/null"}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}

// layoutEngine builds an untrusted engine over a fresh store.
func layoutEngine(t *testing.T, exec NodeExecutor, opts ...EngineOption) (*Engine, *store.FilesystemRunStore) {
	t.Helper()
	t.Setenv("ITERION_HOME", t.TempDir())
	// The engine's own git calls must not read the operator's config: a
	// global excludesFile ignoring .claude/ would hide the very entry the
	// tests track.
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	s, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	wf := &ir.Workflow{Name: "layout", Nodes: map[string]ir.Node{}}
	return New(wf, s, exec, append([]EngineOption{WithTrust(store.RunTrustFork, "")}, opts...)...), s
}

// A repository that TRACKS a mirrored kind as a symlink or a file: the
// untrusted mirror replaces it by a directory of its own, and that
// replacement is the engine's act — the finalize probes find no run work in
// a run that produced nothing, and the wip bank stages nothing. A link
// planted there again afterwards is somebody's write and reads as work.
func TestUntrustedMirror_TrackedNonDirKindIsNotRunWork(t *testing.T) {
	cases := []struct {
		name  string
		kind  string
		plant func(t *testing.T, workDir string)
	}{
		{"skills link inside .claude", "skills", func(t *testing.T, workDir string) {
			writeSkill(t, workDir, ".claude/shared-skills/mine/SKILL.md", "REPO mine\n")
			if err := os.Symlink("shared-skills", filepath.Join(workDir, ".claude", "skills")); err != nil {
				t.Fatal(err)
			}
		}},
		{"skills link out of .claude", "skills", func(t *testing.T, workDir string) {
			writeSkill(t, workDir, ".agents/skills/mine/SKILL.md", "REPO mine\n")
			if err := os.MkdirAll(filepath.Join(workDir, ".claude"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("../.agents/skills", filepath.Join(workDir, ".claude", "skills")); err != nil {
				t.Fatal(err)
			}
		}},
		{"commands file", "commands", func(t *testing.T, workDir string) {
			writeSkill(t, workDir, ".claude/commands", "a tracked file\n")
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			workDir := t.TempDir()
			layoutGit(t, workDir, "init", "-q", "-b", "main", ".")
			tc.plant(t, workDir)
			writeSkill(t, workDir, "README.md", "repo\n")
			layoutGit(t, workDir, "add", "-A")
			layoutGit(t, workDir, "commit", "-q", "-m", "init")

			bundleSkills := t.TempDir()
			writeSkill(t, bundleSkills, "review/SKILL.md", "BUNDLE review\n")
			rec := &recordingChannelExecutor{}
			e, _ := layoutEngine(t, rec, WithBundle(&bundle.Bundle{SkillsDir: bundleSkills}),
				WithContributions(&Contributions{Library: []LibrarySkillFile{{Name: "format", Content: []byte("LIBRARY format\n")}}}))
			if err := e.restoreResumeWorkspace(context.Background(), &store.Run{ID: "r1", WorkDir: workDir}); err != nil {
				t.Fatalf("restoreResumeWorkspace: %v", err)
			}
			if got := readPin(t, rec.allowlist, "review"); got != "BUNDLE review\n" {
				t.Errorf("pin review = %q", got)
			}
			kindDir := filepath.Join(workDir, ".claude", tc.kind)
			assertRealDir(t, kindDir)

			porcelain := layoutGit(t, workDir, "status", "--porcelain", "-z")
			if !strings.Contains(porcelain, " D .claude/"+tc.kind) {
				t.Fatalf("porcelain %q lacks the tracked entry's deletion — the scenario does not exercise the record", porcelain)
			}
			if work := runOutputPaths(workDir, porcelain); len(work) != 0 {
				t.Errorf("runOutputPaths = %v, want none: the engine's own replace reads as the run's work", work)
			}
			if work := commitWorkPaths(workDir, porcelain); len(work) != 0 {
				t.Errorf("commitWorkPaths = %v, want none", work)
			}
			if err := stageRunWork(workDir, runOutputPaths(workDir, porcelain)); err != nil {
				t.Fatalf("stageRunWork: %v", err)
			}
			if staged := layoutGit(t, workDir, "diff", "--cached", "--name-status"); staged != "" {
				t.Errorf("the wip bank stages %q for a run that produced nothing", staged)
			}

			// A link planted there again is not the engine's, even when it
			// resolves to a real directory: the record is read with Lstat,
			// never Stat.
			if err := os.Rename(kindDir, kindDir+".moved"); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(filepath.Base(kindDir)+".moved", kindDir); err != nil {
				t.Fatal(err)
			}
			if fi, err := os.Stat(kindDir); err != nil || !fi.IsDir() {
				t.Fatalf("the re-planted link must resolve to a directory (Stat: %v, %v)", fi, err)
			}
			porcelain = layoutGit(t, workDir, "status", "--porcelain", "-z")
			if work := runOutputPaths(workDir, porcelain); !slices.Contains(work, ".claude/"+tc.kind) {
				t.Errorf("runOutputPaths = %v, want the re-planted .claude/%s read as work", work, tc.kind)
			}
		})
	}
}

// failedReplaceFixture lays the shape where the replace fails yet a tier
// could still write: `.claude/commands` links to a writable directory
// outside `.claude`, and `.claude` is read-only so the link cannot be
// unlinked. It returns the workspace and the link's target directory.
func failedReplaceFixture(t *testing.T) (string, string) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions; the injected failure needs an unprivileged user")
	}
	workDir := t.TempDir()
	cmds := filepath.Join(workDir, "cmds")
	if err := os.MkdirAll(cmds, 0o755); err != nil {
		t.Fatal(err)
	}
	claudeDir := filepath.Join(workDir, ".claude")
	if err := os.MkdirAll(claudeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../cmds", filepath.Join(claudeDir, "commands")); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(claudeDir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(claudeDir, 0o755) })
	return workDir, cmds
}

// Every mirror sequence fails on a replace that cannot happen, BEFORE any
// tier writes through the planted link: the launch (runPersistWorkspace),
// the pause resume (resumeRebuildState) and the failure resume
// (restoreResumeWorkspace). The plugin tier has a command to write, so a
// site that ignored the error would land it in the link's target.
func TestFailedReplace_EverySiteStopsBeforeATierWrites(t *testing.T) {
	plugin := WithContributions(&Contributions{Plugin: []ContributionFile{{Kind: "commands", Name: "tool.md", Content: []byte("PLUGIN tool\n")}}})
	sites := map[string]func(t *testing.T, workDir string) error{
		"launch": func(t *testing.T, workDir string) error {
			e, s := layoutEngine(t, nil, WithWorkDir(workDir), plugin)
			run, err := s.CreateRun(context.Background(), "launch-run", "layout", nil)
			if err != nil {
				t.Fatal(err)
			}
			return e.runPersistWorkspace(context.Background(), "launch-run", run, false, worktreeContext{})
		},
		"pause resume": func(t *testing.T, workDir string) error {
			e, _ := layoutEngine(t, newStubExecutor(), plugin)
			r := &store.Run{ID: "pause-run", WorkDir: workDir}
			_, cleanup, err := e.resumeRebuildState(context.Background(), r, &store.Checkpoint{NodeID: "n"}, map[string]map[string]any{}, map[string]int{}, map[string]store.ArtifactRevisionRef{}, map[string]string{}, map[string]map[string]any{})
			if cleanup != nil {
				cleanup()
			}
			return err
		},
		"failure resume": func(t *testing.T, workDir string) error {
			e, _ := layoutEngine(t, nil, plugin)
			return e.restoreResumeWorkspace(context.Background(), &store.Run{ID: "failed-run", WorkDir: workDir})
		},
	}
	for name, site := range sites {
		t.Run(name, func(t *testing.T) {
			workDir, cmds := failedReplaceFixture(t)
			err := site(t, workDir)
			if err == nil || !strings.Contains(err.Error(), "workspace mirror layout") {
				t.Errorf("%s = %v, want the layout failure", name, err)
			}
			if entries, _ := os.ReadDir(cmds); len(entries) != 0 {
				t.Errorf("%s: a tier wrote through the planted link after the failure: %v", name, entries)
			}
		})
	}
}
