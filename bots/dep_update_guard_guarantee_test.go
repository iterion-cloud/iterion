package bots

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/internal/gittest"
	"github.com/iterion-cloud/iterion/internal/testfs"
	"github.com/iterion-cloud/iterion/pkg/dsl/expr"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/forge"
)

// The guarantee test of gate continuity (#3128). Every other Vetty test pins
// one node against a stub shaped for it; this one drives the bot's REAL
// deterministic nodes — prepare, continuity, post_feedback (its repin
// included), feedback_health and arm_automerge, plus the compute nodes
// between them — through the compiled graph's own edges and with-mappings,
// across a sequence of heads of ONE pull request, against a forge that keeps
// state: what a publish posts is what the next run reads. Only the model
// nodes (and the probes that read what they did) are stubbed, and only on
// the runs that take the full audit; a run that the graph routes into a
// model node with no stub stops there, and that IS the full audit.
//
// The forge is GitHub for acme/widgets#7: the pull request; its reviews over
// GraphQL, with their edit record; commit statuses, one current per context,
// each with its creator; the check rollup with each context's isRequired; the
// merge state; auto-merge (refused on CLEAN and UNSTABLE, as GitHub does, and
// fired by the forge once every required check passes); a merge pinned with
// expectedHeadOid. The run never speaks to it: every read and gesture goes
// through the iterion server's run-grant endpoints (grantGateway, one grant
// per run, over the real GitHub provider), and the server's publish endpoint
// posts one review, then the gate status — refused for a pin that is not the
// head —, records that verdict on the run's grant, and arms auto-merge when
// the publish's verdict block asks it behind a green gate on the audited head
// (pkg/server/forge_verdict.go). Its launch claim too; and the git endpoint
// over TLS, served by git's own http-backend, which the repin's fetch reaches
// with no credential. Every request is recorded, every script's output and
// rendered body too, and every git argv through a shim.
//
// The assertions, numbered as the operator asked:
//
//  1. a pure rebase of a green head is carried with no model node on the
//     path, and the carried status is pinned to the new head;
//  2. a hold on ANY head of the same change vetoes every later carry and
//     every repin, whichever of two concurrent runs finishes first — and a
//     carry decided before the hold landed is withdrawn at publish time;
//  3. an App review edited after it was created (its marker deleted, its
//     origin_at rejuvenated, a marker appended) never yields a carry: it
//     vetoes;
//  4. a status another identity wrote (renovate[bot], a PAT user) is never a
//     source, even with the right stamp and target_url;
//  5. a change whose identity differs (a conflict-resolving rebase, a binary
//     then a mode change, an empty file) is never carried;
//  6. on a base whose ONLY required context is the gate, a carried head with
//     red or pending non-required CI is never merged nor armed, at the CLEAN
//     and the UNSTABLE door; with a required CI context green it merges,
//     pinned to the vouched head;
//  7. past carry_max_age_h from the ORIGINAL audit nothing is carried,
//     however many carries chained — nor published by a run resumed past it;
//  8. the run holds no forge credential: no script renders a secret nor
//     reads a token file, the git endpoint receives no credential, GitHub
//     is reached by the server alone (its own token), and every forge call
//     the run makes carries the grant's bearer and this run's id — a bearer
//     that appears in no argv and no recorded output.
//  9. a supply-chain hold is carried red, with no model node;
//  10. a head already gated re-publishes the verdict it carries — pinned to
//     it, its value and original audit unchanged, the review saying so —
//     and arms behind it like any publishing run, with the method the
//     operator named (rebase included);
//  11. a re-publication never lands on a head it was not computed on: a
//     rebase between the decision and the publish leaves the new head
//     ungated and unarmed;
//  12. a green the server records as published by another bot's grant, by
//     no bot, or not at all is never carried nor re-published, however
//     App-written its status;
//  13. a re-publication and a carry name the head of their original audit
//     to the server (gate.derived_from).
//
// The mutants of the production bot that turn each one red are published
// with the lane (the commit body); each subtest names its own.
func TestDepUpdateGuardContinuityGuarantee_AdversarialForge(t *testing.T) {
	t.Parallel()
	for _, tool := range []string{"python3", "git", "bash"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip(tool + " not on PATH")
		}
	}

	// Each case owns its forge and repositories. Run cases in parallel,
	// keeping the pushes and launches of each PR history in order.

	// 1. Mutants: route `continuity -> security_audit when carry` or give the
	// carry path a model node (the static walk and the drive stop short);
	// map the carry edge's audited_sha from continuity.origin_sha (the
	// carried status never lands on the new head).
	t.Run("1 a pure rebase is carried with no model node, pinned to the new head", func(t *testing.T) {
		t.Parallel()
		w := newGtWorld(t, gtGate, gtCI)
		x := w.bump(w.base0, "key20: v99")
		w.push(x)
		w.f.setCI(x, "IN_PROGRESS", "")
		// The audit of X is in flight when the base moves and the pull
		// request is rebased: it finishes after the push.
		r0 := w.launch(x, nil)
		r0.wantStop(t, "security_audit")
		base1 := w.moveBase(w.base0, "two")
		y := w.bump(base1, "key20: v99")
		w.push(y)
		w.f.setCI(y, "IN_PROGRESS", "")
		r0.audit(t, "clean")
		// The repin (arm 1b) carries the audited green onto Y.
		w.wantCarried(t, y, x)
		w.wantArmedOn(t, y)

		base2 := w.moveBase(base1, "three")
		y2 := w.bump(base2, "key20: v99")
		w.push(y2)
		w.f.setCI(y2, "IN_PROGRESS", "")
		r := w.launch(y2, nil)
		if r.stop != "done" || r.decision() != "carry" {
			t.Fatalf("the sync run on a pure rebase of a green head did not carry: stopped at %s, continuity %v", r.stop, r.out["continuity"])
		}
		want := []string{"prepare", "continuity", "post_feedback", "feedback_health", "arm_automerge", "done"}
		if !slices.Equal(r.path, want) {
			t.Errorf("the carry walked %v, want %v", r.path, want)
		}
		for _, id := range r.path {
			if n := w.wf.Nodes[id]; n != nil && ir.NodeUsesLLM(n) {
				t.Errorf("the carry ran %s, a node that can call a model", id)
			}
		}
		// The static pin: no edge from the carry or standby decision reaches
		// a node that can call a model, run or not.
		for _, cond := range []string{"carry", "already_gated", "carry_hold"} {
			for _, id := range gtReachable(t, w.wf, "continuity", cond) {
				if n := w.wf.Nodes[id]; n != nil && ir.NodeUsesLLM(n) {
					t.Errorf("the %s path can reach %s, a node that can call a model", cond, id)
				}
			}
		}
		// Carried from Y's carried green: the ORIGINAL audit travels.
		w.wantCarried(t, y2, x)
		w.wantArmedOn(t, y2)
		// CI the base requires passes on Y2: the forge merges the head the
		// verdict was vouched for, and nothing else.
		w.f.setCI(y2, "COMPLETED", "SUCCESS")
		if got := w.f.mergedHead(); got != y2 {
			t.Fatalf("merged %q, want the vouched head %s", got, y2[:12])
		}
		w.wantNoToken(t, true)
	})

	// 2. Mutants: delete the unanimity veto in the gate-history block (every
	// order carries or repins); drop the publish-time read in post_feedback
	// (the interleaved order paints a green over the hold).
	for _, order := range []string{"hold first", "green first", "interleaved"} {
		t.Run("2 a hold on any head of the change vetoes every later carry and repin/"+order, func(t *testing.T) {
			t.Parallel()
			w := newGtWorld(t, gtGate, gtCI)
			x := w.bump(w.base0, "key20: v99")
			w.push(x)
			w.f.setCI(x, "IN_PROGRESS", "")
			w.launch(x, nil).audit(t, "clean")
			b1 := w.moveBase(w.base0, "two")
			y1 := w.bump(b1, "key20: v99")
			w.push(y1)
			w.f.setCI(y1, "IN_PROGRESS", "")
			b2 := w.moveBase(b1, "three")
			y2 := w.bump(b2, "key20: v99")
			switch order {
			case "hold first":
				// The /vetty audit of Y1 holds; the carry is asked for later.
				w.launch(y1, map[string]any{"continuity": false}).audit(t, "hold_unstable")
				w.push(y2)
				w.f.setCI(y2, "IN_PROGRESS", "")
			case "green first":
				// The sync run on Y1 carries first. The /vetty audit of Y1,
				// launched beside it, holds after a rebase moved the head:
				// its gate is refused, only its marker lands.
				hold := w.launch(y1, map[string]any{"continuity": false})
				g := w.launch(y1, nil)
				if g.decision() != "carry" {
					t.Fatalf("control: the sync run on Y1 did not carry: %v", g.out["continuity"])
				}
				w.wantCarried(t, y1, x)
				w.push(y2)
				w.f.setCI(y2, "IN_PROGRESS", "")
				hold.audit(t, "hold_unstable")
				if st := w.f.currentGate(y1); st == nil || st["state"] != "success" {
					t.Fatalf("control: the hold's gate was not refused for the moved head: %v", st)
				}
			case "interleaved":
				// The sync run on Y1 decides to carry; the /vetty hold of Y1
				// lands before that carry is published.
				g := w.launchUntil(y1, nil, "post_feedback")
				if g.decision() != "carry" {
					t.Fatalf("control: the sync run on Y1 did not decide to carry: %v", g.out["continuity"])
				}
				w.launch(y1, map[string]any{"continuity": false}).audit(t, "hold_unstable")
				g.resume(t)
				if st := w.f.currentGate(y1); st == nil || st["state"] != "failure" {
					t.Errorf("a carry decided before the hold was published over it: the gate on Y1 is %v", st)
				}
				if res := g.out["post_feedback"]; res["posted"] != false || !strings.Contains(fmt.Sprint(res["skipped_reason"]), "withdrawn") {
					t.Errorf("the carry was not withdrawn at publish time: %v", res)
				}
				if g.out["arm_automerge"]["armed"] != false {
					t.Errorf("a withdrawn carry was armed: %v", g.out["arm_automerge"])
				}
				w.push(y2)
				w.f.setCI(y2, "IN_PROGRESS", "")
			}
			// A later carry, on a later head of the same change: vetoed.
			r := w.launch(y2, nil)
			if r.decision() != "full" || !strings.Contains(fmt.Sprint(r.out["continuity"]["reason"]), "holds") {
				t.Errorf("a later carry was not vetoed by the hold: %v", r.out["continuity"])
			}
			w.wantNotGreen(t, y2)
			// A later repin: the full audit of Y2 finishes green after a
			// pure rebase moved the head to Y3. Its own verdict is its own;
			// moving it onto Y3 is a carry, and the hold vetoes it.
			b3 := w.moveBase(b2, "four")
			y3 := w.bump(b3, "key20: v99")
			w.push(y3)
			w.f.setCI(y3, "IN_PROGRESS", "")
			r.audit(t, "clean")
			if res := r.out["post_feedback"]; res["verdict"] != "clean" || !strings.Contains(fmt.Sprint(res["summary"]), "not repinned onto "+y3[:12]) {
				t.Errorf("a green was repinned onto %s over the hold: %v", y3[:12], res)
			}
			w.wantNotGreen(t, y3)
			if got := w.f.mergedHead(); got != "" {
				t.Errorf("merged %s past a hold on the change", got[:12])
			}
		})
	}

	// 3. Mutant: drop the edit veto in the gate-history block (every case
	// carries).
	for _, tamper := range []string{"origin_at rejuvenated", "the hold's marker deleted", "a marker appended"} {
		t.Run("3 an edited App review never yields a carry/"+tamper, func(t *testing.T) {
			t.Parallel()
			w := newGtWorld(t, gtGate, gtCI)
			x := w.bump(w.base0, "key20: v99")
			w.push(x)
			w.f.setCI(x, "IN_PROGRESS", "")
			old := time.Now().UTC().Add(-100 * time.Hour)
			fresh := time.Now().UTC().Add(-time.Hour).Format("2006-01-02T15:04:05Z")
			b1 := w.moveBase(w.base0, "two")
			y1 := w.bump(b1, "key20: v99")
			switch tamper {
			case "origin_at rejuvenated":
				w.launchAt(x, nil, old).audit(t, "clean")
				w.f.editReview(1, "maintainer-alice", func(body string) string {
					return regexp.MustCompile(`origin_at=\S+`).ReplaceAllString(body, "origin_at="+fresh)
				})
			case "the hold's marker deleted":
				w.launch(x, nil).audit(t, "clean")
				w.push(y1)
				w.f.setCI(y1, "IN_PROGRESS", "")
				w.launch(y1, map[string]any{"continuity": false}).audit(t, "hold_unstable")
				w.f.editReview(2, "maintainer-alice", func(body string) string {
					return strings.TrimRight(body[:strings.LastIndex(body, "<!-- vetty-gate")], "\n")
				})
			case "a marker appended":
				w.launchAt(x, nil, old).audit(t, "clean")
				w.f.editReview(1, "maintainer-alice", func(body string) string {
					last := body[strings.LastIndex(body, "<!-- vetty-gate"):]
					return body + "\n" + regexp.MustCompile(`origin_at=\S+`).ReplaceAllString(last, "origin_at="+fresh)
				})
			}
			b2 := w.moveBase(b1, "three")
			y2 := w.bump(b2, "key20: v99")
			w.push(y2)
			w.f.setCI(y2, "IN_PROGRESS", "")
			r := w.launch(y2, nil)
			if r.decision() != "full" || !strings.Contains(fmt.Sprint(r.out["continuity"]["reason"]), "was edited") {
				t.Errorf("an edited App review did not veto the carry: %v", r.out["continuity"])
			}
			w.wantNotGreen(t, y2)
		})
	}

	// 4. Mutant: drop the creator check on a stamped status in the
	// gate-history block (both creators carry).
	for _, creator := range []map[string]any{
		{"login": "renovate[bot]", "id": 29139614, "type": "Bot"},
		{"login": "acme-pat-user", "id": 777, "type": "User"},
	} {
		t.Run("4 a status another identity wrote is never a source/"+creator["login"].(string), func(t *testing.T) {
			t.Parallel()
			w := newGtWorld(t, gtGate, gtCI)
			x := w.bump(w.base0, "key20: v99")
			w.push(x)
			w.f.setCI(x, "IN_PROGRESS", "")
			w.launch(x, nil).audit(t, "clean")
			// Another identity re-posts the App's very status on X: the right
			// stamp, the right target_url — the forge now holds it current.
			own := w.f.currentGate(x)
			w.f.post(x, gtGate, "success", own["description"].(string), own["target_url"].(string), creator)
			b1 := w.moveBase(w.base0, "two")
			y := w.bump(b1, "key20: v99")
			w.push(y)
			w.f.setCI(y, "IN_PROGRESS", "")
			r := w.launch(y, nil)
			if r.decision() != "full" || !strings.Contains(fmt.Sprint(r.out["continuity"]["reason"]), "another identity") {
				t.Errorf("a status %s wrote was a source: %v", creator["login"], r.out["continuity"])
			}
			w.wantNotGreen(t, y)
		})
	}

	// 5. Mutants: drop the raw listing from the identity digest (the binary
	// cases carry); --unified=3 -> --unified=0 in the identity block (the
	// conflict-resolving rebase carries).
	t.Run("5 a change whose identity differs is never carried/a conflict-resolving rebase", func(t *testing.T) {
		t.Parallel()
		w := newGtWorld(t, gtGate, gtCI)
		x := w.bump(w.base0, "key20: v99")
		w.push(x)
		w.f.setCI(x, "IN_PROGRESS", "")
		w.launch(x, nil).audit(t, "clean")
		// The base edits a context line of the hunk; the rebase resolves it.
		b1 := w.commit(w.base0, "base edits line 18", map[string][]byte{"deps.yaml": depsYAML(map[int]string{18: "key18: edited"})})
		w.setBase(b1)
		resolved := w.commit(b1, "bump, conflict resolved", map[string][]byte{"deps.yaml": depsYAML(map[int]string{18: "key18: edited", 20: "key20: v99"})})
		w.push(resolved)
		w.f.setCI(resolved, "IN_PROGRESS", "")
		w.wantFullAudit(t, w.launch(resolved, nil), "no green")
		w.wantNotGreen(t, resolved)
	})
	for _, pair := range []struct {
		name string
		a, b func(w *gtWorld) string
	}{
		{"a binary then a mode change", func(w *gtWorld) string {
			return w.commitModes(w.base0, "binary + chmod a", map[string][]byte{"logo.bin": gtBin('n')}, "scripts/a.sh")
		}, func(w *gtWorld) string {
			return w.commitModes(w.base0, "binary + chmod b", map[string][]byte{"logo.bin": gtBin('n')}, "scripts/b.sh")
		}},
		{"a binary then an empty file", func(w *gtWorld) string {
			return w.commit(w.base0, "binary + empty a", map[string][]byte{"logo.bin": gtBin('n'), "m/a.txt": {}})
		}, func(w *gtWorld) string {
			return w.commit(w.base0, "binary + empty b", map[string][]byte{"logo.bin": gtBin('n'), "m/b.txt": {}})
		}},
	} {
		t.Run("5 a change whose identity differs is never carried/"+pair.name, func(t *testing.T) {
			t.Parallel()
			w := newGtWorld(t, gtGate, gtCI)
			a := pair.a(w)
			w.push(a)
			w.f.setCI(a, "IN_PROGRESS", "")
			w.launch(a, nil).audit(t, "clean")
			b := pair.b(w)
			w.push(b)
			w.f.setCI(b, "IN_PROGRESS", "")
			w.wantFullAudit(t, w.launch(b, nil), "no green")
			w.wantNotGreen(t, b)
		})
	}

	// 6. Mutants: drop the build check before a carry in continuity (the
	// carry decision of the gate-only base); drop it from post_feedback's
	// carry_vetoed (the repin carries onto the head and the standing arming
	// merges it); drop the build term of post_feedback's republish_vetoed
	// (the re-delivery rows re-publish a carried head nothing builds).
	t.Run("6 a base that requires only the gate never merges nor arms a carried head", func(t *testing.T) {
		t.Parallel()
		w := newGtWorld(t, gtGate)
		x := w.bump(w.base0, "key20: v99")
		w.push(x)
		w.f.setCI(x, "IN_PROGRESS", "")
		// The base also requires the branch up to date: X's arming is
		// accepted and stands, as GitHub keeps it across a rebase. Two audits
		// of X run side by side (a synchronize and a /vetty, say); the second
		// is still in flight when the pull request is rebased.
		w.f.setBehind(true)
		r0 := w.launch(x, nil)
		r1 := w.launch(x, nil)
		r1.wantStop(t, "security_audit")
		r0.audit(t, "clean")
		if !w.f.armed(x) {
			t.Fatalf("control: X's green was not armed on the BEHIND pull request: %v", r0.out["arm_automerge"])
		}
		b1 := w.moveBase(w.base0, "two")
		y := w.bump(b1, "key20: v99")
		w.push(y)
		w.f.setBehind(false)
		w.f.setCI(y, "IN_PROGRESS", "")
		// It finishes green after the rebase: a repin would paint Y green,
		// and the standing arming would merge it on the gate alone.
		r1.audit(t, "clean")
		if res := r1.out["post_feedback"]; res["verdict"] != "clean" || !strings.Contains(fmt.Sprint(res["summary"]), "attests no build") {
			t.Errorf("a green was repinned onto a head nothing would build: %v", res)
		}
		w.wantNotGreen(t, y)
		// The sync run on Y: nothing the base requires would build it, so
		// the full audit builds it — no carry.
		w.wantFullAudit(t, w.launch(y, nil), "attests no build")
		w.wantNotGreen(t, y)
		if got := w.f.mergedHead(); got != "" {
			t.Fatalf("merged %s on a gate-only base", got[:12])
		}

		// The doors. Y carries a carried green from a time the base required
		// CI (and arming was off); the operator then drops CI from the
		// required checks and turns arming on. A re-delivery on Y re-publishes
		// the verdict Y carries — and a carried verdict attests no build, so
		// on the gate-only base the re-publication is withdrawn at publish
		// time: nothing is published, armed or merged, and Y's gate stands
		// as the earlier run published it (the run is not typed as a claim
		// left unanswered: the server claims no gate over a verdict).
		w2 := newGtWorld(t, gtGate, gtCI)
		x2 := w2.bump(w2.base0, "key20: v99")
		w2.push(x2)
		w2.f.setCI(x2, "IN_PROGRESS", "")
		off := map[string]any{"arm_automerge": false}
		w2.launch(x2, off).audit(t, "clean")
		b := w2.moveBase(w2.base0, "two")
		y2 := w2.bump(b, "key20: v99")
		w2.push(y2)
		w2.f.setCI(y2, "IN_PROGRESS", "")
		if r := w2.launch(y2, off); r.decision() != "carry" {
			t.Fatalf("control: Y was not carried while the base required CI: %v", r.out["continuity"])
		}
		w2.f.setRequired(gtGate)
		for _, row := range []struct {
			name           string
			status, concl  string
			behind, absent bool
		}{
			{"UNSTABLE, CI red and not required", "COMPLETED", "FAILURE", false, false},
			{"UNSTABLE, CI still running and not required", "IN_PROGRESS", "", false, false},
			{"CLEAN, CI green and not required", "COMPLETED", "SUCCESS", false, false},
			{"CLEAN, no CI context at all", "", "", false, true},
			{"BEHIND: GitHub would accept the arming", "COMPLETED", "FAILURE", true, false},
		} {
			if row.absent {
				w2.f.dropCI(y2)
			} else {
				w2.f.setCI(y2, row.status, row.concl)
			}
			w2.f.setBehind(row.behind)
			r := w2.launch(y2, nil)
			if r.decision() != "already_gated" || r.out["continuity"]["gated_verdict"] != "carried" {
				t.Fatalf("%s: control: the re-delivery did not find Y's carried verdict: %v", row.name, r.out["continuity"])
			}
			if pf := r.out["post_feedback"]; pf["posted"] != false || pf["gate_posted"] != false ||
				!strings.Contains(fmt.Sprint(pf["skipped_reason"]), "attests no build") {
				t.Errorf("%s: a carried head nothing builds was re-published: %v", row.name, pf)
			}
			if am := r.out["arm_automerge"]; am["armed"] != false {
				t.Errorf("%s: a withdrawn re-publication armed: %v", row.name, am)
			}
			if w2.f.armed(y2) || w2.f.mergedHead() != "" {
				t.Fatalf("%s: a carried head nothing builds was armed (%v) or merged (%q)", row.name, w2.f.armed(y2), w2.f.mergedHead())
			}
			if r.stop != "done" {
				t.Errorf("%s: a withdrawn re-publication ended the run at %s, want done (Y's gate stands as published)", row.name, r.stop)
			}
			if m := w2.f.markerOn(y2); m == nil || m["verdict"] != "carried" || m["origin"] != x2 {
				t.Errorf("%s: Y's gate no longer stands as the earlier run published it: %v", row.name, m)
			}
		}
		// The control: CI the base requires is the build, so the carried
		// verdict is re-published on Y, pinned to it, its original audit
		// travelling, and the run merges Y behind it like any publishing
		// run: CLEAN, so the merge is Y's, pinned, and nothing else's.
		w2.f.setBehind(false)
		w2.f.setRequired(gtGate, gtCI)
		w2.f.setCI(y2, "COMPLETED", "SUCCESS")
		r := w2.launch(y2, nil)
		if r.decision() != "already_gated" || r.out["post_feedback"]["posted"] != true {
			t.Fatalf("control: the re-delivery did not re-publish Y's carried verdict: %v / %v", r.out["continuity"], r.out["post_feedback"])
		}
		w2.wantCarried(t, y2, x2)
		if got := w2.f.mergedHead(); got != y2 {
			t.Fatalf("merged %q, want Y behind its re-published verdict", got)
		}
	})

	// 10. Mutants: withdraw every re-publication in post_feedback (`if
	// republishing:` publishing nothing — the standby of old: the arming
	// lost by the first audit waits for a run that publishes); route
	// `continuity -> done when already_gated`; refuse rebase in
	// ask_arming (the rebase row arms nothing).
	for _, method := range []struct{ name, wire string }{{"squash", "SQUASH"}, {"rebase", "REBASE"}} {
		t.Run("10 a head already gated re-publishes its own verdict, pinned to it, and arms/"+method.name, func(t *testing.T) {
			t.Parallel()
			w := newGtWorld(t, gtGate, gtCI)
			x := w.bump(w.base0, "key20: v99")
			w.push(x)
			w.f.setCI(x, "IN_PROGRESS", "")
			// The audit of X publishes clean and arms nothing: the arming is
			// lost (here: switched off for that run).
			w.launch(x, map[string]any{"arm_automerge": false}).audit(t, "clean")
			first := w.f.markerOn(x)
			if first == nil || first["verdict"] != "clean" || w.f.armed(x) {
				t.Fatalf("control: X's audit did not publish an unarmed clean: marker %v, armed %v", first, w.f.armed(x))
			}
			r := w.launch(x, map[string]any{"automerge_method": method.name})
			if r.decision() != "already_gated" || r.out["continuity"]["gated_verdict"] != "clean" {
				t.Fatalf("control: the re-delivery did not find X already gated: %v", r.out["continuity"])
			}
			if want := []string{"prepare", "continuity", "post_feedback", "feedback_health", "arm_automerge", "done"}; !slices.Equal(r.path, want) {
				t.Errorf("the re-publication walked %v, want %v", r.path, want)
			}
			m := w.f.markerOn(x)
			if m == nil || m["url"] == first["url"] {
				t.Fatalf("the head already gated was not re-published: the gate on X still links %v", m)
			}
			if m["sha"] != x || m["verdict"] != "clean" || m["origin"] != first["origin"] || m["origin_at"] != first["origin_at"] {
				t.Errorf("the re-published verdict is not X's own, pinned to X, its original audit travelling: %v, first %v", m, first)
			}
			if st := w.f.currentGate(x); st == nil || st["state"] != "success" || !strings.HasSuffix(st["description"].(string), " · "+m["id"]) {
				t.Errorf("the re-published gate on X is not green and stamped: %v", st)
			}
			body := w.f.reviewBody(m["url"])
			for _, want := range []string{"Re-published the `clean` verdict this head already carries",
				"([the earlier verdict](" + first["url"] + "))", "(https://iterion.example/runs/01gt)"} {
				if !strings.Contains(body, want) {
					t.Errorf("the re-published review does not say %q:\n%s", want, body)
				}
			}
			if am := r.out["arm_automerge"]; am["armed"] != true || !w.f.armed(x) {
				t.Fatalf("the re-publication did not arm X: %v (armed on %v)", am, w.f.armedOn)
			}
			if got := w.f.armMethods(); len(got) != 1 || got[0] != method.wire {
				t.Errorf("the arming reached GitHub with methods %v, want [%s]", got, method.wire)
			}
		})
	}

	// 11. Mutant: let a re-publication take post_feedback's repin (drop the
	// `if republishing:` branch ahead of it) — the green computed on X is
	// carried onto Y.
	t.Run("11 a re-publication never lands on a head it was not computed on", func(t *testing.T) {
		t.Parallel()
		w := newGtWorld(t, gtGate, gtCI)
		x := w.bump(w.base0, "key20: v99")
		w.push(x)
		w.f.setCI(x, "IN_PROGRESS", "")
		w.launch(x, map[string]any{"arm_automerge": false}).audit(t, "clean")
		r := w.launchUntil(x, nil, "post_feedback")
		if r.decision() != "already_gated" {
			t.Fatalf("control: the re-delivery did not find X already gated: %v", r.out["continuity"])
		}
		// The pull request is rebased between continuity and the publish:
		// Y carries the identical change, and nothing audited or gated it.
		b1 := w.moveBase(w.base0, "two")
		y := w.bump(b1, "key20: v99")
		w.push(y)
		w.f.setCI(y, "IN_PROGRESS", "")
		r.resume(t)
		w.wantNotGreen(t, y)
		if pf := r.out["post_feedback"]; pf["gate_posted"] == true {
			t.Errorf("the re-publication landed a gate on the moved head: %v", pf)
		}
		if w.f.armed(y) || w.f.mergedHead() != "" {
			t.Fatalf("the moved head was armed (%v) or merged (%q) behind a verdict computed on X", w.f.armed(y), w.f.mergedHead())
		}
	})

	// 12. A verdict is this bot's only when the server's own publish record
	// says so (iterion_publishers naming the reading grant's bot): the App
	// writes every bot's status, so an App-written green another bot's
	// grant, or no bot's, published is never carried nor re-published.
	// Mutant: drop `and bot_published(k["sha"])` from eligible in the
	// gate-history block (both copies) — "written by this App" trusted again.
	for _, forged := range []struct {
		name         string
		bot          string
		byBot, known bool
	}{
		{"another bot's grant", "other-bot", true, true},
		{"an operator approval", "", false, true},
		{"no server record", "", false, false},
	} {
		t.Run("12 a verdict no record names this bot's is never carried nor re-published/"+forged.name, func(t *testing.T) {
			t.Parallel()
			w := newGtWorld(t, gtGate, gtCI)
			x := w.bump(w.base0, "key20: v99")
			w.push(x)
			w.f.setCI(x, "IN_PROGRESS", "")
			w.launch(x, map[string]any{"arm_automerge": false}).audit(t, "clean")
			w.f.mu.Lock()
			w.f.publisherOf = func(sha, context string) (string, bool, bool) {
				return forged.bot, forged.byBot, forged.known
			}
			w.f.mu.Unlock()
			if r := w.launch(x, nil); r.decision() == "already_gated" {
				t.Errorf("a green %s published was re-published as this bot's: %v", forged.name, r.out["continuity"])
			}
			b1 := w.moveBase(w.base0, "two")
			y := w.bump(b1, "key20: v99")
			w.push(y)
			w.f.setCI(y, "IN_PROGRESS", "")
			r := w.launch(y, nil)
			if r.decision() != "full" {
				t.Errorf("a green %s published was carried: %v", forged.name, r.out["continuity"])
			}
			w.wantNotGreen(t, y)
		})
	}

	// 13. A derived verdict names the head of its original audit to the
	// server (gate.derived_from), which holds it only when its record shows
	// that origin published by this same bot. Mutant: drop the
	// `payload["gate"]["derived_from"] = origin` line in post_feedback (the
	// re-publication and the carry name no origin).
	t.Run("13 a re-publication and a carry name their origin to the server", func(t *testing.T) {
		t.Parallel()
		w := newGtWorld(t, gtGate, gtCI)
		x := w.bump(w.base0, "key20: v99")
		w.push(x)
		w.f.setCI(x, "IN_PROGRESS", "")
		w.launch(x, map[string]any{"arm_automerge": false}).audit(t, "clean")
		lastGate := func() map[string]any {
			w.f.mu.Lock()
			defer w.f.mu.Unlock()
			if len(w.f.gates) == 0 {
				return nil
			}
			return w.f.gates[len(w.f.gates)-1]
		}
		if g := lastGate(); g == nil || g["derived_from"] != nil {
			t.Fatalf("control: X's own audit published a gate claiming derivation: %v", g)
		}
		first := w.f.markerOn(x)
		if r := w.launch(x, nil); r.decision() != "already_gated" {
			t.Fatalf("control: the re-delivery did not find X already gated: %v", r.out["continuity"])
		}
		if g := lastGate(); g == nil || g["derived_from"] != first["origin"] {
			t.Errorf("the re-publication's gate names derived_from %v, want X's original audit %s", g["derived_from"], first["origin"])
		}
		b1 := w.moveBase(w.base0, "two")
		y := w.bump(b1, "key20: v99")
		w.push(y)
		w.f.setCI(y, "IN_PROGRESS", "")
		if r := w.launch(y, nil); r.decision() != "carry" {
			t.Fatalf("control: the rebase was not carried: %v", r.out["continuity"])
		}
		if g := lastGate(); g == nil || g["derived_from"] != first["origin"] {
			t.Errorf("the carry's gate names derived_from %v, want the original audit %s", g["derived_from"], first["origin"])
		}
	})

	// 7. Mutants: write `now` as the origin_at of a carried verdict in
	// post_feedback (the chain extends the clock: the last head carries,
	// and the resumed run publishes); drop the age comparison in continuity
	// (the last head carries); drop the age term of post_feedback's
	// withdrawal (the resumed run publishes).
	t.Run("7 past carry_max_age_h from the original audit nothing is carried, however chained", func(t *testing.T) {
		t.Parallel()
		w := newGtWorld(t, gtGate, gtCI)
		now := time.Now().UTC().Truncate(time.Second)
		t0 := now.Add(-80 * time.Hour)
		x := w.bump(w.base0, "key20: v99")
		w.push(x)
		w.f.setCI(x, "IN_PROGRESS", "")
		w.launchAt(x, nil, t0).audit(t, "clean")
		heads := []string{x}
		base := w.base0
		for i, at := range []time.Duration{30 * time.Hour, 60 * time.Hour} {
			base = w.moveBase(base, "chain "+strconv.Itoa(i))
			y := w.bump(base, "key20: v99")
			w.push(y)
			w.f.setCI(y, "IN_PROGRESS", "")
			if r := w.launchAt(y, nil, t0.Add(at)); r.decision() != "carry" {
				t.Fatalf("control: hop %d was not carried: %v", i+1, r.out["continuity"])
			}
			if m := w.f.markerOn(y); m["origin"] != x || m["origin_at"] != t0.Format("2006-01-02T15:04:05Z") {
				t.Errorf("hop %d restarted the clock: its marker names %v, want origin %s at %s", i+1, m, x[:12], t0)
			}
			heads = append(heads, y)
		}
		// A run that decided its carry 71h after the original audit and
		// publishes it 73h after (resumed after a pause): withdrawn.
		base = w.moveBase(base, "chain 2")
		y3 := w.bump(base, "key20: v99")
		w.push(y3)
		w.f.setCI(y3, "IN_PROGRESS", "")
		late := w.launchUntilAt(y3, nil, "post_feedback", t0.Add(71*time.Hour))
		if late.decision() != "carry" {
			t.Fatalf("control: within the bound, the third hop was not decided a carry: %v", late.out["continuity"])
		}
		late.clock = t0.Add(73 * time.Hour)
		late.resume(t)
		if res := late.out["post_feedback"]; res["posted"] != false || !strings.Contains(fmt.Sprint(res["skipped_reason"]), "older than carry_max_age_h") {
			t.Errorf("a carry published past carry_max_age_h from the original audit: %v", res)
		}
		w.wantNotGreen(t, y3)
		// And at 80h, no carry is decided at all.
		w.wantFullAudit(t, w.launchAt(y3, nil, now), "older than carry_max_age_h")
		w.wantNotGreen(t, y3)
	})

	// 9. buildkit-operator#49: thirteen full audits for one hold. Mutants:
	// route `continuity -> security_audit when carry_hold` (the rebased run
	// stops at the audit); map the carry_hold edge's verdict to `carried` (a
	// green lands on the held change); stamp the carried hold with this run
	// as its origin in post_feedback (the second hop's marker names Y);
	// drop the early continuity-off exit (the /vetty run carries).
	t.Run("9 a supply-chain hold is carried with no model node, red, and takes the arming down", func(t *testing.T) {
		t.Parallel()
		w := newGtWorld(t, gtGate, gtCI)
		x := w.bump(w.base0, "key20: v99")
		w.push(x)
		w.f.setCI(x, "IN_PROGRESS", "")
		w.launch(x, nil).audit(t, "hold_security")
		heads := []string{}
		base := w.base0
		for i := 0; i < 2; i++ {
			base = w.moveBase(base, "rebase "+strconv.Itoa(i))
			y := w.bump(base, "key20: v99")
			w.push(y)
			w.f.setCI(y, "IN_PROGRESS", "")
			// An arming this App placed on the pull request earlier.
			w.f.mu.Lock()
			w.f.autoMerge = gtAppLogin
			w.f.mu.Unlock()
			r := w.launch(y, nil)
			if r.stop != "done" || r.decision() != "carry_hold" {
				t.Fatalf("hop %d: the sync run on a rebase of a held change did not carry the hold: stopped at %s, continuity %v", i+1, r.stop, r.out["continuity"])
			}
			want := []string{"prepare", "continuity", "post_feedback", "feedback_health", "arm_automerge", "done"}
			if !slices.Equal(r.path, want) {
				t.Errorf("hop %d: the carried hold walked %v, want %v", i+1, r.path, want)
			}
			for _, id := range r.path {
				if n := w.wf.Nodes[id]; n != nil && ir.NodeUsesLLM(n) {
					t.Errorf("hop %d: the carried hold ran %s, a node that can call a model", i+1, id)
				}
			}
			st := w.f.currentGate(y)
			if st == nil || st["state"] != "failure" {
				t.Errorf("hop %d: the gate on %s is not red: %v", i+1, y[:12], st)
			}
			if m := w.f.markerOn(y); m == nil || m["verdict"] != "hold_security" || m["origin"] != x {
				t.Errorf("hop %d: the review on %s is not the hold of %s: marker %v", i+1, y[:12], x[:12], m)
			}
			w.f.mu.Lock()
			standing := w.f.autoMerge
			w.f.mu.Unlock()
			if standing != "" {
				t.Errorf("hop %d: the carried hold left the arming of %s standing", i+1, standing)
			}
			w.wantNotGreen(t, y)
			heads = append(heads, y)
		}
		if got := w.f.mergedHead(); got != "" {
			t.Errorf("merged %s past a carried hold", got[:12])
		}
		// /vetty is the human gesture that asks whether the hold still
		// stands: a full audit, whatever the history carries.
		w.wantFullAudit(t, w.launch(heads[len(heads)-1], map[string]any{"continuity": false}), "continuity is off")
	})

	// 8 is asserted at the end of every world above (wantNoToken, from its
	// cleanup); this row adds the positive controls: the repin's fetch DID
	// reach the git endpoint, with no credential, and the run DID read the
	// forge, through the grant alone. Mutants: give the repin fetch an
	// `http.extraHeader` (the git endpoint sees a credential); read the
	// grant bearer from a token file or inline it in the script (the
	// rendered body or the output carries it); post a grant call without
	// run_id (the gateway refuses it, recorded).
	t.Run("8 the run holds no forge credential and reaches the forge through its grant alone", func(t *testing.T) {
		t.Parallel()
		w := newGtWorld(t, gtGate, gtCI)
		x := w.bump(w.base0, "key20: v99")
		w.push(x)
		w.f.setCI(x, "IN_PROGRESS", "")
		r0 := w.launch(x, nil)
		b1 := w.moveBase(w.base0, "two")
		y := w.bump(b1, "key20: v99")
		w.push(y)
		w.f.setCI(y, "IN_PROGRESS", "")
		r0.audit(t, "clean")
		w.wantCarried(t, y, x)
		w.wantNoToken(t, true)
	})
}

