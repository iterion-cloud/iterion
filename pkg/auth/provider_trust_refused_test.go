package auth

import (
	"reflect"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/orgsso"
)

// TestRepointOntoRefusedIssuer: a flagged provider moved onto an issuer
// decision 2 refuses loses its flag as any repoint does, and its accounts
// keep the protection it gave them (ADR-191 §2 Rule 3, §4 decision 2).
func TestRepointOntoRefusedIssuer(t *testing.T)      { repointOntoRefusedIssuer(t, memoryActPods) }
func TestMongoRepointOntoRefusedIssuer(t *testing.T) { repointOntoRefusedIssuer(t, mongoActPods) }

func repointOntoRefusedIssuer(t *testing.T, pods atomicPods) {
	// written checks that voids voids of slug's flag are written.
	written := func(w *flaggedWorld, slug string, voids int64) {
		w.Helper()
		if rec := w.record(slug); rec.Voids != voids || rec.Stood() != (voids == 0) {
			w.Fatalf("premise: %d voids written, standing %v, want %d", rec.Voids, rec.Stood(), voids)
		}
	}
	for name, materialize := range map[string]func(*flaggedWorld){
		"BeforeMaterialization": func(w *flaggedWorld) { written(w, "sso", 0) },
		"AfterMaterialization": func(w *flaggedWorld) {
			w.voided(w.boot("sso", w.a))
			written(w, "sso", 1)
		},
		"BootWriteFails": func(w *flaggedWorld) { w.bootVoidFails("sso", w.a) },
	} {
		t.Run("Deployment/"+name, func(t *testing.T) {
			w, _, _ := flaggedMember(t, pods)
			w.move("sso", googleIssuer, observeClient)
			materialize(w)
			w.keepsMail("after the deployment moved onto Google's issuer")
			w.absorbed("sso", 1, 1)
		})
	}
	for name, materialize := range map[string]func(*flaggedWorld, string){
		"BeforeMaterialization": func(w *flaggedWorld, p string) { written(w, p, 0) },
		"AfterMaterialization": func(w *flaggedWorld, p string) {
			w.voided(w.discover(p, googleIssuer+"/jwks", w.a))
			written(w, p, 1)
		},
	} {
		t.Run("Org/OlderPodRepoint/"+name, func(t *testing.T) {
			w := newFlaggedWorld(t, pods)
			w.arm()
			p := w.orgProvider("p", observeIssuer)
			w.link(p)
			w.flag(p)
			w.oldBinaryRepoints(p, googleIssuer)
			materialize(w, p)
			w.keepsMail("after an older pod moved the provider onto Google's issuer")
			w.absorbed(p, 1, 1)
		})
	}
	t.Run("Org/RowBecomesGitHubGate", func(t *testing.T) {
		// The HTTP edit keeps a row's kind: only a write below it makes an
		// OIDC provider a GitHub team gate, which has no binding.
		w := newFlaggedWorld(t, pods)
		w.arm()
		p := w.orgProvider("p", observeIssuer)
		w.link(p)
		w.flag(p)
		id, _ := orgsso.ParseOIDCSlug(p)
		row, err := w.rows.Get(t.Context(), id)
		checkRecord(t, err)
		row.Kind, row.IssuerURL, row.ClientID = orgsso.KindGitHub, "", ""
		checkRecord(t, w.rows.Update(t.Context(), row))
		w.keepsMail("after the provider's row became a GitHub gate")
		w.absorbed(p, 1, 1)
	})
	t.Run("Org/RowDeleted", func(t *testing.T) {
		w := newFlaggedWorld(t, pods)
		w.arm()
		p := w.orgProvider("p", observeIssuer)
		w.link(p)
		w.flag(p)
		w.deletesProvider(p)
		w.folds(w.a)
		w.absorbed(p, 1, 1)
		w.kept(mfa.ProtectionVoid, linkID(w.external(p)))
		if rows := w.audit.rows; len(rows) != 1 || rows[0].Outcome.Cause != mfa.CauseRowAbsent {
			t.Fatalf("audited %+v, want one void of an absent row", rows)
		}
		w.keepsMail("after the provider's row was deleted")
	})
	t.Run("NotAuthoritative", func(t *testing.T) {
		w, _, _ := flaggedMember(t, pods)
		w.move("sso", googleIssuer, observeClient)
		w.a.offline, w.b.offline = true, true
		w.keepsMail("with a configuration nothing vouches for")
		w.absorbed("sso", 0, 0)
	})
	t.Run("OutsideReadEqualsWriter", func(t *testing.T) {
		w, _, link := flaggedMember(t, pods)
		w.move("sso", googleIssuer, observeClient)
		outside, _ := w.facts(w.a)
		inside, _ := w.folds(w.a)
		after, _ := w.facts(w.b)
		if !reflect.DeepEqual(outside.Provenance, inside.Provenance) || !reflect.DeepEqual(inside.Provenance, after.Provenance) {
			t.Fatalf("read outside a transaction %+v, inside %+v, after it %+v", outside.Provenance, inside.Provenance, after.Provenance)
		}
		w.kept(mfa.ProtectionVoid, linkID(link.ext))
		w.absorbed("sso", 1, 1)
	})
}

