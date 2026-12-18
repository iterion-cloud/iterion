package kubernetes

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/internal/gittest"
)

// A loose object the pod's archive carries comes back only under the id its
// content hashes to: the bytes of another object under that name stay in the
// pod, named in the log, instead of making the host clone answer an object
// id with data git never stored under it.
func TestExportGitState_ALooseObjectIsTakenOnlyUnderItsOwnId(t *testing.T) {
	host, pod, _ := exportStateHost(t)
	writeFile(t, filepath.Join(pod, "extra.txt"), "the run's blob\n")
	oid := strings.TrimSpace(gittest.Run(t, pod, "hash-object", "-w", "extra.txt"))
	body, err := os.ReadFile(filepath.Join(pod, ".git", "objects", oid[:2], oid[2:]))
	if err != nil {
		t.Fatalf("the object written by hash-object: %v", err)
	}
	// Another id: the hash of a content the pod never stores.
	writeFile(t, filepath.Join(pod, "probe.txt"), "never stored\n")
	other := strings.TrimSpace(gittest.Run(t, pod, "hash-object", "probe.txt"))
	if other == oid || len(other) != 40 {
		t.Fatalf("fixture: other object id %q", other)
	}
	fake := filepath.Join(pod, ".git", "objects", other[:2], other[2:])
	if err := os.MkdirAll(filepath.Dir(fake), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fake, body, 0o444); err != nil {
		t.Fatal(err)
	}

	run, log := exportLoggedRun(host)
	if _, err := run.extractExport(bytes.NewReader(exportTreeArchive(t, pod)), host); err != nil {
		t.Fatalf("extract: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(host, ".git", "objects", oid[:2], oid[2:])); err != nil {
		t.Errorf("the object under its own id was not taken back: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(host, ".git", "objects", other[:2], other[2:])); err == nil {
		t.Errorf("a loose object whose content is not the hash of its name reached the host clone")
	}
	if !strings.Contains(log.String(), "loose object") || !strings.Contains(log.String(), other[:12]) {
		t.Errorf("the export did not name the skipped object in its log: %s", log.String())
	}
}
