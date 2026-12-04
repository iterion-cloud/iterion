package store

import (
	"bufio"
	"context"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"
)

// exactLayoutAppendixPath is ADR-181 D7's appendix: the storage layout of
// protocol 1 as #3507 shipped it, frozen before P4, P10 and P15 build on it.
// The Mongo cells are held by pkg/store/mongo (TestExactLayoutAppendixMongo),
// the S3 cells by pkg/store/blob (TestExactLayoutAppendixS3) and the FS cells
// here; the archive and cleanup columns record decisions, which change only
// through this file.
const exactLayoutAppendixPath = "testdata/exact-layout-d7.tsv"

// exactLayoutDomains are the appendix's rows, in the order ADR-181 D7 names
// them.
var exactLayoutDomains = []string{"run document", "events", "logs", "seq", "plans", "notes", "inbox", "artifacts", "IR", "S3 objects", "FS run files", "scratch", "FS .run-data-v1 root"}

// exactLayoutColumns are the appendix's columns, ADR-181 D7's: the location
// under protocol 0 and protocol 1 (cloud, then FS), the key and unique index,
// the TTL, the archive treatment (L6-16) and the cleanup owner.
var exactLayoutColumns = []string{"domain", "cloud protocol 0", "cloud protocol 1", "FS protocol 0", "FS protocol 1", "key and unique index", "TTL", "archive (L6-16)", "cleanup owner"}

// readExactLayoutAppendix reads the appendix: its header, then one row per
// domain, keyed by domain then column.
func readExactLayoutAppendix(t *testing.T) ([]string, [][]string) {
	t.Helper()
	f, err := os.Open(exactLayoutAppendixPath)
	if err != nil {
		t.Fatalf("the D7 layout appendix: %v", err)
	}
	defer f.Close()
	var header []string
	var rows [][]string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		cells := strings.Split(line, "\t")
		if header == nil {
			header = cells
			continue
		}
		rows = append(rows, cells)
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	return header, rows
}

// exactLayoutCells indexes the appendix by domain, then column.
func exactLayoutCells(t *testing.T) map[string]map[string]string {
	t.Helper()
	header, rows := readExactLayoutAppendix(t)
	out := map[string]map[string]string{}
	for _, row := range rows {
		cells := map[string]string{}
		for i, name := range header {
			if i < len(row) {
				cells[name] = row[i]
			}
		}
		out[row[0]] = cells
	}
	return out
}

// TestExactLayoutAppendixShape holds the appendix to ADR-181 D7's frame: its
// columns, one row per named domain in that order, and no empty cell.
func TestExactLayoutAppendixShape(t *testing.T) {
	t.Parallel()
	header, rows := readExactLayoutAppendix(t)
	if !slices.Equal(header, exactLayoutColumns) {
		t.Fatalf("appendix columns = %q, want %q", header, exactLayoutColumns)
	}
	var domains []string
	for _, row := range rows {
		if len(row) != len(exactLayoutColumns) {
			t.Errorf("appendix row %q has %d cells, want %d", row[0], len(row), len(exactLayoutColumns))
			continue
		}
		for i, cell := range row {
			if strings.TrimSpace(cell) == "" {
				t.Errorf("appendix row %q: empty %q", row[0], exactLayoutColumns[i])
			}
		}
		domains = append(domains, row[0])
	}
	if !slices.Equal(domains, exactLayoutDomains) {
		t.Fatalf("appendix domains = %q, want ADR-181 D7's %q", domains, exactLayoutDomains)
	}
}

// exactLayoutRun and exactLayoutBirth stand for <run> and <birth> in the
// appendix: the test writes through them and reads them back as placeholders.
const (
	exactLayoutRun   = "RUNX"
	exactLayoutBirth = "BIRTHX"
)

// exactLayoutPlaceholders renders a store-relative path as the appendix
// spells it.
func exactLayoutPlaceholders(p string) string {
	p = filepath.ToSlash(p)
	p = strings.ReplaceAll(p, exactLayoutRun, "<run>")
	return strings.ReplaceAll(p, exactLayoutBirth, "<birth>")
}