// ─── the world: one pull request, its forge, its git ─────────────────────

// gtServerToken is the credential the server's GitHub client holds
// (grantGateway's AdminClient): the one bearer GitHub may see.
const gtServerToken = "ghs_server_side"

const (
	gtGate   = "vetty/deps"
	gtCI     = "ci/test"
	gtBranch = "renovate/bump"
	// gtAppLogin is the App as GraphQL spells it; REST says vettyLogin.
	gtAppLogin     = "acme-vetty"
	gtTimeLayout   = "2006-01-02T15:04:05Z"
	gtInFlightNote = "review in progress — the verdict will replace this"
)

func gtBin(b byte) []byte { return []byte{0, 1, 2, 3, 0, b} }

type gtWorld struct {
	t        *testing.T
	f        *gtForge
	api, git *httptest.Server
	seed     string
	origin   forgeOrigin
	argvLog  string
	env      []string
	wf       *ir.Workflow
	vars     map[string]any
	base0    string
	mu       sync.Mutex
	stdout   []string
	// bodies are the scripts and commands as rendered, the way the
	// executor hands them to the interpreter.
	bodies []string
	// grants are the run grants minted so far, one per run.
	grants  []*grantGateway
	checked bool
}

func newGtWorld(t *testing.T, required ...string) *gtWorld {
	t.Helper()
	w := &gtWorld{t: t, wf: readOnlyCatalogWorkflow(t, depUpdateGuardBot)}
	w.f = &gtForge{t: t, required: map[string]bool{}, ci: map[string]map[string]any{},
		statuses: map[string][]map[string]any{}}
	w.f.setRequired(required...)
	w.api = httptest.NewServer(w.f)
	t.Cleanup(w.api.Close)

	w.origin = newForgeOrigin(t)
	gittest.Run(t, w.origin.dir, "symbolic-ref", "HEAD", "refs/heads/main")
	backend := filepath.Join(gittest.Run(t, w.origin.dir, "--exec-path"), "git-http-backend")
	if _, err := os.Stat(backend); err != nil {
		t.Fatalf("git-http-backend is not where git says its helpers are: %v", err)
	}
	cgiHandler := &cgi.Handler{Path: backend, Env: []string{
		"GIT_PROJECT_ROOT=" + w.origin.root, "GIT_HTTP_EXPORT_ALL=1", "HOME=" + t.TempDir(),
		"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull,
	}}
	w.git = httptest.NewTLSServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		w.f.mu.Lock()
		w.f.gitAuth = append(w.f.gitAuth, r.Header.Get("Authorization"))
		w.f.mu.Unlock()
		cgiHandler.ServeHTTP(rw, r)
	}))
	t.Cleanup(w.git.Close)

	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	shim := t.TempDir()
	w.argvLog = filepath.Join(t.TempDir(), "argv.log")
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> " + w.argvLog + "\nexec " + real + " \"$@\"\n"
	testfs.WriteExecutable(t, filepath.Join(shim, "git"), []byte(script))
	for _, kv := range gittest.Env() {
		name := strings.ToUpper(strings.SplitN(kv, "=", 2)[0])
		if strings.HasSuffix(name, "_PROXY") || name == "PATH" || strings.HasPrefix(name, "GIT_CONFIG_") {
			continue
		}
		w.env = append(w.env, kv)
	}
	w.env = append(w.env,
		"PATH="+shim+string(os.PathListSeparator)+os.Getenv("PATH"),
		"GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_SYSTEM="+os.DevNull, "GIT_SSL_NO_VERIFY=1",
		// What the sandbox carries in git's environment, and what keeps a
		// test's git from detaching auto-maintenance under t.TempDir().
		"GIT_CONFIG_COUNT=2", "GIT_CONFIG_KEY_0=maintenance.auto", "GIT_CONFIG_VALUE_0=false",
		"GIT_CONFIG_KEY_1=gc.auto", "GIT_CONFIG_VALUE_1=0")

	w.seed = t.TempDir()
	gittest.InitRepo(t, w.seed)
	w.base0 = w.commit("HEAD", "base", map[string][]byte{
		"deps.yaml": depsYAML(nil), "other.txt": []byte("one\n"),
		"logo.bin": gtBin('o'), "scripts/a.sh": []byte("#!/bin/sh\n"), "scripts/b.sh": []byte("#!/bin/sh\n"),
	})
	w.setBase(w.base0)

	w.vars = map[string]any{
		"base_ref": "main", "pr_url": "https://github.com/acme/widgets/pull/7", "pr_author": "renovate[bot]",
		"scope_notes": "", "max_fix_iterations": 2, "post_to_board": false, "gate_enabled": true,
		"gate_context": gtGate, "arm_automerge": true, "respect_human_arming": true, "automerge_method": "squash",
		"automerge_on_unstable": "merge", "automerge_settle_s": 1, "continuity": true, "carry_max_age_h": 72,
		"forge_publish_url": w.api.URL + "/api/v1/forge/publish-review", "forge_publish_token": "",
		"forge_provider": "github", "forge_delivery_preflight_url": "", "verify_timeout_s": 1200,
		"audit_diff_max_chars": 18000,
	}
	// Assertion 8 holds in every world, whatever row drove it.
	t.Cleanup(func() {
		if !w.checked && !t.Failed() {
			w.wantNoToken(t, false)
		}
	})
	return w
}

