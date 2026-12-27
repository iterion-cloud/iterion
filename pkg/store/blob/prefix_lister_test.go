package blob

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/store"
)

// requestLog records every request a gateway serves, method and query, so a
// test sees what a listing sent.
type requestLog struct {
	mu   sync.Mutex
	next http.Handler
	seen []string
}

func (l *requestLog) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	l.mu.Lock()
	l.seen = append(l.seen, r.Method+" "+r.URL.Query().Get("list-type"))
	l.mu.Unlock()
	l.next.ServeHTTP(w, r)
}

func (l *requestLog) requests() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.seen)
}

// newLoggedS3 is a fake gateway whose requests are recorded, and the real
// client over it.
func newLoggedS3(t *testing.T) (*fakeS3, *requestLog, *S3Client) {
	t.Helper()
	f := &fakeS3{bucket: "b", objects: map[string][]byte{}, putContentTypes: map[string]string{}}
	log := &requestLog{next: f}
	srv := httptest.NewServer(log)
	t.Cleanup(srv.Close)
	return f, log, newTestS3Client(t, srv.URL, "b")
}

// ListPrefix lists the first keys under the prefix in key order and says
// whether more follow, over one page or several, behind a gateway that
// honours the page size it is asked for or not; a key that shares the
// prefix minus its slash is not under it; and the listing sends
// ListObjectsV2 requests alone.
func TestS3ListPrefixListsTheFirstKeysAndSaysWhetherMoreFollow(t *testing.T) {
	ctx := context.Background()
	own := []string{"run-data-v1/f2/r/b/a", "run-data-v1/f2/r/b/b", "run-data-v1/f2/r/b/c", "run-data-v1/f2/r/b/d", "run-data-v1/f2/r/b/e"}
	for _, pageSize := range []int{0, 1, 2} {
		t.Run(fmt.Sprintf("page size %d", pageSize), func(t *testing.T) {
			f, log, c := newLoggedS3(t)
			f.setPageSize(pageSize)
			seed(f, own...)
			seed(f, "run-data-v10/f2/r/b/a", "artifacts/r/n/0.json", "zzz")
			for _, tc := range []struct {
				limit int
				keys  []string
				more  bool
			}{
				{1, own[:1], true},
				{3, own[:3], true},
				{4, own[:4], true},
				{5, own, false},
				{20, own, false},
			} {
				keys, more, err := c.ListPrefix(ctx, "run-data-v1/", tc.limit)
				if err != nil || !slices.Equal(keys, tc.keys) || more != tc.more {
					t.Fatalf("ListPrefix(run-data-v1/, %d) = %v, more %v, %v; want %v, more %v", tc.limit, keys, more, err, tc.keys, tc.more)
				}
			}
			if keys, more, err := c.ListPrefix(ctx, "artifacts-v2/", 20); err != nil || len(keys) != 0 || more {
				t.Fatalf("ListPrefix of an empty root = %v, more %v, %v; want nothing", keys, more, err)
			}
			for _, r := range log.requests() {
				if r != "GET 2" {
					t.Fatalf("the listings sent %v, want ListObjectsV2 requests alone", log.requests())
				}
			}
			if len(f.keys()) != len(own)+3 {
				t.Fatalf("the bucket holds %v after the listings, want what was seeded", f.keys())
			}
		})
	}
}

