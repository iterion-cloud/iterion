package auth

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
	"github.com/iterion-cloud/iterion/pkg/identity"
)

// ssoOnly is an account without a password holding its sign-up link (SSO
// written) and a link a session connected — the intruder's, say.
type ssoOnly struct {
	f                floorFixture
	signUp, intruder oidc.ExternalUser
}

func newSSOOnly(t *testing.T, set proofStores, name string) ssoOnly {
	return newSSOOnlyOrdered(t, set, name, false)
}

// newSSOOnlyOrdered is newSSOOnly with the intruder's link the OLDER one
// when intruderFirst: the order the removal's keep-the-oldest rule reads.
func newSSOOnlyOrdered(t *testing.T, set proofStores, name string, intruderFirst bool) ssoOnly {
	t.Helper()
	ctx := context.Background()
	f := newFloorFixture(t, set, name)
	users := f.links.Store
	none := ""
	if _, err := users.PatchUser(ctx, f.userID, identity.UserPatch{PasswordHash: &none}); err != nil {
		t.Fatal(err)
	}
	link := func(sub, lineage string, at time.Time) oidc.ExternalUser {
		ext := oidc.ExternalUser{Provider: "github", Subject: sub + "-" + f.userID, Email: sub + "@example.net"}
		if err := users.UpsertOIDCLink(ctx, identity.OIDCLink{Provider: ext.Provider, ProviderUserID: ext.Subject, UserID: f.userID, Email: ext.Email, CreatedAt: at, SessionLineage: lineage}); err != nil {
			t.Fatal(err)
		}
		return ext
	}
	now := time.Now().UTC().Truncate(time.Millisecond)
	signUpAt, intruderAt := now.Add(-time.Hour), now
	if intruderFirst {
		signUpAt, intruderAt = now, now.Add(-time.Hour)
	}
	return ssoOnly{f: f, signUp: link("signup", "", signUpAt), intruder: link("intruder", "intruder-lineage", intruderAt)}
}

func (a ssoOnly) subjects(t *testing.T) map[string]bool {
	t.Helper()
	links, err := a.f.links.Store.ListOIDCLinksByUser(context.Background(), a.f.userID)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]bool{}
	for _, l := range links {
		out[l.ProviderUserID] = true
	}
	return out
}

// The settings' unlink (UnlinkExternal, the user route) refuses to remove
// the last SSO-written identity of an account without a password, whatever
// session-connected identities it holds; the session-connected one goes;
// with a password set, or a second SSO-written identity, the sign-up
// identity goes too. Both stores.
func TestUnlinkRefusesTheLastSSOIdentityOfAPasswordlessAccount(t *testing.T) {
	for _, set := range proofStoreSets(t) {
		t.Run(set.name, func(t *testing.T) {
			ctx := context.Background()
			a := newSSOOnly(t, set, set.name+"-unlink")
			err := a.f.svc.UnlinkExternal(ctx, a.f.userID, a.signUp.Provider, a.signUp.Subject)
			if !errors.Is(err, ErrLastSSOIdentity) {
				t.Fatalf("unlink the sign-up identity of a password-less account: %v, want ErrLastSSOIdentity", err)
			}
			if !a.subjects(t)[a.signUp.Subject] {
				t.Fatal("the refused unlink removed the sign-up identity")
			}
			second := oidc.ExternalUser{Provider: "gitlab", Subject: "second-" + a.f.userID, Email: "second@example.net"}
			if err := a.f.links.UpsertOIDCLink(ctx, identity.OIDCLink{Provider: second.Provider, ProviderUserID: second.Subject, UserID: a.f.userID, CreatedAt: time.Now().UTC()}); err != nil {
				t.Fatal(err)
			}
			if err := a.f.svc.UnlinkExternal(ctx, a.f.userID, a.signUp.Provider, a.signUp.Subject); err != nil {
				t.Fatalf("unlink the sign-up identity with a second SSO-written one: %v", err)
			}
			if err := a.f.svc.UnlinkExternal(ctx, a.f.userID, a.intruder.Provider, a.intruder.Subject); err != nil {
				t.Fatalf("unlink the session-connected identity: %v", err)
			}
		})
	}
	t.Run("with a password", func(t *testing.T) {
		set := proofStoreSets(t)[0]
		a := newSSOOnly(t, set, "with-password")
		hash, err := a.f.svc.HashPassword(context.Background(), a.f.userID, "a-password-now-set-1")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := a.f.links.PatchUser(context.Background(), a.f.userID, identity.UserPatch{PasswordHash: &hash}); err != nil {
			t.Fatal(err)
		}
		if err := a.f.svc.UnlinkExternal(context.Background(), a.f.userID, a.signUp.Provider, a.signUp.Subject); err != nil {
			t.Fatalf("unlink the sign-up identity once a password is set: %v", err)
		}
	})
}

