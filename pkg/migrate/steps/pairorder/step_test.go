package pairorder

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/iterion-cloud/iterion/pkg/botsource"
	"github.com/iterion-cloud/iterion/pkg/llmroute"
	"github.com/iterion-cloud/iterion/pkg/migrate"
)

// v7Order is the v7 default pair order as stored lists copied it: codex
// serves the ChatGPT forfait at #2 and the OpenAI key at #8, behind claw's
// own claw+openai_key at #4.
var v7Order = []string{
	"claude_code+claude_forfait", "codex+chatgpt_forfait", "claw+anthropic_key", "claw+openai_key",
	"claude_code+zai_key", "claude_code+anthropic_key", "claude_code+moonshot_key", "codex+openai_key",
	"claw+zai_key", "claw+moonshot_key", "claw+bedrock_key", "claw+vertex_key", "claw+azure_key",
	"claw+openrouter_key", "claw+xai_key", "claw+openai_compatible_key",
}

// v7Rewritten is v7Order rewritten: claw+chatgpt_forfait takes #2, and
// codex+openai_key goes, claw+openai_key keeping its earlier #4.
var v7Rewritten = []string{
	"claude_code+claude_forfait", "claw+chatgpt_forfait", "claw+anthropic_key", "claw+openai_key",
	"claude_code+zai_key", "claude_code+anthropic_key", "claude_code+moonshot_key",
	"claw+zai_key", "claw+moonshot_key", "claw+bedrock_key", "claw+vertex_key", "claw+azure_key",
	"claw+openrouter_key", "claw+xai_key", "claw+openai_compatible_key",
}

// cleanOrder names no codex pair.
var cleanOrder = []string{"claude_code+claude_forfait", "claw+openai_key", "claw+openai_compatible_key"}

var t0 = time.Date(2026, 12, 1, 9, 30, 0, 0, time.UTC)

func TestTheRulesRewriteTheCodexPairsAndKeepEachFirstPosition(t *testing.T) {
	for _, c := range []struct {
		name     string
		in, want []string
	}{
		{"the v7 default", v7Order, v7Rewritten},
		{"the forfait alone", []string{"codex+chatgpt_forfait"}, []string{"claw+chatgpt_forfait"}},
		{"the claw pair first keeps its place", []string{"claw+openai_key", "claude_code+claude_forfait", "codex+openai_key"}, []string{"claw+openai_key", "claude_code+claude_forfait"}},
		{"the codex pair first gives its place", []string{"codex+chatgpt_forfait", "claude_code+claude_forfait", "claw+chatgpt_forfait"}, []string{"claw+chatgpt_forfait", "claude_code+claude_forfait"}},
		{"another codex pair stays", []string{"codex+anthropic_key", "codex+openai_key"}, []string{"codex+anthropic_key", "claw+openai_key"}},
	} {
		got, changed := rewrite(c.in)
		if !changed || !slices.Equal(got, c.want) {
			t.Errorf("%s: rewrite(%v) = %v, %v; want %v, true", c.name, c.in, got, changed, c.want)
		}
		if again, changed := rewrite(got); changed || !slices.Equal(again, got) {
			t.Errorf("%s: a second rewrite of %v gives %v, %v; want it unchanged", c.name, got, again, changed)
		}
	}
	for _, in := range [][]string{nil, cleanOrder, {"codex+anthropic_key"}, {"claw+openai_key", "claw+openai_key"}} {
		if got, changed := rewrite(in); changed || !slices.Equal(got, in) {
			t.Errorf("rewrite(%v) = %v, %v; a list naming no rewritten pair is kept as it is", in, got, changed)
		}
	}
}

