package runner

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/botsource"
	"github.com/iterion-cloud/iterion/pkg/bundle"
	"github.com/iterion-cloud/iterion/pkg/dsl/ast"
	"github.com/iterion-cloud/iterion/pkg/dsl/parser/parsertest"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/queue"
)

// resolveRunBundle hands executeRun the bundle a run executes with and the
// two directories its subbot children resolve against: a stored bot's
// children resolve inside its frozen snapshot (snapshotRoot, the directory
// holding every bundle the snapshot froze), beside its own bundle
// (parentBundleDir); a baked bot's beside its main.bot, with no snapshot.
func TestResolveRunBundle_NamesTheDirectoriesChildrenResolveAgainst(t *testing.T) {
	t.Run("a stored bot resolves inside its snapshot", func(t *testing.T) {
		snap := &bundle.Snapshot{Root: "needy", Files: map[string]bundle.SnapshotFile{
			"needy/" + botsource.MainBotFile:   {Content: []byte("workflow main:\n  entry: done\n")},
			"needy/manifest.yaml":              {Content: []byte("name: needy\nversion: 1.0.0\n")},
			"sibling/" + botsource.MainBotFile: {Content: []byte("workflow main:\n  entry: done\n")},
		}}
		body, digest, err := snap.Encode()
		if err != nil {
			t.Fatalf("encode snapshot: %v", err)
		}
		r := &Runner{cfg: Config{Store: requirementRun(t, "run-resolve"), WorkDir: t.TempDir(), Logger: iterlog.Nop(), BotsPaths: []string{t.TempDir()}}}
		msg := &queue.RunMessage{RunID: "run-resolve", BotID: "needy",
			BotBundle: &queue.BotBundleRef{TenantID: botsource.PlatformTenantID, Slug: "needy", Version: 1, Snapshot: body, SnapshotDigest: digest}}
		b, parentDir, snapshotRoot, cleanup, err := r.resolveRunBundle(context.Background(), msg)
		if err != nil {
			t.Fatalf("resolveRunBundle: %v", err)
		}
		defer cleanup()
		if b == nil || b.Manifest == nil || b.Manifest.Name != "needy" {
			t.Fatalf("bundle = %+v, want the snapshot's needy bundle", b)
		}
		if parentDir != b.Dir {
			t.Fatalf("parentBundleDir = %q, want the bundle's own directory %q", parentDir, b.Dir)
		}
		if snapshotRoot == "" || snapshotRoot != filepath.Dir(b.Dir) {
			t.Fatalf("snapshotRoot = %q, want the snapshot's root %q", snapshotRoot, filepath.Dir(b.Dir))
		}
		if _, err := os.Stat(filepath.Join(snapshotRoot, "sibling", botsource.MainBotFile)); err != nil {
			t.Fatalf("the snapshot root does not hold the sibling bundle: %v", err)
		}
	})
	t.Run("a baked bot resolves beside its main.bot", func(t *testing.T) {
		catalog := t.TempDir()
		writeSubbotFixture(t, filepath.Join(catalog, "baked"), botsource.MainBotFile, "workflow main:\n  entry: done\n")
		writeSubbotFixture(t, filepath.Join(catalog, "baked"), "manifest.yaml", "name: baked\nversion: 1.0.0\n")
		r := &Runner{cfg: Config{WorkDir: t.TempDir(), Logger: iterlog.Nop(), BotsPaths: []string{catalog}}}
		b, parentDir, snapshotRoot, cleanup, err := r.resolveRunBundle(context.Background(), &queue.RunMessage{RunID: "run-baked", BotID: "baked"})
		if err != nil {
			t.Fatalf("resolveRunBundle: %v", err)
		}
		defer cleanup()
		if b == nil || b.Manifest == nil || b.Manifest.Name != "baked" {
			t.Fatalf("bundle = %+v, want the catalogue's baked bundle", b)
		}
		if want := filepath.Join(catalog, "baked"); parentDir != want {
			t.Fatalf("parentBundleDir = %q, want %q", parentDir, want)
		}
		if snapshotRoot != "" {
			t.Fatalf("snapshotRoot = %q for a baked bot, want none", snapshotRoot)
		}
	})
	t.Run("a loose baked bot, whose directory is no bundle, resolves beside its file", func(t *testing.T) {
		catalog := t.TempDir()
		writeSubbotFixture(t, catalog, "baked.bot", "workflow main:\n  entry: done\n")
		if _, err := bundle.OpenDir(catalog); err == nil {
			t.Fatalf("precondition: the catalogue directory opens as a bundle")
		}
		r := &Runner{cfg: Config{WorkDir: t.TempDir(), Logger: iterlog.Nop(), BotsPaths: []string{catalog}}}
		b, parentDir, snapshotRoot, cleanup, err := r.resolveRunBundle(context.Background(), &queue.RunMessage{RunID: "run-baked", BotID: "baked"})
		if err != nil {
			t.Fatalf("resolveRunBundle: %v, want a baked bundle failure logged and skipped", err)
		}
		defer cleanup()
		if b != nil {
			t.Fatalf("bundle = %+v, want none for a bundle that does not open", b)
		}
		if parentDir != catalog {
			t.Fatalf("parentBundleDir = %q, want %q: the bot's children no longer resolve beside its file", parentDir, catalog)
		}
		if snapshotRoot != "" {
			t.Fatalf("snapshotRoot = %q for a baked bot, want none", snapshotRoot)
		}
	})
}

