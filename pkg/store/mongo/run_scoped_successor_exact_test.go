//go:build iterion_exact

package mongo

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/blob"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/readpref"
)

// The protocol-1 rows of the run_id-keyed domains (turns, tags, git
// metadata, route decisions, interactions), which only the iterion_exact
// build stores. The protocol-0 rows and the shared scenarios live in
// run_scoped_successor_test.go.

// refusingArtifactBlob is a birthArtifactBlob that, armed, refuses one
// artifact sweep: the delete that meets the refusal stops after its
// tombstone transaction.
type refusingArtifactBlob struct {
	*birthArtifactBlob
	refusing atomic.Bool
}

func (b *refusingArtifactBlob) ArtifactsForScope(scope store.IncarnationDataScope) (blob.ArtifactObjects, error) {
	objects, err := b.birthArtifactBlob.ArtifactsForScope(scope)
	if err != nil {
		return nil, err
	}
	return refusingArtifacts{objects, b}, nil
}

// refusingArtifacts is one scope's artifact space of a refusingArtifactBlob.
type refusingArtifacts struct {
	blob.ArtifactObjects
	owner *refusingArtifactBlob
}

func (a refusingArtifacts) DeleteRunArtifacts(ctx context.Context, id string) error {
	if a.owner.refusing.CompareAndSwap(true, false) {
		return errors.New("refusingArtifactBlob: the artifact sweep was refused")
	}
	return a.ArtifactObjects.DeleteRunArtifacts(ctx, id)
}

// protocolOneRefusingMongo is protocolOneMongo whose blob can refuse one
// artifact sweep (refusingArtifactBlob).
func protocolOneRefusingMongo(t *testing.T) (*Store, context.Context, *refusingArtifactBlob) {
	t.Helper()
	s, ctx := protocolOneMongo(t)
	b := &refusingArtifactBlob{birthArtifactBlob: s.blob.(*birthArtifactBlob)}
	s.blob = b
	return s, ctx, b
}

// bindProtocolOne binds ctx to run r's protocol-1 header and format f.
func bindProtocolOne(t *testing.T, ctx context.Context, r *store.Run, f store.ValueFormat) context.Context {
	t.Helper()
	binding, err := store.CaptureRunDataBinding(store.RunDataHeader{RunID: r.ID, Format: f, Protocol: store.IncarnationRunData, BirthID: r.BirthID})
	if err != nil {
		t.Fatal(err)
	}
	bound, err := store.WithRunDataBinding(ctx, binding)
	if err != nil {
		t.Fatal(err)
	}
	bound, err = store.WithRunValueFormat(bound, store.RunValueFormat{RunID: r.ID, Format: f})
	if err != nil {
		t.Fatal(err)
	}
	return bound
}

// TestRunScopedDomainsPurgedBeforeASuccessorProtocolOne is the protocol-1
// row of runScopedSuccessorPurge, for both value formats: these domains hold
// no data namespace, so the purge keeps A's records from B.
func TestRunScopedDomainsPurgedBeforeASuccessorProtocolOne(t *testing.T) {
	for _, f := range []store.ValueFormat{store.LegacyValueFormat, store.ExactValueFormat} {
		t.Run(fmt.Sprintf("f%d", f), func(t *testing.T) {
			s, ctx := protocolOneMongo(t)
			runScopedSuccessorPurge(t, store.IncarnationRunData, f, s, ctx)
		})
	}
}

// TestRunScopedLateWriterRefusedProtocolOne is the protocol-1 row of
// runScopedLateWriter, for both value formats. Once A is reaped, a protocol-1
// binding of an absent run answers store.ErrRunNotFound.
func TestRunScopedLateWriterRefusedProtocolOne(t *testing.T) {
	for _, f := range []store.ValueFormat{store.LegacyValueFormat, store.ExactValueFormat} {
		t.Run(fmt.Sprintf("f%d", f), func(t *testing.T) {
			s, ctx := protocolOneMongo(t)
			runScopedLateWriter(t, store.IncarnationRunData, f, s, ctx, store.ErrRunNotFound)
		})
	}
}

