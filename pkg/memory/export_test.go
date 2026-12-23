package memory

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/knowledge"
)

func TestExportImportRoundTrip(t *testing.T) {
	t.Setenv("ITERION_HOME", t.TempDir())
	s := DefaultFSStore()
	ctx := context.Background()
	src := botRef("notes")

	if _, err := s.WriteDocument(ctx, src, knowledge.DocumentInput{Path: "a.md", Content: []byte("# A\nbody")}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.WriteDocument(ctx, src, knowledge.DocumentInput{Path: "sub/b.md", Content: []byte("---\ntitle: B\n---\nb")}); err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	m, err := knowledge.ExportSpace(ctx, s, src, &buf)
	if err != nil {
		t.Fatalf("export: %v", err)
	}
	if m.DocCount != 2 || m.Format != knowledge.ExportFormat {
		t.Fatalf("manifest: %+v", m)
	}

	// Import into a different (fresh) space.
	dst := LegacyBotRef("/tmp/other-project", "notes")
	sum, err := knowledge.ImportSpace(ctx, s, dst, &buf, knowledge.ImportSkip)
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	if sum.Imported != 2 {
		t.Fatalf("imported=%d want 2", sum.Imported)
	}
	doc, err := s.ReadDocument(ctx, dst, "sub/b.md")
	if err != nil || string(doc.Content) != "---\ntitle: B\n---\nb" {
		t.Fatalf("round-trip body: %q err=%v", doc.Content, err)
	}

	// Re-import with skip strategy → all skipped.
	buf.Reset()
	knowledge.ExportSpace(ctx, s, src, &buf)
	sum2, _ := knowledge.ImportSpace(ctx, s, dst, &buf, knowledge.ImportSkip)
	if sum2.Skipped != 2 || sum2.Imported != 0 {
		t.Fatalf("skip re-import: %+v", sum2)
	}
}

func TestImportRenameCreatesNestedCopies(t *testing.T) {
	ctx, s := t.Context(), &FSStore{root: t.TempDir()}
	src, dst := botRef("src"), botRef("dst")
	// The second copy's filename fits in 254 bytes, even though a
	// temporary name based on it plus a random suffix would not.
	stem := "sub/" + strings.Repeat("x", 242)
	name := stem + ".md"
	for i, body := range []string{"original", "first", "second"} {
		if _, err := s.WriteDocument(ctx, src, knowledge.DocumentInput{Path: name, Content: []byte(body)}); err != nil {
			t.Fatal(err)
		}
		var archive bytes.Buffer
		if _, err := knowledge.ExportSpace(ctx, s, src, &archive); err != nil {
			t.Fatal(err)
		}
		sum, err := knowledge.ImportSpace(ctx, s, dst, &archive, knowledge.ImportRename)
		if err != nil || sum != (knowledge.ImportSummary{Imported: 1, Renamed: min(i, 1)}) {
			t.Fatalf("import %d: %+v, %v", i, sum, err)
		}
	}
	for path, want := range map[string]string{name: "original", stem + ".import.md": "first", stem + ".import.2.md": "second"} {
		if doc, err := s.ReadDocument(ctx, dst, path); err != nil || string(doc.Content) != want {
			t.Errorf("missing or changed copy %q: %v", path, err)
		}
	}
}

// A competing writer can take the name between selection and publication.
func TestImportRenameRefusesConcurrentCreate(t *testing.T) {
	ctx, s := t.Context(), &FSStore{root: t.TempDir()}
	src, dst := botRef("src"), botRef("dst")
	write := func(ref knowledge.SpaceRef, name, body string) {
		t.Helper()
		if _, err := s.WriteDocument(ctx, ref, knowledge.DocumentInput{Path: name, Content: []byte(body)}); err != nil {
			t.Fatal(err)
		}
	}
	const source, target = "sub/note.md", "sub/note.import.md"
	write(src, source, "incoming")
	write(dst, source, "original")
	var archive bytes.Buffer
	if _, err := knowledge.ExportSpace(ctx, s, src, &archive); err != nil {
		t.Fatal(err)
	}
	sum, err := knowledge.ImportSpaceWithWriter(ctx, s, dst, &archive, knowledge.ImportRename,
		func(ctx context.Context, _ int, _ string, in knowledge.DocumentInput) error {
			if in.Path != target {
				t.Fatalf("destination %q, want %q", in.Path, target)
			}
			write(dst, target, "winner")
			_, err := s.WriteDocument(ctx, dst, in)
			return err
		})
	if !errors.Is(err, fs.ErrExist) || !strings.Contains(err.Error(), target) || sum != (knowledge.ImportSummary{}) {
		t.Fatalf("import: %+v, %v, want a refusal naming %q", sum, err, target)
	}
	if doc, err := s.ReadDocument(ctx, dst, target); err != nil || string(doc.Content) != "winner" {
		t.Fatalf("concurrent write lost at %q: %v", target, err)
	}
	if used, _, err := s.UsageBytes(ctx, dst); err != nil || used != int64(len("original")+len("winner")) {
		t.Fatalf("usage after refusal: %d, %v", used, err)
	}
}

func TestExportRejectsSecret(t *testing.T) {
	t.Setenv("ITERION_HOME", t.TempDir())
	s := DefaultFSStore()
	ctx := context.Background()
	ref := botRef("notes")
	if _, err := s.WriteDocument(ctx, ref, knowledge.DocumentInput{Path: "leak.md", Content: []byte("token: ghp_0123456789abcdefghijklmnopqrstuvwxyz")}); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	_, err := knowledge.ExportSpace(ctx, s, ref, &buf)
	var secErr *knowledge.ErrSecretInExport
	if !errors.As(err, &secErr) {
		t.Fatalf("expected ErrSecretInExport, got %v", err)
	}
}
