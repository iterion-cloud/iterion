package auth

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/idpbind"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
	"github.com/iterion-cloud/iterion/pkg/auth/orgsso"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
)

// edits is the act of an org admin's PATCH of the provider from before to
// after.
func (w *trustPutWorld) edits(before, after orgsso.OrgSSOProvider) GrantChange {
	return GrantChange{Kind: "update_provider", OrgID: "org-of-corp", OrgOnly: true, Provider: w.slug, BindingFields: []string{"edit"}, Repoint: RepointsProvider(before, after)}
}

// takingWorld is a member that the flag of a provider alone protects, and
// the two accounts that may take it away: the org's owner, and a
// super-admin. Neither holds a link to it.
type takingWorld struct {
	*trustPutWorld
	platform Identity
	link     LinkWrite
}

func newTakingWorld(t *testing.T, pods atomicPods) *takingWorld {
	t.Helper()
	w := &takingWorld{trustPutWorld: newTrustPutWorld(t, pods)}
	w.on()
	w.platform = w.administrator()
	w.u = w.register("member")
	_, w.link = w.trustPutWorld.link(w.slug)
	w.protected(true, "by the flagged link")
	return w
}

func (w *takingWorld) register(name string) identity.User {
	w.Helper()
	res, err := w.b.Register(w.Context(), name+"@example.org", challengeFixturePassword, name, "", "ua", "ip")
	checkRecord(w.T, err)
	return res.User
}

// linksAlso links another account, name, to the provider.
func (w *takingWorld) linksAlso(name string) {
	w.Helper()
	u := w.register(name)
	linkFixture(w.T, w.b, signInForAct(w.T, w.b, u, challengeFixturePassword), oidc.ExternalUser{Provider: w.slug, Subject: name, Email: u.Email})
}

// anchors rewrites, beside every service, the anchors the link of subject to
// the provider rests on.
func (w *takingWorld) anchors(subject string, edit func(mfa.Anchors) mfa.Anchors) {
	w.Helper()
	l, err := w.b.store.GetOIDCLink(w.Context(), w.slug, subject)
	checkRecord(w.T, err)
	l.Provenance.Credential.Anchors = edit(l.Provenance.Credential.Anchors)
	checkRecord(w.T, w.b.store.UpsertOIDCLink(w.Context(), l))
}

func withMail(a mfa.Anchors) mfa.Anchors { return mfa.Union(a, mfa.Anchors{mfa.Mail}) }

func withoutMail(a mfa.Anchors) mfa.Anchors {
	return slices.DeleteFunc(slices.Clone(a), func(anchor string) bool { return anchor == mfa.Mail })
}

// unarm makes both pods read the step-ups, and the trust step after them, as
// not armed yet.
func (w *takingWorld) unarm() {
	never := func() (time.Time, time.Time, bool) { return time.Time{}, time.Time{}, true }
	for _, s := range []*Service{w.a, w.b} {
		s.SetIdPTrustObserver(never)
		s.SetStepUpObserver(never)
	}
}

// sticky sets, beside every service, whether an act kept the member's
// protection.
func (w *takingWorld) sticky(on bool) {
	w.Helper()
	p := w.stored().Clone()
	p.Sticky = on
	_, err := w.b.store.PatchUser(w.Context(), w.u.ID, identity.UserPatch{Provenance: p})
	checkRecord(w.T, err)
}

// enrolled is actor once it holds a factor, freshly proven.
func (w *takingWorld) enrolled(actor Identity) Identity {
	w.Helper()
	next, _, _ := enrollForRemoval(w.T, w.a, actor)
	return next
}

// taints rewrites actor's grant in the org as one another provider gave.
func (w *takingWorld) taints(actor Identity) {
	w.Helper()
	row, err := w.b.store.GetOrgMembership(w.Context(), actor.UserID, "org-of-corp")
	checkRecord(w.T, err)
	checkRecord(w.T, w.b.store.UpsertOrgMembership(withGrantProofs(w.Context(), mfa.Anchors{mfa.ProviderAnchor("org-of-corp", "oidc-other")}), row))
}

// joins gives actor role in the org by a grant provider rests on.
func (w *takingWorld) joins(actor Identity, role identity.OrgRole, provider string) {
	w.Helper()
	row := identity.OrgMembership{UserID: actor.UserID, OrgID: "org-of-corp", Role: role, JoinedAt: w.b.now()}
	checkRecord(w.T, w.b.store.UpsertOrgMembership(withGrantProofs(w.Context(), mfa.Anchors{mfa.ProviderAnchor("org-of-corp", provider)}), row))
}

// takingAct is an act that takes the provider's flag away.
type takingAct struct {
	run func(w *takingWorld, ctx context.Context, s *Service, actor Identity, platform bool) (TrustPutResult, error)
	// after checks what the act leaves of the provider.
	after func(w *takingWorld, before mfa.ProviderTrust)
	cause mfa.TrustCause
}

func (w *takingWorld) takes(ctx context.Context, s *Service, actor Identity, c GrantChange, platform bool, write func(context.Context) (TrustPutResult, error)) (res TrustPutResult, err error) {
	c.PlatformOnly = platform
	_, err = s.GrantMutation(ctx, actor, c, func(tx context.Context) (err error) {
		w.writes++
		res, err = write(tx)
		return err
	})
	return res, err
}

func turnsOff(edit func(*TrustPut)) func(*takingWorld, context.Context, *Service, Identity, bool) (TrustPutResult, error) {
	return func(w *takingWorld, ctx context.Context, s *Service, actor Identity, platform bool) (TrustPutResult, error) {
		p := w.put(edit)
		return w.takes(ctx, s, actor, w.change(p), platform, func(tx context.Context) (TrustPutResult, error) { return s.PutProviderTrust(tx, p) })
	}
}

func orgTakingActs() map[string]takingAct {
	off := func(want [][]string) func(*takingWorld, mfa.ProviderTrust) {
		return func(w *takingWorld, before mfa.ProviderTrust) {
			w.Helper()
			if rec := w.record(w.slug); rec.Enabled || rec.LastDisabled.IsZero() || rec.Epoch != before.Epoch || rec.Voids != before.Voids || !mfa.SameRequiredAMR(rec.RequiredAMR, want) {
				w.Fatalf("the flag-off left %+v over %+v", rec, before)
			}
		}
	}
	return map[string]takingAct{
		"FlagOff": {cause: mfa.TrustCauseFlagOff, run: turnsOff(func(p *TrustPut) { p.Body.Flag = false }), after: off([][]string{{"hwk", "pin"}})},
		"FlagOffAndAMR": {cause: mfa.TrustCauseFlagOff, run: turnsOff(func(p *TrustPut) { p.Body.Flag, p.Body.RequiredAMR = false, [][]string{{"fido"}} }),
			after: off([][]string{{"fido"}})},
		"Repoint": {cause: mfa.TrustCauseRepoint, run: func(w *takingWorld, ctx context.Context, s *Service, actor Identity, platform bool) (TrustPutResult, error) {
			before := w.row()
			row := before
			row.IssuerURL = "https://elsewhere.example"
			return w.takes(ctx, s, actor, w.edits(before, row), platform, func(tx context.Context) (TrustPutResult, error) {
				return s.UpdateOrgProvider(tx, w.rows, "org-of-corp", row)
			})
		}, after: func(w *takingWorld, before mfa.ProviderTrust) {
			w.Helper()
			b, err := oidc.ConfigBinding("https://elsewhere.example", observeClient)
			checkRecord(w.T, err)
			if rec := w.record(w.slug); rec.Enabled || rec.Epoch != before.Epoch+1 || rec.Voids != before.Voids || rec.Binding != b || rec.RequiredAMR != nil || w.row().IssuerURL != "https://elsewhere.example" {
				w.Fatalf("the re-point left %+v over %+v", rec, before)
			}
		}},
		"Delete": {cause: mfa.TrustCauseDelete, run: func(w *takingWorld, ctx context.Context, s *Service, actor Identity, platform bool) (TrustPutResult, error) {
			row := w.row()
			c := GrantChange{Kind: "delete_provider", OrgID: "org-of-corp", OrgOnly: true, Provider: w.slug, BindingFields: []string{row.ID}}
			return w.takes(ctx, s, actor, c, platform, func(tx context.Context) (TrustPutResult, error) {
				return s.DeleteOrgProvider(tx, w.rows, "org-of-corp", row)
			})
		}, after: func(w *takingWorld, before mfa.ProviderTrust) {
			w.Helper()
			if _, err := w.rows.Get(w.Context(), "corp"); !errors.Is(err, orgsso.ErrNotFound) {
				w.Fatalf("the deleted row answers %v", err)
			}
			if rec := w.record(w.slug); rec.Enabled || rec.Epoch != before.Epoch+1 || rec.Voids != before.Voids || rec.LastDisabled.IsZero() || rec.RequiredAMR != nil {
				w.Fatalf("the deletion left %+v over %+v", rec, before)
			}
		}},
	}
}

