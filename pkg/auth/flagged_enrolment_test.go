package auth

import (
	"context"
	"errors"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
)

// opensThrough is a session the member opens at slug's provider, with the
// methods amr; one that asserts no sign-in time leaves the callback's.
func (w *flaggedWorld) opensThrough(slug string, timed bool, amr ...string) Identity {
	w.Helper()
	ext := w.verified(w.external(slug), amr...)
	if !timed {
		ext.AuthTime = time.Time{}
	}
	res, err := w.a.LoginWithExternal(w.Context(), ext, "ua", "ip")
	checkRecord(w.T, err)
	id, err := w.a.signer.Verify(res.AccessToken)
	checkRecord(w.T, err)
	return id
}

// stepsUp proves the password again for action in session id, unless what
// the session carries authorizes it already.
func (w *flaggedWorld) stepsUp(s *Service, id Identity, action mfa.Action) Identity {
	w.Helper()
	if _, err := s.PlanAction(w.Context(), id, action); err == nil {
		return id
	}
	p := requireStep(w.T, s, id, action, mfa.KindPassword, nil)
	res, err := s.VerifyStepUp(w.Context(), id, p.Ticket, mfa.KindPassword, "password", challengeFixturePassword, "ua", "ip")
	checkRecord(w.T, err)
	next, err := s.signer.Verify(res.AccessToken)
	checkRecord(w.T, err)
	return next
}

// owes checks a refusal that names exactly the links to slugs, each to be
// asked for.
func (w *flaggedWorld) owes(err error, f mfa.LinkProofFor, slugs ...string) {
	w.Helper()
	var got []LinkProofNeed
	if !errors.Is(err, ErrLinkProofRequired) {
		w.Fatalf("answered %v, want ErrLinkProofRequired", err)
	}
	got = append(got, LinkProofsMissing(err)...)
	var want []LinkProofNeed
	for _, slug := range slugs {
		want = append(want, LinkProofNeed{Purpose: f.Purpose, Target: f.Target, LinkID: linkID(w.external(slug)), Provider: slug, By: LinkProofAsked})
	}
	order := func(a, b LinkProofNeed) int { return strings.Compare(a.Provider, b.Provider) }
	slices.SortFunc(got, order)
	slices.SortFunc(want, order)
	if !slices.Equal(got, want) {
		w.Fatalf("missing %+v, want %+v", got, want)
	}
}

// offers makes both pods ask only the providers that assert a sign-in time,
// and none of the gone ones.
func (w *flaggedWorld) offers(untimed, gone []string) {
	ask := func(_ context.Context, provider string, age time.Duration) (bool, error) {
		return !slices.Contains(gone, provider) && (age == 0 || !slices.Contains(untimed, provider)), nil
	}
	w.a.SetLinkOffers(ask)
	w.b.SetLinkOffers(ask)
}

// receipts are those of session id.
func (w *flaggedWorld) receipts(id Identity) []mfa.LinkReceipt {
	w.Helper()
	out, err := w.b.records.factors.LinkReceipts(w.Context(), id.UserID, id.SessionLineage, id.SessionGeneration)
	checkRecord(w.T, err)
	return out
}

// loses consumes every receipt of session id.
func (w *flaggedWorld) loses(id Identity) {
	w.Helper()
	held := w.receipts(id)
	checkRecord(w.T, w.b.records.acts.runner.Run(w.Context(), func(tx context.Context) error {
		for _, rc := range held {
			if err := w.b.records.factors.SpendLinkReceipt(tx, rc); err != nil {
				return err
			}
		}
		return nil
	}))
}

// editLink rewrites the credential slug's link binds.
func (w *flaggedWorld) editLink(slug string, edit func(*mfa.Credential)) {
	w.Helper()
	l, err := w.a.store.GetOIDCLink(w.Context(), slug, w.external(slug).Subject)
	checkRecord(w.T, err)
	edit(&l.Provenance.Credential)
	checkRecord(w.T, w.a.store.UpsertOIDCLink(w.Context(), l))
}

// limitAttempts gives both pods' new challenges n answers.
func (w *flaggedWorld) limitAttempts(n int) {
	w.Helper()
	for _, s := range []*Service{w.a, w.b} {
		factors, err := mfa.NewService(s.records.store, s.records.acts.ring.(mfa.KeyRing), mfa.Options{Now: s.now, RecordsArmed: s.records.Armed, MaxAttempts: n})
		checkRecord(w.T, err)
		s.records.factors = factors
	}
}

// memberState is what an act may write of the member.
type memberState struct {
	user     identity.User
	links    []identity.OIDCLink
	factors  int
	receipts int
}

func (w *flaggedWorld) state(id Identity) memberState {
	w.Helper()
	u, err := w.b.store.GetUser(w.Context(), w.u.ID)
	checkRecord(w.T, err)
	u.Touch = 0 // a policy read moves it, refused or not
	links, err := w.b.store.ListOIDCLinksByUser(w.Context(), w.u.ID)
	checkRecord(w.T, err)
	slices.SortFunc(links, func(a, b identity.OIDCLink) int { return strings.Compare(a.Provider, b.Provider) })
	return memberState{u, links, factorCount(w.T, w.b, w.u.ID), len(w.receipts(id))}
}

// wroteNothing runs act and checks that it left the member as it was.
func (w *flaggedWorld) wroteNothing(id Identity, act func() error) error {
	w.Helper()
	before := w.state(id)
	err := act()
	if after := w.state(id); !reflect.DeepEqual(before, after) {
		w.Fatalf("an act that answered %v left\n%+v\nover\n%+v", err, after, before)
	}
	return err
}

// owingAct is an act that owes the flagged links' proofs, on the member of
// flaggedMember.
type owingAct struct {
	purpose mfa.LinkPurpose
	target  func(w *flaggedWorld) string
	action  func(w *flaggedWorld, id Identity) mfa.Action
	run     func(w *flaggedWorld, s *Service, id Identity) error
	// opening holds where the proof that opened the session stands for a
	// provider that asserts no sign-in time.
	opening bool
}

func (a owingAct) serves(w *flaggedWorld) mfa.LinkProofFor {
	return mfa.LinkProofFor{Purpose: a.purpose, Target: a.target(w)}
}

func owingActs() map[string]owingAct {
	account := func(w *flaggedWorld) string { return w.u.ID }
	return map[string]owingAct{
		"FirstEnrolment": {mfa.ForFirstEnrolment, account,
			func(_ *flaggedWorld, id Identity) mfa.Action { return enrollAction(id) },
			func(w *flaggedWorld, s *Service, id Identity) error { return w.enrolIn(s, id) }, true},
		"LinkWrite": {mfa.ForLinkWrite, func(*flaggedWorld) string { return "sso2" },
			func(*flaggedWorld, Identity) mfa.Action { return accountAction("sso-link", "sso2") },
			func(w *flaggedWorld, s *Service, id Identity) error { _, err := w.connect(s, id, "sso2"); return err }, true},
		"Unlink": {mfa.ForUnlink, func(*flaggedWorld) string { return "sso" },
			func(w *flaggedWorld, _ Identity) mfa.Action {
				action := accountAction("sso-unlink", "sso")
				_, a := w.facts(w.a)
				excludeLink(&action, a, "sso")
				return action
			},
			func(w *flaggedWorld, s *Service, id Identity) error {
				ext := w.external("sso")
				return s.UnlinkExternal(WithIdentity(w.Context(), id), w.u.ID, ext.Provider, ext.Subject)
			}, false},
		"SignOutEverywhere": {mfa.ForSignOutEverywhere, account,
			func(w *flaggedWorld, id Identity) mfa.Action {
				action := accountAction("sign-out-everywhere", id.UserID)
				_, a := w.facts(w.a)
				excludeLink(&action, a, "sso")
				return action
			},
			func(w *flaggedWorld, s *Service, id Identity) error {
				_, err := s.EndSessionsAndWhatTheyMinted(WithIdentity(w.Context(), id), w.u.ID, nil)
				return err
			}, false},
	}
}