// The invariants of a rewrite, on lists drawn from the whole pair
// vocabulary, a pair now and then twice: the credential slots named are
// the same set, no pair is named twice, no rewritten codex pair is left,
// the pairs no rule rewrites keep their relative order, and a second
// rewrite changes nothing. Each is computed here on its own, never through
// the step's helpers.
func TestTheRewriteKeepsTheSlotSetAndNamesNoPairTwice(t *testing.T) {
	vocabulary := []string{}
	for _, h := range llmroute.Harnesses {
		for _, c := range []string{"claude_forfait", "chatgpt_forfait", "anthropic_key", "openai_key", "zai_key", "openrouter_key"} {
			vocabulary = append(vocabulary, h+"+"+c)
		}
	}
	vocabulary = append(vocabulary, "claw+openai_compatible_key")
	slotSet := func(order []string) string {
		set := map[string]bool{}
		for _, p := range order {
			_, c, _ := strings.Cut(p, "+")
			set[c] = true
		}
		var out []string
		for c := range set {
			out = append(out, c)
		}
		slices.Sort(out)
		return strings.Join(out, ",")
	}
	r := rand.New(rand.NewPCG(3562, 202))
	rewroteSome := 0
	for i := range 5000 {
		n := 1 + r.IntN(12)
		in := make([]string, n)
		for j := range in {
			in[j] = vocabulary[r.IntN(len(vocabulary))]
		}
		out, changed := rewrite(in)
		if !changed {
			continue
		}
		rewroteSome++
		if slotSet(out) != slotSet(in) {
			t.Fatalf("case %d: rewrite(%v) = %v names the slots %s, the list named %s", i, in, out, slotSet(out), slotSet(in))
		}
		seen := map[string]bool{}
		for _, p := range out {
			if seen[p] {
				t.Fatalf("case %d: rewrite(%v) = %v names %s twice", i, in, out, p)
			}
			seen[p] = true
			if p == "codex+chatgpt_forfait" || p == "codex+openai_key" {
				t.Fatalf("case %d: rewrite(%v) = %v keeps %s", i, in, out, p)
			}
		}
		// The pairs no rule names, from or to, keep their first positions'
		// order; a rule's claw pair sits behind exactly the other pairs
		// first named before the earliest of its two spellings.
		ruled := map[string]string{
			"codex+chatgpt_forfait": "claw+chatgpt_forfait", "claw+chatgpt_forfait": "claw+chatgpt_forfait",
			"codex+openai_key": "claw+openai_key", "claw+openai_key": "claw+openai_key",
		}
		others := func(order []string, upto int) []string {
			var out []string
			for _, p := range order[:upto] {
				if _, r := ruled[p]; !r && !slices.Contains(out, p) {
					out = append(out, p)
				}
			}
			return out
		}
		if a, b := others(in, len(in)), others(out, len(out)); !slices.Equal(a, b) {
			t.Fatalf("case %d: rewrite(%v) = %v reorders or drops the pairs no rule names: %v, then %v", i, in, out, a, b)
		}
		for j, p := range out {
			if _, r := ruled[p]; !r {
				continue
			}
			first := slices.IndexFunc(in, func(q string) bool { return ruled[q] == p })
			if a, b := others(in, first), others(out, j); !slices.Equal(a, b) {
				t.Fatalf("case %d: rewrite(%v) = %v puts %s behind %v, its first spelling stood behind %v", i, in, out, p, b, a)
			}
		}
		if again, changed := rewrite(out); changed || !slices.Equal(again, out) {
			t.Fatalf("case %d: rewrite(%v) = %v, rewritten again %v", i, in, out, again)
		}
	}
	if rewroteSome < 1000 {
		t.Fatalf("only %d of the drawn lists named a rewritten pair: the draw is blind", rewroteSome)
	}
}

func TestCheckSlotsRefusesARewriteThatLosesOrAddsASlot(t *testing.T) {
	if err := checkSlots(v7Order, v7Rewritten); err != nil {
		t.Fatalf("the v7 rewrite: %v", err)
	}
	for _, after := range [][]string{
		{"claude_code+claude_forfait"},
		{"claude_code+claude_forfait", "claw+chatgpt_forfait", "claw+anthropic_key"},
	} {
		if err := checkSlots([]string{"claude_code+claude_forfait", "codex+chatgpt_forfait"}, after); err == nil {
			t.Errorf("checkSlots accepted %v", after)
		}
	}
}

// seedEverySeat writes, in every seat, a document whose pair order is the
// v7 default, and beside it, but in the platform's single document, one
// that names no codex pair; the webhook configs also hold a sealed one.
func seedEverySeat(m *memStore) {
	for _, st := range seats {
		d := &memDoc{id: st.name + "-1", tenant: "team-a", policy: &llmroute.Policy{PairOrder: slices.Clone(v7Order)}, version: 3, updatedAt: t0}
		if st.single {
			d.id, d.tenant = "platform_credentials", ""
		}
		m.add(st.name, d)
		if !st.single {
			m.add(st.name, &memDoc{id: st.name + "-2", tenant: "team-b", policy: &llmroute.Policy{PairOrder: slices.Clone(cleanOrder)}, version: 7, updatedAt: t0})
		}
	}
	m.add(webhookConfigsCollection, &memDoc{id: "webhook-sealed", tenant: "team-c", policy: &llmroute.Policy{PairOrder: slices.Clone(v7Order)}, version: 2, updatedAt: t0, sealed: true, sealedBy: "ri-old"})
}

