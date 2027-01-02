package admin

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/iterion-cloud/iterion/pkg/llmgateway/catalog"
	"github.com/iterion-cloud/iterion/pkg/llmgateway/ledger"
)

var (
	// ErrInvalid refuses what an administrator asked for, which no retry makes
	// right.
	ErrInvalid = errors.New("gateway administration")
	// ErrOpen refuses to remove a gateway through which calls may leave.
	ErrOpen = errors.New("gateway administration: pause the whole gateway first, a call can leave through it")
)

func invalid(format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{ErrInvalid}, args...)...)
}

// Decide changes the settings of a budget at the revision rev, the one its
// administrator saw; zero opens it. The budget of a member that nobody opened
// starts from what the team gives its new members, which its view says. It is
// ErrGone unless iterion says that the organization, the team or the member is
// active now, which is read after rev was: see the package's comment.
func (a *Admin) Decide(ctx context.Context, id ledger.HolderID, rev int64, change func(*ledger.Settings)) error {
	h, err := a.holder(ctx, id)
	if err != nil {
		return err
	}
	if h.Rev != rev {
		return fmt.Errorf("%w: %s", ledger.ErrConflict, id)
	}
	if member, ok := strings.CutPrefix(string(id), "member:"); ok && !h.Opened() {
		team, _, _ := strings.Cut(member, "/")
		t, err := a.holder(ctx, ledger.Team(team))
		if err != nil {
			return err
		}
		h.Settings = startOf(t)
	}
	change(&h.Settings)
	if err := h.Validate(); err != nil {
		return invalid("%w", err)
	}
	if err := a.active(ctx, id); err != nil {
		return err
	}
	return a.flows(ctx, id, a.Ledger.Configure(ctx, id, rev, h.Settings))
}

// active returns nil if iterion has whom the budget is of, and does not hold them
// back.
func (a *Admin) active(ctx context.Context, id ledger.HolderID) error {
	kind, name, _ := strings.Cut(string(id), ":")
	s := Active
	var err error
	switch kind {
	case "org":
		s, err = a.Directory.Org(ctx, name)
	case "team":
		_, s, err = a.Directory.Team(ctx, name)
	case "member":
		team, user, _ := strings.Cut(name, "/")
		return a.member(ctx, team, user)
	case "key":
		k, err := a.Catalog.Key(ctx, name)
		if err == nil && k.Revoked != nil {
			err = catalog.ErrRevoked
		}
		return err
	}
	if err == nil && s != Active {
		err = ErrGone
	}
	return err
}

// flows is asked after a write that may let calls leave, which answered err. The
// budget of the whole platform is the one that every call needs: while it is open,
// iterion remembers that it has a gateway, whatever a removal did meanwhile. A
// write that failed may be made, unless it was refused.
func (a *Admin) flows(ctx context.Context, id ledger.HolderID, err error) error {
	if id != ledger.Global || errors.Is(err, ledger.ErrConflict) || errors.Is(err, ledger.ErrNoHolder) {
		return err
	}
	return errors.Join(err, remember(ctx, a.Installation))
}

// rememberWithin bounds a record that a request leaves behind.
const rememberWithin = 10 * time.Second

// remember records in iterion that it has a gateway, whatever becomes of the
// request: calls can leave already.
func remember(ctx context.Context, i Installation) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), rememberWithin)
	defer cancel()
	if err := i.Install(ctx); err != nil {
		return fmt.Errorf("gateway administration: record in iterion that the gateway is open: %w", err)
	}
	return nil
}

// flowing reports whether the budget of the whole platform lets calls leave.
func (a *Admin) flowing(ctx context.Context) (bool, error) {
	h, err := a.holder(ctx, ledger.Global)
	return h.Rev > 0 && len(h.Stops) == 0, err
}

// Pause refuses every call of a budget until Resume. Whom it is of is asked only
// for one that nobody opened: a pause waits for nothing else.
func (a *Admin) Pause(ctx context.Context, id ledger.HolderID, by string) error {
	h, err := a.holder(ctx, id)
	if err == nil && h.Rev == 0 {
		err = a.active(ctx, id)
	}
	if err != nil {
		return err
	}
	return a.Ledger.Stop(ctx, id, ledger.StopPaused, a.mark(by))
}

// Resume lifts a pause, at the revision the administrator saw. What closed the
// access otherwise stays.
func (a *Admin) Resume(ctx context.Context, id ledger.HolderID, rev int64) error {
	return a.flows(ctx, id, a.Ledger.Lift(ctx, id, rev, ledger.StopPaused))
}

// TopUp sets what a budget may spend on top of its limit in one window, the one
// the administrator saw: ledger.ErrWindowOver when it is over.
func (a *Admin) TopUp(ctx context.Context, id ledger.HolderID, rev int64, p ledger.Period, window string, amount ledger.Micros) error {
	if amount < 0 || amount > ledger.MaxLimit {
		return invalid("a top-up of %d is outside 0..%d", amount, ledger.MaxLimit)
	}
	h, err := a.holder(ctx, id)
	if err != nil {
		return err
	}
	if h.Rev != rev {
		return fmt.Errorf("%w: %s", ledger.ErrConflict, id)
	}
	if _, limited := h.Limits[p]; !limited {
		return invalid("no %s limit to top up", p)
	}
	return a.Books.TopUp(ctx, id, rev, p, window, amount)
}

// Retire forgets that iterion has a gateway, for good once no server is told where
// it is any more: accesses then end here without it. It is ErrOpen unless the
// whole gateway is paused, or was never opened. lost is the administrator's word
// that its database is gone, which nothing can check.
func (l *Link) Retire(ctx context.Context, lost bool) error {
	if lost {
		return l.installation.Remove(ctx)
	}
	a, err := l.reach(ctx)
	if a == nil {
		return err
	}
	closed := func() error {
		open, err := a.flowing(ctx)
		if err == nil && open {
			err = ErrOpen
		}
		return err
	}
	if err := closed(); err != nil {
		return err
	}
	// Even a removal that failed may be made. Whoever opens the gateway from here on
	// puts the mark back after their write, and whoever did before is seen.
	removed := l.installation.Remove(ctx)
	if err := closed(); err != nil {
		return errors.Join(err, removed, remember(ctx, l.installation))
	}
	return removed
}

// Admin returns the administration, nil when no gateway was ever connected.
func (l *Link) Admin(ctx context.Context) (*Admin, error) { return l.reach(ctx) }
