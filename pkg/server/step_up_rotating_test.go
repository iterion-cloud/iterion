package server

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
)

// Interleave a second pod's request synchronously after the retirement
// commits, before Refresh on the first pod can write its successor.
type refreshGap struct {
	after func(auth.SessionStore, time.Time) error
}

type retiringSessions struct {
	auth.SessionStore
	gap *refreshGap
}

func (g *refreshGap) install(c *auth.Config) {
	c.Sessions = &retiringSessions{SessionStore: c.Sessions, gap: g}
}

func (s *retiringSessions) RotateSession(ctx context.Context, id string, rot auth.Rotation) (time.Time, bool, error) {
	at, ok, err := s.SessionStore.RotateSession(ctx, id, rot)
	if err == nil && ok && s.gap.after != nil {
		run := s.gap.after
		s.gap.after = nil
		err = run(s.SessionStore, at)
	}
	return at, ok, err
}

func TestStepUpRotating(t *testing.T) {
	for _, name := range []string{"Direct", "Callback", "Answer", "Expired", "SignedOut"} {
		var gap refreshGap
		policyScenario(t, name, true, "", func(f *policyFixture) {
			checkRotating(newFlowFixture(f, false, false), nil, &gap, name)
		}, gap.install)
	}
}

func TestMongoStepUpRotating(t *testing.T) {
	for _, name := range []string{"Direct", "Callback", "Answer", "Expired", "SignedOut"} {
		t.Run(name, func(t *testing.T) {
			var gap refreshGap
			q, db := stepUpMongoForge(t, identity.RoleOwner, false, gap.install)
			checkRotating(q, db, &gap, name)
		})
	}
}

func checkRotating(q *flowFixture, db *mongo.Database, gap *refreshGap, name string) {
	ctx := q.Context()
	access := q.member.AccessToken
	refresh := q.member.RefreshToken
	id, err := q.a.signer.Verify(access)
	if err != nil {
		q.Fatal("missing original identity")
	}
	flow := q.start(access)
	var answer string
	if name == "Answer" || name == "Expired" || name == "SignedOut" {
		if db == nil {
			time.Sleep(6 * time.Minute)
		} else {
			ageStepUpSession(q.policyFixture, db)
		}
		w := q.do(q.a, access, "POST", stepUpBegin, "", 403)
		prompt := policyResult[stepUpResponse](q.T, w).Challenge
		if prompt == nil {
			q.Fatal("missing challenge")
		}
		answer = stepBody(q.T, *prompt, mfa.KindRecovery, q.answers.recovery)
	}
	const horizon = 5 * time.Minute
	lost := errors.New("retirement acknowledgment lost")
	var replacement auth.Identity
	gap.after = func(s auth.SessionStore, at time.Time) error {
		if _, live, err := s.LiveLineageSession(ctx, id.UserID, id.SessionLineage); err != nil || live {
			q.Fatal("expected a refresh without a live successor")
		}
		// Freeze only the memory store clock at the inclusive deadline,
		// or one store tick beyond it. Mongo uses its own primary clock.
		if db == nil {
			at = at.Add(horizon)
			if name == "Expired" {
				at = at.Add(time.Millisecond)
			}
			s.(interface{ SetClock(func() time.Time) }).SetClock(func() time.Time { return at })
		} else if name == "Expired" {
			change, err := db.Collection(auth.SessionsCollectionName).UpdateOne(ctx,
				bson.M{"user_id": id.UserID, "lineage": id.SessionLineage, "revoked_at": at},
				bson.M{"$set": bson.M{"revoked_at": at.Add(-horizon - time.Millisecond)}})
			if err != nil || change.ModifiedCount != 1 {
				q.Fatal("could not age the retired row")
			}
		}
		if name == "SignedOut" {
			if err := q.b.authSvc.Logout(ctx, refresh); err != nil {
				q.Fatal("could not end the rotating session")
			}
		}
		switch name {
		case "Direct":
			w := q.do(q.b, access, "POST", "/api/me/tokens", `{"name":"in-flight","team_id":"tx"}`, 201)
			minted := policyResult[patCreatedView](q.T, w)
			row, err := q.a.pats.Get(ctx, minted.PAT.ID)
			if err != nil || row.TeamID != "tx" || row.Assurance == nil {
				q.Fatal("missing committed credential")
			}
			origin, err := s.GetSessionByTokenHash(ctx, auth.HashRefreshToken(refresh))
			if err != nil || origin.Assurance == nil || !reflect.DeepEqual(row.Assurance.Proofs, origin.Assurance.Proofs) {
				q.Fatal("direct write did not carry the rotating lineage's proofs")
			}
		case "Callback":
			q.complete(flow, 302)
		case "Answer":
			w := q.do(q.b, access, "POST", stepUpVerify, answer, 200)
			reply := policyResult[AuthSessionResponse](q.T, w)
			var err error
			replacement, err = q.b.signer.Verify(reply.AccessToken)
			if err != nil || replacement.UserID != id.UserID || replacement.SessionLineage == id.SessionLineage || replacement.SessionGeneration != id.SessionGeneration {
				q.Fatal("answer did not replace only the proving lineage")
			}
			q.complete(flow, 403)
		case "SignedOut", "Expired":
			q.do(q.b, access, "POST", "/api/me/tokens", `{"name":"late","team_id":"tx"}`, 401)
			q.complete(flow, 403)
			q.do(q.b, access, "POST", stepUpVerify, answer, 401)
			if name == "Expired" {
				return lost
			}
		}
		return nil
	}
	out, err := q.a.authSvc.Refresh(ctx, refresh, "ua", "ip")
	if gap.after != nil {
		q.Fatal("refresh did not retire the predecessor")
	}
	switch name {
	case "Direct", "Callback":
		if err != nil || out.RefreshToken == "" {
			q.Fatal("refresh lost an ordinary race")
		}
		next, err := q.b.signer.Verify(out.AccessToken)
		if err != nil || next.SessionLineage != id.SessionLineage || next.SessionGeneration != id.SessionGeneration {
			q.Fatal("ordinary rotation replaced the root")
		}
		q.do(q.b, out.AccessToken, "GET", policyMe, "", 200)
		// In the other order the original bearer and the original
		// pending callback still refer to that same, now live, root.
		if name == "Direct" {
			q.complete(flow, 302)
		} else {
			q.mint(access, "tx")
		}
	case "Expired", "Answer", "SignedOut":
		want := auth.ErrSessionRevoked
		if name == "Expired" {
			want = lost
		}
		if !errors.Is(err, want) || out.AccessToken != "" || out.RefreshToken != "" {
			q.Fatal("refresh delivered an obsolete successor")
		}
		if _, err := q.b.authSvc.CheckStanding(ctx, id); !errors.Is(err, auth.ErrSessionRevoked) {
			q.Fatal("old session recovered standing")
		}
		if rows, err := q.a.pats.ListByUser(ctx, id.UserID); err != nil || len(rows) != 0 {
			q.Fatal("retired lineage left a personal credential")
		}
		if name == "Answer" {
			if _, err := q.a.authSvc.CheckStanding(ctx, replacement); err != nil {
				q.Fatal("late successor damaged the winning root")
			}
		}
	}
}
