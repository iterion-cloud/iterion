//go:build iterion_exact

package cli_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/internal/clitest"
	"github.com/iterion-cloud/iterion/pkg/alert"
	"github.com/iterion-cloud/iterion/pkg/benchmark"
	"github.com/iterion-cloud/iterion/pkg/benchmark/asymptote"
	"github.com/iterion-cloud/iterion/pkg/benchmark/discovery"
	"github.com/iterion-cloud/iterion/pkg/cli"
	"github.com/iterion-cloud/iterion/pkg/cloud/orgsweep"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/operatormcp"
	"github.com/iterion-cloud/iterion/pkg/runops"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/storetest"
	"github.com/iterion-cloud/iterion/pkg/supervise"
	"github.com/iterion-cloud/iterion/pkg/trigger"
	"github.com/iterion-cloud/iterion/pkg/usernotify"
)

// The small API and background readers of Exact P5e (first group, #3952) read
// an Exact run through the door (store.ObserveRunFrom, store.ObserveRun where
// the reader builds its own context): a protocol-1 run, which a bare LoadRun
// refuses with ErrRunDataBindingRequired, is read instead of refused. Each
// reader is asked about a run born Exact × Incarnation through the birth
// policy, the way a store with the exact-births step applied births it
// (ADR-181 D1, D2). trigger.BuildRunOutcome and the completion notifier stay
// on their bare read in this group: runview makes both from its launch after
// the spawn, which a pkg/runview witness holds unbound (their census lines
// say so).
//
// These proofs live in pkg/cli, the one package of the group the
// qualification lane runs: task test:exact:run lists its packages and
// TestExactLanePackagesAreComplete holds that list to the packages holding a
// tagged or gated test, so a tagged file in another reader's package would
// need that list widened. A reader this package cannot reach from outside
// (worktreepool's, cmd/iterion's and dryrun's unexported functions) is held
// by the census guard and by its package's untagged tests.

// exactStore is a filesystem store whose ledger says the exact-births step
// applied: a birth there is Exact × Incarnation.
type exactStore struct {
	dir string
	s   *store.FilesystemRunStore
}

// newExactStore opens a store with the exact-births ledger applied until t
// ends. The caller holds storetest.GrantExactBirths, a process-wide grant:
// neither it nor this helper runs in parallel.
func newExactStore(t *testing.T) *exactStore {
	t.Helper()
	dir := t.TempDir()
	s, err := store.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	storetest.SetExactBirthsLedger(t, s, store.ExactBirthsApplied)
	return &exactStore{dir: dir, s: s}
}

// exactRun is an Exact run a reader is asked about.
type exactRun struct {
	id string
	// s is the store holding it.
	s *store.FilesystemRunStore
	// ctx is bound to the run: the context of its own invocation, which
	// its writes are made under.
	ctx context.Context
}

// birthExact births run id in st as Exact × Incarnation through the birth
// policy, and proves a bare LoadRun refuses it.
func (st *exactStore) birthExact(t *testing.T, id string) *exactRun {
	t.Helper()
	p, err := store.PrepareRunInvocation(t.Context(), st.s, store.NewRunInvocation{Spec: store.RunCreateSpec{ID: id, WorkflowName: "wf", Status: store.RunStatusQueued}})
	if err != nil {
		t.Fatalf("birth %s exact: %v", id, err)
	}
	if p.Run.DataProtocol != store.IncarnationRunData || store.ValueFormat(p.Run.FormatVersion) != store.ExactValueFormat {
		t.Fatalf("fixture: run %s was born protocol %d format %d, want Exact × Incarnation", id, p.Run.DataProtocol, p.Run.FormatVersion)
	}
	if _, err := st.s.LoadRun(t.Context(), id); !errors.Is(err, store.ErrRunDataBindingRequired) {
		t.Fatalf("fixture: a bare LoadRun of the Exact run %s = %v, want ErrRunDataBindingRequired", id, err)
	}
	return &exactRun{id: id, s: st.s, ctx: p.Context}
}

// birthExactIn opens a store and births run id in it as Exact.
func birthExactIn(t *testing.T, id string) (*exactStore, *exactRun) {
	t.Helper()
	st := newExactStore(t)
	return st, st.birthExact(t, id)
}

