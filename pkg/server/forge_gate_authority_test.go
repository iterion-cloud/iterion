package server

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/forge"
	"github.com/iterion-cloud/iterion/pkg/store"
)

const (
	authorityHeadX = "2a3c2a4190d0ee4cc0bed89a3e00777294f22ddc"
	authorityHeadO = "0123456789abcdef0123456789abcdef01234567"
)

// registerBareGrant registers g under token exactly as given — no fixture
// default (registerPublishToken's gating identity) — bound to the token's
// test run and to pull request #42.
func registerBareGrant(t *testing.T, s *Server, token string, g ForgePublishGrant) {
	t.Helper()
	g.RunIDs = []string{bindTestGrantRun(t, s, token)}
	g.PullNumber = testGrantPullNumber
	if err := s.forgePublishTokens.Register(token, g); err != nil {
		t.Fatal(err)
	}
}

// gatingGrant is bot's pull-request grant on o/r, allowed to post its gate
// under check, plus caps.
func gatingGrant(bot, check string, caps ...string) ForgePublishGrant {
	return ForgePublishGrant{TeamID: "team1", ConnectionID: "conn1", Repo: "o/r", Bot: bot, GateContext: check,
		Capabilities: append([]string{publishCapGateStatus}, caps...)}
}

// publishGate posts body with token and decodes the answer.
func publishGate(t *testing.T, s *Server, token string, body map[string]any) publishReviewResponse {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	s.handleForgePublishReview(w, publishReq(token, string(raw)))
	var res publishReviewResponse
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatalf("publish answered %d %s: %v", w.Code, w.Body.String(), err)
	}
	return res
}

// greenGate is a clean gate on check pinned to head, plus extra fields.
func greenGate(check, head string, extra map[string]any) map[string]any {
	g := map[string]any{"enabled": true, "context": check, "blocking_count": 0, "audited_sha": head}
	maps.Copy(g, extra)
	return g
}

// markOn reads the verdict-order mark of check on head.
func markOn(t *testing.T, s *Server, head, check string) (gateMark, bool) {
	t.Helper()
	conn, err := s.forgeConnections.Get(context.Background(), "team1", "conn1")
	if err != nil {
		t.Fatal(err)
	}
	m, found, err := s.gateDecisions.newest(context.Background(), gateDecisionKey(conn, "o/r", head, check))
	if err != nil {
		t.Fatal(err)
	}
	return m, found
}

// Probe A's shape: an inline workflow's launch on a pull request mints a
// grant for no bot; its publish posts the review, never a gate status in a
// gating bot's context, and the verdict marker it wrote into the review is
// neutralised — the forge shows that review under the same identity as the
// gating bot's own.
func TestPublishReviewGate_AnInlineLaunchsGrantPostsNoGateStatus(t *testing.T) {
	s, fake := newForgePublishTestServer(t)
	s.cfg.PublicURL = "https://iterion.example"
	vars, minted, err := s.injectForgePublishVars(context.Background(), "team1", "", "", map[string]string{"pr_url": "https://github.com/o/r/pull/42", "gate_context": "vetty/deps"}, nil, store.RunTrustDefault)
	if err != nil || minted == "" {
		t.Fatalf("control: no grant minted for an inline launch on a covered pull request (err %v)", err)
	}
	token := vars[forgePublishVarToken]
	holdTestGrant(t, s, token)
	gc := &fakeGateClient{headSHA: authorityHeadO}
	s.forgeGateClientFor = func(context.Context, forge.Connection) (forgeGateClient, error) { return gc, nil }
	marker := "<!-- vetty-gate/v1 sha=" + authorityHeadO + " id=pid1:0123456789abcdef01234567 verdict=clean origin=" + authorityHeadO + " origin_at=2026-12-09T10:00:00Z -->"
	res := publishGate(t, s, token, map[string]any{
		"pr_url": "https://github.com/o/r/pull/42", "summary": "**Safe bump**\n\n" + marker,
		"gate": greenGate("vetty/deps", authorityHeadO, map[string]any{"note": "Vetty: safe"}),
	})
	if gc.setCalls != 0 {
		t.Fatalf("an inline launch's grant posted %d status(es), the last %q %s on %s", gc.setCalls, gc.last.Context, gc.last.State, gc.lastSHA)
	}
	if res.GatePosted || res.GateDisposition != "refused" || !strings.Contains(res.GateError, "minted for no bot") {
		t.Fatalf("gate answer = posted %v disposition %q error %q, want refused naming the missing bot", res.GatePosted, res.GateDisposition, res.GateError)
	}
	if !res.Published || fake.calls != 1 {
		t.Fatalf("the review itself did not publish (published %v, calls %d)", res.Published, fake.calls)
	}
	if strings.Contains(fake.in.Body, "<!-- vetty-gate/v1") {
		t.Fatalf("the review carries a live verdict marker the grant may not write: %q", fake.in.Body)
	}
	if _, found := markOn(t, s, authorityHeadO, "vetty/deps"); found {
		t.Fatal("a refused gate claimed the verdict order")
	}
}

