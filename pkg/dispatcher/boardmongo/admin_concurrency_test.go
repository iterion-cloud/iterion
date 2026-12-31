package boardmongo

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/event"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/iterion-cloud/iterion/pkg/dispatcher/native"
	"github.com/iterion-cloud/iterion/pkg/internal/mongotest"
)

// interruptedEditor uses a dedicated client. The driver's synchronous callback
// runs the other client's edit to completion before returning the first find
// result (the board snapshot), or the first insert result (a card's event).
// The writes are thus ordered without sleeps or inspecting command bodies.
func interruptedEditor(t *testing.T, winner *Store, after string, edit func() error) *Store {
	t.Helper()
	return interruptAfter(t, winner, after, 1, edit)
}

func interruptAfter(t *testing.T, winner *Store, after string, nth int, edit func() error) *Store {
	t.Helper()
	ran := false
	var editErr error
	monitor := &event.CommandMonitor{
		Succeeded: func(_ context.Context, e *event.CommandSucceededEvent) {
			if !ran && e.CommandName == after {
				nth--
				if nth != 0 {
					return
				}
				ran = true
				editErr = edit()
			}
		},
	}
	client, err := mongo.Connect(options.Client().ApplyURI(os.Getenv("ITERION_TEST_MONGO_URI")).SetMonitor(monitor))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := mongotest.TeardownCtx()
		defer cancel()
		_ = client.Disconnect(ctx)
		if !ran || editErr != nil {
			t.Errorf("intervening edit after %s ran=%v err=%v", after, ran, editErr)
		}
	})
	return New(client.Database(winner.config.Database().Name()), winner.tenant)
}

func TestMongoBoardConcurrentEdits(t *testing.T) {
	db, ctx := rva19db(t, "board_edits_")
	for _, seed := range []string{"absent", "legacy", "stored"} {
		for _, slow := range []string{"AddState", "SaveView"} {
			t.Run(seed+"/"+slow, func(t *testing.T) {
				s := New(db, seed+slow)
				switch seed {
				case "legacy":
					// Before both the version field and the inbox upgrade.
					old := native.Board{States: []native.State{{Name: "custom"}}}
					if _, err := s.config.InsertOne(ctx, bson.M{"_id": s.tenant, "board": old}); err != nil {
						t.Fatal(err)
					}
				case "stored":
					if err := s.SetBoard(native.DefaultBoard()); err != nil {
						t.Fatal(err)
					}
				}
				add := func(st *Store) error { return st.AddState(native.State{Name: "new"}) }
				save := func(st *Store) error { return st.SaveView(native.View{Name: "mine"}) }
				first, second := add, save
				if slow == "SaveView" {
					first, second = save, add
				}
				paused := interruptedEditor(t, s, "find", func() error { return second(s) })
				if err := first(paused); !errors.Is(err, native.ErrBoardConflict) {
					t.Errorf("stale %s returned %v, want explicit conflict", slow, err)
				}
				b, err := s.Board()
				if err != nil {
					t.Fatal(err)
				}
				state := b.StateByName("new") != nil
				view := len(b.Views) == 1 && b.Views[0].Name == "mine"
				if state != (slow == "SaveView") || view != (slow == "AddState") {
					t.Errorf("after stale %s: state=%v view=%v, want only the intervening edit", slow, state, view)
				}
				if seed == "legacy" && (b.StateByName("custom") == nil || b.StateByName(native.StateInbox) == nil) {
					t.Error("legacy board was not preserved and upgraded")
				}
			})
		}
	}
}

func TestMongoBoardSetBoardReplacesAndInvalidatesEdits(t *testing.T) {
	db, _ := rva19db(t, "board_set_")
	s := New(db, "t1")
	first := native.DefaultBoard()
	first.Views = []native.View{{Name: "old"}}
	if err := s.SetBoard(first); err != nil {
		t.Fatal(err)
	}
	paused := interruptedEditor(t, s, "find", func() error {
		return s.SetBoard(&native.Board{States: []native.State{{Name: native.StateInbox}, {Name: "custom"}}})
	})
	if err := paused.AddState(native.State{Name: "new"}); !errors.Is(err, native.ErrBoardConflict) {
		t.Errorf("edit racing SetBoard returned %v, want conflict", err)
	}
	b, err := s.Board()
	if err != nil {
		t.Fatal(err)
	}
	if len(b.States) != 2 || b.StateByName("custom") == nil || len(b.Views) != 0 || len(b.Fields) != 0 {
		t.Error("SetBoard did not replace the entire board")
	}
}