// The census reads every seat, counts each document whose pair order a
// rule rewrites but the sealed one, says what the apply writes, and
// writes nothing.
func TestTheCensusCountsEverySeat(t *testing.T) {
	m := newMemStore()
	seedEverySeat(m)
	before := m.state()
	c := census(t, memStep(m))
	if c.Count != int64(len(seats)) {
		t.Fatalf("census count = %d, want one per seat (%d):\n%s", c.Count, len(seats), strings.Join(c.Notes, "\n"))
	}
	if m.state() != before || m.swaps != 0 {
		t.Fatalf("the census wrote:\n%s\nwant\n%s", m.state(), before)
	}
	notes := strings.Join(c.Notes, "\n")
	for _, st := range seats {
		at := st.name + " " + st.name + "-1"
		if st.single {
			at = st.name
		}
		if st.tenant != "" {
			at += " (tenant team-a)"
		}
		want := "rewrite " + at + ": " + list(v7Order) + " → " + list(v7Rewritten)
		if !strings.Contains(notes, want) {
			t.Errorf("the census does not say the rewrite of %s:\nwant %q\nin\n%s", st.name, want, notes)
		}
		if strings.Contains(notes, "rewrite "+st.name+" "+st.name+"-2") {
			t.Errorf("the census rewrites %s-2, whose pair order names no codex pair", st.name)
		}
	}
	if !strings.Contains(notes, "sealed webhook_configs webhook-sealed (tenant team-c): "+list(v7Order)+" is left as it is: provision_frozen is set by a forge webhook migration (repo integration ri-old) and no writer unsets it, so the step never writes it and Verify counts it: the step does not reach applied while it remains; while ri-old still names it as its webhook config, a re-provision of ri-old that restates no routing is refused as diverged once the apply rewrote ri-old: restate its routing block") {
		t.Errorf("the census does not report the sealed webhook config:\n%s", notes)
	}
	wantSummary := "16 policy document(s) in the 8 seats, 16 with a pair order: 8 to rewrite (platform_settings/platform_credentials 1, llm_routing_policies 1, trigger_subscriptions 1, forge_provision_approvals 1, repo_integrations 1, scheduled_bots 1, schedule_launch_intents 1, webhook_configs 1), 1 sealed, "
	if !strings.HasPrefix(c.Notes[0], wantSummary) {
		t.Errorf("summary = %q, want it to open with %q", c.Notes[0], wantSummary)
	}
}

// The apply writes every rewrite against the document as it read it, with
// the stamps of its seat, and touches nothing else; verify then counts the
// sealed webhook config alone, and a second pass changes nothing: its
// census counts none and its apply writes nothing.
func TestTheApplyRewritesEverySeatAndASecondPassChangesNothing(t *testing.T) {
	m := newMemStore()
	seedEverySeat(m)
	s := memStep(m)
	ctx := context.Background()
	c := census(t, s)
	changed, err := s.ApplyCensused(ctx, mongoTarget, c.Count, c.Fingerprint)
	if err != nil || changed != int64(len(seats)) {
		t.Fatalf("apply = %d, %v; want %d rewritten", changed, err, len(seats))
	}
	stamped := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	for _, st := range seats {
		d := m.docs[st.name][0]
		if !slices.Equal(d.policy.PairOrder, v7Rewritten) {
			t.Errorf("%s: pair order %v, want %v", st.name, d.policy.PairOrder, v7Rewritten)
		}
		wantVersion := int64(3)
		if st.bumpVersion {
			wantVersion = 4
		}
		wantAt, wantBy := t0, ""
		if st.stampUpdatedAt {
			wantAt = stamped
		}
		if st.stampUpdatedBy {
			wantBy = UpdatedBy
		}
		if d.version != wantVersion || !d.updatedAt.Equal(wantAt) || d.updatedBy != wantBy {
			t.Errorf("%s: v%d at %s by %q, want v%d at %s by %q", st.name, d.version, d.updatedAt, d.updatedBy, wantVersion, wantAt, wantBy)
		}
		if !st.single {
			if kept := m.docs[st.name][1]; !slices.Equal(kept.policy.PairOrder, cleanOrder) || kept.version != 7 || !kept.updatedAt.Equal(t0) {
				t.Errorf("%s: the document naming no codex pair was written: %+v", st.name, kept)
			}
		}
	}
	if sealed := m.doc(webhookConfigsCollection, "webhook-sealed"); !slices.Equal(sealed.policy.PairOrder, v7Order) || sealed.version != 2 {
		t.Errorf("the sealed webhook config was written: v%d %v", sealed.version, sealed.policy.PairOrder)
	}
	if left, err := s.Verify(ctx, mongoSource); err != nil || left != 1 {
		t.Fatalf("verify = %d, %v; want the sealed webhook config alone", left, err)
	}
	applied := m.state()
	again := census(t, s)
	if again.Count != 0 || again.Fingerprint == c.Fingerprint {
		t.Fatalf("second census = %d (%s), want 0 under a new fingerprint", again.Count, again.Fingerprint)
	}
	if changed, err := s.ApplyCensused(ctx, mongoTarget, 0, again.Fingerprint); err != nil || changed != 0 {
		t.Fatalf("second apply = %d, %v; want nothing written", changed, err)
	}
	if m.state() != applied {
		t.Fatalf("the second pass wrote:\n%s\nwant\n%s", m.state(), applied)
	}
}