func (w *takingWorld) row() orgsso.OrgSSOProvider {
	w.Helper()
	row, err := w.rows.Get(w.Context(), "corp")
	checkRecord(w.T, err)
	return row
}

// takenState is what a refused act must leave as it was.
type takenState struct {
	rec     mfa.ProviderTrust
	row     orgsso.OrgSSOProvider
	version int64
	member  *identity.AccountProvenance
}

func (w *takingWorld) taken() takenState {
	w.Helper()
	u, err := w.b.store.GetUser(w.Context(), w.u.ID)
	checkRecord(w.T, err)
	return takenState{w.record(w.slug), w.row(), u.ProtectionVersion, u.Provenance}
}

// refusesTaking checks that act answers want and writes nothing.
func (w *takingWorld) refusesTaking(act takingAct, actor Identity, platform bool, want error) error {
	w.Helper()
	before := w.taken()
	_, err := act.run(w, policyRequest(w.T, w.a, actor), w.a, actor, platform)
	if superAdmin := want == ErrLeavesUnprotected || want == ErrWideningTaintedGrant; !errors.Is(err, want) || StepUpNeedsSuperAdmin(err) != superAdmin || superAdmin && StepUpCategory(err) != mfa.SignInConfig {
		w.Fatalf("answered %v, want %v", err, want)
	}
	if after := w.taken(); !reflect.DeepEqual(after, before) {
		w.Fatalf("a refused act left\n%+v\nover\n%+v", after, before)
	}
	w.protected(true, "after a refused act")
	return err
}

// does runs act, and checks what it leaves of the provider and that it
// reported and moved the member's protection once.
func (w *takingWorld) does(act takingAct, actor Identity, platform bool) {
	w.Helper()
	before := w.taken()
	res, err := act.run(w, policyRequest(w.T, w.a, actor), w.a, actor, platform)
	checkRecord(w.T, err)
	act.after(w, before.rec)
	if rec := w.record(w.slug); res.Before.Revision != before.rec.Revision || res.After.Revision != rec.Revision || !res.Before.Enabled || res.After.Enabled {
		w.Fatalf("the act answered %+v, the record is %+v", res, rec)
	}
	if log := w.changes(w.slug, before.rec.ChangeSeq); log[len(log)-1].Cause != act.cause {
		w.Fatalf("the act is logged as %+v", log[len(log)-1])
	}
	u, err := w.b.store.GetUser(w.Context(), w.u.ID)
	checkRecord(w.T, err)
	if u.ProtectionVersion != before.version+1 {
		w.Fatalf("the member's protection version went from %d to %d", before.version, u.ProtectionVersion)
	}
}

func TestProviderTaking(t *testing.T) {
	providerTakingActs(t, memoryActPods, slices.Sorted(maps.Keys(orgTakingActs()))...)
}

// Every act makes the store the same writes: one of them stands for all.
func TestMongoProviderTaking(t *testing.T) { providerTakingActs(t, mongoActPods, "Delete") }

