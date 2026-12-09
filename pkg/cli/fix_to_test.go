package cli

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/internal/clifixture"
	"github.com/iterion-cloud/iterion/pkg/dsl/fix"
)

// A v7 bundle: profile 1, an aliased script language, an in-source preset,
// a tool `permission:` and a manifest `compat:`.
const v7BundleBot = `## A v7 bundle.

vars:
  target: string = "default-target"

presets:
  staging:
    target: "staging.example.com"

schema out:
  ok: bool

tool gen:
  language: node
  script: "console.log(JSON.stringify({ok: true}))"
  output: out
  permission: ask

workflow v7_bundle:
  worktree: none
  sandbox: none
  entry: gen
  gen -> done
`

const v7BundleManifest = "name: v7-bundle\nschema_version: 1\ncompat:\n  reserved: true\n"

func writeV7Bundle(t *testing.T) (main, manifest string) {
	t.Helper()
	main = clifixture.WriteBot(t, "b/main.bot", v7BundleBot)
	manifest = clifixture.WriteBot(t, "b/manifest.yaml", v7BundleManifest)
	return main, manifest
}

// --to v8 under --check and --dry-run writes nothing and says what it
// would do; the run itself writes the bot, the preset file and the
// manifest — compat dropped, requires.iterion raised for profile 2 — and a
// --check after it finds nothing left to change.
func TestFixToV8RewritesABundle(t *testing.T) {
	inTempWorkspace(t)
	main, manifest := writeV7Bundle(t)
	preset := filepath.Join("b", "presets", "staging.md")

	p, out := humanPrinter()
	if _, err := RunFix(t.Context(), FixOptions{Paths: []string{"b"}, To: fix.TargetV8, Check: true, Printer: p}); !errors.Is(err, ErrFixWouldChange) {
		t.Fatalf("--check before: %v\n%s", err, out.String())
	}
	p, out = humanPrinter()
	res, err := RunFix(t.Context(), FixOptions{Paths: []string{"b"}, To: fix.TargetV8, DryRun: true, Printer: p})
	if err != nil {
		t.Fatalf("--dry-run: %v\n%s", err, out.String())
	}
	if got, _ := os.ReadFile(main); string(got) != v7BundleBot {
		t.Fatal("--dry-run wrote the bot")
	}
	if got, _ := os.ReadFile(manifest); string(got) != v7BundleManifest {
		t.Fatal("--dry-run wrote the manifest")
	}
	if _, err := os.Stat(preset); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("--dry-run wrote the preset: %v", err)
	}
	for _, want := range []string{"would fix b/main.bot for v8", "[language:node] language: node → language: js", "[presets] presets: staging → b/presets/staging.md", "[dsl:1] + dsl: 2", "b/manifest.yaml:3: [compat] - compat:", "left [tool.permission]", "would write b/presets/staging.md [presets]", "would set requires.iterion"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("the dry run does not say %q:\n%s", want, out.String())
		}
	}
	if len(res.Targets) != 1 || res.Targets[0].Written {
		t.Fatalf("dry-run targets: %+v", res.Targets)
	}

	jp, jout := jsonPrinter()
	if _, err := RunFix(t.Context(), FixOptions{Paths: []string{"b"}, To: fix.TargetV8, Printer: jp}); err != nil {
		t.Fatalf("fix --to v8: %v\n%s", err, jout.String())
	}
	got, _ := os.ReadFile(main)
	for _, want := range []string{"dsl: 2\n", "language: js\n", "permission: ask\n"} {
		if !strings.Contains(string(got), want) {
			t.Errorf("the bot lacks %q:\n%s", want, got)
		}
	}
	if strings.Contains(string(got), "presets:") {
		t.Errorf("the presets block stayed:\n%s", got)
	}
	if body, err := os.ReadFile(preset); err != nil || !strings.Contains(string(body), `target: "staging.example.com"`) {
		t.Errorf("the preset file: %v\n%s", err, body)
	}
	m, _ := os.ReadFile(manifest)
	if strings.Contains(string(m), "compat") || !strings.Contains(string(m), "requires:") {
		t.Errorf("the manifest:\n%s", m)
	}
	var decoded struct {
		Targets []struct {
			Written bool `json:"written"`
			Left    []struct {
				Construct string `json:"construct"`
				Link      string `json:"link"`
			} `json:"left"`
		} `json:"targets"`
		SideFiles []struct {
			Path    string `json:"path"`
			Written bool   `json:"written"`
		} `json:"side_files"`
	}
	if err := json.Unmarshal(jout.Bytes(), &decoded); err != nil || len(decoded.Targets) != 1 || !decoded.Targets[0].Written ||
		len(decoded.Targets[0].Left) != 1 || decoded.Targets[0].Left[0].Construct != "tool.permission" ||
		!strings.HasSuffix(decoded.Targets[0].Left[0].Link, "#tool-node-toolpermission") || len(decoded.SideFiles) != 2 {
		t.Fatalf("the JSON report: %v\n%s", err, jout.String())
	}

	p, out = humanPrinter()
	if _, err := RunFix(t.Context(), FixOptions{Paths: []string{"b"}, To: fix.TargetV8, Check: true, Printer: p}); err != nil {
		t.Fatalf("--check after: %v\n%s", err, out.String())
	}
}