// A sealed webhook config naming a pair a rule rewrites is never written,
// and Verify counts it: the census counts what the apply writes, the
// apply writes the integration beside it, and Verify stays at one until
// the sealed config is gone. A sealed config whose pair order no rule
// rewrites is neither reported nor counted.
func TestVerifyCountsASealedConfigTheApplyNeverWrites(t *testing.T) {
	m := newMemStore()
	m.add("repo_integrations", &memDoc{id: "ri-1", tenant: "team-a", policy: &llmroute.Policy{PairOrder: slices.Clone(v7Order)}, version: 4, updatedAt: t0})
	m.add(webhookConfigsCollection, &memDoc{id: "wh-old", tenant: "team-a", policy: &llmroute.Policy{PairOrder: slices.Clone(v7Order)}, version: 5, updatedAt: t0, sealed: true, sealedBy: "ri-1"})
	m.add(webhookConfigsCollection, &memDoc{id: "wh-clean", tenant: "team-a", policy: &llmroute.Policy{PairOrder: slices.Clone(cleanOrder)}, version: 2, updatedAt: t0, sealed: true, sealedBy: "ri-x"})
	s := memStep(m)
	ctx := context.Background()
	c := census(t, s)
	if c.Count != 1 {
		t.Fatalf("census count = %d, want the integration alone", c.Count)
	}
	if notes := strings.Join(c.Notes, "\n"); strings.Contains(notes, "sealed webhook_configs wh-clean") {
		t.Fatalf("the census reports the sealed config naming no codex pair:\n%s", notes)
	}
	if n, err := s.ApplyCensused(ctx, mongoTarget, c.Count, c.Fingerprint); err != nil || n != 1 {
		t.Fatalf("apply = %d, %v; want the integration rewritten", n, err)
	}
	if sealed := m.doc(webhookConfigsCollection, "wh-old"); !slices.Equal(sealed.policy.PairOrder, v7Order) || sealed.version != 5 {
		t.Fatalf("the sealed webhook config was written: v%d %v", sealed.version, sealed.policy.PairOrder)
	}
	if left, err := s.Verify(ctx, mongoSource); err != nil || left != 1 {
		t.Fatalf("verify = %d, %v; want the sealed webhook config naming a codex pair counted alone", left, err)
	}
	m.docs[webhookConfigsCollection] = slices.DeleteFunc(m.docs[webhookConfigsCollection], func(d *memDoc) bool { return d.id == "wh-old" })
	if m.doc(webhookConfigsCollection, "wh-clean") == nil {
		t.Fatal("the sealed config naming no codex pair is gone with wh-old: the last verify would read nothing sealed")
	}
	if left, err := s.Verify(ctx, mongoSource); err != nil || left != 0 {
		t.Fatalf("verify once the sealed config naming a codex pair is gone = %d, %v; want 0", left, err)
	}
}