// providerTakingActs: an act that takes a provider's flag away is judged on
// its proofs, on the actor's grant and on what else protects each account
// linked to the provider (ADR-191 §3, §2 Rule 3).
func providerTakingActs(t *testing.T, pods atomicPods, names ...string) {
	acts := orgTakingActs()
	for _, name := range names {
		act := acts[name]
		t.Run(name+"/W265/PasswordAlone", func(t *testing.T) {
			w := newTakingWorld(t, pods)
			w.refusesTaking(act, w.owner, false, ErrStepUp)
		})
		t.Run(name+"/W265/EnrolledOwner", func(t *testing.T) {
			w := newTakingWorld(t, pods)
			w.refusesTaking(act, w.enrolled(w.owner), false, ErrLeavesUnprotected)
		})
		t.Run(name+"/SuperAdminEndsIt", func(t *testing.T) {
			w := newTakingWorld(t, pods)
			w.does(act, w.enrolled(w.platform), true)
			w.protected(false, "once a super-admin took its only source")
			if p := w.stored(); p.Sticky || p.FlagKept != nil || p.ProtectionEndedSeq < w.record(w.slug).ChangeSeq || w.reported("mfa.protection_ended") != 1 || w.reported("mfa.protection_kept") != 0 {
				t.Fatalf("stored %+v, %d ends reported", p, w.reported("mfa.protection_ended"))
			}
			w.resetPath(false, "once ended")
		})
		t.Run(name+"/W89/TaintedGrant", func(t *testing.T) {
			// The owner's own grant came through a provider: its act passes,
			// and keeps what it takes.
			w := newTakingWorld(t, pods)
			owner := w.enrolled(w.owner)
			w.taints(owner)
			if name == "FlagOffAndAMR" {
				w.refusesTaking(act, owner, false, ErrWideningTaintedGrant)
				return
			}
			w.does(act, owner, false)
			w.kept(mfa.ProtectionProviderAct)
			if n := w.reported("mfa.protection_kept"); n != 1 {
				t.Fatalf("%d protections reported kept", n)
			}
			w.keepsMail("after a tainted act")
		})
		// The platform's authority shows no grant. A super-admin's own in the
		// org still taints its act, and one that administers the org by the
		// provider itself never changes that provider.
		for _, g := range []struct {
			name     string
			role     identity.OrgRole
			provider string
		}{{"MemberThroughIt", identity.OrgRoleMember, "oidc-org-corp"}, {"AdminThroughAnother", identity.OrgRoleAdmin, "oidc-other"}, {"AdminThroughIt", identity.OrgRoleAdmin, "oidc-org-corp"}} {
			t.Run(name+"/W89/SuperAdmin"+g.name, func(t *testing.T) {
				w := newTakingWorld(t, pods)
				if w.slug != "oidc-org-corp" {
					t.Fatalf("the provider's slug is %s", w.slug)
				}
				w.joins(w.platform, g.role, g.provider)
				actor := w.enrolled(w.platform)
				switch {
				case name == "FlagOffAndAMR":
					w.refusesTaking(act, actor, true, ErrWideningTaintedGrant)
				case g.name == "AdminThroughIt":
					w.refusesTaking(act, actor, true, ErrAdminThroughProvider)
				default:
					w.does(act, actor, true)
					w.kept(mfa.ProtectionProviderAct)
					if kept, ended := w.reported("mfa.protection_kept"), w.reported("mfa.protection_ended"); kept != 1 || ended != 0 {
						t.Fatalf("%d protections reported kept, %d ended", kept, ended)
					}
				}
			})
		}
		// A provider nobody signs in through still has its flag (§6).
		t.Run(name+"/DisabledProvider", func(t *testing.T) {
			w := newTakingWorld(t, pods)
			w.oldBinaryRow("corp", func(r *orgsso.OrgSSOProvider) { r.Enabled = false })
			w.protected(true, "by a disabled provider's flag")
			w.does(act, w.enrolled(w.platform), true)
			w.protected(false, "once a super-admin took its only source")
		})
		t.Run(name+"/W110/Unarmed", func(t *testing.T) {
			// Before the step-ups are armed an owner's token acts, on no
			// proof: the act keeps what it takes.
			w := newTakingWorld(t, pods)
			w.unarm()
			token := w.token(w.owner)
			if name == "FlagOffAndAMR" {
				w.refusesTaking(act, token, false, ErrIdPTrustNotArmed)
				return
			}
			w.does(act, token, false)
			w.arm()
			w.kept(mfa.ProtectionProviderAct)
			w.keepsMail("after a token's act")
		})
		t.Run(name+"/AnotherSourceStays", func(t *testing.T) {
			// The member enrolled: the act needs the owner's factor, and ends
			// nothing.
			w := newTakingWorld(t, pods)
			id := w.signIn(w.a, challengeFixturePassword)
			w.proves(w.a, id, mfa.ForFirstEnrolment, id.UserID)
			checkRecord(t, w.enrolIn(w.a, id))
			w.refusesTaking(act, w.owner, false, ErrStepUp)
			w.does(act, w.enrolled(w.owner), false)
			w.protected(true, "by its factor")
			if p := w.stored(); p.Sticky || p.FlagKept != nil || w.reported("mfa.protection_ended") != 0 {
				t.Fatalf("stored %+v", p)
			}
		})
	}
	for _, tainted := range []bool{false, true} {
		t.Run(fmt.Sprintf("W256/RepointedToGoogle/Tainted=%v", tainted), func(t *testing.T) {
			// Google's flag never stands for the second factor: the re-point
			// takes the flag on its own proofs, and is no void.
			w := newTakingWorld(t, pods)
			actor, before := w.enrolled(w.platform), w.record(w.slug)
			if tainted {
				actor = w.enrolled(w.owner)
				w.taints(actor)
			}
			from := w.row()
			row := from
			row.IssuerURL = googleIssuer
			_, err := w.takes(policyRequest(t, w.a, actor), w.a, actor, w.edits(from, row), !tainted, func(tx context.Context) (TrustPutResult, error) {
				return w.a.UpdateOrgProvider(tx, w.rows, "org-of-corp", row)
			})
			checkRecord(t, err)
			if rec := w.record(w.slug); rec.Enabled || rec.Voids != before.Voids {
				t.Fatalf("left %+v", rec)
			}
			w.protected(tainted, "after the re-point")
		})
	}
	t.Run("LinkedByMailAlone", func(t *testing.T) {
		// A link the mailbox could have written protects nobody: the owner's
		// password is enough to take the flag away.
		w := newTakingWorld(t, pods)
		w.anchors(w.link.ext.Subject, withMail)
		w.protected(false, "by a link that carries mail")
		w.does(acts["FlagOff"], w.owner, false)
	})
	t.Run("AlreadyKept", func(t *testing.T) {
		// An earlier act kept the member's protection: it stands without the
		// flag, and an org admin may take the flag away.
		w := newTakingWorld(t, pods)
		w.sticky(true)
		w.does(acts["FlagOff"], w.enrolled(w.owner), false)
		w.protected(true, "by what an earlier act kept")
		if !w.stored().Sticky || w.reported("mfa.protection_ended") != 0 {
			t.Fatalf("stored %+v", w.stored())
		}
	})
	t.Run("GitHubGate", func(t *testing.T) {
		// A GitHub team gate keeps no trust record: its deletion reads none.
		w := newTakingWorld(t, pods)
		b := w.a.records.backfill
		b.configure()
		w.a.records.backfill.Evidence = noTrustEvidence{b.Evidence}
		row := orgsso.OrgSSOProvider{ID: "gate", TenantID: "team-of-corp", Kind: orgsso.KindGitHub, Enabled: true}
		checkRecord(t, w.rows.Create(t.Context(), row))
		c := GrantChange{Kind: "delete_provider", OrgID: "org-of-corp", OrgOnly: true, Provider: "github", BindingFields: []string{row.ID}}
		if taking, err := w.a.judgeGrantTaking(t.Context(), c); err != nil || taking != nil {
			t.Fatalf("judged %+v, %v", taking, err)
		}
		checkRecord(t, w.a.records.acts.runner.Run(t.Context(), func(tx context.Context) error {
			res, err := w.a.DeleteOrgProvider(tx, w.rows, "org-of-corp", row)
			if err == nil && !reflect.DeepEqual(res, TrustPutResult{}) {
				t.Errorf("deleting a gate answered %+v", res)
			}
			return err
		}))
	})
	t.Run("NotAProvider", func(t *testing.T) {
		w := newTakingWorld(t, pods)
		if taking, err := w.a.judgeTaking(t.Context(), "corp", mfa.ProviderTrust{Key: "corp", Enabled: true}); !errors.Is(err, ErrNotDerivable) || taking != nil {
			t.Fatalf("judged %+v, %v", taking, err)
		}
	})
	t.Run("SharedConnectors", func(t *testing.T) {
		// Google's and GitHub's sign-ups share no write.
		w := newFlaggedWorld(t, pods)
		w.arm()
		for _, slug := range []string{"google", "github", "sso"} {
			linkFixture(t, w.a, w.signIn(w.a, challengeFixturePassword), oidc.ExternalUser{Provider: slug, Subject: "one", Email: w.u.Email})
			if rec := w.record(slug); !rec.Exists() || (rec.LinkSeq == 0) != (slug != "sso") {
				t.Fatalf("a link to %s left %+v", slug, rec)
			}
		}
	})
	t.Run("NobodyLinked", func(t *testing.T) {
		w := newTrustPutWorld(t, pods)
		w.on()
		if res := w.commit(w.put(func(p *TrustPut) { p.Body.Flag = false })); res.After.Enabled || w.record(w.slug).Enabled {
			t.Fatalf("wrote %+v", res)
		}
	})
	for _, name := range []string{"Delete", "Repoint"} {
		t.Run("NotFlagged/"+name, func(t *testing.T) {
			// Nothing is taken: the record stays as it stood, but for the
			// sequence an act that turns the flag on compares.
			w := &takingWorld{trustPutWorld: newTrustPutWorld(t, pods)}
			w.trustPutWorld.link(w.slug)
			want := w.record(w.slug)
			want.LinkSeq++
			res, err := acts[name].run(w, policyRequest(t, w.a, w.owner), w.a, w.owner, false)
			checkRecord(t, err)
			if got := w.record(w.slug); !reflect.DeepEqual(got, want) || !reflect.DeepEqual(res, TrustPutResult{}) {
				t.Fatalf("the act answered %+v and left %+v, want %+v", res, got, want)
			}
			if row, err := w.rows.Get(t.Context(), "corp"); (name == "Delete") != errors.Is(err, orgsso.ErrNotFound) || name == "Repoint" && row.IssuerURL != "https://elsewhere.example" {
				t.Fatalf("the row is %+v, %v", row, err)
			}
		})
	}
	// A configuration no binding is built on, which an older binary or the
	// environment wrote under the flag, never keeps the flag on.
	t.Run("Unbindable", func(t *testing.T) {
		w := newTakingWorld(t, pods)
		w.oldBinaryRow("corp", unbindable)
		before := w.record(w.slug)
		off, err := w.a.PrepareTrustPut(t.Context(), w.key(w.slug), TrustBody{IfRevision: before.Revision, RequiredAMR: before.RequiredAMR, Family: before.Family}, noDiscovery)
		checkRecord(t, err)
		w.does(takingAct{run: turnsOff(func(p *TrustPut) { *p = off }), after: func(w *takingWorld, before mfa.ProviderTrust) {
			w.Helper()
			if rec := w.record(w.slug); rec.Enabled || rec.Binding != before.Binding || rec.Epoch != before.Epoch || rec.Voids != before.Voids {
				w.Fatalf("the flag-off left %+v over %+v", rec, before)
			}
		}, cause: mfa.TrustCauseFlagOff}, w.enrolled(w.platform), true)
		// The configuration that moved had ended what the flag counted for:
		// like any void, that keeps the protection (§2, Rule 3).
		w.protected(true, "after a flag that no longer counted went off")
		w.resetPath(true, "after a flag that no longer counted went off")
	})
	t.Run("UnbindableStaysOff", func(t *testing.T) {
		w := newTakingWorld(t, pods)
		w.oldBinaryRow("corp", unbindable)
		rec := w.record(w.slug)
		on, err := w.a.PrepareTrustPut(t.Context(), w.key(w.slug), TrustBody{Flag: true, IfRevision: rec.Revision, RequiredAMR: rec.RequiredAMR, Family: rec.Family}, noDiscovery)
		checkRecord(t, err)
		if _, err := w.takes(policyRequest(t, w.a, w.owner), w.a, w.enrolled(w.owner), w.change(on), false, func(tx context.Context) (TrustPutResult, error) { return w.a.PutProviderTrust(tx, on) }); !errors.Is(err, ErrFlagNeedsDiscovery) {
			t.Fatalf("restating the flag answered %v", err)
		}
	})
	t.Run("ErasedLinked", func(t *testing.T) {
		// An erased account whose link is still there is nobody's to judge.
		w := newTakingWorld(t, pods)
		gone := w.register("gone")
		_, err := w.b.EraseUser(WithTarget(policyRequest(t, w.b, w.platform), gone), gone.ID, EraseOptions{})
		checkRecord(t, err)
		checkRecord(t, w.b.store.UpsertOIDCLink(t.Context(), identity.OIDCLink{Provider: w.slug, ProviderUserID: "gone", UserID: gone.ID, CreatedAt: w.b.now()}))
		w.does(acts["FlagOff"], w.enrolled(w.platform), true)
	})
	t.Run("Unjudged", func(t *testing.T) {
		// A write that reaches the record of a flag that stands outside an
		// act that judged its accounts is refused, and undoes its act.
		w := newTakingWorld(t, pods)
		before, row := w.taken(), w.row()
		moved := row
		moved.ClientID = "rotated"
		forgotten := w.edits(row, moved)
		forgotten.Repoint = false
		other := w.key("sso")
		otherRevision := w.flag("sso").Revision
		// Read here: the memory store's transaction holds its lock.
		off, fence := w.put(func(p *TrustPut) { p.Body.Flag = false }), actTrustFence{Key: w.key(w.slug), Revision: before.rec.Revision}
		for name, write := range map[string]func(tx context.Context) error{
			"Update": func(tx context.Context) error {
				_, err := w.a.UpdateOrgProvider(tx, w.rows, "org-of-corp", moved)
				return err
			},
			"Delete": func(tx context.Context) error {
				_, err := w.a.DeleteOrgProvider(tx, w.rows, "org-of-corp", row)
				return err
			},
			"FencedAlone": func(tx context.Context) error {
				tx, err := w.a.fenceActTrust(tx, fence)
				if err != nil {
					return err
				}
				_, err = w.a.DeleteOrgProvider(tx, w.rows, "org-of-corp", row)
				return err
			},
			"FlagOffFencedAlone": func(tx context.Context) error {
				tx, err := w.a.fenceActTrust(tx, *off.fence(nil))
				if err != nil {
					return err
				}
				_, err = w.a.PutProviderTrust(tx, off)
				return err
			},
			"FencedForAnother": func(tx context.Context) error {
				tx, err := w.a.fenceActTrust(tx, actTrustFence{Key: other, Revision: otherRevision})
				if err != nil {
					return err
				}
				_, err = w.a.DeleteOrgProvider(context.WithValue(tx, sourcesTakenKey{}, w.key(w.slug)), w.rows, "org-of-corp", row)
				return err
			},
			"AnotherProviderJudged": func(tx context.Context) error {
				tx, err := w.a.fenceActTrust(tx, fence)
				if err != nil {
					return err
				}
				_, err = w.a.DeleteOrgProvider(context.WithValue(tx, sourcesTakenKey{}, mfa.DeploymentKey("sso")), w.rows, "org-of-corp", row)
				return err
			},
		} {
			if err := w.a.records.acts.runner.Run(t.Context(), write); !errors.Is(err, errTakingUnjudged) {
				t.Fatalf("%s: %v", name, err)
			}
		}
		_, err := w.a.GrantMutation(policyRequest(t, w.a, w.owner), w.owner, forgotten, func(tx context.Context) error {
			_, err := w.a.UpdateOrgProvider(tx, w.rows, "org-of-corp", moved)
			return err
		})
		if !errors.Is(err, errTakingUnjudged) || !reflect.DeepEqual(w.taken(), before) {
			t.Fatalf("an edit that did not say it re-points answered %v and left %+v", err, w.taken())
		}
	})
	t.Run("Store", func(t *testing.T) { linkedAccountsStore(t, pods) })
	t.Run("Fence", func(t *testing.T) { providerTakingFence(t, pods, names) })
	t.Run("Own", func(t *testing.T) { providerTakingOwn(t, pods, names) })
	t.Run("Void", func(t *testing.T) { providerTakingVoid(t, pods, names) })
	t.Run("Deployment", func(t *testing.T) { deploymentTaking(t, pods) })
}

