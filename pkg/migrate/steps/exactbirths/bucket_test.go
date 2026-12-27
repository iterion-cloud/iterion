package exactbirths_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/migrate/steps/exactbirths"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/blob"
)

// exactRoots are the roots of the bucket only an exact run writes, in the
// order the census lists them: the incarnation run data, then the format-2
// roots. Written out here, so a root dropped from the census's list turns
// its row red.
var exactRoots = []string{"run-data-v1/", "artifacts-v2/", "attachments-v2/", "tools-v2/", "sessions-v2/", "runfiles-v2/"}

// listings are the gateway's records of a listing under each root.
func listings(roots ...string) []string {
	out := make([]string, len(roots))
	for i, r := range roots {
		out[i] = "LIST " + r
	}
	return out
}

// newMongoEnv is a Mongo store, drained, with its bucket: the bucket only
// a cloud store has.
func newMongoEnv(t *testing.T) *env {
	t.Helper()
	e := newMongoBackend(t).new(t)
	seedDrained(t, e)
	return e
}

// An object under any root only an exact run writes refuses the census of a
// drained store, whatever run document there is or is not: the root named,
// with the key listed. Nothing is recorded.
func TestTheCensusRefusesAnObjectUnderEachExactRoot(t *testing.T) {
	for _, root := range exactRoots {
		t.Run(strings.TrimSuffix(root, "/"), func(t *testing.T) {
			e := newMongoEnv(t)
			key := root + "r-orphan/k"
			e.bucket.put(key)
			_, err := census(t, e)
			nd := notDrained(t, err)
			if want := []exactbirths.Offender{{Kind: exactbirths.OffenderObject, Name: root, Detail: "1 object(s): " + key}}; !slices.Equal(nd.Offenders, want) {
				t.Fatalf("offenders = %+v, want %+v", nd.Offenders, want)
			}
			if !strings.Contains(err.Error(), "empty the bucket's exact roots") {
				t.Fatalf("the refusal %q does not say what to do with the bucket", err)
			}
			if _, ok := entry(t, e); ok {
				t.Fatal("a refused census recorded an entry")
			}
		})
	}
}

// The census lists at most 20 keys under a root: past them its refusal
// names the first 20 in key order and says more follow; at 20 exactly it
// says nothing more.
func TestTheCensusNamesTheFirstTwentyKeysOfARootAndSaysMoreFollow(t *testing.T) {
	for _, n := range []int{20, 25} {
		t.Run(fmt.Sprintf("%d keys", n), func(t *testing.T) {
			e := newMongoEnv(t)
			keys := make([]string, n)
			for i := range keys {
				keys[i] = fmt.Sprintf("sessions-v2/r-orphan/ref-%02d", n-1-i)
			}
			e.bucket.put(keys...)
			slices.Sort(keys)
			_, err := census(t, e)
			nd := notDrained(t, err)
			detail := "20 object(s): " + strings.Join(keys[:20], ", ")
			if n > 20 {
				detail = "the first 20 object(s): " + strings.Join(keys[:20], ", ") + ", and more"
			}
			if want := []exactbirths.Offender{{Kind: exactbirths.OffenderObject, Name: "sessions-v2/", Detail: detail}}; !slices.Equal(nd.Offenders, want) {
				t.Fatalf("offenders = %+v, want %+v", nd.Offenders, want)
			}
		})
	}
}