// TestLinkProofReceipts: an account neither enrolled nor marked owes, beside
// the step-up, the own fresh proof of each flagged link that protects it for
// its first enrolment and for a link written before it, and of each one an
// act would take away (ADR-191 §4).
func TestLinkProofReceipts(t *testing.T)      { linkProofReceipts(t, memoryActPods) }
func TestMongoLinkProofReceipts(t *testing.T) { linkProofReceipts(t, mongoActPods) }

// linkProofMember is flaggedMember where a second provider is configured.
func linkProofMember(pods atomicPods) func(*testing.T) *flaggedWorld {
	return func(t *testing.T) *flaggedWorld {
		t.Helper()
		w, _, _ := flaggedMember(t, pods)
		w.bind("sso2", "https://other.example")
		return w
	}
}

func linkProofReceipts(t *testing.T, pods atomicPods) {
	acts, member := owingActs(), linkProofMember(pods)
	for _, name := range slices.Sorted(maps.Keys(acts)) {
		act := acts[name]
		t.Run("Act/"+name, func(t *testing.T) {
			w := member(t)
			id := w.signIn(w.a, challengeFixturePassword)
			f := act.serves(w)
			w.owes(w.wroteNothing(id, func() error { return act.run(w, w.a, id) }), f, "sso")
			switch name {
			case "FirstEnrolment":
				_, err := w.a.BeginTOTP(t.Context(), id, mfa.TransportPQ)
				w.owes(err, f, "sso")
			case "LinkWrite":
				_, err := w.a.StartLink(t.Context(), id, "sso2")
				w.owes(err, f, "sso")
			}
			w.proves(w.a, id, f.Purpose, f.Target)
			if n := len(w.receipts(id)); n != 1 {
				t.Fatalf("%d receipts, want one", n)
			}
			checkRecord(t, act.run(w, w.b, id))
			if n := len(w.receipts(id)); n != 0 {
				t.Fatalf("%d receipts left by the act they served", n)
			}
		})
		// The advice of a begin or a start passes and the receipt is gone
		// when the act judges it.
		t.Run("Act/"+name+"/GoneAtTheWrite", func(t *testing.T) {
			w := member(t)
			id := w.signIn(w.a, challengeFixturePassword)
			f := act.serves(w)
			run := func() error { return act.run(w, w.a, id) }
			switch name {
			case "FirstEnrolment":
				w.proves(w.a, id, f.Purpose, f.Target)
				e, err := w.a.BeginTOTP(t.Context(), id, mfa.TransportPQ)
				checkRecord(t, err)
				run = func() error {
					betweenAdmissionAndWrite(t, w.a, func() { w.loses(id) })
					_, err := w.a.FinishTOTP(t.Context(), id, e.ID, e.Ticket, authenticatorCode(t, e.URI, *w.now), mfa.TransportPQ, "ua", "ip")
					return err
				}
			case "LinkWrite":
				w.proves(w.a, id, f.Purpose, f.Target)
				ctx, err := w.a.ResumeLink(t.Context(), pendingAccountLink(t, w.a, id, "sso2"))
				checkRecord(t, err)
				w.loses(id)
				run = func() error {
					_, err := w.a.ConnectExternal(ctx, w.external("sso2"), id.UserID, id.SessionLineage, id.SessionGeneration)
					return err
				}
			}
			w.owes(run(), f, "sso")
			if n := factorCount(t, w.b, w.u.ID); n != 0 {
				t.Fatalf("a refused act wrote %d factors", n)
			}
			w.unlinked("sso2", "after the refusal")
			w.protected(true, "after the refusal")
		})
		// The receipt stands beside the step-up, never for it.
		t.Run("Act/"+name+"/AuthorizesNothing", func(t *testing.T) {
			w := member(t)
			id := w.signIn(w.a, challengeFixturePassword)
			f := act.serves(w)
			*w.now = w.now.Add(16 * time.Minute)
			w.proves(w.a, id, f.Purpose, f.Target)
			if err := w.wroteNothing(id, func() error { return act.run(w, w.a, id) }); !errors.Is(err, ErrStepUp) {
				t.Fatalf("on a stale password and the link's proof: %v", err)
			}
			// The step-up replaces the session, and the receipt follows it.
			next := w.stepsUp(w.b, id, act.action(w, id))
			if next.SessionLineage == id.SessionLineage {
				t.Fatal("premise: the step-up kept the session")
			}
			if left, moved := len(w.receipts(id)), len(w.receipts(next)); left != 0 || moved != 1 {
				t.Fatalf("%d receipts stayed and %d followed the step-up", left, moved)
			}
			checkRecord(t, act.run(w, w.a, next))
		})
		t.Run("Act/"+name+"/Stale", func(t *testing.T) {
			w := member(t)
			id := w.signIn(w.a, challengeFixturePassword)
			f := act.serves(w)
			w.proves(w.a, id, f.Purpose, f.Target)
			*w.now = w.now.Add(15*time.Minute + time.Second)
			id = w.stepsUp(w.a, id, act.action(w, id))
			w.owes(act.run(w, w.a, id), f, "sso")
		})
		if name == "FirstEnrolment" {
			continue // an enrolled account has none
		}
		t.Run("Act/"+name+"/EnrolledOwesNothing", func(t *testing.T) {
			w, _, uri := enrolledFlagged(t, pods)
			w.bind("sso2", "https://other.example")
			id := w.provenByTOTP(w.signInHeld(w.a, uri), uri)
			checkRecord(t, act.run(w, w.a, id))
		})
	}
	linkProofScenarios(t, pods, member)
	linkProofIsolation(t, member)
	linkProofResetPath(t, pods)
}

