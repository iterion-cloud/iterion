// Package admin is how iterion administers the LLM gateway: who has an access,
// and the keys (ADR-196, decision 2). It writes two databases' worth of truth
// into one of them, the gateway's, and judges no right: its caller does.
//
// An access ends by a stop on its holder, which every call asks. What ends in
// iterion is three steps, in this order: Ending puts a stop of its own, iterion
// writes, Settle makes the stops say what iterion says now, whether the write was
// made, refused or lost. What lifts a stop is three others: read the holder, then
// iterion, then write the holder at the revision that was read. Whatever their
// interleaving, no access is left open to somebody who left: who still saw them
// in iterion read the holder before the stop that Settle puts, so either that
// write finds a conflict or the stop comes after it. A process that dies on the
// way leaves its stop, which the reconciliation settles once it is old.
package admin

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/iterion-cloud/iterion/pkg/llmgateway/catalog"
	"github.com/iterion-cloud/iterion/pkg/llmgateway/ledger"
)

var (
	// ErrGone means iterion has no such team or member, or not an active one.
	ErrGone = errors.New("gateway administration: not an active member or team of iterion")
	// ErrNoAccess means nobody opened the gateway to the team or to its
	// organization, or that it is closed.
	ErrNoAccess = errors.New("gateway administration: the gateway is not open to this team")
	// ErrClosed means the member left or was disabled, and that an administrator
	// has not opened the access again.
	ErrClosed = errors.New("gateway administration: the member's access is closed")
	// ErrExists means the request created a key already. Its secret was shown
	// then, and is kept nowhere: rotating the key gives another one.
	ErrExists = errors.New("gateway administration: this key was issued already")
)

// Status is what iterion says of a team or of an organization.
type Status int

const (
	// Gone is one that iterion does not have, or no more.
	Gone Status = iota
	Inactive
	Active
)

// Directory is what iterion says of who uses the gateway. It reads iterion's
// primary when it is asked, never a cache. An absence is an answer; an error is
// none.
type Directory interface {
	Org(ctx context.Context, org string) (Status, error)
	// Team returns the organization of a team too, whatever that one's status.
	Team(ctx context.Context, team string) (org string, s Status, err error)
	// Members returns those of users who are in the team, and whether their
	// account is active.
	Members(ctx context.Context, team string, users []string) (map[string]bool, error)
}

// Admin writes the gateway's database.
type Admin struct {
	Catalog   catalog.Store
	Ledger    ledger.Store
	Directory Directory
	// Books is the ledger over Ledger, for what needs its protocol.
	Books *ledger.Ledger
}

// member returns nil if the account is active and in the team.
func (a *Admin) member(ctx context.Context, team, user string) error {
	in, err := a.Directory.Members(ctx, team, []string{user})
	if err == nil && !in[user] {
		err = ErrGone
	}
	return err
}

// OpenMember gives a member of a team a holder, without a limit of its own. A
// member whose access was closed stays closed: ErrClosed.
func (a *Admin) OpenMember(ctx context.Context, team, user string) error {
	id := ledger.Member(team, user)
	for range 5 { // another opening, or an edit
		h, err := a.holder(ctx, id)
		if err != nil {
			return err
		}
		if err := a.member(ctx, team, user); err != nil {
			return err
		}
		switch {
		case h.Closed():
			return ErrClosed
		case h.Opened():
			return nil
		}
		if err = a.Ledger.Configure(ctx, id, h.Rev, h.Settings); !errors.Is(err, ledger.ErrConflict) {
			return err
		}
	}
	return ledger.ErrConflict
}

// ReopenMember lifts what the member's departure put, once they are back. rev is
// the revision of the holder the administrator saw, never one read here: that
// would be after iterion was asked, or a departure the administrator did not see.
func (a *Admin) ReopenMember(ctx context.Context, team, user string, rev int64) error {
	if err := a.member(ctx, team, user); err != nil {
		return err
	}
	return a.Ledger.Lift(ctx, ledger.Member(team, user), rev, ledger.StopRemoved)
}

