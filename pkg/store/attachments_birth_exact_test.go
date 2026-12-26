//go:build iterion_exact

package store

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"testing"
	"time"
)

// The tests of this file hold the process-wide exact-births grant: none calls
// t.Parallel (GrantExactBirthsInTest).

// exactAttachmentBirth births id Exact × Incarnation on s, writes body as its
// attachment "doc" and presigns it under the birth's prepared context. It
// returns that context, the run born and the signed URL's query.
func exactAttachmentBirth(t *testing.T, s *FilesystemRunStore, id, body string) (context.Context, *Run, url.Values) {
	t.Helper()
	p, err := PrepareRunInvocation(t.Context(), s, NewRunInvocation{Spec: RunCreateSpec{ID: id, WorkflowName: "wf"}})
	if err != nil {
		t.Fatal(err)
	}
	requireBoundBirth(t, p, id, "", ExactValueFormat, IncarnationRunData)
	attachmentFormatWrite(t, s, p.Context, id, body)
	signed, err := s.PresignAttachment(p.Context, id, "doc", time.Minute)
	if err != nil {
		t.Fatalf("presign birth %s of %s: %v", p.Run.BirthID, id, err)
	}
	u, err := url.Parse(signed)
	if err != nil {
		t.Fatal(err)
	}
	if u.Query().Get("vf") != "2" {
		t.Fatalf("an Exact birth's URL carries no vf=2: %s", signed)
	}
	return p.Context, p.Run, u.Query()
}

// exactAttachmentRebirth deletes the birth bound to ctx and reaps its
// tombstone, so id can be born again.
func exactAttachmentRebirth(t *testing.T, s *FilesystemRunStore, ctx context.Context, id string) {
	t.Helper()
	if err := s.DeleteRun(ctx, id); err != nil {
		t.Fatal(err)
	}
	if n, err := s.PruneDeletionMarkers(t.Context(), time.Now().Add(time.Hour)); err != nil || n != 1 {
		t.Fatalf("prune %d %v", n, err)
	}
}

// openSignedAttachment opens q's URL for run id's attachment "doc" and returns
// the bytes it served.
func openSignedAttachment(ctx context.Context, s *FilesystemRunStore, id string, q url.Values) (string, error) {
	rc, _, err := s.OpenPresignedAttachment(ctx, id, "doc", q.Get("exp"), q.Get("sig"), q.Get("vf"))
	if err != nil {
		if rc != nil {
			_ = rc.Close()
			return "", fmt.Errorf("a refused signed read returned a reader: %w", err)
		}
		return "", err
	}
	defer rc.Close()
	body, err := io.ReadAll(rc)
	return string(body), err
}

