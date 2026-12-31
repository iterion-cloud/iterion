package auth

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"go.mongodb.org/mongo-driver/v2/event"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// electionRouter sends every session-store operation to the member that is
// primary when the operation is sent, as the driver selects a server per
// operation. The embedded store is the primary; committed holds what a
// majority holds, which a durable read answers from; elect takes over at the
// placement the test sets: right after the n-th generation read of either
// kind, or right before the next session write, after every read of the
// sign-in. onElect switches the stores that share the replica set.
type electionRouter struct {
	SessionStore
	committed         SessionStore
	elect             SessionStore
	electAfterRead    int
	electBeforeCreate bool
	reads             int
	onElect           func()
}

func (r *electionRouter) electNow() {
	if r.elect == nil {
		return
	}
	r.SessionStore, r.elect = r.elect, nil
	if r.onElect != nil {
		r.onElect()
	}
}

func (r *electionRouter) afterRead() {
	r.reads++
	if r.electAfterRead != 0 && r.reads == r.electAfterRead {
		r.electNow()
	}
}

func (r *electionRouter) SessionGeneration(ctx context.Context, userID string) (int64, error) {
	defer r.afterRead()
	return r.SessionStore.SessionGeneration(ctx, userID)
}

func (r *electionRouter) DurableSessionGeneration(ctx context.Context, userID string) (int64, error) {
	defer r.afterRead()
	return r.committed.DurableSessionGeneration(ctx, userID)
}

func (r *electionRouter) CreateSession(ctx context.Context, s Session) error {
	if r.electBeforeCreate {
		r.electBeforeCreate = false
		r.electNow()
	}
	return r.SessionStore.CreateSession(ctx, s)
}

// ProofRecords, ProofHeads and AnnotateProof make the router a ProofStore (Backfill).
func (r *electionRouter) ProofRecords(ctx context.Context, id string) ([]ProofRecord, error) {
	return r.SessionStore.(ProofStore).ProofRecords(ctx, id)
}

func (r *electionRouter) ProofHeads(ctx context.Context, id string) ([]ProofRecord, error) {
	return r.SessionStore.(ProofStore).ProofHeads(ctx, id)
}

func (r *electionRouter) AnnotateProof(ctx context.Context, before ProofRecord, a mfa.Assurance, s *identity.ProvenanceStamp) error {
	return r.SessionStore.(ProofStore).AnnotateProof(ctx, before, a, s)
}

// electionChanges routes the email-change store with the election and runs
// beforePut once, before the next record is written.
type electionChanges struct {
	EmailChangeStore
	beforePut func()
}

func (c *electionChanges) Put(ctx context.Context, rec EmailChange) error {
	if f := c.beforePut; f != nil {
		c.beforePut = nil
		f()
	}
	return c.EmailChangeStore.Put(ctx, rec)
}

const (
	electionEmail    = "owner@example.org"
	electionPassword = "a-known-password-123"
	electionTaken    = "taken-over@example.net"
)

type placement int

const (
	// afterFirstRead elects right after the sign-in's first generation read.
	afterFirstRead placement = iota
	// beforeRootWrite elects after every read of the sign-in, before its
	// root is written.
	beforeRootWrite
)

func (p placement) String() string {
	if p == afterFirstRead {
		return "ElectionAfterTheFirstGenerationRead"
	}
	return "ElectionBeforeTheRootIsWritten"
}

type electionFixture struct {
	svc            *Service
	router         *electionRouter
	old, replica   *MemorySessionStore
	changes        *electionChanges
	replicaChanges *MemoryEmailChangeStore
	mailer         *captureMailer
	userID         string
}

