//go:build iterion_exact

package mongo

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/runview"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/blob"
	"github.com/iterion-cloud/iterion/pkg/store/storetest"
)

// The tests of this file hold the process-wide exact-births grant: none calls
// t.Parallel (storetest.GrantExactBirths).

// birthScopedAttachmentBlob keeps one in-memory space per incarnation prefix
// (RunObjectsForScope) and presigns there at the scoped key
// (blob.AttachmentKeyForScope), as S3 does; its format views
// (RunObjectsForFormat) presign at the unscoped key of their format. A
// presigned URL therefore names the prefix whose bytes it reads.
type birthScopedAttachmentBlob struct {
	*valueFormatTestBlob
	mu     sync.Mutex
	scopes map[string]*inMemoryBlob
}

// scopedAttachmentObjects is one incarnation's view.
type scopedAttachmentObjects struct {
	*inMemoryBlob
	scope store.IncarnationDataScope
}

func (v scopedAttachmentObjects) PresignAttachment(_ context.Context, runID, name, filename string, _ time.Duration) (string, error) {
	key, err := blob.AttachmentKeyForScope(v.scope, runID, name, filename)
	if err != nil {
		return "", err
	}
	return "memory://" + key, nil
}

// formatAttachmentObjects is one value format's unscoped view.
type formatAttachmentObjects struct {
	*inMemoryBlob
	format int
}

func (v formatAttachmentObjects) PresignAttachment(_ context.Context, runID, name, filename string, _ time.Duration) (string, error) {
	key, err := blob.AttachmentKeyForFormat(v.format, runID, name, filename)
	if err != nil {
		return "", err
	}
	return "memory://" + key, nil
}