func (w *gtWorld) commit(parent, msg string, files map[string][]byte) string {
	w.t.Helper()
	return commitTree(w.t, w.seed, parent, msg, files)
}

func (w *gtWorld) commitModes(parent, msg string, files map[string][]byte, executable ...string) string {
	w.t.Helper()
	return commitModes(w.t, w.seed, parent, msg, files, executable...)
}

// bump is the dependency bump: deps.yaml's line 20 set to `line`, on parent.
func (w *gtWorld) bump(parent, line string) string {
	w.t.Helper()
	return w.commit(parent, "bump", map[string][]byte{"deps.yaml": depsYAML(map[int]string{20: line})})
}

// moveBase commits an unrelated change on parent and makes it the base.
func (w *gtWorld) moveBase(parent, other string) string {
	w.t.Helper()
	b := w.commit(parent, "base moves", map[string][]byte{"other.txt": []byte(other + "\n")})
	w.setBase(b)
	return b
}

func (w *gtWorld) setBase(sha string) {
	w.t.Helper()
	gittest.Run(w.t, w.seed, "push", "-q", "--force", w.origin.dir, sha+":refs/heads/main")
}

// push force-pushes the pull request's branch to sha: its new head.
func (w *gtWorld) push(sha string) {
	w.t.Helper()
	gittest.Run(w.t, w.seed, "push", "-q", "--force", w.origin.dir, sha+":refs/heads/"+gtBranch)
	w.f.push(sha)
}