// newElectionFixture registers the owner, copies what has replicated
// (everything so far) to the other member, then runs the owner's sign-out
// everywhere on the primary alone: generation 1 there, 0 on the other member
// and in what a majority holds.
func newElectionFixture(t *testing.T) *electionFixture {
	t.Helper()
	ctx := context.Background()
	f := &electionFixture{old: NewMemorySessionStore(), replicaChanges: NewMemoryEmailChangeStore(), mailer: &captureMailer{}}
	f.router = &electionRouter{SessionStore: f.old, committed: f.old}
	f.changes = &electionChanges{EmailChangeStore: NewMemoryEmailChangeStore()}
	svc, err := NewService(Config{Store: identity.NewMemoryStore(), Sessions: f.router, Signer: newTestSigner(t), SignupMode: SignupOpen,
		RefreshTTL: time.Hour, Resets: NewMemoryPasswordResetStore(), Mailer: f.mailer, PublicURL: "https://iterion.invalid",
		EmailChanges: f.changes, TrustedAutoLinkProviders: []string{"corp"}})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	f.svc = svc
	reg, err := svc.Register(ctx, electionEmail, electionPassword, "", "", "owner-laptop", "ip")
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	f.userID = reg.User.ID
	f.replica = f.old.clone()
	f.router.committed = f.replica
	f.signOutEverywhere(t)
	if g, _ := f.old.SessionGeneration(ctx, f.userID); g != 1 {
		t.Fatalf("the primary's generation = %d, want the unreplicated raise 1", g)
	}
	f.router.elect = f.replica
	f.router.onElect = func() { f.changes.EmailChangeStore = f.replicaChanges }
	f.router.reads = 0
	return f
}

func (f *electionFixture) place(p placement) {
	if p == afterFirstRead {
		f.router.electAfterRead = 1
	} else {
		f.router.electBeforeCreate = true
	}
}

func (f *electionFixture) signOutEverywhere(t *testing.T) {
	t.Helper()
	end, err := f.svc.EndSessionsAndWhatTheyMinted(context.Background(), f.userID, nil)
	if err != nil || !end.Raised {
		t.Fatalf("the owner's sign-out everywhere: %+v, %v", end, err)
	}
	f.svc.WaitRevocationPasses()
}

// revokedAfterSignOutEverywhere runs the owner's sign-out everywhere on the
// elected member and requires the sign-in's credentials to answer nothing.
func (f *electionFixture) revokedAfterSignOutEverywhere(t *testing.T, login LoginResult) {
	t.Helper()
	if f.router.SessionStore != SessionStore(f.replica) {
		t.Fatal("the election did not happen during the sign-in")
	}
	f.signOutEverywhere(t)
	ctx := context.Background()
	access := presentedAccess(t, f.svc, login.AccessToken)
	if _, err := f.svc.CheckStanding(ctx, access); !errors.Is(err, ErrSessionRevoked) {
		t.Errorf("the standing check after the sign-out everywhere: %v, want ErrSessionRevoked", err)
	}
	if _, err := f.svc.SwitchTeam(ctx, access, login.ActiveTeamID); !errors.Is(err, ErrSessionRevoked) {
		t.Errorf("the team switch after the sign-out everywhere: %v, want ErrSessionRevoked", err)
	}
	if _, err := f.svc.Refresh(ctx, login.RefreshToken, "attacker", "ip"); err == nil {
		t.Error("the refresh after the sign-out everywhere succeeded")
	}
}

