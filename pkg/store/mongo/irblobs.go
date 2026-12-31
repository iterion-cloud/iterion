package mongo

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/blob"
)

// The cloud (Mongo) store satisfies the out-of-band IR blob seam, backed
// by the same S3 blob client that holds artifacts + tool blobs. It is the
// storage half of the queue's IRRef fallback: a workflow whose compiled IR
// exceeds the NATS max_payload is parked here by the publisher and fetched
// back by the runner. IR blobs can exceed the 16 MiB BSON ceiling, so they
// live in S3, not Mongo — matching artifacts + tool blobs.
var _ store.IRBlobStore = (*Store)(nil)

// PutIRBlob implements store.IRBlobStore: PUT the blob to S3 under
// ir/<logicalID>.json and return that key for queue.IRRef.StorageKey.
//
// A compiled IR's content id (store.IRContentLogicalID) is recorded in the
// IR copy ledger BEFORE its object is written, and a failed record fails the
// put: every copy written can be reclaimed once no message can name it
// (ADR-186), and none is written that the reaper would never see.
//
// Every run the key belongs to meets the writer fence first
// (fenceIRBlobOwners): a protocol-1 owner is refused before the ledger
// record and the object.
func (s *Store) PutIRBlob(ctx context.Context, logicalID string, body []byte) (string, error) {
	key, err := blob.IRBlobKey(logicalID)
	if err != nil {
		return "", err
	}
	if err := s.fenceIRBlobOwners(ctx, logicalID); err != nil {
		return "", fmt.Errorf("store/mongo: put IR blob %s: %w", logicalID, err)
	}
	if runID, ok := store.IRContentRunID(logicalID); ok {
		c := store.IRCopy{ID: logicalID, RunID: runID, StorageKey: key, ReferencedAt: time.Now().UTC().Truncate(time.Millisecond)}
		if err := s.RecordIRCopy(ctx, c); err != nil {
			return "", fmt.Errorf("store/mongo: put IR blob %s: %w", logicalID, err)
		}
	}
	if err := s.blob.PutIRBlob(ctx, logicalID, body); err != nil {
		return "", fmt.Errorf("store/mongo: put IR blob %s: %w", logicalID, err)
	}
	return key, nil
}

// irBlobOwnerRuns are the runs an IR read's tenant mediation (GetIRBlob) can
// resolve the key of logicalID to: the run the whole id names, and the run
// before its last store.IRBlobFamilyInfix when it carries one.
func irBlobOwnerRuns(logicalID string) []string {
	owners := []string{logicalID}
	if i := strings.LastIndex(logicalID, store.IRBlobFamilyInfix); i > 0 {
		owners = append(owners, logicalID[:i])
	}
	return owners
}

// fenceIRBlobOwners holds an IR put to the writer fence of every run its key
// belongs to (irBlobOwnerRuns), through the read every fenced writer crosses
// (readRunFormatMetadata): a protocol-1 owner is refused unless the context
// carries that run's binding. The binding names one run, so every other
// owner is read without it. The IR key space is not partitioned by tenant,
// so the read finds an owner whatever tenant the caller holds
// (store.TeamBlind); it answers only a refusal. It refuses a data protocol
// or a binding, not a deletion: a tombstone it passes is written as before
// the fence, and so is an absent owner read without the binding. The owner
// the binding names, absent, answers what a bound read of an absent run
// answers (store.CheckMissingRunDataParent).
func (s *Store) fenceIRBlobOwners(ctx context.Context, logicalID string) error {
	blind := store.TeamBlind(ctx)
	b, bound := store.RunDataBindingFrom(ctx)
	for _, id := range irBlobOwnerRuns(logicalID) {
		read := blind
		if !bound || b.Header().RunID != id {
			read = store.WithoutRunDataBinding(blind)
		}
		if _, _, err := s.readRunFormatMetadata(read, id); err != nil {
			return err
		}
	}
	return nil
}

// GetIRBlob implements store.IRBlobStore: fetch the IR bytes addressed by
// the storage key carried on the queue message. A missing blob returns an
// os.ErrNotExist-compatible error.
//
// D14 F7: the object read is MEDIATED by the tenant of the run the key
// addresses — not by the bucket's topology. The key embeds that run's
// id; loading the run under the caller's tenant filter refuses a
// foreign tenant's key with the same not-found the blob itself would
// return, and an unattributed caller (no tenant in ctx) fails closed
// rather than reading the bucket.
func (s *Store) GetIRBlob(ctx context.Context, storageKey string) ([]byte, error) {
	embedded, err := blob.IRBlobKeyRunID(storageKey)
	if err != nil {
		return nil, err
	}
	if _, ok := store.TenantFromContext(ctx); !ok && !store.IsWithoutTenantFilter(ctx) {
		return nil, fmt.Errorf("store/mongo: IR blob %s read without a tenant context — refused", storageKey)
	}
	ownerRun := embedded
	if _, err := s.LoadRun(ctx, ownerRun); err != nil {
		// The "-bundle-" family — a bundle snapshot's
		// "<runID>-bundle-<digest>", a compiled IR's content id
		// "<runID>-bundle-ir-<digest>-<nonce>" — resolves to the owning run
		// before the last "-bundle-".
		if i := strings.LastIndex(embedded, store.IRBlobFamilyInfix); i > 0 {
			ownerRun = embedded[:i]
		}
		if _, err := s.LoadRun(ctx, ownerRun); err != nil {
			if errors.Is(err, store.ErrRunNotFound) {
				return nil, fmt.Errorf("store/mongo: IR blob %s not found: %w", storageKey, os.ErrNotExist)
			}
			return nil, fmt.Errorf("store/mongo: IR blob %s: %w", storageKey, err)
		}
	}
	body, err := s.blob.GetIRBlob(ctx, storageKey)
	if err != nil {
		if errors.Is(err, blob.ErrArtifactNotFound) {
			return nil, fmt.Errorf("store/mongo: IR blob %s not found: %w", storageKey, os.ErrNotExist)
		}
		return nil, fmt.Errorf("store/mongo: get IR blob %s: %w", storageKey, err)
	}
	return body, nil
}

// IRBlobBackend implements store.IRBlobStore: cloud IR blobs live in S3.
func (s *Store) IRBlobBackend() string { return "s3" }
