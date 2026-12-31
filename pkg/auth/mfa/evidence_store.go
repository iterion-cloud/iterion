package mfa

import (
	"context"
	"errors"
	"strings"
	"time"
)

// LinkEvidenceCollection holds each link's projection hint: the content
// of the newest observation of its evidence, under a watermark. No
// migration creates it: the collection is new with slice 6.
const LinkEvidenceCollection = "mfa_link_evidence"

var (
	// ErrObserveInTransaction answers a watermark advance attempted inside
	// a transaction: the driver drops a collection's write concern inside a
	// running one, so the advance would silently join that transaction's
	// majority commit.
	ErrObserveInTransaction = errors.New("mfa: link evidence observed inside a transaction")
	// ErrNotAnObserve answers an advance that would change more than a
	// row's watermark.
	ErrNotAnObserve = errors.New("mfa: not a link evidence observation")
	// errInvalidLinkEvidence answers a row that could never be lent.
	errInvalidLinkEvidence = errors.New("mfa: invalid link evidence row")
)

// EvidenceStore keeps the projection hint rows of one link each. A row's
// content and version are written inside a transaction, by an exact
// compare-and-set on the row that transaction read; its watermark alone
// may advance outside any transaction.
type EvidenceStore interface {
	// RecordLinkEvidence writes next in the caller's transaction. A nil
	// prior inserts; otherwise the row must still be prior, field for
	// field, and a row that moved answers credentialtx.ErrConflict: the
	// store decides nothing, the retried attempt re-reads.
	RecordLinkEvidence(ctx context.Context, user, credential string, prior *LinkEvidence, next LinkEvidence) error
	// ObserveLinkEvidence advances prior's watermark to next's, outside
	// any transaction, and answers whether the row was still prior. It
	// writes nothing otherwise and never resurrects a row.
	ObserveLinkEvidence(ctx context.Context, user, credential string, prior, next LinkEvidence) (bool, error)
	// LinkEvidence reads a user's rows, keyed by link credential ID.
	LinkEvidence(ctx context.Context, user string) (map[string]LinkEvidence, error)
	// NewestLinkEvidence reads, of the rows verified at key's provider, one
	// whose content was first seen last, whoever its account is; the zero
	// value, which describes no provider, without a row.
	NewestLinkEvidence(ctx context.Context, key ProviderKey) (LinkEvidence, error)
}

// linkEvidenceRow is one stored row. The ID is <user>/<credential>.
type linkEvidenceRow struct {
	ID        string      `bson:"_id"`
	UserID    string      `bson:"user_id"`
	TrustKey  ProviderKey `bson:"trust_key"`
	Version   int64       `bson:"version"`
	Evidence  IdPEvidence `bson:"evidence"`
	FirstSeen time.Time   `bson:"first_seen"`
}

func linkEvidenceID(user, credential string) string { return user + "/" + credential }

// linkEvidenceRowOf is the row next writes for user's link credential. It
// refuses a row that could never be lent: no owner, credential or
// version, evidence out of its minted shape, or a first sight later than
// the watermark it was first seen at.
func linkEvidenceRowOf(user, credential string, next LinkEvidence) (linkEvidenceRow, error) {
	if user == "" || credential == "" || next.Version < 1 || !next.Evidence.valid() ||
		next.FirstSeen.IsZero() || next.FirstSeen.After(next.Evidence.VerifiedAt) {
		return linkEvidenceRow{}, errInvalidLinkEvidence
	}
	return linkEvidenceRow{
		ID: linkEvidenceID(user, credential), UserID: user, TrustKey: next.Evidence.TrustKey,
		Version: next.Version, Evidence: *next.Evidence.Clone(), FirstSeen: next.FirstSeen,
	}, nil
}

func (r linkEvidenceRow) linkEvidence() LinkEvidence {
	return LinkEvidence{Version: r.Version, Evidence: *r.Evidence.Clone(), FirstSeen: r.FirstSeen}
}

// linkEvidenceEqual compares two rows by value, their times as instants.
func linkEvidenceEqual(a, b LinkEvidence) bool {
	return a.Version == b.Version && a.FirstSeen.Equal(b.FirstSeen) &&
		SameEvidenceContent(a.Evidence, b.Evidence) && a.Evidence.Projected == b.Evidence.Projected &&
		a.Evidence.VerifiedAt.Equal(b.Evidence.VerifiedAt)
}

// observeStep judges the one change ObserveLinkEvidence writes: next is
// prior with its watermark advanced to a later observation of its
// content. Content, version and first sight never move.
func observeStep(prior, next LinkEvidence) error {
	if !linkEvidenceEqual(next, Observed(prior, next.Evidence.VerifiedAt)) || !evidenceAfter(next.Evidence, prior.Evidence) {
		return ErrNotAnObserve
	}
	return nil
}

// linkEvidenceOf reads the rows of user out of a stored map, each a copy.
func linkEvidenceOf(rows map[string]linkEvidenceRow, user string) map[string]LinkEvidence {
	out := make(map[string]LinkEvidence)
	prefix := user + "/"
	for id, r := range rows {
		if r.UserID == user {
			out[strings.TrimPrefix(id, prefix)] = r.linkEvidence()
		}
	}
	return out
}