// linkedAccountsStore: what both identity stores answer an act that judges a
// provider's accounts.
func linkedAccountsStore(t *testing.T, pods atomicPods) {
	w := newFlaggedWorld(t, pods)
	store, runner := w.a.store, w.a.records.acts.runner
	write := func(c identity.CredentialWrite) (u identity.User, err error) {
		t.Helper()
		err = runner.Run(t.Context(), func(tx context.Context) error {
			var err error
			u, err = store.WriteCredential(tx, w.u.ID, c)
			return err
		})
		return u, err
	}
	read := func() identity.User {
		t.Helper()
		u, err := store.GetUser(t.Context(), w.u.ID)
		checkRecord(t, err)
		return u
	}
	before := read()
	protection, version := before.ProtectionVersion, before.CredentialVersion
	if u, err := write(identity.CredentialWrite{Protection: true, IfProtection: &protection, IfVersion: &version}); err != nil || u.ProtectionVersion != protection+1 {
		t.Fatalf("a write at the version read answered %d, %v", u.ProtectionVersion, err)
	}
	stale := version - 1
	for name, tc := range map[string]struct {
		write identity.CredentialWrite
		want  error
	}{
		"Moved":            {identity.CredentialWrite{Protection: true, IfProtection: &protection}, identity.ErrProtectionMoved},
		"MovedAtItsAct":    {identity.CredentialWrite{Protection: true, IfProtection: &protection, IfVersion: &version}, identity.ErrProtectionMoved},
		"BothMoved":        {identity.CredentialWrite{Protection: true, IfProtection: &protection, IfVersion: &stale}, ErrCredentialConflict},
		"CredentialMoved":  {identity.CredentialWrite{Protection: true, IfVersion: &stale}, ErrCredentialConflict},
		"MovedNoIncrement": {identity.CredentialWrite{IfProtection: &protection}, identity.ErrProtectionMoved},
	} {
		if _, err := write(tc.write); !errors.Is(err, tc.want) {
			t.Fatalf("%s: %v, want %v", name, err, tc.want)
		}
	}
	if u := read(); u.ProtectionVersion != protection+1 || u.Touch != before.Touch+1 {
		t.Fatalf("a refused write left the account at %d", u.ProtectionVersion)
	}
	for _, l := range []identity.OIDCLink{
		{Provider: "corp", ProviderUserID: "1", UserID: "zoe"}, {Provider: "corp", ProviderUserID: "2", UserID: "ada"},
		{Provider: "corp", ProviderUserID: "3", UserID: "zoe"}, {Provider: "corporate", ProviderUserID: "1", UserID: "eve"},
	} {
		checkRecord(t, store.UpsertOIDCLink(t.Context(), l))
	}
	for provider, want := range map[string][]string{"corp": {"ada", "zoe"}, "corporate": {"eve"}, "cor": nil} {
		if got, err := store.ListLinkedAccounts(t.Context(), provider); err != nil || !slices.Equal(got, want) {
			t.Fatalf("accounts linked to %s: %v, %v", provider, got, err)
		}
	}
}

