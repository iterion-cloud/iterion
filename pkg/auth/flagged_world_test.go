package auth

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/iterion-cloud/iterion/pkg/auth/idpbind"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
	"github.com/iterion-cloud/iterion/pkg/auth/orgsso"
	"github.com/iterion-cloud/iterion/pkg/identity"
)

// flaggedWorld is two pods over one database, a member who signed up with a
// password, and the deployment providers the test flags. The pods' clocks
// are now; the store's stays its own.
type flaggedWorld struct {
	*testing.T
	a, b     *Service
	now      *time.Time
	admin    Identity
	u        identity.User
	trust    mfa.TrustStore
	audit    *auditRecorder
	bindings map[string]idpbind.Binding
	// mem is the evidence memory pods share; nil on Mongo.
	mem *MemoryEvidence
	// rows and org are the org providers' store and the key of each, by slug.
	rows orgsso.Store
	org  map[string]mfa.ProviderKey

	mu     sync.Mutex
	events []RecordEvent
}

func newFlaggedWorld(t *testing.T, pods atomicPods) *flaggedWorld {
	t.Helper()
	w := &flaggedWorld{T: t, audit: &auditRecorder{}, bindings: map[string]idpbind.Binding{}, org: map[string]mfa.ProviderKey{}}
	w.a, w.b, w.admin, w.u = pods(t)
	w.now = proofClock(t, w.a, w.b)
	if mem, ok := w.a.records.store.(*mfa.MemoryStore); ok {
		w.mem = &MemoryEvidence{TrustRecords: mfa.NewMemoryTrustStore(nil, mem)}
		w.a.records.backfill.Evidence, w.b.records.backfill.Evidence = w.mem, w.mem
	}
	trust, err := w.a.trustRecords()
	checkRecord(t, err)
	w.trust = trust
	for _, s := range []*Service{w.a, w.b} {
		s.SetTrustAudit(w.audit.audit)
		s.records.ObserveRecords(func(e RecordEvent) {
			w.mu.Lock()
			defer w.mu.Unlock()
			w.events = append(w.events, e)
		})
	}
	w.bind("sso", observeIssuer)
	return w
}

// arm arms the enforcement, the step-ups and the idp-trust step on pods,
// both by default.
func (w *flaggedWorld) arm(pods ...*Service) {
	if len(pods) == 0 {
		pods = []*Service{w.a, w.b}
	}
	armProofs(*w.now, pods...)
	at := w.now.Add(-time.Minute)
	for _, s := range pods {
		s.SetIdPTrustObserver(func() (time.Time, time.Time, bool) { return at, at, true })
	}
}

// bind configures the connector slug at issuer on pods, both by default.
func (w *flaggedWorld) bind(slug, issuer string, pods ...*Service) {
	w.Helper()
	w.bindings[slug] = configBinding(w.T, issuer)
	if len(pods) == 0 {
		pods = []*Service{w.a, w.b}
	}
	for _, s := range pods {
		s.SetDeploymentBindings(w.bindings)
	}
}

// move configures the connector slug at issuer under client on both pods.
// Nothing compares it with the trust record yet.
func (w *flaggedWorld) move(slug, issuer, client string) {
	w.Helper()
	b, err := oidc.ConfigBinding(issuer, client)
	checkRecord(w.T, err)
	w.bindings[slug] = b
	for _, s := range []*Service{w.a, w.b} {
		s.SetDeploymentBindings(w.bindings)
	}
}