// Sign out everywhere, an admin disable and the revoke-all a token can ask
// (EndSessionsAndWhatTheyMinted) remove the session-connected identity and
// never the sign-up one: the account keeps the identity it signed up with,
// not the intruder's. Both stores.
func TestAnEndKeepsTheSignUpIdentityOfAPasswordlessAccount(t *testing.T) {
	for _, set := range proofStoreSets(t) {
		for _, intruderFirst := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/intruder-older=%v", set.name, intruderFirst), func(t *testing.T) {
				ctx := context.Background()
				a := newSSOOnlyOrdered(t, set, fmt.Sprintf("%s-end-%v", set.name, intruderFirst), intruderFirst)
				if _, err := a.f.svc.EndSessionsAndWhatTheyMinted(ctx, a.f.userID, noPATs{}); err != nil {
					t.Fatal(err)
				}
				got := a.subjects(t)
				if !got[a.signUp.Subject] || got[a.intruder.Subject] || len(got) != 1 {
					t.Fatalf("after the end the password-less account links %v, want its sign-up identity alone", got)
				}
				res, err := a.f.svc.LoginWithExternal(ctx, a.signUp, "ua", "ip")
				if err != nil || res.User.ID != a.f.userID {
					t.Fatalf("the sign-up identity after the end: %v", err)
				}
			})
		}
	}
}

// Once the owner of an SSO-only account sets a password, the link the
// account kept through an end (void below the floor) stops signing in; the
// owner connects it again from a live session: the link is written again
// under that session (created, so the caller audits and mails it) and signs
// in. A link of another account stays refused. Both stores.
func TestReconnectingAVoidLinkWritesItAgain(t *testing.T) {
	for _, set := range proofStoreSets(t) {
		t.Run(set.name, func(t *testing.T) {
			ctx := context.Background()
			f := newFloorFixture(t, set, fmt.Sprintf("%s-reconnect", set.name))
			kept := oidc.ExternalUser{Provider: "github", Subject: "kept-" + f.userID, Email: "kept@example.net"}
			if err := f.links.UpsertOIDCLink(ctx, identity.OIDCLink{Provider: kept.Provider, ProviderUserID: kept.Subject, UserID: f.userID, Email: kept.Email, CreatedAt: time.Now().UTC(), SessionLineage: "old-lineage"}); err != nil {
				t.Fatal(err)
			}
			if _, err := f.svc.revokeAccountWith(ctx, f.userID, true); err != nil {
				t.Fatal(err)
			}
			if res, err := f.svc.LoginWithExternal(ctx, kept, "ua", "ip"); err == nil && res.User.ID == f.userID {
				t.Fatal("the void link signs in an account with a password")
			}
			owner := f.session(t)
			created, err := f.svc.LinkExternalToUser(ctx, kept, f.userID, owner.SessionLineage, owner.SessionGeneration)
			if err != nil || !created {
				t.Fatalf("connecting the void link again: created %v (%v), want it written again", created, err)
			}
			if res, err := f.svc.LoginWithExternal(ctx, kept, "ua", "ip"); err != nil || res.User.ID != f.userID {
				t.Fatalf("the link connected again: %v", err)
			}
			other, _, err := f.svc.CreateUserAndPersonalTeam(ctx, fmt.Sprintf("other-%d@example.org", time.Now().UnixNano()), "Other", floorPassword, false, identity.UserStatusActive)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.svc.LinkExternalToUser(ctx, kept, other.ID, "other-lineage", 0); !errors.Is(err, ErrLinkAlreadyOwned) {
				t.Fatalf("another account connecting the link: %v, want ErrLinkAlreadyOwned", err)
			}
		})
	}
}