// TestMongoFirstLinkDuringTheTaking: a member links for the first time once
// the act's transaction read the record's link sequence. Its write of that
// sequence conflicts with the act's, whose next attempt is refused.
func TestMongoFirstLinkDuringTheTaking(t *testing.T) {
	w := newTakingWorld(t, mongoActPods)
	actor := w.enrolled(w.platform)
	p := w.put(func(p *TrustPut) { p.Body.Flag = false })
	c := w.change(p)
	c.PlatformOnly = true
	late := sync.OnceFunc(func() { w.linksAlso("late") })
	attempts := 0
	_, err := w.a.GrantMutation(policyRequest(t, w.a, actor), actor, c, func(tx context.Context) error {
		attempts++
		late()
		_, err := w.a.PutProviderTrust(tx, p)
		return err
	})
	if !errors.Is(err, ErrProviderChanged) || attempts != 1 || !w.record(w.slug).Stood() {
		t.Fatalf("answered %v after %d writes", err, attempts)
	}
	w.protected(true, "after a refused act")
}

// TestMongoRowWriteDuringTheFlagOn: the provider's row is re-pointed or
// deleted once the act that turns its flag on read it. The act writes the
// record alone and the other the row: both write the record's link sequence,
// so the flag never stands on a configuration already gone.
func TestMongoRowWriteDuringTheFlagOn(t *testing.T) {
	for _, name := range []string{"Repoint", "Delete"} {
		t.Run(name, func(t *testing.T) {
			w := &takingWorld{trustPutWorld: newTrustPutWorld(t, mongoActPods)}
			w.trustPutWorld.link(w.slug)
			other := w.administrator()
			p := w.put(flagOn)
			meanwhile := sync.OnceFunc(func() {
				_, err := orgTakingActs()[name].run(w, policyRequest(t, w.b, other), w.b, other, true)
				checkRecord(t, err)
			})
			_, err := w.a.GrantMutation(policyRequest(t, w.a, w.owner), w.owner, w.change(p), func(tx context.Context) error {
				meanwhile()
				_, err := w.a.PutProviderTrust(tx, p)
				return err
			})
			if err == nil || w.record(w.slug).Stood() {
				t.Fatalf("answered %v, the record is %+v", err, w.record(w.slug))
			}
		})
	}
}

// betweenAdmissionAndWrite runs move once pod a admitted its next act, before
// the act's transaction. move may act on both pods.
func (w *flaggedWorld) betweenAdmissionAndWrite(move func()) {
	acts := w.a.records.acts
	runner := acts.runner
	acts.runner = &countingRunner{Runner: runner, before: sync.OnceFunc(func() { acts.runner = runner; move() })}
}

// opensNone checks that act opens no transaction on pod a.
func (w *flaggedWorld) opensNone(act func()) {
	w.Helper()
	acts := w.a.records.acts
	runner := acts.runner
	counting := &countingRunner{Runner: runner}
	acts.runner = counting
	act()
	acts.runner = runner
	if n := counting.runs.Load(); n != 0 {
		w.Fatalf("a refused act opened %d transactions", n)
	}
}

type deadlineRunner struct {
	credentialtx.Runner
	deadline time.Time
}

func (r *deadlineRunner) Run(ctx context.Context, fn func(context.Context) error) error {
	r.deadline, _ = ctx.Deadline()
	return r.Runner.Run(ctx, fn)
}

// deadlineGrows checks that act, which judges one linked account on pod a,
// has that account's share of time beside its own.
func (w *flaggedWorld) deadlineGrows(act func()) {
	w.Helper()
	acts := w.a.records.acts
	runner, timeout := acts.runner, acts.timeout
	seen := &deadlineRunner{Runner: runner}
	acts.runner, acts.timeout = seen, time.Minute
	start := time.Now()
	act()
	acts.runner, acts.timeout = runner, timeout
	if got := seen.deadline.Sub(start); got < time.Minute+takingAccountBudget {
		w.Fatalf("the act has %s", got)
	}
}