// orgProvider adds the OIDC provider id of a new org at issuer, and answers
// its slug.
func (w *flaggedWorld) orgProvider(id, issuer string) string {
	w.Helper()
	ctx := w.Context()
	if w.rows == nil {
		w.rows = orgsso.NewMemoryStore()
		if db := w.a.records.backfill.DB; db != nil {
			w.rows = orgsso.NewMongoStore(db)
		}
		w.a.orgSSO, w.b.orgSSO = w.rows, w.rows
	}
	org, team := "org-of-"+id, "team-of-"+id
	_, err := w.a.store.CreateOrg(ctx, identity.Org{ID: org, Name: "Org", Slug: org, CreatedAt: time.Now().UTC()})
	checkRecord(w.T, err)
	_, err = w.a.store.CreateTeam(ctx, identity.Team{ID: team, OrgID: org, Name: "Team", Slug: team, CreatedAt: time.Now().UTC()})
	checkRecord(w.T, err)
	row := orgsso.OrgSSOProvider{ID: id, TenantID: team, Kind: orgsso.KindOIDC, Enabled: true, IssuerURL: issuer, ClientID: observeClient}
	checkRecord(w.T, w.rows.Create(ctx, row))
	if w.mem != nil {
		w.mem.Catalog = append(w.mem.Catalog, ProviderFact{ID: id, TeamID: team, Kind: row.Kind})
	}
	slug := row.OIDCSlug()
	w.org[slug] = mfa.OrgKey(org, slug)
	w.bindings[slug] = configBinding(w.T, issuer)
	return slug
}

// emailChanges gives both pods one store of pending address changes.
func (w *flaggedWorld) emailChanges() {
	w.Helper()
	var changes EmailChangeStore = NewMemoryEmailChangeStore()
	if db := w.a.records.backfill.DB; db != nil {
		store := NewMongoEmailChangeStore(db)
		checkRecord(w.T, store.EnsureSchema(w.Context()))
		changes = store
	}
	w.a.emailChanges, w.b.emailChanges = changes, changes
}

// oldBinaryEdits is an older binary's edit of the org provider slug: the
// row moves, and no trust record with it.
func (w *flaggedWorld) oldBinaryEdits(slug string, edit func(*orgsso.OrgSSOProvider)) {
	w.Helper()
	id, _ := orgsso.ParseOIDCSlug(slug)
	row := w.oldBinaryRow(id, edit)
	b, err := oidc.ConfigBinding(row.IssuerURL, row.ClientID)
	checkRecord(w.T, err)
	w.bindings[slug] = b
}

// oldBinaryRepoints is an older binary's edit of the org provider slug's
// issuer.
func (w *flaggedWorld) oldBinaryRepoints(slug, issuer string) {
	w.Helper()
	w.oldBinaryEdits(slug, func(r *orgsso.OrgSSOProvider) { r.IssuerURL = issuer })
}

func (w *flaggedWorld) key(slug string) mfa.ProviderKey {
	if key, ok := w.org[slug]; ok {
		return key
	}
	return mfa.DeploymentKey(slug)
}

// voidWritesFail makes every void pod s tries to write fail, until the
// returned call.
func (w *flaggedWorld) voidWritesFail(s *Service) (restore func()) {
	w.Helper()
	b := s.records.backfill
	b.configure()
	s.records.backfill.Evidence = trustEvidence{b.Evidence, materializeStore{TrustStore: b.Evidence.Trust(), fail: func() error { return errors.New("void write refused") }}}
	return func() { s.records.backfill.Evidence = b.Evidence }
}

// bootVoidFails is a boot of slug on pod s whose void write fails: the flag
// still stands in the record, under a configuration that left it.
func (w *flaggedWorld) bootVoidFails(slug string, s *Service) {
	w.Helper()
	restore := w.voidWritesFail(s)
	defer restore()
	if _, step, err := s.bootBindingOnce(w.Context(), w.key(slug), w.bindings[slug]); err == nil || step != BootObserve {
		w.Fatalf("the boot's void write answered %v at %q, want it refused", err, step)
	}
	if rec := w.record(slug); !rec.Stood() || rec.Voids != 0 {
		w.Fatalf("record %+v, want the flag standing: no write landed", rec)
	}
}

// unknownStamps reads every trust record as one an older binary wrote,
// while on.
type unknownStamps struct {
	mfa.TrustStore
	on *atomic.Bool
}