// TestRunScopedSuccessorWaitsForItsPredecessorsCleanup stops the deletion of
// protocol-1 birth A after its tombstone transaction: A's records in the
// run_id-keyed domains outlive the tombstone until the cleanup completes.
// The prune keeps a tombstone whose cleanup is pending, so the ID stays held
// and successor B's birth is refused. Once a decided delete completes the
// cleanup, the prune reaps the tombstone and B, born, serves none of A's
// records.
func TestRunScopedSuccessorWaitsForItsPredecessorsCleanup(t *testing.T) {
	for _, f := range []store.ValueFormat{store.LegacyValueFormat, store.ExactValueFormat} {
		t.Run(fmt.Sprintf("f%d", f), func(t *testing.T) {
			s, ctx, objects := protocolOneRefusingMongo(t)
			a, ca := streamSelectionTestCreate(t, s, ctx, f, store.IncarnationRunData)
			writeRunScopedDomains(t, s, ca, a.ID, "A")
			objects.refusing.Store(true)
			if err := s.DeleteRun(ca, a.ID); err == nil {
				t.Fatal("fixture: the delete meant to stop after its tombstone completed")
			}
			if rows := runScopedRows(t, s, ctx, a.ID); len(rows) != 5 {
				t.Fatalf("fixture: the stopped deletion left rows %v, want A's row in each of the 5 domains", rows)
			}
			if n, err := s.PruneDeletionMarkers(ctx, time.Now().Add(time.Hour)); err != nil || n != 0 {
				t.Errorf("the prune reaped %d tombstones while A's cleanup is pending, err %v, want 0", n, err)
			}
			if b, err := s.CreateRunWithValueFormat(ctx, store.RunCreateSpec{ID: a.ID, WorkflowName: "wf", Format: f, DataProtocol: store.IncarnationRunData}); err == nil {
				t.Errorf("successor %s born while A's cleanup is pending", b.BirthID)
				bound := bindProtocolOne(t, ctx, b, f)
				served, err := readRunScopedDomains(s, bound, b.ID, "A")
				t.Fatalf("the successor born over A's pending cleanup serves A's records %v, err %v", served, err)
			}
			if finished, err := s.DeleteDecidedRun(ctx, a.ID); err != nil || !finished {
				t.Fatalf("the decided delete of A = %v, %v, want it finished", finished, err)
			}
			if rows := runScopedRows(t, s, ctx, a.ID); len(rows) != 0 {
				t.Errorf("A's completed cleanup left rows %v", rows)
			}
			if n, err := s.PruneDeletionMarkers(ctx, time.Now().Add(time.Hour)); err != nil || n != 1 {
				t.Fatalf("prune %d %v", n, err)
			}
			b, cb := streamSelectionTestCreate(t, s, ctx, f, store.IncarnationRunData)
			if served, err := readRunScopedDomains(s, cb, b.ID, "A"); err != nil || len(served) != 0 {
				t.Errorf("the successor's bound reads served A's records %v, err %v, want none", served, err)
			}
		})
	}
}

// orphanHistories are the two histories of a run ID that no run holds when
// its unbound writer writes: none ever held it ("fresh"), or protocol-1 birth
// A held it until its deletion completed and the prune reaped its tombstone
// ("successor"), the window in which a late unbound writer of A lands.
var orphanHistories = []string{"fresh", "successor"}

// orphanRunScopedRow writes, unbound, the record "orphan" in w's domain of
// run ID "selected", which no run holds, after the history names: the orphan
// path of withValueRecordWrite. It returns the rows of the ID it left.
func orphanRunScopedRow(t *testing.T, s *Store, ctx context.Context, history string, f store.ValueFormat, w runScopedWriter) []string {
	t.Helper()
	const id = "selected"
	if history == "successor" {
		a, ca := streamSelectionTestCreate(t, s, ctx, f, store.IncarnationRunData)
		if err := s.DeleteRun(ca, a.ID); err != nil {
			t.Fatal(err)
		}
		if n, err := s.PruneDeletionMarkers(ctx, time.Now().Add(time.Hour)); err != nil || n != 1 {
			t.Fatalf("prune %d %v", n, err)
		}
	}
	if err := w.write(ctx, s, id, "orphan"); err != nil {
		t.Fatalf("fixture: the unbound %s on an ID no run holds: %v", w.name, err)
	}
	rows := runScopedRows(t, s, ctx, id)
	if want := []string{w.collection + "=1"}; !slices.Equal(rows, want) {
		t.Fatalf("fixture: the orphan write left rows %v, want %v", rows, want)
	}
	return rows
}

