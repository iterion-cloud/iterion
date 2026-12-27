package main

import (
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"

	iterconfig "github.com/iterion-cloud/iterion/pkg/config"
	"github.com/iterion-cloud/iterion/pkg/migrate"
	"github.com/iterion-cloud/iterion/pkg/migrate/epoch"
	"github.com/iterion-cloud/iterion/pkg/store"
)

type emptyBucketReader struct{}

func (emptyBucketReader) Bucket() string { return "s3://empty" }
func (emptyBucketReader) ListPrefix(context.Context, string, int) ([]string, bool, error) {
	return nil, false, nil
}

// bucketOpenings records what the bucket binder opened and closed.
type bucketOpenings struct {
	opened, closed int
	err            error
}

func (o *bucketOpenings) bucket() migrateEpochBucket {
	return migrateEpochBucket{open: func(context.Context) (migrate.BucketReader, func(), error) {
		o.opened++
		if o.err != nil {
			return nil, nil, o.err
		}
		return emptyBucketReader{}, func() { o.closed++ }, nil
	}}
}

// `migrate epoch` binds on a Mongo store the bucket a selected step lists
// (BucketScan), at --census, --apply and --resume, once; neither at
// --verify or --abort, nor for steps that list none, nor on a filesystem
// store. With no bucket configured it records why, and opens nothing.
func TestMigrateEpochBindsTheBucketTheStepsList(t *testing.T) {
	ctx := context.Background()
	scans := requirementsOnly{migrate.Requirements{FleetEmpty: true, QueueDrain: true, BucketScan: true}}
	drains := requirementsOnly{migrate.Requirements{FleetEmpty: true, QueueDrain: true}}
	plain := requirementsOnly{}
	for _, tc := range []struct {
		name  string
		mode  string
		fs    bool
		steps []migrate.Step
		bound bool
	}{
		{name: "census of a step that lists the bucket", mode: "census", steps: []migrate.Step{scans}, bound: true},
		{name: "apply of a step that lists the bucket", mode: "apply", steps: []migrate.Step{plain, scans}, bound: true},
		{name: "resume of a step that lists the bucket", mode: "resume", steps: []migrate.Step{scans, drains}, bound: true},
		{name: "census of steps that list none", mode: "census", steps: []migrate.Step{drains, plain}},
		{name: "verify", mode: "verify", steps: []migrate.Step{scans}},
		{name: "abort", mode: "abort", steps: []migrate.Step{scans}},
		{name: "a filesystem store", mode: "census", fs: true, steps: []migrate.Step{scans}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var h *migrate.Handles
			if tc.fs {
				var err error
				if h, err = migrate.OpenFS(t.TempDir()); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = h.Close() })
			} else {
				h = mongoShapedHandles(t)
			}
			var o bucketOpenings
			closeBucket, err := bindMigrateEpochBucket(ctx, tc.mode, h, tc.steps, o.bucket())
			if err != nil {
				t.Fatal(err)
			}
			if got, want := o.opened, map[bool]int{true: 1}[tc.bound]; got != want {
				t.Fatalf("the bucket was opened %d time(s), want %d", got, want)
			}
			if bound := h.Source().Bucket != nil; bound != tc.bound {
				t.Fatalf("the census source carries a bucket lister: %v, want %v", bound, tc.bound)
			}
			if bound := h.Target().Source.Bucket != nil; bound != tc.bound {
				t.Fatalf("the apply's source carries a bucket lister: %v, want %v", bound, tc.bound)
			}
			if h.Source().NoBucket != "" {
				t.Fatalf("the source records no bucket configured (%q) beside a configured one", h.Source().NoBucket)
			}
			closeBucket()
			if o.closed != o.opened {
				t.Fatalf("closed %d of the %d lister(s) opened", o.closed, o.opened)
			}
		})
	}

	t.Run("no bucket configured", func(t *testing.T) {
		h := mongoShapedHandles(t)
		h.WithBucket(emptyBucketReader{})
		closeBucket, err := bindMigrateEpochBucket(ctx, "census", h, []migrate.Step{scans}, s3MigrateEpochBucket(iterconfig.S3Config{Endpoint: "http://127.0.0.1:1"}))
		if err != nil {
			t.Fatal(err)
		}
		closeBucket()
		for name, src := range map[string]migrate.Source{"census": h.Source(), "apply": h.Target().Source} {
			if src.Bucket != nil || src.NoBucket != "ITERION_S3_BUCKET is not set" {
				t.Fatalf("the %s source carries lister %v, no-bucket %q; want no lister and why none is configured", name, src.Bucket, src.NoBucket)
			}
		}
	})

	t.Run("a bucket that does not open", func(t *testing.T) {
		h := mongoShapedHandles(t)
		boom := errors.New("no credentials")
		o := bucketOpenings{err: boom}
		if _, err := bindMigrateEpochBucket(ctx, "census", h, []migrate.Step{scans}, o.bucket()); !errors.Is(err, boom) {
			t.Fatalf("bind: %v, want the opener's error", err)
		}
		if h.Source().Bucket != nil || h.Source().NoBucket != "" {
			t.Fatalf("a bucket that did not open left lister %v, no-bucket %q bound", h.Source().Bucket, h.Source().NoBucket)
		}
	})
}