func (u unknownStamps) Get(ctx context.Context, key mfa.ProviderKey) (mfa.ProviderTrust, error) {
	rec, err := u.TrustStore.Get(ctx, key)
	if u.on.Load() {
		rec.Stamp.Steps = nil
	}
	return rec, err
}

// unknownWriter makes both pods read the trust records as written by a
// binary they do not trust, while the returned switch is on.
func (w *flaggedWorld) unknownWriter() *atomic.Bool {
	w.Helper()
	on := &atomic.Bool{}
	for _, s := range []*Service{w.a, w.b} {
		b := s.records.backfill
		b.configure()
		s.records.backfill.Evidence = trustEvidence{b.Evidence, unknownStamps{b.Evidence.Trust(), on}}
	}
	return on
}

// folds reads the member as every act of pod s does first, inside its
// transaction, and commits what that read leaves.
func (w *flaggedWorld) folds(s *Service) (u identity.User, a mfa.Account) {
	w.Helper()
	checkRecord(w.T, s.records.acts.runner.Run(w.Context(), func(tx context.Context) (err error) {
		u, a, err = s.facts(tx, w.u)
		return err
	}))
	return u, a
}

// absorbed checks slug's committed voids and how many of them the member's
// loss state has judged.
func (w *flaggedWorld) absorbed(slug string, voids, seen int64) {
	w.Helper()
	if rec, p := w.record(slug), w.stored(); rec.Voids != voids || trustSeen(p.TrustSeen, w.key(slug)) != seen {
		w.Fatalf("%d voids committed and marks %+v, want %d committed and %d absorbed", rec.Voids, p.TrustSeen, voids, seen)
	}
}

// steppedSessions is a session store whose clock the test holds.
type steppedSessions struct {
	SessionStore
	now func() time.Time
}

func (s steppedSessions) Now(context.Context) (time.Time, error) {
	return s.now().UTC().Truncate(time.Millisecond), nil
}

// storeClock makes the store's clock, the one both pods date a trust write
// on, answer now.
func (w *flaggedWorld) storeClock(now func() time.Time) {
	if mem, ok := w.a.sessions.(*MemorySessionStore); ok {
		mem.SetClock(now)
		return
	}
	for _, s := range []*Service{w.a, w.b} {
		s.sessions = steppedSessions{s.sessions, now}
	}
}

// write commits one write of slug's trust record at its revision, dated on
// the store's clock.
func (w *flaggedWorld) write(slug string, cause mfa.TrustCause, edit func(*mfa.ProviderTrust)) mfa.ProviderTrust {
	w.Helper()
	var out mfa.ProviderTrust
	err := w.a.records.acts.runner.Run(w.Context(), func(tx context.Context) error {
		at, err := w.a.sessions.Now(tx)
		if err != nil {
			return err
		}
		rec, err := w.trust.EnsureOff(tx, w.key(slug), at)
		if err != nil {
			return err
		}
		next := rec
		edit(&next)
		out, err = w.trust.Put(tx, next, rec.Revision, rec.LinkSeq, cause, at)
		return err
	})
	if err != nil {
		w.Fatalf("write the trust record of %s: %v", slug, err)
	}
	return out
}

// flag turns slug's flag on, on the binding its connector is configured
// with and a JWKS location beside its issuer.
func (w *flaggedWorld) flag(slug string) mfa.ProviderTrust {
	w.Helper()
	return w.write(slug, mfa.TrustCauseFlagOn, func(r *mfa.ProviderTrust) {
		b := w.bindings[slug]
		b.JWKS, b.JWKSObserved = idpbind.Canonical(b.Issuer+"/jwks"), true
		r.Binding, r.Enabled, r.LastEnabled = b, true, time.Now().UTC()
		r.Stamp = mfa.FactorStamp{WrittenAt: time.Now().UTC(), Steps: mfa.WriterSteps()}
	})
}

// off turns slug's flag off.
func (w *flaggedWorld) off(slug string) mfa.ProviderTrust {
	w.Helper()
	return w.write(slug, mfa.TrustCauseFlagOff, func(r *mfa.ProviderTrust) { r.Enabled = false })
}

