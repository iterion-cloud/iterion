package auth

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/identity"
)

func TestEmailActStanding(t *testing.T) {
	for _, test := range []string{"commit", "aborted", "generation", "revoked lineage", "changed status", "missing lineage", "unrelated identity"} {
		t.Run(test, func(t *testing.T) {
			s, u := passwordFixture(t, true)
			s.bootstrapAdminEmail = ""
			s.bootstrapAdminPassword = ""
			ctx := t.Context()
			id := signInForAct(t, s, u, initialPassword)
			row := EmailChange{ID: u.ID, UserID: u.ID, FromEmail: u.Email, ToEmail: "new@example.org", TokenHash: HashRefreshToken("synthetic"), Generation: id.SessionGeneration, CreatedAt: s.now(), ExpiresAt: s.now().Add(time.Hour)}
			if test == "unrelated identity" {
				other := id
				other.UserID = "other"
				if err := s.putEmailAct(WithIdentity(ctx, other), u, row); !errors.Is(err, ErrNotDerivable) {
					t.Fatal("request accepted for another user")
				}
				return
			}
			if test == "missing lineage" {
				checkRecord(t, s.emailChanges.Put(ctx, row))
			} else {
				current, err := s.store.GetUser(ctx, u.ID)
				checkRecord(t, err)
				checkRecord(t, s.putEmailAct(WithIdentity(ctx, id), current, row))
			}
			askReset(t, s, u)
			switch test {
			case "aborted":
				s.records.acts.runner = failActAfterWrite{s.records.acts.runner}
			case "generation":
				_, err := s.sessions.RecordAccountRevocation(ctx, u.ID, s.now(), false)
				checkRecord(t, err)
			case "revoked lineage":
				_, err := s.sessions.RevokeSession(ctx, id.SessionLineage, s.now())
				checkRecord(t, err)
			case "changed status":
				checkRecord(t, s.records.acts.runner.Run(ctx, func(tx context.Context) error {
					_, err := s.store.WriteCredential(tx, u.ID, identity.CredentialWrite{Standing: true})
					return err
				}))
			}
			act, err := WithActID(ctx, "")
			checkRecord(t, err)
			result, err := s.ConfirmEmailChange(act, "synthetic")
			if test == "commit" {
				checkRecord(t, err)
				if result.User.Email != row.ToEmail || result.User.CredentialVersion != u.CredentialVersion+1 {
					t.Fatal("move not committed")
				}
				if _, err = s.resets.GetByTokenHash(ctx, HashRefreshToken("synthetic")); !errors.Is(err, ErrResetNotFound) {
					t.Fatal("reset survived address change")
				}
				replay, err := s.ConfirmEmailChange(act, "synthetic")
				if err != nil || !replay.Replayed {
					t.Fatal("repeat confirmation ran twice")
				}
				return
			}
			if err == nil {
				t.Fatal("committed on lost standing or after failure")
			}
			if test == "aborted" && !errors.Is(err, errAbortAct) {
				t.Fatal("did not reach transaction")
			}
			current, err := s.store.GetUser(ctx, u.ID)
			checkRecord(t, err)
			if current.Email != row.FromEmail || current.CredentialVersion != u.CredentialVersion {
				t.Fatal("failed confirmation changed address")
			}
			rec, err := s.emailChanges.GetByTokenHash(ctx, row.TokenHash)
			checkRecord(t, err)
			if rec.ConsumedAt != nil {
				t.Fatal("failed confirmation spent link")
			}
			_, err = s.resets.GetByTokenHash(ctx, HashRefreshToken("synthetic"))
			checkRecord(t, err)
		})
	}
}