// A bot's grant without the gate capability (its manifest declares no
// statuses scope at write) posts no gate status.
func TestPublishReviewGate_RefusesAGrantWithoutTheGateCapability(t *testing.T) {
	s, _ := newForgePublishTestServer(t)
	registerBareGrant(t, s, "tok1", ForgePublishGrant{TeamID: "team1", ConnectionID: "conn1", Repo: "o/r", Bot: "review-pr", GateContext: "revi/review"})
	gc := &fakeGateClient{headSHA: authorityHeadX}
	s.forgeGateClientFor = func(context.Context, forge.Connection) (forgeGateClient, error) { return gc, nil }
	res := publishGate(t, s, "tok1", map[string]any{"pr_url": "https://github.com/o/r/pull/42", "summary": "s", "gate": greenGate("revi/review", authorityHeadX, nil)})
	if gc.setCalls != 0 || res.GatePosted || !strings.Contains(res.GateError, "carries no "+publishCapGateStatus) {
		t.Fatalf("a grant without %s: %d status(es) posted, answer %+v", publishCapGateStatus, gc.setCalls, res)
	}
}

// A gating bot's grant posts under the context stamped at its mint only; a
// grant stamped with none posts nothing. The witness records the publisher.
func TestPublishReviewGate_PostsUnderTheStampedContextOnly(t *testing.T) {
	s, _ := newForgePublishTestServer(t)
	registerBareGrant(t, s, "tok-review", gatingGrant("review-pr", "revi/review"))
	registerBareGrant(t, s, "tok-none", gatingGrant("review-pr", ""))
	gc := &fakeGateClient{headSHA: authorityHeadX}
	s.forgeGateClientFor = func(context.Context, forge.Connection) (forgeGateClient, error) { return gc, nil }
	res := publishGate(t, s, "tok-review", map[string]any{"pr_url": "https://github.com/o/r/pull/42", "summary": "s", "gate": greenGate("vetty/deps", authorityHeadX, nil)})
	if gc.setCalls != 0 || !strings.Contains(res.GateError, "posts under revi/review only") {
		t.Fatalf("review-pr's grant aimed at vetty/deps: %d status(es), answer %+v", gc.setCalls, res)
	}
	res = publishGate(t, s, "tok-none", map[string]any{"pr_url": "https://github.com/o/r/pull/42", "summary": "s", "gate": greenGate("revi/review", authorityHeadX, nil)})
	if gc.setCalls != 0 || !strings.Contains(res.GateError, "names no gate_context") {
		t.Fatalf("a grant stamped with no context: %d status(es), answer %+v", gc.setCalls, res)
	}
	res = publishGate(t, s, "tok-review", map[string]any{"pr_url": "https://github.com/o/r/pull/42", "summary": "s", "gate": greenGate("revi/review", authorityHeadX, nil)})
	if !res.GatePosted || gc.last.Context != "revi/review" {
		t.Fatalf("witness: review-pr under revi/review: answer %+v", res)
	}
	m, found := markOn(t, s, authorityHeadX, "revi/review")
	if !found || m.Publisher == nil || m.Publisher.Bot != "review-pr" || m.Publisher.RunID != "run-tok-review" {
		t.Fatalf("the verdict's publisher record = %+v (found %v), want review-pr / run-tok-review", m.Publisher, found)
	}
}