func (w *flaggedWorld) record(slug string) mfa.ProviderTrust {
	w.Helper()
	rec, err := w.trust.Get(w.Context(), w.key(slug))
	checkRecord(w.T, err)
	return rec
}

func (w *flaggedWorld) external(slug string) oidc.ExternalUser {
	return oidc.ExternalUser{Provider: slug, Subject: "subject-of-" + slug, Email: w.u.Email}
}

func linkID(ext oidc.ExternalUser) string {
	return identity.LinkCredentialID(ext.Provider, ext.Subject)
}

// signIn opens a session on the password.
func (w *flaggedWorld) signIn(s *Service, password string) Identity {
	w.Helper()
	return signInForAct(w.T, s, w.u, password)
}

// verified is ext's identity, signed in at its provider now with the methods
// amr, under the binding and the generation its trust record holds.
func (w *flaggedWorld) verified(ext oidc.ExternalUser, amr ...string) oidc.ExternalUser {
	w.Helper()
	rec := w.record(ext.Provider)
	ext.AuthTime = *w.now
	ext.Proof = &oidc.IDProof{Subject: ext.Subject, Issuer: rec.Binding.Issuer, Binding: rec.Binding, AMR: amr, ExchangeHTTPS: true,
		Key:        oidc.VerifiedKey{Alg: "PS384", RSABits: 3072, KeyID: "k", Use: "sig", JWKSURL: rec.Binding.JWKS},
		Generation: oidc.TrustGeneration{Key: string(w.key(ext.Provider)), Epoch: rec.Epoch}}
	return ext
}

// identityOf is the member's identity the link credential linkID holds.
func (w *flaggedWorld) identityOf(linkID string) oidc.ExternalUser {
	w.Helper()
	links, err := w.a.store.ListOIDCLinksByUser(w.Context(), w.u.ID)
	checkRecord(w.T, err)
	for _, l := range links {
		if identity.LinkCredentialID(l.Provider, l.ProviderUserID) == linkID {
			return oidc.ExternalUser{Provider: l.Provider, Subject: l.ProviderUserID, Email: w.u.Email}
		}
	}
	w.Fatalf("no link %s", linkID)
	return oidc.ExternalUser{}
}

// proves gives, in session id, every flagged link's own proof the act of
// purpose on target still owes: its owner signs in at each provider again,
// with a hardware key.
func (w *flaggedWorld) proves(s *Service, id Identity, purpose mfa.LinkPurpose, target string) {
	w.Helper()
	f := mfa.LinkProofFor{Purpose: purpose, Target: target}
	owed, err := s.LinkProofs(w.Context(), id, LinkProofAsk{For: f})
	checkRecord(w.T, err)
	for _, o := range owed {
		if o.SatisfiedBy != "" {
			continue
		}
		pending, err := s.BeginLinkProof(w.Context(), id, LinkProofAsk{For: f}, o.LinkID)
		checkRecord(w.T, err)
		checkRecord(w.T, s.FinishLinkProof(w.Context(), pending, w.verified(w.identityOf(o.LinkID), "hwk")))
	}
}

// enrolsFirst is the owner's first enrolment in session id.
func (w *flaggedWorld) enrolsFirst(id Identity) (Identity, string) {
	w.Helper()
	w.proves(w.a, id, mfa.ForFirstEnrolment, id.UserID)
	owner, _, uri := enrollForRemoval(w.T, w.a, id)
	return owner, uri
}

// link signs the member in and links slug's identity in that session.
func (w *flaggedWorld) link(slug string) (Identity, LinkWrite) {
	w.Helper()
	id := w.signIn(w.a, challengeFixturePassword)
	w.proves(w.a, id, mfa.ForLinkWrite, slug)
	return id, linkFixture(w.T, w.a, id, w.external(slug))
}

