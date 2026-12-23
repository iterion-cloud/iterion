package server

import (
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/orgusage"
	"github.com/iterion-cloud/iterion/pkg/webhooks"
	"github.com/iterion-cloud/iterion/pkg/webhooks/prforge"
)

// The second, by enumeration. A forge stamps an issue at second precision
// and does not keep the order of one second's deliveries, so the label
// memory is held to what it must do for EVERY arrival order of a second's
// events:
//
//   - never launch for a label no gesture applied;
//   - launch at most once per gesture, and at least once outside the limits
//     the documentation states: a first sight, a creation whose label change
//     is delivered before its opening, a label one second both applied and
//     removed;
//   - under the zero-touch lane, launch the opening exactly once.
//
// Every history of one issue below — an opening, events that change no label
// (assigned, milestoned, edited, closed), label changes over three labels —
// is played through the real handler in every arrival order of its hot
// second, once per trigger label (the webhook's allowlist holds that one
// alone, so every launch is that label's), with every run ended before the
// next delivery, followed by three seconds that toggle the triggers, docs,
// then the triggers again — what the hot second left behind is read there —
// and with each event replayed after the fact.
//
// ITERION_LABEL_ENUM_K=3 plays three events per second (a few minutes); the
// default plays two.

var (
	secLabels   = []string{"bug", "docs", "implement"}
	secTriggers = []string{"implement", "bug"}
	secOthers   = []string{"assigned", "assigned", "milestoned", "edited", "closed"}
)

func secSet(mask int) []string {
	var set []string
	for i, label := range secLabels {
		if mask&(1<<i) != 0 {
			set = append(set, label)
		}
	}
	return set
}

func secHas(mask int, label string) bool {
	for i, l := range secLabels {
		if l == label {
			return mask&(1<<i) != 0
		}
	}
	return false
}

// secEvent is one real event of the issue, as a Forgejo hook sends it: the
// issue's whole resulting label set, and no word of what changed.
type secEvent struct {
	action string
	change bool // a label change
	opened bool // the issue's opening
	set    int
	body   string
}

func secBody(created, action string, set int, at string, flavor int) string {
	names := make([]string, 0, len(secLabels))
	for _, label := range secSet(set) {
		names = append(names, fmt.Sprintf(`{"id": 1, "name": %q}`, label))
	}
	who := []string{"bob", "carol", "dave"}
	assignees := make([]string, 0, flavor%len(who))
	for i := 0; i < flavor%len(who); i++ {
		assignees = append(assignees, `{"login": "`+who[i]+`"}`)
	}
	return `{"action": "` + action + `", "number": 42,
	  "issue": {"id": 1234, "number": 42, "title": "Add a CSV export endpoint", "body": "Users need their data as CSV.",
	    "state": "open", "created_at": "` + created + `", "updated_at": "` + at + `", "labels": [` + strings.Join(names, ", ") + `],
	    "assignees": [` + strings.Join(assignees, ", ") + `],
	    "user": {"login": "alice"}, "html_url": "https://forgejo.example/acme/widgets/issues/42"},
	  "repository": {"id": 7, "name": "widgets", "owner": "acme", "full_name": "acme/widgets",
	    "clone_url": "https://forgejo.example/acme/widgets.git", "default_branch": "main"},
	  "sender": {"login": "alice"}}`
}

// secHistory renders the real events of one second: the opening, when the
// issue is created then, and the states the issue went through. A changed
// state is a label change, an unchanged one an event that changes no label.
// Two real events never share bytes: each event that changes no label has
// its own action and assignees.
func secHistory(created, at string, open bool, s0 int, states []int) []secEvent {
	mk := func(action string, set, flavor int) secEvent {
		return secEvent{action: action, set: set,
			change: action == prforge.IssueActionLabelUpdated || action == prforge.IssueActionLabelCleared,
			opened: action == "opened", body: secBody(created, action, set, at, flavor)}
	}
	var events []secEvent
	if open {
		events = append(events, mk("opened", s0, 0))
	}
	before := s0
	for i, set := range states {
		switch {
		case set != before && set == 0:
			events = append(events, mk(prforge.IssueActionLabelCleared, set, 0))
		case set != before:
			events = append(events, mk(prforge.IssueActionLabelUpdated, set, 0))
		default:
			events = append(events, mk(secOthers[i%len(secOthers)], set, i+1))
		}
		before = set
	}
	return events
}

