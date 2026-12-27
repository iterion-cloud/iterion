package exactbirths_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/iterion-cloud/iterion/pkg/migrate"
	"github.com/iterion-cloud/iterion/pkg/migrate/migratetest"
	"github.com/iterion-cloud/iterion/pkg/migrate/steps/exactbirths"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/blob"
	mongostore "github.com/iterion-cloud/iterion/pkg/store/mongo"
)

// withToken is the capability set of a binary that mints the token.
var withToken = migrate.NewCapabilities(store.ExactBirthsToken)

// at is the instant the fixtures' run documents were last written.
var at = time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)

// runDoc is one run document as a fixture writes it, raw, in the fields
// the run stores write.
type runDoc struct {
	id     string
	status store.RunStatus
	// format is the format_version written, 1 when zero.
	format int
	// protocol is the data_protocol written beside a birth_id; 0 writes
	// neither, as a legacy run's document holds neither.
	protocol int
	// updated is the updated_at written, at when zero.
	updated time.Time
	// deleted tombstones the run: the deletion marker in its directory, or
	// deleted_at on its document.
	deleted bool
}

func (d runDoc) withDefaults() runDoc {
	if d.format == 0 {
		d.format = 1
	}
	if d.updated.IsZero() {
		d.updated = at
	}
	return d
}

// fixtures writes and reads a store's records raw, apart from the code
// under test.
type fixtures interface {
	writeRun(t *testing.T, d runDoc)
	// writeRunData writes one record of the incarnation run-data protocol.
	writeRunData(t *testing.T)
	// snapshot digests the store's records, the ledger's files or
	// collections left out.
	snapshot(t *testing.T) string
	// snapshotAll digests everything the store holds, the ledger included.
	snapshotAll(t *testing.T) string
}

// env is one store under test.
type env struct {
	fixtures
	backend string
	ledger  migrate.Ledger
	handles *migrate.Handles
	locator string
	// queue and fleet are the Mongo store's queue and fleet registry: a
	// drained queue and an empty registry until a test moves them. Nil on a
	// filesystem store, which has neither.
	queue *fakeQueue
	fleet *migratetest.FleetScript
	// bucket is the Mongo store's object-storage bucket, an in-process S3
	// gateway, empty until a test writes to it, and blob the real S3 client
	// over it, the one the handles bind (Handles.WithBucket). Nil on a
	// filesystem store, which has no bucket, and bucket nil in a helper
	// process, which lists its parent's.
	bucket *bucketGateway
	blob   *blob.S3Client
}

// backend provisions stores; reopen opens one from its locator, in a helper
// process.
type backend interface {
	name() string
	new(t *testing.T) *env
	reopen(ctx context.Context, locator string) (*env, func(), error)
}

// eachBackend runs fn on a filesystem store, then on Mongo when
// ITERION_TEST_MONGO_URI names a replica set.
func eachBackend(t *testing.T, fn func(t *testing.T, b backend)) {
	t.Run("fs", func(t *testing.T) { fn(t, fsBackend{}) })
	t.Run("mongo", func(t *testing.T) { fn(t, newMongoBackend(t)) })
}

// newRunner builds the runner over e with a clock that ticks a second per
// reading; with no step given, the exact-births step.
func newRunner(t *testing.T, e *env, caps migrate.Capabilities, steps ...migrate.Step) *migrate.Runner {
	t.Helper()
	if len(steps) == 0 {
		steps = []migrate.Step{exactbirths.Step{}}
	}
	reg, err := migrate.NewRegistry(steps...)
	if err != nil {
		t.Fatalf("registry: %v", err)
	}
	clock := at.Add(time.Hour)
	return &migrate.Runner{Registry: reg, Ledger: e.ledger, Handles: e.handles, Capabilities: caps, Actor: "exactbirths-test",
		Now: func() time.Time {
			clock = clock.Add(time.Second)
			return clock
		}}
}

// hooked is the exact-births step with hooks at the start of its census and
// of its apply: what a kill, a lock probe or a write landing there sees.
// Every other method, its requirements included, is the step's own.
type hooked struct {
	exactbirths.Step
	inCensus func()
	inApply  func()
}

func (h *hooked) Census(ctx context.Context, src migrate.Source) (migrate.Census, error) {
	if h.inCensus != nil {
		h.inCensus()
	}
	return h.Step.Census(ctx, src)
}