// facts is the member as pod s reads it outside any transaction.
func (w *flaggedWorld) facts(s *Service) (identity.User, mfa.Account) {
	w.Helper()
	u, a, err := s.facts(w.Context(), w.u)
	checkRecord(w.T, err)
	return u, a
}

// stored is the member's provenance as the store holds it.
func (w *flaggedWorld) stored() *identity.AccountProvenance {
	w.Helper()
	u, err := w.b.store.GetUser(w.Context(), w.u.ID)
	checkRecord(w.T, err)
	return u.Provenance
}

// protected checks, on both pods, whether the member is protected.
func (w *flaggedWorld) protected(want bool, after string) {
	w.Helper()
	for _, s := range []*Service{w.a, w.b} {
		if _, a := w.facts(s); a.Protected() != want {
			w.Fatalf("%s: protected=%v, want %v (sticky %v, kept %+v)", after, a.Protected(), want, a.Sticky, a.FlagKept)
		}
	}
}

// resetPath checks, on both pods, whether the member's first enrolment
// waits for an administrator's reset.
func (w *flaggedWorld) resetPath(want bool, after string) {
	w.Helper()
	for _, s := range []*Service{w.a, w.b} {
		if _, a := w.facts(s); a.ResetPath() != want {
			w.Fatalf("%s: reset path %v, want %v (marked %v, kept %+v)", after, a.ResetPath(), want, a.Marked, a.FlagKept)
		}
	}
}

// enrol makes a first enrolment on pod s, on the password alone.
func (w *flaggedWorld) enrol(s *Service, password string) error {
	w.Helper()
	return w.enrolIn(s, w.signIn(s, password))
}

func (w *flaggedWorld) enrolIn(s *Service, id Identity) error {
	w.Helper()
	ctx := w.Context()
	e, err := s.BeginTOTP(ctx, id, mfa.TransportPQ)
	if err != nil {
		return err
	}
	_, err = s.FinishTOTP(ctx, id, e.ID, e.Ticket, authenticatorCode(w.T, e.URI, s.now()), mfa.TransportPQ, "ua", "ip")
	return err
}

// refusesEnrolment checks that a first enrolment on the password, by the
// thief of it or by its owner, takes the administrator's reset path.
func (w *flaggedWorld) refusesEnrolment(password, after string) {
	w.Helper()
	for _, s := range []*Service{w.a, w.b} {
		if err := w.enrol(s, password); !errors.Is(err, ErrResetPathRequired) {
			w.Fatalf("%s: a first enrolment on the password answered %v, want ErrResetPathRequired", after, err)
		}
	}
	if n := factorCount(w.T, w.b, w.u.ID); n != 0 {
		w.Fatalf("%s: a refused enrolment wrote %d factors", after, n)
	}
}

// mailedReset replaces the password through its mailbox and reports whether
// the new one records mail. The mailbox alone opens no session on a
// protected account that holds another way in: the reset lands and a
// challenge asks for it.
func (w *flaggedWorld) mailedReset() bool {
	w.Helper()
	askReset(w.T, w.b, w.u)
	_, err := w.b.ConfirmPasswordReset(w.Context(), "synthetic", replacementPassword, "ua", "ip")
	if _, a := w.facts(w.b); !errors.Is(err, ErrSecondFactor) || !a.Protected() {
		checkRecord(w.T, err)
	}
	return w.stored().Password.Anchors.Contains(mfa.Mail)
}

// keepsMail checks a protection a void kept: whoever holds the password
// alone, a thief included, enrols nothing on it, and the mailbox's reset
// records mail.
func (w *flaggedWorld) keepsMail(after string) {
	w.Helper()
	w.protected(true, after)
	w.refusesEnrolment(challengeFixturePassword, after)
	if !w.mailedReset() {
		w.Fatalf("%s: the mailbox reset a protected account's password without recording mail", after)
	}
}