// secAfter renders three seconds after the hot one, one label change each,
// toggling the labels of each step in turn. Two orders are played: the
// triggers first — the first second after reads what the hot second left
// of them before any other change replaces it — and docs first — a change
// that shows the triggers without touching them, which must not credit
// them again.
var secAfterOrders = []struct {
	name  string
	steps []int
}{{"triggers first", []int{4 | 1, 2, 4 | 1}}, {"docs first", []int{2, 4 | 1, 2}}}

func secAfter(created string, final int, at func(int) string, steps []int) []secEvent {
	var after []secEvent
	set := final
	for i, bits := range steps {
		set ^= bits
		action := prforge.IssueActionLabelUpdated
		if set == 0 {
			action = prforge.IssueActionLabelCleared
		}
		after = append(after, secEvent{action: action, change: true, set: set,
			body: secBody(created, action, set, at(60*(i+1)), 0)})
	}
	return after
}

func secPerms(n int) [][]int {
	var out [][]int
	idx := make([]int, n)
	for i := range idx {
		idx[i] = i
	}
	var rec func(k int)
	rec = func(k int) {
		if k == n {
			out = append(out, append([]int(nil), idx...))
			return
		}
		for i := k; i < n; i++ {
			idx[k], idx[i] = idx[i], idx[k]
			rec(k + 1)
			idx[k], idx[i] = idx[i], idx[k]
		}
	}
	rec(0)
	return out
}

// secScene is one history played in one arrival order. family K is an issue
// the hook has seen before the hot second, C an issue created in it.
type secScene struct {
	family, after string
	// inside replays the hot second's events inside it, before the seconds
	// after; between delivers an event that changes no label between the
	// hot second and the next, showing the set the hot second ended on.
	inside, between                  bool
	prelude, events, epilogue        []secEvent
	order                            []int
	s0                               int
	firstContact, zeroTouch, replays bool
	// created and betweenAt stamp the event between the seconds.
	created, betweenAt string
}

// final is the set the hot second ended on.
func (sc secScene) final() int {
	set := sc.s0
	for _, ev := range sc.events {
		set = ev.set
	}
	return set
}

func (sc secScene) describe() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s (%s after, inside=%v, between=%v) s0=%v hot:", sc.family, sc.after, sc.inside, sc.between, secSet(sc.s0))
	for _, i := range sc.order {
		ev := sc.events[i]
		fmt.Fprintf(&b, " %s%v", ev.action, secSet(ev.set))
	}
	return b.String()
}

// Each history reuses one server until the subtest cleans it up.
// Each scene starts with fresh stores, counters and runs.
type secRig struct {
	h    *fjIssues
	base webhooks.Config
}

func newSecRig(t *testing.T) *secRig {
	t.Helper()
	h := newFjIssues(t)
	return &secRig{h: h, base: h.cfg}
}

// scene readies the rig's server for one scene, as a fresh one would be.
func (r *secRig) scene() *fjIssues {
	h, s := r.h, r.h.s
	s.webhookIssueLabels = webhooks.NewMemoryIssueLabelStore()
	s.webhookDeliveries = webhooks.NewMemoryDeliveryStore()
	s.webhookCounter = webhooks.NewMemoryCounter()
	h.counter = orgusage.NewMemoryCounter()
	s.orgUsage = h.counter
	h.runs.mu.Lock()
	h.runs.launched, h.runs.live, h.runs.canceled = nil, map[string]bool{}, nil
	h.runs.mu.Unlock()
	h.launched = nil
	h.cfg = r.base
	return h
}

