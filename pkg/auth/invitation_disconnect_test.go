package auth

import (
	"context"
	"errors"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
)

type disconnectedInvitationStore struct {
	*identity.MemoryStore
	cancel      context.CancelFunc
	inserted    bool
	check, undo context.Context
}

func (s *disconnectedInvitationStore) CreateInvitation(ctx context.Context, inv identity.Invitation) error {
	if err := s.MemoryStore.CreateInvitation(ctx, inv); err != nil {
		return err
	}
	s.inserted = true
	s.cancel()
	return nil
}

func (s *disconnectedInvitationStore) GetUserHoldingEmail(ctx context.Context, email string) (identity.User, error) {
	if !s.inserted {
		return s.MemoryStore.GetUserHoldingEmail(ctx, email)
	}
	s.check = ctx
	if err := ctx.Err(); err != nil {
		return identity.User{}, err
	}
	return identity.User{Status: identity.UserStatusErased}, nil
}

func (s *disconnectedInvitationStore) DeleteInvitation(ctx context.Context, id string) error {
	s.undo = ctx
	return s.MemoryStore.DeleteInvitation(ctx, id)
}

// The address disappeared as the invitation was written. A standalone insert
// needs a compensating delete. A staged insert still obeys its transaction.
func TestInvitationDisconnectAtAddressRecheck(t *testing.T) {
	for _, mode := range []string{"standalone", "transaction"} {
		t.Run(mode, func(t *testing.T) {
			bg := t.Context()
			request, cancel := context.WithCancel(bg)
			defer cancel()
			st := &disconnectedInvitationStore{MemoryStore: identity.NewMemoryStore(), cancel: cancel}
			s := newTestServiceOn(t, st, NewMemorySessionStore())
			user, err := s.Register(bg, "owner@example.org", "correcthorse", "Owner", "", "ua", "ip")
			if err != nil {
				t.Fatal(err)
			}
			mint := func(ctx context.Context) error {
				_, _, err := s.CreateInvitation(mintVerdictCtx(ctx), InvitationRequest{TeamID: user.ActiveTeamID, Email: "gone@example.org", Role: identity.RoleMember, InvitedBy: user.User.ID})
				return err
			}
			want := ErrGrantRefused
			if mode == "transaction" {
				err = credentialtx.SharedMemory().Run(request, mint)
				want = context.Canceled
			} else {
				err = mint(request)
			}
			if !errors.Is(err, want) || st.check == nil || st.undo == nil {
				t.Fatal("wrong cancellation at the address recheck")
			}
			if mode == "standalone" {
				_, checkBound := st.check.Deadline()
				_, undoBound := st.undo.Deadline()
				if !checkBound || !undoBound || st.check == st.undo {
					t.Fatal("the read and compensation need independent deadlines")
				}
			}
			invs, err := st.ListInvitationsByTeam(bg, user.ActiveTeamID)
			if err != nil || len(invs) != 0 {
				t.Fatal("unconfirmed invitation remained after disconnect")
			}
		})
	}
}