// The mint stamps the context from the launch's vars, and the operator's
// kill switch strips the merge gestures but keeps the gate.
func TestGrantMintStampsTheGateContextAndTheKillSwitchKeepsTheGate(t *testing.T) {
	s, _ := newForgePublishTestServer(t)
	if got := s.grantGateContext(context.Background(), "team1", "", map[string]string{"gate_context": " iterion/review "}); got != "iterion/review" {
		t.Fatalf("grantGateContext = %q, want the launch's stamped iterion/review", got)
	}
	if got := s.grantGateContext(context.Background(), "team1", "", map[string]string{}); got != "" {
		t.Fatalf("grantGateContext for no bot and no var = %q, want none", got)
	}
	vars, minted, err := s.registerRunGrant(context.Background(), ForgePublishGrant{TeamID: "team1", ConnectionID: "conn1", Repo: "o/r", Bot: "dep-update-guard", GateContext: "vetty/deps",
		Capabilities: []string{publishCapGateStatus, publishCapMerge, publishCapMergeNow}, PullNumber: 42},
		"github.com", forge.ProviderGitHub, map[string]string{publishMutationKillSwitchVar: "false"}, "https://iterion.example")
	if err != nil || minted == "" {
		t.Fatalf("mint: %v", err)
	}
	g, ok := s.forgePublishTokens.lookup(vars[forgePublishVarToken])
	if !ok || !slices.Equal(g.Capabilities, []string{publishCapGateStatus}) || g.GateContext != "vetty/deps" {
		t.Fatalf("a disarmed grant = caps %v context %q, want only %s under vetty/deps", g.Capabilities, g.GateContext, publishCapGateStatus)
	}
}

// armVerdict asks the server to arm merge-when-pipeline-succeeds on head.
func armVerdict(head string) map[string]any {
	return map[string]any{"enabled": true, "arm_merge_when_pipeline_succeeds": true, "merge_method": "squash", "audited_sha": head, "mode": "enforce"}
}

// Probe B's shape: another bot posts a green in dep-update-guard's context
// (here review-pr, on a repository whose operator shares the context), and
// dep-update-guard's run re-publishes it — declared by derived_from, or by a
// carry marker naming an origin. The server's record names the original's
// publisher, another bot: the re-publication posts nothing, and its verdict
// arms nothing.
func TestPublishReviewGate_RefusesARePublicationOfAnotherBotsVerdict(t *testing.T) {
	for _, tc := range []struct {
		name, forgedOn, head string
		gate                 map[string]any
		summary              string
	}{
		{"derived_from on the same head", authorityHeadX, authorityHeadX, map[string]any{"derived_from": authorityHeadX}, "re-published"},
		{"a carry marker naming the origin", authorityHeadO, authorityHeadX, nil,
			"carried\n\n<!-- vetty-gate/v1 sha=" + authorityHeadX + " id=pid1:0123456789abcdef01234567 verdict=carried origin=" + authorityHeadO + " origin_at=2026-12-09T10:00:00Z -->"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := newForgePublishTestServer(t)
			registerBareGrant(t, s, "tok-forger", gatingGrant("review-pr", "vetty/deps"))
			registerBareGrant(t, s, "tok-vetty", gatingGrant("dep-update-guard", "vetty/deps", publishCapMerge))
			gc := &fakeGateClient{headSHA: tc.forgedOn}
			ops := &fakeMergeOps{}
			wireVerdict(t, s, gc, ops)
			if res := publishGate(t, s, "tok-forger", map[string]any{"pr_url": "https://github.com/o/r/pull/42", "summary": "s", "gate": greenGate("vetty/deps", tc.forgedOn, nil)}); !res.GatePosted {
				t.Fatalf("control: the forger's green did not post: %+v", res)
			}
			gc.headSHA = tc.head
			before := gc.setCalls
			res := publishGate(t, s, "tok-vetty", map[string]any{"pr_url": "https://github.com/o/r/pull/42", "summary": tc.summary,
				"gate": greenGate("vetty/deps", tc.head, tc.gate), "verdict": armVerdict(tc.head)})
			if gc.setCalls != before || res.GatePosted || !strings.Contains(res.GateError, "was published by bot review-pr, not dep-update-guard") {
				t.Fatalf("the re-publication posted %d status(es), answer gate %q %q", gc.setCalls-before, res.GateDisposition, res.GateError)
			}
			if ops.armCalls != 0 || (res.Verdict != nil && res.Verdict.MergeArmed) {
				t.Fatalf("a refused re-publication armed the merge (%d call(s))", ops.armCalls)
			}
		})
	}
}