// readBarrier holds every armed ListOIDCLinksByUser until two have read (or
// a second passes): two unlinks sent at once, both past their read before
// either deletes, when nothing serialises them.
type readBarrier struct {
	identity.Store
	armed atomic.Bool
	reads atomic.Int64
	both  chan struct{}
}

func (b *readBarrier) ListOIDCLinksByUser(ctx context.Context, userID string) ([]identity.OIDCLink, error) {
	links, err := b.Store.ListOIDCLinksByUser(ctx, userID)
	if b.armed.Load() {
		if b.reads.Add(1) == 2 {
			close(b.both)
		}
		select {
		case <-b.both:
		case <-time.After(time.Second):
		}
	}
	return links, err
}

// twoSSOIdentities is a password-less account holding two SSO-written
// identities (its sign-up and an auto-linked one) and the intruder's
// session-connected one.
func twoSSOIdentities(t *testing.T, svc *Service, users identity.Store, name string) (string, []oidc.ExternalUser) {
	t.Helper()
	ctx := context.Background()
	u, _, err := svc.CreateUserAndPersonalTeam(ctx, fmt.Sprintf("two-sso-%s-%d@example.org", name, time.Now().UnixNano()), "Owner", floorPassword, false, identity.UserStatusActive)
	if err != nil {
		t.Fatal(err)
	}
	none := ""
	if _, err := users.PatchUser(ctx, u.ID, identity.UserPatch{PasswordHash: &none}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Millisecond)
	var sso []oidc.ExternalUser
	for i, l := range []struct{ provider, lineage string }{{"github", "stolen-lineage"}, {"google", ""}, {"gitlab", ""}} {
		ext := oidc.ExternalUser{Provider: l.provider, Subject: l.provider + "-" + u.ID, Email: l.provider + "@example.net"}
		if err := users.UpsertOIDCLink(ctx, identity.OIDCLink{Provider: ext.Provider, ProviderUserID: ext.Subject, UserID: u.ID, Email: ext.Email, CreatedAt: now.Add(time.Duration(i) * time.Minute), SessionLineage: l.lineage}); err != nil {
			t.Fatal(err)
		}
		if l.lineage == "" {
			sso = append(sso, ext)
		}
	}
	return u.ID, sso
}

// ssoWritten counts the account's SSO-written links.
func ssoWritten(t *testing.T, users identity.Store, userID string) int {
	t.Helper()
	links, err := users.ListOIDCLinksByUser(context.Background(), userID)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, l := range links {
		if l.SessionLineage == "" {
			n++
		}
	}
	return n
}

