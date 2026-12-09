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

	"github.com/SocialGouv/iterion/pkg/forge"
	"github.com/SocialGouv/iterion/pkg/store"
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

// A re-publication of the same bot's green, on the server's record, posts
// and arms; one of its red, or of a verdict the server never recorded, is
// refused.
func TestPublishReviewGate_ReRepublishesOnlyTheSameBotsRecordedGreen(t *testing.T) {
	republish := func(s *Server, gc *fakeGateClient) publishReviewResponse {
		registerBareGrant(t, s, "tok-vetty-2", gatingGrant("dep-update-guard", "vetty/deps", publishCapMerge))
		return publishGate(t, s, "tok-vetty-2", map[string]any{"pr_url": "https://github.com/o/r/pull/42", "summary": "re-published",
			"gate": greenGate("vetty/deps", authorityHeadX, map[string]any{"derived_from": authorityHeadX}), "verdict": armVerdict(authorityHeadX)})
	}
	t.Run("its own green", func(t *testing.T) {
		s, _ := newForgePublishTestServer(t)
		registerBareGrant(t, s, "tok-vetty-1", gatingGrant("dep-update-guard", "vetty/deps"))
		gc := &fakeGateClient{headSHA: authorityHeadX}
		ops := &fakeMergeOps{}
		wireVerdict(t, s, gc, ops)
		if res := publishGate(t, s, "tok-vetty-1", map[string]any{"pr_url": "https://github.com/o/r/pull/42", "summary": "audited", "gate": greenGate("vetty/deps", authorityHeadX, nil)}); !res.GatePosted {
			t.Fatalf("control: the audit's green did not post: %+v", res)
		}
		res := republish(s, gc)
		if !res.GatePosted || ops.armCalls != 1 || res.Verdict == nil || !res.Verdict.MergeArmed {
			t.Fatalf("the same bot's re-publication: gate %v %q, arm calls %d", res.GatePosted, res.GateError, ops.armCalls)
		}
	})
	t.Run("its own red", func(t *testing.T) {
		s, _ := newForgePublishTestServer(t)
		registerBareGrant(t, s, "tok-vetty-1", gatingGrant("dep-update-guard", "vetty/deps"))
		gc := &fakeGateClient{headSHA: authorityHeadX}
		ops := &fakeMergeOps{}
		wireVerdict(t, s, gc, ops)
		red := map[string]any{"enabled": true, "context": "vetty/deps", "blocking_count": 1, "audited_sha": authorityHeadX}
		if res := publishGate(t, s, "tok-vetty-1", map[string]any{"pr_url": "https://github.com/o/r/pull/42", "summary": "held", "gate": red}); !res.GatePosted {
			t.Fatalf("control: the audit's red did not post: %+v", res)
		}
		res := republish(s, gc)
		if res.GatePosted || ops.armCalls != 0 || !strings.Contains(res.GateError, "is failure, not success") {
			t.Fatalf("a green derived from a red: gate %v %q, arm calls %d", res.GatePosted, res.GateError, ops.armCalls)
		}
	})
	t.Run("no record", func(t *testing.T) {
		s, _ := newForgePublishTestServer(t)
		gc := &fakeGateClient{headSHA: authorityHeadX}
		ops := &fakeMergeOps{}
		wireVerdict(t, s, gc, ops)
		res := republish(s, gc)
		if res.GatePosted || ops.armCalls != 0 || !strings.Contains(res.GateError, "holds no record") {
			t.Fatalf("a green derived from nothing recorded: gate %v %q, arm calls %d", res.GatePosted, res.GateError, ops.armCalls)
		}
	})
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
		Publisher: &gatePublisherRecord{Bot: "review-pr", RunID: "run-forger"},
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
		want := []gatePublisherView{{Context: "vetty/deps", Bot: "review-pr", RunID: "run-forger", State: "success", PublishedByBot: true}}
		if out.Publishers == nil || !slices.Equal(*out.Publishers, want) {
			t.Fatalf("%s = %d %s, want the publisher record %+v", kind, code, raw, want)
		}
	}
}