// describeOrphanLeak names what protocol-1 birth b, admitted over the orphan
// row of w's domain, serves of it or meets: its bound reads under its tenant
// and under store.WithoutTenantFilter, and its own write of the same record;
// for a route decision, the claim of the episode the orphan holds, and the
// routing sweep (ListRoutableRuns) once b is finished with a routing policy,
// which a settled orphan keeps from listing b.
func describeOrphanLeak(t *testing.T, s *Store, ctx context.Context, b *store.Run, f store.ValueFormat, w runScopedWriter) string {
	t.Helper()
	bound := bindProtocolOne(t, ctx, b, f)
	served, err := readRunScopedDomains(s, bound, b.ID, "orphan")
	leak := fmt.Sprintf("its bound reads serve %v, err %v", served, err)
	served, err = readRunScopedDomains(s, bindProtocolOne(t, store.WithoutTenantFilter(t.Context()), b, f), b.ID, "orphan")
	leak += fmt.Sprintf("; under store.WithoutTenantFilter %v, err %v", served, err)
	if w.collection != colRouteDecisions {
		return leak + fmt.Sprintf("; its own %s of the same record: %v", w.name, w.write(bound, s, b.ID, "orphan"))
	}
	claimed, existing, err := s.ClaimRouteDecision(bound, store.RouteDecision{RunID: b.ID, Decision: "B"}, time.Time{})
	leak += fmt.Sprintf("; its claim of outcome 0: claimed %v, err %v, settled by %+v", claimed, err, existing)
	finished := bson.M{"status": store.RunStatusFinished, "routing_policy": store.RoutingPolicy{Version: 1, SuccessWhen: "true"}, "updated_at": time.Now().UTC()}
	if _, err := s.runs.UpdateOne(ctx, bson.M{"_id": b.ID}, bson.M{"$set": finished}); err != nil {
		return leak + fmt.Sprintf("; finishing it for the routing sweep: %v", err)
	}
	listed, err := s.ListRoutableRuns(store.WithoutTenantFilter(t.Context()), time.Now().Add(-time.Hour), 0)
	return leak + fmt.Sprintf("; finished with a routing policy, the routing sweep lists %v, err %v", listed, err)
}

// requireOrphanRefusal holds err, the protocol-1 birth of run ID "selected"
// over the orphan row of w's domain under its own tenant, to the typed
// refusal naming the run, the collection and its row, and the store to the
// state before the birth (requireBirthRefused).
func requireOrphanRefusal(t *testing.T, s *Store, ctx context.Context, b *store.Run, err error, f store.ValueFormat, w runScopedWriter, rows []string) {
	t.Helper()
	requireBirthRefused(t, s, ctx, b, err, f, w, rows, fmt.Sprintf("run selected: preexisting %s payload, 1 rows", w.collection))
}

// foreignRefusal is the text of the refusal of a protocol-1 birth of run ID
// "selected" over rows another tenant, or no tenant, holds: the run alone.
const foreignRefusal = "run selected: preexisting rows another tenant, or no tenant, holds"