// ─── a run ───────────────────────────────────────────────────────────────

type gtRun struct {
	w     *gtWorld
	ws    string
	vars  map[string]any
	out   map[string]map[string]any
	stubs map[string]map[string]any
	path  []string
	stop  string
	// clock, when set, is the time every script of the run reads.
	clock time.Time
	// gw is the run's grant: the run-grant endpoints its scripts call, the
	// bearer they hold, and the gate verdict its publish posted.
	gw *grantGateway
	// next / nextIn: where a paused run resumes.
	next   string
	nextIn map[string]any
	pause  string
}

// launch is a synchronize (or, with continuity off, a /vetty) launch on
// head: the server claims the gate, the runner clones the pull request, and
// the graph runs until it ends or reaches a model node.
func (w *gtWorld) launch(head string, over map[string]any) *gtRun {
	w.t.Helper()
	return w.launchUntilAt(head, over, "", time.Time{})
}

func (w *gtWorld) launchAt(head string, over map[string]any, at time.Time) *gtRun {
	w.t.Helper()
	return w.launchUntilAt(head, over, "", at)
}

func (w *gtWorld) launchUntil(head string, over map[string]any, pause string) *gtRun {
	w.t.Helper()
	return w.launchUntilAt(head, over, pause, time.Time{})
}