// fsLayoutWrites are the FS writers of each domain the appendix locates on
// disk, each writing one record of run id under ctx.
var fsLayoutWrites = []struct {
	domain string
	write  func(context.Context, *FilesystemRunStore, string) error
}{
	{"events", func(ctx context.Context, s *FilesystemRunStore, id string) error {
		_, err := s.AppendEvent(ctx, id, Event{Type: EventRunStarted})
		return err
	}},
	{"logs", func(ctx context.Context, s *FilesystemRunStore, id string) error {
		return s.AppendRunLog(ctx, id, 0, []byte("line\n"))
	}},
	{"plans", func(ctx context.Context, s *FilesystemRunStore, id string) error {
		_, _, err := s.AppendPlanSnapshot(ctx, id, PlanSnapshot{NodeID: "n", Timestamp: time.Unix(1, 0).UTC(), Todos: []PlanTodo{{Content: "a", Status: "pending"}}})
		return err
	}},
	{"notes", func(ctx context.Context, s *FilesystemRunStore, id string) error {
		_, err := s.AppendRunNote(ctx, id, RunNote{Author: "a", Body: "b", Timestamp: time.Unix(1, 0).UTC()})
		return err
	}},
	{"inbox", func(ctx context.Context, s *FilesystemRunStore, id string) error {
		return s.AppendQueuedMessage(ctx, id, QueuedUserMessage{ID: "m", RunID: id, Text: "t", QueuedAt: time.Unix(1, 0).UTC(), Status: QueuedMessageStatusQueued})
	}},
	{"artifacts", func(ctx context.Context, s *FilesystemRunStore, id string) error {
		return s.WriteArtifact(ctx, &Artifact{RunID: id, NodeID: "n", Version: 0, Data: map[string]any{"k": "v"}})
	}},
	{"FS run files", func(ctx context.Context, s *FilesystemRunStore, id string) error {
		_, err := s.EnsureRunFilesDir(ctx, id)
		return err
	}},
}