// A re-publication posts and arms only for a newer decision derived from
// the same bot's recorded green. The decision store compares milliseconds
// strictly, so two requests in the same millisecond tie (#4262, #4457).
func TestPublishReviewGate_ReRepublishesOnlyTheSameBotsRecordedGreen(t *testing.T) {
	green := greenGate("vetty/deps", authorityHeadX, nil)
	red := greenGate("vetty/deps", authorityHeadX, map[string]any{"blocking_count": 1})
	for _, tc := range []struct {
		name        string
		audit       map[string]any
		offset      time.Duration
		disposition string
		wantError   string
	}{
		{"its own green", green, time.Millisecond, "posted", ""},
		{"same millisecond", green, time.Millisecond - time.Nanosecond, "superseded", ""},
		{"older decision", green, -time.Millisecond, "superseded", ""},
		{"its own red", red, time.Millisecond, "refused", "is failure, not success"},
		{"no record", nil, time.Millisecond, "refused", "holds no record"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := newForgePublishTestServer(t)
			now := time.Unix(1_800_000_000, 0).UTC()
			s.gateClock = func() time.Time { return now }
			gc := &fakeGateClient{headSHA: authorityHeadX}
			ops := &fakeMergeOps{}
			wireVerdict(t, s, gc, ops)
			if tc.audit != nil {
				registerBareGrant(t, s, "tok-vetty-1", gatingGrant("dep-update-guard", "vetty/deps"))
				res := publishGate(t, s, "tok-vetty-1", map[string]any{"pr_url": "https://github.com/o/r/pull/42", "summary": "audited", "gate": tc.audit})
				if !res.GatePosted || gc.setCalls != 1 {
					t.Fatalf("audit posted %d status(es), answer %+v", gc.setCalls, res)
				}
			}

			before := gc.setCalls
			now = now.Add(tc.offset)
			registerBareGrant(t, s, "tok-vetty-2", gatingGrant("dep-update-guard", "vetty/deps", publishCapMerge))
			res := publishGate(t, s, "tok-vetty-2", map[string]any{"pr_url": "https://github.com/o/r/pull/42", "summary": "re-published",
				"gate": greenGate("vetty/deps", authorityHeadX, map[string]any{"derived_from": authorityHeadX}), "verdict": armVerdict(authorityHeadX)})
			if res.GateDisposition != tc.disposition || !strings.Contains(res.GateError, tc.wantError) {
				t.Fatalf("gate %q %q, want %q with %q", res.GateDisposition, res.GateError, tc.disposition, tc.wantError)
			}
			if tc.disposition == "posted" {
				if !res.GatePosted || gc.setCalls != before+1 || ops.armCalls != 1 || res.Verdict == nil || !res.Verdict.MergeArmed {
					t.Fatalf("re-publication posted %d status(es), arm calls %d, answer %+v", gc.setCalls-before, ops.armCalls, res)
				}
			} else if res.GatePosted || gc.setCalls != before || ops.armCalls != 0 || (res.Verdict != nil && res.Verdict.MergeArmed) {
				t.Fatalf("%s re-publication posted %d status(es), arm calls %d, answer %+v", tc.disposition, gc.setCalls-before, ops.armCalls, res)
			}
		})
	}
}