// end drives the run to status with runErr, after appending events to it.
func (r *exactRun) end(t *testing.T, status store.RunStatus, runErr string, events ...store.Event) {
	t.Helper()
	for _, e := range events {
		e.RunID = r.id
		if _, err := r.s.AppendEvent(r.ctx, r.id, e); err != nil {
			t.Fatalf("append %s to %s: %v", e.Type, r.id, err)
		}
	}
	if err := r.s.UpdateRunStatus(r.ctx, r.id, status, runErr); err != nil {
		t.Fatalf("end %s as %s: %v", r.id, status, err)
	}
}

// failure is the event a diagnosis, a profile and a series all read.
func failure() store.Event {
	return store.Event{
		Type: store.EventRunFailed, NodeID: "seal_experience",
		Data: map[string]any{"code": "EXECUTION_FAILED", "error": "candidate artifact missing"},
	}
}

// userSink keeps the notifications the user dispatcher hands it.
type userSink struct{ seen []usernotify.Notification }

func (s *userSink) Name() string { return "capture" }

func (s *userSink) Deliver(_ context.Context, n usernotify.Notification) error {
	s.seen = append(s.seen, n)
	return nil
}

// TestSmallReadersReadAnExactRunThroughTheDoor: each reader of the group
// reached from this package answers about an Exact run. A reader put back on
// a bare LoadRun is refused with ErrRunDataBindingRequired and fails here.
func TestSmallReadersReadAnExactRunThroughTheDoor(t *testing.T) {
	storetest.GrantExactBirths(t)
	caps := runops.NewCapabilities(runops.CapRunsRead)

	t.Run("iterion inspect", func(t *testing.T) {
		st, ex := birthExactIn(t, "inc-inspect")
		ex.end(t, store.RunStatusFailed, "candidate artifact missing", failure())
		p, out := clitest.NewTestPrinter(cli.OutputJSON)
		if err := cli.RunInspect(cli.InspectOptions{RunID: ex.id, StoreDir: st.dir, Events: true}, p); err != nil {
			t.Fatalf("inspect of an Exact run: %v", err)
		}
		var got struct {
			Run struct {
				ID     string          `json:"id"`
				Status store.RunStatus `json:"status"`
			} `json:"run"`
			Events []struct {
				Type store.EventType `json:"type"`
			} `json:"events"`
		}
		if err := json.Unmarshal(out.Bytes(), &got); err != nil {
			t.Fatalf("decode the inspect output: %v\n%s", err, out.String())
		}
		if got.Run.ID != ex.id || got.Run.Status != store.RunStatusFailed {
			t.Fatalf("inspect of %s printed run %q in %q", ex.id, got.Run.ID, got.Run.Status)
		}
		if len(got.Events) != 1 || got.Events[0].Type != store.EventRunFailed {
			t.Fatalf("inspect --events of an Exact run printed %d event(s), want the run's failure: %s", len(got.Events), out.String())
		}
	})

	t.Run("iterion reliability report", func(t *testing.T) {
		st, ex := birthExactIn(t, "inc-reliability")
		ex.end(t, store.RunStatusFinished, "")
		p, out := clitest.NewTestPrinter(cli.OutputJSON)
		if err := cli.RunReliabilityReport(t.Context(), cli.ReliabilityOptions{RunID: ex.id, StoreDir: st.dir}, p); err != nil {
			t.Fatalf("reliability report of an Exact run: %v", err)
		}
		var got cli.ReliabilityReport
		if err := json.Unmarshal(out.Bytes(), &got); err != nil {
			t.Fatalf("decode the report: %v\n%s", err, out.String())
		}
		if got.Run == nil || got.Run.RunID != ex.id {
			t.Fatalf("the report of %s measured %+v", ex.id, got.Run)
		}
	})

	t.Run("runops run_get", func(t *testing.T) {
		_, ex := birthExactIn(t, "inc-run-get")
		ex.end(t, store.RunStatusFailedResumable, "candidate artifact missing", failure())
		raw, err := runops.Call(t.Context(), ex.s, caps, "run_get", json.RawMessage(`{"run_id":"inc-run-get"}`))
		if err != nil {
			t.Fatalf("run_get of an Exact run: %v", err)
		}
		var got struct {
			ID          string `json:"id"`
			Status      string `json:"status"`
			FailingNode string `json:"failing_node"`
			ErrorCode   string `json:"error_code"`
		}
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatal(err)
		}
		if got.ID != ex.id || got.Status != string(store.RunStatusFailedResumable) || got.FailingNode != "seal_experience" || got.ErrorCode != "EXECUTION_FAILED" {
			t.Fatalf("run_get of an Exact run answered %s", raw)
		}
	})

	t.Run("runops run_events", func(t *testing.T) {
		_, ex := birthExactIn(t, "inc-run-events")
		ex.end(t, store.RunStatusFailed, "candidate artifact missing", failure())
		raw, err := runops.Call(t.Context(), ex.s, caps, "run_events", json.RawMessage(`{"run_id":"inc-run-events"}`))
		if err != nil {
			t.Fatalf("run_events of an Exact run: %v", err)
		}
		if ev := eventsOf(t, raw); len(ev) != 1 || ev[0].Type != store.EventRunFailed || ev[0].NodeID != "seal_experience" {
			t.Fatalf("run_events of an Exact run answered %s", raw)
		}
	})

	// The in-run run tools are called under the invocation context of the run
	// they run in, which carries that run's own binding. From inside an
	// Exact run, a read of ANOTHER Exact run is answered, and a read of the
	// run itself is answered under its own binding; the caller's binding
	// is kept: the door still refuses that other run under it.
	t.Run("runops from inside an Exact run", func(t *testing.T) {
		st := newExactStore(t)
		self := st.birthExact(t, "inc-self")
		other := st.birthExact(t, "inc-other")
		other.end(t, store.RunStatusFailed, "candidate artifact missing", failure())
		if _, _, err := store.ObserveRun(self.ctx, st.s, other.id); !errors.Is(err, store.ErrRunDataIdentityChanged) {
			t.Fatalf("fixture: the door's fresh read of %s under the invocation context of %s = %v, want a refusal", other.id, self.id, err)
		}
		raw, err := runops.Call(self.ctx, st.s, caps, "run_get", json.RawMessage(`{"run_id":"inc-other"}`))
		if err != nil {
			t.Fatalf("run_get of another Exact run from inside an Exact run: %v", err)
		}
		var got struct {
			ID          string `json:"id"`
			FailingNode string `json:"failing_node"`
		}
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatal(err)
		}
		if got.ID != other.id || got.FailingNode != "seal_experience" {
			t.Fatalf("run_get of %s from inside %s answered %s", other.id, self.id, raw)
		}
		raw, err = runops.Call(self.ctx, st.s, caps, "run_events", json.RawMessage(`{"run_id":"inc-other"}`))
		if err != nil {
			t.Fatalf("run_events of another Exact run from inside an Exact run: %v", err)
		}
		if ev := eventsOf(t, raw); len(ev) != 1 || ev[0].Type != store.EventRunFailed {
			t.Fatalf("run_events of %s from inside %s answered %s", other.id, self.id, raw)
		}
		raw, err = runops.Call(self.ctx, st.s, caps, "run_get", json.RawMessage(`{"run_id":"inc-self"}`))
		if err != nil {
			t.Fatalf("run_get of an Exact run from inside itself, under its own binding: %v", err)
		}
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatal(err)
		}
		if got.ID != self.id {
			t.Fatalf("run_get of %s from inside itself answered %s", self.id, raw)
		}
		if _, _, err := store.ObserveRun(self.ctx, st.s, other.id); !errors.Is(err, store.ErrRunDataIdentityChanged) {
			t.Fatalf("after the tools ran, the caller's context reads %s: %v (its binding to %s was weakened)", other.id, err, self.id)
		}
	})

	t.Run("benchmark CollectMetrics", func(t *testing.T) {
		_, ex := birthExactIn(t, "inc-metrics")
		ex.end(t, store.RunStatusFinished, "", store.Event{Type: store.EventLLMRequest, NodeID: "agent"})
		m, err := benchmark.CollectMetrics(t.Context(), ex.s, ex.id, "recipe", "")
		if err != nil {
			t.Fatalf("CollectMetrics of an Exact run: %v", err)
		}
		if m.RunID != ex.id || m.Status != string(store.RunStatusFinished) || m.ModelCalls != 1 {
			t.Fatalf("CollectMetrics of an Exact run = %+v", m)
		}
	})

	t.Run("benchmark discovery ParseRun", func(t *testing.T) {
		_, ex := birthExactIn(t, "inc-profile")
		ex.end(t, store.RunStatusFailed, "candidate artifact missing", failure())
		prof, err := discovery.ParseRun(t.Context(), ex.s, ex.id)
		if err != nil {
			t.Fatalf("discovery.ParseRun of an Exact run: %v", err)
		}
		if prof.RunID != ex.id || prof.Status != string(store.RunStatusFailed) {
			t.Fatalf("discovery.ParseRun of an Exact run = %+v", prof)
		}
	})

	t.Run("benchmark asymptote ParseRun", func(t *testing.T) {
		_, ex := birthExactIn(t, "inc-series")
		// The judge's verdict: the event stream's node_finished for the judge.
		ex.end(t, store.RunStatusFailed, "candidate artifact missing",
			store.Event{Type: store.EventNodeFinished, NodeID: "judge", Data: map[string]any{"output": map[string]any{"approved": true}}})
		series, err := asymptote.ParseRun(t.Context(), ex.s, ex.id, asymptote.ParseOptions{JudgeNodeID: "judge"})
		if err != nil {
			t.Fatalf("asymptote.ParseRun of an Exact run: %v", err)
		}
		if series.RunID != ex.id || series.Status != string(store.RunStatusFailed) || len(series.Scores) != 1 || series.Scores[0].Score != 1 {
			t.Fatalf("asymptote.ParseRun of an Exact run = %+v (scores %+v)", series, series.Scores)
		}
	})

	t.Run("alert OpsDispatcher Handle", func(t *testing.T) {
		_, ex := birthExactIn(t, "inc-alert")
		ex.end(t, store.RunStatusFailed, "candidate artifact missing")
		var got []alert.Alert
		d := &alert.OpsDispatcher{Runs: ex.s, Sinks: []alert.Sink{alert.FuncSink(func(_ context.Context, a alert.Alert) { got = append(got, a) })}}
		// The event names the run; the dispatcher reads the run itself.
		ev := trigger.Event{Source: trigger.SourceRun, Kind: trigger.KindRunFailed, Subject: trigger.Subject{Type: "run", ID: ex.id}}
		if err := d.Handle(t.Context(), ev); err != nil {
			t.Fatalf("Handle of an Exact run's outcome: %v", err)
		}
		if len(got) != 1 || got[0].Kind != alert.KindRunFailed || got[0].RunID != ex.id {
			t.Fatalf("the operator alert about an Exact run = %+v", got)
		}
	})

	// An event built before the enrichment sends the dispatcher back to the
	// run: the Exact run's owner is addressed.
	t.Run("usernotify Dispatcher Handle", func(t *testing.T) {
		_, ex := birthExactIn(t, "inc-notify-user")
		ex.end(t, store.RunStatusFinished, "")
		_, r, err := store.ObserveRun(t.Context(), ex.s, ex.id)
		if err != nil {
			t.Fatal(err)
		}
		r.TenantID, r.OwnerID, r.Name = "team-1", "owner-1", "Review release"
		if err := ex.s.SaveRun(ex.ctx, r); err != nil {
			t.Fatal(err)
		}
		// The event an emitter built before the enrichment existed: no
		// tenant, no owner, no title.
		ev := trigger.Event{Source: trigger.SourceRun, Kind: trigger.KindRunFinished, Subject: trigger.Subject{Type: "run", ID: ex.id}, Payload: map[string]any{"run_id": ex.id}}
		sink := &userSink{}
		d := usernotify.NewDispatcher(ex.s, nil, usernotify.NewMemSentStore(), "https://iterion.example", nil, sink)
		if err := d.Handle(t.Context(), ev); err != nil {
			t.Fatalf("Handle of an Exact run's outcome: %v", err)
		}
		if len(sink.seen) != 1 || len(sink.seen[0].UserIDs) != 1 || sink.seen[0].UserIDs[0] != "owner-1" || sink.seen[0].TenantID != "team-1" {
			t.Fatalf("the notification filled from the Exact run = %+v", sink.seen)
		}
	})

	// A human-input notification previews the run's interaction: the run is
	// read through the door and the interaction under the context it
	// returned, where a bare read of an Exact run's interaction refuses.
	t.Run("usernotify Dispatcher Handle, human input", func(t *testing.T) {
		_, ex := birthExactIn(t, "inc-notify-ask")
		ex.end(t, store.RunStatusPausedWaitingHuman, "")
		if err := ex.s.WriteInteraction(ex.ctx, &store.Interaction{ID: "q1", RunID: ex.id, NodeID: "seal_experience", Questions: map[string]any{"instructions": "REVIEW THE SEAL BEFORE IT SHIPS"}}); err != nil {
			t.Fatalf("write the interaction of %s: %v", ex.id, err)
		}
		sink := &userSink{}
		d := usernotify.NewDispatcher(ex.s, nil, usernotify.NewMemSentStore(), "https://iterion.example", nil, sink)
		ev := trigger.Event{Source: trigger.SourceRun, Kind: trigger.KindRunPaused, TenantID: "team-1", Subject: trigger.Subject{Type: "run", ID: ex.id, Title: "Review release"}, Payload: map[string]any{"run_id": ex.id, "interaction_id": "q1", "node_id": "seal_experience", "owner_id": "owner-1"}}
		if err := d.Handle(t.Context(), ev); err != nil {
			t.Fatalf("Handle of an Exact run's human input: %v", err)
		}
		if len(sink.seen) != 1 || sink.seen[0].Body != "REVIEW THE SEAL BEFORE IT SHIPS" {
			t.Fatalf("the human-input notification of an Exact run = %+v, want its interaction previewed", sink.seen)
		}
	})

	t.Run("supervise StoreInjector Inject", func(t *testing.T) {
		_, ex := birthExactIn(t, "inc-steer")
		inj := &supervise.StoreInjector{Store: ex.s}
		if err := inj.Inject(t.Context(), ex.id, "agent", "keep going"); err != nil {
			t.Fatalf("Inject into an Exact run: %v", err)
		}
		pending, err := ex.s.LoadPendingQueuedMessages(ex.ctx, ex.id)
		if err != nil || len(pending) != 1 {
			t.Fatalf("the inbox of the Exact run holds %d message(s) (%v), want the one injected", len(pending), err)
		}
	})

	// The three local tools that read a run record each read the Exact run:
	// the get answers it, and the resume and the cancel judge its finished
	// status (the refusal names it), where a bare read names the missing
	// binding. The events and the log tools read the Exact run through the
	// door first, then its stream and its log under the context it returned.
	t.Run("operatormcp local tools", func(t *testing.T) {
		st, ex := birthExactIn(t, "inc-local")
		ex.end(t, store.RunStatusFailed, "candidate artifact missing", failure())
		logs := store.AsRunLogStore(ex.s)
		if logs == nil {
			t.Fatal("fixture: the store persists no run log")
		}
		if err := logs.AppendRunLog(ex.ctx, ex.id, 0, []byte("the run's own log line\n")); err != nil {
			t.Fatalf("append a log line to %s: %v", ex.id, err)
		}
		s := &operatormcp.Server{StoreDir: st.dir, WorkDir: t.TempDir()}
		res, err := s.Call(t.Context(), "local_run_get", json.RawMessage(`{"run_id":"inc-local"}`))
		if err != nil {
			t.Fatal(err)
		}
		if res.IsError || len(res.Content) != 1 {
			t.Fatalf("local_run_get of an Exact run answered %+v", res)
		}
		var view struct {
			ID     string `json:"id"`
			Status string `json:"status"`
			Error  string `json:"error"`
		}
		if err := json.Unmarshal([]byte(res.Content[0].Text), &view); err != nil {
			t.Fatalf("decode local_run_get: %v\n%s", err, res.Content[0].Text)
		}
		if view.ID != ex.id || view.Status != string(store.RunStatusFailed) || view.Error != "candidate artifact missing" {
			t.Fatalf("local_run_get of an Exact run answered %s", res.Content[0].Text)
		}
		res, err = s.Call(t.Context(), "local_run_events", json.RawMessage(`{"run_id":"inc-local"}`))
		if err != nil {
			t.Fatal(err)
		}
		if res.IsError || len(res.Content) != 1 {
			t.Fatalf("local_run_events of an Exact run answered %+v, want its failure event", res)
		}
		if ev := eventsOf(t, json.RawMessage(res.Content[0].Text)); len(ev) != 1 || ev[0].Type != store.EventRunFailed || ev[0].NodeID != "seal_experience" {
			t.Fatalf("local_run_events of an Exact run answered %s", res.Content[0].Text)
		}
		res, err = s.Call(t.Context(), "local_run_log", json.RawMessage(`{"run_id":"inc-local"}`))
		if err != nil || res.IsError || len(res.Content) != 1 || !strings.Contains(res.Content[0].Text, "the run's own log line") {
			t.Fatalf("local_run_log of an Exact run answered %+v (%v), want its log line", res, err)
		}

		ex.end(t, store.RunStatusFinished, "")
		for tool, refusal := range map[string]string{
			"local_resume":     "has status finished",
			"local_run_cancel": "is already finished",
		} {
			res, err := s.Call(t.Context(), tool, json.RawMessage(`{"run_id":"inc-local"}`))
			if err != nil {
				t.Fatalf("%s of an Exact run: %v", tool, err)
			}
			if !res.IsError || len(res.Content) != 1 || !strings.Contains(res.Content[0].Text, refusal) {
				t.Fatalf("%s of a finished Exact run answered %+v, want the refusal that judges its record (%q)", tool, res, refusal)
			}
		}
	})

	t.Run("orgsweep PurgeOrg", func(t *testing.T) {
		st, ex := birthExactIn(t, "inc-purged")
		ex.end(t, store.RunStatusFinished, "")
		// A run the purge cannot delete keeps the pass on its run step: the
		// Mongo sweep that follows it has no database here.
		live := st.birthExact(t, "run-live")
		ids := identity.NewMemoryStore()
		past := time.Now().UTC().Add(-time.Hour)
		org, err := ids.CreateOrg(t.Context(), identity.Org{ID: "org-exact", Name: "Org exact", Slug: "org-exact", Status: identity.TeamStatusPendingDeletion, PurgeAfter: &past})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ids.CreateTeam(t.Context(), identity.Team{ID: "team-exact", OrgID: org.ID, Name: "Team exact", Slug: "team-exact"}); err != nil {
			t.Fatal(err)
		}
		runs := &purgeableStore{FilesystemRunStore: st.s, ids: []string{ex.id, live.id}}
		p := &orgsweep.Purger{
			Store: ids,
			Runs:  runs,
			Cascade: func(context.Context, string) error {
				t.Error("the identity cascade ran behind a run the purge could not delete")
				return nil
			},
		}
		n, err := p.PurgeOrg(t.Context(), org.ID)
		if err == nil || !strings.Contains(err.Error(), live.id) {
			t.Fatalf("PurgeOrg = (%d, %v), want the pass withheld on %s", n, err, live.id)
		}
		if n != 1 {
			t.Fatalf("PurgeOrg deleted %d run(s), want the Exact run alone", n)
		}
		if len(runs.deletesBound) != 1 || !runs.deletesBound[0] {
			t.Fatalf("the purge deleted under a binding %v, want one delete under the binding of the header it observed", runs.deletesBound)
		}
		if _, _, err := store.ObserveRun(t.Context(), st.s, ex.id); !errors.Is(err, store.ErrRunNotFound) && !errors.Is(err, store.ErrRunDeleted) {
			t.Fatalf("the Exact run survives its purge: %v", err)
		}
	})
}