// stepUp proves the account_security category again on the password, once
// the session's opening proof has aged past it.
func (w *flaggedWorld) stepUp(s *Service, id Identity, password string) Identity {
	w.Helper()
	*w.now = w.now.Add(16 * time.Minute)
	p := requireStep(w.T, s, id, accountAction("change-password", id.UserID), mfa.KindPassword, nil)
	res, err := s.VerifyStepUp(w.Context(), id, p.Ticket, mfa.KindPassword, "password", password, "ua", "ip")
	checkRecord(w.T, err)
	next, err := s.signer.Verify(res.AccessToken)
	checkRecord(w.T, err)
	return next
}

// commits is a step-up on the password, the act of whoever holds it: it
// commits the loss state a sign-in only reads, and ends the protection a
// void kept, never the obligation it left.
func (w *flaggedWorld) commits(s *Service, password string) {
	w.Helper()
	w.stepUp(s, w.signIn(s, password), password)
}

// reported counts the account's committed events of action.
func (w *flaggedWorld) reported(action string) int {
	w.mu.Lock()
	defer w.mu.Unlock()
	n := 0
	for _, e := range w.events {
		if e.AccountID == w.u.ID && e.Action == action {
			n++
		}
	}
	return n
}

// kept checks the stored obligation: its cause, and the links a void left.
func (w *flaggedWorld) kept(cause mfa.ProtectionCause, voidLinks ...string) {
	w.Helper()
	k := w.stored().FlagKept
	slices.Sort(voidLinks)
	if k == nil || k.Cause != cause || !slices.Equal(k.VoidLinks, voidLinks) {
		w.Fatalf("stored obligation %+v, want cause %q and links %v", k, cause, voidLinks)
	}
}

// rotate configures the connector slug under another client, as a new
// deployment's settings do, and boots pod s on it.
func (w *flaggedWorld) rotate(slug, client string, s *Service) TrustObservation {
	w.Helper()
	w.move(slug, w.bindings[slug].Issuer, client)
	return w.boot(slug, s)
}

// boot runs pod s's boot comparison of slug.
func (w *flaggedWorld) boot(slug string, s *Service) TrustObservation {
	w.Helper()
	got, err := s.BootBinding(w.Context(), mfa.DeploymentKey(slug), w.bindings[slug], func(step BootFailure, err error) {
		w.Errorf("boot comparison failed at %s: %v", step, err)
	})
	checkRecord(w.T, err)
	return got
}

// discover observes slug's configured provider under the JWKS location jwks.
func (w *flaggedWorld) discover(slug, jwks string, s *Service) TrustObservation {
	w.Helper()
	fence, err := s.TrustFence(w.Context(), w.key(slug))
	checkRecord(w.T, err)
	b := w.bindings[slug]
	b.JWKS, b.JWKSObserved = idpbind.Canonical(jwks), true
	got, err := s.ObserveDiscovery(w.Context(), w.key(slug), fence, oidc.Observation{Binding: b, EndpointsHTTPS: true})
	checkRecord(w.T, err)
	return got
}

// voided checks that an observation voided a standing flag.
func (w *flaggedWorld) voided(got TrustObservation) {
	w.Helper()
	if got.Outcome.Kind != mfa.OutcomeVoid {
		w.Fatalf("the observation wrote %+v, want a void", got.Outcome)
	}
}

// reuse replays the refresh token of the session id opened: its lineage is
// revoked, and the links it wrote with it.
func (w *flaggedWorld) reuse(s *Service, id Identity) {
	w.Helper()
	row, found, err := s.sessions.LiveLineageSession(w.Context(), id.UserID, id.SessionLineage)
	if err != nil || !found {
		w.Fatalf("no live session of the lineage: %v", err)
	}
	if err := s.reuseDetected(w.Context(), row); !errors.Is(err, ErrSessionRevoked) {
		w.Fatalf("reuse answered %v", err)
	}
}

// administrator is a new session of the administrator, whose proof is fresh.
func (w *flaggedWorld) administrator() Identity {
	w.Helper()
	u, err := w.a.store.GetUser(w.Context(), w.admin.UserID)
	checkRecord(w.T, err)
	return signInForAct(w.T, w.a, u, challengeFixturePassword)
}