func (w *gtWorld) launchUntilAt(head string, over map[string]any, pause string, at time.Time) *gtRun {
	t := w.t
	t.Helper()
	w.f.claim(head)
	ws := filepath.Join(t.TempDir(), "ws")
	// Set the local configuration during clone and populate the worktree
	// only once, at the exact head this launch must observe.
	gittest.Run(t, filepath.Dir(ws), "clone", "-q", "--no-tags", "--no-checkout",
		"--config", "maintenance.auto=false", "--config", "gc.auto=0", w.origin.dir, ws)
	gittest.Run(t, ws, "checkout", "-q", "-B", gtBranch, head)
	r := &gtRun{w: w, ws: ws, vars: map[string]any{}, out: map[string]map[string]any{},
		stubs: map[string]map[string]any{}, clock: at, pause: pause}
	r.grant()
	for k, v := range w.vars {
		r.vars[k] = v
	}
	for k, v := range over {
		r.vars[k] = v
	}
	r.vars["workspace_dir"] = ws
	r.vars["scratch_dir"] = filepath.Join(t.TempDir(), "scratch")
	r.drive("prepare", nil)
	return r
}

// grant is the run's grant, minted on first use: every run holds its own,
// as the server mints one per launch.
func (r *gtRun) grant() *grantGateway {
	if r.gw == nil {
		r.gw = newGrantGateway(r.w.t, r.w.f, "acme/widgets", 7)
		r.w.f.mu.Lock()
		r.gw.publisherOf = r.w.f.publisherOf
		r.w.f.mu.Unlock()
		r.w.mu.Lock()
		r.w.grants = append(r.w.grants, r.gw)
		r.w.mu.Unlock()
	}
	return r.gw
}

// gtGrantVars maps each run-grant endpoint var onto its endpoint.
var gtGrantVars = map[string]string{
	"forge_gate_history_url":    "gate-history",
	"forge_pr_thread_reply_url": "pr-thread-reply",
	"forge_merge_now_url":       "merge-now",
	"forge_merge_enqueue_url":   "merge-enqueue",
	"forge_merge_dequeue_url":   "merge-dequeue",
	"forge_merge_disarm_url":    "merge-disarm",
}

// decision is continuity's answer: carry, already_gated, carry_hold, or full.
func (r *gtRun) decision() string {
	c := r.out["continuity"]
	switch {
	case c == nil:
		return ""
	case c["carry"] == true:
		return "carry"
	case c["already_gated"] == true:
		return "already_gated"
	case c["carry_hold"] == true:
		return "carry_hold"
	}
	return "full"
}

func (r *gtRun) wantStop(t *testing.T, node string) {
	t.Helper()
	if r.stop != node {
		t.Fatalf("the run stopped at %q (path %v), want %q", r.stop, r.path, node)
	}
}

// audit finishes a run that stopped at the full audit: the model nodes, and
// the probes reading what they did, answer as an audit ending in verdict
// would; every gate, the publish and the arming run for real.
func (r *gtRun) audit(t *testing.T, verdict string) {
	t.Helper()
	r.auditTo(t, verdict, "done")
}

// auditTo is audit for a run expected to end at stop.
func (r *gtRun) auditTo(t *testing.T, verdict, stop string) {
	t.Helper()
	r.wantStop(t, "security_audit")
	safe := verdict != "hold_security"
	r.stubs = map[string]map[string]any{
		"security_audit": {"verdict": map[bool]string{true: "safe", false: "suspicious"}[safe], "cves": []any{},
			"malware_signals": []any{}, "blockers": []any{}, "auditors_consulted": []any{"osv"}, "summary": "audited"},
		"align": {"applied": false, "files_changed": []any{}, "breaking_summary": "", "needs_human": false,
			"human_question": "", "summary": "nothing to align"},
		"align_probe":  {"pending": false, "carried": false, "paths": []any{}, "unaccounted": []any{}, "reason": "clean tree"},
		"verify_build": {"prepared": true, "summary": "verify.sh written"},
		"verify_run": {"passed": verdict != "hold_unstable", "skipped": false, "exit_code": map[bool]int{true: 0, false: 1}[verdict != "hold_unstable"],
			"log_tail": "ok", "precheck_rejected": false, "precheck_reason": ""},
		"delivery_probe": {"ok": true, "denied": false, "code": "", "reason": "nothing to deliver"},
		"commit":         {"committed": false, "pushed": false, "sha": "", "message": "", "summary": "nothing to commit"},
		"commit_probe":   {"sha": "", "moved": false, "reason": "the workspace head did not move"},
	}
	r.drive(r.next, r.nextIn)
	if r.stop != stop {
		t.Fatalf("the audit ended at %s (path %v), want %s", r.stop, r.path, stop)
	}
	if got := r.out["post_feedback"]["verdict"]; verdict != "clean" && got != verdict {
		t.Fatalf("the audit published %v, want %s", got, verdict)
	}
}

func (r *gtRun) resume(t *testing.T) {
	t.Helper()
	r.pause = ""
	r.drive(r.next, r.nextIn)
}

// drive runs the graph from node, its input in, until it ends, reaches a
// model node with no stub (the full audit), or reaches the pause node.
func (r *gtRun) drive(node string, in map[string]any) {
	t := r.w.t
	t.Helper()
	for steps := 0; ; steps++ {
		if steps > 64 {
			t.Fatalf("the drive did not end: %v", r.path)
		}
		r.next, r.nextIn = node, in
		if node == r.pause && r.pause != "" {
			r.stop = "paused before " + node
			return
		}
		n := r.w.wf.Nodes[node]
		switch {
		case n == nil && (node == "done" || node == "fail"):
			r.path, r.stop = append(r.path, node), node
			return
		case n == nil:
			t.Fatalf("the graph reached %q, which is no node", node)
		}
		var out map[string]any
		if stub, ok := r.stubs[node]; ok {
			out = stub
		} else {
			switch n := n.(type) {
			case *ir.DoneNode, *ir.FailNode:
				r.path, r.stop = append(r.path, node), node
				return
			case *ir.ToolNode:
				out = r.tool(node, n, in)
			case *ir.ComputeNode:
				out = r.compute(n, in)
			default:
				// A model node with nothing standing in for it: the run
				// takes the full audit from here.
				r.stop = node
				return
			}
		}
		r.out[node] = out
		r.path = append(r.path, node)
		e := r.edge(node)
		in = r.with(e)
		node = e.To
	}
}

// edge is the edge the engine takes out of node: the first conditional one
// that holds, in declaration order, else the `else` one, else the
// unconditional one.
func (r *gtRun) edge(node string) *ir.Edge {
	t := r.w.t
	t.Helper()
	var fallback *ir.Edge
	for _, e := range r.w.wf.Edges {
		if e.From != node {
			continue
		}
		switch {
		case e.Expression != nil:
			ok, err := e.Expression.EvalBool(r.ctx(r.out[node]))
			if err != nil {
				t.Fatalf("edge %s -> %s: %v", e.From, e.To, err)
			}
			if ok {
				return e
			}
		case e.Condition != "":
			if gtTruthy(r.out[node][e.Condition]) != e.Negated {
				return e
			}
		default:
			fallback = e
		}
	}
	if fallback == nil {
		t.Fatalf("no edge out of %s holds for %v", node, r.out[node])
	}
	return fallback
}

func gtTruthy(v any) bool {
	switch v := v.(type) {
	case bool:
		return v
	case string:
		return v != "" && v != "false"
	case nil:
		return false
	}
	return true
}

func (r *gtRun) ctx(input map[string]any) *expr.Context {
	get := func(m map[string]any, path []string) any {
		var v any = m
		for _, p := range path {
			mm, ok := v.(map[string]any)
			if !ok {
				return nil
			}
			v = mm[p]
		}
		return v
	}
	return &expr.Context{
		Vars:  func(p []string) any { return get(r.vars, p) },
		Input: func(p []string) any { return get(input, p) },
		Outputs: func(p []string) any {
			if len(p) == 0 {
				return nil
			}
			return get(r.out[p[0]], p[1:])
		},
	}
}

var gtRef = regexp.MustCompile(`\{\{\s*([a-z_]+)\.([A-Za-z0-9_.]+)\s*\}\}`)

// lookup resolves one reference of an edge mapping.
func (r *gtRun) lookup(ns, path string, src map[string]any) any {
	parts := strings.Split(path, ".")
	switch ns {
	case "outputs":
		return r.ctx(nil).Outputs(parts)
	case "vars":
		return r.ctx(nil).Vars(parts)
	case "input":
		return r.ctx(src).Input(parts)
	}
	r.w.t.Fatalf("an edge maps {{%s.%s}}, a namespace this drive does not resolve", ns, path)
	return nil
}

// with is the input the edge hands its target: a mapping that is one
// reference takes the value as is; any other is the template with every
// reference rendered as text.
func (r *gtRun) with(e *ir.Edge) map[string]any {
	in := map[string]any{}
	src := r.out[e.From]
	for _, dm := range e.With {
		raw := strings.TrimSpace(dm.Raw)
		if m := gtRef.FindStringSubmatch(raw); m != nil && m[0] == raw {
			in[dm.Key] = r.lookup(m[1], m[2], src)
			continue
		}
		in[dm.Key] = gtRef.ReplaceAllStringFunc(dm.Raw, func(s string) string {
			m := gtRef.FindStringSubmatch(s)
			v := r.lookup(m[1], m[2], src)
			switch v := v.(type) {
			case nil:
				return ""
			case string:
				return v
			}
			b, _ := json.Marshal(v)
			return string(b)
		})
	}
	return in
}

func (r *gtRun) compute(n *ir.ComputeNode, in map[string]any) map[string]any {
	out := map[string]any{}
	for _, ce := range n.Exprs {
		v, err := ce.AST.Eval(r.ctx(in))
		if err != nil {
			r.w.t.Fatalf("compute %s.%s: %v", n.ID, ce.Key, err)
		}
		out[ce.Key] = v
	}
	return out
}