// TestExactSignedAttachmentURLIsBoundToItsBirth (ADR-181 P10): a protocol-1
// URL authenticates the birth it was minted for. Once the run is born again
// under its ID, the old URL is refused with ErrAttachmentSignature and serves
// none of the successor's bytes, whether the read observes the run itself (as
// runview's signed read does) or carries the successor's binding; the
// successor's own URL serves its bytes. Neither a protocol-0 MAC nor a stripped vf moves a URL
// into the protocol-1 domain.
func TestExactSignedAttachmentURLIsBoundToItsBirth(t *testing.T) {
	s := newTestStore(t)
	grantExactBirths(t)
	setExactBirthsLedger(t, s, ExactBirthsApplied)
	ctxA, a, urlA := exactAttachmentBirth(t, s, "r", "birth-a bytes")
	if got, err := openSignedAttachment(t.Context(), s, "r", urlA); err != nil || got != "birth-a bytes" {
		t.Fatalf("birth A's URL while A holds the ID: %q, %v", got, err)
	}
	exactAttachmentRebirth(t, s, ctxA, "r")
	_, b, urlB := exactAttachmentBirth(t, s, "r", "birth-b bytes")
	if a.BirthID == b.BirthID {
		t.Fatalf("fixture: the successor reused birth %q", a.BirthID)
	}
	observedB, _, err := ObserveRun(t.Context(), s, "r", LockFreeObservation())
	if err != nil {
		t.Fatal(err)
	}
	for _, read := range []struct {
		name string
		ctx  context.Context
	}{
		{"unbound", t.Context()},
		{"bound to the successor", observedB},
	} {
		got, err := openSignedAttachment(read.ctx, s, "r", urlA)
		if !errors.Is(err, ErrAttachmentSignature) || got != "" {
			t.Errorf("%s: birth A's URL on birth B = %q, %v; want ErrAttachmentSignature and no bytes", read.name, got, err)
		}
		if got, err := openSignedAttachment(read.ctx, s, "r", urlB); err != nil || got != "birth-b bytes" {
			t.Errorf("%s: birth B's own URL = %q, %v; want birth B's bytes", read.name, got, err)
		}
	}

	key, err := s.presignKey()
	if err != nil {
		t.Fatal(err)
	}
	exp := time.Now().Add(time.Minute).Unix()
	historical, err := attachmentSignature(key, "r", "doc", exp, RunDataHeader{RunID: "r", Format: ExactValueFormat})
	if err != nil {
		t.Fatal(err)
	}
	forged := url.Values{"exp": {fmt.Sprint(exp)}, "sig": {historical}, "vf": {"2"}}
	if got, err := openSignedAttachment(t.Context(), s, "r", forged); !errors.Is(err, ErrAttachmentSignature) || got != "" {
		t.Errorf("a protocol-0 MAC on a protocol-1 run = %q, %v; want ErrAttachmentSignature and no bytes", got, err)
	}
	stripped := url.Values{"exp": urlB["exp"], "sig": urlB["sig"]}
	if got, err := openSignedAttachment(t.Context(), s, "r", stripped); !errors.Is(err, ErrAttachmentSignature) || got != "" {
		t.Errorf("birth B's URL without vf = %q, %v; want ErrAttachmentSignature and no bytes", got, err)
	}
	// A caller bound to the dead birth keeps its binding: birth B's valid URL
	// does not replace it.
	if got, err := openSignedAttachment(ctxA, s, "r", urlB); !errors.Is(err, ErrRunDataIdentityChanged) || got != "" {
		t.Errorf("birth B's URL read under birth A's binding = %q, %v; want ErrRunDataIdentityChanged and no bytes", got, err)
	}
}

// TestExactAttachmentURLMintedAfterDeletionKeepsItsBirth (ADR-181 P10): a URL
// may still be minted after the run's deletion, and under the deleted
// birth's binding it is signed for that birth, never in the historical
// domain: once the ID holds a protocol-0 run of the same value format, the
// URL is refused and serves none of its bytes.
//
// The birth is kept only for a caller bound to the dead birth. The tombstone
// records none, so a mint without that binding (the /url route: runview passes
// the caller's context for a deleted run) is the historical URL, format 1 at
// protocol 0, as for an absent ID, which a later protocol-0 run of format 1
// verifies: the protocol-0 residual, pinned here.
func TestExactAttachmentURLMintedAfterDeletionKeepsItsBirth(t *testing.T) {
	s := newTestStore(t)
	grantExactBirths(t)
	restore := setExactBirthsLedger(t, s, ExactBirthsApplied)
	ctxA, _, urlA := exactAttachmentBirth(t, s, "r", "birth-a bytes")
	if err := s.DeleteRun(ctxA, "r"); err != nil {
		t.Fatal(err)
	}
	// A deleted birth has no header left to authenticate its URL against.
	if got, err := openSignedAttachment(t.Context(), s, "r", urlA); !errors.Is(err, ErrAttachmentSignature) || got != "" {
		t.Errorf("birth A's URL after A's deletion = %q, %v; want ErrAttachmentSignature and no bytes", got, err)
	}
	signed, err := s.PresignAttachment(ctxA, "r", "doc", time.Minute)
	if err != nil {
		t.Fatalf("a URL minted after the deletion under the deleted birth's binding: %v", err)
	}
	u, err := url.Parse(signed)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"r", "never-born"} {
		unbound, err := s.PresignAttachment(t.Context(), id, "doc", time.Minute)
		if err != nil {
			t.Fatalf("%s: a URL minted without a binding: %v", id, err)
		}
		uu, err := url.Parse(unbound)
		if err != nil {
			t.Fatal(err)
		}
		if q := uu.Query(); q.Has("vf") || !s.VerifyAttachmentSignature(id, "doc", q.Get("exp"), q.Get("sig")) {
			t.Errorf("%s: a URL minted without a binding = %s; want the historical URL, format 1 at protocol 0", id, unbound)
		}
	}
	if n, err := s.PruneDeletionMarkers(t.Context(), time.Now().Add(time.Hour)); err != nil || n != 1 {
		t.Fatalf("prune %d %v", n, err)
	}
	restore()
	successor := attachmentFormatRun(t, s, "r", ExactValueFormat)
	attachmentFormatWrite(t, s, successor, "r", "protocol-0 bytes")
	if _, run, err := ObserveRun(t.Context(), s, "r"); err != nil || run.DataProtocol != HistoricalRunData || run.FormatVersion != int(ExactValueFormat) {
		t.Fatalf("fixture: the successor is not a protocol-0 format-2 run: %+v, %v", run, err)
	}
	if got, err := openSignedAttachment(t.Context(), s, "r", u.Query()); !errors.Is(err, ErrAttachmentSignature) || got != "" {
		t.Errorf("a URL minted for deleted birth A on a protocol-0 successor = %q, %v; want ErrAttachmentSignature and no bytes", got, err)
	}
}