// Two unlinks of a password-less account's two SSO-written identities sent
// at once — both reads held until both have read — are decided one after
// the other: one goes, the other is refused (ErrLastSSOIdentity), and the
// account keeps an SSO-written identity. Both stores.
func TestConcurrentUnlinksKeepTheLastSSOIdentity(t *testing.T) {
	for _, set := range proofStoreSets(t) {
		t.Run(set.name, func(t *testing.T) {
			ctx := context.Background()
			b := &readBarrier{Store: set.users, both: make(chan struct{})}
			svc, err := NewService(Config{Store: b, Sessions: set.sessions, Signer: proofTestSigner(t), SignupMode: SignupInviteOnly, RefreshTTL: time.Hour, EmailChanges: set.changes})
			if err != nil {
				t.Fatal(err)
			}
			uid, sso := twoSSOIdentities(t, svc, set.users, set.name)
			b.armed.Store(true)
			errs := make([]error, 2)
			var wg sync.WaitGroup
			for i, ext := range sso {
				wg.Add(1)
				go func() {
					defer wg.Done()
					errs[i] = svc.UnlinkExternal(ctx, uid, ext.Provider, ext.Subject)
				}()
			}
			wg.Wait()
			b.armed.Store(false)
			refused := 0
			for _, err := range errs {
				switch {
				case errors.Is(err, ErrLastSSOIdentity):
					refused++
				case err != nil:
					t.Fatalf("an unlink: %v", err)
				}
			}
			if refused != 1 || ssoWritten(t, set.users, uid) != 1 {
				t.Fatalf("two unlinks at once: %v, %d SSO-written identities left; want one refused and one left", errs, ssoWritten(t, set.users, uid))
			}
		})
	}
}

// The same, unforced: the two unlinks sent at once on 50 accounts; no
// account loses both SSO-written identities. Both stores.
func TestConcurrentUnlinksUnforcedKeepTheLastSSOIdentity(t *testing.T) {
	for _, set := range proofStoreSets(t) {
		t.Run(set.name, func(t *testing.T) {
			ctx := context.Background()
			svc, err := NewService(Config{Store: set.users, Sessions: set.sessions, Signer: proofTestSigner(t), SignupMode: SignupInviteOnly, RefreshTTL: time.Hour, EmailChanges: set.changes})
			if err != nil {
				t.Fatal(err)
			}
			stripped := 0
			for i := range 50 {
				uid, sso := twoSSOIdentities(t, svc, set.users, fmt.Sprintf("%s-unforced-%d", set.name, i))
				start := make(chan struct{})
				var wg sync.WaitGroup
				for _, ext := range sso {
					wg.Add(1)
					go func() {
						defer wg.Done()
						<-start
						_ = svc.UnlinkExternal(ctx, uid, ext.Provider, ext.Subject)
					}()
				}
				close(start)
				wg.Wait()
				if ssoWritten(t, set.users, uid) == 0 {
					stripped++
				}
			}
			if stripped != 0 {
				t.Fatalf("%d of 50 password-less accounts lost every SSO-written identity to two unlinks sent at once", stripped)
			}
		})
	}
}