// providerTakingFence: whatever moved since the act read the accounts
// refuses it for good, with nothing written.
func providerTakingFence(t *testing.T, pods atomicPods, names []string) {
	acts := orgTakingActs()
	for name, move := range map[string]func(w *takingWorld){
		// Linked for the first time: its only source of protection is the one
		// the act takes, and the act read no such account.
		"FirstLink": func(w *takingWorld) { w.linksAlso("late") },
		"MemberUnlinks": func(w *takingWorld) {
			id := w.signIn(w.b, challengeFixturePassword)
			w.proves(w.b, id, mfa.ForUnlink, w.slug)
			checkRecord(w.T, w.b.UnlinkExternal(WithIdentity(w.Context(), id), w.u.ID, w.slug, w.external(w.slug).Subject))
			w.trustPutWorld.link(w.slug)
		},
		// Narrowed by a sign-in, the link becomes a source: its account's
		// version stays where it was.
		"MailLinkNarrowed": func(w *takingWorld) { w.anchors("mailed", withoutMail) },
		"RecordMoved": func(w *takingWorld) {
			w.write(w.slug, mfa.TrustCauseFamily, func(r *mfa.ProviderTrust) { r.Family = mfa.FamilyOkta })
		},
	} {
		for _, act := range names {
			t.Run(name+"/"+act, func(t *testing.T) {
				w := newTakingWorld(t, pods)
				if name == "MailLinkNarrowed" {
					w.linksAlso("mailed")
					w.anchors("mailed", withMail)
				}
				actor := w.enrolled(w.platform)
				w.betweenAdmissionAndWrite(func() { move(w) })
				before, row := w.writes, w.row()
				_, err := acts[act].run(w, policyRequest(t, w.a, actor), w.a, actor, true)
				if !errors.Is(err, ErrProviderChanged) || w.writes != before {
					t.Fatalf("answered %v after %d writes", err, w.writes-before)
				}
				if rec := w.record(w.slug); !rec.Stood() || !reflect.DeepEqual(w.row(), row) {
					t.Fatalf("a refused act left %+v", rec)
				}
				w.protected(true, "after a refused act")
			})
		}
	}
	t.Run("MemberErased", func(t *testing.T) {
		w := newTakingWorld(t, pods)
		actor := w.enrolled(w.platform)
		w.betweenAdmissionAndWrite(func() {
			now, err := w.b.store.GetUser(t.Context(), w.u.ID)
			checkRecord(t, err)
			_, err = w.b.EraseUser(WithTarget(policyRequest(t, w.b, actor), now), now.ID, EraseOptions{})
			checkRecord(t, err)
		})
		if _, err := acts["FlagOff"].run(w, policyRequest(t, w.a, actor), w.a, actor, true); !errors.Is(err, ErrProviderChanged) || !w.record(w.slug).Stood() {
			t.Fatalf("answered %v", err)
		}
	})
	t.Run("VersionMovedAlone", func(t *testing.T) {
		// Its sources moved and came back as they were: the act still read
		// another version of them (ADR-191 §3).
		w := newTakingWorld(t, pods)
		actor := w.enrolled(w.platform)
		w.betweenAdmissionAndWrite(func() {
			checkRecord(t, w.b.records.acts.runner.Run(t.Context(), func(tx context.Context) error {
				_, err := w.b.store.WriteCredential(tx, w.u.ID, identity.CredentialWrite{Protection: true})
				return err
			}))
		})
		if _, err := acts["Delete"].run(w, policyRequest(t, w.a, actor), w.a, actor, true); !errors.Is(err, ErrProviderChanged) || !w.record(w.slug).Stood() {
			t.Fatalf("answered %v", err)
		}
	})
	t.Run("ArmedSince", func(t *testing.T) {
		// Admitted before this pod read the step-ups armed, on proofs that
		// count for none: such an act keeps what it takes. Armed since, the
		// same proofs would end it.
		w := newTakingWorld(t, pods)
		owner := w.enrolled(w.owner)
		w.unarm()
		w.betweenAdmissionAndWrite(func() { w.arm() })
		if _, err := acts["Delete"].run(w, policyRequest(t, w.a, owner), w.a, owner, false); !errors.Is(err, ErrLeavesUnprotected) || !w.record(w.slug).Stood() {
			t.Fatalf("answered %v", err)
		}
	})
	t.Run("WideningIgnoresALinkSince", func(t *testing.T) {
		// Only an act that takes the flag away judges the linked accounts:
		// sign-ups never refuse another change of the trust.
		w := newTakingWorld(t, pods)
		p := w.put(func(p *TrustPut) { p.Body.RequiredAMR = [][]string{{"fido"}} })
		w.betweenAdmissionAndWrite(func() { w.linksAlso("late") })
		if res := w.commit(p); !res.After.Stood() || w.record(w.slug).Revision != p.Prev.Revision+1 {
			t.Fatalf("wrote %+v", res)
		}
	})
	t.Run("RefusedBeforeItsTransaction", func(t *testing.T) {
		w := newTakingWorld(t, pods)
		owner := w.enrolled(w.owner)
		w.opensNone(func() { w.refusesTaking(acts["FlagOff"], owner, false, ErrLeavesUnprotected) })
	})
	t.Run("SourceGainedSince", func(t *testing.T) {
		// Admitted on a password as nobody rested on the flag; a link of a
		// member an earlier act protects became one of its sources since.
		w := newTakingWorld(t, pods)
		w.anchors(w.link.ext.Subject, withMail)
		w.sticky(true)
		w.betweenAdmissionAndWrite(func() { w.anchors(w.link.ext.Subject, withoutMail) })
		if _, err := acts["FlagOff"].run(w, policyRequest(t, w.a, w.owner), w.a, w.owner, false); !errors.Is(err, ErrProviderChanged) || !w.record(w.slug).Stood() {
			t.Fatalf("answered %v", err)
		}
	})
	t.Run("Deadline", func(t *testing.T) {
		w := newTakingWorld(t, pods)
		actor := w.enrolled(w.platform)
		w.deadlineGrows(func() {
			_, err := acts["Delete"].run(w, policyRequest(t, w.a, actor), w.a, actor, true)
			checkRecord(t, err)
		})
	})
	t.Run("StickyClearedSince", func(t *testing.T) {
		// Kept by an earlier act beside the flag, the member's protection
		// was no act's to end; its own step-up cleared what was kept.
		w := newTakingWorld(t, pods)
		w.sticky(true)
		owner := w.enrolled(w.owner)
		w.betweenAdmissionAndWrite(func() { w.sticky(false) })
		if _, err := acts["FlagOff"].run(w, policyRequest(t, w.a, owner), w.a, owner, false); !errors.Is(err, ErrProviderChanged) || !w.record(w.slug).Stood() {
			t.Fatalf("answered %v", err)
		}
	})
	t.Run("W287/TwoProviders", func(t *testing.T) {
		// Two acts that each leave the member to the other's flag: the
		// second to write is refused.
		w := newTakingWorld(t, pods)
		w.arm()
		w.flag("sso")
		w.trustPutWorld.link("sso")
		owner, admin := w.enrolled(w.owner), w.enrolled(w.platform)
		w.betweenAdmissionAndWrite(func() {
			d := &deploymentPutWorld{flaggedWorld: w.flaggedWorld}
			_, err := d.submit(policyRequest(t, w.b, admin), w.b, admin, d.put(func(p *TrustPut) { p.Body.Flag = false }))
			checkRecord(t, err)
		})
		if _, err := acts["FlagOff"].run(w, policyRequest(t, w.a, owner), w.a, owner, false); !errors.Is(err, ErrProviderChanged) {
			t.Fatalf("answered %v", err)
		}
		w.protected(true, "by the flag that stays")
		w.refusesTaking(acts["FlagOff"], owner, false, ErrLeavesUnprotected)
	})
	t.Run("TwinCommitsInBetween", func(t *testing.T) {
		w := newTakingWorld(t, pods)
		actor := w.enrolled(w.platform)
		ctx := policyRequest(t, w.a, actor)
		p := w.put(func(p *TrustPut) { p.Body.Flag = false })
		run := func(s *Service) (bool, error) {
			c := w.change(p)
			c.PlatformOnly = true
			return s.GrantMutation(ctx, actor, c, func(tx context.Context) error { w.writes++; _, err := s.PutProviderTrust(tx, p); return err })
		}
		w.writes = 0
		w.betweenAdmissionAndWrite(func() { _, err := run(w.b); checkRecord(t, err) })
		if replayed, err := run(w.a); err != nil || !replayed || w.writes != 1 {
			t.Fatalf("replayed %v after %d writes: %v", replayed, w.writes, err)
		}
		if replayed, err := run(w.a); err != nil || !replayed || w.writes != 1 {
			t.Fatalf("a repeated act replayed %v after %d writes: %v", replayed, w.writes, err)
		}
		c := w.change(p)
		c.PlatformOnly = true
		if done, err := w.b.GrantReplay(ctx, actor, c); err != nil || !done {
			t.Fatalf("the act's receipt answers %v, %v", done, err)
		}
		if done, err := w.b.GrantReplay(t.Context(), actor, c); err != nil || done {
			t.Fatalf("a request that names no act answers %v, %v", done, err)
		}
		signOutEverywhere(t, w.b, actor)
		if done, err := w.b.GrantReplay(ctx, actor, c); err == nil || done {
			t.Fatalf("a revoked session reads the receipt: %v, %v", done, err)
		}
	})
}

