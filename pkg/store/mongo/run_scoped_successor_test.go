package mongo

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/store"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

// The run_id-keyed domains — turns, tags, git metadata, route decisions and
// interactions — hold a run's records by run_id under every data protocol:
// no data namespace tells two births of one run ID apart. These helpers
// witness what a birth under a run ID reads of them: the rows of a deleted
// predecessor are purged before a successor can be born, a writer still bound
// to the predecessor is refused, and a protocol-1 birth refuses an ID whose
// domains already hold rows (refusePreexistingPayload). The protocol-1 rows
// live in run_scoped_successor_exact_test.go.

// runScopedWriter writes, under ctx, the record mark names for run id in one
// run_id-keyed domain, the collection that keeps it.
type runScopedWriter struct {
	name       string
	collection string
	write      func(ctx context.Context, s *Store, id, mark string) error
}

// runScopedWriters is every writer of a run_id-keyed domain. The first five
// create a record; FinishRouteDecision and AnswerInteractionCAS change the
// one ClaimRouteDecision and WriteInteraction create.
var runScopedWriters = []runScopedWriter{
	{"WriteTurn", colRunTurns, func(ctx context.Context, s *Store, id, mark string) error {
		return s.WriteTurn(ctx, &store.TurnCheckpoint{RunID: id, NodeID: mark, Backend: "claw", Messages: []byte(`[{"role":"user"}]`)})
	}},
	{"SetRunTags", colRunTags, func(ctx context.Context, s *Store, id, mark string) error {
		return s.SetRunTags(ctx, id, []string{mark})
	}},
	{"SaveRunGitMeta", colRunGitMeta, func(ctx context.Context, s *Store, id, mark string) error {
		return s.SaveRunGitMeta(ctx, id, &store.RunGitMeta{BaseCommit: mark})
	}},
	{"ClaimRouteDecision", colRouteDecisions, func(ctx context.Context, s *Store, id, mark string) error {
		claimed, existing, err := s.ClaimRouteDecision(ctx, store.RouteDecision{RunID: id, Decision: mark}, time.Time{})
		if err == nil && !claimed {
			return fmt.Errorf("the claim met the decision %+v", existing)
		}
		return err
	}},
	{"WriteInteraction", colInteractions, func(ctx context.Context, s *Store, id, mark string) error {
		return s.WriteInteraction(ctx, &store.Interaction{RunID: id, ID: mark, NodeID: mark, Questions: map[string]any{"q": mark}})
	}},
	{"FinishRouteDecision", colRouteDecisions, func(ctx context.Context, s *Store, id, _ string) error {
		return s.FinishRouteDecision(ctx, id, 0, store.RouteDecisionSucceeded, "")
	}},
	{"AnswerInteractionCAS", colInteractions, func(ctx context.Context, s *Store, id, mark string) error {
		_, err := s.AnswerInteractionCAS(ctx, id, mark, map[string]any{"q": mark})
		return err
	}},
}

// runScopedCreators are the writers of runScopedWriters that create a
// record, one per run_id-keyed collection.
var runScopedCreators = runScopedWriters[:5]

// writeRunScopedDomains writes, under ctx, the record mark names for run id
// in every run_id-keyed domain.
func writeRunScopedDomains(t *testing.T, s *Store, ctx context.Context, id, mark string) {
	t.Helper()
	for _, w := range runScopedCreators {
		if err := w.write(ctx, s, id, mark); err != nil {
			t.Fatalf("%s %s under %s: %v", w.name, mark, id, err)
		}
	}
}

// foreignOrphanWriters are the contexts of an unbound writer whose rows the
// test tenant ("format-tenant") does not own: another tenant, and a context
// with no tenant (store.WithoutTenantFilter), whose rows carry no tenant_id.
var foreignOrphanWriters = []struct {
	name string
	ctx  func(*testing.T) context.Context
}{
	{"other-tenant", func(t *testing.T) context.Context { return store.WithIdentity(t.Context(), "other-tenant", "tester") }},
	{"tenantless", func(t *testing.T) context.Context { return store.WithoutTenantFilter(t.Context()) }},
}

