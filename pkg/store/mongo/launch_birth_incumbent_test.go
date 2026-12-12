package mongo

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/cloudsched"
	"github.com/iterion-cloud/iterion/pkg/store"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

// TestMongoLaunchBirthOverAnIncumbentIsRefusedOnEitherPath: a launch birth
// whose run ID a run already holds is refused, and the incumbent's stored
// bytes stay as they were, whether the insert runs in the store's own
// transaction or joins the transaction of the guard cloudsched installs
// (MongoStore.WithSchedule). The refusal is the same on both paths: a run
// deleted with DeleteRun answers store.ErrRunDeleted, a live run and a second
// insert of the same sealed birth answer "already exists" wrapping
// fs.ErrExist, the filesystem twin's refusal of an occupied ID. A parked
// birth's insert is an upsert: its insert-only filter alone keeps it from
// replacing the incumbent.
func TestMongoLaunchBirthOverAnIncumbentIsRefusedOnEitherPath(t *testing.T) {
	t.Parallel()
	s, ctx := valueFormatMongo(t, false)
	if err := cloudsched.EnsureSchema(ctx, s.db); err != nil {
		t.Fatal(err)
	}
	sched := cloudsched.NewMongoStore(s.db)
	schedules := 0
	paths := []struct {
		name   string
		insert func(t *testing.T, birth store.RunLaunchBirth) error
	}{
		{"own transaction", func(_ *testing.T, birth store.RunLaunchBirth) error {
			return birth.Insert(ctx)
		}},
		{"schedule guard", func(t *testing.T, birth store.RunLaunchBirth) error {
			schedules++
			var err error
			ok, serr := sched.WithSchedule(ctx, fmt.Sprintf("schedule-%d", schedules), func(gctx context.Context) {
				err = store.PersistLaunch(gctx, birth.Insert)
			})
			if serr != nil || !ok {
				t.Fatalf("WithSchedule: ok=%v err=%v", ok, serr)
			}
			return err
		}},
	}
	seal := func(t *testing.T, id string, parked bool) store.RunLaunchBirth {
		return sealLaunchBirth(t, s, ctx, id, parked)
	}
	exists := func(id string) func(error) bool {
		return func(err error) bool {
			return errors.Is(err, fs.ErrExist) && strings.Contains(err.Error(), "run "+id+" already exists")
		}
	}
	incumbents := []struct {
		name string
		// setup leaves a run under id; with insert it may insert a birth of
		// its own on the path under test.
		setup  func(t *testing.T, id string, parked bool, insert func(store.RunLaunchBirth) error)
		refuse func(id string) func(error) bool
	}{
		{"live run", func(t *testing.T, id string, _ bool, _ func(store.RunLaunchBirth) error) {
			if _, err := s.CreateRun(ctx, id, "wf", nil); err != nil {
				t.Fatal(err)
			}
		}, exists},
		{"deleted run", func(t *testing.T, id string, _ bool, _ func(store.RunLaunchBirth) error) {
			if _, err := s.CreateRun(ctx, id, "wf", nil); err != nil {
				t.Fatal(err)
			}
			if err := s.DeleteRun(ctx, id); err != nil {
				t.Fatal(err)
			}
		}, func(string) func(error) bool {
			return func(err error) bool { return errors.Is(err, store.ErrRunDeleted) }
		}},
		{"same birth inserted", func(t *testing.T, id string, parked bool, insert func(store.RunLaunchBirth) error) {
			if err := insert(seal(t, id, parked)); err != nil {
				t.Fatal(err)
			}
		}, exists},
	}
	n := 0
	for _, path := range paths {
		for _, inc := range incumbents {
			for _, parked := range []bool{true, false} {
				name := path.name + "/" + inc.name + "/unparked"
				if parked {
					name = path.name + "/" + inc.name + "/parked"
				}
				n++
				id := fmt.Sprintf("incumbent-%d", n)
				t.Run(name, func(t *testing.T) {
					var birth store.RunLaunchBirth
					insert := func(b store.RunLaunchBirth) error { return path.insert(t, b) }
					inc.setup(t, id, parked, func(b store.RunLaunchBirth) error { birth = b; return insert(b) })
					before := rawRun(t, s, ctx, id)
					if birth == nil {
						birth = seal(t, id, parked)
					}
					err := insert(birth)
					if !inc.refuse(id)(err) {
						t.Errorf("a birth over a %s: %v, want its refusal", inc.name, err)
					}
					if after := rawRun(t, s, ctx, id); !bytes.Equal(before, after) {
						t.Errorf("a birth over a %s changed the incumbent:\nbefore %s\nafter  %s", inc.name, before, after)
					}
				})
			}
		}
	}
}