// providerTakingOwn: an act that takes the actor's own only source owes that
// link's fresh proof beside its step-up, whatever the actor's authority.
func providerTakingOwn(t *testing.T, pods atomicPods, names []string) {
	acts := orgTakingActs()
	// own is a world whose org owner the flag alone protects.
	own := func(t *testing.T) *takingWorld {
		t.Helper()
		w := &takingWorld{trustPutWorld: newTrustPutWorld(t, pods)}
		w.on()
		w.trustPutWorld.link(w.slug)
		w.owner = w.signIn(w.a, challengeFixturePassword)
		return w
	}
	for _, name := range names {
		act := acts[name]
		t.Run("W253/"+name, func(t *testing.T) {
			w := own(t)
			f := mfa.LinkProofFor{Purpose: mfa.ForProviderAct, Target: string(w.key(w.slug))}
			w.opensNone(func() { w.refusesTaking(act, w.owner, false, ErrLinkProofRequired) })
			w.owes(w.refusesTaking(act, w.owner, false, ErrLinkProofRequired), f, w.slug)
			w.proves(w.a, w.owner, f.Purpose, f.Target)
			w.does(act, w.owner, false)
			w.protected(false, "once its owner took the flag away on its own proof")
			if n := len(w.receipts(w.owner)); n != 0 {
				t.Fatalf("%d receipts outlive the act they served", n)
			}
		})
	}
	t.Run("W253/SessionProof", func(t *testing.T) {
		w := own(t)
		id := w.opensThrough(w.slug, true, "hwk")
		w.refusesTaking(acts["FlagOff"], id, false, ErrStepUp)
		action := mfa.Action{Operation: kindProviderTrust, Target: w.slug, Scope: mfa.ScopeForOrg("org-of-corp"), Category: mfa.SignInConfig, Grant: mfa.ManageOrg}
		action.ExcludeProvider(w.key(w.slug))
		w.does(acts["FlagOff"], w.stepsUp(w.a, id, action), false)
		w.protected(false, "once taken on the session's own proof")
	})
	t.Run("ProofOfAnotherProvider", func(t *testing.T) {
		w := own(t)
		w.flag("sso")
		id := w.signIn(w.a, challengeFixturePassword)
		w.proves(w.a, id, mfa.ForLinkWrite, "sso")
		linkFixture(t, w.a, id, w.external("sso"))
		owed, err := w.a.LinkProofs(t.Context(), id, LinkProofAsk{For: mfa.LinkProofFor{Purpose: mfa.ForProviderAct, Target: string(w.key(w.slug))}})
		if err != nil || len(owed) != 1 || owed[0].Provider != w.slug || owed[0].AsPlatform {
			t.Fatalf("owed %+v, %v", owed, err)
		}
	})
	t.Run("GoneAtTheWrite", func(t *testing.T) {
		w := own(t)
		w.proves(w.a, w.owner, mfa.ForProviderAct, string(w.key(w.slug)))
		w.betweenAdmissionAndWrite(func() { w.loses(w.owner) })
		w.refusesTaking(acts["Delete"], w.owner, false, ErrLinkProofRequired)
	})
	t.Run("AsPlatform", func(t *testing.T) {
		// A super-admin its own link to the provider alone protects, on the
		// platform's authority: the proof is asked at the platform's age.
		w := newTakingWorld(t, pods)
		checkRecord(t, w.b.store.DeleteOIDCLink(t.Context(), w.slug, w.link.ext.Subject))
		var err error
		w.u, err = w.b.store.GetUser(t.Context(), w.platform.UserID)
		checkRecord(t, err)
		w.trustPutWorld.link(w.slug)
		id := w.signIn(w.a, challengeFixturePassword)
		f := mfa.LinkProofFor{Purpose: mfa.ForProviderAct, Target: string(w.key(w.slug))}
		missing := LinkProofsMissing(w.refusesTaking(acts["FlagOff"], id, true, ErrLinkProofRequired))
		if len(missing) != 1 || !missing[0].AsPlatform || missing[0].Purpose != f.Purpose || missing[0].Target != f.Target {
			t.Fatalf("missing %+v", missing)
		}
		pending, err := w.a.BeginLinkProof(t.Context(), id, LinkProofAsk{For: f, AsPlatform: missing[0].AsPlatform}, missing[0].LinkID)
		checkRecord(t, err)
		if pending.MaximumAge != 10*time.Minute {
			t.Fatalf("the provider is asked for a sign-in no older than %s", pending.MaximumAge)
		}
		checkRecord(t, w.a.FinishLinkProof(t.Context(), pending, w.verified(w.external(w.slug), "hwk")))
		w.does(acts["FlagOff"], id, true)
	})
	t.Run("Asks", func(t *testing.T) {
		w := own(t)
		key := string(w.key(w.slug))
		member := w.register("outsider")
		outsider := signInForAct(t, w.a, member, challengeFixturePassword)
		for name, tc := range map[string]struct {
			id  Identity
			ask LinkProofAsk
		}{
			"NotAProvider":          {w.owner, LinkProofAsk{For: mfa.LinkProofFor{Purpose: mfa.ForProviderAct, Target: w.slug}}},
			"NoTarget":              {w.owner, LinkProofAsk{For: mfa.LinkProofFor{Purpose: mfa.ForUnlink}}},
			"NotAnAdmin":            {outsider, LinkProofAsk{For: mfa.LinkProofFor{Purpose: mfa.ForProviderAct, Target: key}}},
			"NotASuperAdmin":        {w.owner, LinkProofAsk{For: mfa.LinkProofFor{Purpose: mfa.ForProviderAct, Target: key}, AsPlatform: true}},
			"DeploymentNotAnAdmin":  {w.owner, LinkProofAsk{For: mfa.LinkProofFor{Purpose: mfa.ForProviderAct, Target: string(mfa.DeploymentKey("sso"))}}},
			"DeploymentAsPlatform":  {w.administrator(), LinkProofAsk{For: mfa.LinkProofFor{Purpose: mfa.ForProviderAct, Target: string(mfa.DeploymentKey("sso"))}, AsPlatform: true}},
			"AnotherActAsPlatform":  {w.administrator(), LinkProofAsk{For: mfa.LinkProofFor{Purpose: mfa.ForUnlink, Target: "sso"}, AsPlatform: true}},
			"FirstEnrolmentAsAdmin": {w.administrator(), LinkProofAsk{For: mfa.LinkProofFor{Purpose: mfa.ForFirstEnrolment, Target: w.admin.UserID}, AsPlatform: true}},
		} {
			if owed, err := w.a.LinkProofs(t.Context(), tc.id, tc.ask); !errors.Is(err, ErrNotDerivable) || owed != nil {
				t.Fatalf("%s answered %+v, %v", name, owed, err)
			}
		}
	})
}

// providerTakingVoid: a void the act's transaction finds is committed and
// judged as one before the act, which then takes nothing.
func providerTakingVoid(t *testing.T, pods atomicPods, names []string) {
	acts := orgTakingActs()
	for _, name := range names {
		t.Run("Pending/"+name, func(t *testing.T) {
			w := newTakingWorld(t, pods)
			actor := w.enrolled(w.platform)
			w.oldBinaryEdits(w.slug, func(r *orgsso.OrgSSOProvider) { r.ClientID = "rotated" })
			before := w.record(w.slug)
			_, err := acts[name].run(w, policyRequest(t, w.a, actor), w.a, actor, true)
			checkRecord(t, err)
			if rec := w.record(w.slug); rec.Stood() || rec.Voids != before.Voids+1 {
				t.Fatalf("left %+v over %+v", rec, before)
			}
			w.folds(w.b)
			w.kept(mfa.ProtectionVoid, linkID(w.link.ext))
			w.keepsMail("over a void")
		})
	}
	t.Run("NoDiscovery", func(t *testing.T) {
		// The provider moved and no longer answers: whoever turns its flag
		// off repeats the settings the page shows, and changes none.
		w := newTakingWorld(t, pods)
		actor := w.enrolled(w.platform)
		w.oldBinaryEdits(w.slug, func(r *orgsso.OrgSSOProvider) { r.ClientID = "rotated" })
		before := w.record(w.slug)
		off, err := w.a.PrepareTrustPut(t.Context(), w.key(w.slug), TrustBody{IfRevision: before.Revision, RequiredAMR: before.RequiredAMR, Family: before.Family}, noDiscovery)
		checkRecord(t, err)
		res, err := turnsOff(func(p *TrustPut) { *p = off })(w, policyRequest(t, w.a, actor), w.a, actor, true)
		checkRecord(t, err)
		log := w.changes(w.slug, before.ChangeSeq)
		if rec := w.record(w.slug); !res.Voided || rec.Stood() || rec.Voids != before.Voids+1 || rec.RequiredAMR != nil || len(log) != 1 || log[0].Cause != mfa.TrustCauseVoid {
			t.Fatalf("answered %+v, left %+v, logged %+v", res, rec, log)
		}
		w.folds(w.b)
		w.kept(mfa.ProtectionVoid, linkID(w.link.ext))
	})
	t.Run("JWKSOnlyTheActObserved", func(t *testing.T) {
		// The provider moved its keys and nobody signed in since: the act
		// that turns the flag off is the first to see it.
		w := newTakingWorld(t, pods)
		actor, before := w.enrolled(w.platform), w.record(w.slug)
		off := turnsOff(func(p *TrustPut) {
			p.Body.Flag = false
			p.Live.Binding.JWKS = idpbind.Canonical("https://corp.example/moved")
		})
		_, err := off(w, policyRequest(t, w.a, actor), w.a, actor, true)
		checkRecord(t, err)
		if rec := w.record(w.slug); rec.Stood() || rec.Voids != before.Voids+1 || rec.Binding.JWKS != "https://corp.example/moved" {
			t.Fatalf("left %+v over %+v", rec, before)
		}
		w.folds(w.b)
		w.kept(mfa.ProtectionVoid, linkID(w.link.ext))
		w.keepsMail("over a void its act committed")
	})
	t.Run("W87/OrgPurged", func(t *testing.T) {
		// The purge of a deleted org removes its provider's row and writes no
		// trust record: the member's link stays, and stays protected.
		w := newTakingWorld(t, pods)
		checkRecord(t, w.rows.Delete(t.Context(), "corp"))
		w.protected(true, "once its org is purged")
		w.keepsMail("over the purge")
		w.folds(w.b)
		w.kept(mfa.ProtectionVoid, linkID(w.link.ext))
	})
	t.Run("UnknownWriter", func(t *testing.T) {
		// The flag of a writer this pod does not trust protects nobody and
		// is no void it may commit: taking it away keeps what it gave.
		w := newTakingWorld(t, pods)
		actor := w.enrolled(w.platform)
		w.unknownWriter().Store(true)
		p := w.put(func(p *TrustPut) { p.Body.Flag = false })
		c := w.change(p)
		c.PlatformOnly = true
		_, err := w.a.GrantMutation(policyRequest(t, w.a, actor), actor, c, func(tx context.Context) error { _, err := w.a.PutProviderTrust(tx, p); return err })
		checkRecord(t, err)
		if rec := w.record(w.slug); rec.Stood() {
			t.Fatalf("left %+v", rec)
		}
		w.protected(true, "once the flag it stood on is off")
	})
}