// foreignOrphanRow writes, unbound under oc, the record "orphan" in w's domain
// of run id, which no run holds: the orphan path of withValueRecordWrite. It
// holds the fixture to one row of the ID, none of it under the tenant of ctx,
// and returns the rows of the ID it left.
func foreignOrphanRow(t *testing.T, s *Store, ctx, oc context.Context, id string, w runScopedWriter) []string {
	t.Helper()
	if err := w.write(oc, s, id, "orphan"); err != nil {
		t.Fatalf("fixture: the unbound %s on an ID no run holds: %v", w.name, err)
	}
	rows := runScopedRows(t, s, ctx, id)
	if want := []string{w.collection + "=1"}; !slices.Equal(rows, want) {
		t.Fatalf("fixture: the orphan write left rows %v, want %v", rows, want)
	}
	own, err := s.db.Collection(w.collection).CountDocuments(ctx, withTenantFilter(ctx, bson.M{"run_id": id}))
	if err != nil || own != 0 {
		t.Fatalf("fixture: the test tenant holds %d of the orphan rows, err %v, want none", own, err)
	}
	return rows
}

// readRunScopedDomains reads run id under ctx through every reader of a
// run_id-keyed domain, asking for the records each mark names, and names
// what they serve: "<reader>:<record>". A miss serves nothing; any other
// read error is returned.
func readRunScopedDomains(s *Store, ctx context.Context, id string, marks ...string) ([]string, error) {
	var served []string
	turn := func(reader string, tc *store.TurnCheckpoint, err error) error {
		if errors.Is(err, store.ErrTurnNotFound) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("%s: %w", reader, err)
		}
		served = append(served, reader+":"+tc.NodeID)
		return nil
	}
	for _, m := range marks {
		list, err := s.ListTurns(ctx, id, m, 0)
		if err != nil {
			return served, fmt.Errorf("ListTurns: %w", err)
		}
		for _, tc := range list {
			served = append(served, "ListTurns:"+tc.NodeID)
		}
		tc, err := s.LoadTurn(ctx, id, m, 0, 0)
		if err = turn("LoadTurn", tc, err); err != nil {
			return served, err
		}
		tc, err = s.LatestTurn(ctx, id, m)
		if err = turn("LatestTurn", tc, err); err != nil {
			return served, err
		}
		tc, err = s.LoadTurnAtIndex(ctx, id, m, 0)
		if err = turn("LoadTurnAtIndex", tc, err); err != nil {
			return served, err
		}
		messages, err := s.LoadTurnMessages(ctx, id, m, 0, 0)
		switch {
		case errors.Is(err, store.ErrTurnNotFound):
		case err != nil:
			return served, fmt.Errorf("LoadTurnMessages: %w", err)
		default:
			served = append(served, "LoadTurnMessages:"+m+"="+string(messages))
		}
		in, err := s.LoadInteraction(ctx, id, m)
		switch {
		case errors.Is(err, mongo.ErrNoDocuments):
		case err != nil:
			return served, fmt.Errorf("LoadInteraction: %w", err)
		default:
			served = append(served, "LoadInteraction:"+fmt.Sprint(in.Questions["q"]))
		}
	}
	tags, err := s.GetRunTags(ctx, id)
	if err != nil {
		return served, fmt.Errorf("GetRunTags: %w", err)
	}
	for _, tag := range tags {
		served = append(served, "GetRunTags:"+tag)
	}
	meta, err := s.LoadRunGitMeta(ctx, id)
	if err != nil {
		return served, fmt.Errorf("LoadRunGitMeta: %w", err)
	}
	if meta != nil {
		served = append(served, "LoadRunGitMeta:"+meta.BaseCommit)
	}
	decisions, err := s.ListRouteDecisions(ctx, id)
	if err != nil {
		return served, fmt.Errorf("ListRouteDecisions: %w", err)
	}
	for _, d := range decisions {
		served = append(served, "ListRouteDecisions:"+d.Decision)
	}
	interactions, err := s.ListInteractions(ctx, id)
	if err != nil {
		return served, fmt.Errorf("ListInteractions: %w", err)
	}
	for _, i := range interactions {
		served = append(served, "ListInteractions:"+i)
	}
	return served, nil
}