// The bundle resolveRunBundle returns is the one the engine runs with: a
// stored bot's skills/ reach the run's workspace.
func TestExecuteRun_AttachesTheResolvedBundleToTheEngine(t *testing.T) {
	const src = "workflow main:\n  entry: done\n"
	irBody, err := ast.MarshalFile(parsertest.Parse("main.bot", src).File)
	if err != nil {
		t.Fatalf("marshal AST: %v", err)
	}
	if _, err := loadWorkflow(context.Background(), &queue.RunMessage{RunID: "probe", IRCompiled: irBody}, nil, iterlog.Nop()); err != nil {
		t.Fatalf("precondition: the program does not load on this build: %v", err)
	}
	snap := &bundle.Snapshot{Root: "skilled", Files: map[string]bundle.SnapshotFile{
		"skilled/" + botsource.MainBotFile:       {Content: []byte(src)},
		"skilled/manifest.yaml":                  {Content: []byte("name: skilled\nversion: 1.0.0\n")},
		"skilled/skills/attach-witness/SKILL.md": {Content: []byte("---\nname: attach-witness\ndescription: witness\n---\nwitness\n")},
	}}
	body, digest, err := snap.Encode()
	if err != nil {
		t.Fatalf("encode snapshot: %v", err)
	}
	workDir := t.TempDir()
	r := &Runner{cfg: Config{Store: requirementRun(t, "run-attach"), WorkDir: workDir, Logger: iterlog.Nop()}}
	msg := &queue.RunMessage{RunID: "run-attach", WorkflowName: "main", BotID: "skilled", IRCompiled: irBody,
		BotBundle: &queue.BotBundleRef{TenantID: botsource.PlatformTenantID, Slug: "skilled", Version: 1, Snapshot: body, SnapshotDigest: digest}}
	var mirrored []string
	r.runWorkspaceSeam = func(dir string, ready bool) {
		if ready {
			return
		}
		_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err == nil && !d.IsDir() && filepath.Base(path) == "SKILL.md" && filepath.Base(filepath.Dir(path)) == "attach-witness" {
				mirrored = append(mirrored, path)
			}
			return nil
		})
	}
	execErr := r.executeRun(context.Background(), msg, nil, nil)
	if len(mirrored) == 0 {
		t.Fatalf("the bundle's skill never reached the run's workspace under %s (executeRun err = %v): the engine ran without the resolved bundle", workDir, execErr)
	}
}
