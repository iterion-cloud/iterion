//go:build iterion_exact

package mongo

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/blob"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// The Mongo half of the Exact P10 cleanup gate: for each domain of ADR-181
// D7's appendix (storetest.ExactLayoutAppendix) that a cloud protocol-1 run
// keeps, the cleanup owner its "cleanup owner" cell names (DeleteRun, the
// decided delete that finishes it, and the prune that reaps the tombstone)
// removes every row, key and file protocol-1 birth A wrote there, and none of
// successor B's, born under the same run ID once A's tombstone is reaped. A
// deletion that stops part-way leaves its tombstone pending: the prune keeps
// it, no birth takes the ID, and the retried delete finishes it. The blob
// keys are the real S3 client's (blob.S3Client) against an in-process S3
// gateway. The FS run files and FS .run-data-v1 root rows have no cloud
// location (their cloud cells read "none"); the filesystem store's gate holds
// them (pkg/store exact_cleanup_d7_test.go).

// cleanupS3 is an in-process S3 gateway (path-style): object PUT, GET, HEAD
// and DELETE, HEAD bucket, ListObjectsV2 and the batch DeleteObjects POST.
type cleanupS3 struct {
	mu      sync.Mutex
	bucket  string
	objects map[string][]byte
}

func (g *cleanupS3) snapshot() map[string]string {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make(map[string]string, len(g.objects))
	for k, v := range g.objects {
		out["s3 "+k] = string(v)
	}
	return out
}

func (g *cleanupS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	bucket, key, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	if bucket != g.bucket {
		cleanupS3Error(w, http.StatusNotFound, "NoSuchBucket")
		return
	}
	switch {
	case r.Method == http.MethodHead && key == "":
		w.WriteHeader(http.StatusOK)
	case r.Method == http.MethodPost && r.URL.Query().Has("delete"):
		g.batchDelete(w, r)
	case r.Method == http.MethodGet && key == "" && r.URL.Query().Get("list-type") == "2":
		g.list(w, r.URL.Query().Get("prefix"))
	case r.Method == http.MethodPut:
		body, err := io.ReadAll(r.Body)
		if err != nil {
			cleanupS3Error(w, http.StatusBadRequest, "IncompleteBody")
			return
		}
		g.mu.Lock()
		g.objects[key] = body
		g.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	case r.Method == http.MethodGet || r.Method == http.MethodHead:
		g.mu.Lock()
		body, ok := g.objects[key]
		g.mu.Unlock()
		if !ok {
			cleanupS3Error(w, http.StatusNotFound, "NoSuchKey")
			return
		}
		w.Header().Set("Content-Length", fmt.Sprint(len(body)))
		if r.Method == http.MethodGet {
			_, _ = w.Write(body)
		}
	case r.Method == http.MethodDelete:
		g.mu.Lock()
		delete(g.objects, key)
		g.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	default:
		cleanupS3Error(w, http.StatusMethodNotAllowed, "MethodNotAllowed")
	}
}

func (g *cleanupS3) list(w http.ResponseWriter, prefix string) {
	type object struct {
		Key  string `xml:"Key"`
		Size int    `xml:"Size"`
	}
	type result struct {
		XMLName     xml.Name `xml:"ListBucketResult"`
		Name        string   `xml:"Name"`
		Prefix      string   `xml:"Prefix"`
		KeyCount    int      `xml:"KeyCount"`
		IsTruncated bool     `xml:"IsTruncated"`
		Contents    []object `xml:"Contents"`
	}
	res := result{Name: g.bucket, Prefix: prefix}
	g.mu.Lock()
	for k, v := range g.objects {
		if strings.HasPrefix(k, prefix) {
			res.Contents = append(res.Contents, object{Key: k, Size: len(v)})
		}
	}
	g.mu.Unlock()
	sort.Slice(res.Contents, func(i, j int) bool { return res.Contents[i].Key < res.Contents[j].Key })
	res.KeyCount = len(res.Contents)
	w.Header().Set("Content-Type", "application/xml")
	_ = xml.NewEncoder(w).Encode(res)
}