// Two applies that read the store before either writes (a --resume beside
// an apply still alive) write each document once: the second finds every
// document moved, writes none, and says so.
func TestTwoAppliesFromOneReadWriteEachDocumentOnce(t *testing.T) {
	m := newMemStore()
	seedEverySeat(m)
	s := memStep(m)
	ctx := context.Background()
	sv, err := surveyOf(ctx, m)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := s.write(ctx, m, sv); err != nil || n != int64(len(seats)) {
		t.Fatalf("first write = %d, %v", n, err)
	}
	once := m.state()
	n, err := s.write(ctx, m, sv)
	if n != 0 || !errors.Is(err, ErrMoved) || !strings.Contains(err.Error(), fmt.Sprintf("%d seat document(s) moved under the apply", len(seats))) {
		t.Fatalf("second write = %d, %v; want none written, each document reported moved", n, err)
	}
	if m.state() != once {
		t.Fatalf("the second write changed the store:\n%s\nwant\n%s", m.state(), once)
	}
}

// An edit landing between the apply's read and its write is never
// overwritten: the apply writes the others, fails naming it, and --resume
// reads the edited document and rewrites what the edit left, the edit
// kept.
func TestAConcurrentEditIsKeptAndReadAgainByTheResume(t *testing.T) {
	m := newMemStore()
	seedEverySeat(m)
	s := memStep(m)
	ctx := context.Background()
	edited := []string{"codex+openai_key", "claude_code+claude_forfait"}
	m.beforeSwap = func(seat, id string) {
		if seat == "trigger_subscriptions" && id == "trigger_subscriptions-1" {
			d := m.doc(seat, id)
			d.policy.PairOrder, d.version = slices.Clone(edited), d.version+1
		}
	}
	c := census(t, s)
	changed, err := s.ApplyCensused(ctx, mongoTarget, c.Count, c.Fingerprint)
	if changed != int64(len(seats)-1) || !errors.Is(err, ErrMoved) || !strings.Contains(err.Error(), "trigger_subscriptions trigger_subscriptions-1 (tenant team-a) was written or deleted since this apply read it") {
		t.Fatalf("apply = %d, %v; want the others written and the edited subscription named", changed, err)
	}
	d := m.doc("trigger_subscriptions", "trigger_subscriptions-1")
	if !slices.Equal(d.policy.PairOrder, edited) || d.version != 4 {
		t.Fatalf("the edit was overwritten: v%d %v", d.version, d.policy.PairOrder)
	}
	m.beforeSwap = nil
	resumed, err := surveyOf(ctx, m)
	if err != nil || resumed.count != 1 {
		t.Fatalf("the resume's census = %d, %v; want the edited subscription alone", resumed.count, err)
	}
	if n, err := s.write(ctx, m, resumed); err != nil || n != 1 {
		t.Fatalf("the resume = %d, %v", n, err)
	}
	if !slices.Equal(d.policy.PairOrder, []string{"claw+openai_key", "claude_code+claude_forfait"}) || d.version != 5 {
		t.Fatalf("after the resume: v%d %v, want the edit rewritten at v5", d.version, d.policy.PairOrder)
	}
}

// The fingerprint follows what the apply writes: a moved pair order, or a
// document to rewrite written since, moves it, and the census-bound apply
// then writes nothing; a schedule the ticker claimed since, which stamps
// its updated_at and no token its writers commit against, does not, and
// the apply writes under the earlier census; a document the apply does not
// write moves it only when its pair order moves. An apply whose count is
// not the census's is refused before any write.
func TestTheFingerprintFollowsWhatTheApplyWrites(t *testing.T) {
	ctx := context.Background()
	fresh := func() (*memStore, *Step, migrate.Census) {
		m := newMemStore()
		seedEverySeat(m)
		s := memStep(m)
		return m, s, census(t, s)
	}
	for _, c := range []struct {
		name  string
		edit  func(m *memStore)
		moves bool
	}{
		{"a document to rewrite written since", func(m *memStore) { m.doc("repo_integrations", "repo_integrations-1").version++ }, true},
		{"a schedule to rewrite claimed by a tick since", func(m *memStore) { m.doc("scheduled_bots", "scheduled_bots-1").updatedAt = t0.Add(time.Minute) }, false},
		{"a pair order the apply does not write, moved", func(m *memStore) {
			m.doc("repo_integrations", "repo_integrations-2").policy.PairOrder = []string{"claw+openai_key"}
		}, true},
		{"a document the apply does not write, written since", func(m *memStore) { m.doc("repo_integrations", "repo_integrations-2").version++ }, false},
	} {
		m, s, before := fresh()
		c.edit(m)
		after := census(t, s)
		if moved := after.Fingerprint != before.Fingerprint; moved != c.moves {
			t.Errorf("%s: the fingerprint moved = %v, want %v", c.name, moved, c.moves)
			continue
		}
		if !c.moves {
			if n, err := s.ApplyCensused(ctx, mongoTarget, before.Count, before.Fingerprint); err != nil || n != before.Count {
				t.Errorf("%s: apply under the earlier census = %d, %v; want the %d rewritten", c.name, n, err, before.Count)
			}
			continue
		}
		state := m.state()
		if n, err := s.ApplyCensused(ctx, mongoTarget, before.Count, before.Fingerprint); n != 0 || !errors.Is(err, migrate.ErrSnapshotMoved) {
			t.Errorf("%s: apply under the earlier census = %d, %v; want ErrSnapshotMoved", c.name, n, err)
		}
		if m.state() != state || m.swaps != 0 {
			t.Errorf("%s: the refused apply wrote", c.name)
		}
	}
	m, s, before := fresh()
	var mismatch *migrate.CountMismatchError
	if n, err := s.Apply(ctx, mongoTarget, before.Count-1); n != 0 || !errors.As(err, &mismatch) || mismatch.Live != before.Count {
		t.Fatalf("apply under another count = %d, %v; want a CountMismatchError", n, err)
	}
	if m.swaps != 0 {
		t.Fatal("the refused apply wrote")
	}
}

