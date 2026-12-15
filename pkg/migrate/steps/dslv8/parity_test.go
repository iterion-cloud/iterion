package dslv8_test

import (
	"maps"
	"path/filepath"
	"slices"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/botsource"
	"github.com/iterion-cloud/iterion/pkg/cli"
	"github.com/iterion-cloud/iterion/pkg/dsl/fix"
	"github.com/iterion-cloud/iterion/pkg/dsl/parser"
	"github.com/iterion-cloud/iterion/pkg/internal/appinfo"
	"github.com/iterion-cloud/iterion/pkg/migrate/steps/dslv8"
)

// presetsYMLBot is a profile-2 bot with an in-source preset, in a bundle
// whose manifest.yml carries compat: and a floor already.
const presetsYMLBot = `dsl: 2

vars:
  target: string = "default"

presets:
  quick:
    target: "q.example.com"

schema out:
  ok: bool

tool gen:
  command: "echo"
  output: out

workflow quick:
  worktree: none
  sandbox: none
  entry: gen
  gen -> done
`

// highFloorBot is a profile-1 bot whose manifest declares a floor above
// every one the rewrite would write.
const highFloorBot = `## Profile 1, a floor already above the rewrite's.

schema out:
  ok: bool

tool gen:
  language: python3
  script: "print('{\"ok\": true}')"
  output: out

workflow high:
  worktree: none
  sandbox: none
  entry: gen
  gen -> done
`

// The step rewrites a stored bundle into exactly the files `iterion fix
// --to v8 --floor <the release that reads profile 2> <bundle dir>` leaves
// on disk for the same bundle — every bot of its unit, the preset files,
// the manifest's compat: and floor — on a build with no version and on a
// versioned one: one rewrite, the fixer's, behind both, and one floor,
// what the sources need, whichever build runs it. Where the
// command writes a bundle the server would refuse to accept again (no
// manifest to carry the floor), the step holds the row and writes
// nothing; a bundle the fixer refuses is neither's to write.
func TestTheStepRewritesABundleAsIterionFixToV8Does(t *testing.T) {
	rows := dslv8.Rows()
	rows["presets-yml"] = botsource.BotSource{ID: "row-presets", TenantID: "team-d", Slug: "presets-yml", Version: 1,
		Files: map[string]string{"main.bot": presetsYMLBot, "manifest.yml": "name: presets-yml\nschema_version: 1\ncompat:\n  reserved: true\nrequires:\n  iterion: \">= 3.141.0\"\n"}}
	rows["high-floor"] = botsource.BotSource{ID: "row-high", TenantID: "team-d", Slug: "high-floor", Version: 7,
		Files: map[string]string{"main.bot": highFloorBot, "manifest.yaml": "name: high-floor\nschema_version: 1\nrequires:\n  iterion: \">= 99.0.0\"\n"}}
	want := map[string]string{
		"every": "rewrite", "clean": "unchanged", "loose": "held", "broken": "refused",
		"presets-yml": "rewrite", "high-floor": "rewrite",
	}
	saved := appinfo.Version
	t.Cleanup(func() { appinfo.Version = saved })
	for _, version := range []string{"dev", "v7.99.0"} {
		appinfo.Version = version
		for _, name := range slices.Sorted(maps.Keys(rows)) {
			row := rows[name]
			t.Run(version+"/"+name, func(t *testing.T) {
				t.Setenv("HOME", t.TempDir())
				t.Chdir(t.TempDir())
				dir := filepath.Join(t.TempDir(), row.Slug)
				if err := botsource.Materialize(dir, row.Files); err != nil {
					t.Fatal(err)
				}
				_, cliErr := cli.RunFix(t.Context(), cli.FixOptions{Paths: []string{dir}, To: fix.TargetV8, Floor: parser.ProfileSince[2]})
				onDisk, err := botsource.ReadBundleDir(dir, botsource.StoreReadLimits)
				if err != nil {
					t.Fatal(err)
				}
				files, verdict, err := dslv8.PlanFiles(row)
				if err != nil {
					t.Fatal(err)
				}
				if verdict != want[name] {
					t.Fatalf("the step's verdict is %s, want %s", verdict, want[name])
				}
				switch verdict {
				case "rewrite":
					if cliErr != nil {
						t.Fatalf("iterion fix --to v8 failed where the step rewrites: %v", cliErr)
					}
					if maps.Equal(onDisk, row.Files) {
						t.Fatal("iterion fix --to v8 left the bundle as it was where the step rewrites it")
					}
					sameFiles(t, files, onDisk)
				case "unchanged":
					if cliErr != nil {
						t.Fatalf("iterion fix --to v8 failed where the step finds nothing to rewrite: %v", cliErr)
					}
					sameFiles(t, row.Files, onDisk)
				case "held":
					if cliErr != nil || maps.Equal(onDisk, row.Files) {
						t.Fatalf("the command left the bundle as it was (%v): the held case is one it writes", cliErr)
					}
				case "refused":
					if cliErr == nil {
						t.Fatal("iterion fix --to v8 rewrote a bundle the step refuses")
					}
					sameFiles(t, row.Files, onDisk)
				}
			})
		}
	}
}

func sameFiles(t *testing.T, want, got map[string]string) {
	t.Helper()
	for _, k := range slices.Sorted(maps.Keys(want)) {
		if got[k] != want[k] {
			t.Errorf("%s differs:\n--- step\n%s\n--- iterion fix --to v8\n%s", k, want[k], got[k])
		}
	}
	for _, k := range slices.Sorted(maps.Keys(got)) {
		if _, ok := want[k]; !ok {
			t.Errorf("iterion fix --to v8 writes %s, the step does not", k)
		}
	}
}
