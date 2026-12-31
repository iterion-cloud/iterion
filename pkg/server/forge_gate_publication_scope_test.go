package server

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/forge"
)

// A decision a newer one displaced, released afterwards (its post refused
// for good once the newer one claimed), never posted: it is no publication,
// and once the newer one is released too, the check stands for nothing — not
// for the released decision under it. Both stores.
//
// Mutations and the assertion each reddens: release abandons the head mark
// only (memory or Valkey store) — "reported as a publication" on that store;
// gatePublicationsFor walks abandoned marks — "reported as a publication" on
// both.
func TestGatePublications_AReleasedDisplacedClaimIsNoPublication(t *testing.T) {
	_, rdb := newTestRedis(t)
	stores := map[string]gateDecisionStore{
		"memory": newMemoryGateDecisionStore(nil),
		"valkey": newValkeyGateDecisionStore(rdb),
	}
	at := time.Now().UTC().Truncate(time.Millisecond)
	for _, name := range []string{"memory", "valkey"} {
		store := stores[name]
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			s := &Server{gateDecisions: store}
			conn := forge.Connection{Provider: forge.ProviderGitHub, ForgeBaseURL: "https://api.github.com"}
			key := gateDecisionKey(conn, "o/r", authorityHeadX, "vetty/deps")
			pub := func(run string) *gatePublisherRecord {
				return &gatePublisherRecord{Bot: "dep-update-guard", RunID: run, Tenant: "team1"}
			}
			d := gateDecision{ID: "D", At: at}
			n := gateDecision{ID: "N", At: at.Add(time.Millisecond)}
			if ok, err := store.claim(ctx, key, gateMark{Decision: d, Status: gateMarkStatus{State: "success", TargetURL: "https://x/r/D"}, Publisher: pub("run-d")}, gateDecisionTTL); err != nil || !ok {
				t.Fatalf("claim D: %v %v", ok, err)
			}
			if ok, err := store.claim(ctx, key, gateMark{Decision: n, Status: gateMarkStatus{State: "failure", TargetURL: "https://x/r/N"}, Publisher: pub("run-n")}, gateDecisionTTL); err != nil || !ok {
				t.Fatalf("claim N: %v %v", ok, err)
			}
			if err := store.release(ctx, key, d); err != nil {
				t.Fatal(err)
			}
			got, err := s.gatePublicationsFor(ctx, conn, "o/r", authorityHeadX, "team1", []forge.GateStatus{
				{Context: "vetty/deps", TargetURL: "https://x/r/D"}, {Context: "vetty/deps", TargetURL: "https://x/r/N"},
			})
			if err != nil {
				t.Fatal(err)
			}
			want := []gatePublisherView{{Context: "vetty/deps", TargetURL: "https://x/r/N", Bot: "dep-update-guard", RunID: "run-n", Tenant: "team1", State: "failure", PublishedByBot: true}}
			if !slices.Equal(got, want) {
				t.Fatalf("%s: the released (never posted) decision D is reported as a publication: %+v, want %+v", name, got, want)
			}
			if err := store.release(ctx, key, n); err != nil {
				t.Fatal(err)
			}
			if m, found, err := store.newest(ctx, key); err != nil || found {
				t.Fatalf("%s: with D and N both released the check stands for %+v (found %v, err %v), want nothing", name, m.Decision, found, err)
			}
		})
	}
}

// deferredMark reads the verdict-order mark of the deferred world's check.
func deferredMark(t *testing.T, w deferredWorld) (gateMark, bool) {
	t.Helper()
	conn, err := w.s.forgeConnections.Get(context.Background(), "team1", "conn1")
	if err != nil {
		t.Fatal(err)
	}
	m, found, err := w.s.gateDecisions.newest(context.Background(), gateDecisionKey(conn, "o/r", "deadbeef", "iterion/review"))
	if err != nil {
		t.Fatal(err)
	}
	return m, found
}