// eventsOf decodes the event list a run_events call answered.
func eventsOf(t *testing.T, raw json.RawMessage) []struct {
	Type   store.EventType `json:"type"`
	NodeID string          `json:"node_id"`
} {
	t.Helper()
	var got struct {
		Events []struct {
			Type   store.EventType `json:"type"`
			NodeID string          `json:"node_id"`
		} `json:"events"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	return got.Events
}

// purgeableStore is the filesystem store with a purge listing of its live
// runs alone: the ids of this one-tenant store the read door serves. The
// cloud listing (orgsweep.RunStore) also names the deletions whose cleanup
// has not completed; no deletion here stops part-way, so the live runs are
// all it would name. It records whether each delete was made under the
// binding of an observed header.
type purgeableStore struct {
	*store.FilesystemRunStore
	ids          []string
	deletesBound []bool
}

func (s *purgeableStore) DeleteRun(ctx context.Context, id string) error {
	_, bound := store.RunDataBindingFrom(ctx)
	s.deletesBound = append(s.deletesBound, bound)
	return s.FilesystemRunStore.DeleteRun(ctx, id)
}

func (s *purgeableStore) ListRunIDsForPurge(ctx context.Context) ([]string, error) {
	var live []string
	for _, id := range s.ids {
		if _, _, err := store.ObserveRun(store.WithoutRunDataBinding(ctx), s.FilesystemRunStore, id); err == nil {
			live = append(live, id)
		}
	}
	return live, nil
}