func linkProofScenarios(t *testing.T, pods atomicPods, member func(*testing.T) *flaggedWorld) {
	enrols := func(w *flaggedWorld, id Identity) error {
		w.Helper()
		return w.enrolIn(w.a, w.stepsUp(w.a, id, enrollAction(id)))
	}
	t.Run("W220/SSOOnlyEnrolsOnItsProof", func(t *testing.T) {
		w := member(t)
		checkRecord(t, enrols(w, w.opensThrough("sso", true, "hwk")))
		if a, err := w.b.records.store.Factors(t.Context(), w.u.ID); err != nil || len(a) != 1 {
			t.Fatalf("%d factors, %v", len(a), err)
		}
	})
	t.Run("W220/ThiefBringsItsOwnLink", func(t *testing.T) {
		// Protected by nothing until the thief links its identity, the
		// account owes that link's proof, which the thief gives.
		w := member(t)
		id := w.signIn(w.a, challengeFixturePassword)
		w.proves(w.a, id, mfa.ForFirstEnrolment, id.UserID)
		checkRecord(t, w.enrolIn(w.a, id))
	})
	t.Run("W251/LinkOnThePasswordAlone", func(t *testing.T) {
		w := member(t)
		w.flag("sso2")
		thief := w.signIn(w.a, challengeFixturePassword)
		_, err := w.connect(w.a, thief, "sso2")
		w.owes(err, mfa.LinkProofFor{Purpose: mfa.ForLinkWrite, Target: "sso2"}, "sso")
		w.unlinked("sso2", "after the thief's link")
		w.refusesAutoLink("sso2")
		owner := w.signIn(w.a, challengeFixturePassword)
		w.proves(w.a, owner, mfa.ForLinkWrite, "sso2")
		_, err = w.connect(w.a, owner, "sso2")
		checkRecord(t, err)
	})
	t.Run("W258/EveryLinkOwesItsOwn", func(t *testing.T) {
		w := newFlaggedWorld(t, pods)
		w.arm()
		w.bind("sso2", "https://other.example")
		w.link("sso")
		w.link("sso2")
		w.flag("sso")
		w.flag("sso2")
		thief := w.signIn(w.a, challengeFixturePassword)
		f := mfa.LinkProofFor{Purpose: mfa.ForFirstEnrolment, Target: w.u.ID}
		w.owes(w.enrolIn(w.a, thief), f, "sso", "sso2")
		pending, err := w.a.BeginLinkProof(t.Context(), thief, LinkProofAsk{For: f}, linkID(w.external("sso2")))
		checkRecord(t, err)
		checkRecord(t, w.a.FinishLinkProof(t.Context(), pending, w.verified(w.external("sso2"), "hwk")))
		w.owes(w.enrolIn(w.a, thief), f, "sso")
		if n := len(w.receipts(thief)); n != 1 {
			t.Fatalf("a refused enrolment left %d receipts, want the one given", n)
		}
		w.proves(w.a, thief, f.Purpose, f.Target)
		checkRecord(t, w.enrolIn(w.a, thief))
	})
	for _, source := range []string{"Carried", "Receipt"} {
		t.Run("W258/OtherIdentityOfOneProvider/"+source, func(t *testing.T) {
			// Two identities of one provider protect the account: the proof
			// of one never stands for the other's.
			w := member(t)
			id := w.signIn(w.a, challengeFixturePassword)
			second := oidc.ExternalUser{Provider: "sso", Subject: "second", Email: w.u.Email}
			w.proves(w.a, id, mfa.ForLinkWrite, "sso")
			linkFixture(t, w.a, id, second)
			first, err := w.a.store.GetOIDCLink(t.Context(), "sso", w.external("sso").Subject)
			checkRecord(t, err)
			l, err := w.a.store.GetOIDCLink(t.Context(), "sso", second.Subject)
			checkRecord(t, err)
			l.Provenance.Credential.Version = first.Provenance.Credential.Version
			checkRecord(t, w.a.store.UpsertOIDCLink(t.Context(), l))
			if source == "Carried" {
				id = w.opensThrough("sso", true, "hwk")
			} else {
				f := mfa.LinkProofFor{Purpose: mfa.ForFirstEnrolment, Target: w.u.ID}
				pending, err := w.a.BeginLinkProof(t.Context(), id, LinkProofAsk{For: f}, linkID(w.external("sso")))
				checkRecord(t, err)
				checkRecord(t, w.a.FinishLinkProof(t.Context(), pending, w.verified(w.external("sso"), "hwk")))
			}
			err = enrols(w, id)
			if owed := LinkProofsMissing(err); len(owed) != 1 || owed[0].LinkID != linkID(second) {
				t.Fatalf("%+v owed, %v, want the second identity's proof alone", owed, err)
			}
		})
	}
	for name, amr := range map[string][]string{"W255/PasswordAtTheProvider": {"pwd"}, "W267/PasswordAtTheProvider": {"mfa", "pwd"}} {
		t.Run(name, func(t *testing.T) {
			for purpose, target := range map[mfa.LinkPurpose]string{mfa.ForFirstEnrolment: "", mfa.ForUnlink: "sso", mfa.ForSignOutEverywhere: ""} {
				w := member(t)
				thief := w.signIn(w.a, challengeFixturePassword)
				f := mfa.LinkProofFor{Purpose: purpose, Target: target}
				if target == "" {
					f.Target = w.u.ID
				}
				pending, err := w.a.BeginLinkProof(t.Context(), thief, LinkProofAsk{For: f}, linkID(w.external("sso")))
				checkRecord(t, err)
				if err := w.a.FinishLinkProof(t.Context(), pending, w.verified(w.external("sso"), amr...)); !errors.Is(err, mfa.ErrBadCode) {
					t.Fatalf("%s: a password at the provider gave a proof: %v", purpose, err)
				}
				if n := len(w.receipts(thief)); n != 0 {
					t.Fatalf("%s: %d receipts", purpose, n)
				}
			}
		})
	}
	t.Run("W227/LegacyKeyTakesThePlainProof", func(t *testing.T) {
		w := member(t)
		id := w.signIn(w.a, challengeFixturePassword)
		f := mfa.LinkProofFor{Purpose: mfa.ForFirstEnrolment, Target: w.u.ID}
		pending, err := w.a.BeginLinkProof(t.Context(), id, LinkProofAsk{For: f}, linkID(w.external("sso")))
		checkRecord(t, err)
		ext := w.verified(w.external("sso"), "pwd")
		ext.Proof.Key = oidc.VerifiedKey{Alg: "RS256", RSABits: 2048, KeyID: "k", Use: "sig", JWKSURL: ext.Proof.Key.JWKSURL}
		checkRecord(t, w.a.FinishLinkProof(t.Context(), pending, ext))
		checkRecord(t, w.enrolIn(w.a, id))
	})
	for name, tc := range map[string]struct {
		age time.Duration
		met bool
	}{"W500/OpenedNow": {0, true}, "W500/OpenedLongAgo": {time.Hour, false}, "W810/AtTheAge": {15 * time.Minute, true}} {
		t.Run(name, func(t *testing.T) {
			w := member(t)
			id := w.opensThrough("sso", false, "hwk")
			*w.now = w.now.Add(tc.age)
			if err := enrols(w, id); tc.met {
				checkRecord(t, err)
			} else {
				w.owes(err, mfa.LinkProofFor{Purpose: mfa.ForFirstEnrolment, Target: w.u.ID}, "sso")
			}
		})
	}
	t.Run("W500/SteppedUpUntimed", func(t *testing.T) {
		// Where no age is asked, an untimed sign-in steps the session up. It
		// did not open it, and gives no proof of the link.
		w := member(t)
		putPolicySpec(t, w.a, w.administrator(), mfa.PlatformScope(), mfa.PolicySpec{Categories: map[mfa.Category]mfa.CategoryRule{mfa.AccountSecurity: {MaxAgeSeconds: seconds(0)}}})
		w.link("sso2")
		w.flag("sso2")
		id := w.opensThrough("sso2", true, "hwk")
		action := accountAction("sso-unlink", "sso2")
		_, a := w.facts(w.a)
		excludeLink(&action, a, "sso2")
		prompt := requireStep(t, w.a, id, action, mfa.KindLink, func(context.Context, string, time.Duration) (bool, error) { return true, nil })
		pending, err := w.a.BeginStepUpLink(t.Context(), id, prompt.Ticket, linkID(w.external("sso")))
		checkRecord(t, err)
		ext := w.verified(w.external("sso"), "hwk")
		ext.AuthTime = time.Time{}
		res, err := w.a.FinishStepUpLink(t.Context(), id, pending, ext, "ua", "ip")
		checkRecord(t, err)
		id, err = w.a.signer.Verify(res.AccessToken)
		checkRecord(t, err)
		w.owes(enrols(w, id), mfa.LinkProofFor{Purpose: mfa.ForFirstEnrolment, Target: w.u.ID}, "sso")
	})
	t.Run("W306/OpenedByThePassword", func(t *testing.T) {
		// The provider asserts no sign-in time: proven again beside the
		// session, its link gives no proof.
		w := member(t)
		id := w.signIn(w.a, challengeFixturePassword)
		f := mfa.LinkProofFor{Purpose: mfa.ForFirstEnrolment, Target: w.u.ID}
		pending, err := w.a.BeginLinkProof(t.Context(), id, LinkProofAsk{For: f}, linkID(w.external("sso")))
		checkRecord(t, err)
		ext := w.verified(w.external("sso"), "hwk")
		ext.AuthTime = time.Time{}
		if err := w.a.FinishLinkProof(t.Context(), pending, ext); !errors.Is(err, mfa.ErrBadCode) {
			t.Fatalf("an untimed proof answered %v", err)
		}
		w.owes(w.enrolIn(w.a, id), f, "sso")
	})
	t.Run("W810/UnlinkOnTheOpeningProof", func(t *testing.T) {
		w := member(t)
		id := w.opensThrough("sso", false, "hwk")
		act := owingActs()["Unlink"]
		w.owes(act.run(w, w.a, w.stepsUp(w.a, id, act.action(w, id))), act.serves(w), "sso")
	})
	t.Run("W602/OneLinkOfTwo", func(t *testing.T) {
		// Two identities of one provider protect the account: taking one
		// away owes its own proof, never the other's.
		w := member(t)
		id := w.signIn(w.a, challengeFixturePassword)
		second := oidc.ExternalUser{Provider: "sso", Subject: "second", Email: w.u.Email}
		w.proves(w.a, id, mfa.ForLinkWrite, "sso")
		linkFixture(t, w.a, id, second)
		f := mfa.LinkProofFor{Purpose: mfa.ForUnlink, Target: "sso"}
		pending, err := w.a.BeginLinkProof(t.Context(), id, LinkProofAsk{For: f}, linkID(second))
		checkRecord(t, err)
		checkRecord(t, w.a.FinishLinkProof(t.Context(), pending, w.verified(second, "hwk")))
		ctx := WithIdentity(t.Context(), id)
		w.owes(w.a.UnlinkExternal(ctx, w.u.ID, "sso", w.external("sso").Subject), f, "sso")
		checkRecord(t, w.a.UnlinkExternal(ctx, w.u.ID, "sso", second.Subject))
		w.protected(true, "by the link that stays")
	})
	t.Run("W807/SignOutKeepsTheSignUpLink", func(t *testing.T) {
		// The sign-out takes no link an SSO sign-in wrote, and owes no proof
		// of one.
		w := member(t)
		l, err := w.a.store.GetOIDCLink(t.Context(), "sso", w.external("sso").Subject)
		checkRecord(t, err)
		l.SessionLineage = ""
		// An upsert over the row would keep the field on MongoDB.
		checkRecord(t, w.a.store.DeleteOIDCLink(t.Context(), l.Provider, l.ProviderUserID))
		checkRecord(t, w.a.store.UpsertOIDCLink(t.Context(), l))
		id := w.signIn(w.a, challengeFixturePassword)
		checkRecord(t, owingActs()["SignOutEverywhere"].run(w, w.a, id))
		w.protected(true, "by the link it kept")
	})
	t.Run("W263/FirstBatch", func(t *testing.T) {
		w := member(t)
		id := w.signIn(w.a, challengeFixturePassword)
		if _, err := w.a.RegenerateRecovery(t.Context(), id, mfa.TransportPQ); err == nil {
			t.Fatal("the password thief drew a recovery batch")
		}
		w.proves(w.a, id, mfa.ForFirstEnrolment, id.UserID)
		_, codes, _ := enrollForRemoval(t, w.a, id)
		if codes == "" {
			t.Fatal("the owner's enrolment issued no batch")
		}
	})
	t.Run("W807/SignOutKeepsTheOnlyLink", func(t *testing.T) {
		// An account with no password keeps the oldest of its session links:
		// the sign-out takes nothing, and owes no proof.
		w := member(t)
		none := ""
		_, err := w.a.store.PatchUser(t.Context(), w.u.ID, identity.UserPatch{PasswordHash: &none})
		checkRecord(t, err)
		id := w.opensThrough("sso", false, "hwk")
		owed, err := w.a.LinkProofs(t.Context(), id, LinkProofAsk{For: mfa.LinkProofFor{Purpose: mfa.ForSignOutEverywhere, Target: w.u.ID}})
		if err != nil || len(owed) != 0 {
			t.Fatalf("a sign-out that takes no link owes %+v, %v", owed, err)
		}
	})
	t.Run("RefusedBeforeTheAttempt", func(t *testing.T) {
		// A confirmation refused for want of the link's proof spends no
		// attempt: the same code confirms once the proof is given.
		w := member(t)
		w.limitAttempts(1)
		id := w.signIn(w.a, challengeFixturePassword)
		w.proves(w.a, id, mfa.ForFirstEnrolment, id.UserID)
		e, err := w.a.BeginTOTP(t.Context(), id, mfa.TransportPQ)
		checkRecord(t, err)
		w.loses(id)
		finish := func() error {
			_, err := w.a.FinishTOTP(t.Context(), id, e.ID, e.Ticket, authenticatorCode(t, e.URI, *w.now), mfa.TransportPQ, "ua", "ip")
			return err
		}
		w.owes(finish(), mfa.LinkProofFor{Purpose: mfa.ForFirstEnrolment, Target: w.u.ID}, "sso")
		w.proves(w.a, id, mfa.ForFirstEnrolment, id.UserID)
		checkRecord(t, finish())
	})
	t.Run("RefusalKeepsTheTimeline", func(t *testing.T) {
		// A start refused for want of a proof still commits the transition
		// the provider's changes made in the member's policy timeline.
		w := member(t)
		id := w.signIn(w.a, challengeFixturePassword)
		w.voided(w.rotate("sso", "rotated", w.b))
		w.flag("sso")
		touch := func() int64 {
			u, err := w.b.store.GetUser(t.Context(), w.u.ID)
			checkRecord(t, err)
			return u.Touch
		}
		before := touch()
		_, err := w.a.StartLink(t.Context(), id, "sso2")
		w.owes(err, mfa.LinkProofFor{Purpose: mfa.ForLinkWrite, Target: "sso2"}, "sso")
		if after := touch(); after == before {
			t.Fatal("the refusal dropped the transition its read made")
		}
	})
	t.Run("ZeroResolvedAge", func(t *testing.T) {
		// A platform that asks for no age at a step-up still ages a link's
		// proof, by the category's compiled one.
		w := member(t)
		putPolicySpec(t, w.a, w.administrator(), mfa.PlatformScope(), mfa.PolicySpec{Categories: map[mfa.Category]mfa.CategoryRule{mfa.AccountSecurity: {MaxAgeSeconds: seconds(0)}}})
		id := w.signIn(w.a, challengeFixturePassword)
		f := mfa.LinkProofFor{Purpose: mfa.ForFirstEnrolment, Target: w.u.ID}
		pending, err := w.a.BeginLinkProof(t.Context(), id, LinkProofAsk{For: f}, linkID(w.external("sso")))
		checkRecord(t, err)
		if pending.MaximumAge != 15*time.Minute {
			t.Fatalf("the provider is asked for a sign-in no older than %s", pending.MaximumAge)
		}
		_, err = w.a.CheckLinkProof(t.Context(), pending, &id)
		checkRecord(t, err)
		checkRecord(t, w.a.FinishLinkProof(t.Context(), pending, w.verified(w.external("sso"), "hwk")))
		checkRecord(t, w.enrolIn(w.a, id))
	})
	t.Run("AgeShortenedSince", func(t *testing.T) {
		// The act ages the proof by the policy of its own time.
		w := member(t)
		id := w.signIn(w.a, challengeFixturePassword)
		w.proves(w.a, id, mfa.ForFirstEnrolment, id.UserID)
		*w.now = w.now.Add(6 * time.Minute)
		putPolicySpec(t, w.a, w.administrator(), mfa.PlatformScope(), mfa.PolicySpec{Categories: map[mfa.Category]mfa.CategoryRule{mfa.AccountSecurity: {MaxAgeSeconds: seconds(300)}}})
		id = w.stepsUp(w.a, id, enrollAction(id))
		if n := len(w.receipts(id)); n != 1 {
			t.Fatalf("premise: %d receipts, want the live one", n)
		}
		w.owes(w.enrolIn(w.a, id), mfa.LinkProofFor{Purpose: mfa.ForFirstEnrolment, Target: w.u.ID}, "sso")
	})
	t.Run("EndsWithTheAccessToken", func(t *testing.T) {
		w := member(t)
		id := w.signIn(w.a, challengeFixturePassword)
		*w.now = id.ExpiresAt.Add(-2 * time.Minute)
		w.proves(w.a, id, mfa.ForFirstEnrolment, id.UserID)
		*w.now = id.ExpiresAt.Add(-time.Second)
		if n := len(w.receipts(id)); n != 1 {
			t.Fatalf("%d receipts, want one", n)
		}
		*w.now = id.ExpiresAt
		if n := len(w.receipts(id)); n != 0 {
			t.Fatalf("%d receipts outlive the access token", n)
		}
	})
	// The link's credential moved since it was proven.
	for _, source := range []string{"Carried", "Receipt"} {
		for name, edit := range map[string]func(*mfa.Credential){
			"Version":  func(c *mfa.Credential) { c.Version++ },
			"Unproven": func(c *mfa.Credential) { c.Unproven = true },
			"Unusable": func(c *mfa.Credential) { c.Unusable = true },
		} {
			t.Run("LinkMoved/"+source+"/"+name, func(t *testing.T) {
				w := member(t)
				var id Identity
				if source == "Carried" {
					id = w.opensThrough("sso", true, "hwk")
				} else {
					id = w.signIn(w.a, challengeFixturePassword)
					w.proves(w.a, id, mfa.ForFirstEnrolment, id.UserID)
				}
				w.editLink("sso", edit)
				id = w.stepsUp(w.a, id, enrollAction(id))
				err := w.enrolIn(w.a, id)
				if name == "Version" {
					w.owes(err, mfa.LinkProofFor{Purpose: mfa.ForFirstEnrolment, Target: w.u.ID}, "sso")
				} else if !errors.Is(err, ErrResetPathRequired) {
					t.Fatalf("answered %v, want ErrResetPathRequired", err)
				}
			})
		}
	}
	t.Run("LinkMoved/ProvenWhileUnproven", func(t *testing.T) {
		// A session opened through the link while it was yet unproven carries
		// no proof of it, though the link has been proven since.
		w := member(t)
		w.editLink("sso", func(c *mfa.Credential) { c.Unproven = true })
		id := w.opensThrough("sso", true, "hwk")
		w.editLink("sso", func(c *mfa.Credential) { c.Unproven = false })
		id = w.stepsUp(w.a, id, enrollAction(id))
		w.owes(w.enrolIn(w.a, id), mfa.LinkProofFor{Purpose: mfa.ForFirstEnrolment, Target: w.u.ID}, "sso")
	})
	t.Run("AnchorsNothing", func(t *testing.T) {
		// The factor records the anchors of the step-up alone.
		w := member(t)
		id := w.signIn(w.a, challengeFixturePassword)
		w.proves(w.a, id, mfa.ForFirstEnrolment, id.UserID)
		checkRecord(t, w.enrolIn(w.a, id))
		factors, err := w.b.records.store.Factors(t.Context(), w.u.ID)
		checkRecord(t, err)
		if len(factors) != 1 || len(factors[0].Anchors) != 0 {
			t.Fatalf("the enrolled factors carry %+v", factors)
		}
	})
	t.Run("BeforeStepUpsArmed", func(t *testing.T) {
		w := newFlaggedWorld(t, pods)
		w.link("sso")
		w.flag("sso")
		id := w.signIn(w.a, challengeFixturePassword)
		owed, err := w.a.LinkProofs(t.Context(), id, LinkProofAsk{For: mfa.LinkProofFor{Purpose: mfa.ForSignOutEverywhere, Target: w.u.ID}})
		if err != nil || len(owed) != 0 {
			t.Fatalf("%+v owed before the step-ups are armed, %v", owed, err)
		}
	})
}