// TestExactSignedAttachmentRebirthBetweenVerifyAndOpenIsRefused (ADR-181
// P10): the open reads under the binding of the header the URL was verified
// against, never a fresh observation. A run born again under the ID between
// the verification and the open is refused with ErrRunDataIdentityChanged,
// and none of its bytes are served; a metadata change of the verified birth
// is not a rebirth, and its bytes are served.
func TestExactSignedAttachmentRebirthBetweenVerifyAndOpenIsRefused(t *testing.T) {
	for _, rebirth := range []bool{false, true} {
		t.Run(fmt.Sprintf("rebirth=%v", rebirth), func(t *testing.T) {
			s := newTestStore(t)
			grantExactBirths(t)
			setExactBirthsLedger(t, s, ExactBirthsApplied)
			ctxA, _, urlA := exactAttachmentBirth(t, s, "r", "birth-a bytes")
			barrier := &attachmentVerifiedBarrier{Context: t.Context(), verified: make(chan struct{}), proceed: make(chan struct{})}
			type result struct {
				body string
				err  error
			}
			done := make(chan result, 1)
			go func() {
				body, err := openSignedAttachment(barrier, s, "r", urlA)
				done <- result{body, err}
			}()
			select {
			case <-barrier.verified:
			case <-time.After(10 * time.Second):
				t.Fatal("the signed read did not reach the barrier after its verification")
			}
			if rebirth {
				exactAttachmentRebirth(t, s, ctxA, "r")
				exactAttachmentBirth(t, s, "r", "birth-b bytes")
			} else {
				bound, r, err := ObserveRun(t.Context(), s, "r")
				if err != nil {
					t.Fatal(err)
				}
				r.Name = "metadata changed"
				if err := s.SaveRun(bound, r); err != nil {
					t.Fatal(err)
				}
			}
			close(barrier.proceed)
			select {
			case got := <-done:
				if rebirth {
					if !errors.Is(got.err, ErrRunDataIdentityChanged) || got.body != "" {
						t.Fatalf("a URL verified for birth A opened after birth B took the ID = %q, %v; want ErrRunDataIdentityChanged and no bytes", got.body, got.err)
					}
				} else if got.err != nil || got.body != "birth-a bytes" {
					t.Fatalf("a metadata change of the verified birth = %q, %v; want birth A's bytes", got.body, got.err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("the signed read deadlocked")
			}
		})
	}
}
