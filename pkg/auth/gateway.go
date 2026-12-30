package auth

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
	"github.com/iterion-cloud/iterion/pkg/llmgateway/ledger"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
)

// Gateway is the LLM gateway's side of what ends here: the access of a member in
// a team, of a team or of an organization, each the holder of a budget. Its keys
// would go on spending (ADR-196, decision 2).
type Gateway interface {
	// Ending refuses every call of the holders whose access is about to end. end
	// names this end, and no other.
	Ending(ctx context.Context, end string, holders []ledger.HolderID, by string) error
	// Settle reads here how it went, and closes or opens the accesses to match.
	// It runs outside any transaction. The end is empty after a write that ended
	// nothing.
	Settle(ctx context.Context, end string, holders []ledger.HolderID) error
}

// ErrGatewayAccess refuses a removal whose access to the LLM gateway could not
// be closed first. Nothing was changed.
var ErrGatewayAccess = errors.New("the LLM gateway did not close the access, so nothing was changed; try again, the server's log says why")

// gatewayError is an ErrGatewayAccess that keeps its cause for the code and the
// log: it names the gateway's database, which is not the caller's to read.
type gatewayError struct{ cause error }

func (gatewayError) Error() string     { return ErrGatewayAccess.Error() }
func (e gatewayError) Unwrap() []error { return []error{ErrGatewayAccess, e.cause} }

const (
	// endingTimeout bounds what a removal waits for the gateway before its
	// write, inside a transaction of ten seconds.
	endingTimeout = 3 * time.Second
	// settleTimeout bounds what it waits after, less when the gateway already
	// failed. The gateway's reconciliation settles what is left.
	settleTimeout = 10 * time.Second
)

type gatewayEnds struct {
	gateway Gateway
	logger  *iterlog.Logger
}

// SetGateway wires the LLM gateway. A process that writes identities wires it as
// soon as a gateway was ever installed, reachable or not.
func (s *Service) SetGateway(g Gateway) { s.gateway.gateway = g }

type gatewayKey struct{}

type gatewayMode int

const (
	gatewayFirst gatewayMode = iota // no end without the gateway
	gatewayTried                    // the end goes on without it
	gatewayDone                     // there is nothing to end there
)

// withGateway sets what the ends written under ctx owe the gateway. By default
// they wait for it and fail with it.
//
// gatewayTried is for what waits for nobody: an erasure the law asks for, or
// taking back a grant just made. The reconciliation closes what the gateway did
// not. gatewayDone is for the rows of an account or an organization whose access
// ended as a whole before them.
func withGateway(ctx context.Context, m gatewayMode) context.Context {
	return context.WithValue(ctx, gatewayKey{}, m)
}

// WithoutGateway is for what must end although the LLM gateway cannot close it:
// taking back a grant just made, or finishing a removal that has begun. The
// gateway's reconciliation closes the access.
func WithoutGateway(ctx context.Context) context.Context { return withGateway(ctx, gatewayTried) }

func (e *gatewayEnds) mode(ctx context.Context) gatewayMode {
	if e == nil || e.gateway == nil {
		return gatewayDone
	}
	m, _ := ctx.Value(gatewayKey{}).(gatewayMode)
	return m
}

// coveredKey carries the holders that an end around this one took care of.
type coveredKey struct{}

// uncovered returns the holders that no end around this one took care of. The end
// of a team is the end of its members.
func uncovered(ctx context.Context, holders []ledger.HolderID) []ledger.HolderID {
	outer, _ := ctx.Value(coveredKey{}).([]ledger.HolderID)
	return slices.DeleteFunc(slices.Clone(holders), func(h ledger.HolderID) bool {
		kind, name, _ := strings.Cut(string(h), ":")
		team, _, _ := strings.Cut(name, "/")
		return slices.Contains(outer, h) || kind == "member" && slices.Contains(outer, ledger.Team(team))
	})
}