// A second rename can commit after the first configuration write
// but before its cards have moved. Both cannot report a clean result.
func TestMongoBoardOverlappingRenames(t *testing.T) {
	db, _ := rva19db(t, "board_renames_")
	for _, tc := range []struct {
		name, from string
		rename     func(*Store, string, string) (int, error)
	}{
		{"state", native.StateReady, (*Store).RenameState},
		{"field", "bot_args", (*Store).RenameField},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := New(db, tc.name)
			if err := s.SetBoard(native.DefaultBoard()); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Create(native.Issue{Title: "one", State: native.StateReady, Fields: map[string]any{"bot_args": "A"}}); err != nil {
				t.Fatal(err)
			}
			paused := interruptedEditor(t, s, "update", func() error {
				_, err := tc.rename(s, "middle", "last")
				return err
			})
			n, err := tc.rename(paused, tc.from, "middle")
			if !errors.Is(err, native.ErrBoardConflict) || n != 1 || !strings.Contains(err.Error(), "1 card") {
				t.Fatalf("overlapping rename reported %d cards and %v, want explicit partial conflict", n, err)
			}
		})
	}
}

// A newer card edit must survive a stale cascade, even if the cascade
// has already published its schema change.
func TestMongoBoardGuardCardSnapshot(t *testing.T) {
	db, _ := rva19db(t, "board_cards_")
	for _, kind := range []string{"state", "field"} {
		t.Run(kind, func(t *testing.T) {
			s := New(db, kind)
			board := native.DefaultBoard()
			board.Fields = append(board.Fields, native.Field{Name: "other", Type: native.FieldText})
			if err := s.SetBoard(board); err != nil {
				t.Fatal(err)
			}
			card, err := s.Create(native.Issue{Title: "one", State: native.StateReady, Fields: map[string]any{"bot_args": "A", "other": "$B"}})
			if err != nil {
				t.Fatal(err)
			}
			// Intervene after publishing the name but before migrating the card.
			paused := interruptedEditor(t, s, "update", func() error {
				if kind == "field" {
					_, err := s.RenameField("other", "changed")
					return err
				}
				_, err := s.issues.UpdateOne(t.Context(), bson.M{"_id": card.ID}, bson.M{"$set": bson.M{"issue.state": native.StateBacklog}})
				return err
			})
			var n int
			if kind == "field" {
				n, err = paused.RenameField("bot_args", "new")
			} else {
				n, err = paused.RenameState(native.StateReady, "new")
			}
			if !errors.Is(err, native.ErrBoardConflict) || n != 0 || !strings.Contains(err.Error(), "0 card") {
				t.Errorf("stale migration reported %d cards and %v", n, err)
			}
			got, err := s.Get(card.ID)
			if err != nil {
				t.Fatal(err)
			}
			if kind == "field" && got.Fields["changed"] != "$B" || kind == "state" && got.State != native.StateBacklog {
				t.Fatal("stale cascade erased a concurrent card change")
			}
		})
	}
}