func (b *birthScopedAttachmentBlob) space(scope store.IncarnationDataScope) (*inMemoryBlob, error) {
	prefix, err := scope.BlobPrefix()
	if err != nil {
		return nil, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	v := b.scopes[prefix]
	if v == nil {
		v = newInMemoryBlob()
		b.scopes[prefix] = v
	}
	return v, nil
}

func (b *birthScopedAttachmentBlob) RunObjectsForScope(scope store.IncarnationDataScope) (blob.RunObjects, error) {
	v, err := b.space(scope)
	if err != nil {
		return nil, err
	}
	return scopedAttachmentObjects{inMemoryBlob: v, scope: scope}, nil
}

func (b *birthScopedAttachmentBlob) ArtifactsForScope(scope store.IncarnationDataScope) (blob.ArtifactObjects, error) {
	v, err := b.space(scope)
	if err != nil {
		return nil, err
	}
	return scopeArtifactFixture{v}, nil
}

func (b *birthScopedAttachmentBlob) RunObjectsForFormat(f int) (blob.RunObjects, error) {
	v, err := b.valueFormatTestBlob.space(f)
	if err != nil {
		return nil, err
	}
	return formatAttachmentObjects{inMemoryBlob: v, format: f}, nil
}

// mongoAttachmentBirth births id Exact × Incarnation on s, writes body as its
// attachment "doc" under the birth's prepared context, and returns that
// context and the birth's blob prefix.
func mongoAttachmentBirth(t *testing.T, s *Store, ctx context.Context, id, body string) (context.Context, string) {
	t.Helper()
	p, err := store.PrepareRunInvocation(ctx, s, store.NewRunInvocation{Spec: store.RunCreateSpec{ID: id, WorkflowName: "wf"}})
	if err != nil {
		t.Fatal(err)
	}
	requireMongoBoundBirth(t, s, p, id, "", store.ExactValueFormat, store.IncarnationRunData)
	if err := s.WriteAttachment(p.Context, id, store.AttachmentRecord{Name: "doc", OriginalFilename: "input.txt", MIME: "text/plain"}, strings.NewReader(body)); err != nil {
		t.Fatal(err)
	}
	header := store.RunDataHeader{RunID: id, Format: store.ExactValueFormat, Protocol: store.IncarnationRunData, BirthID: p.Run.BirthID}
	scope, err := store.ResolveIncarnationDataScope(p.Context, header)
	if err != nil {
		t.Fatal(err)
	}
	prefix, err := scope.BlobPrefix()
	if err != nil {
		t.Fatal(err)
	}
	return p.Context, prefix
}

// TestExactMongoSignedAttachmentURLIsBoundToItsBirth (ADR-181 P10): the
// run service presigns a protocol-1 run's attachment under the binding it
// observes, so the URL's key lies inside that birth's prefix. Once the run
// is deleted, and once it is born again under its ID, a presign bound to the
// dead birth is refused, at the store and at the service; a fresh presign
// names the successor's prefix, which the old URL's key is outside of. Each
// prefix holds its own birth's bytes, and the deleted birth's prefix serves
// none of the successor's.
func TestExactMongoSignedAttachmentURLIsBoundToItsBirth(t *testing.T) {
	s, ctx := valueFormatMongo(t, true)
	objects := &birthScopedAttachmentBlob{valueFormatTestBlob: &valueFormatTestBlob{newInMemoryBlob(), newInMemoryBlob()}, scopes: map[string]*inMemoryBlob{}}
	s.blob = objects
	storetest.GrantExactBirths(t)
	storetest.SetExactBirthsLedger(t, s, store.ExactBirthsApplied)
	svc, err := runview.NewService(t.TempDir(), runview.WithStore(s), runview.WithLogger(iterlog.Nop()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		stop, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		svc.Stop(stop)
	})
	// readPrefix reads attachment "doc" from the space a URL's prefix names.
	readPrefix := func(prefix string) (string, error) {
		objects.mu.Lock()
		v := objects.scopes[prefix]
		objects.mu.Unlock()
		if v == nil {
			return "", fmt.Errorf("no space was selected under prefix %s", prefix)
		}
		rc, _, err := v.GetAttachment(ctx, "r", "doc", "input.txt")
		if err != nil {
			return "", err
		}
		defer rc.Close()
		body, err := io.ReadAll(rc)
		return string(body), err
	}

	ctxA, prefixA := mongoAttachmentBirth(t, s, ctx, "r", "birth-a bytes")
	urlA, err := svc.PresignAttachment(ctx, "r", "doc", time.Minute)
	if err != nil {
		t.Fatalf("presign birth A through the run service: %v", err)
	}
	if !strings.HasPrefix(urlA, "memory://"+prefixA+"attachments/") {
		t.Fatalf("birth A's URL %s is outside its prefix %s", urlA, prefixA)
	}
	if got, err := readPrefix(prefixA); err != nil || got != "birth-a bytes" {
		t.Fatalf("birth A's prefix reads %q, %v; want birth A's bytes", got, err)
	}

	if err := s.DeleteRun(ctxA, "r"); err != nil {
		t.Fatal(err)
	}
	refusedA := func(stage string, want error) {
		t.Helper()
		if signed, err := s.PresignAttachment(ctxA, "r", "doc", time.Minute); !errors.Is(err, want) || signed != "" {
			t.Errorf("%s: a store presign bound to birth A = %q, %v; want %v and no URL", stage, signed, err, want)
		}
		if signed, err := svc.PresignAttachment(ctxA, "r", "doc", time.Minute); !errors.Is(err, want) || signed != "" {
			t.Errorf("%s: a service presign bound to birth A = %q, %v; want %v and no URL", stage, signed, err, want)
		}
	}
	refusedA("birth A deleted", store.ErrRunDeleted)
	if n, err := s.PruneDeletionMarkers(ctxA, time.Now().Add(time.Hour)); err != nil || n != 1 {
		t.Fatalf("prune %d %v", n, err)
	}
	_, prefixB := mongoAttachmentBirth(t, s, ctx, "r", "birth-b bytes")
	if prefixA == prefixB {
		t.Fatalf("fixture: births A and B share prefix %s", prefixA)
	}
	refusedA("birth B holds the ID", store.ErrRunDataIdentityChanged)

	urlB, err := svc.PresignAttachment(ctx, "r", "doc", time.Minute)
	if err != nil {
		t.Fatalf("presign birth B through the run service: %v", err)
	}
	if !strings.HasPrefix(urlB, "memory://"+prefixB+"attachments/") {
		t.Fatalf("birth B's URL %s is outside its prefix %s", urlB, prefixB)
	}
	if strings.HasPrefix(urlA, "memory://"+prefixB) {
		t.Fatalf("birth A's URL %s lies inside birth B's prefix %s", urlA, prefixB)
	}
	if got, err := readPrefix(prefixB); err != nil || got != "birth-b bytes" {
		t.Errorf("birth B's prefix reads %q, %v; want birth B's bytes", got, err)
	}
	if got, err := readPrefix(prefixA); err == nil {
		t.Errorf("birth A's prefix still serves %q after A's deletion and B's birth", got)
	}
}