// runScopedRows counts, every tenant included, the rows of run id in each
// run_id-keyed collection that holds any: "run_turns=1".
func runScopedRows(t *testing.T, s *Store, ctx context.Context, id string) []string {
	t.Helper()
	var rows []string
	for _, c := range []*mongo.Collection{s.runTurns, s.runTags, s.runGitMeta, s.routeDecisions, s.interactions} {
		n, err := c.CountDocuments(ctx, bson.M{"run_id": id})
		if err != nil {
			t.Fatalf("count %s: %v", c.Name(), err)
		}
		if n != 0 {
			rows = append(rows, fmt.Sprintf("%s=%d", c.Name(), n))
		}
	}
	return rows
}

// requireRunScopedRecords holds the reads of run id under ctx to every
// record mark names: the readers see what writeRunScopedDomains wrote, so an
// empty answer elsewhere is a purge, not a blind reader.
func requireRunScopedRecords(t *testing.T, s *Store, ctx context.Context, id, mark string) {
	t.Helper()
	served, err := readRunScopedDomains(s, ctx, id, mark)
	want := []string{"ListTurns:" + mark, "LoadTurn:" + mark, "LatestTurn:" + mark, "LoadTurnAtIndex:" + mark, `LoadTurnMessages:` + mark + `=[{"role":"user"}]`, "LoadInteraction:" + mark, "GetRunTags:" + mark, "LoadRunGitMeta:" + mark, "ListRouteDecisions:" + mark, "ListInteractions:" + mark}
	if err != nil || !slices.Equal(served, want) {
		t.Fatalf("fixture: the reads of %s served %v, err %v, want %v", id, served, err, want)
	}
}

// runScopedSuccessorPurge writes predecessor A's records, as mark "A", in
// every run_id-keyed domain of a run of protocol p and format f, deletes A,
// prunes its tombstone and births successor B under the same run ID and
// tenant. B's bound reads serve none of A's records, and no collection
// holds a row of the run ID: DeleteRun purges these domains by run_id in the
// transaction that completes the deletion, before the prune frees the ID.
func runScopedSuccessorPurge(t *testing.T, p store.RunDataProtocol, f store.ValueFormat, s *Store, ctx context.Context) {
	t.Helper()
	a, ca := streamSelectionTestCreate(t, s, ctx, f, p)
	writeRunScopedDomains(t, s, ca, a.ID, "A")
	requireRunScopedRecords(t, s, ca, a.ID, "A")
	if err := s.DeleteRun(ca, a.ID); err != nil {
		t.Fatal(err)
	}
	if rows := runScopedRows(t, s, ctx, a.ID); len(rows) != 0 {
		t.Errorf("A's completed deletion left rows of the run ID: %v", rows)
	}
	if n, err := s.PruneDeletionMarkers(ctx, time.Now().Add(time.Hour)); err != nil || n != 1 {
		t.Fatalf("prune %d %v", n, err)
	}
	b, cb := streamSelectionTestCreate(t, s, ctx, f, p)
	if b.BirthID == a.BirthID {
		t.Fatal("the successor reused the birth ID")
	}
	if served, err := readRunScopedDomains(s, cb, b.ID, "A"); err != nil || len(served) != 0 {
		t.Errorf("the successor's bound reads served A's records %v, err %v, want none", served, err)
	}
	if rows := runScopedRows(t, s, ctx, b.ID); len(rows) != 0 {
		t.Errorf("the successor's run ID holds rows of A: %v", rows)
	}
}