func (h *hooked) ApplyCensused(ctx context.Context, dst migrate.Target, expected int64, bound string) (int64, error) {
	if h.inApply != nil {
		h.inApply()
	}
	return h.Step.ApplyCensused(ctx, dst, expected, bound)
}

var _ migrate.Abortable = (*hooked)(nil)

// fsBackend provisions filesystem stores under t.TempDir.
type fsBackend struct{}

func (fsBackend) name() string { return "fs" }

func (fsBackend) new(t *testing.T) *env {
	t.Helper()
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, store.FSRunsDir), 0o700); err != nil {
		t.Fatal(err)
	}
	e, release, err := fsBackend{}.reopen(context.Background(), root)
	if err != nil {
		t.Fatalf("open the filesystem store: %v", err)
	}
	t.Cleanup(release)
	return e
}

func (fsBackend) reopen(_ context.Context, root string) (*env, func(), error) {
	h, err := migrate.OpenFS(root)
	if err != nil {
		return nil, nil, err
	}
	return &env{fixtures: fsFixtures{root: root}, backend: "fs", ledger: migrate.NewFSLedger(root), handles: h, locator: root},
		func() { _ = h.Close() }, nil
}

// fsFixtures writes a filesystem store's files as the store lays them out
// (store.FSRunsDir, store.FSRunDocument, store.FSRunDeletionMarker,
// store.FSRunDataDir).
type fsFixtures struct{ root string }