// spendDeferral books the grant's deferral at its last attempt and runs the
// pass that gives it up.
func spendDeferral(t *testing.T, w deferredWorld) {
	t.Helper()
	if ok, err := w.s.forgePublishTokens.update("tok-gate", func(g *ForgePublishGrant) { g.Deferred.Attempts = gateDeferMaxAttempts }); err != nil || !ok {
		t.Fatal(ok, err)
	}
	*w.now = w.now.Add(2 * time.Hour)
	if err := w.s.reconcileGateForRun(context.Background(), terminalEvent(w.runID)); err != nil {
		t.Fatal(err)
	}
	if g := mustGrant(t, w.s, "tok-gate"); g.Deferred != nil {
		t.Fatalf("control: the deferral outlived its attempts: %+v", g.Deferred)
	}
}

// A deferred verdict whose attempts run out will neither post nor wait: the
// claim its post took is released, and the check no longer stands for it.
//
// Mutations and the assertion each reddens: the deferral does not record the
// mark its post claimed (deferGateVerdict, MarkKey) — "still stands for";
// the give-up releases nothing (replayGateDeferral) — "still stands for".
func TestADeferredVerdictGivenUpReleasesItsClaim(t *testing.T) {
	w := newDeferredWorld(t)
	w.gc.setErr = rateLimited(w.now.Add(30 * time.Minute).Truncate(time.Second))
	w.publish(t, greenPinned)
	finishRun(t, w.s, w.runID)
	if _, found := deferredMark(t, w); !found {
		t.Fatal("control: the rate-limited post claimed nothing")
	}
	spendDeferral(t, w)
	if m, found := deferredMark(t, w); found {
		t.Fatalf("the check still stands for a verdict given up: %+v", m)
	}
}

// A deferral whose FIRST post never reached the claim (the forge refused the
// head read) and whose replay did claim, then was limited again, carries the
// replay's claim: given up, it releases it.
//
// Mutation and the assertion it reddens: the replay's limited answer does not
// record the claim on the deferral (replayGateDeferral, rearmed.MarkKey) —
// "still stands for".
func TestADeferralRecordsTheClaimItsReplayTook(t *testing.T) {
	w := newDeferredWorld(t)
	reset := w.now.Add(30 * time.Minute).Truncate(time.Second)
	w.gc.getErr = rateLimited(reset)
	w.publish(t, greenPinned)
	finishRun(t, w.s, w.runID)
	if g := mustGrant(t, w.s, "tok-gate"); g.Deferred == nil || g.Deferred.MarkKey != "" {
		t.Fatalf("control: want a deferral with no claim, got %+v", g.Deferred)
	}
	w.gc.getErr = nil
	w.gc.setErr = rateLimited(reset.Add(time.Hour))
	*w.now = reset.Add(time.Minute)
	if err := w.s.reconcileGateForRun(context.Background(), terminalEvent(w.runID)); err != nil {
		t.Fatal(err)
	}
	if _, found := deferredMark(t, w); !found {
		t.Fatal("control: the replay claimed nothing")
	}
	spendDeferral(t, w)
	if m, found := deferredMark(t, w); found {
		t.Fatalf("the check still stands for a verdict given up after its replay claimed: %+v", m)
	}
}

// A replay refused for good after an earlier post claimed — the head moved —
// releases that claim.
//
// Mutation and the assertion it reddens: the refused replay releases nothing
// (replayGateDeferral's last exit) — "still stands for".
func TestARefusedReplayReleasesTheEarlierClaim(t *testing.T) {
	w := newDeferredWorld(t)
	reset := w.now.Add(30 * time.Minute).Truncate(time.Second)
	w.gc.setErr = rateLimited(reset)
	w.publish(t, greenPinned)
	finishRun(t, w.s, w.runID)
	if _, found := deferredMark(t, w); !found {
		t.Fatal("control: the rate-limited post claimed nothing")
	}
	w.gc.setErr = nil
	w.gc.headSHA = "0ther5ha"
	*w.now = reset.Add(time.Minute)
	if err := w.s.reconcileGateForRun(context.Background(), terminalEvent(w.runID)); err != nil {
		t.Fatal(err)
	}
	if g := mustGrant(t, w.s, "tok-gate"); g.Deferred != nil {
		t.Fatalf("control: the refused deferral was kept: %+v", g.Deferred)
	}
	if m, found := deferredMark(t, w); found {
		t.Fatalf("the check still stands for a replay refused for good: %+v", m)
	}
}

