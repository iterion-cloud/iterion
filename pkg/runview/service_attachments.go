package runview

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/iterion-cloud/iterion/pkg/store"
)

// WriteAttachment forwards to the underlying RunStore.
func (s *Service) WriteAttachment(ctx context.Context, runID string, rec store.AttachmentRecord, body io.Reader) error {
	return s.store.WriteAttachment(ctx, runID, rec, body)
}

// OpenAttachment forwards to the underlying RunStore.
func (s *Service) OpenAttachment(ctx context.Context, runID, name string) (io.ReadCloser, store.AttachmentRecord, error) {
	return s.store.OpenAttachment(ctx, runID, name)
}

// ListAttachments forwards to the underlying RunStore.
func (s *Service) ListAttachments(ctx context.Context, runID string) ([]store.AttachmentRecord, error) {
	return s.store.ListAttachments(ctx, runID)
}

// RemoveAttachment forwards to the underlying RunStore. Used by the
// HTTP layer's transactional rollback in promoteStaged.
func (s *Service) RemoveAttachment(ctx context.Context, runID, name string) error {
	return s.store.RemoveAttachment(ctx, runID, name)
}

// PresignAttachment presigns under the binding of the run that holds runID
// now, observed through the read door (attachmentReadContext): the store signs
// a protocol-1 run's URL for its birth (a local MAC over the birth, an S3 key
// inside the birth's prefix), and a context already bound to another birth is
// refused, never replaced.
func (s *Service) PresignAttachment(ctx context.Context, runID, name string, ttl time.Duration) (string, error) {
	bound, err := s.attachmentReadContext(ctx, runID)
	if err != nil {
		return "", err
	}
	return s.store.PresignAttachment(bound, runID, name, ttl)
}

// attachmentReadContext observes runID through the read door (store.ObserveRun)
// and returns the context bound to the run it observed. The observation reads
// the record without the run's lock (store.LockFreeObservation): an attachment
// read writes nothing to the run, and a request whose signature does not
// verify leaves no lock file behind. An absent or deleted run has no binding
// to carry: ctx is returned as it is, and the store answers its historical
// contract for it (a URL minted before the bytes exist or after the deletion,
// an orphan attachment read, a deleted run without attachments). Every other
// observation error refuses the read.
func (s *Service) attachmentReadContext(ctx context.Context, runID string) (context.Context, error) {
	bound, _, err := store.ObserveRun(ctx, s.store, runID, store.LockFreeObservation())
	switch {
	case err == nil:
		return bound, nil
	case errors.Is(err, store.ErrRunNotFound), errors.Is(err, store.ErrRunDeleted):
		return ctx, nil
	}
	return nil, fmt.Errorf("runview: attachment of run %s: %w", runID, err)
}

// VerifyAttachmentSignature checks an HMAC-signed presign URL when
// the underlying store implements signature verification (filesystem
// only — cloud stores rely on AWS SigV4). Returns false on cloud /
// non-FS stores.
func (s *Service) VerifyAttachmentSignature(runID, name, exp, sig string) bool {
	if s == nil || s.store == nil {
		return false
	}
	type verifier interface {
		VerifyAttachmentSignature(runID, name, exp, sig string) bool
	}
	if v, ok := s.store.(verifier); ok {
		return v.VerifyAttachmentSignature(runID, name, exp, sig)
	}
	return false
}

// OpenPresignedAttachment delegates local signed reads to the capability that
// verifies the URL and retains its original format and birth through the
// actual open, under the binding of the run observed through the read door
// (attachmentReadContext): the store compares that binding with the header it
// verifies the URL against, so a run born again in between is refused.
func (s *Service) OpenPresignedAttachment(ctx context.Context, runID, name, exp, sig, valueFormat string) (io.ReadCloser, store.AttachmentRecord, error) {
	if s == nil || s.store == nil {
		return nil, store.AttachmentRecord{}, store.ErrAttachmentSignature
	}
	reader := store.AsPresignedAttachmentReader(s.store)
	if reader == nil {
		return nil, store.AttachmentRecord{}, store.ErrAttachmentSignature
	}
	bound, err := s.attachmentReadContext(ctx, runID)
	if err != nil {
		return nil, store.AttachmentRecord{}, err
	}
	return reader.OpenPresignedAttachment(bound, runID, name, exp, sig, valueFormat)
}