// TestSetAnywayFlag: a flag set on an issuer decision 2 refuses never
// stood: it protects no account, live link or gone, and its move ends
// nothing (ADR-191 §4 decision 2).
func TestSetAnywayFlag(t *testing.T)      { setAnywayFlag(t, memoryActPods) }
func TestMongoSetAnywayFlag(t *testing.T) { setAnywayFlag(t, mongoActPods) }

func setAnywayFlag(t *testing.T, pods atomicPods) {
	// anyway is a member linked to an org provider and to a deployment one,
	// both at Google's issuer and flagged there.
	anyway := func(t *testing.T) (w *flaggedWorld, slugs []string) {
		t.Helper()
		w = newFlaggedWorld(t, pods)
		w.arm()
		w.move("sso", googleIssuer, observeClient)
		slugs = []string{"sso", w.orgProvider("p", googleIssuer)}
		for _, slug := range slugs {
			w.link(slug)
			if rec := w.flag(slug); !rec.Enabled || rec.Stood() {
				t.Fatalf("premise: %s flagged %v and standing %v, want it flagged and never standing", slug, rec.Enabled, rec.Stood())
			}
		}
		return w, slugs
	}
	unprotected := func(w *flaggedWorld, after string) {
		w.Helper()
		w.protected(false, after)
		w.resetPath(false, after)
		if _, a := w.facts(w.a); len(a.FlaggedSources()) != 0 {
			w.Fatalf("%s: flagged sources %v", after, a.FlaggedSources())
		}
	}
	enrols := func(w *flaggedWorld, after string) {
		w.Helper()
		if p := w.stored(); p.Sticky || p.FlagKept != nil {
			w.Fatalf("%s: sticky %v, obligation %+v", after, p.Sticky, p.FlagKept)
		}
		if err := w.enrol(w.a, challengeFixturePassword); err != nil {
			w.Fatalf("%s: the member's first enrolment on its password: %v", after, err)
		}
	}
	t.Run("LiveLinkNotProtected", func(t *testing.T) {
		w, _ := anyway(t)
		unprotected(w, "with both flags set anyway")
		enrols(w, "with both flags set anyway")
	})
	// moves takes both providers off Google's issuer.
	moves := func(w *flaggedWorld, slugs []string) {
		w.Helper()
		w.move(slugs[0], observeIssuer, observeClient)
		w.oldBinaryRepoints(slugs[1], observeIssuer)
	}
	t.Run("MovedOffRefusedIssuer/NoProtectionAppears", func(t *testing.T) {
		w, slugs := anyway(t)
		moves(w, slugs)
		unprotected(w, "once both providers moved")
		w.commits(w.a, challengeFixturePassword)
		for _, slug := range slugs {
			w.absorbed(slug, 0, 0)
		}
		enrols(w, "once both providers moved")
	})
	t.Run("MovedOffRefusedIssuer/NotOnAfterMove", func(t *testing.T) {
		w, slugs := anyway(t)
		moves(w, slugs)
		w.boot(slugs[0], w.b)
		w.discover(slugs[1], observeIssuer+"/jwks", w.b)
		for _, slug := range slugs {
			if rec := w.record(slug); rec.Enabled || rec.Binding.Issuer != observeIssuer {
				t.Fatalf("%s at %s, flagged %v: a flag that never stood followed the move", slug, rec.Binding.Issuer, rec.Enabled)
			}
			w.discover(slug, observeIssuer+"/jwks", w.a)
			w.absorbed(slug, 0, 0)
		}
		unprotected(w, "once the moves were observed")
		enrols(w, "once the moves were observed")
	})
	t.Run("GoneLinkNoSource", func(t *testing.T) {
		w, slugs := anyway(t)
		for _, slug := range slugs {
			w.oldBinaryRemoves(slug)
		}
		unprotected(w, "once an older binary removed the links")
		w.commits(w.b, challengeFixturePassword)
		if p := w.stored(); len(p.Links) != 0 || len(p.Removed) != len(slugs) {
			t.Fatalf("premise: %d links and %d removed, want both removals consumed", len(p.Links), len(p.Removed))
		}
		enrols(w, "once an older binary removed the links")
	})
}