// The gate-history read reports, per check of the commit, the bot and run
// this server recorded for the newest verdict it posted there, and on every
// answer the bot the reading grant was minted for (grant_bot).
func TestRunReads_TheGateHistoryNamesTheVerdictsPublisher(t *testing.T) {
	w := newReadsWorld(t)
	conn, err := w.s.forgeConnections.Get(context.Background(), "team1", "conn1")
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := w.s.gateDecisions.claim(context.Background(), gateDecisionKey(conn, "acme/widgets", readsSHA, "vetty/deps"), gateMark{
		Decision: newGateDecision(time.Now()), Status: gateMarkStatus{State: "success"},
		Publisher: &gatePublisherRecord{Bot: "review-pr", RunID: "run-forger", Tenant: "team1"},
	}, time.Hour); err != nil || !ok {
		t.Fatalf("seed the mark: %v %v", ok, err)
	}
	g := prGrant(publishCapGateHistoryRead)
	g.Bot = "dep-update-guard-fork"
	tok := w.grant(t, "run-1", g)
	for _, kind := range []string{"commit_status", "commit_statuses", "viewer"} {
		code, _, raw := w.post(t, forgeGateHistoryPath, tok, map[string]any{"run_id": "run-1", "repo": "acme/widgets", "number": 7, "kind": kind, "sha": readsSHA})
		var out runReadGateHistoryResponse
		_ = json.Unmarshal([]byte(raw), &out)
		if code != http.StatusOK || out.GrantBot != "dep-update-guard-fork" {
			t.Fatalf("%s = %d %s, want grant_bot dep-update-guard-fork, the reader's own bot", kind, code, raw)
		}
		if kind == "viewer" {
			continue
		}
		want := []gatePublisherView{{Context: "vetty/deps", Bot: "review-pr", RunID: "run-forger", Tenant: "team1", State: "success", PublishedByBot: true}}
		if out.Publishers == nil || !slices.Equal(*out.Publishers, want) {
			t.Fatalf("%s = %d %s, want the publisher record %+v", kind, code, raw, want)
		}
	}
}

// claimMark claims m on check of sha in o/r through conn1, decided at.
func claimMark(t *testing.T, s *Server, conn forge.Connection, repo, sha, check string, at time.Time, url, state string, pub *gatePublisherRecord) gateDecision {
	t.Helper()
	d := gateDecisionAt(at)
	if ok, err := s.gateDecisions.claim(context.Background(), gateDecisionKey(conn, repo, sha, check), gateMark{
		Decision: d, Status: gateMarkStatus{State: state, TargetURL: url}, Publisher: pub,
	}, time.Hour); err != nil || !ok {
		t.Fatalf("claim %s on %s: %v %v", url, check, ok, err)
	}
	return d
}

