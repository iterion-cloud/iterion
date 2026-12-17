package docsguard

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// The TypeScript SDK in sdks/typescript/ is not published: the npm registry
// answers 404 for `@iterion/sdk`. A page that tells a reader to fetch it from
// a registry hands them a command that fails, or one that installs whatever a
// third party later publishes under that name. docs/install.md says the SDK is
// source only and builds with `task sdk:ts:build`; this guard keeps the pages
// below from putting a registry fetch of the package back.
//
// The pages read are the root README.md and SKILL.md, and every .md file under
// docs/ and skills/ (SKILL.md and skills/ hold the agent skills the README
// offers to install), apart from the trees of dated records (sdkInstallSkipped): an ADR, a bilan, a review or
// a changelog reports what was decided or observed on its date, and a quoted
// command there is not guidance. The other Markdown of the repository is not
// read: the root's other pages (SKILL-run-and-refine.md, AGENTS.md,
// CHANGELOG.md, ...), and the READMEs and pages under bots/, charts/,
// examples/, studio/, pi-extension/, connectors/, contrib/, e2e/ and pkg/; nor
// is the package's own README under sdks/typescript/, which is its source.
// Every page read falls under a read that `internal/docsguard` declares in
// scripts/ci/affected/inputs.yaml; a wider walk declares its trees there.
//
// The forms refused: a package manager (npm, pnpm, yarn, bun, deno) followed
// by option tokens and an install or run verb (install, i, add, dlx, exec, x,
// `yarn global add`); the runners npx, pnpx and bunx; the `npm:` specifier
// Deno and Bun fetch from the registry; the esm.sh, unpkg, jsDelivr and
// Skypack CDN paths; and a package.json dependency whose value is a registry
// version range. A command continued with a trailing backslash is read as one
// line.
//
// What it leaves out, deliberately — a guard that misses is acceptable and one
// that lies is not: an install spelled without a package manager verb ("add
// `@iterion/sdk` to your dependencies") is invisible to it, and so is a
// dependency on a `file:`, `link:` or `workspace:` path, which reads the
// checkout rather than a registry. The matcher does not read negation: a line
// that warns "do not run npm install @iterion/sdk" is refused like the command
// itself; a page states that the package is unpublished without spelling the
// command, as docs/install.md does.
var sdkRegistryInstall = regexp.MustCompile(`(?i)(?:` +
	// A package manager, its option tokens (`--filter app`, `-C app`, `-g`,
	// `--save`), then the verb.
	`\b(?:npm|pnpm|yarn|bun|deno)\b(?:\s+-{1,2}[\w-]+(?:[= ][^\s-]\S*)?)*\s+(?:global\s+)?(?:install|i|add|dlx|exec|x)\b[^\n]*?@iterion/sdk` +
	`|\b(?:npx|pnpx|bunx)\b[^\n]*?@iterion/sdk` +
	`|\bnpm:@iterion/sdk` +
	`|(?:esm\.sh|unpkg\.com|cdn\.jsdelivr\.net/npm|cdn\.skypack\.dev)/(?:v\d+/)?@iterion/sdk` +
	`)(?:[^\w/-]|$)` +
	// A package.json dependency on a registry version range.
	`|"@iterion/sdk"\s*:\s*"(?:[\^~<>=*]|v?\d|latest|next)`)

// sdkInstallRootPages are the pages read at the repository root, and
// sdkInstallTrees the directories walked for .md files.
var (
	sdkInstallRootPages = []string{"README.md", "SKILL.md"}
	sdkInstallTrees     = []string{"docs", "skills"}
)

// sdkInstallSkipped are the docs/ trees whose pages are dated records.
var sdkInstallSkipped = []string{"adr", "bot-runs", "changelog", "reviews"}