// adminReset is an administrator's reset, and the member's first sign-in on
// the designated password it issued.
func (w *flaggedWorld) adminReset() {
	w.Helper()
	u, _ := w.facts(w.a)
	reset, err := w.b.ResetAccount(w.Context(), w.administrator(), u)
	checkRecord(w.T, err)
	if !w.stored().Marked {
		w.Fatal("the administrator's reset did not mark the account")
	}
	_, err = w.a.ChangePasswordPending(w.Context(), w.u.Email, reset.Temporary, replacementPassword, "ua", "ip")
	checkRecord(w.T, err)
}

// signInHeld opens a session on the password and the TOTP uri enrolled.
func (w *flaggedWorld) signInHeld(s *Service, uri string) Identity {
	w.Helper()
	*w.now = w.now.Add(time.Minute)
	res, err := s.Login(w.Context(), w.u.Email, challengeFixturePassword, "ua", "ip")
	p := mustChallengeOnly(w.T, res, err, mfa.KindTOTP)
	res, err = s.VerifySecondFactor(w.Context(), p.Ticket, mfa.KindTOTP, p.Factors[0].ID, authenticatorCode(w.T, uri, *w.now), "ua", "ip")
	checkRecord(w.T, err)
	id, err := s.signer.Verify(res.AccessToken)
	checkRecord(w.T, err)
	return id
}

// provenByTOTP is the owner's step-up on its TOTP, in the session id.
func (w *flaggedWorld) provenByTOTP(id Identity, uri string) Identity {
	w.Helper()
	*w.now = w.now.Add(16 * time.Minute)
	p := requireStep(w.T, w.a, id, accountAction("change-password", id.UserID), mfa.KindTOTP, nil)
	res, err := w.a.VerifyStepUp(w.Context(), id, p.Ticket, mfa.KindTOTP, p.Factors[0].ID, authenticatorCode(w.T, uri, *w.now), "ua", "ip")
	checkRecord(w.T, err)
	next, err := w.a.signer.Verify(res.AccessToken)
	checkRecord(w.T, err)
	return next
}

// removes removes every second factor of method the member holds.
func (w *flaggedWorld) removes(id Identity, method mfa.Kind) {
	w.Helper()
	held, err := w.a.records.factors.Credentials(w.Context(), w.u.ID)
	checkRecord(w.T, err)
	n := 0
	for _, c := range held {
		if c.Method != method {
			continue
		}
		n++
		_, err := w.a.RemoveFactor(w.Context(), id, c.ID, "ua", "ip")
		checkRecord(w.T, err)
	}
	if n == 0 {
		w.Fatalf("no %s to remove", method)
	}
}

// ownerRemovesFactors is the owner's step-up on its TOTP, then its removal
// of every second factor it holds, in the session id: the recovery batch
// first, for the TOTP proves both removals.
func (w *flaggedWorld) ownerRemovesFactors(id Identity, uri string) {
	w.Helper()
	id = w.provenByTOTP(id, uri)
	w.removes(id, mfa.KindRecovery)
	w.removes(id, mfa.KindTOTP)
	if n := factorCount(w.T, w.b, w.u.ID); n != 0 {
		w.Fatalf("%d factors left", n)
	}
}

// oldBinaryRemoves is a binary from before slice 1 removing slug's link: the
// row goes, and the account's manifest still names it.
func (w *flaggedWorld) oldBinaryRemoves(slug string) {
	w.Helper()
	ext := w.external(slug)
	checkRecord(w.T, w.b.store.DeleteOIDCLink(w.Context(), ext.Provider, ext.Subject))
}