// The report names what the step does not rewrite: codex pairs no rule
// covers, pair orders without the gateway pair, Override cells pinning
// codex, a parked approval whose reviewed installation the apply rewrites,
// the bot sources' manifests, the runs that froze a codex pair, the scopes
// holding both an OpenAI key and a ChatGPT forfait, and the env.
func TestTheReportNamesWhatTheStepLeaves(t *testing.T) {
	m := newMemStore()
	m.add("repo_integrations", &memDoc{id: "ri-1", tenant: "team-a", policy: &llmroute.Policy{PairOrder: []string{"codex+chatgpt_forfait", "codex+anthropic_key"}}})
	m.add(webhookConfigsCollection, &memDoc{id: "wh-1", tenant: "team-a", policy: &llmroute.Policy{
		PairOrder: slices.Clone(cleanOrder),
		Overrides: []llmroute.Override{{Selector: "review", Backend: llmroute.HarnessCodex}, {Selector: "*", Backend: llmroute.HarnessClaw}},
	}})
	m.add(forgeApprovals, &memDoc{id: "ap-1", tenant: "team-a", policy: &llmroute.Policy{Strict: new(bool)},
		expected: &expectation{IntegrationID: "ri-1", Version: 6, WebhookID: "wh-1", WebhookVersion: 2}})
	m.add(forgeApprovals, &memDoc{id: "ap-2", tenant: "team-b", policy: &llmroute.Policy{Strict: new(bool)},
		expected: &expectation{IntegrationID: "ri-other", WebhookID: "wh-1"}})
	m.bots = []botsource.BotSource{
		{ID: "b1", TenantID: "team-a", Slug: "codexy", Version: 3, Files: map[string]string{"manifest.yaml": "name: codexy\nrouting:\n  pair_order: [codex+chatgpt_forfait, claw+openai_compatible_key]\n"}},
		{ID: "b2", TenantID: "team-b", Slug: "broken", Version: 1, Files: map[string]string{"manifest.yaml": "name: broken\nno_such_key: 1\n"}},
		{ID: "b3", TenantID: "team-b", Slug: "plain", Version: 2, Files: map[string]string{"manifest.yaml": "name: plain\nrouting:\n  pair_order: [claw+anthropic_key]\n"}},
		{ID: "b4", TenantID: "team-c", Slug: "none", Version: 1, Files: map[string]string{"main.bot": "dsl: 2\n"}},
	}
	m.runs = []frozenRun{{id: "run-1", status: "paused_waiting_human", tenant: "team-a", order: []string{"claude_code+claude_forfait", "codex+chatgpt_forfait"}}}
	m.forfaits = []string{"team team-a", "user u1", "team team-a", "platform"}
	m.keys = []string{"team team-b", "user u1", "platform"}
	c := census(t, memStep(m, "codex+openai_key", "claw+anthropic_key"))
	if c.Count != 1 {
		t.Fatalf("count = %d, want the integration alone", c.Count)
	}
	notes := strings.Join(c.Notes, "\n")
	for _, want := range []string{
		"rewrite repo_integrations ri-1 (tenant team-a): [codex+chatgpt_forfait, codex+anthropic_key] → [claw+chatgpt_forfait, codex+anthropic_key]",
		"codex repo_integrations ri-1 (tenant team-a): [codex+anthropic_key] name the codex harness and no rule rewrites them: left as they are",
		"no-gateway repo_integrations ri-1 (tenant team-a): the pair order names no claw+openai_compatible_key",
		`override webhook_configs wh-1 (tenant team-a): the cell "review" pins backend codex: left as it is`,
		"approval forge_provision_approvals ap-1 (tenant team-a): the apply rewrites its integration ri-1 (reviewed at version 6), which bumps the version it reviewed: approving it afterwards is refused",
		"manifest team-a/codexy (b1 v3) manifest.yaml: pair_order names [codex+chatgpt_forfait]; the step rewrites no bot source: a new version of the bot is its author's, naming [claw+chatgpt_forfait, claw+openai_compatible_key]",
		"undecodable team-b/broken (b2 v1) manifest.yaml: ",
		"no-gateway team-b/plain (b3 v2) manifest.yaml: the pair order names no claw+openai_compatible_key",
		"run run-1 (paused_waiting_human, tenant team-a): it froze [codex+chatgpt_forfait] at its launch, and a resume replays that pair order",
		"key-and-forfait platform: holds an OpenAI key and a ChatGPT forfait",
		"key-and-forfait user u1: holds an OpenAI key and a ChatGPT forfait",
		"env ITERION_PLATFORM_PAIR_ORDER: this process reads [codex+openai_key, claw+anthropic_key], naming [codex+openai_key]; the step rewrites no env: the deployment's value is its operator's, rewritten [claw+openai_key, claw+anthropic_key]",
		"no-gateway env ITERION_PLATFORM_PAIR_ORDER: the pair order names no claw+openai_compatible_key",
	} {
		if !strings.Contains(notes, want) {
			t.Errorf("the report lacks %q:\n%s", want, notes)
		}
	}
	for _, unwanted := range []string{"approval forge_provision_approvals ap-2", "key-and-forfait team team-a", "key-and-forfait team team-b", "team-c/none", "no-gateway webhook_configs", "codexy (b1 v3) manifest.yaml: the pair order names no"} {
		if strings.Contains(notes, unwanted) {
			t.Errorf("the report names %q:\n%s", unwanted, notes)
		}
	}
	wantSummary := "4 policy document(s) in the 8 seats, 2 with a pair order: 1 to rewrite (repo_integrations 1), 0 sealed, 1 keep a codex pair no rule rewrites, 1 name no gateway pair; 1 Override cell(s) pin backend codex; 1 parked approval(s) reviewed what the apply rewrites; 1 bot source(s) name a codex pair, 1 hold an undecodable manifest; 1 run(s) that may run again froze a codex pair; 2 scope(s) hold an OpenAI key and a ChatGPT forfait; ITERION_PLATFORM_PAIR_ORDER names a codex pair"
	if c.Notes[0] != wantSummary {
		t.Errorf("summary =\n%q\nwant\n%q", c.Notes[0], wantSummary)
	}
	if s := census(t, memStep(newMemStore())).Notes[0]; !strings.HasSuffix(s, "0 to rewrite (none), 0 sealed, 0 keep a codex pair no rule rewrites, 0 name no gateway pair; 0 Override cell(s) pin backend codex; 0 parked approval(s) reviewed what the apply rewrites; 0 bot source(s) name a codex pair, 0 hold an undecodable manifest; 0 run(s) that may run again froze a codex pair; 0 scope(s) hold an OpenAI key and a ChatGPT forfait; ITERION_PLATFORM_PAIR_ORDER is unset in this process") {
		t.Errorf("the summary of an empty store = %q", s)
	}
}