// The census refuses what the S3 client's own writers leave for a run of
// the exact format or of the incarnation protocol, under each of their
// roots, and passes what they write for a legacy run under the historical
// roots, a staged upload's and an IR blob's included.
func TestTheCensusRefusesWhatTheBlobWritersOfAnExactRunLeave(t *testing.T) {
	ctx := context.Background()
	e := newMongoEnv(t)
	c, body := e.blob, []byte("x")
	write := func(what string, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("write %s: %v", what, err)
		}
	}
	legacy, err := c.RunObjectsForFormat(int(store.LegacyValueFormat))
	if err != nil {
		t.Fatal(err)
	}
	write("a legacy artifact", c.PutArtifact(ctx, "r-legacy", "n", 0, body))
	write("a legacy IR blob", c.PutIRBlob(ctx, "r-legacy", body))
	write("a staged upload", c.PutUpload(ctx, "u-1", "f.txt", "text/plain", strings.NewReader("x"), 1))
	write("a legacy attachment", legacy.PutAttachment(ctx, "r-legacy", "a", "f.txt", "text/plain", body))
	write("a legacy tool blob", legacy.PutToolBlob(ctx, "r-legacy", "u", "input", body))
	write("a legacy session", legacy.PutBackendSession(ctx, "r-legacy", "s", body))
	write("a legacy run file", legacy.PutRunFile(ctx, "r-legacy", "out/f.txt", "text/plain", strings.NewReader("x"), 1))
	rep := mustCensus(t, e)
	if len(e.bucket.keys()) != 7 {
		t.Fatalf("the legacy writers left %v, want seven objects", e.bucket.keys())
	}
	if !strings.Contains(strings.Join(rep.Notes, "\n"), "no object under "+strings.Join(exactRoots, ", ")) {
		t.Fatalf("notes %v do not name the empty exact roots", rep.Notes)
	}

	exact, err := c.RunObjectsForFormat(int(store.ExactValueFormat))
	if err != nil {
		t.Fatal(err)
	}
	write("a format-2 artifact", c.PutArtifactForFormat(ctx, int(store.ExactValueFormat), "r-f2", "n", 0, body))
	write("a format-2 attachment", exact.PutAttachment(ctx, "r-f2", "a", "f.txt", "text/plain", body))
	write("a format-2 tool blob", exact.PutToolBlob(ctx, "r-f2", "u", "input", body))
	write("a format-2 session", exact.PutBackendSession(ctx, "r-f2", "s", body))
	write("a format-2 run file", exact.PutRunFile(ctx, "r-f2", "out/f.txt", "text/plain", strings.NewReader("x"), 1))
	h := store.RunDataHeader{RunID: "r-p1", BirthID: "b-1", Protocol: store.IncarnationRunData, Format: store.ExactValueFormat}
	binding, err := store.CaptureRunDataBinding(h)
	if err != nil {
		t.Fatal(err)
	}
	bctx, err := store.WithRunDataBinding(ctx, binding)
	if err != nil {
		t.Fatal(err)
	}
	scope, err := store.ResolveIncarnationDataScope(bctx, h)
	if err != nil {
		t.Fatal(err)
	}
	scopedObjects, err := c.RunObjectsForScope(scope)
	if err != nil {
		t.Fatal(err)
	}
	scopedArtifacts, err := c.ArtifactsForScope(scope)
	if err != nil {
		t.Fatal(err)
	}
	scopedIR, err := c.IRForScope(scope)
	if err != nil {
		t.Fatal(err)
	}
	write("an incarnation attachment", scopedObjects.PutAttachment(ctx, "r-p1", "a", "f.txt", "text/plain", body))
	write("an incarnation artifact", scopedArtifacts.PutArtifact(ctx, "r-p1", "n", 0, body))
	write("an incarnation IR blob", scopedIR.PutIRBlob(ctx, "r-p1", body))
	_, err = census(t, e)
	nd := notDrained(t, err)
	var got []string
	for _, o := range nd.Offenders {
		got = append(got, string(o.Kind)+":"+o.Name)
	}
	want := make([]string, len(exactRoots))
	for i, r := range exactRoots {
		want[i] = "object:" + r
	}
	if !slices.Equal(got, want) {
		t.Fatalf("offenders = %v, want one per exact root, %v", got, want)
	}
	for _, o := range nd.Offenders {
		if strings.Contains(o.Detail, "r-legacy") || strings.Contains(o.Detail, "u-1") {
			t.Fatalf("the offender %s names a legacy object", o)
		}
	}
}

// What the historical roots hold passes the census, and so do keys that
// share an exact root's name but not its slash: the census lists each root
// with its trailing slash.
func TestTheCensusPassesWhatAHistoricalRootHolds(t *testing.T) {
	e := newMongoEnv(t)
	e.bucket.put("artifacts/r-legacy/n/0.json", "attachments/r-legacy/a/f.txt", "tools/r-legacy/u/input",
		"sessions/r-legacy/s", "runfiles/r-legacy/out/f.txt", "ir/r-legacy.json", "uploads/u-1/f.txt",
		"run-data-v10/f2/r/b/events", "run-data-v1", "artifacts-v2.bak/r/n/0.json", "tools-v2", "README")
	rep := mustCensus(t, e)
	if got, want := e.bucket.served(), listings(exactRoots...); !slices.Equal(got, want) {
		t.Fatalf("the census sent the bucket %v, want %v", got, want)
	}
	if !strings.Contains(strings.Join(rep.Notes, "\n"), "no object under "+strings.Join(exactRoots, ", ")) {
		t.Fatalf("notes %v do not name the empty exact roots", rep.Notes)
	}
}