func (a *Admin) holder(ctx context.Context, id ledger.HolderID) (ledger.Holder, error) {
	found, err := a.Ledger.Holders(ctx, []ledger.HolderID{id})
	if err != nil {
		return ledger.Holder{}, fmt.Errorf("gateway administration: read %s: %w", id, err)
	}
	h := found[id]
	h.ID = id
	return h, nil
}

// NewKey is a key to issue.
type NewKey struct {
	// Request is drawn by the client, which sends it again after a lost answer.
	Request string
	Name    string
	// Team owns it; Member or Bot, one at most, uses it.
	Team, Member, Bot string
	Expires           time.Time
	Settings          ledger.Settings
}

// CreateKey issues a key and returns its secret, which is kept nowhere. The
// organization is the one iterion gives the team. A request that created a key
// already gets ErrExists, no secret, and that key if it is by the same person for
// the same owner: somebody else's is not theirs to read.
func (a *Admin) CreateKey(ctx context.Context, n NewKey, by string) (catalog.Key, string, error) {
	fail := func(err error) (catalog.Key, string, error) { return catalog.Key{}, "", err }
	if n.Request == "" {
		return fail(errors.New("gateway administration: a key without a request"))
	}
	if k, err := a.Catalog.KeyByRequest(ctx, n.Team, n.Request); err == nil {
		return n.repeated(k, by), "", ErrExists
	} else if !errors.Is(err, catalog.ErrNotFound) {
		return fail(err)
	}
	now, err := a.Ledger.Clock()
	if err != nil {
		return fail(err)
	}
	org, s, err := a.Directory.Team(ctx, n.Team)
	if err == nil && s == Active {
		s, err = a.Directory.Org(ctx, org)
	}
	if err != nil {
		return fail(err)
	}
	if s != Active {
		return fail(ErrGone)
	}
	k := catalog.Key{
		ID: newID(), Name: n.Name, Request: n.Request, Org: org, Team: n.Team, Member: n.Member, Bot: n.Bot,
		Expires: n.Expires, By: by,
		Created: now.Truncate(time.Millisecond), // as the database keeps it
	}
	secret, err := draw(&k)
	if err != nil {
		return fail(err)
	}
	if err := k.Validate(); err != nil {
		return fail(err)
	}
	above := []ledger.HolderID{ledger.Org(org), ledger.Team(n.Team)}
	found, err := a.Ledger.Holders(ctx, above)
	if err != nil {
		return fail(err)
	}
	for _, id := range above {
		if h := found[id]; !h.Opened() || h.Closed() {
			return fail(fmt.Errorf("%w: %s", ErrNoAccess, id))
		}
	}
	if n.Member != "" {
		if err := a.OpenMember(ctx, n.Team, n.Member); err != nil {
			return fail(err)
		}
	}
	// The holder comes first, so the key never lives without its limits. Its id
	// is this attempt's own: no other request writes them. An attempt that stops
	// here leaves a holder no key names, which counts nothing.
	own := ledger.Key(k.ID)
	if err := a.Ledger.Configure(ctx, own, 0, n.Settings); err != nil {
		return fail(err)
	}
	if err := a.Catalog.PutKey(ctx, k); errors.Is(err, catalog.ErrRepeated) {
		// Surely unused, unlike after an unclear answer. What fails here leaves
		// it, no worse.
		if a.Ledger.Stop(ctx, own, ledger.StopInactive, ledger.Mark{At: now, By: by}) == nil {
			_, _ = a.Ledger.Drop(ctx, own)
		}
		if k, err = a.Catalog.KeyByRequest(ctx, n.Team, n.Request); err != nil {
			return fail(err)
		}
		return n.repeated(k, by), "", ErrExists
	} else if err != nil {
		return fail(err)
	}
	k.Rev++
	return k, secret, nil
}

