package catalogclaims

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/internal/sweepwalk"
)

// Every site the catalogue ships that stages the whole tree — a
// deterministic commit command, an instruction an agent copies, a skill the
// prompt names as the authority, the DSL cheatsheet's example, the doctrine
// page for bot authors — carries the exclusion, so the next `git add -A`
// written from the pattern cannot lose it silently. The class is DISCOVERED
// by walking every .bot and .md under bots/ plus the authoring doctrine: a
// new bot, skill or example that stages everything without the exclusion
// fails here without anyone having to enumerate it.
func TestWholeTreeStagingExcludesTheScaffold(t *testing.T) {
	root := sweepwalk.ModuleRoot(t)
	// Every file is named relative to the module root, as the exemptions
	// below are keyed.
	var files []string
	err := filepath.WalkDir(filepath.Join(root, "bots"), func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		if strings.HasSuffix(path, ".bot") || strings.HasSuffix(path, ".md") {
			rel, relErr := filepath.Rel(root, path)
			if relErr != nil {
				return relErr
			}
			files = append(files, rel)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	files = append(files, "docs/agents/bots/bot-authoring.md", "docs/agents/bots/convergence.md", "docs/workflow_authoring_pitfalls.md")
	// A site that FORBIDS the practice is not a site of it.
	exempt := map[string]string{
		"bots/product-docs/main.bot":                     "never `git add -A`",
		"bots/whats-next/skills/iterion-dsl-quickref.md": "never `git add -N .`",
	}
	sites := 0
	for _, rel := range files {
		src, err := os.ReadFile(filepath.Join(root, rel))
		if err != nil {
			t.Fatalf("read %s: %v", rel, err)
		}
		for n, line := range strings.Split(string(src), "\n") {
			found, unsafe := stagingOnLine(line, exempt[filepath.ToSlash(rel)])
			if found {
				sites++
			}
			for _, cmd := range unsafe {
				t.Errorf("%s:%d: %s stages the whole tree without excluding the scaffold: %s", rel, n+1, cmd, strings.TrimSpace(line))
			}
		}
	}
	// The class this test was written for: nine deterministic or copied
	// commands and instructions in the bots, five skills, two cheatsheet
	// examples, two doctrine sentences. Fewer means the walk lost a file.
	if sites < 20 {
		t.Errorf("only %d whole-tree staging sites found — the walk no longer covers the class", sites)
	}
}

// `git add -A`, `git -C <dir> add -A`, `git add -N` (intent-to-add: a
// marked scaffold keeps `git diff --exit-code` red), `git clean -fd`
// (which would delete the mirror outright), in shell or as a subprocess
// list: any whole-tree staging, marking or cleaning, wherever the
// repository is named; the pathspec anchors the tree at the repository
// root so a copy run from a subdirectory covers everything.
// A clean stays scoped to the workspace as a bare `git clean` is (`-- .`,
// the mirror excluded relative to it); staging and marking are repo-wide
// as a bare `git add -A` is (`':/'`, the root mirror excluded).
// A whole-tree checkout (`checkout -- .`, the revert of every tracked
// file) spares the engine's tree the same way: the settings hooks it
// injects and the operator's own tracked files under .claude/ survive.
const (
	// A backtick ends an inline example, a final quote ends a command: string.
	shellWordEnd = `(?:[\s;&|<>)\x60]|"\s*(?:#|\x60|$)|$)`
	listClean    = `["']clean["']\s*,\s*["']-fd["']`
	listPath     = `["']--["']\s*,\s*["']\.["']`
	listCheckout = `["']checkout["']\s*,\s*` + listPath
)

var stagingCommand = regexp.MustCompile(`\badd\s+-(?:[AN]|-all)\b|\bclean\s+-fd\b|` +
	listClean + `|` + listCheckout + `|\bcheckout\s+--\s+\.` + shellWordEnd)

// Excluding a single file under .claude leaves the rest of the tree exposed.
// Check the end of the argument as well as the start of the command.
var stagingWithExclusion = regexp.MustCompile(`^(?:` +
	`add\s+-(?:[AN]|-all)\s+--\s+':/'\s+(?:':\(exclude,top\)\.claude'|\{\{run\.tree_noise\}\}|\$ITERION_TREE_NOISE)` + shellWordEnd + `|` +
	`(?:clean\s+-fd\s+--|checkout\s+--)\s+\.\s+':\(exclude\)\.claude'` + shellWordEnd + `|` +
	`(?:` + listClean + `\s*,\s*` + listPath + `|` + listCheckout + `)\s*,\s*["']:\(exclude\)\.claude["']\s*(?:[,)\]]|$))`)

func stagingOnLine(line, forbiddenExample string) (found bool, unsafe []string) {
	if strings.HasPrefix(strings.TrimSpace(line), "#") {
		return false, nil // prose inside a script or a comment
	}
	if forbiddenExample != "" {
		line = strings.ReplaceAll(line, forbiddenExample, " ")
	}
	// The exclusion must start with this very command. An earlier or later
	// example on the same line cannot vouch for it (#3839).
	for _, loc := range stagingCommand.FindAllStringIndex(line, -1) {
		found = true
		if !stagingWithExclusion.MatchString(line[loc[0]:]) {
			unsafe = append(unsafe, line[loc[0]:loc[1]])
		}
	}
	return found, unsafe
}

func TestEachStagingCommandNeedsItsOwnExclusion(t *testing.T) {
	const forbidden = "never `git add -A`"
	for _, tc := range []struct {
		line string
		want int
	}{
		{"add -N -- ':/' $ITERION_TREE_NOISE`, or `git add -A` before each", 1},
		{"git add --all && git add -N -- ':/' {{run.tree_noise}}", 1},
		{"git add --all -- ':/' $ITERION_TREE_NOISE && git add -N -- ':/' {{run.tree_noise}}", 0},
		{"git checkout -- .; git clean -fd -- . ':(exclude).claude'", 1},
		{"git clean -fd && git add -A", 2},
		{"`command: \"git add -A -- ':/' $ITERION_TREE_NOISE\"`", 0},
		{"`command: \"git add -A -- ':/' $ITERION_TREE_NOISE && git checkout -- .\"`", 1},
		{`command: "git add -A -- ':/' $ITERION_TREE_NOISE"`, 0},
		{`command: "git checkout -- . ':(exclude).claude'"`, 0},
		{`git add -A -- ':/' ':(exclude,top).claude'"/settings.json"`, 1},
		{`git('checkout', '--', '.', ':(exclude).claude');git('checkout','--','.')`, 1},
		{`git('clean',  '-fd');git("clean","-fd","--",".",":(exclude).claude")`, 1},
		{"git add -A -- ':/' $ITERION_TREE_NOISE && git add  -A", 1},
		{"git add\t--all -- ':/' $ITERION_TREE_NOISE && git add\t-N", 1},
		{"git checkout  -- . ':(exclude).claude' && git clean\t-fd", 1},
		{"git add -A -- ':/' ':(exclude,top).claude'; git add -A -- ':/' ':(exclude,top).claude'/settings.json", 1},
		{"git add -N -- ':/' $ITERION_TREE_NOISE/subdir", 1},
		{"git checkout -- . ':(exclude).claude'/settings.json", 1},
		{"git clean -fd -- . ':(exclude).claude' && git add -A -- ':/' $ITERION_TREE_NOISE", 0},
		{"['git', 'clean', '-fd', '--', '.', ':(exclude).claude' + '/settings.json']", 1},
		{"['git', 'checkout', '--', '.', ':(exclude).claude']", 0},
		{forbidden + ", then `git add -A`", 1},
	} {
		found, unsafe := stagingOnLine(tc.line, forbidden)
		if !found || len(unsafe) != tc.want {
			t.Errorf("%q: found=%v, unexcluded=%q, want %d unexcluded", tc.line, found, unsafe, tc.want)
		}
	}
}