// A limit as large as an int holds lists every key under the prefix and says
// none follow, over one page or several: ListPrefix adds nothing to such a
// limit, so it neither overflows nor panics.
func TestS3ListPrefixTakesTheLargestLimits(t *testing.T) {
	ctx := context.Background()
	own := []string{"run-data-v1/f2/r/b/a", "run-data-v1/f2/r/b/b", "run-data-v1/f2/r/b/c"}
	for _, pageSize := range []int{0, 1} {
		f, log, c := newLoggedS3(t)
		f.setPageSize(pageSize)
		seed(f, own...)
		seed(f, "run-data-v10/f2/r/b/a", "zzz")
		for _, limit := range []int{math.MaxInt32, math.MaxInt - 1, math.MaxInt} {
			func() {
				defer func() {
					if r := recover(); r != nil {
						t.Fatalf("ListPrefix(run-data-v1/, %d) with page size %d panicked: %v", limit, pageSize, r)
					}
				}()
				keys, more, err := c.ListPrefix(ctx, "run-data-v1/", limit)
				if err != nil || !slices.Equal(keys, own) || more {
					t.Fatalf("ListPrefix(run-data-v1/, %d) with page size %d = %v, more %v, %v; want every key, none following", limit, pageSize, keys, more, err)
				}
			}()
		}
		for _, r := range log.requests() {
			if r != "GET 2" {
				t.Fatalf("the listings sent %v, want ListObjectsV2 requests alone", log.requests())
			}
		}
	}
}

// A listing ListPrefix cannot trust fails it: a refused listing, a refused
// continuation, a key outside the prefix — whether it would be kept or
// falls past the limit on a page read —, a truncated page without a token
// and a gateway repeating its token. A census reads none of them as empty.
func TestS3ListPrefixRefusesAListingItCannotTrust(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name  string
		setup func(f *fakeS3)
		keys  []string
		limit int
		want  string
		is    error
	}{
		{"a refused listing", func(f *fakeS3) { f.set(&f.refuseLists, true) }, []string{"tools-v2/r/u/input"}, 20, "AccessDenied", nil},
		{"a refused continuation", func(f *fakeS3) { f.setPageSize(1); f.set(&f.refuseContinuations, true) },
			[]string{"tools-v2/r/u/input", "tools-v2/r/u/output", "tools-v2/s/u/input"}, 20, "AccessDenied", nil},
		{"a key outside the prefix, sorting first", func(f *fakeS3) { f.set(&f.ignorePrefix, true) },
			[]string{"tools-v2/r/u/input", "attachments/r/a/f.txt"}, 20, "", ErrListingOutsidePrefix},
		{"a key outside the prefix, past the limit on the page read", func(f *fakeS3) { f.set(&f.ignorePrefix, true) },
			[]string{"tools-v2/r/u/input", "tools-v2/r/u/output", "tools-v2/s/u/input", "zzz/other"}, 1, "", ErrListingOutsidePrefix},
		{"a truncated page without a token", func(f *fakeS3) { f.setPageSize(1); f.set(&f.dropContinuationToken, true) },
			[]string{"tools-v2/r/u/input", "tools-v2/r/u/output", "tools-v2/s/u/input"}, 20, "without a continuation token", nil},
		{"a gateway repeating its token", func(f *fakeS3) { f.setPageSize(1); f.set(&f.stuckToken, true) },
			[]string{"tools-v2/r/u/input", "tools-v2/r/u/output"}, 20, "repeated the continuation token", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, srv := newFakeS3(t, "b")
			c := newTestS3Client(t, srv.URL, "b")
			seed(f, tc.keys...)
			tc.setup(f)
			var keys []string
			var more bool
			var err error
			within(t, 10*time.Second, tc.name, func() { keys, more, err = c.ListPrefix(ctx, "tools-v2/", tc.limit) })
			if err == nil || (tc.is != nil && !errors.Is(err, tc.is)) || !strings.Contains(err.Error(), tc.want) || keys != nil || more {
				t.Fatalf("ListPrefix behind %s = %v, more %v, %v; want no key and an error (%q, %v)", tc.name, keys, more, err, tc.want, tc.is)
			}
			if strings.Contains(err.Error(), "attachments/r/a") || strings.Contains(err.Error(), "zzz/other") {
				t.Fatalf("the error quotes a key outside the listing: %v", err)
			}
		})
	}
	t.Run("a limit that is not positive", func(t *testing.T) {
		f, log, c := newLoggedS3(t)
		seed(f, "tools-v2/r/u/input")
		for _, limit := range []int{0, -1} {
			if keys, more, err := c.ListPrefix(ctx, "tools-v2/", limit); err == nil || keys != nil || more {
				t.Fatalf("ListPrefix with limit %d = %v, more %v, %v; want it refused", limit, keys, more, err)
			}
		}
		if got := log.requests(); len(got) != 0 {
			t.Fatalf("a refused limit sent %v, want no request", got)
		}
	})
}