func (f fsFixtures) writeRun(t *testing.T, d runDoc) {
	t.Helper()
	d = d.withDefaults()
	doc := map[string]any{"id": d.id, "status": d.status, "format_version": d.format, "updated_at": d.updated}
	if d.protocol != 0 {
		doc["data_protocol"], doc["birth_id"] = d.protocol, "birth-"+d.id
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(f.root, store.FSRunsDir, d.id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, store.FSRunDocument), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if d.deleted {
		if err := os.WriteFile(filepath.Join(dir, store.FSRunDeletionMarker), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func (f fsFixtures) writeRunData(t *testing.T) {
	t.Helper()
	dir := filepath.Join(f.root, store.FSRunDataDir, "f2", "r-incarnation", "birth-1")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "events.jsonl"), []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (f fsFixtures) snapshot(t *testing.T) string { return f.walk(t, false) }

func (f fsFixtures) snapshotAll(t *testing.T) string { return f.walk(t, true) }

// walk digests every file under the root with its bytes; without ledger,
// the ledger's own files (schema_migrations.json, its lock, its abort
// records) are left out.
func (f fsFixtures) walk(t *testing.T, ledger bool) string {
	t.Helper()
	var lines []string
	err := fs.WalkDir(os.DirFS(f.root), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !ledger && !strings.Contains(p, "/") && strings.HasPrefix(p, "schema_migration") {
			return nil
		}
		if d.IsDir() {
			lines = append(lines, p+"/")
			return nil
		}
		b, err := os.ReadFile(filepath.Join(f.root, filepath.FromSlash(p)))
		if err != nil {
			return err
		}
		sum := sha256.Sum256(b)
		lines = append(lines, p+" "+hex.EncodeToString(sum[:]))
		return nil
	})
	if err != nil {
		t.Fatalf("snapshot the store: %v", err)
	}
	return strings.Join(lines, "\n")
}

// mongoBackend provisions one throwaway database per test, opened as
// `iterion migrate epoch` opens it (mongostore.OpenMigrationDatabase), with
// the Mongo ledger, an empty fleet registry and a drained queue.
type mongoBackend struct{ uri string }

type mongoLocator struct {
	URI string `json:"uri"`
	DB  string `json:"db"`
	// S3 is the endpoint of the store's bucket gateway.
	S3 string `json:"s3"`
}

func newMongoBackend(t *testing.T) mongoBackend {
	t.Helper()
	uri := os.Getenv("ITERION_TEST_MONGO_URI")
	if uri == "" {
		t.Skip("ITERION_TEST_MONGO_URI not set; skipping the Mongo suite of the exact-births step")
	}
	return mongoBackend{uri: uri}
}

func (mongoBackend) name() string { return "mongo" }

func (b mongoBackend) new(t *testing.T) *env {
	t.Helper()
	nonce := make([]byte, 6)
	if _, err := rand.Read(nonce); err != nil {
		t.Fatal(err)
	}
	gw := newBucketGateway(t, fixtureBucket)
	loc, err := json.Marshal(mongoLocator{URI: b.uri, DB: "iterion_exactbirths_" + hex.EncodeToString(nonce), S3: gw.url})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	e, release, err := b.reopen(ctx, string(loc))
	if err != nil {
		t.Fatalf("open the migration database: %v", err)
	}
	e.bucket = gw
	db := e.handles.Target().Mongo
	t.Cleanup(func() {
		drop, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := db.Drop(drop); err != nil {
			t.Errorf("drop the migration database: %v", err)
		}
		release()
	})
	// A run store holds its runs collection from its first open: the census
	// refuses a database without one.
	if err := db.CreateCollection(ctx, "runs"); err != nil {
		t.Fatalf("create the runs collection: %v", err)
	}
	return e
}

func (mongoBackend) reopen(ctx context.Context, locator string) (*env, func(), error) {
	var loc mongoLocator
	if err := json.Unmarshal([]byte(locator), &loc); err != nil {
		return nil, nil, fmt.Errorf("decode locator: %w", err)
	}
	mdb, err := mongostore.OpenMigrationDatabase(ctx, loc.URI, loc.DB)
	if err != nil {
		return nil, nil, err
	}
	h, err := migrate.ForMongo(mdb.DB())
	if err != nil {
		return nil, nil, err
	}
	client, err := newFixtureS3(ctx, loc.S3, fixtureBucket)
	if err != nil {
		return nil, nil, err
	}
	q, fleet := newFakeQueue(), &migratetest.FleetScript{}
	h.WithFleet(fleet).WithQueue(q).WithBucket(client).WithLedgerWriteTimeout(mongostore.LedgerWriteTimeout)
	release := func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = mdb.Close(closeCtx)
		_ = client.Close()
	}
	return &env{fixtures: mongoFixtures{db: mdb.DB()}, backend: "mongo", ledger: mongostore.NewSchemaMigrations(mdb.DB()), handles: h,
		locator: locator, queue: q, fleet: fleet, blob: client}, release, nil
}

// fixtureBucket is the bucket a Mongo store's gateway serves.
const fixtureBucket = "exactbirths-bucket"

// newFixtureS3 is the real S3 client over the gateway at endpoint, as
// `iterion migrate epoch` builds it for a cloud store, path-style.
func newFixtureS3(ctx context.Context, endpoint, bucket string) (*blob.S3Client, error) {
	return blob.NewS3(ctx, blob.Config{Endpoint: endpoint, Region: "us-east-1", Bucket: bucket, UsePathStyle: true, AccessKeyID: "fixture", SecretAccessKey: "fixture"})
}

// bucketGateway is an in-process S3 gateway (path-style) serving what the
// real S3 client sends it: ListObjectsV2 (prefix, max-keys,
// continuation-token), object PUT and HEAD bucket. A fixture also writes
// keys into it directly (put). It records every request it serves, so a test
// sees what the census sent; refuse answers every request 403 AccessDenied.
type bucketGateway struct {
	mu       sync.Mutex
	bucket   string
	url      string
	objects  map[string]bool
	requests []string
	refuse   bool
}

func newBucketGateway(t *testing.T, bucket string) *bucketGateway {
	t.Helper()
	g := &bucketGateway{bucket: bucket, objects: map[string]bool{}}
	srv := httptest.NewServer(g)
	t.Cleanup(srv.Close)
	g.url = srv.URL
	return g
}

// put writes keys into the bucket.
func (g *bucketGateway) put(keys ...string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, k := range keys {
		g.objects[k] = true
	}
}

// setRefuse makes the gateway refuse every request, or serve them again.
func (g *bucketGateway) setRefuse(v bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.refuse = v
}

// served returns the requests served so far: "LIST <prefix>" for a
// listing, "<method> <key>" otherwise.
func (g *bucketGateway) served() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.requests)
}