// TestLinkProofIdentity moves the provider's trust between a link's proof and
// the act: evidence that no longer describes it meets nothing, whatever it
// asserts, and never falls back to the link's plain proof. The stores have no
// part in that judgement, so it runs on one.
func TestLinkProofIdentity(t *testing.T) {
	member := linkProofMember(memoryActPods)
	moves := map[string]func(w *flaggedWorld){
		"RepointAndReturn": func(w *flaggedWorld) {
			from := w.bindings["sso"]
			w.voided(w.rotate("sso", "rotated", w.b))
			w.bindings["sso"] = from
			w.a.SetDeploymentBindings(w.bindings)
			w.b.SetDeploymentBindings(w.bindings)
			w.flag("sso")
		},
		"JWKSMovedThenReflag": func(w *flaggedWorld) {
			w.voided(w.discover("sso", "https://keys.example/moved", w.b))
			w.flag("sso")
		},
		"IssuerRepoint": func(w *flaggedWorld) {
			w.move("sso", "https://moved.example", observeClient)
			w.voided(w.boot("sso", w.b))
			w.flag("sso")
		},
	}
	for _, name := range slices.Sorted(maps.Keys(owingActs())) {
		act := owingActs()[name]
		for _, source := range []string{"Carried", "Opening", "Receipt"} {
			if source == "Opening" && !act.opening {
				continue
			}
			// gives answers a session that holds the link's proof from
			// source, its step-up made.
			gives := func(w *flaggedWorld, amr string) (Identity, error) {
				var id Identity
				var err error
				if source == "Receipt" {
					id = w.signIn(w.a, challengeFixturePassword)
					var pending oidc.LinkAnswer
					pending, err = w.a.BeginLinkProof(w.Context(), id, LinkProofAsk{For: act.serves(w)}, linkID(w.external("sso")))
					checkRecord(w.T, err)
					err = w.a.FinishLinkProof(w.Context(), pending, w.verified(w.external("sso"), amr))
				} else {
					id = w.opensThrough("sso", source == "Carried", amr)
				}
				return w.stepsUp(w.a, id, act.action(w, id)), err
			}
			prefix := "IdentityBeforeClass/" + name + "/" + source + "/"
			t.Run(prefix+"Before/SecondFactor", func(t *testing.T) {
				w := member(t)
				id, err := gives(w, "hwk")
				checkRecord(t, err)
				checkRecord(t, act.run(w, w.a, id))
			})
			t.Run(prefix+"Before/PasswordOnly", func(t *testing.T) {
				w := member(t)
				id, err := gives(w, "pwd")
				if source == "Receipt" && !errors.Is(err, mfa.ErrBadCode) {
					t.Fatalf("the callback answered %v", err)
				}
				w.owes(act.run(w, w.a, id), act.serves(w), "sso")
			})
			for _, move := range slices.Sorted(maps.Keys(moves)) {
				for _, amr := range []string{"pwd", "hwk"} {
					if source == "Receipt" && amr == "pwd" {
						continue // the callback stored none (Before/PasswordOnly)
					}
					t.Run(prefix+move+"/"+amr, func(t *testing.T) {
						w := member(t)
						id, err := gives(w, amr)
						checkRecord(t, err)
						moves[move](w)
						w.folds(w.a) // the void the move left, which any read judges
						w.resetPath(false, "once the flag stands again")
						f := act.serves(w)
						w.owes(w.wroteNothing(id, func() error { return act.run(w, w.a, id) }), f, "sso")
						w.proves(w.a, id, f.Purpose, f.Target)
						checkRecord(t, act.run(w, w.a, id))
					})
				}
			}
			t.Run(prefix+"JWKSMovedUnwritten", func(t *testing.T) {
				// The provider moved its keys and no observer wrote it: a
				// proof verified under the moved document describes nothing.
				w := member(t)
				id := w.signIn(w.a, challengeFixturePassword)
				ext := w.verified(w.external("sso"), "hwk")
				moved := ext.Proof.Binding
				moved.JWKS = "https://keys.example/moved"
				ext.Proof.Binding, ext.Proof.Key.JWKSURL = moved, moved.JWKS
				if source == "Receipt" {
					pending, err := w.a.BeginLinkProof(t.Context(), id, LinkProofAsk{For: act.serves(w)}, linkID(ext))
					checkRecord(t, err)
					if err := w.a.FinishLinkProof(t.Context(), pending, ext); !errors.Is(err, mfa.ErrBadCode) {
						t.Fatalf("the callback answered %v", err)
					}
				} else {
					if source == "Opening" {
						ext.AuthTime = time.Time{}
					}
					res, err := w.a.LoginWithExternal(t.Context(), ext, "ua", "ip")
					checkRecord(t, err)
					id, err = w.a.signer.Verify(res.AccessToken)
					checkRecord(t, err)
				}
				id = w.stepsUp(w.a, id, act.action(w, id))
				w.owes(act.run(w, w.a, id), act.serves(w), "sso")
			})
		}
	}
	t.Run("NoEvidence", func(t *testing.T) {
		w := member(t)
		ext := w.external("sso")
		ext.AuthTime = *w.now
		res, err := w.a.LoginWithExternal(t.Context(), ext, "ua", "ip")
		checkRecord(t, err)
		id, err := w.a.signer.Verify(res.AccessToken)
		checkRecord(t, err)
		w.owes(w.enrolIn(w.a, w.stepsUp(w.a, id, enrollAction(id))), mfa.LinkProofFor{Purpose: mfa.ForFirstEnrolment, Target: w.u.ID}, "sso")
	})
}