// One refused file writes nothing anywhere: the tree is never left
// half-rewritten.
func TestFixToV8WritesNothingWhenAFileIsRefused(t *testing.T) {
	inTempWorkspace(t)
	main, _ := writeV7Bundle(t)
	broken := clifixture.WriteBot(t, "b/other.bot", "agent :\n  model\n")
	p, out := humanPrinter()
	res, err := RunFix(t.Context(), FixOptions{Paths: []string{main, broken}, To: fix.TargetV8, Printer: p})
	if !errors.Is(err, ErrFixRefused) || len(res.Refused) != 1 {
		t.Fatalf("fix --to v8: %v %+v\n%s", err, res, out.String())
	}
	if got, _ := os.ReadFile(main); string(got) != v7BundleBot {
		t.Fatal("a file was written beside a refused one")
	}
	if _, err := os.Stat(filepath.Join("b", "presets")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a preset was written beside a refused file: %v", err)
	}
}

// Without --to the command is the one it was: the new flags are refused
// rather than ignored, and a target this build does not know is refused.
func TestFixWithoutToKeepsItsBehaviour(t *testing.T) {
	inTempWorkspace(t)
	path := clifixture.WriteBot(t, "q.bot", quotedRefBot)
	for _, opts := range []FixOptions{{Check: true}, {StrictPrompts: true}, {ShowPrompts: true}, {Floor: "7.0.0"}} {
		opts.Paths = []string{path}
		if _, err := RunFix(t.Context(), opts); err == nil || !strings.Contains(err.Error(), "go with --to v8") {
			t.Errorf("%+v: %v, want the flag refused without --to", opts, err)
		}
	}
	if _, err := RunFix(t.Context(), FixOptions{Paths: []string{path}, To: "v9"}); !errors.Is(err, fix.ErrUnknownTarget) {
		t.Errorf("--to v9: %v, want ErrUnknownTarget", err)
	}
	if got, _ := os.ReadFile(path); string(got) != quotedRefBot {
		t.Fatal("a refused run wrote the file")
	}
}

// A write that fails part way never takes a preset out of the bot before
// its file is written: with presets/ read-only the run fails, and the bot
// still carries its block.
func TestFixToV8WriteFailureKeepsThePresetsInTheBot(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes into a read-only directory")
	}
	inTempWorkspace(t)
	main, _ := writeV7Bundle(t)
	presets := filepath.Join("b", "presets")
	if err := os.Mkdir(presets, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(presets, 0o755); err != nil {
			t.Errorf("restore presets/ permissions: %v", err)
		}
	})
	p, out := humanPrinter()
	if _, err := RunFix(t.Context(), FixOptions{Paths: []string{"b"}, To: fix.TargetV8, Printer: p}); err == nil || !strings.Contains(err.Error(), "staging.md") {
		t.Fatalf("fix --to v8 into a read-only presets/: %v, want the preset write to fail\n%s", err, out.String())
	}
	if got, _ := os.ReadFile(main); string(got) != v7BundleBot {
		t.Fatalf("the bot was rewritten though its preset file was not written:\n%s", got)
	}
}