// repeated is what the request n, made again, may read of the key it finds.
func (n NewKey) repeated(k catalog.Key, by string) catalog.Key {
	if k.By != by || k.Member != n.Member || k.Bot != n.Bot {
		return catalog.Key{}
	}
	return k
}

func newID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return "k" + hex.EncodeToString(b[:])
}

// draw gives k a new secret, in place of all it had.
func draw(k *catalog.Key) (string, error) {
	secret := catalog.NewSecret()
	sum, ok := catalog.SecretDigest(secret)
	if !ok {
		return "", errors.New("gateway administration: a new secret has no digest")
	}
	k.Digests, k.Last4 = []catalog.Digest{{Sum: sum}}, secret[len(secret)-4:]
	return secret, nil
}

// RotateKey gives a key another secret. The one it replaces works for overlap
// more; an older one, of a rotation that was not over, stops now. After an
// error the key may have changed, and nobody has its new secret: it is read, and
// rotated again.
func (a *Admin) RotateKey(ctx context.Context, id string, rev int64, overlap time.Duration) (catalog.Key, string, error) {
	if overlap < 0 {
		return catalog.Key{}, "", fmt.Errorf("gateway administration: overlap %s is negative", overlap)
	}
	now, err := a.Ledger.Clock()
	if err != nil {
		return catalog.Key{}, "", err
	}
	var secret string
	k, err := a.edit(ctx, id, rev, func(k *catalog.Key) (err error) {
		former := k.Digests[0] // the latest
		if secret, err = draw(k); err == nil && overlap > 0 {
			former.Until = now.Add(overlap).Truncate(time.Millisecond)
			k.Digests = append(k.Digests, former)
		}
		return err
	})
	if err != nil {
		return catalog.Key{}, "", err
	}
	return k, secret, nil
}

// EndOverlap stops the secret a rotation replaced.
func (a *Admin) EndOverlap(ctx context.Context, id string, rev int64) (catalog.Key, error) {
	return a.edit(ctx, id, rev, func(k *catalog.Key) error { k.Digests = k.Digests[:1]; return nil })
}

// EditKey names a key and says when it ends; the zero time is never.
func (a *Admin) EditKey(ctx context.Context, id string, rev int64, name string, expires time.Time) (catalog.Key, error) {
	return a.edit(ctx, id, rev, func(k *catalog.Key) error { k.Name, k.Expires = name, expires; return nil })
}

// EnableKey turns on a key that was disabled. Whether its owner still has an
// access is the holders' to say, at each call.
func (a *Admin) EnableKey(ctx context.Context, id string, rev int64) (catalog.Key, error) {
	return a.edit(ctx, id, rev, func(k *catalog.Key) error { k.Disabled = nil; return nil })
}

// edit changes a key at the revision the administrator saw.
func (a *Admin) edit(ctx context.Context, id string, rev int64, change func(*catalog.Key) error) (catalog.Key, error) {
	k, err := a.Catalog.Key(ctx, id)
	if err != nil {
		return catalog.Key{}, err
	}
	if k.Rev != rev {
		return catalog.Key{}, fmt.Errorf("%w: key %s", catalog.ErrConflict, id)
	}
	if err := change(&k); err != nil {
		return catalog.Key{}, err
	}
	if err := a.Catalog.PutKey(ctx, k); err != nil {
		return catalog.Key{}, err
	}
	k.Rev++
	return k, nil
}

// DisableKey turns a key off, whatever others do to it meanwhile.
func (a *Admin) DisableKey(ctx context.Context, id, by string) error {
	return a.stop(ctx, id, by, false)
}

// RevokeKey turns a key off for good.
func (a *Admin) RevokeKey(ctx context.Context, id, by string) error { return a.stop(ctx, id, by, true) }

func (a *Admin) stop(ctx context.Context, id, by string, forGood bool) error {
	return a.Catalog.StopKey(ctx, id, a.mark(by), forGood)
}
