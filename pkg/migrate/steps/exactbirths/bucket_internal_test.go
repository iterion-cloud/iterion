package exactbirths

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/migrate"
	"github.com/iterion-cloud/iterion/pkg/store/blob"
)

// stubBucket answers each root's listing from a fixed table, recording what
// it was asked.
type stubBucket struct {
	name  string
	keys  map[string][]string
	more  map[string]bool
	err   error
	asked []string
}

func (b *stubBucket) Bucket() string { return b.name }

func (b *stubBucket) ListPrefix(_ context.Context, prefix string, limit int) ([]string, bool, error) {
	b.asked = append(b.asked, prefix+" "+strings.Repeat("#", limit))
	if b.err != nil {
		return nil, false, b.err
	}
	return slices.Clone(b.keys[prefix]), b.more[prefix], nil
}

func mongoSource(b migrate.BucketReader, none string) migrate.Source {
	return migrate.Source{Backend: migrate.BackendMongo, Bucket: b, NoBucket: none}
}

func bucketFingerprint(t *testing.T, src migrate.Source) string {
	t.Helper()
	fp := migrate.NewFingerprint(StepID)
	if _, _, err := bucketObjects(context.Background(), src, fp); err != nil {
		t.Fatal(err)
	}
	return fp.Sum()
}

// The census asks for the first 20 keys of each exact root, once, in the
// order of the roots; and an empty bucket passes with a note naming it and
// its empty roots.
func TestTheBucketReadListsTheFirstTwentyKeysOfEachExactRoot(t *testing.T) {
	b := &stubBucket{name: "s3://b"}
	got, notes, err := bucketObjects(context.Background(), mongoSource(b, ""), migrate.NewFingerprint(StepID))
	if err != nil || len(got) != 0 {
		t.Fatalf("an empty bucket: %+v, %v; want no offender", got, err)
	}
	want := []string{}
	for _, r := range []string{"run-data-v1/", "artifacts-v2/", "attachments-v2/", "tools-v2/", "sessions-v2/", "runfiles-v2/"} {
		want = append(want, r+" "+strings.Repeat("#", 20))
	}
	if !slices.Equal(b.asked, want) {
		t.Fatalf("the census asked %v, want %v", b.asked, want)
	}
	if len(notes) != 1 || notes[0] != "object-storage bucket s3://b: no object under run-data-v1/, artifacts-v2/, attachments-v2/, tools-v2/, sessions-v2/, runfiles-v2/" {
		t.Fatalf("notes = %q, want the bucket and its empty roots named", notes)
	}
}

// Every root holding a key is named, in the order of the roots, its keys
// sorted, a marker when more follow; a root holding none is not.
func TestTheBucketReadNamesEveryRootHoldingAnObject(t *testing.T) {
	b := &stubBucket{name: "s3://b",
		keys: map[string][]string{"tools-v2/": {"tools-v2/r/u/output", "tools-v2/r/u/input"}, "run-data-v1/": {"run-data-v1/f2/r/b/events"}},
		more: map[string]bool{"tools-v2/": true}}
	got, notes, err := bucketObjects(context.Background(), mongoSource(b, ""), migrate.NewFingerprint(StepID))
	if err != nil {
		t.Fatal(err)
	}
	want := []Offender{
		{Kind: OffenderObject, Name: "run-data-v1/", Detail: "1 object(s): run-data-v1/f2/r/b/events"},
		{Kind: OffenderObject, Name: "tools-v2/", Detail: "the first 2 object(s): tools-v2/r/u/input, tools-v2/r/u/output, and more"},
	}
	if !slices.Equal(got, want) || len(notes) != 0 {
		t.Fatalf("offenders = %+v, notes %q; want %+v and no note", got, notes, want)
	}
}

// What the census cannot vouch for refuses it: no lister bound and no
// record that none is configured, a listing that fails, and a listing that
// answers what was not asked — more keys than the bound, a key outside the
// root, more keys said to follow none. Each alone.
func TestTheBucketReadRefusesWhatItCannotVouchFor(t *testing.T) {
	boom := errors.New("listing refused")
	for _, tc := range []struct {
		name string
		src  migrate.Source
		want string
		is   error
	}{
		{"no lister bound", mongoSource(nil, ""), "no bucket lister is bound", nil},
		{"a listing that fails", mongoSource(&stubBucket{name: "s3://b", err: boom}, ""), "under run-data-v1/", boom},
		{"more keys than asked", mongoSource(&stubBucket{name: "s3://b", keys: map[string][]string{"artifacts-v2/": strings.Split(strings.Repeat("artifacts-v2/k,", 21), ",")[:21]}}, ""),
			"21 keys listed, 20 asked for", nil},
		{"a key outside the root", mongoSource(&stubBucket{name: "s3://b", keys: map[string][]string{"sessions-v2/": {"sessions/r/s"}}}, ""),
			"the listing answered a key outside it", nil},
		{"more keys said to follow none", mongoSource(&stubBucket{name: "s3://b", more: map[string]bool{"runfiles-v2/": true}}, ""),
			"more keys follow, none listed", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, notes, err := bucketObjects(context.Background(), tc.src, migrate.NewFingerprint(StepID))
			if err == nil || errors.Is(err, ErrNotDrained) || !strings.Contains(err.Error(), tc.want) || (tc.is != nil && !errors.Is(err, tc.is)) || got != nil || notes != nil {
				t.Fatalf("%s: %+v, %q, %v; want the census refused (%q)", tc.name, got, notes, err, tc.want)
			}
		})
	}
}