// requireBirthRefused holds err, the protocol-1 birth of run ID "selected"
// over the orphan row of w's domain, to store.ErrInvalidValueFormat naming
// want, and the store to the state before the birth: no run holds the ID, so
// no birth serves the row, and the row stays.
func requireBirthRefused(t *testing.T, s *Store, ctx context.Context, b *store.Run, err error, f store.ValueFormat, w runScopedWriter, rows []string, want string) {
	t.Helper()
	const id = "selected"
	if err == nil {
		t.Fatalf("protocol-1 birth %s admitted over the orphan %s row: %s", b.BirthID, w.collection, describeOrphanLeak(t, s, ctx, b, f, w))
	}
	if !errors.Is(err, store.ErrInvalidValueFormat) || !strings.Contains(err.Error(), want) {
		t.Errorf("the protocol-1 birth over the orphan %s row = %v, want store.ErrInvalidValueFormat naming %q", w.collection, err, want)
	}
	if _, err := s.LoadRun(ctx, id); !errors.Is(err, store.ErrRunNotFound) {
		t.Errorf("after the refusal LoadRun(%s) = %v, want store.ErrRunNotFound", id, err)
	}
	if after := runScopedRows(t, s, ctx, id); !slices.Equal(after, rows) {
		t.Errorf("the refusal changed the orphan rows from %v to %v", rows, after)
	}
}