// A replay a newer verdict supersedes releases the claim its first post took:
// under the newer one, it is no publication, and once the newer one is
// released the check stands for nothing.
//
// Mutation and the assertion it reddens: the superseded replay releases
// nothing (replayGateDeferral's superseded exit) — "still stands for".
func TestASupersededReplayReleasesTheEarlierClaim(t *testing.T) {
	w := newDeferredWorld(t)
	reset := w.now.Add(30 * time.Minute).Truncate(time.Second)
	w.gc.setErr = rateLimited(reset)
	w.publish(t, greenPinned)
	finishRun(t, w.s, w.runID)
	conn, err := w.s.forgeConnections.Get(context.Background(), "team1", "conn1")
	if err != nil {
		t.Fatal(err)
	}
	key := gateDecisionKey(conn, "o/r", "deadbeef", "iterion/review")
	newer := gateDecisionAt(w.now.Add(time.Minute))
	if ok, err := w.s.gateDecisions.claim(context.Background(), key, gateMark{Decision: newer, Status: gateMarkStatus{State: "failure"}}, gateDecisionTTL); err != nil || !ok {
		t.Fatalf("claim the newer verdict: %v %v", ok, err)
	}
	w.gc.setErr = nil
	*w.now = reset.Add(time.Minute)
	if err := w.s.reconcileGateForRun(context.Background(), terminalEvent(w.runID)); err != nil {
		t.Fatal(err)
	}
	if g := mustGrant(t, w.s, "tok-gate"); g.Deferred != nil {
		t.Fatalf("control: the superseded deferral was kept: %+v", g.Deferred)
	}
	if err := w.s.gateDecisions.release(context.Background(), key, newer); err != nil {
		t.Fatal(err)
	}
	if m, found := deferredMark(t, w); found {
		t.Fatalf("the check still stands for a superseded replay: %+v", m)
	}
}