// A file named twice, under two spellings, is planned and written once:
// the run does not trip over its own first write.
func TestFixToV8PlansAFileNamedTwiceOnce(t *testing.T) {
	inTempWorkspace(t)
	main, _ := writeV7Bundle(t)
	abs, err := filepath.Abs(main)
	if err != nil {
		t.Fatal(err)
	}
	p, out := humanPrinter()
	res, err := RunFix(t.Context(), FixOptions{Paths: []string{"b", "./" + main, abs}, To: fix.TargetV8, Printer: p})
	if err != nil {
		t.Fatalf("fix --to v8 b ./b/main.bot <abs>: %v\n%s", err, out.String())
	}
	if len(res.Targets) != 1 || !res.Targets[0].Written {
		t.Fatalf("targets: %+v", res.Targets)
	}
	if got, _ := os.ReadFile(main); strings.Contains(string(got), "presets:") {
		t.Fatalf("the bot was not rewritten:\n%s", got)
	}
	if _, err := os.Stat(filepath.Join("b", "presets", "staging.md")); err != nil {
		t.Fatalf("the preset file: %v", err)
	}
}

// Two bundles that read one main.bot — c/main.bot a symlink to
// b/main.bot — are two units: named both, each is planned, and neither
// bundle loses a preset, whatever the run's exit. A preset is kept when
// the main.bot the bundle reads still carries the block or the bundle's
// own presets/ carries its file.
func TestFixToV8KeepsThePresetsOfTwoBundlesSharingAMain(t *testing.T) {
	inTempWorkspace(t)
	main, _ := writeV7Bundle(t)
	clifixture.WriteBot(t, "c/manifest.yaml", v7BundleManifest)
	shared := filepath.Join("c", "main.bot")
	if err := os.Symlink(filepath.Join("..", "b", "main.bot"), shared); err != nil {
		t.Fatal(err)
	}
	p, out := humanPrinter()
	_, runErr := RunFix(t.Context(), FixOptions{Paths: []string{main, shared}, To: fix.TargetV8, Printer: p})
	for _, dir := range []string{"b", "c"} {
		bot, err := os.ReadFile(filepath.Join(dir, "main.bot"))
		if err != nil {
			t.Fatal(err)
		}
		_, statErr := os.Stat(filepath.Join(dir, "presets", "staging.md"))
		if !strings.Contains(string(bot), "presets:") && statErr != nil {
			t.Fatalf("bundle %s lost the preset \"staging\": its main.bot carries no block and %s (run: %v)\n%s", dir, statErr, runErr, out.String())
		}
	}
}

// stopBeforeTheBot writes a v7 bundle whose run stops between its preset
// file and its bot: presets/ is writable, the bundle directory — where the
// bot's authoring lock and atomic write go — is not. Its manifest carries
// no compat:, so no side file is written in the bundle directory itself.
// The directory is made writable again before the temp dir is removed.
func stopBeforeTheBot(t *testing.T) (main, staging string) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root writes into a read-only directory")
	}
	main = clifixture.WriteBot(t, "b/main.bot", v7BundleBot)
	clifixture.WriteBot(t, "b/manifest.yaml", "name: v7-bundle\nschema_version: 1\n")
	if err := os.Mkdir(filepath.Join("b", "presets"), 0o755); err != nil {
		t.Fatal(err)
	}
	dir, err := filepath.Abs("b")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(dir, 0o755); err != nil {
			t.Errorf("restore %s permissions: %v", dir, err)
		}
	})
	return main, filepath.Join("b", "presets", "staging.md")
}