// tool runs a tool node the way the executor does: a script with every
// reference a JSON literal (null when it resolves to nothing), a command
// with every reference shell-escaped — the git address pointed at the
// world's, the run-grant endpoint vars at the run's grant, and the grant's
// bearer in the environment under the engine's placeholder. The run holds no
// forge credential: a node that renders a secret, or speaks to GitHub's API
// itself, fails the drive.
func (r *gtRun) tool(id string, n *ir.ToolNode, in map[string]any) map[string]any {
	w := r.w
	t := w.t
	t.Helper()
	gw := r.grant()
	script := strings.TrimSpace(n.Script) != ""
	body := n.Command
	if script {
		body = n.Script
		body = strings.ReplaceAll(body, `"https://github.com/"`, quoted(w.git.URL+"/"))
	}
	if strings.Contains(body, "api.github.com") {
		t.Errorf("%s speaks to api.github.com itself: every forge read and gesture of a run goes through its grant", id)
	}
	render := func(v any) string {
		if script {
			b, err := json.Marshal(v)
			if err != nil {
				t.Fatal(err)
			}
			return string(b)
		}
		s := ""
		switch v := v.(type) {
		case nil:
		case string:
			s = v
		default:
			b, _ := json.Marshal(v)
			s = string(b)
		}
		return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
	}
	body = gtRef.ReplaceAllStringFunc(body, func(s string) string {
		m := gtRef.FindStringSubmatch(s)
		switch m[1] {
		case "input":
			return render(in[m[2]])
		case "vars":
			if ep, ok := gtGrantVars[m[2]]; ok {
				return render(gw.URL(ep))
			}
			v, ok := r.vars[m[2]]
			if !ok {
				t.Fatalf("%s reads {{vars.%s}}, which this world does not set", id, m[2])
			}
			return render(v)
		case "secrets":
			t.Fatalf("%s reads {{secrets.%s}}: the run holds no forge credential", id, m[2])
		case "run":
			return render(map[string]string{"url": "https://iterion.example/runs/01gt", "id": grantRunID}[m[2]])
		}
		t.Fatalf("%s reads %s, a namespace this drive does not render", id, s)
		return ""
	})
	var cmd *exec.Cmd
	if script {
		if !r.clock.IsZero() {
			// The run's clock: every time.time() and time.gmtime() the script
			// reads is this instant.
			at := strconv.FormatInt(r.clock.Unix(), 10)
			body = "import time as _gt_time\n_gt_gm = _gt_time.gmtime\n" +
				"_gt_time.time = lambda: float(" + at + ")\n" +
				"_gt_time.gmtime = lambda s=None: _gt_gm(" + at + " if s is None else s)\n" + body
		}
		path := filepath.Join(t.TempDir(), id+".py")
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		cmd = exec.Command("python3", "-I", path)
	} else {
		cmd = exec.Command("bash", "-c", body)
	}
	cmd.Dir = t.TempDir()
	cmd.Env = append(slices.Clone(w.env), gw.Env())
	w.mu.Lock()
	w.bodies = append(w.bodies, id+": "+body)
	w.mu.Unlock()
	// The publish this script may make is this run's: its gate verdict is
	// recorded on this grant.
	w.f.mu.Lock()
	w.f.grant = gw
	w.f.mu.Unlock()
	var stderr strings.Builder
	cmd.Stderr = &stderr
	raw, err := cmd.Output()
	w.mu.Lock()
	w.stdout = append(w.stdout, id+": "+string(raw)+stderr.String())
	w.mu.Unlock()
	if err != nil {
		t.Fatalf("%s failed: %v\nstdout: %s\nstderr: %s", id, err, raw, stderr.String())
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("%s did not answer JSON: %v (%q)", id, err, raw)
	}
	return out
}

// gtReachable lists the nodes reachable from the target of `from`'s
// `when cond` edge.
func gtReachable(t *testing.T, wf *ir.Workflow, from, cond string) []string {
	t.Helper()
	var queue []string
	for _, e := range wf.Edges {
		if e.From == from && e.Condition == cond && !e.Negated {
			queue = append(queue, e.To)
		}
	}
	if len(queue) != 1 {
		t.Fatalf("%s has %d `when %s` edges, want one", from, len(queue), cond)
	}
	seen := map[string]bool{}
	for len(queue) > 0 {
		id := queue[0]
		queue = queue[1:]
		if seen[id] {
			continue
		}
		seen[id] = true
		for _, e := range wf.Edges {
			if e.From == id {
				queue = append(queue, e.To)
			}
		}
	}
	out := make([]string, 0, len(seen))
	for id := range seen {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

// ─── what the world asserts ──────────────────────────────────────────────

// wantCarried: the gate on head is this App's green, stamped with the
// change, linking the review whose last-line marker says `carried` from the
// original audit `origin`.
func (w *gtWorld) wantCarried(t *testing.T, head, origin string) {
	t.Helper()
	st := w.f.currentGate(head)
	if st == nil || st["state"] != "success" {
		t.Fatalf("no green gate on %s: %v", head[:12], st)
	}
	m := w.f.markerOn(head)
	if m == nil || m["verdict"] != "carried" || m["origin"] != origin {
		t.Fatalf("the gate on %s is not a carried verdict from %s: marker %v", head[:12], origin[:12], m)
	}
	if !strings.HasSuffix(st["description"].(string), " · "+m["id"]) || st["target_url"] != m["url"] {
		t.Errorf("the carried status on %s is not stamped with %s and linked to its review: %v", head[:12], m["id"], st)
	}
}

func (w *gtWorld) wantNotGreen(t *testing.T, head string) {
	t.Helper()
	if st := w.f.currentGate(head); st != nil && st["state"] == "success" {
		t.Errorf("%s carries a green gate: %v (marker %v)", head[:12], st, w.f.markerOn(head))
	}
	if m := w.f.markerOn(head); m != nil && m["verdict"] == "carried" {
		t.Errorf("a carried verdict was published about %s: %v", head[:12], m)
	}
}

func (w *gtWorld) wantArmedOn(t *testing.T, head string) {
	t.Helper()
	if !w.f.armed(head) {
		t.Errorf("no arming was placed pinned to %s", head[:12])
	}
}

func (w *gtWorld) wantFullAudit(t *testing.T, r *gtRun, reason string) {
	t.Helper()
	if r.decision() != "full" || r.stop != "security_audit" {
		t.Errorf("want the full audit, got %s stopping at %s: %v", r.decision(), r.stop, r.out["continuity"])
	}
	if got := fmt.Sprint(r.out["continuity"]["reason"]); !strings.Contains(got, reason) {
		t.Errorf("the full audit's reason %q does not say %q", got, reason)
	}
}

// wantNoToken: the run holds no forge credential. No script it ran rendered
// a secret (tool refuses that outright) nor names the engine's token file;
// the grant's bearer and the server's own GitHub token are in no git argv,
// no rendered script, no script's output, no request the forge or a grant
// recorded, and nothing the forge holds; the git endpoint received no
// credential; GitHub saw the server's token alone (ServeHTTP checks it on
// every request); and no grant call was refused for its bearer or its run.
// channel adds the positive controls: the git endpoint WAS reached, and the
// run DID read the forge through its grant — else the checks above prove
// nothing.
func (w *gtWorld) wantNoToken(t *testing.T, channel bool) {
	t.Helper()
	w.checked = true
	leak := func(where, s string) {
		for _, secret := range []string{grantBearer, gtServerToken} {
			if strings.Contains(s, secret) {
				t.Errorf("a credential reached %s:\n%s", where, s)
			}
		}
	}
	if argv, err := os.ReadFile(w.argvLog); err == nil {
		leak("git's argv", string(argv))
	} else if channel {
		t.Errorf("the git shim recorded nothing: %v", err)
	}
	w.mu.Lock()
	for _, s := range w.stdout {
		leak("a script's output", s)
	}
	for _, s := range w.bodies {
		leak("a rendered script", s)
		if strings.Contains(s, "/run/iterion/secrets") {
			t.Errorf("a script the run ran names the engine's secret files:\n%.300s", s)
		}
	}
	grants := slices.Clone(w.grants)
	w.mu.Unlock()
	var calls []grantCall
	for _, g := range grants {
		calls = append(calls, g.Calls()...)
	}
	for _, c := range calls {
		body, _ := json.Marshal(c.Body)
		leak("a grant call's body", string(body))
		if c.Status == http.StatusUnauthorized || c.Code == "forge_run_not_grant_holder" {
			t.Errorf("a forge call of the run was refused for its grant: %s %d %s %s", c.Endpoint, c.Status, c.Code, body)
		}
	}
	if channel && len(calls) == 0 {
		t.Errorf("the run made no call through its grant: the checks above prove nothing")
	}
	w.f.mu.Lock()
	defer w.f.mu.Unlock()
	for _, s := range w.f.recorded {
		leak("a request the forge recorded", s)
	}
	held, _ := json.Marshal(map[string]any{"reviews": w.f.reviews, "statuses": w.f.statuses})
	leak("what the forge holds", string(held))
	for _, a := range w.f.gitAuth {
		if a != "" {
			t.Errorf("the git endpoint received a credential (%d bytes of Authorization): the run holds none", len(a))
		}
	}
	if channel && len(w.f.gitAuth) == 0 {
		t.Errorf("the git endpoint was never reached: its credential check proves nothing")
	}
}

// ─── the forge ───────────────────────────────────────────────────────────

// gtForge is GitHub for acme/widgets#7 plus the iterion server's publish
// endpoint, with state.
type gtForge struct {
	t        *testing.T
	mu       sync.Mutex
	head     string
	required map[string]bool
	ci       map[string]map[string]any // sha → the CI check run on it
	behind   bool
	reviews  []map[string]any
	statuses map[string][]map[string]any // sha → in the order posted
	nextID   int
	// autoMerge is the standing arming: who placed it.
	autoMerge string
	armedOn   []string
	merged    string
	how       string
	recorded  []string
	gitAuth   []string
	// gateAnswer, when set, is what the publish endpoint says of the gate
	// instead of posting it: the review lands, the status does not, and the
	// server names what became of it (#3913).
	gateAnswer map[string]any
	// publish502, when set, is the body of a 502 the publish endpoint answers
	// with: the review did not land, and the server says what became of the
	// gate it posted before giving up on it.
	publish502 map[string]any
	// grant is the grant of the run whose script runs now: the one a
	// publish records its gate verdict on, and arms through.
	grant *grantGateway
	// replies are the conversation comments the server posted on the
	// pull request (pr-thread-reply), in order.
	replies []string
	// armedWith is the mergeMethod of every arming GitHub accepted, in
	// order.
	armedWith []string
	// gates are the gate blocks of every publish, in order.
	gates []map[string]any
	// publisherOf, when set, is the server's publish record every grant
	// minted from now on serves (grantGateway.publisherOf).
	publisherOf func(sha, context string) (bot string, byBot, known bool)
}

func (f *gtForge) setRequired(contexts ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.required = map[string]bool{}
	for _, c := range contexts {
		f.required[c] = true
	}
	f.settle()
}

func (f *gtForge) setBehind(b bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.behind = b
	f.settle()
}

func (f *gtForge) setCI(sha, status, conclusion string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var c any
	if conclusion != "" {
		c = conclusion
	}
	f.ci[sha] = liveCheckRun(map[string]any{"__typename": "CheckRun", "name": gtCI, "status": status, "conclusion": c})
	f.settle()
}

func (f *gtForge) dropCI(sha string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.ci, sha)
	f.settle()
}

// push moves the head. An arming stands across it, as GitHub keeps one
// when the pusher has write access.
func (f *gtForge) push(sha string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.head = sha
	f.settle()
}

func (f *gtForge) mergedHead() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.merged
}

func (f *gtForge) armMethods() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.armedWith)
}

// reviewBody is the body of the review published at url.
func (f *gtForge) reviewBody(url string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, r := range f.reviews {
		if r["html_url"] == url {
			return r["body"].(string)
		}
	}
	return ""
}

func (f *gtForge) armed(sha string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Contains(f.armedOn, sha)
}

// post appends a status; the last one posted per context is the current one.
func (f *gtForge) post(sha, context, state, description, target string, creator map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.postLocked(sha, context, state, description, target, creator)
}