// Two deferrals on one grant: the one a newer decision replaces, and the
// older one refused its place, both let go of the check they claimed.
//
// Mutations and the case each reddens (deferGateVerdict): the replaced
// deferral's claim is not released — "replaced"; the refused one's is not —
// "refused".
func TestADeferralThatWillNotWaitReleasesItsClaim(t *testing.T) {
	ctx := context.Background()
	gate := &publishReviewGate{Enabled: true, Context: "iterion/review", AuditedSHA: "deadbeef"}
	claimOn := func(t *testing.T, w deferredWorld, key string, d gateDecision) *gateOutcome {
		t.Helper()
		if ok, err := w.s.gateDecisions.claim(ctx, key, gateMark{Decision: d, Status: gateMarkStatus{State: "success"}}, gateDecisionTTL); err != nil || !ok {
			t.Fatalf("claim %s: %v %v", d.ID, ok, err)
		}
		return &gateOutcome{requested: true, rateLimited: true, resetAt: w.now.Add(time.Hour), errText: "limited", markKey: key}
	}
	t.Run("replaced", func(t *testing.T) {
		w := newDeferredWorld(t)
		older, newer := gateDecisionAt(w.now.Add(-2*time.Second)), gateDecisionAt(w.now.Add(-time.Second))
		w.s.deferGateVerdict(ctx, "tok-gate", "o/r", 42, gate, "", older, claimOn(t, w, "k1", older))
		w.s.deferGateVerdict(ctx, "tok-gate", "o/r", 42, gate, "", newer, claimOn(t, w, "k2", newer))
		if g := mustGrant(t, w.s, "tok-gate"); g.Deferred == nil || g.Deferred.Decision.ID != newer.ID {
			t.Fatalf("control: the grant keeps %+v, want the newer decision", g.Deferred)
		}
		if m, found, err := w.s.gateDecisions.newest(ctx, "k1"); err != nil || found {
			t.Fatalf("the replaced deferral's check still stands for it: %+v (found %v, err %v)", m.Decision, found, err)
		}
	})
	t.Run("refused", func(t *testing.T) {
		w := newDeferredWorld(t)
		older, newer := gateDecisionAt(w.now.Add(-2*time.Second)), gateDecisionAt(w.now.Add(-time.Second))
		w.s.deferGateVerdict(ctx, "tok-gate", "o/r", 42, gate, "", newer, claimOn(t, w, "k2", newer))
		w.s.deferGateVerdict(ctx, "tok-gate", "o/r", 42, gate, "", older, claimOn(t, w, "k1", older))
		if g := mustGrant(t, w.s, "tok-gate"); g.Deferred == nil || g.Deferred.Decision.ID != newer.ID {
			t.Fatalf("control: the grant keeps %+v, want the newer decision", g.Deferred)
		}
		if m, found, err := w.s.gateDecisions.newest(ctx, "k1"); err != nil || found {
			t.Fatalf("the refused deferral's check still stands for it: %+v (found %v, err %v)", m.Decision, found, err)
		}
	})
}

// Another team's connection to the same forge shares its status stream, and
// so the marks: a bot's publish recorded for another tenant's grant is shown
// to this tenant's reader as such — a bot's, another tenant's — with nothing
// of that tenant's: no bot, no run, no botsource.
//
// Mutation and the assertion it reddens: publisherViewOf shows every record
// whatever its tenant — "served to team1".
func TestGatePublications_AnotherTenantsRecordShowsNothingOfIt(t *testing.T) {
	store := newMemoryGateDecisionStore(nil)
	s := &Server{gateDecisions: store}
	ctx := context.Background()
	connA := forge.Connection{ID: "connA", Provider: forge.ProviderGitHub, ForgeBaseURL: "https://api.github.com"}
	connB := forge.Connection{ID: "connB", Provider: forge.ProviderGitHub, ForgeBaseURL: "https://api.github.com/"}
	for _, rec := range []*gatePublisherRecord{
		{Bot: "dep-update-guard", RunID: "teamB-run", Tenant: "teamB", BotSourceTenant: "teamB", BotSourceTier: "team"},
		{Bot: "dep-update-guard", RunID: "legacy-run"},
	} {
		key := gateDecisionKey(connB, "o/r", authorityHeadX, "vetty/deps")
		if ok, err := store.claim(ctx, key, gateMark{Decision: gateDecisionAt(time.Now()), Status: gateMarkStatus{State: "success", TargetURL: "https://x/r/B"}, Publisher: rec}, gateDecisionTTL); err != nil || !ok {
			t.Fatalf("claim: %v %v", ok, err)
		}
		want := []gatePublisherView{{Context: "vetty/deps", TargetURL: "https://x/r/B", State: "success", PublishedByBot: true, OtherTenant: true}}
		pubs, err := s.gatePublicationsFor(ctx, connA, "o/r", authorityHeadX, "team1", []forge.GateStatus{{Context: "vetty/deps", TargetURL: "https://x/r/B"}})
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(pubs, want) {
			t.Errorf("record %+v served to team1 as publication %+v, want %+v", rec, pubs, want)
		}
		newest, err := s.gatePublishersFor(ctx, connA, "o/r", authorityHeadX, "team1", []string{"vetty/deps"})
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(newest, want) {
			t.Errorf("record %+v served to team1 as publisher %+v, want %+v", rec, newest, want)
		}
		store.marks = map[string]memoryGateMark{}
	}
}