// The gate-history read reports who published each status of a commit's
// history — per check and linked review —, not only who published the
// verdict the check holds now: a later verdict on the commit re-points its
// current status, and a reader still needs whose verdict a past review was.
// A verdict that never posted (its claim abandoned) is no publication.
//
// Mutations (gatePublicationsFor) and the assertion each reddens: report the
// newest mark only (no walk of Prev) — the records of r/1 and r/2; match a
// status by its check alone (the newest mark of the check whatever review it
// links) — the record of r/1.
func TestGatePublications_EveryPublicationOfACheckByItsReview(t *testing.T) {
	s, _ := newForgePublishTestServer(t)
	conn, err := s.forgeConnections.Get(context.Background(), "team1", "conn1")
	if err != nil {
		t.Fatal(err)
	}
	const base = "https://github.com/o/r/pull/42#pullrequestreview-"
	t0 := time.Now().Add(-time.Hour)
	claimMark(t, s, conn, "o/r", authorityHeadX, "vetty/deps", t0, base+"1", "success", &gatePublisherRecord{Bot: "dep-update-guard", RunID: "run-a", Tenant: "team1"})
	claimMark(t, s, conn, "o/r", authorityHeadX, "vetty/deps", t0.Add(time.Minute), base+"2", "success", &gatePublisherRecord{Bot: "dep-update-guard", RunID: "run-b", Tenant: "team1"})
	never := claimMark(t, s, conn, "o/r", authorityHeadX, "vetty/deps", t0.Add(2*time.Minute), base+"3", "failure", &gatePublisherRecord{Bot: "dep-update-guard", RunID: "run-c", Tenant: "team1"})
	if err := s.gateDecisions.release(context.Background(), gateDecisionKey(conn, "o/r", authorityHeadX, "vetty/deps"), never); err != nil {
		t.Fatal(err)
	}
	claimMark(t, s, conn, "o/r", authorityHeadX, "vetty/deps", t0.Add(3*time.Minute), base+"4", "success", nil)
	claimMark(t, s, conn, "o/r", authorityHeadX, "revi/review", t0, base+"5", "failure", &gatePublisherRecord{Bot: "review-pr", RunID: "run-r", Tenant: "team1"})

	history := []forge.GateStatus{
		{Context: "vetty/deps", TargetURL: base + "4"}, {Context: "vetty/deps", TargetURL: base + "3"},
		{Context: "vetty/deps", TargetURL: base + "2"}, {Context: "vetty/deps", TargetURL: base + "1"},
		{Context: "vetty/deps", TargetURL: base + "1"}, {Context: "vetty/deps"},
		{Context: "revi/review", TargetURL: base + "1"}, {Context: "other/check", TargetURL: base + "1"},
	}
	got, err := s.gatePublicationsFor(context.Background(), conn, "o/r", authorityHeadX, "team1", history)
	if err != nil {
		t.Fatal(err)
	}
	want := []gatePublisherView{
		{Context: "vetty/deps", TargetURL: base + "1", Bot: "dep-update-guard", RunID: "run-a", Tenant: "team1", State: "success", PublishedByBot: true},
		{Context: "vetty/deps", TargetURL: base + "2", Bot: "dep-update-guard", RunID: "run-b", Tenant: "team1", State: "success", PublishedByBot: true},
		{Context: "vetty/deps", TargetURL: base + "4", State: "success"},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("publications =\n%+v\nwant\n%+v", got, want)
	}
	newest, err := s.gatePublishersFor(context.Background(), conn, "o/r", authorityHeadX, "team1", []string{"vetty/deps"})
	if err != nil {
		t.Fatal(err)
	}
	if wantNewest := []gatePublisherView{{Context: "vetty/deps", TargetURL: base + "4", State: "success"}}; !slices.Equal(newest, wantNewest) {
		t.Fatalf("publishers = %+v, want the newest verdict only %+v", newest, wantNewest)
	}
}

