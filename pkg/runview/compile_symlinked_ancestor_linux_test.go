//go:build linux

package runview

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/store"
)

// A bundle reached through a symlinked ancestor — a server whose data dir
// is mounted through a link, macOS /var -> /private/var — opens the way it
// does through its real path: an export that is a link staying inside the
// bundle is accepted, and one that leaves it is refused, whichever
// spelling the launch holds (#4295).
func TestCompileForLaunchUnderASymlinkedAncestorKeepsAnInBundleExportLink(t *testing.T) {
	for _, row := range []struct {
		name string
		link string // the target of <bundle>/l.bot, the export
		// refused is the words of the refusal; "" when the launch compiles.
		refused string
	}{
		{name: "an export link inside the bundle", link: "workflows/child.bot"},
		{name: "an export link leaving the bundle", link: "../../outside.bot", refused: "symlink escaping root"},
	} {
		for _, through := range []string{"srv", "real-data"} {
			t.Run(row.name+" through "+through, func(t *testing.T) {
				root := t.TempDir()
				realDir := filepath.Join(root, "real-data", "bots", "x")
				writeFile(t, realDir, "main.bot", "workflow x:\n  entry: done\n")
				writeFile(t, realDir, "workflows/child.bot", "workflow child:\n  entry: done\n")
				writeFile(t, realDir, "manifest.yaml", linkExportManifest)
				writeFile(t, filepath.Join(root, "real-data"), "outside.bot", "workflow outside:\n  entry: done\n")
				symlinkIn(t, realDir, "l.bot", row.link)
				symlinkIn(t, root, "srv", "real-data")
				dir := filepath.Join(root, through, "bots", "x")
				_, _, _, err := compileForLaunch(filepath.Join(dir, "main.bot"), "", "", "", "", store.RunTrustDefault)
				if row.refused == "" {
					if err != nil {
						t.Fatalf("the launch refused a bundle whose export link stays inside it: %v", err)
					}
					return
				}
				if err == nil || !strings.Contains(err.Error(), row.refused) {
					t.Fatalf("the launch = %v, want the export link leaving the bundle refused (%q)", err, row.refused)
				}
				if strings.Contains(err.Error(), root) {
					t.Errorf("the refusal names the server's absolute path %s: %v", root, err)
				}
			})
		}
	}
}