// runScopedLateWriter drives every writer of a run_id-keyed domain under
// the binding of predecessor A, of protocol p and format f, at each step of
// A's replacement: once A's deletion completed (tombstone kept), once the
// prune reaped the tombstone, and once successor B is born under the same
// run ID and tenant. Each write is refused by the run header read every
// writer crosses (readRunFormatParentShown), with the error of its step —
// store.ErrRunDeleted, then reaped (what a bound read of an absent run
// answers, store.CheckMissingRunDataParent), then
// store.ErrRunDataIdentityChanged (store.CheckRunDataBinding) — and no
// collection ever holds a row of the run ID, so B's bound reads serve none
// of the late records.
func runScopedLateWriter(t *testing.T, p store.RunDataProtocol, f store.ValueFormat, s *Store, ctx context.Context, reaped error) {
	t.Helper()
	a, ca := streamSelectionTestCreate(t, s, ctx, f, p)
	if err := s.DeleteRun(ca, a.ID); err != nil {
		t.Fatal(err)
	}
	late := func(step string, want error) {
		t.Helper()
		for _, w := range runScopedWriters {
			if err := w.write(ca, s, a.ID, "late"); !errors.Is(err, want) {
				t.Errorf("%s: %s bound to A = %v, want %v", step, w.name, err, want)
			}
		}
		if rows := runScopedRows(t, s, ctx, a.ID); len(rows) != 0 {
			t.Errorf("%s: the late writes bound to A left rows of the run ID: %v", step, rows)
		}
	}
	late("A deleted", store.ErrRunDeleted)
	if n, err := s.PruneDeletionMarkers(ctx, time.Now().Add(time.Hour)); err != nil || n != 1 {
		t.Fatalf("prune %d %v", n, err)
	}
	late("A reaped", reaped)
	b, cb := streamSelectionTestCreate(t, s, ctx, f, p)
	if b.BirthID == a.BirthID {
		t.Fatal("the successor reused the birth ID")
	}
	late("B born", store.ErrRunDataIdentityChanged)
	if served, err := readRunScopedDomains(s, cb, b.ID, "late"); err != nil || len(served) != 0 {
		t.Errorf("the successor's bound reads served the late records %v, err %v, want none", served, err)
	}
}

// TestRunScopedDomainsPurgedBeforeASuccessorProtocolZero is the protocol-0
// row of runScopedSuccessorPurge, for both value formats.
func TestRunScopedDomainsPurgedBeforeASuccessorProtocolZero(t *testing.T) {
	t.Parallel()
	for _, f := range []store.ValueFormat{store.LegacyValueFormat, store.ExactValueFormat} {
		t.Run(fmt.Sprintf("f%d", f), func(t *testing.T) {
			t.Parallel()
			s, ctx := valueFormatMongo(t, true)
			runScopedSuccessorPurge(t, store.HistoricalRunData, f, s, ctx)
		})
	}
}

// TestRunScopedLateWriterRefusedProtocolZero is the protocol-0 row of
// runScopedLateWriter, for both value formats. Once A is reaped, the absent
// run is compared with a protocol-0 binding of birth A: another birth,
// store.ErrRunDataIdentityChanged.
func TestRunScopedLateWriterRefusedProtocolZero(t *testing.T) {
	t.Parallel()
	for _, f := range []store.ValueFormat{store.LegacyValueFormat, store.ExactValueFormat} {
		t.Run(fmt.Sprintf("f%d", f), func(t *testing.T) {
			t.Parallel()
			s, ctx := valueFormatMongo(t, true)
			runScopedLateWriter(t, store.HistoricalRunData, f, s, ctx, store.ErrRunDataIdentityChanged)
		})
	}
}

