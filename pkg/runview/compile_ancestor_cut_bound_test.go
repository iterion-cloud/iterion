//go:build unix

package runview

import (
	"testing"

	"github.com/iterion-cloud/iterion/pkg/dsl/unit"
)

// TestCutWalkDirIsBounded: the cut rewrites names under the directory the
// walk met its error at, and nothing else — never at the filesystem root,
// never a name that merely shares the directory's spelling as a prefix or
// as an inner segment, never an unrelated absolute path such as a tool's.
func TestCutWalkDirIsBounded(t *testing.T) {
	const own = "/srv/bots/x/workflows"
	for _, row := range []struct {
		name, dir, in, want string
	}{
		{"a file under the ancestor", "/srv/bots/x", "read /srv/bots/x/manifest.yaml: input/output error", "read ../manifest.yaml: input/output error"},
		{"the ancestor itself, bare", "/srv/bots/x", "bundle: stat /srv/bots/x: no such file or directory", "bundle: stat ..: no such file or directory"},
		{"the ancestor itself, quoted", "/srv/bots/x", `bundle "/srv/bots/x" does not open`, `bundle ".." does not open`},
		{"two levels up", "/srv/bots", "stat /srv/bots/manifest.yaml: x", "stat ../../manifest.yaml: x"},
		{"the launched file's own directory", own, "stat /srv/bots/x/workflows/main.bot: x", "stat main.bot: x"},
		{"a sibling sharing the prefix", "/srv/bots/x", "stat /srv/bots/x2/manifest.yaml: x", "stat /srv/bots/x2/manifest.yaml: x"},
		{"the spelling inside another path", "/srv/bots/x", "stat /mnt/srv/bots/x/manifest.yaml: x", "stat /mnt/srv/bots/x/manifest.yaml: x"},
		{"the spelling repeated inside another path", "/srv/bots/x", "tool /home/srv/bots/x/srv/bots/x/f failed", "tool /home/srv/bots/x/srv/bots/x/f failed"},
		{"the spelling repeated at another path's end", "/srv/bots/x", "tool /opt/srv/bots/x/srv/bots/x failed", "tool /opt/srv/bots/x/srv/bots/x failed"},
		{"a file under the ancestor repeating its spelling", "/srv/bots/x", "stat /srv/bots/x/srv/bots/x/f: x", "stat ../srv/bots/x/f: x"},
		{"an unrelated tool path", "/srv/bots/x", "exec /usr/bin/git: not found", "exec /usr/bin/git: not found"},
		{"the filesystem root", "/", "stat /srv/bots/x/manifest.yaml: x", "stat /srv/bots/x/manifest.yaml: x"},
		{"the filesystem root, bare", "/", "stat /: permission denied", "stat /: permission denied"},
		{"no directory", "", "stat /srv/bots/x/manifest.yaml: x", "stat /srv/bots/x/manifest.yaml: x"},
		{"a directory that is no ancestor", "/opt/other", "stat /opt/other/manifest.yaml: x", "stat /opt/other/manifest.yaml: x"},
	} {
		t.Run(row.name, func(t *testing.T) {
			if got := unit.RelTextRoots(row.in, walkTextRoot(own, row.dir)); got != row.want {
				t.Errorf("cut from %q at %q in %q = %q, want %q", own, row.dir, row.in, got, row.want)
			}
		})
	}
}