func linkProofIsolation(t *testing.T, member func(*testing.T) *flaggedWorld) {
	acts := owingActs()
	t.Run("Isolation/PurposeBound", func(t *testing.T) {
		w := member(t)
		id := w.signIn(w.a, challengeFixturePassword)
		w.proves(w.a, id, mfa.ForSignOutEverywhere, id.UserID)
		w.owes(w.enrolIn(w.a, id), acts["FirstEnrolment"].serves(w), "sso")
		w.owes(acts["Unlink"].run(w, w.a, id), acts["Unlink"].serves(w), "sso")
		checkRecord(t, acts["SignOutEverywhere"].run(w, w.a, id))
	})
	t.Run("Isolation/TargetBound", func(t *testing.T) {
		w := member(t)
		w.bind("sso3", "https://third.example")
		id := w.signIn(w.a, challengeFixturePassword)
		w.proves(w.a, id, mfa.ForLinkWrite, "sso3")
		w.owes(acts["LinkWrite"].run(w, w.a, id), acts["LinkWrite"].serves(w), "sso")
	})
	t.Run("Isolation/SessionBound", func(t *testing.T) {
		w := member(t)
		w.proves(w.a, w.signIn(w.a, challengeFixturePassword), mfa.ForFirstEnrolment, w.u.ID)
		w.owes(w.enrolIn(w.a, w.signIn(w.a, challengeFixturePassword)), acts["FirstEnrolment"].serves(w), "sso")
	})
	refused := func(w *flaggedWorld, id Identity, f mfa.LinkProofFor, link string, want error) {
		w.Helper()
		if pending, err := w.a.BeginLinkProof(w.Context(), id, LinkProofAsk{For: f}, link); !errors.Is(err, want) || pending != (oidc.LinkAnswer{}) {
			w.Fatalf("%+v answered %+v, %v, want %v", f, pending, err, want)
		}
	}
	t.Run("Isolation/NotOwedRefused", func(t *testing.T) {
		w := member(t)
		id := w.signIn(w.a, challengeFixturePassword)
		own := linkID(w.external("sso"))
		for name, tc := range map[string]struct {
			f    mfa.LinkProofFor
			link string
		}{
			"AnotherLink":       {mfa.LinkProofFor{Purpose: mfa.ForFirstEnrolment, Target: w.u.ID}, linkID(w.external("sso2"))},
			"NoLink":            {mfa.LinkProofFor{Purpose: mfa.ForFirstEnrolment, Target: w.u.ID}, ""},
			"UnlinkOfAnother":   {mfa.LinkProofFor{Purpose: mfa.ForUnlink, Target: "sso2"}, own},
			"AnotherAccount":    {mfa.LinkProofFor{Purpose: mfa.ForFirstEnrolment, Target: w.admin.UserID}, own},
			"AnotherSignOut":    {mfa.LinkProofFor{Purpose: mfa.ForSignOutEverywhere, Target: w.admin.UserID}, own},
			"NoTarget":          {mfa.LinkProofFor{Purpose: mfa.ForUnlink}, own},
			"UnknownPurpose":    {mfa.LinkProofFor{Purpose: "other", Target: "sso"}, own},
			"ProviderActNotYet": {mfa.LinkProofFor{Purpose: mfa.ForProviderAct, Target: string(w.key("sso"))}, own},
		} {
			t.Run(name, func(*testing.T) { refused(w, id, tc.f, tc.link, ErrNotDerivable) })
		}
		w.off("sso")
		refused(w, id, mfa.LinkProofFor{Purpose: mfa.ForFirstEnrolment, Target: w.u.ID}, own, ErrNotDerivable)
	})
	t.Run("Isolation/TokensRefused", func(t *testing.T) {
		w := member(t)
		id := w.signIn(w.a, challengeFixturePassword)
		token := id
		token.Credential, token.CredentialID = CredentialPAT, "grant"
		f := mfa.LinkProofFor{Purpose: mfa.ForUnlink, Target: "sso"}
		refused(w, token, f, linkID(w.external("sso")), ErrNotDerivable)
		if _, err := w.a.LinkProofs(t.Context(), token, LinkProofAsk{For: f}); !errors.Is(err, ErrNotDerivable) {
			t.Fatalf("a token listed the proofs an account owes: %v", err)
		}
	})
	t.Run("Isolation/RestrictedOnlyFirstEnrolment", func(t *testing.T) {
		// The member's org requires a second factor it does not hold.
		w := member(t)
		requireOfEveryRole(t, &otpFixture{a: w.a, b: w.b, actor: w.administrator(), u: w.u}, mfa.PolicySpec{}, mfa.AAL2)
		*w.now = w.now.Add(time.Minute)
		res, err := w.a.Login(t.Context(), w.u.Email, challengeFixturePassword, "ua", "ip")
		checkRecord(t, err)
		if !res.Restricted {
			t.Fatal("premise: the member's session is full")
		}
		id, err := w.a.signer.Verify(res.AccessToken)
		checkRecord(t, err)
		ctx, own := accountLanding(t.Context()), linkID(w.external("sso"))
		for _, f := range []mfa.LinkProofFor{{Purpose: mfa.ForLinkWrite, Target: "sso2"}, {Purpose: mfa.ForUnlink, Target: "sso"}, {Purpose: mfa.ForSignOutEverywhere, Target: w.u.ID}} {
			if _, err := w.a.BeginLinkProof(ctx, id, LinkProofAsk{For: f}, own); !errors.Is(err, ErrRestricted) {
				t.Fatalf("%s from a restricted session answered %v", f.Purpose, err)
			}
		}
		if _, err := w.a.EndSessionsAndWhatTheyMinted(WithIdentity(ctx, id), w.u.ID, nil); err == nil || errors.Is(err, ErrLinkProofRequired) {
			t.Fatalf("a restricted session's sign-out everywhere, which may take no link, answered %v", err)
		}
		pending, err := w.a.BeginLinkProof(ctx, id, LinkProofAsk{For: mfa.LinkProofFor{Purpose: mfa.ForFirstEnrolment, Target: w.u.ID}}, own)
		checkRecord(t, err)
		checkRecord(t, w.a.FinishLinkProof(ctx, pending, w.verified(w.external("sso"), "hwk")))
		e, err := w.a.BeginTOTP(ctx, id, mfa.TransportPQ)
		checkRecord(t, err)
		_, err = w.a.FinishTOTP(ctx, id, e.ID, e.Ticket, authenticatorCode(t, e.URI, *w.now), mfa.TransportPQ, "ua", "ip")
		checkRecord(t, err)
	})
	t.Run("Listing", func(t *testing.T) {
		w := member(t)
		id := w.signIn(w.a, challengeFixturePassword)
		f := mfa.LinkProofFor{Purpose: mfa.ForFirstEnrolment, Target: w.u.ID}
		check := func(id Identity, f mfa.LinkProofFor, by string) {
			t.Helper()
			owed, err := w.b.LinkProofs(t.Context(), id, LinkProofAsk{For: f})
			checkRecord(t, err)
			want := OwedLinkProof{LinkProofNeed{f.Purpose, f.Target, linkID(w.external("sso")), "sso", LinkProofAsked, false}, by}
			if len(owed) != 1 || owed[0] != want {
				t.Fatalf("listed %+v, want %+v", owed, want)
			}
		}
		check(id, f, "")
		w.proves(w.a, id, f.Purpose, f.Target)
		check(id, f, "receipt")
		opened := w.opensThrough("sso", false, "hwk")
		check(opened, f, "session")
		check(opened, mfa.LinkProofFor{Purpose: mfa.ForUnlink, Target: "sso"}, "")
		if owed, err := w.b.LinkProofs(t.Context(), id, LinkProofAsk{For: mfa.LinkProofFor{Purpose: mfa.ForUnlink, Target: "sso2"}}); err != nil || owed == nil || len(owed) != 0 {
			t.Fatalf("an unlink that owes nothing listed %#v, %v", owed, err)
		}
	})
}