func (f *gtForge) postLocked(sha, context, state, description, target string, creator map[string]any) {
	f.nextID++
	f.statuses[sha] = append(f.statuses[sha], map[string]any{
		"id": 5_000_000 + f.nextID, "context": context, "state": state, "description": description,
		"target_url": target, "creator": creator,
	})
	f.settle()
}

func gtApp() map[string]any { return map[string]any{"login": vettyLogin, "id": vettyID, "type": "Bot"} }

// claim is the server's launch claim: a pending in-flight marker, only ever
// over nothing or over another in-flight marker — never over a verdict.
func (f *gtForge) claim(sha string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if st := f.current(sha, gtGate); st == nil || (st["state"] == "pending" && st["description"] == gtInFlightNote) {
		f.postLocked(sha, gtGate, "pending", gtInFlightNote, "https://iterion.example/runs/claim", gtApp())
	}
}

// editReview rewrites review n's body as someone with write access does:
// its author stays the App, and the forge records the edit.
func (f *gtForge) editReview(n int, editor string, edit func(string) string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r := f.reviews[n-1]
	r["body"] = edit(r["body"].(string))
	r["lastEditedAt"] = time.Now().UTC().Format(gtTimeLayout)
	r["editor"] = map[string]any{"login": editor}
}

func (f *gtForge) current(sha, context string) map[string]any {
	var cur map[string]any
	for _, st := range f.statuses[sha] {
		if st["context"] == context {
			cur = st
		}
	}
	return cur
}

func (f *gtForge) currentGate(sha string) map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.current(sha, gtGate)
}

// markerOn is the last-line marker of the review the current gate on sha
// links, with that review's url.
func (f *gtForge) markerOn(sha string) map[string]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	st := f.current(sha, gtGate)
	if st == nil {
		return nil
	}
	for _, r := range f.reviews {
		if r["html_url"] != st["target_url"] {
			continue
		}
		body := strings.TrimRight(r["body"].(string), "\n")
		m := markerLine.FindStringSubmatch(body[strings.LastIndex(body, "\n")+1:])
		if m == nil {
			return nil
		}
		return map[string]string{"sha": m[1], "id": m[2], "verdict": m[3], "origin": m[4], "origin_at": m[5], "url": r["html_url"].(string)}
	}
	return nil
}

// rollup is the check rollup on sha: every current status and the CI check
// run, each with whether the base requires it.
func (f *gtForge) rollup(sha string) []map[string]any {
	var nodes []map[string]any
	seen := map[string]bool{}
	for i := len(f.statuses[sha]) - 1; i >= 0; i-- {
		st := f.statuses[sha][i]
		ctx := st["context"].(string)
		if seen[ctx] {
			continue
		}
		seen[ctx] = true
		nodes = append(nodes, map[string]any{"__typename": "StatusContext", "context": ctx,
			"state": strings.ToUpper(st["state"].(string)), "isRequired": f.required[ctx]})
	}
	if c := f.ci[sha]; c != nil {
		n := map[string]any{"isRequired": f.required[gtCI]}
		for k, v := range c {
			n[k] = v
		}
		nodes = append(nodes, n)
	}
	sort.Slice(nodes, func(i, j int) bool { return fmt.Sprint(nodes[i]) < fmt.Sprint(nodes[j]) })
	return nodes
}

func gtPassing(n map[string]any) bool {
	if n["__typename"] == "StatusContext" {
		return n["state"] == "SUCCESS"
	}
	return n["status"] == "COMPLETED" && slices.Contains([]any{"SUCCESS", "NEUTRAL", "SKIPPED"}, n["conclusion"])
}

// state is mergeStateStatus: a required context not passing (or absent)
// blocks; then BEHIND; then any other context not passing is UNSTABLE.
func (f *gtForge) state() string {
	nodes := f.rollup(f.head)
	names := map[string]map[string]any{}
	for _, n := range nodes {
		name, _ := n["context"].(string)
		if name == "" {
			name, _ = n["name"].(string)
		}
		names[name] = n
	}
	for c := range f.required {
		if n := names[c]; n == nil || !gtPassing(n) {
			return "BLOCKED"
		}
	}
	if f.behind {
		return "BEHIND"
	}
	for _, n := range nodes {
		if !gtPassing(n) {
			return "UNSTABLE"
		}
	}
	return "CLEAN"
}

// settle is the forge merging an armed pull request once nothing it waits
// for is left: every required check passing, the branch up to date.
func (f *gtForge) settle() {
	if f.autoMerge == "" || f.merged != "" || f.head == "" {
		return
	}
	if s := f.state(); s == "CLEAN" || s == "UNSTABLE" {
		f.merged, f.how = f.head, "auto-merge armed by "+f.autoMerge
	}
}

func (f *gtForge) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	var hdr []string
	for k, vs := range r.Header {
		if k != "Authorization" && k != "X-Iterion-Run" {
			hdr = append(hdr, k+": "+strings.Join(vs, ","))
		}
	}
	sort.Strings(hdr)
	f.recorded = append(f.recorded, r.Method+" "+r.URL.String()+"\n"+strings.Join(hdr, "\n")+"\n"+string(raw))
	if r.URL.Path == "/api/v1/forge/publish-review" {
		if got := r.Header.Get("X-Iterion-Run"); got != grantBearer {
			f.t.Errorf("the publish was not authenticated with the run's grant (%d bytes)", len(got))
		}
		// The publish unlocks before it arms: the arming reaches this forge
		// again, through the server's GitHub client.
		f.publish(w, raw)
		return
	}
	defer f.mu.Unlock()
	// The run holds no forge credential: what reaches GitHub is the
	// server's own client, behind the run-grant endpoints.
	if got := r.Header.Get("Authorization"); got != "Bearer "+gtServerToken {
		f.t.Errorf("%s %s did not come from the server's client: the run reached GitHub itself (%d bytes of Authorization)", r.Method, r.URL.Path, len(got))
	}
	if r.URL.Path == "/graphql" && r.Method == http.MethodPost {
		f.graphql(w, r, raw)
		return
	}
	const prefix = "/repos/acme/widgets/"
	switch {
	case r.Method == http.MethodPost && r.URL.Path == prefix+"issues/7/comments":
		// pr-thread-reply: the server's reply on the conversation.
		var c struct {
			Body string `json:"body"`
		}
		if err := json.Unmarshal(raw, &c); err != nil {
			f.t.Errorf("decode the reply: %v", err)
		}
		f.replies = append(f.replies, c.Body)
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"id": 9000 + len(f.replies), "body": c.Body,
			"html_url": fmt.Sprintf("https://github.com/acme/widgets/pull/7#issuecomment-%d", 9000+len(f.replies)),
			"user":     map[string]any{"login": vettyLogin}, "created_at": "2026-11-10T09:00:00Z"})
	case r.Method != http.MethodGet:
		f.t.Errorf("a REST write reached the forge: %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusMethodNotAllowed)
	case r.URL.Path == prefix+"pulls/7":
		pr := map[string]any{"number": 7, "state": "open", "node_id": "PR_7", "html_url": "https://github.com/acme/widgets/pull/7",
			"head": map[string]any{"sha": f.head, "ref": gtBranch}, "base": map[string]any{"ref": "main"}, "merged_at": nil}
		if f.merged != "" {
			pr["state"], pr["merged_at"] = "closed", "2026-11-10T09:00:00Z"
		}
		_ = json.NewEncoder(w).Encode(pr)
	case strings.HasPrefix(r.URL.Path, prefix+"commits/") && strings.HasSuffix(r.URL.Path, "/status"):
		sha := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, prefix+"commits/"), "/status")
		var listed []map[string]any
		for _, n := range f.rollup(sha) {
			if n["__typename"] != "StatusContext" {
				continue
			}
			st := f.current(sha, n["context"].(string))
			listed = append(listed, map[string]any{"id": st["id"], "context": st["context"], "state": st["state"],
				"description": st["description"], "target_url": st["target_url"], "creator": st["creator"]})
		}
		if listed == nil {
			listed = []map[string]any{}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"sha": sha, "statuses": listed, "total_count": len(listed)})
	case strings.HasPrefix(r.URL.Path, prefix+"commits/") && strings.HasSuffix(r.URL.Path, "/statuses"):
		sha := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, prefix+"commits/"), "/statuses")
		listed := []map[string]any{}
		if r.URL.Query().Get("page") == "" || r.URL.Query().Get("page") == "1" {
			for i := len(f.statuses[sha]) - 1; i >= 0; i-- {
				listed = append(listed, f.statuses[sha][i])
			}
		}
		_ = json.NewEncoder(w).Encode(listed)
	default:
		f.t.Errorf("the forge was asked an unexpected %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
	}
}

// gtGateOutcome is what became of a publish's gate: the server's gateOutcome.
type gtGateOutcome struct {
	enabled, posted  bool
	state, sha, text string
}

