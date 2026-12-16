package floorsalign

import (
	"path/filepath"
	"sort"

	"github.com/iterion-cloud/iterion/pkg/bundle"
)

// WritablePaths lists, relative to root, every file `Run` with Apply can
// rewrite in the tree at root: the declaring file of each pin a cut can
// claim — the symbolic `next`, or a number above the tree's package.json
// version — and each shipped bundle manifest whose `requires.iterion` is
// `next`. A released pin and a numeric manifest floor are never rewritten,
// so their files are not listed. scripts/ci/releaseflow cross-checks the
// tree it derives against this list. floors is nil for bundle.SyntaxFloors;
// only its names are read, each pin's value is the tree's (ResolvePins).
func WritablePaths(root string, floors func() map[string]string) ([]string, error) {
	if floors == nil {
		floors = bundle.SyntaxFloors
	}
	pins, err := ResolvePins(root, registryNames(floors()))
	if err != nil {
		return nil, err
	}
	version, err := packageVersion(root)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	for _, p := range pins {
		if c, ok := bundle.CompareVersions(p.Value, version); p.Value == "next" || (ok && c > 0) {
			seen[filepath.ToSlash(p.File)] = true
		}
	}
	for _, s := range shippedManifests(root) {
		if s.err != nil {
			continue // an unreadable manifest is never rewritten
		}
		if c, err := bundle.ParseEngineConstraint(s.manifest.Requires.Iterion); err == nil && c.Next {
			seen[filepath.ToSlash(s.path)] = true
		}
	}
	paths := make([]string, 0, len(seen))
	for p := range seen {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	return paths, nil
}