func (g *bucketGateway) keys() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make([]string, 0, len(g.objects))
	for k := range g.objects {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

func (g *bucketGateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	bucket, key, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	listing := r.Method == http.MethodGet && key == "" && r.URL.Query().Get("list-type") == "2"
	g.mu.Lock()
	if listing {
		g.requests = append(g.requests, "LIST "+r.URL.Query().Get("prefix"))
	} else {
		g.requests = append(g.requests, r.Method+" "+key)
	}
	refuse := g.refuse
	g.mu.Unlock()
	switch {
	case refuse:
		bucketGatewayError(w, http.StatusForbidden, "AccessDenied")
	case bucket != g.bucket:
		bucketGatewayError(w, http.StatusNotFound, "NoSuchBucket")
	case listing:
		g.list(w, r)
	case r.Method == http.MethodPut && key != "":
		if _, err := io.Copy(io.Discard, r.Body); err != nil {
			bucketGatewayError(w, http.StatusBadRequest, "IncompleteBody")
			return
		}
		g.put(key)
		w.WriteHeader(http.StatusOK)
	case r.Method == http.MethodHead && key == "":
		w.WriteHeader(http.StatusOK)
	default:
		bucketGatewayError(w, http.StatusMethodNotAllowed, "MethodNotAllowed")
	}
}

func (g *bucketGateway) list(w http.ResponseWriter, r *http.Request) {
	type object struct {
		Key  string `xml:"Key"`
		Size int    `xml:"Size"`
	}
	type result struct {
		XMLName               xml.Name `xml:"ListBucketResult"`
		Name                  string   `xml:"Name"`
		Prefix                string   `xml:"Prefix"`
		KeyCount              int      `xml:"KeyCount"`
		IsTruncated           bool     `xml:"IsTruncated"`
		NextContinuationToken string   `xml:"NextContinuationToken,omitempty"`
		Contents              []object `xml:"Contents"`
	}
	q := r.URL.Query()
	prefix, after := q.Get("prefix"), q.Get("continuation-token")
	limit := 1000
	if raw := q.Get("max-keys"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n <= 0 {
			bucketGatewayError(w, http.StatusBadRequest, "InvalidArgument")
			return
		}
		limit = n
	}
	res := result{Name: g.bucket, Prefix: prefix}
	for _, k := range g.keys() {
		if !strings.HasPrefix(k, prefix) || (after != "" && k <= after) {
			continue
		}
		if len(res.Contents) == limit {
			res.IsTruncated = true
			res.NextContinuationToken = res.Contents[len(res.Contents)-1].Key
			break
		}
		res.Contents = append(res.Contents, object{Key: k, Size: 1})
	}
	res.KeyCount = len(res.Contents)
	w.Header().Set("Content-Type", "application/xml")
	_ = xml.NewEncoder(w).Encode(res)
}

func bucketGatewayError(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>%s</Code><Message>%s</Message></Error>`, code, code)
}

// mongoFixtures writes a Mongo store's documents in the fields the store
// writes them (runs: format_version, data_protocol, birth_id, status,
// updated_at, deleted_at).
type mongoFixtures struct{ db *mongo.Database }

func (f mongoFixtures) writeRun(t *testing.T, d runDoc) {
	t.Helper()
	d = d.withDefaults()
	doc := bson.D{{Key: "_id", Value: d.id}, {Key: "status", Value: string(d.status)}, {Key: "format_version", Value: d.format}, {Key: "updated_at", Value: d.updated}}
	if d.protocol != 0 {
		doc = append(doc, bson.E{Key: "data_protocol", Value: d.protocol}, bson.E{Key: "birth_id", Value: "birth-" + d.id})
	}
	if d.deleted {
		doc = append(doc, bson.E{Key: "deleted_at", Value: d.updated})
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if _, err := f.db.Collection("runs").InsertOne(ctx, doc); err != nil {
		t.Fatalf("insert run %s: %v", d.id, err)
	}
}

func (f mongoFixtures) writeRunData(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	doc := bson.D{{Key: "data_namespace", Value: "run-data-v1/f2/r-incarnation/birth-1/"}, {Key: "position", Value: 1}, {Key: "run_id", Value: "r-incarnation"}}
	if _, err := f.db.Collection("run_data_v1_events").InsertOne(ctx, doc); err != nil {
		t.Fatalf("insert run data: %v", err)
	}
}

func (f mongoFixtures) snapshot(t *testing.T) string { return f.digest(t, false) }

func (f mongoFixtures) snapshotAll(t *testing.T) string { return f.digest(t, true) }

// digest hashes every collection with its documents in _id order; without
// ledger, the ledger's collections (schema_migrations and its abort
// records) are left out.
func (f mongoFixtures) digest(t *testing.T, ledger bool) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	names, err := f.db.ListCollectionNames(ctx, bson.D{})
	if err != nil {
		t.Fatalf("snapshot: list collections: %v", err)
	}
	slices.Sort(names)
	var lines []string
	for _, name := range names {
		if !ledger && strings.HasPrefix(name, "schema_migration") {
			continue
		}
		cur, err := f.db.Collection(name).Find(ctx, bson.D{}, options.Find().SetSort(bson.D{{Key: "_id", Value: 1}}))
		if err != nil {
			t.Fatalf("snapshot: read %s: %v", name, err)
		}
		h := sha256.New()
		n := 0
		for cur.Next(ctx) {
			h.Write(cur.Current)
			n++
		}
		if err := cur.Err(); err != nil {
			t.Fatalf("snapshot: read %s: %v", name, err)
		}
		_ = cur.Close(ctx)
		lines = append(lines, fmt.Sprintf("%s %d %s", name, n, hex.EncodeToString(h.Sum(nil))))
	}
	return strings.Join(lines, "\n")
}

// The queue's shared pair as a drained broker holds it.
const (
	runStream = "ITERION_RUNS"
	dlqStream = "ITERION_RUNS_DLQ"
)

// fakeQueue is the queue's run and dead-letter streams as the drain reader
// reports them (migrate.QueueReader). It starts drained: the shared pair
// present, empty, past a few messages.
type fakeQueue struct {
	mu      sync.Mutex
	streams []migrate.QueueStream
	absent  []string
	err     error
	reads   int
}

func newFakeQueue() *fakeQueue {
	return &fakeQueue{streams: []migrate.QueueStream{{Name: runStream, LastSeq: 3}, {Name: dlqStream, DeadLetter: true, LastSeq: 1}}}
}

func (q *fakeQueue) QueueStreams(context.Context) ([]migrate.QueueStream, []string, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.reads++
	if q.err != nil {
		return nil, nil, q.err
	}
	return slices.Clone(q.streams), slices.Clone(q.absent), nil
}

// publish adds a message to the stream name, creating it when absent.
func (q *fakeQueue) publish(name string, deadLetter bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for i := range q.streams {
		if q.streams[i].Name == name {
			q.streams[i].Messages++
			q.streams[i].LastSeq++
			return
		}
	}
	q.streams = append(q.streams, migrate.QueueStream{Name: name, DeadLetter: deadLetter, Messages: 1, LastSeq: 1})
}

// consume acknowledges every message of the stream name: it is empty
// again, its last sequence where the messages took it.
func (q *fakeQueue) consume(name string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for i := range q.streams {
		if q.streams[i].Name == name {
			q.streams[i].Messages = 0
		}
	}
}

// canon renders an entry in a form one backend's two reads render alike:
// times in UTC, empty slices absent.
func canon(t *testing.T, e migrate.Entry) string {
	t.Helper()
	e = e.Clone()
	e.UpdatedAt = e.UpdatedAt.UTC()
	if e.Census != nil {
		e.Census.At, e.Census.Cutoff = e.Census.At.UTC(), e.Census.Cutoff.UTC()
		if len(e.Census.Notes) == 0 {
			e.Census.Notes = nil
		}
	}
	if e.Apply != nil {
		e.Apply.StartedAt, e.Apply.FinishedAt, e.Apply.ClaimAcknowledgedAt = e.Apply.StartedAt.UTC(), e.Apply.FinishedAt.UTC(), e.Apply.ClaimAcknowledgedAt.UTC()
		if len(e.Apply.Capabilities) == 0 {
			e.Apply.Capabilities = nil
		}
	}
	if e.Verify != nil {
		e.Verify.At = e.Verify.At.UTC()
	}
	if len(e.History) == 0 {
		e.History = nil
	}
	for i := range e.History {
		e.History[i].At = e.History[i].At.UTC()
	}
	b, err := json.Marshal(e)
	if err != nil {
		t.Fatalf("encode entry: %v", err)
	}
	return string(b)
}

func kinds(e migrate.Entry) string {
	out := make([]string, len(e.History))
	for i, ev := range e.History {
		out[i] = string(ev.Kind)
	}
	return "[" + strings.Join(out, " ") + "]"
}

func entry(t *testing.T, e *env) (migrate.Entry, bool) {
	t.Helper()
	got, ok, err := e.ledger.Entry(context.Background(), exactbirths.StepID)
	if err != nil {
		t.Fatalf("read the ledger: %v", err)
	}
	return got, ok
}

func mustEntry(t *testing.T, e *env) migrate.Entry {
	t.Helper()
	got, ok := entry(t, e)
	if !ok {
		t.Fatalf("the ledger holds no %s entry", exactbirths.StepID)
	}
	return got
}

// The kill witness's helper process reads its instructions from these
// variables. They carry no iterion prefix: they are test plumbing, never
// configuration.
const (
	helperRoleEnv    = "EXACTBIRTHS_HELPER_ROLE"
	helperBackendEnv = "EXACTBIRTHS_HELPER_BACKEND"
	helperLocatorEnv = "EXACTBIRTHS_HELPER_LOCATOR"
	helperMarkerEnv  = "EXACTBIRTHS_HELPER_MARKER"
	helperRoleApply  = "apply-then-pause"
)

// killWait bounds the wait for the helper to reach its pause.
const killWait = 2 * time.Minute

// killInApply runs TestExactBirthsHelperProcess of this test binary as a
// child on the store e names: the child claims the step, the claim
// acknowledged, and pauses inside its apply; this kills it with SIGKILL
// there.
func killInApply(t *testing.T, b backend, e *env) {
	t.Helper()
	marker := filepath.Join(t.TempDir(), "paused")
	cmd := exec.Command(os.Args[0], "-test.run=^TestExactBirthsHelperProcess$", "-test.count=1", "-test.timeout=5m")
	cmd.Env = append(os.Environ(),
		helperRoleEnv+"="+helperRoleApply,
		helperBackendEnv+"="+b.name(),
		helperLocatorEnv+"="+e.locator,
		helperMarkerEnv+"="+marker,
	)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatalf("start the helper: %v", err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		<-exited
	})
	deadline := time.Now().Add(killWait)
	for {
		if _, err := os.Stat(marker); err == nil {
			break
		}
		select {
		case err := <-exited:
			exited <- err
			t.Fatalf("the helper exited before pausing (%v):\n%s", err, out.String())
		case <-time.After(20 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			t.Fatalf("the helper did not pause within %s:\n%s", killWait, out.String())
		}
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatalf("kill the helper: %v", err)
	}
	waitErr := <-exited
	exited <- waitErr
	if runtime.GOOS != "windows" && cmd.ProcessState.String() != "signal: killed" {
		t.Fatalf("the helper ended %q (%v), want killed by SIGKILL:\n%s", cmd.ProcessState, waitErr, out.String())
	}
}

// TestExactBirthsHelperProcess is the child killInApply runs: it applies the
// step on the store its locator names and pauses inside the apply, past the
// claim, until it is killed. Outside a killInApply child it skips.
func TestExactBirthsHelperProcess(t *testing.T) {
	if os.Getenv(helperRoleEnv) != helperRoleApply {
		t.Skip("runs only as the child of killInApply")
	}
	ctx := context.Background()
	var b backend = fsBackend{}
	if os.Getenv(helperBackendEnv) == "mongo" {
		b = mongoBackend{}
	}
	e, release, err := b.reopen(ctx, os.Getenv(helperLocatorEnv))
	if err != nil {
		t.Fatalf("reopen the store: %v", err)
	}
	defer release()
	marker := os.Getenv(helperMarkerEnv)
	step := &hooked{inApply: func() {
		if err := os.WriteFile(marker, []byte("paused\n"), 0o600); err != nil {
			t.Errorf("write the pause marker: %v", err)
		}
		time.Sleep(2 * killWait)
		t.Fatalf("the helper was not killed within %s of its pause", 2*killWait)
	}}
	_, err = newRunner(t, e, withToken, step).Apply(ctx, []string{exactbirths.StepID}, migrate.ApplyOptions{})
	t.Fatalf("the helper's apply returned instead of pausing for the kill: %v", err)
}

// notDrained returns the census's refusal err carries, failing t when it
// carries none.
func notDrained(t *testing.T, err error) *exactbirths.NotDrainedError {
	t.Helper()
	var nd *exactbirths.NotDrainedError
	if !errors.As(err, &nd) || !errors.Is(err, exactbirths.ErrNotDrained) {
		t.Fatalf("err = %v, want the census's refusal (ErrNotDrained)", err)
	}
	return nd
}

// offenders renders a refusal's offenders as kind:name pairs.
func offenders(nd *exactbirths.NotDrainedError) []string {
	out := make([]string, len(nd.Offenders))
	for i, o := range nd.Offenders {
		out[i] = string(o.Kind) + ":" + o.Name
	}
	return out
}