// secPlay plays the scene and returns what the lane of `only` launched,
// how many gestures applied `only`, and how many times the opening launched
// under the zero-touch lane.
func secPlay(t *testing.T, rig *secRig, sc secScene, only string) (launches, gestures, openings int) {
	t.Helper()
	h := rig.scene()
	h.cfg.LabelAllowlist = []string{only}
	if sc.zeroTouch {
		h.cfg.AutoImplementOnOpen = true
		h.cfg.AuthorAllowlist = []string{"alice"}
	}
	n := 0
	counted := false // the prelude only brings the issue to where the second starts
	deliver := func(ev secEvent) {
		n++
		before := h.runs.count()
		w := h.deliver(ev.body, fmt.Sprintf("d-%d", n))
		if w.Code != http.StatusOK && w.Code != http.StatusAccepted {
			t.Fatalf("%s [%s]: %s answered %d: %s", sc.describe(), only, ev.action, w.Code, w.Body.String())
		}
		h.runs.mu.Lock()
		fresh := append([]string(nil), h.runs.launched[before:]...)
		h.runs.mu.Unlock()
		for _, id := range fresh {
			h.runs.end(id) // the lane is free again before the next delivery
		}
		if !counted {
			// The prelude only brings the issue to where the second starts.
		} else if ev.opened && sc.zeroTouch {
			openings += len(fresh)
		} else {
			launches += len(fresh)
		}
	}
	for _, ev := range sc.prelude {
		deliver(ev)
	}
	counted = true
	for _, i := range sc.order {
		deliver(sc.events[i])
	}
	if sc.inside {
		for _, i := range sc.order {
			deliver(sc.events[i])
		}
	}
	if sc.between {
		deliver(secEvent{action: "edited", set: sc.final(),
			body: secBody(sc.created, "edited", sc.final(), sc.betweenAt, 0)})
	}
	for _, ev := range sc.epilogue {
		deliver(ev)
	}
	if sc.replays {
		for _, i := range sc.order {
			deliver(sc.events[i])
		}
		for _, ev := range sc.epilogue {
			deliver(ev)
		}
	}
	// The gestures the history really made: every trigger a label change
	// applied, in the second and in the epilogue.
	before := sc.s0
	for _, ev := range slices.Concat(sc.events, sc.epilogue) {
		if ev.change && secHas(ev.set, only) && !secHas(before, only) {
			gestures++
		}
		before = ev.set
	}
	return launches, gestures, openings
}

// secExcusable counts the gestures applying `only` that a stated limit may
// leave unlaunched: outside them, the memory owes every gesture its launch.
//   - A first sight: the hot second's gestures. A creation whose label
//     change is delivered before its opening: the same — except that once
//     the opening says where the second started, a label the issue was not
//     created with and ends the second carrying is owed, and the first
//     change after the second that shows it launches it once.
//   - A second whose start is unknown tracks no removal: when it showed the
//     label and ended without it, the label's next application may read as
//     still there — unless an event in between showed it gone.
//   - Inside one second the memory does not tell which change came last. A
//     label the second did not start with, applied and removed there, costs
//     one gesture — its second application in that second, or its next
//     application, which may read as still there unless an event in between
//     showed it gone. A label it started with, removed and applied again
//     there, is owed to the issue's next label change that still shows it:
//     only when the first change after the second does not show it is that
//     gesture lost.
func (sc secScene) secExcusable(only string) int {
	hot, flips, before := 0, 0, sc.s0
	for _, ev := range sc.events {
		if ev.change && secHas(ev.set, only) != secHas(before, only) {
			flips++
			if secHas(ev.set, only) {
				hot++
			}
		}
		before = ev.set
	}
	final := secHas(sc.final(), only)
	nextShows := len(sc.epilogue) > 0 && secHas(sc.epilogue[0].set, only)
	creationFirstSight := false
	if slices.ContainsFunc(sc.events, func(ev secEvent) bool { return ev.opened }) {
		for _, i := range sc.order {
			if sc.events[i].opened {
				break
			}
			if sc.events[i].change {
				creationFirstSight = true
				break
			}
		}
	}
	if sc.firstContact || creationFirstSight {
		excusable := hot
		if creationFirstSight && !secHas(sc.s0, only) && final && nextShows && hot > 0 {
			excusable-- // owed once the opening came
		}
		shown := slices.ContainsFunc(sc.events, func(ev secEvent) bool { return secHas(ev.set, only) })
		if shown && !final && !sc.between {
			excusable++
		}
		return excusable
	}
	if flips < 2 {
		return 0
	}
	if !secHas(sc.s0, only) {
		if !final && sc.between {
			return 0
		}
		return 1
	}
	if final && nextShows {
		return 0
	}
	return hot
}

