package runview

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/bundle"
	"github.com/iterion-cloud/iterion/pkg/llmroute"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// SubbotChildBotIdentity is the one reading every subbot lane (cloud
// runner, in-process, CLI, dispatcher) makes of a child: its memory key
// stays ResolveBotID over the manifest name, and its routing fold reads
// the slug and manifest name a top-level launch of its bundle carries.
func TestSubbotChildBotIdentity(t *testing.T) {
	dir := t.TempDir()
	write := func(rel, body string) string {
		t.Helper()
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	const bot = "workflow w:\n  entry: done\n"
	write("lib/manifest.yaml", "name: libbot\n")
	write("lib/main.bot", bot)
	nested := write("lib/sub/x.bot", bot)
	write("kit/manifest.yaml", "name: kitbot\n")
	write("kit/main.bot", bot)
	export := write("kit/workflows/x.bot", bot)
	write("sib/manifest.yaml", "name: sibbot\n")
	write("sib/main.bot", bot)
	sibling := write("sib/extend.bot", bot)
	write("cdir/manifest.yaml", "name: childbot\n")
	renamed := write("cdir/main.bot", bot)
	plain := write("plain/main.bot", bot)
	loose := write("loose/child.bot", bot)

	compiled := func(path string) *bundle.Bundle {
		t.Helper()
		_, _, b, err := CompileWorkflowPath(path, "", store.RunTrustDefault)
		if err != nil {
			t.Fatalf("compile %s: %v", path, err)
		}
		return b
	}
	for _, tc := range []struct {
		name     string
		path     string
		bundle   *bundle.Bundle
		memoryID string
		fold     llmroute.BotIdentity
	}{
		{"nested workflow", nested, compiled(nested), "libbot", llmroute.BotIdentity{ID: "lib", Name: "libbot"}},
		{"workflows export", export, compiled(export), "kitbot", llmroute.BotIdentity{ID: "kit", Name: "kitbot"}},
		{"sibling entry", sibling, compiled(sibling), "sibbot", llmroute.BotIdentity{ID: "sib", Name: "sibbot"}},
		{"main.bot its manifest renames", renamed, compiled(renamed), "childbot", llmroute.BotIdentity{ID: "cdir", Name: "childbot"}},
		// A bot:// child: the bundle the resolver handed names the bot,
		// whatever bundle the path's own directory names.
		{"a resolved bundle over the path", renamed, &bundle.Bundle{Dir: filepath.Join(dir, ".botz", "realbot"), Manifest: &bundle.Manifest{Name: "realbot"}}, "realbot", llmroute.BotIdentity{ID: "realbot", Name: "realbot"}},
		{"a bundle without a manifest", plain, &bundle.Bundle{Dir: filepath.Join(dir, "plain")}, "plain", llmroute.BotIdentity{ID: "plain"}},
		{"a loose file", loose, nil, "", llmroute.BotIdentity{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			memoryID, fold := SubbotChildBotIdentity(tc.path, tc.bundle)
			if memoryID != tc.memoryID || fold != tc.fold {
				t.Fatalf("identity = (%q, %+v), want (%q, %+v)", memoryID, fold, tc.memoryID, tc.fold)
			}
		})
	}
}

// LegacySubbotChildMemoryID is the cloud runner's reading before v5.23.0:
// the manifest name of the bundle the child's path is an entry of, else the
// workflow's name. A nested workflow and a workflows/ export are no
// bundle's entry, so they read the workflow's name where
// SubbotChildBotIdentity reads their owning bundle's manifest name; an entry
// of a bundle reads that bundle's name on both. A nested main.bot spelled in
// another case reads its directory's name, not the workflow's.
func TestLegacySubbotChildMemoryID(t *testing.T) {
	dir := t.TempDir()
	write := func(rel, body string) string {
		t.Helper()
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	const bot = "workflow w:\n  entry: done\n"
	write("lib/manifest.yaml", "name: libbot\n")
	write("lib/main.bot", bot)
	nested := write("lib/sub/x.bot", bot)
	write("kit/manifest.yaml", "name: kitbot\n")
	write("kit/main.bot", bot)
	export := write("kit/workflows/x.bot", bot)
	write("sib/manifest.yaml", "name: sibbot\n")
	write("sib/main.bot", bot)
	sibling := write("sib/extend.bot", bot)
	write("cdir/manifest.yaml", "name: childbot\n")
	renamed := write("cdir/main.bot", bot)
	plain := write("plain/main.bot", bot)
	loose := write("loose/child.bot", bot)
	write("nc/manifest.yaml", "name: ncbot\n")
	write("nc/main.bot", bot)
	nestedCapital := write("nc/sub/Main.bot", bot)
	exportCapital := write("nc/workflows/Main.bot", bot)
	for _, tc := range []struct {
		name, path, want string
	}{
		{"nested workflow", nested, "w"},
		{"workflows export", export, "w"},
		{"sibling entry", sibling, "sibbot"},
		{"main.bot its manifest renames", renamed, "childbot"},
		{"main.bot without a manifest", plain, "plain"},
		{"a loose file", loose, "w"},
		{"nested Main.bot", nestedCapital, "sub"},
		{"workflows export Main.bot", exportCapital, "workflows"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := LegacySubbotChildMemoryID(tc.path, "w")
			if err != nil || got != tc.want {
				t.Fatalf("LegacySubbotChildMemoryID = (%q, %v), want (%q, nil)", got, err, tc.want)
			}
		})
	}

	// A bundle that does not open answers its error, never a key read as if
	// the path named no bundle.
	write("bad/manifest.yaml", "schema_version: 99\nname: [broken\n")
	broken := write("bad/main.bot", bot)
	if got, err := LegacySubbotChildMemoryID(broken, "w"); err == nil {
		t.Fatalf("LegacySubbotChildMemoryID(main.bot beside an undecodable manifest) = (%q, nil), want the bundle's error", got)
	}
}
