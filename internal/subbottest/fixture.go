// Package subbottest shares source-level bundle fixtures and the sub-bot
// birth scenarios across the four launch surfaces (runview, cli, runner,
// dispatcher). Assertions run real shell tools, not a simulated mirror.
//
// It is a non-test package because a _test.go helper cannot be imported
// across packages, and a copy would certify a twin
// (internal/sweep/sweepguard refuses such twins). pkg/runview's internal
// tests import it, so it must not import pkg/runview.
package subbottest

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/bundle"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/llmroute"
	"github.com/iterion-cloud/iterion/pkg/store"
)

type Fixture struct {
	Parent, Child, Workspace, Store string
	childBundle                     string
}

func BundleKinds() []string {
	return []string{"bundle", "member", "nested", "bare"}
}

func New(t *testing.T, kind string) Fixture {
	t.Helper()
	root := t.TempDir()
	f := Fixture{
		Parent:      filepath.Join(root, "parent", "main.bot"),
		Child:       filepath.Join(root, "child", "main.bot"),
		Workspace:   filepath.Join(root, "workspace"),
		Store:       filepath.Join(root, "store"),
		childBundle: filepath.Join(root, "child"),
	}
	write := func(path, body string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"parent", "child"} {
		dir := filepath.Join(root, name)
		write(filepath.Join(dir, "manifest.yaml"), fmt.Sprintf("name: %s\nversion: 1.0.0\n", name))
		write(filepath.Join(dir, "skills", "shared.md"), name)
		write(filepath.Join(dir, "skills", "directory", "SKILL.md"), name)
	}
	check := func(want string) string {
		return fmt.Sprintf(`test "$(cat .claude/skills/shared.md)" = %s && test "$(cat .claude/skills/directory/SKILL.md)" = %s && printf '{"ok":true}'`, want, want)
	}
	child := func(want string) string {
		return fmt.Sprintf("schema result:\n  ok: bool\ntool check:\n  command: `%s`\n  output: result\nworkflow child:\n  worktree: none\n  sandbox: none\n  entry: check\n  check -> done\n", check(want))
	}
	write(f.Child, child("child"))
	source := "../child/main.bot"
	switch kind {
	case "member":
		f.Child = filepath.Join(root, "child", "step.bot")
		write(f.Child, child("child"))
		source = "../child/step.bot"
	case "nested":
		// The unmarked subdirectory owns no bundle. The prompt makes
		// compiling its main.bot loose yield a different workflow hash.
		write(filepath.Join(f.childBundle, "manifest.yaml"), "name: kitbot\nversion: 1.0.0\n")
		write(filepath.Join(f.childBundle, "prompts", "p.md"), "A prompt from the owning bundle.")
		f.Child = filepath.Join(f.childBundle, "sub", "main.bot")
		write(f.Child, "# nested entry\n"+child("child"))
		source = "../child/sub/main.bot"
	case "bare":
		f.childBundle = ""
		f.Child = filepath.Join(root, "loose", "step.bot")
		write(f.Child, child("parent"))
		// Resource-looking siblings alone must not invent a bundle.
		write(filepath.Join(root, "loose", "skills", "shared.md"), "decoy")
		source = "../loose/step.bot"
	}
	write(f.Parent, fmt.Sprintf("schema result:\n  ok: bool\ntool before:\n  command: `%s`\n  output: result\nsubbot child:\n  source: %q\n  output: result\ntool after:\n  command: `%s`\n  output: result\nworkflow parent:\n  worktree: none\n  sandbox: none\n  entry: before\n  before -> child\n  child -> after\n  after -> done\n", check("parent"), source, check("parent")))
	if err := os.MkdirAll(f.Workspace, 0o755); err != nil {
		t.Fatal(err)
	}
	return f
}

// Assert checks the bundle and identity the lane recorded against the
// fixture's layout. The caller supplies runview's functions to avoid a cycle.
func (f Fixture) Assert(t *testing.T, ctx context.Context, s store.RunStore, parentID string,
	compile func(string, *bundle.Bundle, string, store.RunTrust) (*ir.Workflow, string, error),
	identity func(string, *bundle.Bundle) (string, llmroute.BotIdentity),
) {
	t.Helper()
	r, err := s.LoadRun(ctx, parentID)
	if err != nil {
		t.Fatal(err)
	}
	if r.Status != store.RunStatusFinished {
		t.Fatalf("parent status=%s error=%s", r.Status, r.Error)
	}
	ids, err := s.ListChildRuns(ctx, parentID)
	if err != nil || len(ids) != 1 {
		t.Fatalf("children=%v err=%v", ids, err)
	}
	child, err := s.LoadRun(ctx, ids[0])
	if err != nil {
		t.Fatal(err)
	}
	if child.Status != store.RunStatusFinished || child.BundlePath != f.childBundle || child.FilePath != f.Child {
		t.Fatalf("child status=%s error=%s bundle=%q file=%q", child.Status, child.Error, child.BundlePath, child.FilePath)
	}
	var owner *bundle.Bundle
	var wantBot llmroute.BotIdentity
	if child.BundlePath != "" {
		owner, err = bundle.OpenDir(child.BundlePath)
		if err != nil {
			t.Fatal(err)
		}
		wantBot = llmroute.BotIdentity{ID: filepath.Base(f.childBundle), Name: owner.Name()}
	}
	if memoryID, bot := identity(child.FilePath, owner); memoryID != wantBot.Name || bot != wantBot {
		t.Fatalf("child memory=%q bot=%+v, want %q and %+v", memoryID, bot, wantBot.Name, wantBot)
	}
	_, wantHash, err := compile(f.Child, owner, f.Workspace, store.RunTrustDefault)
	if err != nil {
		t.Fatal(err)
	}
	if child.BundleName != owner.Name() || child.WorkflowHash != wantHash {
		t.Fatalf("child manifest=%q hash=%q, want %q and %q", child.BundleName, child.WorkflowHash, owner.Name(), wantHash)
	}
	for _, rel := range []string{"shared.md", "shared/SKILL.md", "directory/SKILL.md"} {
		raw, err := os.ReadFile(filepath.Join(f.Workspace, ".claude", "skills", rel))
		if err != nil || string(raw) != "parent" {
			t.Fatalf("parent resource %s=%q: %v", rel, raw, err)
		}
	}
}
