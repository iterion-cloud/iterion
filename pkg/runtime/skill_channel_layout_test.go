package runtime

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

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
	if err := finish(); err != nil {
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
		if _, err := os.Lstat(filepath.Join(workDir, ".claude", "skills")); !os.IsNotExist(err) {
			t.Errorf("the planted file survived: %v", err)
		}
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

// A non-directory kind that cannot be removed fails the sequence: the head of
// the mirror returns the error, and a real call site (the resume restore)
// stops before any tier writes. The failure is injected through the
// filesystem: `.claude` is read-only, so unlinking the planted link is
// refused. The link survives, never followed.
func TestClearMirroredTierMarkers_FailedReplaceIsFatal(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions; the injected failure needs an unprivileged user")
	}
	workDir := t.TempDir()
	bundleSkills := t.TempDir()
	writeSkill(t, bundleSkills, "review/SKILL.md", "BUNDLE review\n")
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

	e := &Engine{executor: &recordingChannelExecutor{}, workDir: workDir, trust: store.RunTrustFork, workflow: &ir.Workflow{}, bundle: &bundle.Bundle{SkillsDir: bundleSkills}}
	rerr := e.restoreResumeWorkspace(context.Background(), &store.Run{ID: "run-1", WorkDir: workDir})
	if rerr == nil || !strings.Contains(rerr.Error(), "workspace mirror layout") {
		t.Fatalf("restoreResumeWorkspace = %v, want the layout failure", rerr)
	}
	if entries, _ := os.ReadDir(filepath.Join(claudeDir, skillChannelDirName, ".claude", "skills")); len(entries) != 0 {
		t.Errorf("a tier wrote through the planted link after the failure: %v", entries)
	}
}