// oldBinarySignsOutEverywhere is a binary from before slice 1 ending every
// session of the member: slug's link goes with them, unrecorded.
func (w *flaggedWorld) oldBinarySignsOutEverywhere(slug string) {
	w.Helper()
	_, err := w.b.sessions.RecordAccountRevocation(w.Context(), w.u.ID, w.now.UTC(), true)
	checkRecord(w.T, err)
	w.oldBinaryRemoves(slug)
}

// losesRecord drops slug's trust record and keeps the trust log.
func (w *flaggedWorld) losesRecord(slug string) {
	w.Helper()
	if db := w.a.records.backfill.DB; db != nil {
		res, err := db.Collection(mfa.ProviderTrustCollection).DeleteOne(w.Context(), bson.M{"_id": w.key(slug)})
		if err != nil || res.DeletedCount != 1 {
			w.Fatalf("drop the trust record of %s: %d dropped, %v", slug, res.DeletedCount, err)
		}
	} else {
		w.mem.TrustRecords = mfa.NewMemoryTrustStore(nil, w.a.records.store.(*mfa.MemoryStore))
		w.trust = w.mem.TrustRecords
	}
	if rec := w.record(slug); rec.Exists() {
		w.Fatalf("the trust record of %s is still there: %+v", slug, rec)
	}
}

// deletesProvider deletes the org provider slug's row.
func (w *flaggedWorld) deletesProvider(slug string) {
	w.Helper()
	id, _ := orgsso.ParseOIDCSlug(slug)
	checkRecord(w.T, w.rows.Delete(w.Context(), id))
}

// entry is slug's entry in the member's manifest.
func (w *flaggedWorld) entry(slug string) identity.LinkEntry {
	w.Helper()
	ext := w.external(slug)
	e := w.stored().LinkEntry(ext.Provider, ext.Subject)
	if e == nil {
		w.Fatalf("the manifest lists no link to %s", slug)
	}
	return *e
}

// refusesLink checks that a session link write takes the administrator's
// reset path and writes nothing.
func (w *flaggedWorld) refusesLink(slug, after string) {
	w.Helper()
	id := w.signIn(w.a, challengeFixturePassword)
	if _, err := w.connect(w.a, id, slug); !errors.Is(err, ErrResetPathRequired) {
		w.Fatalf("%s: a session link answered %v, want ErrResetPathRequired", after, err)
	}
	w.unlinked(slug, after)
}

// connect is the link callback of slug's identity in session id.
func (w *flaggedWorld) connect(s *Service, id Identity, slug string) (LinkWrite, error) {
	w.Helper()
	ctx := w.Context()
	if s.StepUpArmed() {
		start, err := s.StartLink(ctx, id, slug)
		if err != nil {
			return LinkWrite{}, err
		}
		ctx, err = s.ResumeLink(ctx, oidc.PendingAuth{LinkStart: start, Provider: slug, LinkUserID: id.UserID, LinkSessionLineage: id.SessionLineage, LinkSessionGeneration: id.SessionGeneration})
		if err != nil {
			return LinkWrite{}, err
		}
	}
	return s.ConnectExternal(ctx, w.external(slug), id.UserID, id.SessionLineage, id.SessionGeneration)
}

// unlinks removes slug's link after a step-up on the password.
func (w *flaggedWorld) unlinks(slug string) {
	w.Helper()
	ext := w.external(slug)
	id := w.stepUp(w.a, w.signIn(w.a, challengeFixturePassword), challengeFixturePassword)
	w.proves(w.a, id, mfa.ForUnlink, slug)
	checkRecord(w.T, w.a.UnlinkExternal(WithIdentity(w.Context(), id), w.u.ID, ext.Provider, ext.Subject))
	w.unlinked(slug, "after its unlink")
}

// unlinked checks that slug's identity signs no one in.
func (w *flaggedWorld) unlinked(slug, after string) {
	w.Helper()
	ext := w.external(slug)
	if _, err := w.b.store.GetOIDCLink(w.Context(), ext.Provider, ext.Subject); !errors.Is(err, identity.ErrNotFound) {
		w.Fatalf("%s: the link to %s is there: %v", after, slug, err)
	}
}