// sdkRegistryInstalls returns the lines of md, numbered from 1, that fetch
// `@iterion/sdk` from a package registry. A line ending in a backslash is
// joined with the lines it continues, and reported at its first line.
func sdkRegistryInstalls(md string) []string {
	var out []string
	lines := strings.Split(md, "\n")
	for i := 0; i < len(lines); i++ {
		start, logical := i, lines[i]
		for strings.HasSuffix(strings.TrimRight(logical, " \t"), `\`) && i+1 < len(lines) {
			i++
			logical = strings.TrimSuffix(strings.TrimRight(logical, " \t"), `\`) + " " + lines[i]
		}
		if sdkRegistryInstall.MatchString(logical) {
			out = append(out, strconv.Itoa(start+1)+": "+strings.TrimSpace(logical))
		}
	}
	return out
}

// sdkInstallPages reads the pages the guard checks under root, keyed by their
// slash-separated path relative to root.
func sdkInstallPages(root string) (map[string]string, error) {
	pages := map[string]string{}
	for _, name := range sdkInstallRootPages {
		raw, err := os.ReadFile(filepath.Join(root, name))
		if err != nil {
			return nil, err
		}
		pages[name] = string(raw)
	}
	for _, tree := range sdkInstallTrees {
		err := filepath.WalkDir(filepath.Join(root, tree), func(path string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				for _, skipped := range sdkInstallSkipped {
					if path == filepath.Join(root, "docs", skipped) {
						return filepath.SkipDir
					}
				}
				return nil
			}
			if !strings.HasSuffix(path, ".md") {
				return nil
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			pages[filepath.ToSlash(rel)] = string(raw)
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return pages, nil
}

func TestTheSDKInstallMatcherReadsEveryRegistrySpelling(t *testing.T) {
	// The matcher must still read every spelling of the instruction it exists
	// to refuse, or every page is unchecked.
	for _, install := range []string{
		"npm install @iterion/sdk",
		"| 📦 **TypeScript SDK** | Programmatic invocation | `npm install @iterion/sdk` | [sdks/typescript/](sdks/typescript/) |",
		"npm i --save @iterion/sdk@0.1.0",
		"pnpm add @iterion/sdk",
		"yarn add @iterion/sdk",
		"yarn global add @iterion/sdk",
		"bun add @iterion/sdk",
		"deno add npm:@iterion/sdk",
		"pnpm --filter my-app add @iterion/sdk",
		"pnpm -C my-app add @iterion/sdk",
		"npm -g i @iterion/sdk",
		"npm --save install @iterion/sdk",
		"npm --prefix=./app install @iterion/sdk",
		"npx @iterion/sdk run demo.bot",
		"pnpm dlx @iterion/sdk",
		"bunx @iterion/sdk",
		"npm exec @iterion/sdk",
		`import { IterionClient } from "npm:@iterion/sdk";`,
		`import { IterionClient } from "https://esm.sh/@iterion/sdk";`,
		`import { IterionClient } from "https://esm.sh/v135/@iterion/sdk@0.1.0";`,
		`<script type="module" src="https://cdn.jsdelivr.net/npm/@iterion/sdk"></script>`,
		`{ "dependencies": { "@iterion/sdk": "^0.1.0" } }`,
		`    "@iterion/sdk": "0.1.0",`,
		`    "@iterion/sdk": "latest"`,
	} {
		if got := sdkRegistryInstalls(install); len(got) != 1 {
			t.Fatalf("the matcher misses a registry fetch of the SDK it refuses (%d matches): %q — every page is unchecked", len(got), install)
		}
	}
	if got := sdkRegistryInstalls("intro\nnpm install \\\n  --save \\\n  @iterion/sdk\nafter"); len(got) != 1 || !strings.HasPrefix(got[0], "2: ") {
		t.Fatalf("the matcher misses a backslash-continued install, or reports it at the wrong line: %q", got)
	}
	for _, prose := range []string{
		"It is **not published to npm**: no registry serves `@iterion/sdk`, so it exists as source only.",
		"task sdk:ts:build   # emits sdks/typescript/dist/",
		"npm install @iterion/sdk-extra",
		"├── sdks/typescript/         # @iterion/sdk CLI wrapper",
		`  "name": "@iterion/sdk",`,
		`    "@iterion/sdk": "file:../sdks/typescript"`,
		`    "@iterion/sdk": "workspace:*"`,
		"npm install \\\n  @iterion/sdk-extra",
		"npm ci\n\nThe SDK `@iterion/sdk` builds from source.",
	} {
		if got := sdkRegistryInstalls(prose); len(got) != 0 {
			t.Errorf("the matcher refuses a line that fetches nothing from a registry: %q", got)
		}
	}
}

func TestTheSDKInstallGuardReadsTheTreesItNames(t *testing.T) {
	root := t.TempDir()
	install := "```bash\nnpm install @iterion/sdk\n```\n"
	read := []string{
		"README.md",
		"SKILL.md",
		"skills/demo/SKILL.md",
		"skills/demo/references/usage.md",
		"docs/install.md",
		"docs/agents/workflow/page.md",
	}
	skipped := []string{
		"docs/adr/001-x.md",
		"docs/bot-runs/run.md",
		"docs/changelog/v7.md",
		"docs/reviews/r.md",
		"docs/install.txt",
		"OTHER.md",
		"bots/demo/README.md",
	}
	for _, rel := range append(append([]string{}, read...), skipped...) {
		path := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(install), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	pages, err := sdkInstallPages(root)
	if err != nil {
		t.Fatalf("sdkInstallPages: %v", err)
	}
	var got []string
	for name := range pages {
		got = append(got, name)
	}
	sort.Strings(got)
	want := append([]string{}, read...)
	sort.Strings(want)
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("the guard reads the wrong set of pages:\ngot  %q\nwant %q", got, want)
	}
}

func TestNoPublishedPageInstallsTheUnpublishedSDKFromARegistry(t *testing.T) {
	pkg := forgeProseSource(t, "sdks", "typescript", "package.json")
	if !strings.Contains(pkg, `"name": "@iterion/sdk"`) {
		t.Fatalf("sdks/typescript/package.json no longer names the package `@iterion/sdk` — the name this guard refuses is fiction; move the guard with the package")
	}

	root := filepath.Join("..", "..")
	for _, skipped := range sdkInstallSkipped {
		dir := filepath.Join(root, "docs", skipped)
		if info, err := os.Stat(dir); err != nil || !info.IsDir() {
			t.Fatalf("docs/%s/ is not a directory (%v) — this guard excludes it as a tree of dated records; drop the exclusion rather than leave it fictional", skipped, err)
		}
	}

	pages, err := sdkInstallPages(root)
	if err != nil {
		t.Fatalf("reading the repository's pages: %v", err)
	}
	for _, want := range []string{"README.md", "SKILL.md", "docs/install.md"} {
		if _, ok := pages[want]; !ok {
			t.Fatalf("%s was not read (%d pages read) — a page moved and the guard is watching the wrong tree", want, len(pages))
		}
	}

	for name, src := range pages {
		for _, line := range sdkRegistryInstalls(src) {
			t.Errorf("%s:%s\n\tfetches `@iterion/sdk` from a package registry, which does not serve it: say the SDK is source only and builds with `task sdk:ts:build`, as docs/install.md does", name, line)
		}
	}
}