func (g *cleanupS3) batchDelete(w http.ResponseWriter, r *http.Request) {
	var req struct {
		XMLName xml.Name `xml:"Delete"`
		Objects []struct {
			Key string `xml:"Key"`
		} `xml:"Object"`
	}
	body, err := io.ReadAll(r.Body)
	if err == nil {
		err = xml.Unmarshal(body, &req)
	}
	if err != nil {
		cleanupS3Error(w, http.StatusBadRequest, "MalformedXML")
		return
	}
	g.mu.Lock()
	for _, o := range req.Objects {
		delete(g.objects, o.Key)
	}
	g.mu.Unlock()
	w.Header().Set("Content-Type", "application/xml")
	_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><DeleteResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"></DeleteResult>`))
}

func cleanupS3Error(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>%s</Code><Message>%s</Message></Error>`, code, code)
}

// The sweeps of DeleteRun a faultingBlob can refuse, in the order the delete
// runs them; the scratch removal and the transaction that removes the rows
// come after the last.
const (
	sweepArtifacts   = "artifacts"
	sweepAttachments = "attachments"
	sweepTools       = "tools"
	sweepRunFiles    = "runfiles"
	sweepIR          = "IR"
	sweepSessions    = "sessions"
)

// faultingBlob is the real S3 client whose run sweeps can refuse once: armed
// with a sweep, the delete that reaches it stops there, after the sweeps
// before it, with its tombstone pending.
type faultingBlob struct {
	*blob.S3Client
	armed atomic.Pointer[string]
}

func (b *faultingBlob) arm(sweep string) { b.armed.Store(&sweep) }

// refuse reports, once, whether the armed sweep is this one.
func (b *faultingBlob) refuse(sweep string) error {
	armed := b.armed.Load()
	if armed != nil && *armed == sweep && b.armed.CompareAndSwap(armed, nil) {
		return fmt.Errorf("faultingBlob: the %s sweep was refused", sweep)
	}
	return nil
}

func (b *faultingBlob) ArtifactsForScope(scope store.IncarnationDataScope) (blob.ArtifactObjects, error) {
	objects, err := b.S3Client.ArtifactsForScope(scope)
	if err != nil {
		return nil, err
	}
	return faultingArtifacts{objects, b}, nil
}

func (b *faultingBlob) RunObjectsForScope(scope store.IncarnationDataScope) (blob.RunObjects, error) {
	objects, err := b.S3Client.RunObjectsForScope(scope)
	if err != nil {
		return nil, err
	}
	banker, ok := objects.(blob.ScratchBanker)
	if !ok {
		return nil, fmt.Errorf("faultingBlob: the scoped view %T keeps no scratch bank", objects)
	}
	return faultingRunObjects{objects, banker, b}, nil
}

func (b *faultingBlob) DeleteRunIR(ctx context.Context, runID string) error {
	if err := b.refuse(sweepIR); err != nil {
		return err
	}
	return b.S3Client.DeleteRunIR(ctx, runID)
}

type faultingArtifacts struct {
	blob.ArtifactObjects
	owner *faultingBlob
}

func (a faultingArtifacts) DeleteRunArtifacts(ctx context.Context, id string) error {
	if err := a.owner.refuse(sweepArtifacts); err != nil {
		return err
	}
	return a.ArtifactObjects.DeleteRunArtifacts(ctx, id)
}

type faultingRunObjects struct {
	blob.RunObjects
	blob.ScratchBanker
	owner *faultingBlob
}

func (o faultingRunObjects) DeleteRunAttachments(ctx context.Context, id string) error {
	if err := o.owner.refuse(sweepAttachments); err != nil {
		return err
	}
	return o.RunObjects.DeleteRunAttachments(ctx, id)
}

func (o faultingRunObjects) DeleteRunToolBlobs(ctx context.Context, id string) error {
	if err := o.owner.refuse(sweepTools); err != nil {
		return err
	}
	return o.RunObjects.DeleteRunToolBlobs(ctx, id)
}

func (o faultingRunObjects) DeleteRunFiles(ctx context.Context, id string) error {
	if err := o.owner.refuse(sweepRunFiles); err != nil {
		return err
	}
	return o.RunObjects.DeleteRunFiles(ctx, id)
}

func (o faultingRunObjects) DeleteRunBackendSessions(ctx context.Context, id string) error {
	if err := o.owner.refuse(sweepSessions); err != nil {
		return err
	}
	return o.RunObjects.DeleteRunBackendSessions(ctx, id)
}

// cleanupGate is one store of the gate: its S3 gateway, its blob and the
// directory its run-files scratch roots live in.
type cleanupGate struct {
	s       *Store
	ctx     context.Context
	s3      *cleanupS3
	blob    *faultingBlob
	scratch string
}

// newCleanupGate is a Mongo store on a private database whose blob is the
// real S3 client over a private gateway, with a run-files scratch root.
func newCleanupGate(t *testing.T) *cleanupGate {
	t.Helper()
	s, ctx := protocolOneMongo(t)
	gw := &cleanupS3{bucket: "cleanup-gate", objects: map[string][]byte{}}
	srv := httptest.NewServer(gw)
	t.Cleanup(srv.Close)
	client, err := blob.NewS3(ctx, blob.Config{Endpoint: srv.URL, Region: "us-east-1", Bucket: gw.bucket, UsePathStyle: true, AccessKeyID: "fixture", SecretAccessKey: "fixture"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	fb := &faultingBlob{S3Client: client}
	s.blob = fb
	if s.runFilesScratch == "" {
		t.Fatal("fixture: the gate's store has no run-files scratch root")
	}
	return &cleanupGate{s: s, ctx: ctx, s3: gw, blob: fb, scratch: filepath.Dir(s.runFilesScratch)}
}

// snapshot reads every record of the medium a D7 cloud protocol 1 cell
// names: an S3 key ("S3 …"), a file under the run-files scratch roots
// ("<scratch>…"), or a document of the collection the cell names, each keyed
// by where it lives and valued by its bytes.
func (g *cleanupGate) snapshot(t *testing.T, cell string) map[string]string {
	t.Helper()
	switch {
	case strings.HasPrefix(cell, "S3 "):
		return g.s3.snapshot()
	case strings.HasPrefix(cell, "<scratch>"):
		out := map[string]string{}
		err := filepath.WalkDir(g.scratch, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(g.scratch, path)
			out["file "+filepath.ToSlash(rel)] = string(data)
			return err
		})
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("read the run-files scratch roots: %v", err)
		}
		return out
	case cell == "" || cell == "none" || strings.ContainsAny(cell, " /<"):
		t.Fatalf("the D7 cloud protocol 1 cell %q names no collection, S3 key or scratch root", cell)
	}
	cur, err := g.s.db.Collection(cell).Find(store.WithoutTenantFilter(g.ctx), bson.M{})
	if err != nil {
		t.Fatalf("read %s: %v", cell, err)
	}
	defer cur.Close(g.ctx)
	out := map[string]string{}
	for cur.Next(g.ctx) {
		out[cell+" "+cur.Current.Lookup("_id").String()] = cur.Current.String()
	}
	if err := cur.Err(); err != nil {
		t.Fatalf("read %s: %v", cell, err)
	}
	return out
}

// footprintSince is what the medium holds now that it did not hold, or held
// otherwise, in before.
func footprintSince(before, after map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range after {
		if old, ok := before[k]; !ok || old != v {
			out[k] = v
		}
	}
	return out
}

// mongoCleanupWrite writes, bound to one birth, the record mark names in
// one domain of the run id.
type mongoCleanupWrite func(ctx context.Context, s *Store, id, mark string) error

func writeRunFilesScratch(ctx context.Context, s *Store, id, mark string) error {
	dir, err := s.EnsureRunFilesDir(ctx, id)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, mark+".txt"), []byte(mark), 0o600)
}

func appendMarkedEvent(ctx context.Context, s *Store, id, mark string) error {
	_, err := s.AppendEvent(ctx, id, store.Event{Type: store.EventNodeStarted, NodeID: mark})
	return err
}

// mongoCleanupDomains are the appendix rows a cloud protocol-1 run keeps,
// each with what a birth writes in it (the run document is the birth's own
// record) and the sweep the stopped deletion of the row refuses: the row's
// own sweep where it has one, else the last sweep before its removal.
// located holds the birth's footprint to the row's cloud protocol 1 cell
// (cleanupLocations); the store's IR writer (PutIRBlob) keys a protocol-1
// run's IR by run ID alone (ir/<run>.json), not under the birth prefix the
// cell names, so the IR row holds the cleanup of the keys that writer puts.
var mongoCleanupDomains = []struct {
	domain  string
	write   mongoCleanupWrite
	stop    string
	located bool
}{
	{"run document", nil, sweepSessions, true},
	{"events", appendMarkedEvent, sweepSessions, true},
	{"logs", func(ctx context.Context, s *Store, id, mark string) error {
		return s.AppendRunLog(ctx, id, 0, []byte(mark+"\n"))
	}, sweepSessions, true},
	{"seq", appendMarkedEvent, sweepSessions, true},
	{"plans", func(ctx context.Context, s *Store, id, mark string) error {
		_, _, err := s.AppendPlanSnapshot(ctx, id, store.PlanSnapshot{NodeID: mark, Timestamp: time.Unix(1, 0).UTC(), Todos: []store.PlanTodo{{Content: mark, Status: "pending"}}})
		return err
	}, sweepSessions, true},
	{"notes", func(ctx context.Context, s *Store, id, mark string) error {
		_, err := s.AppendRunNote(ctx, id, store.RunNote{Author: "a", Body: mark, Timestamp: time.Unix(1, 0).UTC()})
		return err
	}, sweepSessions, true},
	{"inbox", func(ctx context.Context, s *Store, id, mark string) error {
		return s.AppendQueuedMessage(ctx, id, store.QueuedUserMessage{ID: mark, RunID: id, Text: mark, QueuedAt: time.Unix(1, 0).UTC(), Status: store.QueuedMessageStatusQueued})
	}, sweepSessions, true},
	{"artifacts", func(ctx context.Context, s *Store, id, mark string) error {
		return s.WriteArtifact(ctx, &store.Artifact{RunID: id, NodeID: mark, Version: 0, Data: map[string]any{"mark": mark}})
	}, sweepArtifacts, true},
	{"IR", func(ctx context.Context, s *Store, id, mark string) error {
		for _, logical := range []string{id, id + store.IRBlobFamilyInfix + "snapshot-" + mark} {
			if _, err := s.PutIRBlob(ctx, logical, []byte(`{"ir":"`+mark+`"}`)); err != nil {
				return err
			}
		}
		return nil
	}, sweepIR, false},
	{"S3 objects", func(ctx context.Context, s *Store, id, mark string) error {
		if err := s.WriteAttachment(ctx, id, store.AttachmentRecord{Name: "attachment-" + mark, OriginalFilename: mark + ".txt"}, strings.NewReader(mark)); err != nil {
			return err
		}
		if _, err := s.WriteToolBlob(ctx, id, "tool-"+mark, "input", []byte(mark)); err != nil {
			return err
		}
		if err := s.PutBackendSession(ctx, id, "session-"+mark, []byte(mark)); err != nil {
			return err
		}
		if err := s.PutScratchBank(ctx, id, bytes.NewReader([]byte(mark)), int64(len(mark))); err != nil {
			return err
		}
		if err := writeRunFilesScratch(ctx, s, id, mark); err != nil {
			return err
		}
		n, err := s.UploadRunFiles(ctx, id)
		if err == nil && n != 1 {
			err = fmt.Errorf("uploaded %d run file(s), want 1", n)
		}
		return err
	}, sweepSessions, true},
	{"scratch", writeRunFilesScratch, sweepSessions, true},
}

// cleanupLocations renders the locations a cloud protocol 1 cell names for
// birth r as prefixes of the keys snapshot reads: the S3 key prefixes ("S3
// <first>, <sibling>, …", each sibling beside the first), or the scratch
// root, <scratch> spelled as the store's scratch root sits in the gate's
// scratch directory. A collection cell answers none: snapshot already reads
// that collection alone.
func (g *cleanupGate) cleanupLocations(cell string, r *store.Run) []string {
	render := func(p string) string {
		return strings.ReplaceAll(strings.ReplaceAll(p, "<run>", r.ID), "<birth>", r.BirthID)
	}
	switch {
	case strings.HasPrefix(cell, "S3 "):
		entries := strings.Split(strings.TrimPrefix(cell, "S3 "), ", ")
		first := render(entries[0])
		parent := first[:strings.LastIndex(strings.TrimSuffix(first, "/"), "/")+1]
		out := []string{"s3 " + first}
		for _, sibling := range entries[1:] {
			out = append(out, "s3 "+parent+render(sibling))
		}
		return out
	case strings.HasPrefix(cell, "<scratch>"):
		return []string{"file " + render(strings.Replace(cell, "<scratch>", filepath.Base(g.s.runFilesScratch), 1)) + "/"}
	}
	return nil
}

// cleanupBirth births run "selected" on protocol 1 in the exact format,
// writes mark in the domain bound to the birth, and answers the run, its
// binding and the footprint the birth and the write left in the medium the
// domain's cloud protocol 1 cell names. A located footprint lies at the
// cell's locations, each of which it reaches.
func (g *cleanupGate) birth(t *testing.T, domain string, write mongoCleanupWrite, located bool, mark string) (*store.Run, context.Context, map[string]string) {
	t.Helper()
	cell := exactLayoutMongoCells(t)[domain]["cloud protocol 1"]
	before := g.snapshot(t, cell)
	r, bound := streamSelectionTestCreate(t, g.s, g.ctx, store.ExactValueFormat, store.IncarnationRunData)
	if write != nil {
		if err := write(bound, g.s, r.ID, mark); err != nil {
			t.Fatalf("birth %s's write in %s: %v", mark, domain, err)
		}
	}
	footprint := footprintSince(before, g.snapshot(t, cell))
	if len(footprint) == 0 {
		t.Fatalf("fixture: birth %s left nothing in the medium of %s (%s)", mark, domain, cell)
	}
	if locations := g.cleanupLocations(cell, r); located && locations != nil {
		reached := map[string]bool{}
		for _, k := range cleanupKeys(footprint) {
			at := ""
			for _, loc := range locations {
				if strings.HasPrefix(k, loc) {
					at = loc
				}
			}
			if at == "" {
				t.Fatalf("fixture: birth %s wrote %s outside the D7 locations of %s %q", mark, k, domain, locations)
			}
			reached[at] = true
		}
		for _, loc := range locations {
			if !reached[loc] {
				t.Fatalf("fixture: birth %s wrote nothing at %s, a D7 location of %s", mark, loc, domain)
			}
		}
	}
	return r, bound, footprint
}

func cleanupKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// requireGone fails unless nothing of footprint, what birth a left in the
// domain, stands: the owner the appendix names removed every row, key and
// file of it.
func (g *cleanupGate) requireGone(t *testing.T, domain string, a *store.Run, footprint map[string]string, when string) {
	t.Helper()
	cells := exactLayoutMongoCells(t)[domain]
	now := g.snapshot(t, cells["cloud protocol 1"])
	var left []string
	for _, k := range cleanupKeys(footprint) {
		if _, ok := now[k]; ok {
			left = append(left, k)
		}
	}
	if len(left) != 0 {
		t.Errorf("%s of birth %s %s: %d of its %d record(s) stand, which its cleanup owner (%s) removes: %v", domain, a.BirthID, when, len(left), len(footprint), cells["cleanup owner"], left)
	}
}

// requireIntact fails unless every record of footprint, what birth b left in
// the domain, stands byte for byte.
func (g *cleanupGate) requireIntact(t *testing.T, domain string, b *store.Run, footprint map[string]string, when string) {
	t.Helper()
	now := g.snapshot(t, exactLayoutMongoCells(t)[domain]["cloud protocol 1"])
	for _, k := range cleanupKeys(footprint) {
		if got, ok := now[k]; !ok || got != footprint[k] {
			t.Errorf("%s of successor %s %s: %s changed or went (present %v)", domain, b.BirthID, when, k, ok)
		}
	}
}

// replayPredecessorCleanup runs every cleanup actor of the reaped birth a
// again once successor b holds the ID: the delete bound to a, the decided
// delete and the prune. Each is refused or finds nothing, and b's records in
// the domain stay as b wrote them.
func (g *cleanupGate) replayPredecessorCleanup(t *testing.T, boundA context.Context, domain string, b *store.Run, footprint map[string]string) {
	t.Helper()
	if err := g.s.DeleteRun(boundA, b.ID); !errors.Is(err, store.ErrRunDataIdentityChanged) {
		t.Errorf("the delete bound to the reaped birth, on its successor = %v, want ErrRunDataIdentityChanged", err)
	}
	if finished, err := g.s.DeleteDecidedRun(g.ctx, b.ID); finished || !errors.Is(err, store.ErrRunDataBindingRequired) {
		t.Errorf("the decided delete once the protocol-1 successor holds the ID = (%v, %v), want (false, the writer fence's ErrRunDataBindingRequired)", finished, err)
	}
	if n, err := g.s.PruneDeletionMarkers(g.ctx, time.Now().Add(time.Hour)); err != nil || n != 0 {
		t.Errorf("the prune once the successor holds the ID = (%d, %v), want (0, nil)", n, err)
	}
	g.requireIntact(t, domain, b, footprint, "after its predecessor's cleanup actors ran again")
}

// TestExactCleanupGateMongo is the gate's main path, one subtest per domain:
// A's bound delete tombstones the run and removes the domain, the decided
// delete finds nothing left, the prune reaps the tombstone; then B, born
// under the ID, keeps its own records through every cleanup actor of A.
func TestExactCleanupGateMongo(t *testing.T) {
	for _, d := range mongoCleanupDomains {
		t.Run(d.domain, func(t *testing.T) {
			g := newCleanupGate(t)
			a, boundA, footprintA := g.birth(t, d.domain, d.write, d.located, "A")
			if err := g.s.DeleteRun(boundA, a.ID); err != nil {
				t.Fatalf("the bound delete of A: %v", err)
			}
			if _, err := g.s.LoadRun(boundA, a.ID); !errors.Is(err, store.ErrRunDeleted) {
				t.Errorf("A after its delete = %v, want its tombstone (ErrRunDeleted)", err)
			}
			if d.domain != "run document" {
				g.requireGone(t, d.domain, a, footprintA, "after its delete")
			}
			if finished, err := g.s.DeleteDecidedRun(g.ctx, a.ID); finished || err != nil {
				t.Errorf("the decided delete after a completed delete = (%v, %v), want (false, nil): nothing left to finish", finished, err)
			}
			if n, err := g.s.PruneDeletionMarkers(g.ctx, time.Now().Add(time.Hour)); err != nil || n != 1 {
				t.Fatalf("the prune of A's tombstone = (%d, %v), want (1, nil)", n, err)
			}
			g.requireGone(t, d.domain, a, footprintA, "after its delete and the prune")
			b, _, footprintB := g.birth(t, d.domain, d.write, d.located, "B")
			if b.BirthID == a.BirthID {
				t.Fatalf("the successor reuses A's birth %s", a.BirthID)
			}
			g.replayPredecessorCleanup(t, boundA, d.domain, b, footprintB)
		})
	}
}

// TestExactCleanupGateMongoStoppedDeletion is the gate's pending window,
// one subtest per domain: A's delete stops at a refused sweep (the domain's
// own, or the last one before the domain's removal), its tombstone pending.
// The prune keeps the tombstone and no birth takes the ID. The retried
// (decided) delete removes every record of A in the domain, the prune then
// reaps the tombstone, and B, born afterwards, keeps its own records through
// every cleanup actor of A.
func TestExactCleanupGateMongoStoppedDeletion(t *testing.T) {
	for _, d := range mongoCleanupDomains {
		t.Run(d.domain, func(t *testing.T) {
			g := newCleanupGate(t)
			a, boundA, footprintA := g.birth(t, d.domain, d.write, d.located, "A")
			g.blob.arm(d.stop)
			if err := g.s.DeleteRun(boundA, a.ID); err == nil || !strings.Contains(err.Error(), "faultingBlob: the "+d.stop+" sweep was refused") {
				t.Fatalf("the delete of A meant to stop at its %s sweep = %v", d.stop, err)
			}
			if n, err := g.s.PruneDeletionMarkers(g.ctx, time.Now().Add(time.Hour)); err != nil || n != 0 {
				t.Errorf("the prune while A's cleanup is pending = (%d, %v), want (0, nil)", n, err)
			}
			if b, err := g.s.CreateRunWithValueFormat(g.ctx, store.RunCreateSpec{ID: a.ID, WorkflowName: "wf", Format: store.ExactValueFormat, DataProtocol: store.IncarnationRunData}); err == nil {
				t.Fatalf("successor %s born while A's cleanup is pending", b.BirthID)
			}
			if finished, err := g.s.DeleteDecidedRun(g.ctx, a.ID); !finished || err != nil {
				t.Fatalf("the decided delete of A's stopped deletion = (%v, %v), want (true, nil)", finished, err)
			}
			if d.domain != "run document" {
				g.requireGone(t, d.domain, a, footprintA, "after the decided delete finished its stopped deletion")
			}
			if n, err := g.s.PruneDeletionMarkers(g.ctx, time.Now().Add(time.Hour)); err != nil || n != 1 {
				t.Fatalf("the prune after the decided delete = (%d, %v), want (1, nil)", n, err)
			}
			g.requireGone(t, d.domain, a, footprintA, "after the decided delete and the prune")
			b, _, footprintB := g.birth(t, d.domain, d.write, d.located, "B")
			g.replayPredecessorCleanup(t, boundA, d.domain, b, footprintB)
		})
	}
}
