package main

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// catalogueSync is the script that populates the dispatcher catalogue. It
// copies the bots its `bots=(…)` array names through a variable ("bots/$bot"),
// which legsteps' scanner cannot read.
const catalogueSync = "scripts/ci/dispatch-bots-sync.sh"

var catalogueBots = regexp.MustCompile(`(?m)^bots=\(([^)]*)\)$`)

// TestTheCatalogueLegsDeclareEveryBotTheSyncCopies holds, both ways, the
// `bots/<bot>/**` paths of every leg whose job runs the catalogue sync to the
// array the sync copies: a bot added to the script and not declared would
// leave a change to it selecting no leg that copies it, and a declared bot the
// script no longer copies is a dead path.
func TestTheCatalogueLegsDeclareEveryBotTheSyncCopies(t *testing.T) {
	root := repoRoot(t)
	script, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(catalogueSync)))
	if err != nil {
		t.Fatal(err)
	}
	m := catalogueBots.FindSubmatch(script)
	if m == nil {
		t.Fatalf("%s has no `bots=(…)` line: the array moved, and this test reads nothing", catalogueSync)
	}
	bots := strings.Fields(string(m[1]))
	if len(bots) < 5 {
		t.Fatalf("%s copies %d bots (%v): the reading has gone blind", catalogueSync, len(bots), bots)
	}
	want := make([]string, 0, len(bots))
	for _, b := range bots {
		want = append(want, "bots/"+b+"/**")
	}

	var syncing []string
	for name, job := range readWorkflow(t, root).Jobs {
		for _, step := range job.Steps {
			if strings.TrimSpace(step.Run) == "bash "+catalogueSync {
				syncing = append(syncing, name)
				break
			}
		}
	}
	slices.Sort(syncing)
	if len(syncing) < 2 {
		t.Fatalf("jobs running `bash %s`: %v — test-unit and race-shard both run it, or the reading went blind", catalogueSync, syncing)
	}

	in, err := loadInputs(filepath.Join(root, filepath.FromSlash(inputsFile)))
	if err != nil {
		t.Fatal(err)
	}
	botDir := regexp.MustCompile(`^bots/[^/*]+/\*\*$`)
	for _, name := range syncing {
		l, ok := in.Legs[name]
		if !ok {
			t.Errorf("job %q runs the catalogue sync and %s has no leg for it", name, inputsFile)
			continue
		}
		for _, w := range want {
			if !slices.Contains(l.Paths, w) {
				t.Errorf("leg %q runs %s, which copies %s, and its `paths:` omit %q", name, catalogueSync, strings.TrimSuffix(w, "/**"), w)
			}
		}
		for _, p := range l.Paths {
			if botDir.MatchString(p) && !slices.Contains(want, p) {
				t.Errorf("leg %q declares %q, a bot %s does not copy: drop the dead path", name, p, catalogueSync)
			}
		}
	}
}