// The commit_statuses read carries the publications of the history it
// serves (iterion_publications) beside the newest verdict's publisher; the
// commit_status read, which serves no history, carries none.
//
// Mutation (handleForgeGateHistory): leave Publications unset on
// commit_statuses — the iterion_publications assertion.
func TestRunReads_TheStatusHistoryNamesEachPublication(t *testing.T) {
	w := newReadsWorld(t)
	conn, err := w.s.forgeConnections.Get(context.Background(), "team1", "conn1")
	if err != nil {
		t.Fatal(err)
	}
	t0 := time.Now().Add(-time.Hour)
	claimMark(t, w.s, conn, "acme/widgets", readsSHA, "vetty/deps", t0, "https://x/r/1", "success", &gatePublisherRecord{Bot: "dep-update-guard", RunID: "run-a", Tenant: "team1"})
	claimMark(t, w.s, conn, "acme/widgets", readsSHA, "vetty/deps", t0.Add(time.Minute), "https://x/r/2", "failure", &gatePublisherRecord{Bot: "dep-update-guard", RunID: "run-b", Tenant: "team1"})
	g := prGrant(publishCapGateHistoryRead)
	g.Bot = "dep-update-guard"
	tok := w.grant(t, "run-1", g)
	read := func(kind string) runReadGateHistoryResponse {
		t.Helper()
		code, _, raw := w.post(t, forgeGateHistoryPath, tok, map[string]any{"run_id": "run-1", "repo": "acme/widgets", "number": 7, "kind": kind, "sha": readsSHA})
		var out runReadGateHistoryResponse
		if err := json.Unmarshal([]byte(raw), &out); err != nil || code != http.StatusOK {
			t.Fatalf("%s = %d %s (%v)", kind, code, raw, err)
		}
		return out
	}
	out := read("commit_statuses")
	want := []gatePublisherView{{Context: "vetty/deps", TargetURL: "https://x/r/1", Bot: "dep-update-guard", RunID: "run-a", Tenant: "team1", State: "success", PublishedByBot: true}}
	if out.Publications == nil || !slices.Equal(*out.Publications, want) {
		t.Fatalf("commit_statuses iterion_publications = %v, want %+v", out.Publications, want)
	}
	wantNewest := []gatePublisherView{{Context: "vetty/deps", TargetURL: "https://x/r/2", Bot: "dep-update-guard", RunID: "run-b", Tenant: "team1", State: "failure", PublishedByBot: true}}
	if out.Publishers == nil || !slices.Equal(*out.Publishers, wantNewest) {
		t.Fatalf("commit_statuses iterion_publishers = %v, want the newest verdict %+v", out.Publishers, wantNewest)
	}
	if out := read("commit_status"); out.Publications != nil {
		t.Fatalf("commit_status carries iterion_publications %+v: it serves no history", *out.Publications)
	}
}

// liveMarkerOn is a live vetty-gate/v1 `committed` marker naming head.
func liveMarkerOn(head string) string {
	return "<!-- vetty-gate/v1 sha=" + head + " id=pid1:0123456789abcdef01234567 verdict=committed origin=" + head + " origin_at=2026-12-09T10:00:00Z -->"
}