// access names the holders whose access a write ends or gives back. It is asked
// before the write, then after: an account may have joined a team meanwhile.
type access func(context.Context) ([]ledger.HolderID, error)

func only(holders ...ledger.HolderID) access {
	return func(context.Context) ([]ledger.HolderID, error) { return slices.Clone(holders), nil }
}

// everywhere is the access of an account in each of its teams.
func (g grantGuard) everywhere(user string) access {
	return func(ctx context.Context) ([]ledger.HolderID, error) {
		all, err := g.ListMembershipsByUser(ctx, user)
		if err != nil {
			return nil, fmt.Errorf("auth: read the teams of account %s: %w", user, err)
		}
		holders := make([]ledger.HolderID, 0, len(all))
		for _, m := range all {
			holders = append(holders, ledger.Member(m.TeamID, user))
		}
		return holders, nil
	}
}

// ending runs write, which ends the access who names, between the two calls of
// the gateway. The ends that write makes under its context are part of this one,
// but for the holders that who did not name.
func (e *gatewayEnds) ending(ctx context.Context, who access, write func(context.Context) error) error {
	mode := e.mode(ctx)
	if mode == gatewayDone {
		return write(ctx)
	}
	all, err := who(ctx)
	if err != nil && mode == gatewayFirst { // iterion's own failure
		return err
	}
	holders := uncovered(ctx, all)
	if len(all) > 0 && len(holders) == 0 {
		return write(ctx)
	}
	outer, _ := ctx.Value(coveredKey{}).([]ledger.HolderID)
	within := func() error { return write(context.WithValue(ctx, coveredKey{}, slices.Concat(outer, holders))) }
	by := "iterion"
	if id, ok := FromContext(ctx); ok && id.UserID != "" {
		by = id.UserID
	}
	end := newEnd()
	if err == nil {
		bounded, cancel := context.WithTimeout(ctx, endingTimeout)
		err = e.gateway.Ending(bounded, end, holders, by)
		cancel()
	}
	switch {
	case err == nil:
	case mode == gatewayTried:
		e.logger.Error("auth: an access ends without the LLM gateway, whose reconciliation will close %v: %v", holders, err)
		return within()
	default:
		e.logger.Error("auth: nothing ends: the LLM gateway did not close %v: %v", holders, err)
		// Whatever it did close opens again.
		return e.settled(ctx, endingTimeout, end, only(holders...), func() error { return gatewayError{err} })
	}
	return e.settled(ctx, settleTimeout, end, func(ctx context.Context) ([]ledger.HolderID, error) {
		now, err := who(ctx)
		return slices.Concat(holders, now), err
	}, within)
}

func newEnd() string {
	var b [12]byte
	_, _ = rand.Read(b[:]) // never fails
	return hex.EncodeToString(b[:])
}

// settled runs write, then settles, whatever became of it: at once, or when the
// transaction of ctx is over.
func (e *gatewayEnds) settled(ctx context.Context, bound time.Duration, end string, who access, write func() error) error {
	if e.mode(ctx) == gatewayDone {
		return write()
	}
	settle := func() {
		ctx, cancel := context.WithTimeout(context.Background(), bound)
		defer cancel()
		holders, err := who(ctx)
		slices.Sort(holders)
		if err = errors.Join(err, e.gateway.Settle(ctx, end, slices.Compact(holders))); err != nil {
			e.logger.Error("auth: the access of %v to the LLM gateway waits for its reconciliation: %v", holders, err)
		}
	}
	if credentialtx.InTransaction(ctx) {
		credentialtx.Finally(ctx, settle)
	} else {
		defer settle()
	}
	return write()
}

// EndTeam runs write, which deletes a team and its memberships: the end of the
// team at the gateway is the end of its members there, however many they are.
func (s *Service) EndTeam(ctx context.Context, teamID string, write func(context.Context) error) error {
	return s.gateway.ending(ctx, only(ledger.Team(teamID)), write)
}