// A run that stops after its preset file is written says so: the report
// names the file written, then the error; and it never calls the bot
// fixed, since the bot was not written.
func TestFixToV8StoppedRunNamesWhatItWrote(t *testing.T) {
	inTempWorkspace(t)
	main, staging := stopBeforeTheBot(t)
	p, out := humanPrinter()
	res, err := RunFix(t.Context(), FixOptions{Paths: []string{"b"}, To: fix.TargetV8, Printer: p})
	if err == nil || !strings.Contains(err.Error(), main) {
		t.Fatalf("fix --to v8 with the bundle directory read-only: %v, want the bot write to fail\n%s", err, out.String())
	}
	if _, statErr := os.Stat(staging); statErr != nil {
		t.Fatalf("the preset file was not written, the run did not stop where the test means: %v", statErr)
	}
	if !strings.Contains(out.String(), "wrote "+staging) {
		t.Fatalf("the report does not name the preset file the run wrote:\n%s", out.String())
	}
	if strings.Contains(out.String(), "fixed "+main) {
		t.Fatalf("the report calls the bot fixed, which was not written:\n%s", out.String())
	}
	if len(res.Targets) != 1 || res.Targets[0].Written {
		t.Fatalf("targets: %+v", res.Targets)
	}
}

// A rerun finishes what a stopped run began: a presets/<name>.md that
// carries exactly what the move writes is the preset moved already, so the
// block goes and the file is left as it is.
func TestFixToV8RerunFinishesAStoppedRun(t *testing.T) {
	inTempWorkspace(t)
	main, staging := stopBeforeTheBot(t)
	if _, err := RunFix(t.Context(), FixOptions{Paths: []string{"b"}, To: fix.TargetV8}); err == nil {
		t.Fatal("fix --to v8 with the bundle directory read-only succeeded")
	}
	written, err := os.ReadFile(staging)
	if err != nil {
		t.Fatalf("the preset file was not written, the run did not stop where the test means: %v", err)
	}
	if err := os.Chmod("b", 0o755); err != nil {
		t.Fatal(err)
	}
	p, out := humanPrinter()
	res, err := RunFix(t.Context(), FixOptions{Paths: []string{"b"}, To: fix.TargetV8, Printer: p})
	if err != nil {
		t.Fatalf("the rerun: %v\n%s", err, out.String())
	}
	if bot := clifixture.MustReadFile(t, main); strings.Contains(string(bot), "presets:") {
		t.Fatalf("the rerun left the block:\n%s\n%s", bot, out.String())
	}
	if again := clifixture.MustReadFile(t, staging); string(again) != string(written) {
		t.Fatalf("the rerun rewrote the preset file:\n%s", again)
	}
	for _, s := range res.SideFiles {
		if s.Path == staging {
			t.Fatalf("the rerun planned the preset file again: %+v", res.SideFiles)
		}
	}
}

// A file named through a symlinked directory and through the directory
// itself is one file: c a symlink to b, `b/main.bot c/main.bot` plans b's
// unit once and the run finishes.
func TestFixToV8PlansAFileNamedThroughADirectorySymlinkOnce(t *testing.T) {
	inTempWorkspace(t)
	main, _ := writeV7Bundle(t)
	if err := os.Symlink("b", "c"); err != nil {
		t.Fatal(err)
	}
	via := filepath.Join("c", "main.bot")
	p, out := humanPrinter()
	res, err := RunFix(t.Context(), FixOptions{Paths: []string{main, via}, To: fix.TargetV8, Printer: p})
	if err != nil {
		t.Fatalf("fix --to v8 b/main.bot c/main.bot (c -> b): %v\n%s", err, out.String())
	}
	if len(res.Targets) != 1 || !res.Targets[0].Written {
		t.Fatalf("targets: %+v", res.Targets)
	}
	if bot := clifixture.MustReadFile(t, main); strings.Contains(string(bot), "presets:") {
		t.Fatalf("the bot was not rewritten:\n%s", bot)
	}
}