func TestForgejoIssues_SecondsAreJudgedWithoutALaunchNoGestureMade(t *testing.T) {
	k := 2
	if v := os.Getenv("ITERION_LABEL_ENUM_K"); v != "" {
		if _, err := fmt.Sscan(v, &k); err != nil || k < 1 || k > 4 {
			t.Fatalf("ITERION_LABEL_ENUM_K=%q: want 1 to 4", v)
		}
	}
	hot := time.Date(2026, 12, 18, 9, 0, 0, 0, time.UTC)
	at := func(sec int) string { return hot.Add(time.Duration(sec) * time.Second).Format(time.RFC3339) }
	type result struct {
		played, limited int
		bad             []string
	}
	var histories []*result
	check := func(t *testing.T, rig *secRig, res *result, sc secScene) {
		res.played++
		for _, only := range secTriggers {
			excusable := sc.secExcusable(only)
			if excusable > 0 {
				res.limited++
			}
			launches, gestures, openings := secPlay(t, rig, sc, only)
			what := ""
			switch {
			case gestures == 0 && launches > 0:
				what = fmt.Sprintf("launched %d time(s) for %s, which no gesture applied", launches, only)
			case launches > gestures:
				what = fmt.Sprintf("launched %d time(s) for %s, %d gesture(s)", launches, only, gestures)
			case gestures-launches > excusable:
				// A stated limit may cost a gesture its launch — no more
				// gestures than it covers. Nothing costs a launch no
				// gesture made, nor a second one.
				what = fmt.Sprintf("launched %d time(s) for %s, %d gesture(s), %d of them under a stated limit", launches, only, gestures, excusable)
			}
			if what == "" && sc.zeroTouch && openings != 1 {
				what = fmt.Sprintf("launched the opening %d time(s), want once", openings)
			}
			if what == "" {
				continue
			}
			res.bad = append(res.bad, fmt.Sprintf("%s, %s [%s] (the second's events arrived as %v): %s", sc.family, sc.describe(), only, sc.order, what))
		}
	}
	var rec func(i int, states []int)
	rec = func(i int, states []int) {
		if i == k {
			// Each history owns its rig and its results. The recursion can
			// reuse the backing array while parallel subtests wait to run.
			states := slices.Clone(states)
			res := new(result)
			histories = append(histories, res)
			t.Run(fmt.Sprintf("states=%v", states), func(t *testing.T) {
				t.Parallel()
				rig := newSecRig(t)
				for s0 := 0; s0 < 1<<len(secLabels); s0++ {
					// An issue the hook knows.
					known := []secEvent{{action: "opened", opened: true, body: secBody(at(-3600), "opened", 0, at(-120), 0)}}
					if s0 != 0 {
						known = append(known, secEvent{action: prforge.IssueActionLabelUpdated, change: true, set: s0,
							body: secBody(at(-3600), prforge.IssueActionLabelUpdated, s0, at(-60), 0)})
					}
					// An issue created in the hot second.
					final := s0
					for _, s := range states {
						final = s
					}
					// The issue the hook knows is played plain and with every
					// event replayed, then as a first contact with every event
					// replayed.
					for _, ao := range secAfterOrders {
						for _, between := range []bool{false, true} {
							after := secAfter(at(-3600), final, at, ao.steps)
							for _, order := range secPerms(k) {
								for _, mode := range []struct{ replays, inside bool }{{false, false}, {true, false}, {false, true}} {
									check(t, rig, res, secScene{family: "K", after: ao.name, prelude: known, s0: s0, order: order,
										replays: mode.replays, inside: mode.inside, between: between, created: at(-3600), betweenAt: at(30),
										events: secHistory(at(-3600), at(0), false, s0, states), epilogue: after})
								}
								check(t, rig, res, secScene{family: "K", after: ao.name, s0: s0, order: order, replays: true, firstContact: true,
									between: between, created: at(-3600), betweenAt: at(30),
									events: secHistory(at(-3600), at(0), false, s0, states), epilogue: after})
							}
							// The creation is played under the zero-touch lane, its
							// events replayed after the fact or inside their
							// second: the label memory reads no lane setting.
							creation := secHistory(at(0), at(0), true, s0, states)
							for _, order := range secPerms(k + 1) {
								for _, inside := range []bool{false, true} {
									check(t, rig, res, secScene{family: "C", after: ao.name, s0: s0, order: order, zeroTouch: true,
										replays: !inside, inside: inside, between: between, created: at(0), betweenAt: at(30),
										events:   creation,
										epilogue: secAfter(at(0), final, at, ao.steps),
									})
								}
							}
						}
					}
				}
			})
			return
		}
		for s := 0; s < 1<<len(secLabels); s++ {
			rec(i+1, append(states, s))
		}
	}
	// Cleanup runs after all parallel subtests. Report failures in
	// enumeration order, independent of which history finished first.
	t.Cleanup(func() {
		played, limited := 0, 0
		var bad []string
		for _, res := range histories {
			played += res.played
			limited += res.limited
			bad = append(bad, res.bad...)
		}
		if len(bad) > 0 {
			t.Errorf("%d of %d scenes broke the second's promises (first 8):\n%s", len(bad), played, strings.Join(bad[:min(len(bad), 8)], "\n"))
			return
		}
		t.Logf("%d scenes played, %d trigger readings of them under a stated limit", played, limited)
	})
	rec(0, nil)
}