// Bucket names the bucket by its endpoint and name, without the user info,
// query or fragment an endpoint may carry, and NewS3 names its client so.
func TestS3BucketNamesTheBucketByWhereItIs(t *testing.T) {
	for _, tc := range []struct{ endpoint, want string }{
		{"", "s3://b"},
		{"https://minio.example:9000", "https://minio.example:9000/b"},
		{"https://minio.example:9000/", "https://minio.example:9000/b"},
		{"https://user:secret@minio.example:9000/base/?token=hidden#frag", "https://minio.example:9000/base/b"},
		{"minio.example:9000", "b at an endpoint that is not an absolute URL"},
		{"://broken", "b at an endpoint that is not an absolute URL"},
	} {
		if got := bucketLocation(tc.endpoint, "b"); got != tc.want {
			t.Errorf("bucketLocation(%q, b) = %q, want %q", tc.endpoint, got, tc.want)
		}
	}
	_, srv := newFakeS3(t, "b")
	if got, want := newTestS3Client(t, srv.URL, "b").Bucket(), srv.URL+"/b"; got != want {
		t.Fatalf("NewS3(...).Bucket() = %q, want %q", got, want)
	}
}

// ExactRoots are the roots the exact key builders write under, derived from
// them in order: the incarnation scope's prefix, which every scoped key
// starts with, then the format-2 root of the artifacts and of each run
// object domain. No historical key, format 1's, lies under one of them.
func TestExactRootsAreTheRootsTheExactKeyBuildersWrite(t *testing.T) {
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
	root := func(key string) string { first, _, _ := strings.Cut(key, "/"); return first + "/" }

	artifact := must(artifactKey("RUNX", "n", 0))
	objects := []string{
		must(attachmentKey("RUNX", "a", "f.txt")),
		must(toolBlobKey("RUNX", "u", "input")),
		must(backendSessionKey("RUNX", "s")),
		must(runFileKey("RUNX", "f.txt")),
	}
	incarnation := root(must(scope.BlobPrefix()))
	derived := []string{incarnation, root(must(artifactKeyForFormat(int(store.ExactValueFormat), "RUNX", "n", 0)))}
	scoped := []string{must(scopedRunDataKey(scope, "RUNX", artifact)), must(IRBlobKeyForScope(scope, "RUNX"))}
	for _, key := range objects {
		derived = append(derived, root(runObjectKeyForFormat(store.ExactValueFormat, key)))
		scoped = append(scoped, must(scopedRunDataKey(scope, "RUNX", key)))
	}
	if !slices.Equal(derived, ExactRoots()) {
		t.Fatalf("the exact key builders write under %v, ExactRoots says %v", derived, ExactRoots())
	}
	for _, key := range scoped {
		if root(key) != incarnation {
			t.Errorf("the scoped key %s is not under %s", key, incarnation)
		}
	}
	historical := append([]string{artifact, must(irBlobKey("RUNX")), must(uploadKey("u", "f.txt")),
		must(artifactKeyForFormat(int(store.LegacyValueFormat), "RUNX", "n", 0)),
		must(AttachmentKeyForFormat(int(store.LegacyValueFormat), "RUNX", "a", "f.txt"))}, objects...)
	for _, key := range historical {
		for _, r := range ExactRoots() {
			if strings.HasPrefix(key, r) {
				t.Errorf("the historical key %s lies under the exact root %s", key, r)
			}
		}
	}
	for _, r := range ExactRoots() {
		if !strings.HasSuffix(r, "/") || strings.Count(r, "/") != 1 {
			t.Errorf("the exact root %q is not one segment and its slash", r)
		}
	}
}