// fsLayoutTree lists every regular file and directory under root, relative
// to it.
func fsLayoutTree(t *testing.T, root string) map[string]bool {
	t.Helper()
	out := map[string]bool{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil || rel == "." {
			return err
		}
		if d.IsDir() {
			rel += "/"
		}
		out[filepath.ToSlash(rel)] = true
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// fsLayoutLocation is where one write landed: the shallowest path the write
// created beneath the run's payload root, a directory spelled with its
// trailing slash. Lock and marker files (a leading dot) are not locations.
func fsLayoutLocation(before, after map[string]bool, payloadRoot string) []string {
	var created []string
	for p := range after {
		if before[p] || !strings.HasPrefix(p, payloadRoot) {
			continue
		}
		rest := strings.TrimPrefix(p, payloadRoot)
		first, _, nested := strings.Cut(rest, "/")
		if first == "" || strings.HasPrefix(first, ".") {
			continue
		}
		loc := payloadRoot + first
		if nested {
			loc += "/"
		}
		if !slices.Contains(created, loc) {
			created = append(created, loc)
		}
	}
	sort.Strings(created)
	return created
}

// checkFSLayout writes one record of each FS domain for the run ctx binds
// and holds where each landed to the appendix's column.
func checkFSLayout(t *testing.T, ctx context.Context, s *FilesystemRunStore, column, payloadRoot string) {
	t.Helper()
	cells := exactLayoutCells(t)
	for _, w := range fsLayoutWrites {
		before := fsLayoutTree(t, s.root)
		if err := w.write(ctx, s, exactLayoutRun); err != nil {
			t.Fatalf("%s write: %v", w.domain, err)
		}
		got := fsLayoutLocation(before, fsLayoutTree(t, s.root), payloadRoot)
		want := cells[w.domain][column]
		if len(got) != 1 || exactLayoutPlaceholders(got[0]) != want {
			rendered := make([]string, len(got))
			for i, p := range got {
				rendered[i] = exactLayoutPlaceholders(p)
			}
			t.Errorf("%s, %s: the write lands at %q; the D7 appendix says %q", w.domain, column, rendered, want)
		}
	}
	doc, err := filepath.Rel(s.root, s.runJSONPath(exactLayoutRun))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := exactLayoutPlaceholders(doc), cells["run document"][column]; got != want {
		t.Errorf("run document, %s: %q, the D7 appendix says %q", column, got, want)
	}
}

// exactLayoutRunDocumentKey is the run document's key cell: Mongo keys the
// document by its run ID, every birth carries its birth identity, and only
// protocol 1 carries its data protocol.
const exactLayoutRunDocumentKey = "_id run ID, birth_id on every birth; protocol 1 adds data_protocol 1"

// checkRunDocumentKeys holds the run document's key cell to the run.json a
// birth of protocol wrote: birth_id on every birth, data_protocol 1 on
// protocol 1 only.
func checkRunDocumentKeys(t *testing.T, s *FilesystemRunStore, id string, protocol RunDataProtocol) {
	t.Helper()
	if got := exactLayoutCells(t)["run document"]["key and unique index"]; got != exactLayoutRunDocumentKey {
		t.Errorf("run document, key and unique index: the D7 appendix says %q, the stores key %q", got, exactLayoutRunDocumentKey)
	}
	raw, err := os.ReadFile(s.runJSONPath(id))
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	if birth, _ := doc["birth_id"].(string); birth == "" {
		t.Errorf("a protocol %d run.json carries no birth_id: %v", protocol, doc["birth_id"])
	}
	dp, carried := doc["data_protocol"]
	switch protocol {
	case HistoricalRunData:
		if carried {
			t.Errorf("a protocol 0 run.json carries data_protocol %v", dp)
		}
	case IncarnationRunData:
		if dp != float64(IncarnationRunData) {
			t.Errorf("a protocol 1 run.json carries data_protocol %v (present %v), want 1", dp, carried)
		}
	}
}

// TestExactLayoutAppendixFilesystemProtocol0 writes one record of each FS
// domain for a historical run: every domain lands under runs/<run>/, as the
// appendix's FS protocol 0 column says.
func TestExactLayoutAppendixFilesystemProtocol0(t *testing.T) {
	t.Parallel()
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := s.CreateRun(ctx, exactLayoutRun, "wf", nil); err != nil {
		t.Fatal(err)
	}
	checkRunDocumentKeys(t, s, exactLayoutRun, HistoricalRunData)
	checkFSLayout(t, ctx, s, "FS protocol 0", "runs/"+exactLayoutRun+"/")
}

// TestExactLayoutAppendixFilesystemProtocol1 does the same for an
// incarnation run: every payload domain lands under the incarnation root
// .run-data-v1/f2/<run>/<birth>/, its run document stays at runs/<run>/, and
// the root is the one IncarnationDataScope resolves.
func TestExactLayoutAppendixFilesystemProtocol1(t *testing.T) {
	requireIncarnation(t)
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	born, err := s.CreateRunWithValueFormat(ctx, RunCreateSpec{ID: exactLayoutRun, WorkflowName: "wf", Format: ExactValueFormat, DataProtocol: IncarnationRunData})
	if err != nil {
		t.Fatal(err)
	}
	checkRunDocumentKeys(t, s, exactLayoutRun, IncarnationRunData)
	ctx, err = WithRunValueFormat(ctx, RunValueFormat{RunID: exactLayoutRun, Format: ExactValueFormat})
	if err != nil {
		t.Fatal(err)
	}
	binding, err := CaptureRunDataBinding(RunDataHeader{RunID: exactLayoutRun, Format: ExactValueFormat, Protocol: IncarnationRunData, BirthID: born.BirthID})
	if err != nil {
		t.Fatal(err)
	}
	if ctx, err = WithRunDataBinding(ctx, binding); err != nil {
		t.Fatal(err)
	}
	// The birth identity is the store's: rename it to the placeholder in the
	// rendered paths only.
	root := ".run-data-v1/f2/" + exactLayoutRun + "/" + born.BirthID + "/"
	cells := exactLayoutCells(t)
	for _, w := range fsLayoutWrites {
		before := fsLayoutTree(t, s.root)
		if err := w.write(ctx, s, exactLayoutRun); err != nil {
			t.Fatalf("%s write: %v", w.domain, err)
		}
		got := fsLayoutLocation(before, fsLayoutTree(t, s.root), root)
		want := cells[w.domain]["FS protocol 1"]
		rendered := make([]string, len(got))
		for i, p := range got {
			rendered[i] = exactLayoutPlaceholders(strings.Replace(p, born.BirthID, exactLayoutBirth, 1))
		}
		if len(rendered) != 1 || rendered[0] != want {
			t.Errorf("%s, FS protocol 1: the write lands at %q; the D7 appendix says %q", w.domain, rendered, want)
		}
	}
	doc, err := filepath.Rel(s.root, s.runJSONPath(exactLayoutRun))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := exactLayoutPlaceholders(doc), cells["run document"]["FS protocol 1"]; got != want {
		t.Errorf("run document, FS protocol 1: %q, the D7 appendix says %q", got, want)
	}
}

// TestExactLayoutAppendixIncarnationScope holds the incarnation root and the
// data namespace IncarnationDataScope derives to the appendix: the FS root
// row, and the namespace the cloud rows are keyed by.
func TestExactLayoutAppendixIncarnationScope(t *testing.T) {
	t.Parallel()
	cells := exactLayoutCells(t)
	scope := IncarnationDataScope{binding: RunDataBinding{header: RunDataHeader{RunID: exactLayoutRun, Format: ExactValueFormat, Protocol: IncarnationRunData, BirthID: exactLayoutBirth}, observed: true}}
	root, err := scope.FilesystemRoot("STORE")
	if err != nil {
		t.Fatal(err)
	}
	rel, err := filepath.Rel("STORE", root)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := exactLayoutPlaceholders(rel)+"/", cells["FS .run-data-v1 root"]["FS protocol 1"]; got != want {
		t.Errorf("FS .run-data-v1 root: %q, the D7 appendix says %q", got, want)
	}
	prefix, err := scope.BlobPrefix()
	if err != nil {
		t.Fatal(err)
	}
	want := "data_namespace " + exactLayoutPlaceholders(prefix)
	if key := cells["FS .run-data-v1 root"]["key and unique index"]; !strings.HasSuffix(key, want) {
		t.Errorf("FS .run-data-v1 root key %q does not name the data namespace IncarnationDataScope derives (%q)", key, want)
	}
	for _, f := range []struct {
		format ValueFormat
		domain string
		column string
	}{{LegacyValueFormat, "FS run files", "FS protocol 0"}, {ExactValueFormat, "FS run files", "FS protocol 1"}} {
		if part := runFilesNamespacePart(f.format); !strings.HasSuffix(cells[f.domain][f.column], "/"+part+"/") {
			t.Errorf("%s, %s: %q does not end in the run-files directory format %d selects (%q)", f.domain, f.column, cells[f.domain][f.column], f.format, part)
		}
	}
}