// forgeApprovals is the approvals seat's name.
const forgeApprovals = "forge_provision_approvals"

// The step applies to the Mongo store only, and says why not elsewhere.
func TestTheStepAppliesToTheMongoStoreOnly(t *testing.T) {
	s := &Step{}
	if ok, _ := s.AppliesTo(migrate.BackendMongo); !ok {
		t.Fatal("the step does not apply to the Mongo store")
	}
	if ok, why := s.AppliesTo(migrate.BackendFS); ok || !strings.Contains(why, "cloud store") {
		t.Fatalf("on a filesystem store: %v %q, want not applicable with its reason", ok, why)
	}
	if _, err := s.Census(context.Background(), migrate.Source{Backend: migrate.BackendFS}); err == nil {
		t.Fatal("a census of a filesystem source did not fail")
	}
	if _, err := s.Apply(context.Background(), migrate.Target{Backend: migrate.BackendFS}, 0); err == nil {
		t.Fatal("an apply to a filesystem target did not fail")
	}
}

// decodeRow reads the policy, the stored pair order, the fence, the seal
// and a parked approval's reviewed installation off a projected document,
// and fails naming the document when its policy does not decode.
func TestDecodeRowReadsWhatTheWriteFencesOn(t *testing.T) {
	webhooks := seats[len(seats)-1]
	doc, err := bson.Marshal(bson.D{
		{Key: "_id", Value: "wh-9"}, {Key: "tenant_id", Value: "team-a"},
		{Key: "routing", Value: bson.D{{Key: "pair_order", Value: bson.A{"codex+openai_key"}}}},
		{Key: "version", Value: int64(5)}, {Key: "provision_frozen", Value: true}, {Key: "provision_integration_id", Value: "ri-9"},
	})
	if err != nil {
		t.Fatal(err)
	}
	r, err := decodeRow(webhooks, doc)
	if err != nil {
		t.Fatal(err)
	}
	if r.label != "wh-9" || r.tenant != "team-a" || !slices.Equal(r.policy.PairOrder, []string{"codex+openai_key"}) || !r.sealed || r.sealedBy != "ri-9" ||
		r.fenced.Type != bson.TypeInt64 || r.fenced.Int64() != 5 || r.pairOrder.Type != bson.TypeArray {
		t.Fatalf("decodeRow = %+v", r)
	}
	approvals := seats[3]
	doc, err = bson.Marshal(bson.D{
		{Key: "_id", Value: "ap-9"}, {Key: "routing", Value: bson.D{{Key: "strict", Value: true}}},
		{Key: "expected", Value: bson.D{{Key: "integration_id", Value: "ri-9"}, {Key: "version", Value: int64(4)}, {Key: "webhook_id", Value: "wh-9"}, {Key: "webhook_version", Value: int64(2)}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if r, err = decodeRow(approvals, doc); err != nil || r.expected == nil || *r.expected != (expectation{IntegrationID: "ri-9", Version: 4, WebhookID: "wh-9", WebhookVersion: 2}) || r.pairOrder.Type != 0 || r.fenced.Type != 0 {
		t.Fatalf("decodeRow of an approval = %+v, %v", r, err)
	}
	intents := seats[6]
	doc, err = bson.Marshal(bson.D{
		{Key: "_id", Value: "sched-1:2026-12-17T12:00:00Z"}, {Key: "done", Value: false},
		{Key: "schedule", Value: bson.D{{Key: "tenant_id", Value: "team-b"}, {Key: "routing", Value: bson.D{{Key: "pair_order", Value: bson.A{"codex+chatgpt_forfait"}}}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if r, err = decodeRow(intents, doc); err != nil || r.tenant != "team-b" || r.pairOrder.Type != bson.TypeArray || !slices.Equal(r.policy.PairOrder, []string{"codex+chatgpt_forfait"}) {
		t.Fatalf("decodeRow of a launch intent = %+v, %v", r, err)
	}
	doc, err = bson.Marshal(bson.D{{Key: "_id", Value: "wh-bad"}, {Key: "routing", Value: bson.D{{Key: "pair_order", Value: "codex+openai_key"}}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := decodeRow(webhooks, doc); err == nil || !strings.Contains(err.Error(), "webhook_configs wh-bad: decode the routing policy") {
		t.Fatalf("decodeRow of a policy that does not decode: %v", err)
	}
}

// A credential owner names its scope as the credential walk keys it.
func TestScopesOfOwnersAndKeys(t *testing.T) {
	for _, c := range [][2]string{
		{scopeOfOwner("platform:"), "platform"},
		{scopeOfOwner("orgtier:o1"), "org o1"},
		{scopeOfOwner("org:t1"), "team t1"},
		{scopeOfOwner("u1"), "user u1"},
		{scopeOfKey("platform:", ""), "platform"},
		{scopeOfKey("orgtier:o1", ""), "org o1"},
		{scopeOfKey("t1", "u1"), "user u1"},
		{scopeOfKey("t1", ""), "team t1"},
	} {
		if c[0] != c[1] {
			t.Errorf("scope %q, want %q", c[0], c[1])
		}
	}
}
