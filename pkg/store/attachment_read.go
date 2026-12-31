package store

import (
	"context"
	"errors"
	"fmt"
	"io"
)

// ErrAttachmentSignature identifies an invalid or expired local attachment URL.
var ErrAttachmentSignature = errors.New("invalid attachment signature")

// PresignedAttachmentReader opens a locally signed attachment under the URL's
// original value-format binding. Cloud presigned URLs are served by the blob
// backend and do not implement this local HTTP capability.
type PresignedAttachmentReader interface {
	OpenPresignedAttachment(ctx context.Context, runID, name, exp, sig, valueFormat string) (io.ReadCloser, AttachmentRecord, error)
}

func AsPresignedAttachmentReader(s RunStore) PresignedAttachmentReader {
	return capability[PresignedAttachmentReader](s)
}

// lockAttachmentRead admits under mu -> stable lock and returns the header of
// the run it admitted: the durable header, compared with the binding ctx
// carries (loadRunRawContext), or, for a missing parent, the historical orphan
// header of the original format. Historical filesystem tombstones contain no
// header, so check context and RunID before preserving attachment-not-found
// compatibility: a headerless tombstone answers the binding ctx carries, or
// the original format at protocol 0 when it carries none
// (deletedAttachmentHeader). No inter-format comparison is invented after
// deletion. Missing parents retain the legacy orphan reader contract.
func (s *FilesystemRunStore) lockAttachmentRead(ctx context.Context, id string) (RunDataHeader, func(), error) {
	original, err := ValueFormatForWrite(ctx, id)
	if err != nil {
		return RunDataHeader{}, nil, err
	}
	// Keep deletion classification under the same exclusion as the header and
	// open. The generic metadata mutation helper refuses deleted runs before
	// reading their possible remaining header, which a read must not hide.
	s.mu.Lock()
	lock, err := s.acquireRunWriteLock(id)
	if err != nil {
		s.mu.Unlock()
		return RunDataHeader{}, nil, err
	}
	unlock := func() { _ = lock.Unlock(); s.mu.Unlock() }
	format, run, err := s.valueRecordFormatLocked(ctx, id, false)
	if errors.Is(err, ErrRunDeleted) {
		// A failed cleanup can leave a header beside its tombstone. Validate that
		// real header; only a genuinely headerless tombstone lacks a format.
		parent, readErr := s.loadRunRawContext(ctx, id)
		if readErr != nil && !errors.Is(readErr, ErrRunDeleted) && !errors.Is(readErr, ErrRunNotFound) {
			unlock()
			return RunDataHeader{}, nil, readErr
		}
		header, err := deletedAttachmentHeader(ctx, id, original)
		if err == nil && parent != nil {
			format, err = NormalizeValueFormat(parent.FormatVersion)
			if err == nil {
				if _, bound := ctx.Value(runValueFormatKey{}).(RunValueFormat); bound {
					format, err = CheckRunValueFormat(ctx, id, parent.FormatVersion)
				}
			}
			if err == nil {
				header, err = attachmentRunHeader(id, format, parent)
			}
		}
		if err != nil {
			unlock()
			return RunDataHeader{}, nil, err
		}
		if err := ctx.Err(); err != nil {
			unlock()
			return RunDataHeader{}, nil, err
		}
		unlock()
		return header, nil, ErrAttachmentNotFound
	}
	if err != nil {
		unlock()
		return RunDataHeader{}, nil, err
	}
	header, err := attachmentRunHeader(id, format, run)
	if err != nil {
		unlock()
		return RunDataHeader{}, nil, err
	}
	return header, unlock, nil
}

// attachmentRunHeader is the header of the run an attachment read admitted at
// format: the run's own protocol and birth, or the historical orphan header
// when the parent is missing. loadRunRawContext has already refused a record
// of another run ID.
func attachmentRunHeader(id string, format ValueFormat, run *Run) (RunDataHeader, error) {
	if run == nil {
		return RunDataHeader{RunID: id, Format: format}, nil
	}
	return (RunDataHeader{RunID: id, Format: format, Protocol: run.DataProtocol, BirthID: run.BirthID}).validate()
}

// deletedAttachmentHeader is the header a headerless tombstone answers: the
// run data binding ctx carries, the run the caller meant, compared with the
// format intent ctx carries beside it; or, under a context without a binding,
// the original format at protocol 0.
//
// The dead birth is therefore kept only for a caller that still holds its
// binding. The tombstone records no birth, so a caller without one, such as
// the /url route once the run is deleted (runview passes the caller's context
// for a deleted run), mints a protocol-0 URL of the original format, the URL
// it would mint for an absent ID: a later protocol-0 run of that format
// verifies it, as protocol 0 keeps no same-format ABA protection.
func deletedAttachmentHeader(ctx context.Context, id string, original ValueFormat) (RunDataHeader, error) {
	b, bound := RunDataBindingFrom(ctx)
	if !bound {
		return RunDataHeader{RunID: id, Format: original}, nil
	}
	header := b.Header()
	if header.RunID != id {
		return RunDataHeader{}, fmt.Errorf("%w: bound run %s differs from %s", ErrRunDataIdentityChanged, header.RunID, id)
	}
	if err := CheckRunDataBinding(ctx, header); err != nil {
		return RunDataHeader{}, err
	}
	return header, nil
}