// The exact-births step, registered in the iterion_exact build, is one the
// binder lists the bucket for; a release build does not register it.
func TestMigrateEpochBindsTheBucketForTheExactBirthsStep(t *testing.T) {
	reg, err := epoch.Registry()
	if err != nil {
		t.Fatal(err)
	}
	steps, err := reg.Select([]string{"exact-births"})
	if !store.ExactQualificationBuild() {
		if err == nil {
			t.Fatalf("a release build selects %v as exact-births, want it unregistered", steps)
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	var o bucketOpenings
	closeBucket, err := bindMigrateEpochBucket(context.Background(), "census", mongoShapedHandles(t), steps, o.bucket())
	if err != nil {
		t.Fatal(err)
	}
	closeBucket()
	if o.opened != 1 || o.closed != 1 {
		t.Fatalf("the binder opened the bucket %d time(s) and closed it %d for exact-births, want each once", o.opened, o.closed)
	}
}

// The cloud binding lists the bucket the configuration names, through the
// S3 client, read-only: it names the bucket by its endpoint, lists what the
// gateway holds under a prefix and sends ListObjectsV2 requests alone.
func TestMigrateEpochListsTheConfiguredBucket(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimSuffix(r.URL.Path, "/")
		mu.Lock()
		seen = append(seen, r.Method+" "+path+" "+r.URL.Query().Get("list-type"))
		mu.Unlock()
		if r.Method != http.MethodGet || path != "/epoch-bucket" || r.URL.Query().Get("list-type") != "2" {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		prefix := r.URL.Query().Get("prefix")
		w.Header().Set("Content-Type", "application/xml")
		_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?><ListBucketResult><Name>epoch-bucket</Name><Prefix>%s</Prefix><KeyCount>1</KeyCount><IsTruncated>false</IsTruncated><Contents><Key>%sf2/r1/b1/events</Key><Size>1</Size></Contents></ListBucketResult>`, prefix, prefix)
	}))
	t.Cleanup(gw.Close)
	b := s3MigrateEpochBucket(iterconfig.S3Config{Endpoint: gw.URL, Region: "us-east-1", Bucket: "epoch-bucket", UsePathStyle: true, AccessKeyID: "fixture", SecretAccessKey: "fixture"})
	if b.open == nil || b.none != "" {
		t.Fatalf("a configured bucket binds no lister (none %q)", b.none)
	}
	reader, closeReader, err := b.open(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer closeReader()
	if got, want := reader.Bucket(), gw.URL+"/epoch-bucket"; got != want {
		t.Fatalf("the lister names the bucket %q, want %q", got, want)
	}
	keys, more, err := reader.ListPrefix(context.Background(), "run-data-v1/", 20)
	if err != nil || !slices.Equal(keys, []string{"run-data-v1/f2/r1/b1/events"}) || more {
		t.Fatalf("ListPrefix = %v, more %v, %v; want the gateway's one key", keys, more, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(seen, []string{"GET /epoch-bucket 2"}) {
		t.Fatalf("the lister sent %v, want one ListObjectsV2 request", seen)
	}
}

// runMigrateEpoch binds what the selected steps read, each from the
// configuration: the queue's readers and the bucket's lister, once each.
func TestRunMigrateEpochBindsTheQueueAndTheBucketFromTheConfiguration(t *testing.T) {
	src, err := os.ReadFile("migrate_epoch.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "migrate_epoch.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	calls := map[string]int{}
	for _, d := range file.Decls {
		fd, ok := d.(*ast.FuncDecl)
		if !ok || fd.Name.Name != "runMigrateEpoch" || fd.Body == nil {
			continue
		}
		ast.Inspect(fd.Body, func(n ast.Node) bool {
			if call, ok := n.(*ast.CallExpr); ok {
				if name := types.ExprString(call.Fun); strings.HasPrefix(name, "bindMigrateEpoch") {
					calls[types.ExprString(call)]++
				}
			}
			return true
		})
	}
	want := map[string]int{
		"bindMigrateEpochQueue(ctx, mode, handles, steps, natsMigrateEpochQueue(natsConfig(cfg, nil)))": 1,
		"bindMigrateEpochBucket(ctx, mode, handles, steps, s3MigrateEpochBucket(cfg.S3))":               1,
	}
	if len(calls) != len(want) {
		t.Fatalf("runMigrateEpoch binds %v, want %v", calls, want)
	}
	for call, n := range want {
		if calls[call] != n {
			t.Fatalf("runMigrateEpoch binds %v, want %v", calls, want)
		}
	}
}
