package admin

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/iterion-cloud/iterion/pkg/identity"
)

// Identities is the Directory of an iterion's identity store.
type Identities struct{ Store identity.Store }

var _ Directory = Identities{}

// absent turns a missing row into an answer.
func absent(what, id string, err error) error {
	if err == nil || errors.Is(err, identity.ErrNotFound) {
		return nil
	}
	return fmt.Errorf("gateway administration: read %s %s: %w", what, id, err)
}

func status(s identity.TeamStatus, err error) Status {
	switch {
	case err != nil:
		return Gone
	case s != identity.TeamStatusActive:
		return Inactive
	}
	return Active
}

func (d Identities) Org(ctx context.Context, id string) (Status, error) {
	o, err := d.Store.GetOrg(ctx, id)
	return status(o.EffectiveStatus(), err), absent("organization", id, err)
}

func (d Identities) Team(ctx context.Context, id string) (string, Status, error) {
	t, err := d.Store.GetTeam(ctx, id)
	return t.OrgID, status(t.EffectiveStatus(), err), absent("team", id, err)
}

func (d Identities) Members(ctx context.Context, team string, users []string) (map[string]bool, error) {
	all, err := d.Store.ListMembershipsByTeam(ctx, team)
	if err != nil {
		return nil, fmt.Errorf("gateway administration: read the members of team %s: %w", team, err)
	}
	var in []string
	for _, m := range all {
		if slices.Contains(users, m.UserID) {
			in = append(in, m.UserID)
		}
	}
	out := map[string]bool{}
	if len(in) == 0 {
		return out, nil
	}
	accounts, err := d.Store.GetUsersByIDs(ctx, in)
	// An account whose row does not read signs in no more than a disabled one,
	// and must not keep the others from being judged.
	var corrupt *identity.BulkDecodeError
	if err != nil && !errors.As(err, &corrupt) {
		return nil, fmt.Errorf("gateway administration: read the accounts of team %s: %w", team, err)
	}
	for _, id := range in {
		u, there := accounts[id]
		out[id] = there && !u.Status.SignInRefused()
	}
	return out, nil
}