// linkProofResetPath: an account whose links cannot all give their proof
// takes the administrator's reset, whose designated password proves the
// enrolment instead.
func linkProofResetPath(t *testing.T, pods atomicPods) {
	two := func(t *testing.T) *flaggedWorld {
		t.Helper()
		w := newFlaggedWorld(t, pods)
		w.arm()
		w.bind("sso2", "https://other.example")
		w.link("sso")
		w.link("sso2")
		w.flag("sso")
		w.flag("sso2")
		return w
	}
	enrolment := func(w *flaggedWorld) mfa.LinkProofFor {
		return mfa.LinkProofFor{Purpose: mfa.ForFirstEnrolment, Target: w.u.ID}
	}
	for name, open := range map[string]func(*flaggedWorld) Identity{
		"OpenedByP":        func(w *flaggedWorld) Identity { return w.opensThrough("sso", false, "hwk") },
		"OpenedByQ":        func(w *flaggedWorld) Identity { return w.opensThrough("sso2", false, "hwk") },
		"OpenedByPassword": func(w *flaggedWorld) Identity { return w.signIn(w.a, challengeFixturePassword) },
	} {
		t.Run("W705/"+name, func(t *testing.T) {
			w := two(t)
			w.offers([]string{"sso", "sso2"}, nil)
			id := open(w)
			id = w.stepsUp(w.a, id, enrollAction(id))
			if err := w.enrolIn(w.a, id); !errors.Is(err, ErrResetPathRequired) {
				t.Fatalf("answered %v, want ErrResetPathRequired", err)
			}
			w.bind("sso3", "https://third.example")
			id = w.stepsUp(w.a, id, accountAction("sso-link", "sso3"))
			if _, err := w.a.StartLink(t.Context(), id, "sso3"); !errors.Is(err, ErrResetPathRequired) {
				t.Fatalf("a link answered %v, want ErrResetPathRequired", err)
			}
			if name != "OpenedByPassword" {
				return
			}
			w.adminReset()
			reset := w.signIn(w.a, replacementPassword)
			if owed, err := w.a.LinkProofs(t.Context(), reset, LinkProofAsk{For: enrolment(w)}); err != nil || owed == nil || len(owed) != 0 {
				t.Fatalf("a marked account owes %+v, %v", owed, err)
			}
			if _, err := w.a.BeginLinkProof(t.Context(), reset, LinkProofAsk{For: enrolment(w)}, linkID(w.external("sso"))); !errors.Is(err, ErrNotDerivable) {
				t.Fatalf("a marked account started a link proof: %v", err)
			}
			checkRecord(t, w.enrolIn(w.a, reset))
			if p := w.stored(); p.Marked || p.FlagKept != nil {
				t.Fatalf("the enrolment left marked %v, kept %+v", p.Marked, p.FlagKept)
			}
		})
	}
	t.Run("OneUntimedOpensTheSession", func(t *testing.T) {
		w := two(t)
		w.offers([]string{"sso"}, nil)
		id := w.opensThrough("sso", false, "hwk")
		w.owes(w.enrolIn(w.a, w.stepsUp(w.a, id, enrollAction(id))), enrolment(w), "sso2")
		w.proves(w.a, id, mfa.ForFirstEnrolment, w.u.ID)
		checkRecord(t, w.enrolIn(w.a, id))
	})
	t.Run("AMetProofNeedsNoProvider", func(t *testing.T) {
		// The provider that opened the session is no longer offered: its
		// proof stands, and the other link still owes its own.
		w := two(t)
		id := w.opensThrough("sso", true, "hwk")
		w.offers(nil, []string{"sso"})
		w.owes(w.enrolIn(w.a, w.stepsUp(w.a, id, enrollAction(id))), enrolment(w), "sso2")
	})
	by := func(w *flaggedWorld, err error, want LinkProofBy) {
		w.Helper()
		if needs := LinkProofsMissing(err); len(needs) != 1 || needs[0].By != want {
			w.Fatalf("answered %v with %+v, want one need by %q", err, needs, want)
		}
	}
	single := func(t *testing.T) *flaggedWorld {
		t.Helper()
		w, _, _ := flaggedMember(t, pods)
		w.bind("sso2", "https://other.example")
		return w
	}
	t.Run("UntimedAsksForASignIn", func(t *testing.T) {
		w := single(t)
		w.offers([]string{"sso"}, nil)
		id := w.signIn(w.a, challengeFixturePassword)
		by(w, w.enrolIn(w.a, id), LinkProofOpening)
		_, err := w.a.BeginLinkProof(t.Context(), id, LinkProofAsk{For: enrolment(w)}, linkID(w.external("sso")))
		by(w, err, LinkProofOpening)
	})
	t.Run("ProviderNotOffered", func(t *testing.T) {
		w := single(t)
		w.offers(nil, []string{"sso"})
		id := w.signIn(w.a, challengeFixturePassword)
		if err := w.enrolIn(w.a, id); !errors.Is(err, ErrResetPathRequired) {
			t.Fatalf("answered %v, want ErrResetPathRequired", err)
		}
		by(w, owingActs()["Unlink"].run(w, w.a, id), LinkProofNever)
		w.adminReset()
		checkRecord(t, w.enrolIn(w.a, w.signIn(w.a, replacementPassword)))
	})
	t.Run("OffersUnread", func(t *testing.T) {
		w := single(t)
		down := errors.New("the provider rows cannot be read")
		for _, timed := range []bool{true, false} {
			w.a.SetLinkOffers(func(_ context.Context, _ string, age time.Duration) (bool, error) {
				if timed == (age > 0) {
					return false, down
				}
				return false, nil
			})
			if err := w.enrolIn(w.a, w.signIn(w.a, challengeFixturePassword)); !errors.Is(err, down) {
				t.Fatalf("answered %v, want the read's own failure", err)
			}
		}
	})
	t.Run("W232/UnprovenLinkGivesNothing", func(t *testing.T) {
		w := single(t)
		w.editLink("sso", func(c *mfa.Credential) { c.Unproven = true })
		if _, a := w.facts(w.a); !slices.ContainsFunc(a.Credentials, func(c mfa.Credential) bool { return c.Unproven }) {
			t.Fatal("premise: no unproven link")
		}
		if err := w.enrolIn(w.a, w.signIn(w.a, challengeFixturePassword)); !errors.Is(err, ErrResetPathRequired) {
			t.Fatalf("answered %v, want ErrResetPathRequired", err)
		}
	})
}