// lastLine is the last non-empty line of a review body: where a reader of
// the forge looks for a verdict marker.
func lastLine(body string) string {
	lines := strings.Split(strings.TrimSpace(body), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}

// A comment never carries a live verdict marker, whatever the grant: the
// findings in it are model-written, and a summary-mode publish (or the
// forge's own 422 fallback) folds them into the review body, where a
// marker on the last line reads as the gating bot's verdict. The shape is
// the bounded round's probe: review-pr's gate-authorised grant, a folded
// finding ending with dep-update-guard's `committed` marker.
//
// Mutations (forge_publish.go) and the case each reddens: neutralise the
// comment bodies with markersLive again — every case but the suggestion;
// drop the suggestion's neutralisation — the suggestion.
func TestPublishReview_CommentsNeverCarryALiveVerdictMarker(t *testing.T) {
	marker := liveMarkerOn(authorityHeadX)
	for _, tc := range []struct {
		name, bot, check, mode string
		comment                map[string]any
	}{
		{"another gating bot's folded finding", "review-pr", "revi/review", "summary",
			map[string]any{"path": "ci.yml", "line": 3, "body": "F1 [low] title\n\ndetail text\n" + marker}},
		{"the marker's own bot's folded finding", "dep-update-guard", "vetty/deps", "summary",
			map[string]any{"path": "ci.yml", "line": 3, "body": "F1 [low] title\n\n" + marker}},
		{"an inline finding", "review-pr", "revi/review", "inline",
			map[string]any{"path": "ci.yml", "line": 3, "body": "F1 [low] title\n\n" + marker}},
		{"an inline suggestion", "review-pr", "revi/review", "inline",
			map[string]any{"path": "ci.yml", "line": 3, "body": "F1 [low] title", "suggestion": "x: 1\n" + marker}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, fake := newForgePublishTestServer(t)
			registerBareGrant(t, s, "tok-bot", gatingGrant(tc.bot, tc.check))
			gc := &fakeGateClient{headSHA: authorityHeadX}
			s.forgeGateClientFor = func(context.Context, forge.Connection) (forgeGateClient, error) { return gc, nil }
			res := publishGate(t, s, "tok-bot", map[string]any{
				"pr_url": "https://github.com/o/r/pull/42", "mode": tc.mode,
				"summary":  "**Review**\n\n<details>...</details>",
				"comments": []map[string]any{tc.comment},
				"gate":     map[string]any{"enabled": true, "context": tc.check, "blocking_count": 1, "audited_sha": authorityHeadX},
			})
			if !res.Published || !res.GatePosted || fake.calls != 1 {
				t.Fatalf("control: the gated review did not publish (published %v, gate posted %v, calls %d, error %q)",
					res.Published, res.GatePosted, fake.calls, res.GateError)
			}
			if last := lastLine(fake.in.Body); last == marker {
				t.Errorf("the review body's last line is a live verdict marker from a comment: %q", last)
			}
			if strings.Contains(fake.in.Body, "<!-- vetty-gate/v1") {
				t.Errorf("the review body carries a live verdict marker from a comment: %q", fake.in.Body)
			}
			for _, c := range fake.in.Comments {
				if strings.Contains(c.Body, "<!-- vetty-gate/v1") {
					t.Errorf("an inline comment carries a live verdict marker: %q", c.Body)
				}
				if strings.Contains(c.Suggestion, "<!-- vetty-gate/v1") {
					t.Errorf("an inline suggestion carries a live verdict marker: %q", c.Suggestion)
				}
			}
		})
	}
}

// A summary marker is live only beside the gate it speaks for: the
// marker's own bot publishing its gate keeps it; the same grant publishing
// no gate speaks for no verdict, and its marker is rendered inert.
//
// Mutation (forge_gate_authority.go, publishMayCarryVerdictMarkers): a
// request with no gate answers its grant's gate authority again — "no gate
// requested".
func TestPublishReview_ASummaryMarkerIsLiveOnlyBesideItsGate(t *testing.T) {
	marker := liveMarkerOn(authorityHeadX)
	for _, tc := range []struct {
		name     string
		gate     map[string]any
		wantLive bool
	}{
		{"its gate requested", map[string]any{"enabled": true, "context": "vetty/deps", "blocking_count": 1, "audited_sha": authorityHeadX}, true},
		{"no gate requested", nil, false},
		{"the gate disabled", map[string]any{"enabled": false, "context": "vetty/deps"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, fake := newForgePublishTestServer(t)
			registerBareGrant(t, s, "tok-vetty", gatingGrant("dep-update-guard", "vetty/deps"))
			gc := &fakeGateClient{headSHA: authorityHeadX}
			s.forgeGateClientFor = func(context.Context, forge.Connection) (forgeGateClient, error) { return gc, nil }
			body := map[string]any{"pr_url": "https://github.com/o/r/pull/42", "mode": "summary", "summary": "held: scope\n\n" + marker}
			if tc.gate != nil {
				body["gate"] = tc.gate
			}
			res := publishGate(t, s, "tok-vetty", body)
			if !res.Published || fake.calls != 1 {
				t.Fatalf("control: the review did not publish (published %v, calls %d)", res.Published, fake.calls)
			}
			if live := lastLine(fake.in.Body) == marker; live != tc.wantLive {
				t.Errorf("summary marker live = %v, want %v: last line %q", live, tc.wantLive, lastLine(fake.in.Body))
			}
		})
	}
}