// A configuration that names no bucket passes, a note saying so and why,
// and nothing is listed.
func TestTheBucketReadOfNoBucketConfiguredPassesWithItsNote(t *testing.T) {
	got, notes, err := bucketObjects(context.Background(), mongoSource(nil, "ITERION_S3_BUCKET is not set"), migrate.NewFingerprint(StepID))
	if err != nil || got != nil {
		t.Fatalf("no bucket configured: %+v, %v; want it to pass", got, err)
	}
	if !slices.Equal(notes, []string{"object-storage bucket: none configured (ITERION_S3_BUCKET is not set), so no object is listed"}) {
		t.Fatalf("notes = %q, want the configuration's reason said", notes)
	}
}

// The fingerprint folds the bucket listed and what it held, whatever order
// the lister answers in: another bucket, a bucket said unconfigured, a key
// or a more marker moves it.
func TestTheBucketFingerprintFollowsWhatTheListerRead(t *testing.T) {
	empty := func(name string) *stubBucket { return &stubBucket{name: name} }
	base := bucketFingerprint(t, mongoSource(empty("s3://b"), ""))
	if got := bucketFingerprint(t, mongoSource(empty("s3://b"), "")); got != base {
		t.Fatal("the fingerprint of the same empty bucket moved")
	}
	ab := &stubBucket{name: "s3://b", keys: map[string][]string{"tools-v2/": {"tools-v2/a", "tools-v2/b"}}}
	ba := &stubBucket{name: "s3://b", keys: map[string][]string{"tools-v2/": {"tools-v2/b", "tools-v2/a"}}}
	if bucketFingerprint(t, mongoSource(ab, "")) != bucketFingerprint(t, mongoSource(ba, "")) {
		t.Fatal("the fingerprint depends on the order the lister answers in")
	}
	for name, src := range map[string]migrate.Source{
		"another bucket":                 mongoSource(empty("s3://other"), ""),
		"no bucket configured":           mongoSource(nil, "ITERION_S3_BUCKET is not set"),
		"a key under a root":             mongoSource(&stubBucket{name: "s3://b", keys: map[string][]string{"tools-v2/": {"tools-v2/a"}}}, ""),
		"a key under another root":       mongoSource(&stubBucket{name: "s3://b", keys: map[string][]string{"sessions-v2/": {"sessions-v2/a"}}}, ""),
		"more keys following a root's":   mongoSource(&stubBucket{name: "s3://b", keys: map[string][]string{"tools-v2/": {"tools-v2/a"}}, more: map[string]bool{"tools-v2/": true}}, ""),
		"no bucket configured, elsewise": mongoSource(nil, "the deployment keeps no object"),
	} {
		if got := bucketFingerprint(t, src); got == base {
			t.Errorf("%s: the fingerprint did not move", name)
		}
	}
	if bucketFingerprint(t, mongoSource(nil, "ITERION_S3_BUCKET is not set")) == bucketFingerprint(t, mongoSource(nil, "the deployment keeps no object")) {
		t.Error("two reasons for no bucket fingerprint alike")
	}
}

// mapBucket is a lister whose value is a map, so a nil one is a typed nil
// that is not a pointer.
type mapBucket map[string][]string

func (b mapBucket) Bucket() string { return "map" }

func (b mapBucket) ListPrefix(_ context.Context, prefix string, _ int) ([]string, bool, error) {
	if b == nil {
		panic("mapBucket listed through a nil map")
	}
	return b[prefix], false, nil
}

// A typed-nil lister bound through Handles.WithBucket binds nothing, like an
// untyped nil: Source.Bucket stays nil and the census's bucket listing
// refuses with its "no bucket lister is bound" error, never a nil-pointer
// panic.
func TestWithBucketTreatsATypedNilListerAsUnbound(t *testing.T) {
	for _, tc := range []struct {
		name string
		b    migrate.BucketReader
	}{
		{"nil *blob.S3Client", (*blob.S3Client)(nil)},
		{"nil map lister", mapBucket(nil)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, err := migrate.OpenFS(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = h.Close() })
			src := h.WithoutBucket("set first").WithBucket(tc.b).Source()
			if src.Bucket != nil {
				t.Fatalf("Source.Bucket = %T, want nil for a typed-nil lister", src.Bucket)
			}
			if src.NoBucket != "" {
				t.Fatalf("Source.NoBucket = %q, want WithBucket to clear it", src.NoBucket)
			}
			var lerr error
			func() {
				defer func() {
					if r := recover(); r != nil {
						t.Fatalf("the census's bucket listing panicked on a typed-nil lister: %v", r)
					}
				}()
				_, _, lerr = bucketObjects(context.Background(), src, migrate.NewFingerprint(StepID))
			}()
			if lerr == nil || !strings.Contains(lerr.Error(), "no bucket lister is bound") {
				t.Fatalf("census with a typed-nil lister bound: %v, want the no-bucket-lister refusal", lerr)
			}
		})
	}
}