// setRunBotSource stamps the botsource a run was served from.
func setRunBotSource(t *testing.T, s *Server, runID, tenant, tier string) {
	t.Helper()
	run, err := s.cfg.Store.LoadRun(context.Background(), runID)
	if err != nil {
		t.Fatal(err)
	}
	run.BotSourceTenant, run.BotSourceTier = tenant, tier
	if err := s.cfg.Store.SaveRun(context.Background(), run); err != nil {
		t.Fatal(err)
	}
}

// The gate-history read names the reading grant's whole bot — tenant and
// botsource beside the slug — and never shows another tenant's run.
//
// Mutation and the assertion it reddens: the answer names the slug only
// (withGrant) — "grant identity".
func TestRunReads_TheGateHistoryNamesTheReadersWholeBot(t *testing.T) {
	w := newReadsWorld(t)
	conn, err := w.s.forgeConnections.Get(context.Background(), "team1", "conn1")
	if err != nil {
		t.Fatal(err)
	}
	claimMark(t, w.s, conn, "acme/widgets", readsSHA, "vetty/deps", time.Now().Add(-time.Hour), "https://x/r/1", "success",
		&gatePublisherRecord{Bot: "dep-update-guard", RunID: "teamB-run", Tenant: "teamB", BotSourceTenant: "teamB", BotSourceTier: "team"})
	g := prGrant(publishCapGateHistoryRead)
	g.Bot = "dep-update-guard"
	tok := w.grant(t, "run-1", g)
	setRunBotSource(t, w.s, "run-1", "team1", "team")
	for _, kind := range []string{"commit_status", "commit_statuses"} {
		code, _, raw := w.post(t, forgeGateHistoryPath, tok, map[string]any{"run_id": "run-1", "repo": "acme/widgets", "number": 7, "kind": kind, "sha": readsSHA})
		var out runReadGateHistoryResponse
		if err := json.Unmarshal([]byte(raw), &out); err != nil || code != http.StatusOK {
			t.Fatalf("%s = %d %s (%v)", kind, code, raw, err)
		}
		if out.GrantBot != "dep-update-guard" || out.GrantTenant != "team1" || out.GrantBotSourceTenant != "team1" || out.GrantBotSourceTier != "team" {
			t.Errorf("%s grant identity = %q %q %q %q, want dep-update-guard team1 team1 team", kind, out.GrantBot, out.GrantTenant, out.GrantBotSourceTenant, out.GrantBotSourceTier)
		}
		if strings.Contains(raw, "teamB") {
			t.Errorf("%s shows another tenant's record: %s", kind, raw)
		}
	}
}

// A publish records the whole bot that published: the grant's tenant and the
// run's botsource beside the slug and run.
//
// Mutations and the assertion each reddens: gatePublisherOf leaves the
// tenant, or the botsource, out; record() drops them — "the verdict's
// publisher record".
func TestPublishReviewGate_RecordsThePublishersWholeBot(t *testing.T) {
	s, _ := newForgePublishTestServer(t)
	registerBareGrant(t, s, "tok-vetty", gatingGrant("dep-update-guard", "vetty/deps"))
	setRunBotSource(t, s, "run-tok-vetty", "team1", "team")
	gc := &fakeGateClient{headSHA: authorityHeadX}
	s.forgeGateClientFor = func(context.Context, forge.Connection) (forgeGateClient, error) { return gc, nil }
	if res := publishGate(t, s, "tok-vetty", map[string]any{"pr_url": "https://github.com/o/r/pull/42", "summary": "s", "gate": greenGate("vetty/deps", authorityHeadX, nil)}); !res.GatePosted {
		t.Fatalf("control: the gate did not post: %+v", res)
	}
	m, found := markOn(t, s, authorityHeadX, "vetty/deps")
	want := gatePublisherRecord{Bot: "dep-update-guard", RunID: "run-tok-vetty", Tenant: "team1", BotSourceTenant: "team1", BotSourceTier: "team"}
	if !found || m.Publisher == nil || *m.Publisher != want {
		t.Fatalf("the verdict's publisher record = %+v (found %v), want %+v", m.Publisher, found, want)
	}
}

