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
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	iterconfig "github.com/iterion-cloud/iterion/pkg/config"
	"github.com/iterion-cloud/iterion/pkg/migrate"
	"github.com/iterion-cloud/iterion/pkg/migrate/epoch"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/blob"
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
// configuration: the queue's readers and the bucket's lister, once each,
// each in a statement of its own body, unconditional, that comes before
// the first statement calling the runner, so every census, apply and resume
// it drives reads the handles bound. Nothing undoes a binding before the
// runner reads it: runMigrateEpoch uses cfg, handles and runner exactly as
// listed, so a rebinding (Handles.WithBucket, WithoutBucket, WithQueue), a
// reassignment, a field written or a hand-off to another function is a use
// the list lacks; and migrateEpochRunner uses its handles only as the
// runner's Handles.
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
	bodies := map[string]*ast.BlockStmt{}
	for _, d := range file.Decls {
		if fd, ok := d.(*ast.FuncDecl); ok && fd.Recv == nil && fd.Body != nil {
			bodies[fd.Name.Name] = fd.Body
		}
	}
	for _, name := range []string{"runMigrateEpoch", "migrateEpochRunner"} {
		if bodies[name] == nil {
			t.Fatalf("migrate_epoch.go declares no function %s", name)
		}
	}
	calls := map[string]int{}
	// at is the index, in runMigrateEpoch's body, of the statement each
	// binder call is, or -1 for a call nested in another statement.
	at := map[string]int{}
	firstRun := -1
	for i, stmt := range bodies["runMigrateEpoch"].List {
		ast.Inspect(stmt, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			if sel, ok := call.Fun.(*ast.SelectorExpr); ok && firstRun < 0 {
				if recv, ok := sel.X.(*ast.Ident); ok && recv.Name == "runner" {
					firstRun = i
				}
			}
			if name := types.ExprString(call.Fun); strings.HasPrefix(name, "bindMigrateEpoch") {
				key := types.ExprString(call)
				calls[key]++
				at[key] = -1
				if as, ok := stmt.(*ast.AssignStmt); ok && len(as.Rhs) == 1 && as.Rhs[0] == call {
					at[key] = i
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
	if firstRun < 0 {
		t.Fatal("runMigrateEpoch calls no method of runner")
	}
	for call := range want {
		if at[call] < 0 {
			t.Fatalf("runMigrateEpoch makes %s inside another statement, want it a statement of its body, run whatever the mode", call)
		}
		if at[call] >= firstRun {
			t.Fatalf("runMigrateEpoch makes %s at statement %d, at or after statement %d, the first to call the runner: the census, apply or resume reads handles it binds too late", call, at[call], firstRun)
		}
	}
	uses := map[string]int{
		"cfg := iterconfig.Load":            1,
		"applyMajorityTimeouts(cfg)":        1,
		"openMigrateEpochTarget(cfg)":       1,
		"handles := openMigrateEpochTarget": 1,
		"bindMigrateEpochQueue(handles)":    1,
		"natsConfig(cfg)":                   1,
		"bindMigrateEpochBucket(handles)":   1,
		"s3MigrateEpochBucket(cfg.S3)":      1,
		"runner := migrateEpochRunner":      1,
		"migrateEpochRunner(handles)":       1,
		"runner.Census":                     1,
		"runner.CensusItems":                1,
		"runner.Apply":                      2,
		"runner.Verify":                     1,
		"runner.Abort":                      1,
		"handles.Backend":                   1,
		"handles.Location":                  1,
		"runner.Unknown":                    1,
	}
	if d := usesDiff(identUses(bodies["runMigrateEpoch"], "cfg", "handles", "runner"), uses); d != "" {
		t.Fatalf("runMigrateEpoch: %s: a use the list lacks can rebind, replace or reconfigure what the binders bound before the census, apply or resume reads it", d)
	}
	if d := usesDiff(identUses(bodies["migrateEpochRunner"], "handles"), map[string]int{"Handles: handles": 1}); d != "" {
		t.Fatalf("migrateEpochRunner: %s: the runner reads handles other than those the binders bound", d)
	}
}

// identUses counts the uses in body of the identifiers names, each described
// by describeUse; a selector's field or method name is not a use.
func identUses(body *ast.BlockStmt, names ...string) map[string]int {
	uses := map[string]int{}
	var path []ast.Node
	ast.Inspect(body, func(n ast.Node) bool {
		if n == nil {
			path = path[:len(path)-1]
			return false
		}
		if id, ok := n.(*ast.Ident); ok && slices.Contains(names, id.Name) {
			if sel, ok := path[len(path)-1].(*ast.SelectorExpr); !ok || sel.Sel != id {
				uses[describeUse(id, path)]++
			}
		}
		path = append(path, n)
		return true
	})
	return uses
}

// describeUse names the use of id under path, its ancestors outermost
// first, by the innermost of: the method it calls ("runner.Census"), the
// call it is an argument of ("bindMigrateEpochBucket(handles)"), the field
// it is the value of ("Handles: handles"), the assignment it is a target of
// ("handles := openMigrateEpochTarget", "cfg.S3 = iterconfig.S3Config{}")
// or is assigned by ("h := handles"), or else the statement it sits in.
func describeUse(id *ast.Ident, path []ast.Node) string {
	var child ast.Node = id
	for i := len(path) - 1; i >= 0; i-- {
		switch p := path[i].(type) {
		case *ast.CallExpr:
			if child == p.Fun {
				return types.ExprString(p.Fun)
			}
			return types.ExprString(p.Fun) + "(" + types.ExprString(child.(ast.Expr)) + ")"
		case *ast.KeyValueExpr:
			return types.ExprString(p.Key) + ": " + types.ExprString(p.Value)
		case *ast.AssignStmt:
			if j := slices.Index(p.Lhs, child.(ast.Expr)); j >= 0 {
				rhs := p.Rhs[0]
				if len(p.Rhs) == len(p.Lhs) {
					rhs = p.Rhs[j]
				}
				by := types.ExprString(rhs)
				if call, ok := rhs.(*ast.CallExpr); ok {
					by = types.ExprString(call.Fun)
				}
				return types.ExprString(p.Lhs[j]) + " " + p.Tok.String() + " " + by
			}
			lhs := make([]string, len(p.Lhs))
			for j, l := range p.Lhs {
				lhs[j] = types.ExprString(l)
			}
			return strings.Join(lhs, ", ") + " " + p.Tok.String() + " " + types.ExprString(child.(ast.Expr))
		case ast.Stmt:
			if e, ok := child.(ast.Expr); ok {
				return fmt.Sprintf("%T holding %s", p, types.ExprString(e))
			}
			return fmt.Sprintf("%T holding %s", p, id.Name)
		}
		child = path[i]
	}
	return "outside any statement: " + id.Name
}

// usesDiff lists, sorted, every use whose count in got differs from want's.
func usesDiff(got, want map[string]int) string {
	var out []string
	for use := range got {
		if got[use] != want[use] {
			out = append(out, fmt.Sprintf("%q used %d time(s), want %d", use, got[use], want[use]))
		}
	}
	for use := range want {
		if _, ok := got[use]; !ok {
			out = append(out, fmt.Sprintf("%q used 0 time(s), want %d", use, want[use]))
		}
	}
	slices.Sort(out)
	return strings.Join(out, "; ")
}

// The cloud binding hands the census and the apply the bucket's listing
// alone: the lister they list through carries the two methods of
// migrate.BucketReader and none of the S3 client's, so no step reaches a
// write, a delete or a run sweep through a type assertion; and it lists
// through ListObjectsV2 requests alone.
func TestMigrateEpochHandsTheStepsTheBucketsListingAlone(t *testing.T) {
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
	h := mongoShapedHandles(t)
	scans := requirementsOnly{migrate.Requirements{FleetEmpty: true, QueueDrain: true, BucketScan: true}}
	closeBucket, err := bindMigrateEpochBucket(context.Background(), "census", h, []migrate.Step{scans},
		s3MigrateEpochBucket(iterconfig.S3Config{Endpoint: gw.URL, Region: "us-east-1", Bucket: "epoch-bucket", UsePathStyle: true, AccessKeyID: "fixture", SecretAccessKey: "fixture"}))
	if err != nil {
		t.Fatal(err)
	}
	defer closeBucket()
	readerMethods := reflect.TypeFor[migrate.BucketReader]().NumMethod()
	for name, src := range map[string]migrate.Source{"census": h.Source(), "apply": h.Target().Source} {
		if src.Bucket == nil {
			t.Fatalf("the %s source carries no bucket lister", name)
		}
		if _, ok := src.Bucket.(blob.Client); ok {
			t.Fatalf("the %s source's bucket lister (%T) is a blob.Client: a step reaches the bucket's writes through it", name, src.Bucket)
		}
		if n := reflect.TypeOf(src.Bucket).NumMethod(); n != readerMethods {
			t.Fatalf("the %s source's bucket lister (%T) carries %d methods, want the %d of migrate.BucketReader", name, src.Bucket, n, readerMethods)
		}
		if got, want := src.Bucket.Bucket(), gw.URL+"/epoch-bucket"; got != want {
			t.Fatalf("the %s source's lister names the bucket %q, want %q", name, got, want)
		}
		keys, more, err := src.Bucket.ListPrefix(context.Background(), "run-data-v1/", 20)
		if err != nil || !slices.Equal(keys, []string{"run-data-v1/f2/r1/b1/events"}) || more {
			t.Fatalf("the %s source's ListPrefix = %v, more %v, %v; want the gateway's one key", name, keys, more, err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(seen, []string{"GET /epoch-bucket 2", "GET /epoch-bucket 2"}) {
		t.Fatalf("the listers sent %v, want one ListObjectsV2 request each", seen)
	}
}
