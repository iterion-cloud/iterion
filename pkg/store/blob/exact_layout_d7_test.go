package blob

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/storetest"
)

// The S3 half of ADR-181 D7's frozen layout appendix
// (storetest.ExactLayoutAppendix): where a run's artifacts, IR and objects
// live under protocol 0 and under protocol 1, and the -v2 roots a format
// 2 × protocol 0 run would use, which the archive cells name.

func exactLayoutS3Render(key string) string {
	key = strings.ReplaceAll(key, "RUNX", "<run>")
	return strings.ReplaceAll(key, "BIRTHX", "<birth>")
}

// exactLayoutS3Prefix keeps a key's first n segments, with their slash.
func exactLayoutS3Prefix(key string, n int) string {
	parts := strings.SplitN(key, "/", n+1)
	return strings.Join(parts[:n], "/") + "/"
}

// TestExactLayoutAppendixS3 derives every S3 cell of the appendix from the
// key builders: the historical keys, the keys of an incarnation scope, and
// the -v2 roots.
func TestExactLayoutAppendixS3(t *testing.T) {
	t.Parallel()
	cells := storetest.ExactLayoutCells(t, filepath.Join("..", "testdata", "exact-layout-d7.tsv"))
	h := store.RunDataHeader{RunID: "RUNX", BirthID: "BIRTHX", Protocol: store.IncarnationRunData, Format: store.ExactValueFormat}
	b, err := store.CaptureRunDataBinding(h)
	if err != nil {
		t.Fatal(err)
	}
	ctx, err := store.WithRunDataBinding(t.Context(), b)
	if err != nil {
		t.Fatal(err)
	}
	scope, err := store.ResolveIncarnationDataScope(ctx, h)
	if err != nil {
		t.Fatal(err)
	}
	must := func(key string, err error) string {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return key
	}
	check := func(domain, column, got string) {
		t.Helper()
		if want := cells[domain][column]; got != want {
			t.Errorf("%s, %s: the key builders derive %q, the appendix says %q", domain, column, got, want)
		}
	}

	artifact := must(artifactKey("RUNX", "n", 0))
	check("artifacts", "cloud protocol 0", "S3 "+exactLayoutS3Render(exactLayoutS3Prefix(artifact, 2)))
	check("artifacts", "cloud protocol 1", "S3 "+exactLayoutS3Render(exactLayoutS3Prefix(must(scopedRunDataKey(scope, "RUNX", artifact)), 5)))
	exactArtifact := must(artifactKeyForFormat(int(store.ExactValueFormat), "RUNX", "n", 0))
	if root := exactLayoutS3Prefix(exactArtifact, 1); !strings.Contains(cells["artifacts"]["archive (L6-16)"], root) {
		t.Errorf("artifacts: the archive cell %q does not name the format 2 × protocol 0 root %q", cells["artifacts"]["archive (L6-16)"], root)
	}

	ir := must(irBlobKey("RUNX"))
	check("IR", "cloud protocol 0", "S3 "+exactLayoutS3Render(ir))
	check("IR", "cloud protocol 1", "S3 "+exactLayoutS3Render(must(IRBlobKeyForScope(scope, "RUNX"))))

	objects := []string{
		must(attachmentKey("RUNX", "a", "f.txt")),
		must(toolBlobKey("RUNX", "u", "input")),
		must(backendSessionKey("RUNX", "s")),
		must(runFileKey("RUNX", "f.txt")),
	}
	var historical, incarnated, exact []string
	for _, key := range objects {
		historical = append(historical, exactLayoutS3Render(exactLayoutS3Prefix(key, 2)))
		scoped := must(scopedRunDataKey(scope, "RUNX", key))
		incarnated = append(incarnated, strings.TrimPrefix(exactLayoutS3Prefix(scoped, 5), must(scope.BlobPrefix())))
		exact = append(exact, exactLayoutS3Prefix(runObjectKeyForFormat(store.ExactValueFormat, key), 1))
	}
	check("S3 objects", "cloud protocol 0", "S3 "+strings.Join(historical, ", "))
	check("S3 objects", "cloud protocol 1", "S3 "+exactLayoutS3Render(must(scope.BlobPrefix()))+strings.Join(incarnated, ", "))
	if want := strings.Join(exact, ", "); !strings.Contains(cells["S3 objects"]["archive (L6-16)"], want) {
		t.Errorf("S3 objects: the archive cell %q does not name the format 2 × protocol 0 roots %q", cells["S3 objects"]["archive (L6-16)"], want)
	}
}