// OpenPresignedAttachment verifies the signed identity before opening bytes.
// URLs without vf use the historical MAC and retain legacy intent forever.
// New exact URLs authenticate vf=2 as part of a distinct MAC plaintext.
//
// The URL carries no birth: the MAC is recomputed from the header of the run
// that holds the ID now (signedAttachmentHeader), so a protocol-1 URL verifies
// only against the birth it was minted for, and a URL minted for another
// birth, or for the other protocol, is refused with ErrAttachmentSignature.
// The bytes are then opened under the binding of that verified header, never
// a fresh observation: a run born again under the ID between the
// verification and the open is refused with ErrRunDataIdentityChanged, and
// none of its bytes are served. A protocol-0 URL keeps its historical domain
// and its format-only binding.
//
// An expired or malformed URL is refused before any read
// (parseAttachmentSignature). A well-formed one costs one read of run.json,
// parsed for its header only (RunDataHeaderFromJSON), before its MAC is
// checked: the run's record is decoded only for a URL that verifies.
//
// Caller bindings are cumulative: a signed URL cannot replace a conflicting
// binding, format or run data binding (bindSignedAttachment).
func (s *FilesystemRunStore) OpenPresignedAttachment(ctx context.Context, runID, name, exp, sig, valueFormat string) (io.ReadCloser, AttachmentRecord, error) {
	if _, err := ValueFormatForWrite(ctx, runID); err != nil {
		return nil, AttachmentRecord{}, err
	}
	format := LegacyValueFormat
	switch valueFormat {
	case "":
	case "2":
		format = ExactValueFormat
	default:
		return nil, AttachmentRecord{}, ErrAttachmentSignature
	}
	// The header the MAC is checked against is read only for a URL whose
	// expiry and signature shape could verify: an expired or malformed URL is
	// refused before any read.
	if _, _, ok := parseAttachmentSignature(runID, name, exp, sig); !ok {
		return nil, AttachmentRecord{}, ErrAttachmentSignature
	}
	domain, err := s.signedAttachmentHeader(ctx, runID, format)
	if err != nil {
		return nil, AttachmentRecord{}, err
	}
	if !s.verifyAttachmentSignature(runID, name, exp, sig, domain) {
		return nil, AttachmentRecord{}, ErrAttachmentSignature
	}
	bound, err := bindSignedAttachment(ctx, domain)
	if err != nil {
		return nil, AttachmentRecord{}, err
	}
	return s.OpenAttachment(bound, runID, name)
}

// signedAttachmentHeader observes the header a signed URL is verified
// against: the header of whatever run holds the ID now, run.json read once
// (observeRunListingHeader; an atomic rename publishes it whole). The read
// takes no lock and creates no lock file, so a URL that does not verify
// leaves nothing behind and never waits on a writer; the open compares the
// verified header with the durable one under the run's stable lock. The URL,
// not the caller, names the incarnation it reads, so the observation is made
// without the caller's binding; bindSignedAttachment compares that binding
// with the verified header afterwards.
//
// A protocol-1 header is the domain as observed, at the URL's own format: the
// format, protocol and birth join the MAC, so only a URL minted for that
// birth verifies, and what is bound for the open is what was authenticated.
// A protocol-1 run of a build without the iterion_exact tag is refused with
// ErrRunDataCapability. A protocol-0 run, an absent or orphan run and a
// deleted run verify in the historical domain of the URL's own format, and the
// open answers their contracts: the format of a protocol-0 run is compared
// under the open's lock, an orphan is read, a deleted run has no attachment.
func (s *FilesystemRunStore) signedAttachmentHeader(ctx context.Context, runID string, format ValueFormat) (RunDataHeader, error) {
	historical := RunDataHeader{RunID: runID, Format: format}
	observe := WithoutRunDataBinding(ctx)
	header, err := s.observeRunListingHeader(observe, runID)
	if err == nil {
		header, err = ValidateRunDataObservation(observe, runID, header)
	}
	switch {
	case err == nil:
	case errors.Is(err, ErrRunNotFound), errors.Is(err, ErrRunDeleted):
		return historical, nil
	default:
		return RunDataHeader{}, err
	}
	switch header.Protocol {
	case HistoricalRunData:
		return historical, nil
	case IncarnationRunData:
		if err := RequireRunDataStorage(header.Protocol); err != nil {
			return RunDataHeader{}, err
		}
		header.Format = format
		return header, nil
	}
	return RunDataHeader{}, fmt.Errorf("%w: %d", ErrUnsupportedRunDataProtocol, header.Protocol)
}

// bindSignedAttachment binds ctx to the header a signed URL was verified
// against. The format intent ctx carries must be the URL's. A protocol-1
// header is bound as the run data binding (WithRunDataBinding), compared with
// the one ctx carries, never replacing it, so the open reads that birth's
// bytes or refuses; a protocol-0 header binds the URL's format only.
func bindSignedAttachment(ctx context.Context, header RunDataHeader) (context.Context, error) {
	if _, ok := ctx.Value(runValueFormatKey{}).(RunValueFormat); ok {
		original, err := ValueFormatForWrite(ctx, header.RunID)
		if err != nil {
			return nil, err
		}
		if original != header.Format {
			return nil, fmt.Errorf("%w: signed attachment differs from original binding", ErrValueFormatChanged)
		}
	}
	if header.Protocol == IncarnationRunData {
		binding, err := CaptureRunDataBinding(header)
		if err != nil {
			return nil, err
		}
		if ctx, err = WithRunDataBinding(ctx, binding); err != nil {
			return nil, fmt.Errorf("signed attachment of run %s: %w", header.RunID, err)
		}
	}
	return WithRunValueFormat(ctx, RunValueFormat{RunID: header.RunID, Format: header.Format})
}