// On a password-less account whose links a session all wrote (left so
// before the r14 guard), the owner's kept link, void once the intruder's
// session connected its own, is connected again by the owner: the link
// keeps its age, so the owner's next sign out everywhere keeps the owner's
// link — the oldest — and not the intruder's. Both stores.
func TestAReconnectedLinkKeepsItsAgeForTheKeepRule(t *testing.T) {
	for _, set := range proofStoreSets(t) {
		t.Run(set.name, func(t *testing.T) {
			ctx := context.Background()
			svc, err := NewService(Config{
				Store: set.users, Sessions: set.sessions, Signer: proofTestSigner(t), SignupMode: SignupInviteOnly,
				RefreshTTL: time.Hour, Mailer: &captureMailer{}, PublicURL: "https://iterion.invalid", EmailChanges: set.changes,
			})
			if err != nil {
				t.Fatal(err)
			}
			nonce := time.Now().UnixNano()
			u, _, err := svc.CreateUserAndPersonalTeam(ctx, fmt.Sprintf("owner-restamp-%s-%d@example.org", set.name, nonce), "Owner", "unused-password-1", false, identity.UserStatusActive)
			if err != nil {
				t.Fatal(err)
			}
			none := ""
			if _, err := set.users.PatchUser(ctx, u.ID, identity.UserPatch{PasswordHash: &none}); err != nil {
				t.Fatal(err)
			}
			owner := oidc.ExternalUser{Provider: "google", Subject: "owner-" + u.ID, Email: "owner@example.net"}
			intruder := oidc.ExternalUser{Provider: "github", Subject: "intruder-" + u.ID, Email: "intruder@example.net"}
			// The owner's only link: connected from settings long ago (the
			// sign-up identity was unlinked before the r14 guard existed).
			if err := set.users.UpsertOIDCLink(ctx, identity.OIDCLink{Provider: owner.Provider, ProviderUserID: owner.Subject, UserID: u.ID, Email: owner.Email,
				CreatedAt: time.Now().UTC().Add(-24 * time.Hour).Truncate(time.Millisecond), SessionLineage: "owner-old-lineage"}); err != nil {
				t.Fatal(err)
			}
			// Some earlier "sign out everywhere": the owner's link is kept,
			// void, and still signs in (keptSignInMethod).
			if _, err := svc.EndSessionsAndWhatTheyMinted(ctx, u.ID, noPATs{}); err != nil {
				t.Fatal(err)
			}
			res, err := svc.LoginWithExternal(ctx, owner, "ua", "ip")
			if err != nil {
				t.Fatalf("setup: the owner's kept link after the first end: %v", err)
			}
			stolen, err := svc.signer.Verify(res.AccessToken)
			if err != nil {
				t.Fatal(err)
			}
			// The intruder, holding that session, connects its identity.
			if created, err := svc.LinkExternalToUser(ctx, intruder, u.ID, stolen.SessionLineage, stolen.SessionGeneration); err != nil || !created {
				t.Fatalf("intruder link: created=%v err=%v", created, err)
			}
			// The owner's identity "stopped signing in": the owner reconnects
			// it from a live session (the r14 re-stamp), then signs out
			// everywhere.
			ownerSession, err := svc.LoginWithExternal(ctx, intruder, "ua", "ip") // any live session of the account
			if err != nil {
				t.Fatal(err)
			}
			live, err := svc.signer.Verify(ownerSession.AccessToken)
			if err != nil {
				t.Fatal(err)
			}
			if created, err := svc.LinkExternalToUser(ctx, owner, u.ID, live.SessionLineage, live.SessionGeneration); err != nil || !created {
				t.Fatalf("owner reconnect: created=%v err=%v", created, err)
			}
			time.Sleep(2 * time.Millisecond)
			if _, err := svc.EndSessionsAndWhatTheyMinted(ctx, u.ID, noPATs{}); err != nil {
				t.Fatal(err)
			}
			ires, ierr := svc.LoginWithExternal(ctx, intruder, "ua", "ip")
			_, oerr := svc.LoginWithExternal(ctx, owner, "ua", "ip")
			if ierr == nil && ires.User.ID == u.ID {
				t.Errorf("the owner's sign out everywhere kept the intruder's identity: the intruder signs in")
			}
			if errors.Is(oerr, ErrSSOLinkRemoved) {
				t.Errorf("the owner's own identity no longer signs in after the owner's sign out everywhere")
			}
		})
	}
}