// A re-publication derives only from a green the same bot published: the
// same slug from another tenant's grant, or from another botsource of this
// team, is another bot.
//
// Mutations and the case each reddens (derivedVerdictRefusal): drop the
// tenant comparison — "another tenant"; drop the botsource comparison —
// "another botsource".
func TestPublishReviewGate_ReRepublishesOnlyTheSameTenantsAndBotsourcesGreen(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		origin     gatePublisherRecord
	}{
		{"another tenant", "not published by a grant of this team",
			gatePublisherRecord{Bot: "dep-update-guard", RunID: "teamB-run", Tenant: "teamB"}},
		{"another botsource", "was published by another bot dep-update-guard of this team",
			gatePublisherRecord{Bot: "dep-update-guard", RunID: "fork-run", Tenant: "team1", BotSourceTenant: "team1", BotSourceTier: "team"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := newForgePublishTestServer(t)
			registerBareGrant(t, s, "tok-vetty", gatingGrant("dep-update-guard", "vetty/deps", publishCapMerge))
			gc := &fakeGateClient{headSHA: authorityHeadX}
			ops := &fakeMergeOps{}
			wireVerdict(t, s, gc, ops)
			conn, err := s.forgeConnections.Get(context.Background(), "team1", "conn1")
			if err != nil {
				t.Fatal(err)
			}
			origin := tc.origin
			claimMark(t, s, conn, "o/r", authorityHeadO, "vetty/deps", time.Now().Add(-time.Hour), "https://x/r/1", "success", &origin)
			res := publishGate(t, s, "tok-vetty", map[string]any{"pr_url": "https://github.com/o/r/pull/42", "summary": "re-published",
				"gate": greenGate("vetty/deps", authorityHeadX, map[string]any{"derived_from": authorityHeadO}), "verdict": armVerdict(authorityHeadX)})
			if gc.setCalls != 0 || res.GatePosted || !strings.Contains(res.GateError, tc.want) {
				t.Fatalf("a re-publication of %+v posted %d status(es), gate %q %q", tc.origin, gc.setCalls, res.GateDisposition, res.GateError)
			}
			if ops.armCalls != 0 {
				t.Fatalf("a refused re-publication armed the merge (%d call(s))", ops.armCalls)
			}
		})
	}
	t.Run("control: the same bot", func(t *testing.T) {
		s, _ := newForgePublishTestServer(t)
		registerBareGrant(t, s, "tok-vetty", gatingGrant("dep-update-guard", "vetty/deps", publishCapMerge))
		gc := &fakeGateClient{headSHA: authorityHeadX}
		wireVerdict(t, s, gc, &fakeMergeOps{})
		conn, err := s.forgeConnections.Get(context.Background(), "team1", "conn1")
		if err != nil {
			t.Fatal(err)
		}
		claimMark(t, s, conn, "o/r", authorityHeadO, "vetty/deps", time.Now().Add(-time.Hour), "https://x/r/1", "success",
			&gatePublisherRecord{Bot: "dep-update-guard", RunID: "run-a", Tenant: "team1"})
		res := publishGate(t, s, "tok-vetty", map[string]any{"pr_url": "https://github.com/o/r/pull/42", "summary": "re-published",
			"gate": greenGate("vetty/deps", authorityHeadX, map[string]any{"derived_from": authorityHeadO})})
		if !res.GatePosted {
			t.Fatalf("the same bot's re-publication: gate %q %q", res.GateDisposition, res.GateError)
		}
	})
}