// A concurrent rename can reuse the old name after publication. The first
// walk must not pick up cards belonging to the second rename, or let the
// second rename overwrite a field value that is still waiting to move.
func TestMongoBoardReuseRenameSource(t *testing.T) {
	db, _ := rva19db(t, "board_reuse_")
	for _, kind := range []string{"state", "field", "collision"} {
		t.Run(kind, func(t *testing.T) {
			s := New(db, kind)
			board := native.DefaultBoard()
			board.Fields = append(board.Fields, native.Field{Name: "other", Type: native.FieldText})
			if err := s.SetBoard(board); err != nil {
				t.Fatal(err)
			}
			fields := map[string]any{"other": "second"}
			if kind == "collision" {
				fields["bot_args"] = "first"
			}
			card, err := s.Create(native.Issue{Title: "one", State: native.StateBacklog, Fields: fields})
			if err != nil {
				t.Fatal(err)
			}
			rename, from, other := (*Store).RenameField, "bot_args", "other"
			if kind == "state" {
				rename, from, other = (*Store).RenameState, native.StateReady, native.StateBacklog
			}
			paused := interruptedEditor(t, s, "update", func() error {
				n, err := rename(s, other, from)
				if kind == "collision" {
					if !errors.Is(err, native.ErrBoardConflict) || n != 0 {
						t.Errorf("conflicting destination: %d cards, %v", n, err)
					}
					return nil
				}
				if n != 1 {
					t.Errorf("second rename migrated %d cards, want 1", n)
				}
				return err
			})
			n, err := rename(paused, from, "new")
			want := 0
			if kind == "collision" {
				want = 1
			}
			if err != nil || n != want {
				t.Errorf("first rename: %d cards, %v", n, err)
			}
			got, err := s.Get(card.ID)
			if err != nil {
				t.Fatal(err)
			}
			switch kind {
			case "state":
				if got.State != from {
					t.Error("first rename moved the second rename's card")
				}
			case "field":
				if got.Fields[from] != "second" {
					t.Error("first rename moved the second rename's value")
				}
			case "collision":
				b, err := s.Board()
				if err != nil || b.FieldByName(other) == nil || b.FieldByName(from) != nil ||
					got.Fields["new"] != "first" || got.Fields[other] != "second" {
					t.Error("colliding rename changed the schema or lost a field")
				}
			}
		})
	}
}

// A matching destination definition can still belong to a different
// field. Reuse of a source that still holds values risks losing them.
func TestMongoBoardRecycledFieldNames(t *testing.T) {
	db, _ := rva19db(t, "board_recycle_")
	for _, tc := range []string{"destination", "source", "add"} {
		t.Run(tc, func(t *testing.T) {
			s := New(db, tc)
			b := native.DefaultBoard()
			b.Fields = []native.Field{{Name: "A", Type: native.FieldText}, {Name: "C", Type: native.FieldText}}
			if err := s.SetBoard(b); err != nil {
				t.Fatal(err)
			}
			first, err := s.Create(native.Issue{Title: "one", Fields: map[string]any{"A": "first"}})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.Create(native.Issue{Title: "two", Fields: map[string]any{"C": "second"}}); err != nil {
				t.Fatal(err)
			}
			paused := interruptedEditor(t, s, "update", func() error {
				if tc == "destination" {
					if _, err := s.RenameField("B", "D"); err != nil {
						return err
					}
					_, err := s.RenameField("C", "B")
					return err
				}
				var err error
				if tc == "source" {
					_, err = s.RenameField("C", "A")
				} else {
					err = s.AddField(native.Field{Name: "A", Type: native.FieldBool})
				}
				if !errors.Is(err, native.ErrBoardConflict) {
					t.Errorf("reused a field that still holds data: %v", err)
				}
				if err == nil {
					_, err = s.DeleteField("A")
					return err
				}
				return nil
			})
			n, err := paused.RenameField("A", "B")
			if tc == "destination" {
				if !errors.Is(err, native.ErrBoardConflict) {
					t.Errorf("missed destination reuse: %d cards, %v", n, err)
				}
			} else if err != nil || n != 1 {
				t.Errorf("first rename: %d cards, %v", n, err)
			}
			got, err := s.Get(first.ID)
			if err != nil || (got.Fields["B"] != "first" && got.Fields["A"] != "first") {
				t.Error("lost the original value")
			}
		})
	}
}