// A sign-in whose generation reads straddle an election, on a primary
// holding a revoke-all raise no majority held, never leaves a root the
// owner's next sign-out everywhere misses. Its root is named with the
// generation a majority holds; read on the lost primary, the raise's number
// named it, and the raise that replaced the lost one reused that number, so
// the session outlived the sign-out everywhere. Read after every read of the
// sign-in on the lost primary, the account's own copy is ahead of the
// majority, and the sign-in is refused as not durable instead of naming a
// root born revoked. The password sign-in and the SSO sign-in that links the
// identity itself go through NewSessionRoot alike.
//
// Mutants: NewSessionRoot naming the root with the local read, or with the
// higher of the two → a root above the elected member's generation, and the
// session outlives the sign-out everywhere; the not-durable refusal removed
// → the sign-in before the root write succeeds instead of being refused.
func TestARootIsNamedWithTheGenerationAMajorityHolds(t *testing.T) {
	ctx := context.Background()
	signIns := map[string]func(*Service) (LoginResult, error){
		"Password": func(svc *Service) (LoginResult, error) {
			return svc.Login(ctx, electionEmail, electionPassword, "attacker", "ip")
		},
		"AutoLinkingSSO": func(svc *Service) (LoginResult, error) {
			return svc.LoginWithExternal(ctx, oidc.ExternalUser{Provider: "corp", Subject: "subject-auto", Email: electionEmail}, "attacker", "ip")
		},
	}
	for name, signIn := range signIns {
		for _, p := range []placement{afterFirstRead, beforeRootWrite} {
			t.Run(name+"/"+p.String(), func(t *testing.T) {
				f := newElectionFixture(t)
				f.place(p)
				login, err := signIn(f.svc)
				if p == beforeRootWrite {
					if !errors.Is(err, ErrCredentialNotDurable) {
						t.Fatalf("a sign-in whose reads all landed on the lost primary: %v, want ErrCredentialNotDurable", err)
					}
					return
				}
				if err != nil {
					t.Fatalf("the sign-in across the election: %v", err)
				}
				root, err := f.replica.GetSessionByTokenHash(ctx, HashRefreshToken(login.RefreshToken))
				if err != nil {
					t.Fatalf("the root on the elected member: %v", err)
				}
				if root.Generation != 0 {
					t.Errorf("the root is born under generation %d, want the 0 a majority holds", root.Generation)
				}
				f.revokedAfterSignOutEverywhere(t, login)
			})
		}
	}
}

