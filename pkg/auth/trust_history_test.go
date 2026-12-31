package auth

import (
	"context"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/idpbind"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
)

// trustRecord reads key's trust record from the memory evidence.
func trustRecord(t *testing.T, e *MemoryEvidence, key string) mfa.ProviderTrust {
	t.Helper()
	rec, err := e.Trust().Get(t.Context(), mfa.ProviderKey(key))
	if err != nil {
		t.Fatalf("read trust record %s: %v", key, err)
	}
	return rec
}

// standTrust writes key's record standing on a generic binding, as a
// flag-on would.
func standTrust(t *testing.T, e *MemoryEvidence, key string, at time.Time) {
	t.Helper()
	coord := e.Coordinator
	if coord == nil {
		coord = credentialtx.SharedMemory()
	}
	err := coord.Run(t.Context(), func(tx context.Context) error {
		store := e.Trust()
		rec, err := store.EnsureOff(tx, mfa.ProviderKey(key), at)
		if err != nil {
			return err
		}
		next := rec
		next.Enabled, next.LastEnabled = true, at
		next.Binding = idpbind.Binding{Issuer: "https://idp.example", ClientID: "client", JWKSObserved: true}
		_, err = store.Put(tx, next, rec.Revision, rec.LinkSeq, mfa.TrustCauseFlagOn, at)
		return err
	})
	if err != nil {
		t.Fatalf("stand trust record %s: %v", key, err)
	}
	if !trustRecord(t, e, key).Stood() {
		t.Fatalf("trust record %s does not stand", key)
	}
}

// loseTrustHistory drops every trust record, as a lost collection would.
func loseTrustHistory(e *MemoryEvidence) {
	e.Trust()
	e.TrustRecords = mfa.NewMemoryTrustStore(e.Coordinator, mfa.NewMemoryStore(e.Coordinator))
}