// sealLaunchBirth seals the birth of a run id of workflow "wf"; parked admits
// it under a capacity park, so its insert is the park's insert-only upsert.
func sealLaunchBirth(t *testing.T, s *Store, ctx context.Context, id string, parked bool) store.RunLaunchBirth {
	t.Helper()
	p, err := store.FreezeRunLaunch(ctx, &store.Run{ID: id, WorkflowName: "wf"})
	if err != nil {
		t.Fatal(err)
	}
	if parked {
		park := store.CapacityPark{Code: store.FailureCredSlotWait, Error: "parked: no slot", Reason: store.RetryReasonCredSlot, RetryAfter: time.Now().UTC().Add(time.Hour), Charge: true, MaxAttempts: 3}
		if err := p.Admit(ctx, store.RunLaunchAdmission{Park: &park}); err != nil {
			t.Fatal(err)
		}
	}
	birth, err := s.SealRunLaunch(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	return birth
}

// rivalHold is how long a rival transaction holds a run ID before it aborts.
// A birth that turns the write conflict into a refusal answers within
// milliseconds of meeting it; one that retries is still waiting at the end.
const rivalHold = 1500 * time.Millisecond

// TestMongoLaunchBirthRetriesThroughARivalsUncommittedInsert: a rival
// transaction that holds a launch birth's run ID with an uncommitted insert
// is no incumbent. The birth's write meets a write conflict, a transient
// failure, not a DuplicateKey: the birth keeps retrying while the rival holds
// the ID and lands once the rival aborts, whether the insert runs in the
// store's own transaction or joins the transaction of the guard cloudsched
// installs (MongoStore.WithSchedule), parked or not. A transient failure
// never answers "already exists".
func TestMongoLaunchBirthRetriesThroughARivalsUncommittedInsert(t *testing.T) {
	t.Parallel()
	s, ctx := valueFormatMongo(t, false)
	if err := cloudsched.EnsureSchema(ctx, s.db); err != nil {
		t.Fatal(err)
	}
	sched := cloudsched.NewMongoStore(s.db)
	paths := []struct {
		name   string
		insert func(schedule string, birth store.RunLaunchBirth) error
	}{
		{"own transaction", func(_ string, birth store.RunLaunchBirth) error {
			return birth.Insert(ctx)
		}},
		{"schedule guard", func(schedule string, birth store.RunLaunchBirth) error {
			var err error
			ok, serr := sched.WithSchedule(ctx, schedule, func(gctx context.Context) {
				err = store.PersistLaunch(gctx, birth.Insert)
			})
			if serr != nil || !ok {
				return fmt.Errorf("WithSchedule %s: ok=%v err=%v", schedule, ok, serr)
			}
			return err
		}},
	}
	n := 0
	for _, path := range paths {
		for _, parked := range []bool{true, false} {
			name := path.name + "/unparked"
			if parked {
				name = path.name + "/parked"
			}
			n++
			id := fmt.Sprintf("rival-held-%d", n)
			t.Run(name, func(t *testing.T) {
				birth := sealLaunchBirth(t, s, ctx, id, parked)
				session, err := s.client.StartSession()
				if err != nil {
					t.Fatal(err)
				}
				// Ending the session aborts the rival's transaction if the
				// test stops before it does.
				defer session.EndSession(context.Background())
				if err := session.StartTransaction(); err != nil {
					t.Fatal(err)
				}
				rival := mongo.NewSessionContext(ctx, session)
				if _, err := s.runs.InsertOne(rival, bson.M{"_id": id, "tenant_id": "format-tenant", "rival": true}); err != nil {
					t.Fatal(err)
				}
				done := make(chan error, 1)
				go func() { done <- path.insert(fmt.Sprintf("schedule-%s", id), birth) }()
				select {
				case err := <-done:
					t.Fatalf("the birth answered while a rival transaction held its ID uncommitted: %v, want it to retry until the rival ends", err)
				case <-time.After(rivalHold):
				}
				if err := session.AbortTransaction(context.Background()); err != nil {
					t.Fatal(err)
				}
				if err := <-done; err != nil {
					t.Fatalf("after the rival aborted: %v, want the birth", err)
				}
				if _, err := rawRun(t, s, ctx, id).LookupErr("rival"); err == nil {
					t.Fatalf("the rival's aborted insert is stored under %s", id)
				}
				if r, err := s.LoadRun(ctx, id); err != nil || r.WorkflowName != "wf" {
					t.Fatalf("LoadRun %s after the rival aborted: %+v, %v, want the birth", id, r, err)
				}
			})
		}
	}
}