// A connect that re-stamped the account's kept (void) link, then undone —
// its session refused once the link was written, a sign out everywhere
// landing in between — puts the row back as it was read, not deletes it:
// the password-less account keeps its sign-in method. The put-back is a
// compare-and-set on the flow's lineage: a row another flow wrote since is
// left alone. Both stores.
func TestUndoingAReStampPutsTheLinkBack(t *testing.T) {
	for _, set := range proofStoreSets(t) {
		t.Run(set.name, func(t *testing.T) {
			ctx := context.Background()
			f := newFloorFixture(t, set, set.name+"-undo")
			users := f.links.Store
			none := ""
			if _, err := users.PatchUser(ctx, f.userID, identity.UserPatch{PasswordHash: &none}); err != nil {
				t.Fatal(err)
			}
			owner := oidc.ExternalUser{Provider: "google", Subject: "owner-" + f.userID, Email: "owner@example.net"}
			if err := users.UpsertOIDCLink(ctx, identity.OIDCLink{Provider: owner.Provider, ProviderUserID: owner.Subject, UserID: f.userID, Email: owner.Email,
				CreatedAt: time.Now().UTC().Add(-time.Hour).Truncate(time.Millisecond), SessionLineage: "owner-old-lineage"}); err != nil {
				t.Fatal(err)
			}
			if _, err := f.svc.EndSessionsAndWhatTheyMinted(ctx, f.userID, noPATs{}); err != nil {
				t.Fatal(err)
			}
			res, err := f.svc.LoginWithExternal(ctx, owner, "ua", "ip")
			if err != nil {
				t.Fatalf("the kept link signs in: %v", err)
			}
			s, err := f.svc.signer.Verify(res.AccessToken)
			if err != nil {
				t.Fatal(err)
			}
			w, err := f.svc.ConnectExternal(ctx, owner, s.UserID, s.SessionLineage, s.SessionGeneration)
			if err != nil || !w.Created {
				t.Fatalf("the re-stamp: %+v (%v)", w, err)
			}
			if _, err := f.svc.EndSessionsAndWhatTheyMinted(ctx, f.userID, noPATs{}); err != nil {
				t.Fatal(err)
			}
			if err := f.svc.UndoLinkWrite(ctx, w); err != nil {
				t.Fatal(err)
			}
			got, err := users.GetOIDCLink(ctx, owner.Provider, owner.Subject)
			if err != nil {
				t.Fatalf("the undo of a re-stamp deleted the account's kept link: %v", err)
			}
			if got.SessionLineage != "owner-old-lineage" {
				t.Fatalf("the undo left the link %+v, want it put back as read", got)
			}
			if restored, err := users.RestoreOIDCLink(ctx, identity.OIDCLink{Provider: owner.Provider, ProviderUserID: owner.Subject, UserID: f.userID, SessionLineage: "x"}, "another-flow"); err != nil || restored {
				t.Fatalf("a put-back naming a lineage the link does not carry: restored %v (%v), want refused", restored, err)
			}
		})
	}
}

// stalledLinks is a store whose link reads and writes never answer: they
// wait for their context's end.
type stalledLinks struct{ identity.Store }

func (stalledLinks) GetOIDCLink(ctx context.Context, _, _ string) (identity.OIDCLink, error) {
	<-ctx.Done()
	return identity.OIDCLink{}, ctx.Err()
}

func (stalledLinks) RestoreOIDCLink(ctx context.Context, _ identity.OIDCLink, _ string) (bool, error) {
	<-ctx.Done()
	return false, ctx.Err()
}

// An undo whose store no longer answers fails within its own bound, even
// handed a context that never ends — the link callback hands it its
// request's context: a canceled client must not leave the row, a stalled
// store must not hold the callback forever. Both undo forms: the put-back of
// a re-stamp and the removal of a row the connect wrote.
func TestAnUndoOnAStalledStoreEndsWithinItsBound(t *testing.T) {
	saved := linkUndoTimeout
	linkUndoTimeout = 100 * time.Millisecond
	t.Cleanup(func() { linkUndoTimeout = saved })
	svc := &Service{store: stalledLinks{identity.NewMemoryStore()}}
	ext := oidc.ExternalUser{Provider: "google", Subject: "stalled"}
	for name, w := range map[string]LinkWrite{
		"put-back": {Created: true, userID: "u1", ext: ext, lineage: "flow", prior: &identity.OIDCLink{Provider: ext.Provider, ProviderUserID: ext.Subject, UserID: "u1"}},
		"removal":  {Created: true, userID: "u1", ext: ext, lineage: "flow"},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			done := make(chan error, 1)
			start := time.Now()
			go func() { done <- svc.UndoLinkWrite(ctx, w) }()
			select {
			case err := <-done:
				if err == nil {
					t.Fatalf("an undo on a stalled store answered nil after %s, want its failure", time.Since(start))
				}
				if errors.Is(err, context.Canceled) {
					t.Fatalf("an undo handed a canceled context gave up on it (%v), want it run detached under its own bound", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("an undo on a stalled store: no answer after %s, want a failure within %s", time.Since(start), linkUndoTimeout)
			}
		})
	}
}