// A bucket the census cannot list refuses it with the listing's error,
// never as an empty bucket, and records nothing; a bucket that cannot be
// listed between the census and the apply refuses the apply, the entry the
// census it was.
func TestAnUnreadableBucketRefusesTheCensus(t *testing.T) {
	e := newMongoEnv(t)
	e.bucket.setRefuse(true)
	_, err := census(t, e)
	if err == nil || errors.Is(err, exactbirths.ErrNotDrained) || !strings.Contains(err.Error(), "AccessDenied") || !strings.Contains(err.Error(), "under run-data-v1/") {
		t.Fatalf("census over a bucket that refuses its listing: %v, want the listing's AccessDenied under run-data-v1/", err)
	}
	if _, ok := entry(t, e); ok {
		t.Fatal("a census that could not list the bucket recorded an entry")
	}
	e.bucket.setRefuse(false)
	mustCensus(t, e)
	before := mustEntry(t, e)
	e.bucket.setRefuse(true)
	if _, err := apply(t, e, withToken, false); err == nil || !strings.Contains(err.Error(), "AccessDenied") {
		t.Fatalf("apply over a bucket that refuses its listing: %v, want the listing's AccessDenied", err)
	}
	if after := mustEntry(t, e); canon(t, after) != canon(t, before) {
		t.Fatalf("a refused apply changed the entry:\nbefore %s\n after %s", canon(t, before), canon(t, after))
	}
}

// A configuration that names no bucket passes the bucket's part of the
// census, the report saying so, and nothing is listed; a census bound to
// neither a lister nor that record is refused, since an unread bucket is
// never an empty one.
func TestACensusWithNoBucketConfiguredPassesAndSaysSo(t *testing.T) {
	e := newMongoEnv(t)
	e.handles.WithoutBucket("ITERION_S3_BUCKET is not set")
	rep := mustCensus(t, e)
	if notes := strings.Join(rep.Notes, "\n"); !strings.Contains(notes, "object-storage bucket: none configured (ITERION_S3_BUCKET is not set), so no object is listed") {
		t.Fatalf("notes %q do not say no bucket is configured", notes)
	}
	if got := e.bucket.served(); len(got) != 0 {
		t.Fatalf("a census with no bucket configured sent %v", got)
	}

	u := newMongoEnv(t)
	u.handles.WithBucket(nil)
	_, err := census(t, u)
	if err == nil || errors.Is(err, exactbirths.ErrNotDrained) || !strings.Contains(err.Error(), "no bucket lister is bound") {
		t.Fatalf("census with no bucket lister bound: %v, want it refused", err)
	}
	if _, ok := entry(t, u); ok {
		t.Fatal("a census with no bucket lister bound recorded an entry")
	}

	n := newMongoEnv(t)
	n.handles.WithBucket((*blob.S3Client)(nil))
	_, err = census(t, n)
	if err == nil || errors.Is(err, exactbirths.ErrNotDrained) || !strings.Contains(err.Error(), "no bucket lister is bound") {
		t.Fatalf("census with a typed-nil *blob.S3Client bound: %v, want it refused as no lister bound", err)
	}
	if _, ok := entry(t, n); ok {
		t.Fatal("a census with a typed-nil lister bound recorded an entry")
	}
}

// The census reads the bucket on Mongo alone: a filesystem store's census
// lists nothing, a lister bound to it or not.
func TestTheFilesystemCensusListsNoBucket(t *testing.T) {
	e := fsBackend{}.new(t)
	seedDrained(t, e)
	gw := newBucketGateway(t, fixtureBucket)
	gw.put("run-data-v1/f2/r/b/events")
	client, err := newFixtureS3(context.Background(), gw.url, fixtureBucket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	e.handles.WithBucket(client)
	mustCensus(t, e)
	if got := gw.served(); len(got) != 0 {
		t.Fatalf("a filesystem census sent the bucket %v", got)
	}
}