// TestProtocolZeroBirthAdmitsOrphanRunScopedRows: an unbound writer of an ID
// no run holds writes its record in one run_id-keyed domain (the orphan path
// of withValueRecordWrite), and a protocol-0 birth under that ID and tenant is
// admitted over it, as before: refusePreexistingPayload refuses those rows
// for a protocol-1 birth only. An exact birth refuses a preexisting
// interactions row, as it always has. The orphan row stays where it was.
func TestProtocolZeroBirthAdmitsOrphanRunScopedRows(t *testing.T) {
	t.Parallel()
	for _, f := range []store.ValueFormat{store.LegacyValueFormat, store.ExactValueFormat} {
		for _, w := range runScopedCreators {
			t.Run(fmt.Sprintf("f%d/%s", f, w.collection), func(t *testing.T) {
				t.Parallel()
				s, ctx := valueFormatMongo(t, true)
				const id = "orphaned"
				if err := w.write(ctx, s, id, "orphan"); err != nil {
					t.Fatalf("fixture: the unbound %s on an ID no run holds: %v", w.name, err)
				}
				rows := runScopedRows(t, s, ctx, id)
				if want := []string{w.collection + "=1"}; !slices.Equal(rows, want) {
					t.Fatalf("fixture: the orphan write left rows %v, want %v", rows, want)
				}
				b, err := s.CreateRunWithValueFormat(ctx, store.RunCreateSpec{ID: id, WorkflowName: "wf", Format: f})
				if f == store.ExactValueFormat && w.collection == colInteractions {
					if !errors.Is(err, store.ErrInvalidValueFormat) {
						t.Fatalf("the exact birth over a preexisting interactions row = %v, want store.ErrInvalidValueFormat", err)
					}
					return
				}
				if err != nil {
					t.Fatalf("the protocol-0 birth over the orphan %s row was refused: %v", w.collection, err)
				}
				if b.DataProtocol != store.HistoricalRunData {
					t.Fatalf("fixture: born with data protocol %d", b.DataProtocol)
				}
				if after := runScopedRows(t, s, ctx, id); !slices.Equal(after, rows) {
					t.Errorf("the birth changed the orphan rows from %v to %v", rows, after)
				}
			})
		}
	}
}

// TestProtocolZeroBirthAdmitsForeignRunScopedRows: rows an unbound writer left
// under the run ID in one run_id-keyed domain, under another tenant or under
// no tenant (foreignOrphanWriters), do not refuse a protocol-0 birth by the
// test tenant, as before: refusePreexistingPayload counts them for a
// protocol-1 birth only, and the exact-format count of interactions keeps its
// tenant filter under data protocol 0. The foreign row stays.
func TestProtocolZeroBirthAdmitsForeignRunScopedRows(t *testing.T) {
	t.Parallel()
	for _, origin := range foreignOrphanWriters {
		for _, f := range []store.ValueFormat{store.LegacyValueFormat, store.ExactValueFormat} {
			for _, w := range runScopedCreators {
				t.Run(fmt.Sprintf("%s/f%d/%s", origin.name, f, w.collection), func(t *testing.T) {
					t.Parallel()
					s, ctx := valueFormatMongo(t, true)
					const id = "orphaned"
					rows := foreignOrphanRow(t, s, ctx, origin.ctx(t), id, w)
					b, err := s.CreateRunWithValueFormat(ctx, store.RunCreateSpec{ID: id, WorkflowName: "wf", Format: f})
					if err != nil {
						t.Fatalf("the protocol-0 birth beside the %s %s row was refused: %v", origin.name, w.collection, err)
					}
					if b.DataProtocol != store.HistoricalRunData {
						t.Fatalf("fixture: born with data protocol %d", b.DataProtocol)
					}
					if after := runScopedRows(t, s, ctx, id); !slices.Equal(after, rows) {
						t.Errorf("the birth changed the foreign rows from %v to %v", rows, after)
					}
				})
			}
		}
	}
}
