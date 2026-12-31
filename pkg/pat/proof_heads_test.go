package pat

import (
	"reflect"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
)

// A head cuts the proofs from the answer, never from the token.
func TestProofHeadsLeaveTheTokenWhole(t *testing.T) {
	s := NewMemoryStore()
	now := time.Now().UTC().Truncate(time.Millisecond)
	proof := mfa.Assurance{Version: mfa.AssuranceVersion, Proofs: []mfa.Proof{{FactorID: "password", FactorVersion: 1, Method: mfa.KindPassword, Level: mfa.AAL1, At: now}}}
	for _, token := range []Token{
		{ID: "stamped", UserID: "u", TokenHash: "one", CreatedAt: now, Assurance: &proof, ProofStamp: identity.StampProvenance(now, "pat", "u", "stamped")},
		{ID: "legacy", UserID: "u", TokenHash: "two", CreatedAt: now},
	} {
		if err := s.Create(t.Context(), token); err != nil {
			t.Fatal(err)
		}
	}
	heads, err := s.ProofHeads(t.Context(), "u")
	if err != nil {
		t.Fatal(err)
	}
	records, err := s.ProofRecords(t.Context(), "u")
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 2 || len(heads) != 2 {
		t.Fatalf("%d records and %d heads, want 2 of each", len(records), len(heads))
	}
	byID := map[string]auth.ProofRecord{}
	for _, h := range heads {
		byID[h.ID] = h
	}
	for _, r := range records {
		h := byID[r.ID]
		if !reflect.DeepEqual(h, r.Head()) {
			t.Errorf("the head of %s is %+v", r.ID, h)
		}
		if r.ID == "stamped" && (len(r.Assurance.Proofs) != 1 || len(h.Assurance.Proofs) != 0 || h.Assurance.Version != mfa.AssuranceVersion) {
			t.Errorf("the record keeps %+v and its head %+v", r.Assurance, h.Assurance)
		}
	}
}