// deploymentTaking: the flag of a deployment's own provider goes under the
// platform's authority alone, which ends the protections it takes.
func deploymentTaking(t *testing.T, pods atomicPods) {
	world := func(t *testing.T) *deploymentPutWorld {
		t.Helper()
		w := newDeploymentPutWorld(t, pods)
		_, err := w.submit(policyRequest(t, w.a, w.actor), w.a, w.actor, w.put(flagOn))
		checkRecord(t, err)
		w.link("sso")
		w.protected(true, "by the flagged link")
		return w
	}
	off := func(p *TrustPut) { p.Body.Flag = false }
	t.Run("PasswordAlone", func(t *testing.T) {
		w := world(t)
		w.refuses(w.actor, w.put(off), ErrStepUp)
	})
	t.Run("W278/Enrolled", func(t *testing.T) {
		w := world(t)
		actor, _, _ := enrollForRemoval(t, w.a, w.actor)
		w.deadlineGrows(func() {
			_, err := w.submit(policyRequest(t, w.a, actor), w.a, actor, w.put(off))
			checkRecord(t, err)
		})
		w.protected(false, "once a super-admin turned its only flag off")
		if p := w.stored(); p.ProtectionEndedSeq < w.record("sso").ChangeSeq || w.reported("mfa.protection_ended") != 1 {
			t.Fatalf("stored %+v", p)
		}
	})
	t.Run("FirstLinkSince", func(t *testing.T) {
		w := world(t)
		actor, _, _ := enrollForRemoval(t, w.a, w.actor)
		linksAlso := func(name string) func() {
			return func() {
				res, err := w.b.Register(t.Context(), name+"@example.org", challengeFixturePassword, name, "", "ua", "ip")
				checkRecord(t, err)
				linkFixture(t, w.b, signInForAct(t, w.b, res.User, challengeFixturePassword), oidc.ExternalUser{Provider: "sso", Subject: name, Email: res.User.Email})
			}
		}
		p := w.put(off)
		w.betweenAdmissionAndWrite(linksAlso("late"))
		w.refuses(actor, p, ErrProviderChanged)
		// A change that takes no flag away reads no linked account.
		p = w.put(func(p *TrustPut) { p.Body.RequiredAMR = [][]string{{"fido"}} })
		w.betweenAdmissionAndWrite(linksAlso("later"))
		_, err := w.submit(policyRequest(t, w.a, actor), w.a, actor, p)
		checkRecord(t, err)
	})
	t.Run("Own", func(t *testing.T) {
		w := newDeploymentPutWorld(t, pods)
		_, err := w.submit(policyRequest(t, w.a, w.actor), w.a, w.actor, w.put(flagOn))
		checkRecord(t, err)
		w.u, err = w.b.store.GetUser(t.Context(), w.actor.UserID)
		checkRecord(t, err)
		w.link("sso")
		id := w.signIn(w.a, challengeFixturePassword)
		w.opensNone(func() { w.refuses(id, w.put(off), ErrLinkProofRequired) })
		f := mfa.LinkProofFor{Purpose: mfa.ForProviderAct, Target: string(mfa.DeploymentKey("sso"))}
		w.proves(w.a, id, f.Purpose, f.Target)
		_, err = w.submit(policyRequest(t, w.a, id), w.a, id, w.put(off))
		checkRecord(t, err)
		w.protected(false, "once its owner took it away")
	})
}

// TestTakingDeadline: the deadline of an act grows with the accounts it
// judges and writes.
func TestTakingDeadline(t *testing.T) {
	acts := &CredentialActs{timeout: 3 * time.Second}
	if acts.forTaking(nil) != acts || acts.forTaking(&providerTaking{}) != acts {
		t.Fatal("an act that judges nobody has another deadline")
	}
	many := &providerTaking{accounts: make([]linkedAccount, 100)}
	if got := acts.forTaking(many).timeout; got != 3*time.Second+100*takingAccountBudget || acts.timeout != 3*time.Second {
		t.Fatalf("deadline %s", got)
	}
	if got := (&CredentialActs{}).forTaking(many).timeout; got != DefaultActTimeout+100*takingAccountBudget {
		t.Fatalf("deadline %s over the default", got)
	}
}

func TestRepointsProvider(t *testing.T) {
	row := orgsso.OrgSSOProvider{Kind: orgsso.KindOIDC, IssuerURL: "https://idp.example", ClientID: "client"}
	for name, tc := range map[string]struct {
		before func(*orgsso.OrgSSOProvider)
		after  func(*orgsso.OrgSSOProvider)
		want   bool
	}{
		"Same":              {},
		"Renamed":           {after: func(r *orgsso.OrgSSOProvider) { r.DisplayName, r.Enabled = "Renamed", true }},
		"TrailingSlash":     {after: func(r *orgsso.OrgSSOProvider) { r.IssuerURL += "/" }},
		"Issuer":            {after: func(r *orgsso.OrgSSOProvider) { r.IssuerURL = "https://other.example" }, want: true},
		"Client":            {after: func(r *orgsso.OrgSSOProvider) { r.ClientID = "rotated" }, want: true},
		"FromUnbindable":    {before: func(r *orgsso.OrgSSOProvider) { r.IssuerURL = "https://éxample.com" }, want: true},
		"ClientUnbindable":  {before: unbindable, after: func(r *orgsso.OrgSSOProvider) { unbindable(r); r.ClientID = "rotated" }, want: true},
		"SameUnbindable":    {before: unbindable, after: unbindable},
		"ToUnbindable":      {after: unbindable, want: true},
		"GitHubGateHasNone": {after: func(r *orgsso.OrgSSOProvider) { r.Kind, r.ClientID = orgsso.KindGitHub, "" }},
	} {
		before, after := row, row
		if tc.before != nil {
			tc.before(&before)
		}
		if tc.after != nil {
			tc.after(&after)
		}
		if got := RepointsProvider(before, after); got != tc.want {
			t.Errorf("%s: %v, want %v", name, got, tc.want)
		}
	}
}

func unbindable(r *orgsso.OrgSSOProvider) { r.IssuerURL = "https://éxample.com" }

func noDiscovery(context.Context) (oidc.Observation, error) {
	return oidc.Observation{}, errors.New("no discovery")
}