// EndOrgMember runs write, which removes an account from every team of an
// organization. All of these accesses are closed before the first is removed; one
// that is granted meanwhile is an end of its own.
func (s *Service) EndOrgMember(ctx context.Context, orgID, userID string, write func(context.Context) error) error {
	who := func(ctx context.Context) ([]ledger.HolderID, error) {
		teams, err := s.store.ListTeamsByOrg(ctx, orgID)
		if err != nil {
			return nil, fmt.Errorf("auth: read the teams of organization %s: %w", orgID, err)
		}
		held, err := s.store.ListMembershipsByUser(ctx, userID)
		if err != nil {
			return nil, fmt.Errorf("auth: read the teams of account %s: %w", userID, err)
		}
		var holders []ledger.HolderID
		for _, m := range held {
			if slices.ContainsFunc(teams, func(t identity.Team) bool { return t.ID == m.TeamID }) {
				holders = append(holders, ledger.Member(m.TeamID, userID))
			}
		}
		return holders, nil
	}
	return s.gateway.ending(ctx, who, write)
}

// The writes that end an access, or give one back. Every one of the service and
// of the server goes through the guard.

func (g grantGuard) DeleteMembership(ctx context.Context, userID, teamID string) error {
	return g.gateway.ending(ctx, only(ledger.Member(teamID, userID)), func(ctx context.Context) error { return g.Store.DeleteMembership(ctx, userID, teamID) })
}

func (g grantGuard) PatchUser(ctx context.Context, id string, p identity.UserPatch) (u identity.User, err error) {
	write := func(ctx context.Context) (err error) { u, err = g.Store.PatchUser(ctx, id, p); return err }
	switch {
	case p.Status == nil:
		err = write(ctx)
	case p.Status.SignInRefused():
		err = g.gateway.ending(ctx, g.everywhere(id), write)
	default:
		err = g.gateway.settled(ctx, settleTimeout, "", g.everywhere(id), func() error { return write(ctx) })
	}
	return u, err
}

func (g grantGuard) MarkUserErased(ctx context.Context, id string) (u identity.User, err error) {
	err = g.gateway.ending(withGateway(ctx, gatewayTried), g.everywhere(id), func(ctx context.Context) (err error) { u, err = g.Store.MarkUserErased(ctx, id); return err })
	return u, err
}

// active is a status under which a team or an organization may spend.
func active(s identity.TeamStatus) bool { return s == "" || s == identity.TeamStatusActive }

func (g grantGuard) PatchTeam(ctx context.Context, id string, p identity.TeamPatch) (t identity.Team, err error) {
	write := func(ctx context.Context) (err error) { t, err = g.Store.PatchTeam(ctx, id, p); return err }
	switch {
	case p.Status == nil:
		err = write(ctx)
	case active(*p.Status):
		err = g.gateway.settled(ctx, settleTimeout, "", only(ledger.Team(id)), func() error { return write(ctx) })
	default:
		err = g.gateway.ending(ctx, only(ledger.Team(id)), write)
	}
	return t, err
}

func (g grantGuard) DeleteTeam(ctx context.Context, id string) error {
	return g.gateway.ending(ctx, only(ledger.Team(id)), func(ctx context.Context) error { return g.Store.DeleteTeam(ctx, id) })
}

func (g grantGuard) UpdateOrg(ctx context.Context, o identity.Org) error {
	write := func(ctx context.Context) error { return g.Store.UpdateOrg(ctx, o) }
	if active(o.Status) {
		return g.gateway.settled(ctx, settleTimeout, "", only(ledger.Org(o.ID)), func() error { return write(ctx) })
	}
	return g.gateway.ending(ctx, only(ledger.Org(o.ID)), write)
}

func (g grantGuard) DeleteOrg(ctx context.Context, id string) error {
	return g.gateway.ending(ctx, only(ledger.Org(id)), func(ctx context.Context) error { return g.Store.DeleteOrg(ctx, id) })
}
