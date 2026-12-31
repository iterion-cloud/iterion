package auth

import (
	"context"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
)

// proofReads counts what a service reads of the account's proof rows.
type proofReads struct {
	ProofStore
	records, heads, proofs int
}

func (r *proofReads) ProofRecords(ctx context.Context, id string) ([]ProofRecord, error) {
	r.records++
	return r.ProofStore.ProofRecords(ctx, id)
}

func (r *proofReads) ProofHeads(ctx context.Context, id string) ([]ProofRecord, error) {
	r.heads++
	rows, err := r.ProofStore.ProofHeads(ctx, id)
	for _, row := range rows {
		if row.Assurance != nil {
			r.proofs += len(row.Assurance.Proofs)
		}
	}
	return rows, err
}

func TestMemoryProofHeads(t *testing.T) { proofHeadsContract(t, memoryActPods) }
func TestMongoProofHeads(t *testing.T)  { proofHeadsContract(t, mongoActPods) }

func proofHeadsContract(t *testing.T, pods atomicPods) {
	t.Run("a head says what its record does", func(t *testing.T) {
		a, _, _, u := pods(t)
		ctx := t.Context()
		signInForAct(t, a, u, challengeFixturePassword)
		sessions := a.sessions.(provenanceSessions)
		now := time.Now().UTC().Truncate(time.Millisecond)
		proof := mfa.Proof{FactorID: "password", FactorVersion: 1, Method: mfa.KindPassword, Level: mfa.AAL1, At: now, Anchors: mfa.Anchors{mfa.Mail}, Challenge: 1, Opening: true}
		stamp := func(id string) *identity.ProvenanceStamp { return identity.StampProvenance(now, "session", u.ID, id) }
		// A row that a binary from before the enforcement step wrote after its claim.
		older := stamp("older")
		older.Steps = []string{mfa.RecordsStep}
		claimed := writerEpoch{mfa.EnforcementStep: now.Add(-24 * time.Hour)}
		for id, row := range map[string]Session{
			"older":       {Assurance: &mfa.Assurance{Version: mfa.AssuranceVersion, Proofs: []mfa.Proof{proof}}, ProofStamp: older},
			"several":     {Assurance: &mfa.Assurance{Version: mfa.AssuranceVersion, Proofs: []mfa.Proof{proof, proof, proof}}, ProofStamp: stamp("several")},
			"successor":   {LineageID: "several", Assurance: &mfa.Assurance{Version: mfa.AssuranceVersion, Proofs: []mfa.Proof{proof}}, ProofStamp: stamp("several")},
			"restricted":  {Assurance: &mfa.Assurance{Version: mfa.AssuranceVersion, PostClaim: true, MarkedRestricted: true}, ProofStamp: stamp("restricted")},
			"legacy":      {},
			"no-stamp":    {Assurance: &mfa.Assurance{Version: mfa.AssuranceVersion, Proofs: []mfa.Proof{proof}}},
			"other-stamp": {Assurance: &mfa.Assurance{Version: mfa.AssuranceVersion, Proofs: []mfa.Proof{proof}}, ProofStamp: stamp("elsewhere")},
			"version":     {Assurance: &mfa.Assurance{Version: mfa.AssuranceVersion + 1, Proofs: []mfa.Proof{proof}}, ProofStamp: stamp("version")},
			"no-version":  {Assurance: &mfa.Assurance{Proofs: []mfa.Proof{proof}}, ProofStamp: stamp("no-version")},
		} {
			row.ID, row.UserID, row.TokenHash, row.IssuedAt, row.ExpiresAt = id, u.ID, "synthetic-"+id, now, now.Add(time.Hour)
			checkRecord(t, sessions.CreateSession(ctx, row))
		}
		records, err := sessions.ProofRecords(ctx, u.ID)
		checkRecord(t, err)
		heads, err := sessions.ProofHeads(ctx, u.ID)
		checkRecord(t, err)
		byID := func(x, y ProofRecord) int { return strings.Compare(x.ID, y.ID) }
		slices.SortFunc(records, byID)
		slices.SortFunc(heads, byID)
		if len(records) < 9 || len(heads) != len(records) {
			t.Fatalf("%d records and %d heads", len(records), len(heads))
		}
		annotated := 0
		for i, r := range records {
			if !reflect.DeepEqual(heads[i], r.Head()) {
				t.Errorf("the head of %s is %+v, want %+v", r.ID, heads[i], r.Head())
			}
			got, want := claimed.annotated("session", heads[i]), claimed.annotated("session", r)
			if got != want {
				t.Errorf("the head of %s is annotated: %t, its record: %t", r.ID, got, want)
			}
			if r.ID == "older" && (want || !writerEpoch(nil).annotated("session", r)) {
				t.Error("the claim does not tell an older writer's row")
			}
			if want {
				annotated++
			}
		}
		if annotated < 4 || annotated > len(records)-6 {
			t.Fatalf("%d of %d rows annotated: the rows no longer tell the two apart", annotated, len(records))
		}
	})
	t.Run("a request reads no proof, and the proofs of a row to annotate", func(t *testing.T) {
		a, _, _, u := pods(t)
		ctx := t.Context()
		for range 3 {
			signInForAct(t, a, u, challengeFixturePassword)
		}
		sessions := a.sessions.(provenanceSessions)
		reads := &proofReads{ProofStore: sessions}
		a.records.backfill.Sessions = reads
		_, _, err := a.facts(ctx, u)
		checkRecord(t, err)
		if reads.heads == 0 || reads.records != 0 || reads.proofs != 0 {
			t.Fatalf("a request read %d heads, %d records and %d proofs", reads.heads, reads.records, reads.proofs)
		}
		now := time.Now().UTC().Truncate(time.Millisecond)
		checkRecord(t, sessions.CreateSession(ctx, Session{ID: "older-writer", UserID: u.ID, TokenHash: "synthetic", IssuedAt: now.Add(-24 * time.Hour), ExpiresAt: now.Add(time.Hour)}))
		_, _, err = a.facts(ctx, u)
		checkRecord(t, err)
		if reads.records != 1 {
			t.Fatalf("a row to annotate made %d reads of the proofs, want 1", reads.records)
		}
		rows, err := sessions.ProofRecords(ctx, u.ID)
		checkRecord(t, err)
		i := slices.IndexFunc(rows, func(r ProofRecord) bool { return r.ID == "older-writer" })
		if i < 0 || !rows[i].valid("session") {
			t.Fatalf("the row of an older writer stays unannotated: %+v", rows)
		}
		_, _, err = a.facts(ctx, u)
		checkRecord(t, err)
		if reads.records != 1 {
			t.Fatalf("an annotated account reads its proofs again (%d reads)", reads.records)
		}
	})
}