// The shipped server wires Records: its sign-out everywhere is a
// transaction, its password sign-in is not. The same guarantee holds there.
//
// Mutant: NewSessionRoot naming the root with the local read → the session
// outlives the transactional sign-out everywhere.
func TestTheCloudWiringNamesTheRootWithTheGenerationAMajorityHolds(t *testing.T) {
	for _, p := range []placement{afterFirstRead, beforeRootWrite} {
		t.Run(p.String(), func(t *testing.T) {
			ctx := t.Context()
			_, fixture := testActs(t)
			old := NewMemorySessionStore()
			router := &electionRouter{SessionStore: old, committed: old}
			acts := NewMemoryCredentialActs(nil, fixture.ring, time.Second, time.Hour)
			records, err := NewRecords(mfa.NewMemoryStore(), fixture.ring.(mfa.KeyRing), acts, Backfill{Sessions: router}, mfa.Options{})
			if err != nil {
				t.Fatal(err)
			}
			signer := newTestService(t, SignupOpen).signer
			svc, err := NewService(Config{Store: identity.NewMemoryStore(), Sessions: router, Records: records, Signer: signer, SignupMode: SignupOpen, RefreshTTL: time.Hour})
			if err != nil {
				t.Fatal(err)
			}
			opened, err := svc.Register(ctx, electionEmail, electionPassword, "Owner", "", "owner-laptop", "ip")
			if err != nil {
				t.Fatal(err)
			}
			owner, err := signer.Verify(opened.AccessToken)
			if err != nil {
				t.Fatal(err)
			}
			replica := old.clone()
			router.committed = replica
			// Of the owner's first sign-out everywhere, a transaction that
			// committed on the old primary and never replicated, the
			// session store's part is applied to the old primary alone.
			if g, err := old.RecordAccountRevocation(ctx, owner.UserID, time.Now().UTC(), true); err != nil || g != 1 {
				t.Fatalf("the raise on the old primary: %d, %v", g, err)
			}
			router.elect, router.reads = replica, 0
			if p == afterFirstRead {
				router.electAfterRead = 1
			} else {
				router.electBeforeCreate = true
			}
			login, err := svc.Login(ctx, electionEmail, electionPassword, "attacker", "ip")
			if p == beforeRootWrite {
				if !errors.Is(err, ErrCredentialNotDurable) {
					t.Fatalf("a sign-in whose reads all landed on the lost primary: %v, want ErrCredentialNotDurable", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Login across the election: %v", err)
			}
			act, err := WithActID(WithIdentity(ctx, owner), "")
			if err != nil {
				t.Fatal(err)
			}
			if end, err := svc.EndSessionsAndWhatTheyMinted(act, owner.UserID, nil); err != nil || !end.Raised {
				t.Fatalf("the owner's sign-out everywhere on the elected member: %+v, %v", end, err)
			}
			svc.WaitRevocationPasses()
			access := presentedAccess(t, svc, login.AccessToken)
			if _, err := svc.CheckStanding(ctx, access); !errors.Is(err, ErrSessionRevoked) {
				t.Errorf("the standing check after the sign-out everywhere: %v, want ErrSessionRevoked", err)
			}
			if _, err := svc.Refresh(ctx, login.RefreshToken, "attacker", "ip"); err == nil {
				t.Error("the refresh after the sign-out everywhere succeeded")
			}
		})
	}
}

// A desktop SSO ticket rests its root between the IdP callback, which names
// it, and the redemption, which writes it. Named across an election with the
// generation a majority holds, it is refused once the owner signs out
// everywhere on the elected member; a callback whose reads all land on the
// lost primary is refused as not durable.
//
// Mutant: NewSessionRoot naming the root with the local read → the ticket is
// redeemed after the sign-out everywhere.
func TestADesktopTicketIsNamedWithTheGenerationAMajorityHolds(t *testing.T) {
	ctx := context.Background()
	ext := oidc.ExternalUser{Provider: "corp", Subject: "subject-1", Email: electionEmail}
	for _, p := range []placement{afterFirstRead, beforeRootWrite} {
		t.Run(p.String(), func(t *testing.T) {
			f := newElectionFixture(t)
			// A link an SSO sign-in wrote itself carries no session
			// lineage, so a sign-out everywhere keeps it.
			if err := f.svc.store.UpsertOIDCLink(ctx, identity.OIDCLink{Provider: ext.Provider, ProviderUserID: ext.Subject, UserID: f.userID, Email: electionEmail, CreatedAt: time.Now().UTC()}); err != nil {
				t.Fatal(err)
			}
			if p == afterFirstRead {
				f.router.electAfterRead = 1
			}
			d, err := f.svc.LoginWithExternalDesktop(ctx, ext, "desktop", "ip")
			if p == beforeRootWrite {
				if !errors.Is(err, ErrCredentialNotDurable) {
					t.Fatalf("a callback whose reads all landed on the lost primary: %v, want ErrCredentialNotDurable", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("the callback across the election: %v", err)
			}
			if d.Root.Generation != 0 {
				t.Errorf("the ticket names generation %d, want the 0 a majority holds", d.Root.Generation)
			}
			f.signOutEverywhere(t)
			if _, err := f.svc.RedeemDesktopLogin(ctx, d, "desktop", "ip"); !errors.Is(err, ErrSessionRevoked) {
				t.Fatalf("the redemption after the sign-out everywhere: %v, want ErrSessionRevoked", err)
			}
		})
	}
}

// While the account's own copy holds a raise no majority holds yet, every
// sign-in is refused as not durable (503 credential_not_durable) rather than
// answered with a session refused at its first use, and the sign-in succeeds
// once a majority holds the raise.
//
// Mutant: the not-durable refusal removed → the sign-in answers tokens whose
// session stands revoked.
func TestASignInWhileNoMajorityHoldsARaiseIsRefusedAsNotDurable(t *testing.T) {
	ctx := context.Background()
	f := newElectionFixture(t)
	f.router.elect = nil
	if _, err := f.svc.Login(ctx, electionEmail, electionPassword, "owner-laptop", "ip"); !errors.Is(err, ErrCredentialNotDurable) {
		t.Fatalf("a sign-in while no majority holds the raise: %v, want ErrCredentialNotDurable", err)
	}
	f.router.committed = f.old
	login, err := f.svc.Login(ctx, electionEmail, electionPassword, "owner-laptop", "ip")
	if err != nil {
		t.Fatalf("a sign-in once a majority holds the raise: %v", err)
	}
	if _, err := f.svc.CheckStanding(ctx, presentedAccess(t, f.svc, login.AccessToken)); err != nil {
		t.Fatalf("the session of that sign-in: %v, want it standing", err)
	}
}

// An address change names its record with the generation a majority holds.
// Read on a primary an election then loses, the lost raise's number named
// it; the owner's sign-out everywhere on the elected member, before the
// record was written, reused that number, so the re-read after the write
// matched and the change asked before the sign-out everywhere was confirmed
// after it.
//
// Mutant: RequestEmailChange naming its record with the local read → the
// address change is confirmed.
func TestAnEmailChangeIsNamedWithTheGenerationAMajorityHolds(t *testing.T) {
	ctx := context.Background()
	f := newElectionFixture(t)
	f.router.electAfterRead = 1
	f.changes.beforePut = func() { f.signOutEverywhere(t) }
	_, reqErr := f.svc.RequestEmailChange(ctx, f.userID, electionPassword, electionTaken)
	if f.router.SessionStore != SessionStore(f.replica) {
		t.Fatal("the election did not happen during the request")
	}
	if msg, ok := f.mailer.last(); ok && reqErr == nil {
		if _, tok, found := strings.Cut(msg.TextBody, "/auth/email/confirm?token="); found {
			if _, err := f.svc.ConfirmEmailChange(ctx, strings.Fields(tok)[0]); err == nil {
				t.Error("the address change asked before the owner's sign-out everywhere was confirmed after it")
			}
		}
	}
	if u, err := f.svc.store.GetUser(ctx, f.userID); err != nil || u.Email != electionEmail {
		t.Fatalf("the account's address is %q (err %v), want %q", u.Email, err, electionEmail)
	}
}

// The Mongo store sends the durable read at majority read concern, and the
// local read without it: on a healthy member both answer the same, so the
// conformance suite cannot tell them apart, and this asserts what is sent.
//
// Mutant: DurableSessionGeneration reading through the store's own
// collection (no majority read concern) → the durable find carries none.
func TestMongoDurableSessionGenerationIsReadAtMajority(t *testing.T) {
	var mu sync.Mutex
	var finds []string
	monitor := &event.CommandMonitor{Started: func(_ context.Context, e *event.CommandStartedEvent) {
		if e.CommandName != "find" {
			return
		}
		coll, _ := e.Command.Lookup("find").StringValueOK()
		if coll != SessionRevocationsCollectionName {
			return
		}
		level := "-"
		if rc, err := e.Command.LookupErr("readConcern"); err == nil {
			if l, ok := rc.Document().Lookup("level").StringValueOK(); ok {
				level = l
			}
		}
		mu.Lock()
		finds = append(finds, level)
		mu.Unlock()
	}}
	st := mongoSessionStoreWith(t, func(o *options.ClientOptions) { o.SetMonitor(monitor) })
	ctx := t.Context()
	read := func(what string, f func(context.Context, string) (int64, error)) string {
		t.Helper()
		mu.Lock()
		finds = nil
		mu.Unlock()
		if _, err := f(ctx, "user-durable"); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(finds) != 1 {
			t.Fatalf("%s sent %d find(s) on %s, want 1", what, len(finds), SessionRevocationsCollectionName)
		}
		return finds[0]
	}
	if level := read("DurableSessionGeneration", st.DurableSessionGeneration); level != "majority" {
		t.Errorf("the durable read is sent at read concern %q, want majority", level)
	}
	if level := read("SessionGeneration", st.SessionGeneration); level == "majority" {
		t.Errorf("the local read is sent at majority read concern too: the test cannot tell the two apart")
	}
}

// stalledMajority answers no majority read until the caller gives up, as a
// primary whose majority is down may.
type stalledMajority struct{ *MemorySessionStore }

func (s stalledMajority) DurableSessionGeneration(ctx context.Context, _ string) (int64, error) {
	<-ctx.Done()
	return 0, ctx.Err()
}

// A majority read that does not answer refuses the sign-in and the address
// change as not durable within sessionOpTimeout, as a raise no majority
// holds does, instead of holding the request for as long as the client
// waits, and never falls back to the local read.
//
// Mutant: the durable read unbounded → each call ends only at the caller's
// own deadline, with that deadline's error, not the refusal.
func TestAMajorityReadThatDoesNotAnswerIsRefusedAsNotDurable(t *testing.T) {
	ctx := context.Background()
	sessions := stalledMajority{NewMemorySessionStore()}
	svc, err := NewService(Config{Store: identity.NewMemoryStore(), Sessions: sessions, Signer: newTestSigner(t), SignupMode: SignupOpen,
		RefreshTTL: time.Hour, Resets: NewMemoryPasswordResetStore(), Mailer: &captureMailer{}, PublicURL: "https://iterion.invalid",
		EmailChanges: NewMemoryEmailChangeStore()})
	if err != nil {
		t.Fatal(err)
	}
	reg, err := svc.Register(ctx, electionEmail, electionPassword, "", "", "owner-laptop", "ip")
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	for name, call := range map[string]func(context.Context) error{
		"SignIn": func(c context.Context) error {
			_, err := svc.Login(c, electionEmail, electionPassword, "owner-laptop", "ip")
			return err
		},
		"EmailChange": func(c context.Context) error {
			_, err := svc.RequestEmailChange(c, reg.User.ID, electionPassword, electionTaken)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			caller, cancel := context.WithTimeout(ctx, 3*sessionOpTimeout)
			defer cancel()
			start := time.Now()
			err := call(caller)
			if !errors.Is(err, ErrCredentialNotDurable) {
				t.Fatalf("with a majority read that does not answer: %v after %s, want ErrCredentialNotDurable", err, time.Since(start).Round(time.Millisecond))
			}
			if elapsed := time.Since(start); elapsed > 2*sessionOpTimeout {
				t.Fatalf("the refusal came after %s, want it within sessionOpTimeout (%s)", elapsed.Round(time.Millisecond), sessionOpTimeout)
			}
		})
	}
}

// While no majority holds the account's raise, an address change is refused
// as not durable, the answer a sign-in gets in the same state, not as a
// replaced credential.
//
// Mutant: RequestEmailChange naming its record with the bare durable read →
// it answers invalid credentials (credential replaced).
func TestAnEmailChangeWhileNoMajorityHoldsARaiseIsRefusedAsNotDurable(t *testing.T) {
	f := newElectionFixture(t)
	f.router.elect = nil
	_, err := f.svc.RequestEmailChange(context.Background(), f.userID, electionPassword, electionTaken)
	if !errors.Is(err, ErrCredentialNotDurable) {
		t.Fatalf("an address change while no majority holds the raise: %v, want ErrCredentialNotDurable", err)
	}
}

type probeKey struct{}

// deadlineProbe records the context the durable read is sent with.
type deadlineProbe struct {
	*MemorySessionStore
	hadDeadline bool
	value       any
}

func (p *deadlineProbe) DurableSessionGeneration(ctx context.Context, userID string) (int64, error) {
	_, p.hadDeadline = ctx.Deadline()
	p.value = ctx.Value(probeKey{})
	return p.MemorySessionStore.DurableSessionGeneration(ctx, userID)
}

// The durable read is sent with no deadline, even under a caller's, and
// with the caller's values: a context with a deadline makes the Mongo
// driver a client-side operation timeout, which retries a retryable read
// (ReadConcernMajorityNotAvailableYet, on a primary holding no majority
// snapshot) without limit or backoff until the deadline. A timer bounds the
// read instead. The values carry the transaction a step-up names its root in.
//
// Mutant: the read bounded by context.WithTimeout → it carries a deadline.
func TestTheMajorityReadIsSentWithoutADeadline(t *testing.T) {
	probe := &deadlineProbe{MemorySessionStore: NewMemorySessionStore()}
	caller, cancel := context.WithTimeout(context.WithValue(context.Background(), probeKey{}, "kept"), time.Minute)
	defer cancel()
	if _, err := NewSessionRoot(caller, probe, "user-probe"); err != nil {
		t.Fatal(err)
	}
	if probe.hadDeadline {
		t.Error("the durable read is sent with a deadline: the driver would retry it without limit until then")
	}
	if probe.value != "kept" {
		t.Errorf("the durable read lost the caller's values (got %v)", probe.value)
	}
}

// A caller that gives up ends the durable read at once, and it is the
// caller's own end, not the not-durable refusal.
//
// Mutant: the caller's cancellation not passed on → the read runs to the
// bound, five seconds after the caller left.
func TestACallerThatGivesUpEndsTheMajorityRead(t *testing.T) {
	caller, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := NewSessionRoot(caller, stalledMajority{NewMemorySessionStore()}, "user-probe")
	if err == nil || errors.Is(err, ErrCredentialNotDurable) {
		t.Fatalf("a caller that gave up: %v, want its own end, not the refusal", err)
	}
	if elapsed := time.Since(start); elapsed > sessionOpTimeout/2 {
		t.Fatalf("the read ended %s after the call, want at the caller's end (300ms)", elapsed.Round(time.Millisecond))
	}
}

// A member that holds no majority snapshot yet answers the majority read
// with ReadConcernMajorityNotAvailableYet: that is answered as not durable,
// and any other server error is left as it is.
//
// Mutant: the code not checked → every server error reads as not durable.
func TestNoMajoritySnapshotIsAnsweredAsNotDurable(t *testing.T) {
	wrap := func(code int32) error {
		return fmt.Errorf("auth: read the session generation: %w", mongo.CommandError{Code: code, Name: "probe"})
	}
	if err := majorityUnavailable(wrap(134)); !errors.Is(err, ErrCredentialNotDurable) {
		t.Errorf("ReadConcernMajorityNotAvailableYet: %v, want ErrCredentialNotDurable", err)
	}
	other := wrap(11600)
	if err := majorityUnavailable(other); err != other || errors.Is(err, ErrCredentialNotDurable) {
		t.Errorf("InterruptedAtShutdown: %v, want the error as it is", err)
	}
	if err := majorityUnavailable(nil); err != nil {
		t.Errorf("no error: %v", err)
	}
}

// failingMajority fails the durable read at once with a store error.
type failingMajority struct{ *MemorySessionStore }

func (failingMajority) DurableSessionGeneration(context.Context, string) (int64, error) {
	return 0, errors.New("probe: the store is unreachable")
}

// A durable read that fails before the bound is a read error, not the
// not-durable refusal: only the bound's expiry, a higher local generation or
// a member with no majority snapshot is answered as not durable.
//
// Mutant: the bound's own flag not checked → any read error is refused as
// not durable.
func TestAFailedMajorityReadIsAReadError(t *testing.T) {
	_, err := NewSessionRoot(context.Background(), failingMajority{NewMemorySessionStore()}, "user-probe")
	if err == nil || errors.Is(err, ErrCredentialNotDurable) || !strings.Contains(err.Error(), "the store is unreachable") {
		t.Fatalf("a failed durable read: %v, want the read error itself", err)
	}
}
