package docsguard

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// The TypeScript SDK in sdks/typescript/ is not published: the npm registry
// answers 404 for `@iterion/sdk`. A page that tells a reader to install it from
// a registry hands them a command that fails, or one that installs whatever a
// third party later publishes under that name. docs/install.md says the SDK is
// source only and builds with `task sdk:ts:build`; this guard keeps every
// published page from putting a registry install of the package back.
//
// The pages read are the root README.md and every page under docs/, apart from
// the trees of dated records (sdkInstallSkipped): an ADR, a bilan, a review or
// a changelog reports what was decided or observed on its date, and a quoted
// command there is not guidance.
//
// What it leaves out, deliberately — a guard that misses is acceptable and one
// that lies is not: the package's own README under sdks/typescript/ is the
// package's source, not a published page, and an install spelled without a
// package manager verb ("add `@iterion/sdk` to your dependencies") is
// invisible to it. The command form is the one the pages carried.
var sdkRegistryInstall = regexp.MustCompile(`(?i)\b(?:npm\s+(?:install|i|add)|pnpm\s+(?:add|install|i)|yarn\s+(?:global\s+)?add|bun\s+(?:add|install|i)|deno\s+(?:add|install))\b[^\n]*?@iterion/sdk(?:[^\w/-]|$)`)

// sdkInstallSkipped are the docs/ trees whose pages are dated records.
var sdkInstallSkipped = []string{"adr", "bot-runs", "changelog", "reviews"}

// sdkRegistryInstalls returns the lines of md, numbered from 1, that install
// `@iterion/sdk` from a package registry.
func sdkRegistryInstalls(md string) []string {
	var out []string
	for i, line := range strings.Split(md, "\n") {
		if sdkRegistryInstall.MatchString(line) {
			out = append(out, strconv.Itoa(i+1)+": "+strings.TrimSpace(line))
		}
	}
	return out
}

func TestNoPublishedPageInstallsTheUnpublishedSDKFromARegistry(t *testing.T) {
	// The matcher must still read every spelling of the instruction it exists
	// to refuse, or every page below is unchecked.
	for _, install := range []string{
		"npm install @iterion/sdk",
		"| 📦 **TypeScript SDK** | Programmatic invocation | `npm install @iterion/sdk` | [sdks/typescript/](sdks/typescript/) |",
		"npm i --save @iterion/sdk@0.1.0",
		"pnpm add @iterion/sdk",
		"yarn add @iterion/sdk",
		"bun add @iterion/sdk",
		"deno add npm:@iterion/sdk",
	} {
		if len(sdkRegistryInstalls(install)) != 1 {
			t.Fatalf("the matcher misses a registry install of the SDK it refuses: %q — every page below is unchecked", install)
		}
	}
	for _, prose := range []string{
		"It is **not published to npm**: no registry serves `@iterion/sdk`, so it exists as source only.",
		"task sdk:ts:build   # emits sdks/typescript/dist/",
		"npm install @iterion/sdk-extra",
		"├── sdks/typescript/         # @iterion/sdk CLI wrapper",
	} {
		if got := sdkRegistryInstalls(prose); len(got) != 0 {
			t.Errorf("the matcher refuses a line that installs nothing from a registry: %q", got)
		}
	}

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

	pages := map[string]string{"README.md": forgeProseSource(t, "README.md")}
	err := filepath.WalkDir(filepath.Join(root, "docs"), func(path string, d os.DirEntry, err error) error {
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
		t.Fatalf("walking docs/: %v", err)
	}
	if _, ok := pages["docs/install.md"]; !ok {
		t.Fatalf("docs/install.md was not read (%d pages read) — the install page moved and the guard is watching the wrong tree", len(pages))
	}

	for name, src := range pages {
		for _, line := range sdkRegistryInstalls(src) {
			t.Errorf("%s:%s\n\tinstalls `@iterion/sdk` from a package registry, which does not serve it: say the SDK is source only and builds with `task sdk:ts:build`, as docs/install.md does", name, line)
		}
	}
}