// A card created on the old board after the snapshot is outside the walk.
// The editor must learn about the incomplete migration.
func TestMongoBoardCardAddedDuringEdit(t *testing.T) {
	db, _ := rva19db(t, "board_late_")
	for _, tc := range []struct {
		name string
		edit func(*Store) (int, error)
	}{
		{"RenameState", func(s *Store) (int, error) { return s.RenameState(native.StateReady, "new") }},
		{"RenameField", func(s *Store) (int, error) { return s.RenameField("$old.name", "new") }},
		{"DeleteState", func(s *Store) (int, error) { return s.DeleteState(native.StateReady, native.StateBacklog) }},
		{"DeleteField", func(s *Store) (int, error) { return s.DeleteField("$old.name") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := New(db, tc.name)
			b := native.DefaultBoard()
			b.Fields = append(b.Fields, native.Field{Name: "$old.name", Type: native.FieldText})
			if err := s.SetBoard(b); err != nil {
				t.Fatal(err)
			}
			paused := interruptAfter(t, s, "find", 2, func() error {
				_, err := s.Create(native.Issue{Title: "late", State: native.StateReady, Fields: map[string]any{"$old.name": "A"}})
				return err
			})
			n, err := tc.edit(paused)
			if n != 0 || !errors.Is(err, native.ErrBoardConflict) || !strings.Contains(err.Error(), "0 card") {
				t.Errorf("incomplete migration reported %d cards and %v", n, err)
			}
		})
	}
}

// Once a rename publishes the new name, neither a deleted card nor a
// concurrent saved view should strand the remaining cards under the old name.
func TestMongoBoardRenameIndependentChanges(t *testing.T) {
	db, ctx := rva19db(t, "board_independent_")
	for _, tc := range []struct {
		name, from string
		rename     func(*Store, string, string) (int, error)
	}{
		{"state", native.StateReady, (*Store).RenameState},
		{"field", "bot_args", (*Store).RenameField},
	} {
		for _, change := range []string{"delete", "view"} {
			t.Run(tc.name+"/"+change, func(t *testing.T) {
				s := New(db, tc.name+change)
				if err := s.SetBoard(native.DefaultBoard()); err != nil {
					t.Fatal(err)
				}
				for range 3 {
					if _, err := s.Create(native.Issue{Title: "one", State: native.StateReady, Fields: map[string]any{"bot_args": "A"}}); err != nil {
						t.Fatal(err)
					}
				}
				cards, err := s.listAll(ctx)
				if err != nil || len(cards) != 3 {
					t.Fatalf("seed: %d cards, %v", len(cards), err)
				}
				var paused *Store
				want := len(cards)
				if change == "delete" {
					want--
					paused = interruptAfter(t, s, "find", 2, func() error { return s.Delete(cards[1].ID) })
				} else {
					paused = interruptedEditor(t, s, "insert", func() error { return s.SaveView(native.View{Name: "mine"}) })
				}
				n, err := tc.rename(paused, tc.from, "new")
				if n != want || err != nil {
					t.Errorf("rename: %d cards, %v, want %d and success", n, err, want)
				}
				remaining, err := s.listAll(ctx)
				if err != nil || len(remaining) != want {
					t.Fatalf("after rename: %d cards, %v", len(remaining), err)
				}
				for _, c := range remaining {
					if tc.name == "state" && c.State != "new" || tc.name == "field" && (c.Fields["new"] != "A" || c.Fields[tc.from] != nil) {
						t.Error("rename skipped a surviving card")
					}
				}
				var renamed int
				if err := s.ScanEvents(func(e *native.Event) bool {
					if e.Type == native.EvtBoardUpdated && e.Payload["op"] == tc.name+"_rename" {
						renamed++
					}
					return true
				}); err != nil || renamed != 1 {
					t.Errorf("got %d rename events, %v", renamed, err)
				}
			})
		}
	}
}

