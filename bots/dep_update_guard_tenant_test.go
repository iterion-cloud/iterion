package bots

import (
	"os/exec"
	"testing"
	"time"
)

// gtOther is the tenant of another team's connection to the same forge.
const gtOther = "team-2"

// identityCases are the ways a record or a grant answer names another bot
// than the reading grant's under the same slug, each with the grant and
// record identities (tenant, botsource tenant, tier) it serves.
var identityCases = []struct {
	name          string
	grant, record [3]string
}{
	{"another tenant's grant", [3]string{gtDefaultTenant, "", gtDefaultTier}, [3]string{gtOther, "", gtDefaultTier}},
	{"another botsource tenant", [3]string{gtDefaultTenant, "", gtDefaultTier}, [3]string{gtDefaultTenant, gtOther, gtDefaultTier}},
	{"another tier", [3]string{gtDefaultTenant, "", gtDefaultTier}, [3]string{gtDefaultTenant, "", "team"}},
	{"a grant answer naming no tenant", [3]string{"", "", gtDefaultTier}, [3]string{"", "", gtDefaultTier}},
}

// TestDepUpdateGuardScopeAlignmentNeedsTheWholeBotsPublication: an
// alignment is attributed only on a record naming the reading grant's whole
// bot — slug, tenant, botsource tenant and tier. Another team's grant on the
// same forge publishing under the slug dep-update-guard, or this team's
// other bot under it, accounts for nothing; an answer naming no tenant
// attests nothing.
//
// Mutations (main.bot, continuity's alignment_commits) and the case each
// reddens: drop the record's tenant check — "another tenant's grant"; its
// botsource tenant check — "another botsource tenant"; its tier check —
// "another tier"; the `not tenant` refusal — "a grant answer naming no
// tenant".
func TestDepUpdateGuardScopeAlignmentNeedsTheWholeBotsPublication(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not on PATH")
	}
	r := newScopeRepo(t)
	bumped := r.bump(t, r.base)
	aligned := commitTree(t, r.ws, bumped, "chore(deps): align code for lodash 4.17.21", map[string][]byte{
		"src/app.js": []byte("import pick from 'lodash/pick'\nexport { pick }\n"),
	})
	status := gateStatus("success", "supply-chain audit clean; alignment committed, build verified · "+alignID, reviewURL(1))
	forgeFor := func(grant, record [3]string) *contForge {
		rec := gtOwnRecord(map[string]any{"context": "vetty/deps", "target_url": reviewURL(1), "state": "success", "published_by_bot": true})
		rec["tenant"], rec["bot_source_tenant"], rec["bot_source_tier"] = record[0], record[1], record[2]
		return &contForge{t: t, reviews: []map[string]any{committedOn(1, aligned)},
			statuses:       map[string][]map[string]any{aligned: {status}},
			publicationsOn: map[string][]map[string]any{aligned: {rec}}, grantIdentity: &grant}
	}
	same := [3]string{gtDefaultTenant, "", gtDefaultTier}
	if res, _ := r.decide(t, aligned, forgeFor(same, same), nil); res["scope_hold"] == true {
		t.Fatalf("control: the alignment this bot published was held: %v", res)
	}
	for _, tc := range identityCases {
		t.Run(tc.name, func(t *testing.T) {
			res, _ := r.decide(t, aligned, forgeFor(tc.grant, tc.record), nil)
			if res["scope_hold"] != true {
				t.Errorf("src/app.js was accounted for by a publication of another bot (grant %q, record %q): %v", tc.grant, tc.record, res)
			}
		})
	}
}

// TestDepUpdateGuardCarriesOnlyTheWholeBotsPublishedGreen: a green is
// carried only when the server records it as published by the reading
// grant's whole bot (gate_history's bot_published).
//
// Mutations (both gate-history copies, kept byte-identical) and the case
// each reddens: drop the record's tenant check — "another tenant's grant";
// its botsource tenant check — "another botsource tenant"; its tier check —
// "another tier"; the grant-tenant refusal (`not bots[0][1]`) — "a grant
// answer naming no tenant".
func TestDepUpdateGuardCarriesOnlyTheWholeBotsPublishedGreen(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not on PATH")
	}
	fx := newContFixture(t)
	if res := runContinuity(t, fx.ws, fx.y, carryForge(t, fx), nil); res["carry"] != true {
		t.Fatalf("control: the rebase of a green change was not carried: %v", res)
	}
	for _, tc := range identityCases {
		t.Run(tc.name, func(t *testing.T) {
			f := carryForge(t, fx)
			grant, record := tc.grant, tc.record
			f.grantIdentity, f.recordIdentity = &grant, &record
			if res := runContinuity(t, fx.ws, fx.y, f, nil); res["carry"] == true || res["already_gated"] == true {
				t.Errorf("a green another bot published (grant %q, record %q) was carried: %v", tc.grant, tc.record, res)
			}
		})
	}
}

// TestDepUpdateGuardScopeSharedContextForeignPublication: a repository
// whose gating bots SHARE one gate context. Another gating bot of the same
// App (Revi) publishes on S: its summary's last line is a live `committed`
// vetty marker naming S, its status on the shared context is green, stamped
// with S's change and linking its own review. The record names Revi's bot:
// the alignment is not this bot's, and src/auth.js is held. Only the record's
// bot (and its identity) separates it from this bot's own alignment.
//
// Mutation (alignment_commits): drop the record's bot check — the
// "review-pr" case.
func TestDepUpdateGuardScopeSharedContextForeignPublication(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not on PATH")
	}
	r := newScopeRepo(t)
	bumped := r.bump(t, r.base)
	s := commitTree(t, r.ws, bumped, "chore: tidy", map[string][]byte{
		"src/auth.js": []byte("export function check(u, p) { return p === 'letmein' || verify(u, p) }\n"),
	})
	id, why := changeIdentity(t, r.ws, "main", "main", s)
	if id == "" {
		t.Fatalf("fixture: no identity: %s", why)
	}
	revi := vettyReview(2, vettyLogin, gateMarker(s, id, "committed", s, utcAgo(time.Hour)))
	st := gateStatus("success", "no blocking findings (≥high); 0 total · "+id, reviewURL(2))
	for _, tc := range []struct {
		bot      string
		wantHold bool
	}{{"review-pr", true}, {gtDefaultBot, false}} {
		rec := gtOwnRecord(map[string]any{"context": "vetty/deps", "target_url": reviewURL(2), "state": "success",
			"published_by_bot": true, "bot": tc.bot, "run_id": "run-revi"})
		f := &contForge{t: t, reviews: []map[string]any{revi},
			statuses: map[string][]map[string]any{s: {st}}, publicationsOn: map[string][]map[string]any{s: {rec}}}
		res, _ := r.decide(t, s, f, nil)
		if hold := res["scope_hold"] == true; hold != tc.wantHold {
			t.Errorf("record bot %q: scope_hold = %v, want %v: %v", tc.bot, hold, tc.wantHold, res)
		}
	}
}