// TestLinkProofCallback: the ceremony reserves its attempt once, before the
// transaction that judges it, which judges everything again.
func TestLinkProofCallback(t *testing.T)      { linkProofCallback(t, memoryActPods) }
func TestMongoLinkProofCallback(t *testing.T) { linkProofCallback(t, mongoActPods) }

func linkProofCallback(t *testing.T, pods atomicPods) {
	type ceremony struct {
		*flaggedWorld
		id      Identity
		f       mfa.LinkProofFor
		pending oidc.LinkAnswer
	}
	begun := func(t *testing.T) *ceremony {
		t.Helper()
		w, _, _ := flaggedMember(t, pods)
		w.limitAttempts(1)
		c := &ceremony{flaggedWorld: w, id: w.signIn(w.a, challengeFixturePassword), f: mfa.LinkProofFor{Purpose: mfa.ForFirstEnrolment, Target: w.u.ID}}
		var err error
		c.pending, err = w.a.BeginLinkProof(t.Context(), c.id, LinkProofAsk{For: c.f}, linkID(w.external("sso")))
		checkRecord(t, err)
		if p := c.pending; !p.Receipt || p.Provider != "sso" || p.MaximumAge != 15*time.Minute || !p.StartedAt.Equal(*w.now) {
			t.Fatalf("the ceremony asks %+v", p)
		}
		return c
	}
	finish := func(c *ceremony, amr string) error {
		return c.a.FinishLinkProof(c.Context(), c.pending, c.verified(c.external("sso"), amr))
	}
	refused := func(c *ceremony, err, want error) {
		c.Helper()
		if !errors.Is(err, want) {
			c.Fatalf("answered %v, want %v", err, want)
		}
		if n := len(c.receipts(c.id)); n != 0 {
			c.Fatalf("a refused proof left %d receipts", n)
		}
	}
	t.Run("Attempts/RejectedEvidenceKept", func(t *testing.T) {
		c := begun(t)
		refused(c, finish(c, "pwd"), mfa.ErrBadCode)
		refused(c, finish(c, "hwk"), mfa.ErrExpiredChallenge)
		c.owes(c.enrolIn(c.a, c.id), c.f, "sso")
	})
	t.Run("Attempts/AbortedTransactionKept", func(t *testing.T) {
		c := begun(t)
		inner := c.a.records.acts.runner
		injected := errors.New("injected")
		c.a.records.acts.runner = runnerFunc(func(ctx context.Context, fn func(context.Context) error) error {
			return inner.Run(ctx, func(tx context.Context) error {
				if err := fn(tx); err != nil {
					return err
				}
				return injected
			})
		})
		refused(c, finish(c, "hwk"), injected)
		c.a.records.acts.runner = inner
		refused(c, finish(c, "hwk"), mfa.ErrExpiredChallenge)
	})
	t.Run("Attempts/RetryChargesNothing", func(t *testing.T) {
		c := begun(t)
		inner, runs := c.a.records.acts.runner, 0
		c.a.records.acts.runner = runnerFunc(func(ctx context.Context, fn func(context.Context) error) error {
			runs++
			if runs > 1 {
				return inner.Run(ctx, fn)
			}
			return inner.Run(ctx, func(tx context.Context) error {
				if err := fn(tx); err != nil {
					return err
				}
				return credentialtx.ErrConflict
			})
		})
		checkRecord(t, finish(c, "hwk"))
		if runs != 2 {
			t.Fatalf("%d transactions, want two", runs)
		}
		checkRecord(t, c.enrolIn(c.a, c.id))
	})
	for name, tc := range map[string]struct {
		moves func(c *ceremony)
		want  error
	}{
		"Disabled": {func(c *ceremony) {
			disabled := identity.UserStatusDisabled
			_, err := c.b.store.PatchUser(c.Context(), c.u.ID, identity.UserPatch{Status: &disabled})
			checkRecord(c.T, err)
		}, ErrAccountDisabled},
		"TrustRepointed": {func(c *ceremony) {
			from := c.bindings["sso"]
			c.voided(c.rotate("sso", "rotated", c.b))
			c.bindings["sso"] = from
			c.a.SetDeploymentBindings(c.bindings)
			c.b.SetDeploymentBindings(c.bindings)
			c.flag("sso")
		}, mfa.ErrBadCode},
		"LinkMoved":    {func(c *ceremony) { c.editLink("sso", func(l *mfa.Credential) { l.Version++ }) }, mfa.ErrExpiredChallenge},
		"LinkUnproven": {func(c *ceremony) { c.editLink("sso", func(l *mfa.Credential) { l.Unproven = true }) }, mfa.ErrExpiredChallenge},
		"SignedOut": {func(c *ceremony) {
			checkRecord(c.T, c.b.sessions.RecordLineageRevocation(c.Context(), c.u.ID, c.id.SessionLineage, c.now.UTC()))
		}, ErrSessionRevoked},
	} {
		t.Run("RecheckedInTransaction/"+name, func(t *testing.T) {
			c := begun(t)
			ext := c.verified(c.external("sso"), "hwk")
			betweenAdmissionAndWrite(t, c.a, func() { tc.moves(c) })
			refused(c, c.a.FinishLinkProof(t.Context(), c.pending, ext), tc.want)
		})
		if name == "TrustRepointed" {
			continue // only the proof tells
		}
		t.Run("CheckedBeforeTheExchange/"+name, func(t *testing.T) {
			c := begun(t)
			started, err := c.a.CheckLinkProof(t.Context(), c.pending, &c.id)
			checkRecord(t, err)
			if started != (LinkProofStart{c.u.ID, c.f}) {
				t.Fatalf("the ceremony names %+v", started)
			}
			tc.moves(c)
			_, err = c.a.CheckLinkProof(t.Context(), c.pending, nil)
			refused(c, err, tc.want)
		})
	}
	t.Run("CheckedBeforeTheExchange/AnotherSession", func(t *testing.T) {
		c := begun(t)
		other := c.signIn(c.a, challengeFixturePassword)
		_, err := c.a.CheckLinkProof(t.Context(), c.pending, &other)
		refused(c, err, mfa.ErrExpiredChallenge)
	})
	for name, edit := range map[string]func(*oidc.LinkAnswer){
		"Provider":   func(p *oidc.LinkAnswer) { p.Provider = "sso2" },
		"MaximumAge": func(p *oidc.LinkAnswer) { p.MaximumAge = time.Hour },
		"Future":     func(p *oidc.LinkAnswer) { p.StartedAt = p.StartedAt.Add(time.Second) },
		"NoStart":    func(p *oidc.LinkAnswer) { p.StartedAt = time.Time{} },
		"Factor":     func(p *oidc.LinkAnswer) { p.Factor = "other" },
		"Challenge":  func(p *oidc.LinkAnswer) { p.Challenge = "other" },
	} {
		t.Run("PendingMoved/"+name, func(t *testing.T) {
			c := begun(t)
			edit(&c.pending)
			if _, err := c.a.CheckLinkProof(t.Context(), c.pending, nil); err == nil {
				t.Fatal("a pending answer that names another ceremony was admitted")
			}
			if err := finish(c, "hwk"); err == nil || len(c.receipts(c.id)) != 0 {
				t.Fatalf("a pending answer that names another ceremony answered %v", err)
			}
		})
	}
	t.Run("AnotherIdentityAtTheProvider", func(t *testing.T) {
		c := begun(t)
		ext := c.external("sso")
		ext.Subject = "someone-else"
		refused(c, c.a.FinishLinkProof(t.Context(), c.pending, c.verified(ext, "hwk")), mfa.ErrBadCode)
	})
	t.Run("AccessExpired", func(t *testing.T) {
		c := begun(t)
		*c.now = c.id.ExpiresAt
		refused(c, finish(c, "hwk"), mfa.ErrExpiredChallenge)
	})
}

type runnerFunc func(context.Context, func(context.Context) error) error

func (r runnerFunc) Run(ctx context.Context, fn func(context.Context) error) error { return r(ctx, fn) }