func TestMongoBoardFinalEventFailure(t *testing.T) {
	db, ctx := rva19db(t, "board_final_event_")
	// Accept the card event, then fail the board event for this tenant.
	events := db.Collection("one_event_per_tenant")
	_, err := events.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{{Key: "tenant_id", Value: 1}}, Options: options.Index().SetUnique(true),
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, committed string
		edit            func(*Store) (int, error)
	}{
		{"ConflictAndEvent", "record the event", func(s *Store) (int, error) { return s.RenameState(native.StateReady, "new") }},
		{"CardEvent", "record the event", func(s *Store) (int, error) { return s.RenameState(native.StateReady, "new") }},
		{"RenameState", "renamed", func(s *Store) (int, error) { return s.RenameState(native.StateReady, "new") }},
		{"RenameField", "renamed", func(s *Store) (int, error) { return s.RenameField("bot_args", "new") }},
		{"DeleteState", "deleted", func(s *Store) (int, error) { return s.DeleteState(native.StateReady, native.StateBacklog) }},
		{"DeleteField", "deleted", func(s *Store) (int, error) { return s.DeleteField("bot_args") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := New(db, tc.name)
			if err := s.SetBoard(native.DefaultBoard()); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Create(native.Issue{Title: "one", State: native.StateReady, Fields: map[string]any{"bot_args": "A"}}); err != nil {
				t.Fatal(err)
			}
			if tc.name == "ConflictAndEvent" {
				winner := s
				s = interruptedEditor(t, winner, "update", func() error {
					_, err := winner.RenameState("new", "last")
					return err
				})
			}
			s.events = events
			if tc.name == "CardEvent" || tc.name == "ConflictAndEvent" {
				if _, err := events.InsertOne(ctx, bson.M{"tenant_id": tc.name}); err != nil {
					t.Fatal(err)
				}
			}
			n, err := tc.edit(s)
			if tc.name == "ConflictAndEvent" && !errors.Is(err, native.ErrBoardConflict) {
				t.Errorf("card event error masked the schema conflict: %v", err)
			}
			if n != 1 || !mongo.IsDuplicateKeyError(err) || !strings.Contains(err.Error(), tc.committed) || !strings.Contains(err.Error(), "1 card") {
				t.Errorf("missing committed change on event failure: touched=%d err=%v", n, err)
			}
		})
	}
}

func TestMongoBoardCascadeConflict(t *testing.T) {
	db, _ := rva19db(t, "board_cascade_")
	for _, tc := range []struct {
		name, after string
		edit        func(*Store) (int, error)
		touched     int
	}{
		// Renames commit the config first. A conflict must stop the walk.
		{"RenameState", "find", func(s *Store) (int, error) { return s.RenameState(native.StateReady, "new") }, 0},
		{"RenameField", "find", func(s *Store) (int, error) { return s.RenameField("bot_args", "new") }, 0},
		// Deletes commit the config last. Interrupt just after the card event.
		{"DeleteState", "insert", func(s *Store) (int, error) { return s.DeleteState(native.StateReady, native.StateBacklog) }, 1},
		{"DeleteField", "insert", func(s *Store) (int, error) { return s.DeleteField("bot_args") }, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := New(db, tc.name)
			if err := s.SetBoard(native.DefaultBoard()); err != nil {
				t.Fatal(err)
			}
			card, err := s.Create(native.Issue{Title: "one", State: native.StateReady, Fields: map[string]any{"bot_args": "value"}})
			if err != nil {
				t.Fatal(err)
			}
			paused := interruptedEditor(t, s, tc.after, func() error {
				return s.SaveView(native.View{Name: "mine"})
			})
			n, err := tc.edit(paused)
			if n != tc.touched || !errors.Is(err, native.ErrBoardConflict) {
				t.Errorf("touched=%d err=%v, want %d and conflict", n, err, tc.touched)
			} else if n > 0 && !strings.Contains(err.Error(), "1 card") {
				t.Errorf("missing partial progress in %v", err)
			}
			b, err := s.Board()
			if err != nil {
				t.Fatal(err)
			}
			if b.StateByName(native.StateReady) == nil || b.FieldByName("bot_args") == nil || len(b.Views) != 1 {
				t.Error("stale cascade replaced the intervening board")
			}
			got, err := s.Get(card.ID)
			if err != nil {
				t.Fatal(err)
			}
			wantState := native.StateReady
			if tc.name == "DeleteState" {
				wantState = native.StateBacklog
			}
			if got.State != wantState || (got.Fields["bot_args"] == nil) != (tc.name == "DeleteField") {
				t.Error("card state or field does not match the reported progress")
			}
			var boards, cards int
			if err := s.ScanEvents(func(e *native.Event) bool {
				switch e.Type {
				case native.EvtBoardUpdated:
					boards++
				case native.EvtIssueUpdated, native.EvtIssueState:
					cards++
				}
				return true
			}); err != nil {
				t.Fatal(err)
			}
			if boards != 2 || cards != tc.touched {
				t.Errorf("events: board=%d card=%d, want SetBoard, SaveView and %d card update(s)", boards, cards, tc.touched)
			}
		})
	}
}