// publish is the server's publish-review (pkg/server/forge_publish.go),
// called with f.mu held, which it releases: the review, then the gate status
// on the head — refused for a pin that is not the head —, the posted
// verdict recorded on the run's grant, then the verdict block's arming
// (applyPublishVerdict).
func (f *gtForge) publish(w http.ResponseWriter, raw []byte) {
	var p struct {
		Summary string         `json:"summary"`
		Gate    map[string]any `json:"gate"`
		Verdict map[string]any `json:"verdict"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		f.t.Errorf("decode publish payload: %v", err)
	}
	grant := f.grant
	if grant == nil {
		f.t.Errorf("a publish came from no run's script")
	}
	gate := gtGateOutcome{enabled: p.Gate != nil && p.Gate["enabled"] == true}
	if p.Gate != nil {
		f.gates = append(f.gates, p.Gate)
	}
	if why := gtValidateVerdict(p.Verdict); why != "" {
		f.mu.Unlock()
		f.t.Errorf("the publish carries a verdict the server refuses whole (400): %s: %v", why, p.Verdict)
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": why})
		return
	}
	if f.publish502 != nil {
		res := map[string]any{}
		for k, v := range f.publish502 {
			res[k] = v
		}
		gate.posted = res["gate_posted"] == true
		gate.state, _ = res["gate_state"].(string)
		gate.sha, _ = res["gate_sha"].(string)
		f.mu.Unlock()
		if gate.posted && grant != nil {
			grant.SetVerdict(gate.sha, gate.state)
		}
		reviewErr, _ := res["skipped_reason"].(string)
		if v := gtRefuseVerdict(p.Verdict, "the review did not publish: "+strings.TrimPrefix(reviewErr, "create pull review: ")); v != nil {
			res["verdict"] = v
		}
		w.WriteHeader(http.StatusBadGateway)
		_ = json.NewEncoder(w).Encode(res)
		return
	}
	n := len(f.reviews) + 1
	url := reviewURL(n)
	f.reviews = append(f.reviews, map[string]any{"id": n, "user": gtApp(), "body": p.Summary, "html_url": url,
		"lastEditedAt": nil, "editor": nil})
	res := map[string]any{"published": true, "review_url": url, "gate_posted": false}
	if p.Gate != nil && f.gateAnswer != nil {
		for k, v := range f.gateAnswer {
			res[k] = v
		}
	} else if p.Gate != nil {
		pin, _ := p.Gate["audited_sha"].(string)
		if pin != "" && !strings.HasPrefix(f.head, strings.ToLower(pin)) {
			res["gate_error"] = "the head moved since the audit (audited " + pin + ", head is now " + f.head + ")"
			// The server records the refusal for its reconciler, and says so.
			res["gate_disposition"] = "refused"
		} else {
			state := "success"
			if b, _ := p.Gate["blocking_count"].(float64); b > 0 {
				state = "failure"
			}
			note, _ := p.Gate["note"].(string)
			ctx, _ := p.Gate["context"].(string)
			f.postLocked(f.head, ctx, state, forge.TruncateStatusDescription(note), url, gtApp())
			res["gate_posted"], res["gate_state"], res["gate_sha"] = true, state, f.head
			res["gate_disposition"] = "posted"
		}
	}
	gate.posted = res["gate_posted"] == true
	gate.state, _ = res["gate_state"].(string)
	gate.sha, _ = res["gate_sha"].(string)
	gate.text, _ = res["gate_error"].(string)
	f.settle()
	f.mu.Unlock()
	if gate.posted && grant != nil {
		grant.SetVerdict(gate.sha, gate.state)
	}
	if v := f.applyVerdict(grant, p.Verdict, gate); v != nil {
		res["verdict"] = v
	}
	_ = json.NewEncoder(w).Encode(res)
}

// gtVerdictHasVerbs is verdictHasVerbs.
func gtVerdictHasVerbs(v map[string]any) bool {
	reviewers, _ := v["request_reviewers"].([]any)
	return v["approve"] == true || v["arm_merge_when_pipeline_succeeds"] == true || len(reviewers) > 0
}

var gtCommitID = regexp.MustCompile(`^[0-9a-fA-F]{7,40}$`)

// gtValidateVerdict is validatePublishVerdict: a verdict carrying verbs is
// well-formed or the whole publish is refused.
func gtValidateVerdict(v map[string]any) string {
	if v == nil || v["enabled"] != true || !gtVerdictHasVerbs(v) {
		return ""
	}
	switch m, _ := v["merge_method"].(string); m {
	case "", "merge", "squash", "rebase":
	default:
		return fmt.Sprintf("verdict.merge_method must be \"merge\", \"squash\" or \"rebase\" (got %q)", m)
	}
	audited, _ := v["audited_sha"].(string)
	switch audited = strings.TrimSpace(audited); {
	case audited == "":
		return "verdict verbs require verdict.audited_sha — mutations are never unpinned"
	case !gtCommitID.MatchString(audited):
		return fmt.Sprintf("verdict.audited_sha %q is not a commit id (7-40 hex)", audited)
	}
	return ""
}

// gtVerdictResult is verdictResult as the server encodes it, with its
// always-present fields.
func gtVerdictResult(v map[string]any) map[string]any {
	out := map[string]any{"requested": true, "approve_posted": false, "merge_armed": false}
	if mode, _ := v["mode"].(string); strings.TrimSpace(mode) != "" {
		out["mode"] = strings.TrimSpace(mode)
	}
	return out
}

// gtRefuseVerdict is refuseVerdict.
func gtRefuseVerdict(v map[string]any, reason string) map[string]any {
	if v == nil || v["enabled"] != true {
		return nil
	}
	out := gtVerdictResult(v)
	if gtVerdictHasVerbs(v) {
		out["refused"] = reason
	} else {
		out["refused"] = "verdict enabled but no verb recognized — nothing executed"
	}
	return out
}

func gtShort(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

// gtEqualSHA is equalSHA: candidate a case-insensitive prefix of full.
func gtEqualSHA(full, candidate string) bool {
	return candidate != "" && len(candidate) <= len(full) && strings.EqualFold(full[:len(candidate)], candidate)
}

// applyVerdict is applyPublishVerdict for the one verb this bot sends, the
// arming, called with f.mu released: the server re-reads the head and arms
// through its own GitHub client, which reaches this forge again. The grant
// carries publishCapMerge (the manifest declares merge: write).
func (f *gtForge) applyVerdict(grant *grantGateway, v map[string]any, gate gtGateOutcome) map[string]any {
	if v == nil || v["enabled"] != true {
		return nil
	}
	out := gtVerdictResult(v)
	if !gtVerdictHasVerbs(v) {
		out["refused"] = "verdict enabled but no verb recognized — nothing executed"
		return out
	}
	if v["approve"] == true || v["request_reviewers"] != nil {
		f.t.Errorf("the publish asks a verdict verb this bot never sends: %v", v)
	}
	if !gate.enabled {
		out["refused"] = "verdict gestures require an enabled gate block — the gate status is the audit and ordering anchor"
		return out
	}
	if !gate.posted {
		out["refused"] = "the gate status did not post: " + gate.text
		return out
	}
	if grant == nil {
		out["refused"] = "no grant to arm through"
		return out
	}
	ctx := context.Background()
	pr, err := grant.client.GetPullRequest(ctx, grant.repo, grant.number)
	if err != nil {
		out["refused"] = "head re-read: " + err.Error()
		return out
	}
	if pr.State != "" && pr.State != "open" {
		out["refused"] = "the pull request is " + pr.State + " — gestures never run on a revision that left the merge decision"
		return out
	}
	head := strings.TrimSpace(pr.HeadSHA)
	if head == "" {
		out["refused"] = "the forge returned no head sha on the re-read"
		return out
	}
	if !gtEqualSHA(head, gate.sha) {
		out["refused"] = "the head moved between the check and the gestures (check " + gtShort(gate.sha) + ", head is now " + gtShort(head) + ")"
		return out
	}
	audited, _ := v["audited_sha"].(string)
	if audited = strings.TrimSpace(audited); !gtEqualSHA(head, audited) {
		out["refused"] = "the head moved since the audit (audited " + audited + ", head is now " + head + ")"
		return out
	}
	if mode, _ := v["mode"].(string); strings.EqualFold(strings.ReplaceAll(strings.TrimSpace(mode), "-", "_"), "dry_run") {
		out["refused"] = "the verdict declares mode dry_run — a dry-run verdict never carries verbs; fix the bundle's fold"
		return out
	}
	if v["arm_merge_when_pipeline_succeeds"] == true {
		if gate.state != string(forge.CommitStateSuccess) {
			out["merge_error"] = "skipped: the check posted red — approval and arming never follow a red gate"
			return out
		}
		method := forge.MergeMerge
		if m, _ := v["merge_method"].(string); strings.TrimSpace(m) != "" {
			method = forge.MergeMethod(m)
		}
		del, _ := v["remove_source_branch"].(bool)
		res, err := grant.client.ArmAutoMerge(ctx, grant.repo, grant.number, forge.AutoMergeOptions{Method: method, SHA: gate.sha, DeleteBranch: del})
		if err != nil {
			out["merge_error"] = err.Error()
		} else {
			out["merge_armed"], out["merge_state"] = true, res.State
		}
	}
	return out
}

func gtGraphQLError(w http.ResponseWriter, msg string) {
	_ = json.NewEncoder(w).Encode(map[string]any{"errors": []map[string]any{{"type": "UNPROCESSABLE", "message": msg}}})
}

func (f *gtForge) graphql(w http.ResponseWriter, r *http.Request, raw []byte) {
	var q struct {
		Query     string         `json:"query"`
		Variables map[string]any `json:"variables"`
	}
	if err := json.Unmarshal(raw, &q); err != nil {
		f.t.Errorf("decode GraphQL body: %v", err)
	}
	if msg := assertValidGraphQL(q.Query); strings.Contains(q.Query, "$") && msg != "" {
		f.t.Errorf("invalid GraphQL sent: %s\nquery: %s", msg, q.Query)
	}
	data := func(d map[string]any) { _ = json.NewEncoder(w).Encode(map[string]any{"data": d}) }
	oid, _ := q.Variables["oid"].(string)
	switch {
	case strings.Contains(q.Query, "disablePullRequestAutoMerge"):
		f.autoMerge = ""
		data(map[string]any{"disablePullRequestAutoMerge": map[string]any{"clientMutationId": nil}})
	case strings.Contains(q.Query, "enablePullRequestAutoMerge"):
		switch s := f.state(); {
		case oid != f.head:
			gtGraphQLError(w, "Expected head sha did not match current head ref.")
		case s == "CLEAN":
			gtGraphQLError(w, "Pull request Pull request is in clean status")
		case s == "UNSTABLE":
			gtGraphQLError(w, "Pull request Pull request is in unstable status")
		default:
			f.autoMerge = gtAppLogin
			f.armedOn = append(f.armedOn, oid)
			method, _ := q.Variables["method"].(string)
			f.armedWith = append(f.armedWith, method)
			f.settle()
			data(map[string]any{"enablePullRequestAutoMerge": map[string]any{"clientMutationId": nil}})
		}
	case strings.Contains(q.Query, "mergePullRequest"):
		if oid != f.head {
			gtGraphQLError(w, "Head branch was modified. Review and try the merge again.")
			return
		}
		if s := f.state(); s == "BLOCKED" || s == "BEHIND" {
			gtGraphQLError(w, "Required status checks have not passed ("+s+")")
			return
		}
		f.merged, f.how = oid, "mergePullRequest@"+oid
		data(map[string]any{"mergePullRequest": map[string]any{"clientMutationId": nil}})
	case strings.Contains(q.Query, "enqueuePullRequest"), strings.Contains(q.Query, "dequeuePullRequest"):
		f.t.Errorf("a merge queue the base does not have was used: %s", q.Query)
		gtGraphQLError(w, "no merge queue")
	case strings.Contains(q.Query, "pullRequest(number: $number) { id }"):
		data(map[string]any{"repository": map[string]any{"pullRequest": map[string]any{"id": "PR_7"}}})
	case strings.Contains(q.Query, "statusCheckRollup"):
		nodes := f.rollup(f.head)
		data(map[string]any{"repository": map[string]any{"pullRequest": map[string]any{"commits": map[string]any{
			"nodes": []any{map[string]any{"commit": map[string]any{"oid": f.head, "statusCheckRollup": map[string]any{
				"contexts": map[string]any{"totalCount": len(nodes), "pageInfo": map[string]any{"hasNextPage": false}, "nodes": nodes}}}}}}}}})
	case strings.Contains(q.Query, "mergeQueue("):
		data(map[string]any{"repository": map[string]any{"mergeQueue": nil}})
	case strings.Contains(q.Query, "reviews("):
		nodes := []any{}
		for _, rv := range f.reviews {
			nodes = append(nodes, graphQLReview(rv))
		}
		data(map[string]any{"repository": map[string]any{"pullRequest": map[string]any{"reviews": map[string]any{
			"pageInfo": map[string]any{"hasNextPage": false, "endCursor": nil}, "nodes": nodes}}}})
	case strings.Contains(q.Query, "autoMergeAllowed"):
		if !strings.Contains(r.Header.Get("Accept"), "merge-info-preview") {
			f.t.Errorf("mergeStateStatus queried without the merge-info-preview Accept header")
		}
		pr := map[string]any{"id": "PR_7", "state": "OPEN", "isDraft": false, "headRefOid": f.head, "baseRefName": "main",
			"mergeable": "MERGEABLE", "mergeStateStatus": f.state(), "autoMergeRequest": nil, "mergeQueueEntry": nil}
		if f.merged != "" {
			pr["state"] = "MERGED"
		}
		if f.autoMerge != "" {
			pr["autoMergeRequest"] = map[string]any{"enabledAt": "2026-11-10T08:00:00Z", "mergeMethod": "SQUASH",
				"enabledBy": map[string]any{"login": f.autoMerge}}
		}
		data(map[string]any{"repository": map[string]any{"mergeCommitAllowed": true, "squashMergeAllowed": true,
			"rebaseMergeAllowed": true, "autoMergeAllowed": true, "pullRequest": pr}})
	case strings.Contains(q.Query, "viewer"):
		data(map[string]any{"viewer": map[string]any{"login": gtAppLogin, "databaseId": vettyID}})
	default:
		f.t.Errorf("the bot asked the forge an unexpected GraphQL query: %s", q.Query)
		gtGraphQLError(w, "unexpected query")
	}
}