// lockedLog is a store log a test reads while the store may write it.
type lockedLog struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (l *lockedLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *lockedLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

// TestProtocolOneBirthRefusesOrphanRunScopedRows: an unbound writer of an ID
// no run holds — never held, or freed by the prune of protocol-1 birth A —
// writes its record in one run_id-keyed domain. A protocol-1 birth under that
// ID and tenant, of either format, is refused with store.ErrInvalidValueFormat
// naming the run, the collection and its row (refusePreexistingPayload): its
// bound reads key these domains by run_id alone and would serve the row as
// its own. One row per collection; an exact birth refuses an interactions
// row through the exact-format clause as well.
func TestProtocolOneBirthRefusesOrphanRunScopedRows(t *testing.T) {
	for _, history := range orphanHistories {
		for _, f := range []store.ValueFormat{store.LegacyValueFormat, store.ExactValueFormat} {
			for _, w := range runScopedCreators {
				t.Run(fmt.Sprintf("%s/f%d/%s", history, f, w.collection), func(t *testing.T) {
					s, ctx := protocolOneMongo(t)
					rows := orphanRunScopedRow(t, s, ctx, history, f, w)
					b, err := s.CreateRunWithValueFormat(ctx, store.RunCreateSpec{ID: "selected", WorkflowName: "wf", Format: f, DataProtocol: store.IncarnationRunData})
					requireOrphanRefusal(t, s, ctx, b, err, f, w, rows)
				})
			}
		}
	}
}

// settledRouteDecision claims outcome 0 of run id and finishes it as
// succeeded: a settled decision, the row the routing sweep's anti-join
// (ListRoutableRuns) reads.
var settledRouteDecision = runScopedWriter{"SettledRouteDecision", colRouteDecisions, func(ctx context.Context, s *Store, id, mark string) error {
	claimed, existing, err := s.ClaimRouteDecision(ctx, store.RouteDecision{RunID: id, Decision: mark}, time.Time{})
	if err == nil && !claimed {
		return fmt.Errorf("the claim met the decision %+v", existing)
	}
	if err != nil {
		return err
	}
	return s.FinishRouteDecision(ctx, id, 0, store.RouteDecisionSucceeded, "")
}}

// TestProtocolOneBirthRefusesForeignRunScopedRows: an unbound writer of an ID
// no run holds, under another tenant or under no tenant
// (foreignOrphanWriters), writes its record in one run_id-keyed domain. A
// protocol-1 birth under that ID by the test tenant, of either format, is
// refused (requireBirthRefused): these collections' unique keys ignore the
// tenant, so the birth's own write of the same key would meet the row, and
// its bound reads under store.WithoutTenantFilter would serve it. The
// settled route decision is what the routing sweep's anti-join reads by
// run_id alone. The refusal names the run alone (foreignRefusal), never the
// collection or the count of rows the test tenant does not own; those go to
// the store's log.
func TestProtocolOneBirthRefusesForeignRunScopedRows(t *testing.T) {
	writers := append(slices.Clone(runScopedCreators), settledRouteDecision)
	for _, origin := range foreignOrphanWriters {
		for _, f := range []store.ValueFormat{store.LegacyValueFormat, store.ExactValueFormat} {
			for _, w := range writers {
				t.Run(fmt.Sprintf("%s/f%d/%s", origin.name, f, w.name), func(t *testing.T) {
					s, ctx := protocolOneMongo(t)
					logs := &lockedLog{}
					s.logger = iterlog.New(iterlog.LevelInfo, logs)
					const id = "selected"
					rows := foreignOrphanRow(t, s, ctx, origin.ctx(t), id, w)
					b, err := s.CreateRunWithValueFormat(ctx, store.RunCreateSpec{ID: id, WorkflowName: "wf", Format: f, DataProtocol: store.IncarnationRunData})
					requireBirthRefused(t, s, ctx, b, err, f, w, rows, foreignRefusal)
					if err != nil && (strings.Contains(err.Error(), w.collection) || strings.Contains(err.Error(), "payload")) {
						t.Errorf("the refusal over rows the test tenant does not own = %v, names their collection or count", err)
					}
					if want := fmt.Sprintf("birth of run %s refused: preexisting %s payload, 1 rows, 1 of them outside the birth's tenant", id, w.collection); !strings.Contains(logs.String(), want) {
						t.Errorf("the store's log = %q, want a line naming %q", logs.String(), want)
					}
				})
			}
		}
	}
}

// TestProtocolOneBirthRefusesTheRouterWatermarkRunID: the router's watermark
// (EnsureRouterWatermark) is a run_route_decisions row with no tenant under
// run ID routerWatermarkRunID, and it writes no key in runs. A protocol-1
// birth of that ID, of either format, is refused as reserved whenever the
// watermark commits: before the birth, inside the birth's snapshot (where no
// write conflict would make the birth's transaction retry), or after it.
// Admitted, the born run's claim of outcome 0 would meet the watermark's
// (run_id, outcome_seq) key.
func TestProtocolOneBirthRefusesTheRouterWatermarkRunID(t *testing.T) {
	const id = "__router_watermark__"
	ensure := func(t *testing.T, s *Store) error {
		_, err := s.EnsureRouterWatermark(store.WithoutTenantFilter(t.Context()))
		return err
	}
	births := []struct {
		order string
		birth func(t *testing.T, s *Store, ctx context.Context, f store.ValueFormat) (string, error)
	}{
		{"before", func(t *testing.T, s *Store, ctx context.Context, f store.ValueFormat) (string, error) {
			if err := ensure(t, s); err != nil {
				t.Fatal(err)
			}
			b, err := s.CreateRunWithValueFormat(ctx, store.RunCreateSpec{ID: id, WorkflowName: "wf", Format: f, DataProtocol: store.IncarnationRunData})
			if b == nil {
				return "", err
			}
			return b.BirthID, err
		}},
		{"inside", func(t *testing.T, s *Store, ctx context.Context, f store.ValueFormat) (string, error) {
			birthID, _, _, err := raceProtocolOneBirth(t, s, ctx, id, f, func() error { return ensure(t, s) })
			return birthID, err
		}},
		{"after", func(t *testing.T, s *Store, ctx context.Context, f store.ValueFormat) (string, error) {
			b, err := s.CreateRunWithValueFormat(ctx, store.RunCreateSpec{ID: id, WorkflowName: "wf", Format: f, DataProtocol: store.IncarnationRunData})
			if werr := ensure(t, s); werr != nil {
				t.Fatal(werr)
			}
			if b == nil {
				return "", err
			}
			return b.BirthID, err
		}},
	}
	for _, o := range births {
		for _, f := range []store.ValueFormat{store.LegacyValueFormat, store.ExactValueFormat} {
			t.Run(fmt.Sprintf("%s/f%d", o.order, f), func(t *testing.T) {
				s, ctx := protocolOneMongo(t)
				birthID, err := o.birth(t, s, ctx, f)
				if err == nil {
					b := &store.Run{ID: id, BirthID: birthID}
					claimed, existing, cerr := s.ClaimRouteDecision(bindProtocolOne(t, ctx, b, f), store.RouteDecision{RunID: id, Decision: "B"}, time.Time{})
					t.Fatalf("protocol-1 birth %s of the watermark's run ID admitted with the watermark committed %s it; its claim of outcome 0: claimed %v, err %v, settled by %+v", birthID, o.order, claimed, cerr, existing)
				}
				want := fmt.Sprintf("run %s: reserved for the router watermark", id)
				if !errors.Is(err, store.ErrInvalidValueFormat) || !strings.Contains(err.Error(), want) {
					t.Errorf("the protocol-1 birth of the watermark's run ID = %v, want store.ErrInvalidValueFormat naming %q", err, want)
				}
				if _, err := s.LoadRun(store.WithoutTenantFilter(t.Context()), id); !errors.Is(err, store.ErrRunNotFound) {
					t.Errorf("after the refusal LoadRun(%s) = %v, want store.ErrRunNotFound", id, err)
				}
			})
		}
	}
}

// raceProtocolOneBirth runs the protocol-1 birth of run id, of format f, in a
// launch guard's transaction (store.WithLaunchTransaction) whose snapshot a
// read fixes before between commits, on the first attempt only. It returns
// the birth's ID, the transaction's attempts, the first attempt's insert
// error and the transaction's.
func raceProtocolOneBirth(t *testing.T, s *Store, ctx context.Context, id string, f store.ValueFormat, between func() error) (string, int, error, error) {
	t.Helper()
	p, err := store.FreezeRunCreateSpec(ctx, store.RunCreateSpec{ID: id, WorkflowName: "wf", Format: f, DataProtocol: store.IncarnationRunData}, store.Run{ID: id, WorkflowName: "wf"})
	if err != nil {
		t.Fatal(err)
	}
	birth, err := s.SealRunLaunch(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	session, err := s.client.StartSession()
	if err != nil {
		t.Fatal(err)
	}
	defer session.EndSession(ctx)
	attempts := 0
	var first error
	_, err = session.WithTransaction(ctx, func(sc context.Context) (any, error) {
		attempts++
		if e := s.runs.FindOne(sc, bson.M{"_id": "snapshot"}).Err(); !errors.Is(e, mongo.ErrNoDocuments) {
			return nil, fmt.Errorf("the snapshot read: %v", e)
		}
		if attempts == 1 {
			if e := between(); e != nil {
				return nil, fmt.Errorf("fixture: the write between snapshot and insert: %v", e)
			}
		}
		e := birth.Insert(store.WithLaunchTransaction(sc))
		if attempts == 1 {
			first = e
		}
		return nil, e
	}, options.Transaction().SetReadPreference(readpref.Primary()))
	return birth.BirthID(), attempts, first, err
}

// TestProtocolOneBirthMeetsAnOrphanWriteCommittedInItsSnapshot races the
// unbound orphan writer against the birth's transaction: the birth joins a
// launch guard's transaction (store.WithLaunchTransaction) whose snapshot a
// read fixes before the orphan write commits, so the refusal's counts, read
// in that snapshot, cannot see the orphan row. The orphan path wrote the run
// ID's key in runs (withValueRecordWrite inserts and deletes it), so the
// birth's insert meets a write conflict; the guard's transaction retries on a
// snapshot that holds the row, and the birth is refused.
func TestProtocolOneBirthMeetsAnOrphanWriteCommittedInItsSnapshot(t *testing.T) {
	for _, f := range []store.ValueFormat{store.LegacyValueFormat, store.ExactValueFormat} {
		for _, w := range runScopedCreators {
			t.Run(fmt.Sprintf("f%d/%s", f, w.collection), func(t *testing.T) {
				s, ctx := protocolOneMongo(t)
				const id = "selected"
				birthID, attempts, first, err := raceProtocolOneBirth(t, s, ctx, id, f, func() error { return w.write(ctx, s, id, "orphan") })
				rows := []string{w.collection + "=1"}
				if err == nil {
					b := &store.Run{ID: id, BirthID: birthID}
					t.Fatalf("protocol-1 birth %s admitted over an orphan %s row committed in its snapshot (attempts %d, first insert %v): %s", b.BirthID, w.collection, attempts, first, describeOrphanLeak(t, s, ctx, b, f, w))
				}
				if !isWriteConflict(first) || attempts != 2 {
					t.Errorf("the birth's first insert = %v in %d attempts, want a write conflict, then one retry", first, attempts)
				}
				requireOrphanRefusal(t, s, ctx, nil, err, f, w, rows)
			})
		}
	}
}
