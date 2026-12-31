package boardmongo

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/iterion-cloud/iterion/pkg/dispatcher/native"
	"github.com/iterion-cloud/iterion/pkg/dispatcher/tracker"
	"github.com/iterion-cloud/iterion/pkg/internal/mongoutil"
	"github.com/iterion-cloud/iterion/pkg/internal/storekit"
)

// This file makes *Store satisfy native.BoardAdmin — the board-CONFIG
// mutation surface (columns, custom fields, saved views, label vocabulary)
// plus the cascades to issues. It MIRRORS the filesystem *native.Store
// implementations (store.go AddState…DeleteLabel) exactly: same validation,
// same sentinel errors / error strings, same return semantics (touched
// counts), and the same event vocabulary in the same order — per-issue
// cascade events first, then one op-discriminated EvtBoardUpdated for the
// state/field config ops; label ops emit only per-issue events. The only
// difference is the substrate: instead of an in-memory index under a mutex,
// the cascade walks the tenant's Mongo issue docs (always tenant-scoped) and
// rewrites them via s.replace. There is no cross-op lock here (each Mongo op
// is independent), so a board with thousands of issues sees the same
// partial-progress contract native documents on a mid-cascade failure.
var _ native.BoardAdmin = (*Store)(nil)

// sweepCtx is the parent context of a CASCADE — the O(N) walks below that
// rewrite every card of the board (migrateState, applyFieldRewrite,
// applyLabelRewrite). It deliberately carries NO deadline: opTimeout prices
// ONE round-trip, so a whole walk priced at one round-trip renames the first
// cards, errors on the rest, and hands the operator a half-applied
// vocabulary change. Every Mongo call inside a walk derives its own bounded
// context from this one (callCtx), which is what bounds a hung server
// without bounding the walk. The BoardAdmin interface carries no context, so
// the sweep's own bound is the caller's process.
func sweepCtx() context.Context { return context.Background() }

// callCtx bounds ONE Mongo round-trip inside a cascade while keeping the
// sweep's own cancellation.
func callCtx(parent context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(parent, opTimeout)
}

// The cascade walks read and write through these: each derives a fresh
// per-round-trip budget from the sweep parent, so the walk's length never
// eats the budget of the write that follows it.

func (s *Store) cascadeListAll(parent context.Context) ([]native.Issue, error) {
	ctx, cancel := callCtx(parent)
	defer cancel()
	return s.listAll(ctx)
}

// Stop on a concurrent change to the part of the card being migrated.
// The configuration CAS alone cannot protect a snapshot of another document.
func (s *Store) cascadeReplace(parent context.Context, iss *native.Issue, guard bson.M, changed string) (bool, error) {
	if !iss.CreatedAt.IsZero() {
		guard["issue.createdat"] = iss.CreatedAt
	}
	matched, err := s.cascadeReplaceGuarded(parent, iss, guard, changed)
	if err != nil || matched {
		return matched, err
	}
	// A deleted card no longer needs migrating. Skip it without counting
	// it or emitting an update. A live card lost the comparison.
	_, err = s.cascadeGet(parent, iss.ID)
	if errors.Is(err, tracker.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return false, native.ErrBoardConflict
}

func (s *Store) cascadeReplaceGuarded(parent context.Context, iss *native.Issue, guard bson.M, changed ...string) (bool, error) {
	ctx, cancel := callCtx(parent)
	defer cancel()
	return s.replaceGuarded(ctx, iss, guard, changed...)
}

func (s *Store) cascadeGet(parent context.Context, id string) (*native.Issue, error) {
	ctx, cancel := callCtx(parent)
	defer cancel()
	return s.get(ctx, id)
}

// persistBoard is the Mongo twin of native's setBoardLocked: it validates the
// candidate board and writes it WITHOUT emitting an event. Each config mutator
// emits its own precise op-discriminated EvtBoardUpdated after any per-issue
// cascade completes (matching native's emit ordering exactly). SetBoard, by
// contrast, emits the bare EvtBoardUpdated — so the config ops must not route
// through it or they'd double-emit.
//
// Compare the version from readBoard, never UpdatedAt (BSON stores only
// milliseconds). A first edit inserts, a legacy edit compares against version
// zero. Never replay a cascade: a delete may already have migrated cards.
func (s *Store) persistBoard(parent context.Context, b *native.Board, version *boardRevision) error {
	return s.writeBoard(parent, b, version, true)
}

func (s *Store) writeBoard(parent context.Context, b *native.Board, version *boardRevision, schemaEdit bool) error {
	if err := b.Validate(); err != nil {
		return err
	}
	b.UpdatedAt = time.Now().UTC()
	ctx, cancel := callCtx(parent)
	defer cancel()
	doc := configDoc{Tenant: s.tenant, Board: *b}
	if version != nil {
		doc.Revision = *version
	}
	doc.Revision.Version++
	if schemaEdit {
		doc.Revision.Schema++
	}
	if version == nil {
		_, err := s.config.InsertOne(ctx, doc)
		if mongoutil.IsDuplicateKey(err) {
			return native.ErrBoardConflict
		}
		if err != nil {
			return fmt.Errorf("boardmongo: insert board: %w", err)
		}
		return nil
	}
	res, err := s.config.ReplaceOne(ctx, storekit.VersionCAS(s.tenant, version.Version), doc)
	if err != nil {
		return fmt.Errorf("boardmongo: persist board: %w", err)
	}
	if res.MatchedCount == 0 {
		return native.ErrBoardConflict
	}
	return nil
}

// ---------------------------------------------------------------------------
// State (column) management. AddState/UpdateState/ReorderStates never touch
// issues; RenameState/DeleteState cascade via migrateState.
// ---------------------------------------------------------------------------

// migrateState rewrites every tenant issue in state `from` to `to`, emitting
// one EvtIssueState per touched issue with the given reason. Mirrors native's
// migrateStateLocked, including the per-issue partial-progress contract.
func (s *Store) migrateState(parent context.Context, all []native.Issue, from, to, reason string) (int, error) {
	touched := 0
	for i := range all {
		iss := all[i]
		if iss.State != from {
			continue
		}
		iss.State = to
		iss.StateReason = reason
		iss.UpdatedAt = time.Now().UTC()
		wrote, err := s.cascadeReplace(parent, &iss, bson.M{"issue.state": from}, "state")
		if err != nil {
			return touched, cascadeErrf(touched, iss.ID, "state migration", "write", err)
		}
		if !wrote {
			continue
		}
		touched++
		if err := s.emit(native.Event{
			Type:    native.EvtIssueState,
			IssueID: iss.ID,
			Payload: map[string]any{"from": from, "to": to, "reason": reason},
		}); err != nil {
			return touched, cascadeErrf(touched, iss.ID, "state migration", "record the event for", err)
		}
	}
	return touched, nil
}

// cascadeErrf wraps a cascade failure with the progress an operator needs to
// resume by hand: how many cards the walk already rewrote, and which one it
// stopped at. A cascade is a partial write with no rollback, so a bare driver
// error ("context deadline exceeded") leaves the board in a state nobody can
// name. card may be empty when the walk failed before reaching one.
func cascadeErrf(touched int, card, op, what string, err error) error {
	if card == "" {
		return fmt.Errorf("boardmongo: %s stopped after %d card(s): could not %s: %w", op, touched, what, err)
	}
	return fmt.Errorf("boardmongo: %s stopped after %d card(s): could not %s %s: %w", op, touched, what, card, err)
}

// A card created or moved after the walk's snapshot can still reference
// the old name. Check without loading another copy of the whole board.
func (s *Store) checkVacated(kind, name string) error {
	filter := bson.M{"tenant_id": s.tenant}
	if kind == "state" {
		filter["issue.state"] = name
	} else {
		// Field names are literal keys, including dots and leading dollars.
		value := bson.M{"$getField": bson.M{
			"field": bson.M{"$literal": name},
			"input": bson.M{"$ifNull": bson.A{"$issue.fields", bson.M{}}},
		}}
		filter["$expr"] = bson.M{"$ne": bson.A{bson.M{"$type": value}, "missing"}}
	}
	ctx, cancel := ctxWithTimeout()
	defer cancel()
	err := s.issues.FindOne(ctx, filter, options.FindOne().SetProjection(bson.M{"_id": 1})).Err()
	if errors.Is(err, mongo.ErrNoDocuments) {
		return nil
	}
	if err != nil {
		return err
	}
	return native.ErrBoardConflict
}

// A rename can publish its configuration and then lose the destination
// to another writer before its walk finishes. Comparing definitions would
// miss removal followed by reuse of the same name.
func (s *Store) checkRename(previous *boardRevision, kind, from string, touched int, complete bool) error {
	current, revision, err := s.readBoard()
	if err != nil {
		return err
	}
	expected := int64(1)
	if previous != nil {
		expected += previous.Schema
	}
	if revision == nil || (touched > 0 && revision.Schema != expected) {
		return native.ErrBoardConflict
	}
	if !complete {
		// An interrupted walk can still have old cards. The schema check
		// above remains meaningful even when recording a card event fails.
		return nil
	}
	if (kind == "state" && current.StateByName(from) != nil) || (kind == "field" && current.FieldByName(from) != nil) {
		// Once vacated, the name can have legitimate new cards.
		return nil
	}
	return s.checkVacated(kind, from)
}

func (s *Store) finishRename(previous *boardRevision, kind, from, to string, touched int, err error) error {
	if err == nil || (touched > 0 && !errors.Is(err, native.ErrBoardConflict)) {
		if checkErr := s.checkRename(previous, kind, from, touched, err == nil); checkErr != nil {
			err = errors.Join(err, checkErr)
		}
	}
	if err != nil {
		return fmt.Errorf("boardmongo: %s %q renamed to %q, check migration after %d card(s): %w", kind, from, to, touched, err)
	}
	if err := s.emit(native.Event{
		Type:    native.EvtBoardUpdated,
		Payload: map[string]any{"op": kind + "_rename", "from": from, "to": to},
	}); err != nil {
		return fmt.Errorf("boardmongo: %s %q renamed to %q (%d card(s) migrated), recording the event failed: %w", kind, from, to, touched, err)
	}
	return nil
}

// AddState appends a new column to the board. Rejects an empty or duplicate
// name. No issue migration. Mirrors native.Store.AddState.
func (s *Store) AddState(st native.State) error {
	if st.Name == "" {
		return errors.New("boardmongo: state name cannot be empty")
	}
	ctx, cancel := ctxWithTimeout()
	defer cancel()
	board, version, err := s.readBoard()
	if err != nil {
		return err
	}
	if board.StateByName(st.Name) != nil {
		return fmt.Errorf("boardmongo: state %q already exists", st.Name)
	}
	if err := s.checkVacated("state", st.Name); err != nil {
		return err
	}
	board.States = append(board.States, st)
	if err := s.persistBoard(ctx, board, version); err != nil {
		return err
	}
	return s.emit(native.Event{
		Type:    native.EvtBoardUpdated,
		Payload: map[string]any{"op": "state_add", "state": st.Name},
	})
}

// RenameState renames a column and cascades to every issue in it. Renaming
// onto an existing column is refused; renaming to itself is a no-op. The
// board is renamed first, then issues are migrated. Mirrors
// native.Store.RenameState.
func (s *Store) RenameState(from, to string) (int, error) {
	if from == "" || to == "" {
		return 0, errors.New("boardmongo: state name cannot be empty")
	}
	if from == to {
		return 0, nil
	}
	sweep := sweepCtx()
	board, version, err := s.readBoard()
	if err != nil {
		return 0, err
	}
	idx := stateIndex(board, from)
	if idx < 0 {
		return 0, fmt.Errorf("boardmongo: unknown state %q", from)
	}
	if board.StateByName(to) != nil {
		return 0, fmt.Errorf("boardmongo: target state %q already exists; delete-with-migrate to merge columns", to)
	}
	// Read the cards before publishing the name change. A second editor
	// can reuse the old name immediately after the config write.
	all, err := s.cascadeListAll(sweep)
	if err != nil {
		return 0, cascadeErrf(0, "", "state migration", "read the board", err)
	}
	for i := range all {
		if all[i].State == to {
			return 0, cascadeErrf(0, all[i].ID, tracker.ReasonStateRename, "reuse destination on", native.ErrBoardConflict)
		}
	}
	board.States[idx].Name = to
	if err := s.persistBoard(sweep, board, version); err != nil {
		return 0, err
	}
	touched, err := s.migrateState(sweep, all, from, to, tracker.ReasonStateRename)
	return touched, s.finishRename(version, "state", from, to, touched, err)
}

// DeleteState removes a column. If it still holds issues, migrateTo must name
// another existing column (else native.ErrStateNotEmpty). Refuses to delete
// the last column. Issues are migrated first, then the column is dropped.
// Mirrors native.Store.DeleteState.
func (s *Store) DeleteState(name, migrateTo string) (int, error) {
	sweep := sweepCtx()
	board, version, err := s.readBoard()
	if err != nil {
		return 0, err
	}
	if stateIndex(board, name) < 0 {
		return 0, fmt.Errorf("boardmongo: unknown state %q", name)
	}
	if len(board.States) <= 1 {
		return 0, errors.New("boardmongo: cannot delete the last column")
	}
	all, err := s.cascadeListAll(sweep)
	if err != nil {
		return 0, cascadeErrf(0, "", "state delete", "read the board", err)
	}
	count := 0
	for i := range all {
		if all[i].State == name {
			count++
		}
	}
	touched := 0
	if count > 0 {
		if migrateTo == "" {
			return 0, native.ErrStateNotEmpty
		}
		if migrateTo == name {
			return 0, errors.New("boardmongo: migration target must differ from the deleted state")
		}
		if board.StateByName(migrateTo) == nil {
			return 0, fmt.Errorf("boardmongo: unknown migration target %q", migrateTo)
		}
		// A terminal column emptied into a working one is a bulk reopen —
		// held to the same dependents check as the single-card Reopen, on
		// both twins.
		ptrs := make([]*native.Issue, len(all))
		for i := range all {
			ptrs[i] = &all[i]
		}
		if err := native.ReopenMigrationAllowed(board, ptrs, name, migrateTo); err != nil {
			return 0, err
		}
		touched, err = s.migrateState(sweep, all, name, migrateTo, tracker.ReasonStateDelete)
		if err != nil {
			return touched, err
		}
	}
	idx := stateIndex(board, name)
	if err := s.checkVacated("state", name); err != nil {
		return touched, cascadeErrf(touched, "", "state delete", "confirm migration", err)
	}
	board.States = append(board.States[:idx], board.States[idx+1:]...)
	if err := s.persistBoard(sweep, board, version); err != nil {
		return touched, cascadeErrf(touched, "", "state delete", "persist the board", err)
	}
	if err := s.emit(native.Event{
		Type:    native.EvtBoardUpdated,
		Payload: map[string]any{"op": "state_delete", "state": name, "migrate_to": migrateTo},
	}); err != nil {
		return touched, fmt.Errorf("boardmongo: state %q deleted (%d card(s) migrated), recording the event failed: %w", name, touched, err)
	}
	return touched, nil
}

// UpdateState edits a column's display/color/eligible/terminal flags. Never
// renames, never migrates issues. Mirrors native.Store.UpdateState.
func (s *Store) UpdateState(name string, p native.StatePatch) error {
	ctx, cancel := ctxWithTimeout()
	defer cancel()
	board, version, err := s.readBoard()
	if err != nil {
		return err
	}
	idx := stateIndex(board, name)
	if idx < 0 {
		return fmt.Errorf("boardmongo: unknown state %q", name)
	}
	st := &board.States[idx]
	if p.Display != nil {
		st.Display = *p.Display
	}
	if p.Color != nil {
		st.Color = *p.Color
	}
	if p.Eligible != nil {
		st.Eligible = *p.Eligible
	}
	if p.Terminal != nil {
		st.Terminal = *p.Terminal
	}
	if err := s.persistBoard(ctx, board, version); err != nil {
		return err
	}
	return s.emit(native.Event{
		Type:    native.EvtBoardUpdated,
		Payload: map[string]any{"op": "state_update", "state": name},
	})
}

// ReorderStates rewrites the column order. `order` must be a permutation of
// the current state names. Never migrates issues. Mirrors
// native.Store.ReorderStates.
func (s *Store) ReorderStates(order []string) error {
	ctx, cancel := ctxWithTimeout()
	defer cancel()
	board, version, err := s.readBoard()
	if err != nil {
		return err
	}
	reordered, err := reorderByName(board.States, order, func(st native.State) string { return st.Name }, "state")
	if err != nil {
		return err
	}
	board.States = reordered
	if err := s.persistBoard(ctx, board, version); err != nil {
		return err
	}
	return s.emit(native.Event{
		Type:    native.EvtBoardUpdated,
		Payload: map[string]any{"op": "state_reorder"},
	})
}

// ---------------------------------------------------------------------------
// Custom field schema management. AddField/UpdateField/ReorderFields never
// touch issues; RenameField/DeleteField cascade the issue.Fields key map.
// ---------------------------------------------------------------------------

// applyFieldRewrite rewrites each tenant issue's Fields map via transform,
// persisting + emitting EvtIssueUpdated per changed issue. Mirrors native's
// applyFieldRewriteLocked, including the partial-progress contract.
func (s *Store) applyFieldRewrite(parent context.Context, all []native.Issue, transform func(fields map[string]any) (map[string]any, bool), reason string) (int, error) {
	touched := 0
	for i := range all {
		iss := all[i]
		if len(iss.Fields) == 0 {
			continue
		}
		nextFields, changed := transform(iss.Fields)
		if !changed {
			continue
		}
		// BSON compares documents in key order. Compare the entries as
		// a set so re-encoding a Go map cannot create a false conflict.
		guard := bson.M{"$expr": bson.M{"$setEquals": bson.A{
			bson.M{"$objectToArray": bson.M{"$ifNull": bson.A{"$issue.fields", bson.M{}}}},
			bson.M{"$objectToArray": bson.M{"$literal": iss.Fields}},
		}}}
		iss.Fields = nextFields
		iss.UpdatedAt = time.Now().UTC()
		wrote, err := s.cascadeReplace(parent, &iss, guard, "fields")
		if err != nil {
			return touched, cascadeErrf(touched, iss.ID, reason, "write", err)
		}
		if !wrote {
			continue
		}
		touched++
		if err := s.emit(native.Event{
			Type:    native.EvtIssueUpdated,
			IssueID: iss.ID,
			Payload: map[string]any{"changed": []string{"fields"}, "reason": reason},
		}); err != nil {
			return touched, cascadeErrf(touched, iss.ID, reason, "record the event for", err)
		}
	}
	return touched, nil
}

// AddField appends a new custom-field definition. Rejects empty/duplicate
// names; the candidate board is validated (enum needs values, known type) by
// persistBoard. Mirrors native.Store.AddField.
func (s *Store) AddField(f native.Field) error {
	if f.Name == "" {
		return errors.New("boardmongo: field name cannot be empty")
	}
	ctx, cancel := ctxWithTimeout()
	defer cancel()
	board, version, err := s.readBoard()
	if err != nil {
		return err
	}
	if board.FieldByName(f.Name) != nil {
		return fmt.Errorf("boardmongo: field %q already exists", f.Name)
	}
	if err := s.checkVacated("field", f.Name); err != nil {
		return err
	}
	board.Fields = append(board.Fields, f)
	if err := s.persistBoard(ctx, board, version); err != nil {
		return err
	}
	return s.emit(native.Event{
		Type:    native.EvtBoardUpdated,
		Payload: map[string]any{"op": "field_add", "field": f.Name},
	})
}

// UpdateField edits a field definition in place (no rename, no value
// migration). The amended board is validated before commit. Mirrors
// native.Store.UpdateField.
func (s *Store) UpdateField(name string, p native.FieldPatch) error {
	ctx, cancel := ctxWithTimeout()
	defer cancel()
	board, version, err := s.readBoard()
	if err != nil {
		return err
	}
	idx := fieldIndex(board, name)
	if idx < 0 {
		return fmt.Errorf("boardmongo: unknown field %q", name)
	}
	f := &board.Fields[idx]
	if p.Display != nil {
		f.Display = *p.Display
	}
	if p.Type != nil {
		f.Type = *p.Type
	}
	if p.Required != nil {
		f.Required = *p.Required
	}
	if p.EnumValues != nil {
		f.EnumValues = *p.EnumValues
	}
	if err := s.persistBoard(ctx, board, version); err != nil {
		return err
	}
	return s.emit(native.Event{
		Type:    native.EvtBoardUpdated,
		Payload: map[string]any{"op": "field_update", "field": name},
	})
}

// RenameField renames a field definition and cascades the key across every
// issue's Fields map. Refuses renaming onto an existing field. Mirrors
// native.Store.RenameField.
func (s *Store) RenameField(from, to string) (int, error) {
	if from == "" || to == "" {
		return 0, errors.New("boardmongo: field name cannot be empty")
	}
	if from == to {
		return 0, nil
	}
	sweep := sweepCtx()
	board, version, err := s.readBoard()
	if err != nil {
		return 0, err
	}
	idx := fieldIndex(board, from)
	if idx < 0 {
		return 0, fmt.Errorf("boardmongo: unknown field %q", from)
	}
	if board.FieldByName(to) != nil {
		return 0, fmt.Errorf("boardmongo: target field %q already exists", to)
	}
	// As in RenameState, bind the migration to the old configuration.
	// Another rename may have freed the destination in the schema but
	// still be moving its values. Never overwrite one of those values.
	all, err := s.cascadeListAll(sweep)
	if err != nil {
		return 0, cascadeErrf(0, "", tracker.ReasonFieldRename, "read the board", err)
	}
	for i := range all {
		if _, target := all[i].Fields[to]; target {
			return 0, cascadeErrf(0, all[i].ID, tracker.ReasonFieldRename, "reuse destination on", native.ErrBoardConflict)
		}
	}
	board.Fields[idx].Name = to
	if err := s.persistBoard(sweep, board, version); err != nil {
		return 0, err
	}
	touched, err := s.applyFieldRewrite(sweep, all, func(fields map[string]any) (map[string]any, bool) {
		v, ok := fields[from]
		if !ok {
			return fields, false
		}
		out := make(map[string]any, len(fields))
		for k, val := range fields {
			if k == from {
				continue
			}
			out[k] = val
		}
		out[to] = v
		return out, true
	}, tracker.ReasonFieldRename)
	return touched, s.finishRename(version, "field", from, to, touched, err)
}

// DeleteField removes a field definition and strips its key from every issue.
// Mirrors native.Store.DeleteField.
func (s *Store) DeleteField(name string) (int, error) {
	sweep := sweepCtx()
	board, version, err := s.readBoard()
	if err != nil {
		return 0, err
	}
	idx := fieldIndex(board, name)
	if idx < 0 {
		return 0, fmt.Errorf("boardmongo: unknown field %q", name)
	}
	all, err := s.cascadeListAll(sweep)
	if err != nil {
		return 0, cascadeErrf(0, "", tracker.ReasonFieldDelete, "read the board", err)
	}
	touched, err := s.applyFieldRewrite(sweep, all, func(fields map[string]any) (map[string]any, bool) {
		if _, ok := fields[name]; !ok {
			return fields, false
		}
		out := make(map[string]any, len(fields))
		for k, val := range fields {
			if k != name {
				out[k] = val
			}
		}
		return out, true
	}, tracker.ReasonFieldDelete)
	if err != nil {
		return touched, err
	}
	if err := s.checkVacated("field", name); err != nil {
		return touched, cascadeErrf(touched, "", "field delete", "confirm migration", err)
	}
	board.Fields = append(board.Fields[:idx], board.Fields[idx+1:]...)
	if err := s.persistBoard(sweep, board, version); err != nil {
		return touched, cascadeErrf(touched, "", "field delete", "persist the board", err)
	}
	if err := s.emit(native.Event{
		Type:    native.EvtBoardUpdated,
		Payload: map[string]any{"op": "field_delete", "field": name},
	}); err != nil {
		return touched, fmt.Errorf("boardmongo: field %q deleted (%d card(s) migrated), recording the event failed: %w", name, touched, err)
	}
	return touched, nil
}

// ReorderFields rewrites the field order. `order` must be a permutation of the
// current field names. Never touches issues. Mirrors
// native.Store.ReorderFields.
func (s *Store) ReorderFields(order []string) error {
	ctx, cancel := ctxWithTimeout()
	defer cancel()
	board, version, err := s.readBoard()
	if err != nil {
		return err
	}
	reordered, err := reorderByName(board.Fields, order, func(f native.Field) string { return f.Name }, "field")
	if err != nil {
		return err
	}
	board.Fields = reordered
	if err := s.persistBoard(ctx, board, version); err != nil {
		return err
	}
	return s.emit(native.Event{
		Type:    native.EvtBoardUpdated,
		Payload: map[string]any{"op": "field_reorder"},
	})
}

// ---------------------------------------------------------------------------
// Saved views: named filter/sort/group presets. No issue migration.
// ---------------------------------------------------------------------------

// SaveView upserts a named view (replaces by name if it exists, else
// appends). Rejects an empty name. Mirrors native.Store.SaveView.
func (s *Store) SaveView(v native.View) error {
	if v.Name == "" {
		return errors.New("boardmongo: view name cannot be empty")
	}
	ctx, cancel := ctxWithTimeout()
	defer cancel()
	board, version, err := s.readBoard()
	if err != nil {
		return err
	}
	replaced := false
	for i := range board.Views {
		if board.Views[i].Name == v.Name {
			board.Views[i] = v
			replaced = true
			break
		}
	}
	if !replaced {
		board.Views = append(board.Views, v)
	}
	if err := s.writeBoard(ctx, board, version, false); err != nil {
		return err
	}
	return s.emit(native.Event{
		Type:    native.EvtBoardUpdated,
		Payload: map[string]any{"op": "view_save", "view": v.Name},
	})
}

// DeleteView removes a named view. Unknown names error. Mirrors
// native.Store.DeleteView.
func (s *Store) DeleteView(name string) error {
	ctx, cancel := ctxWithTimeout()
	defer cancel()
	board, version, err := s.readBoard()
	if err != nil {
		return err
	}
	idx := -1
	for i := range board.Views {
		if board.Views[i].Name == name {
			idx = i
			break
		}
	}
	if idx < 0 {
		return fmt.Errorf("boardmongo: unknown view %q", name)
	}
	board.Views = append(board.Views[:idx], board.Views[idx+1:]...)
	if err := s.writeBoard(ctx, board, version, false); err != nil {
		return err
	}
	return s.emit(native.Event{
		Type:    native.EvtBoardUpdated,
		Payload: map[string]any{"op": "view_delete", "view": name},
	})
}

// ---------------------------------------------------------------------------
// Label vocabulary management. Rename/Merge/Delete rewrite every issue's
// Labels slice; they emit only per-issue label events (no board event),
// exactly like native.
// ---------------------------------------------------------------------------

// applyLabelRewrite is the shared scan-and-rewrite loop for
// Rename/Merge/Delete labels. transform receives an issue's current label
// slice and returns (new slice, changed?). On change the issue is rewritten
// and a per-issue label event is appended. Mirrors native's
// applyLabelRewriteLocked, including its event payload shape ({issue_id} +
// the op fields).
func (s *Store) applyLabelRewrite(parent context.Context, transform func(labels []string) ([]string, bool), eventType native.EventType, payload map[string]any) (touched int, err error) {
	all, err := s.cascadeListAll(parent)
	if err != nil {
		return 0, cascadeErrf(0, "", string(eventType), "read the board", err)
	}
	var lost []string
	// The lost report survives EVERY exit: an I/O error later in the walk
	// must not swallow the names of the cards that kept the label the
	// operator asked to remove (possibly a consume_labels trigger).
	defer func() {
		if len(lost) > 0 {
			err = errors.Join(err, fmt.Errorf("boardmongo: %s: %d card(s) lost the label CAS on every attempt — re-run the operation for %v", eventType, len(lost), lost))
		}
	}()
	for i := range all {
		iss := all[i]
		// CAS-guarded on the labels this sweep READ, re-read + re-transform
		// on a miss: the sweep's listAll snapshot ages for the whole walk,
		// and an unguarded write re-applied it — resurrecting a one-shot
		// label the trigger spine had atomically consumed in the window
		// (same class as Update; the transform is pure over labels, so the
		// replay is exact).
		wrote := false
		exhausted := false
		const attempts = 3
		for attempt := 0; attempt < attempts; attempt++ {
			newLabels, changed := transform(iss.Labels)
			if !changed {
				break // nothing (left) to do: converged, or someone got there first
			}
			preLabels := append([]string(nil), iss.Labels...)
			iss.Labels = newLabels
			iss.UpdatedAt = time.Now().UTC()
			matched, err := s.cascadeReplaceGuarded(parent, &iss, bson.M{"issue.labels": preLabels}, "labels")
			if err != nil {
				return touched, cascadeErrf(touched, iss.ID, string(eventType), "write", err)
			}
			if matched {
				wrote = true
				break
			}
			fresh, err := s.cascadeGet(parent, iss.ID)
			if err != nil {
				if errors.Is(err, tracker.ErrNotFound) {
					break // deleted mid-sweep — a benign race, like the FS twin
				}
				return touched, cascadeErrf(touched, iss.ID, string(eventType), "re-read", err)
			}
			iss = *fresh
			exhausted = attempt == attempts-1
		}
		if !wrote {
			if exhausted {
				// The sweep WANTED to rewrite this card and lost the CAS
				// on every attempt — swallowing that leaves a label the
				// operator asked to remove (possibly a consume_labels
				// trigger) on the card, under a green return. Recorded,
				// not returned: aborting here lets ONE perpetually
				// contended card keep every later card unswept, on every
				// retry. The walk finishes (the FS twin's semantics) and
				// names the losers at the end.
				lost = append(lost, iss.ID)
			}
			continue
		}
		evtPayload := map[string]any{"issue_id": iss.ID}
		for k, v := range payload {
			evtPayload[k] = v
		}
		if err := s.emit(native.Event{Type: eventType, IssueID: iss.ID, Payload: evtPayload}); err != nil {
			return touched, cascadeErrf(touched, iss.ID, string(eventType), "record the event for", err)
		}
		touched++
	}
	return touched, nil
}

// RenameLabel rewrites every occurrence of `from` to `to` across all issues.
// No-op when from == to; native.ErrLabelEmpty if either side is empty.
// Dedupes onto an issue already carrying `to`. Mirrors native.Store.RenameLabel.
func (s *Store) RenameLabel(from, to string) (int, error) {
	if from == "" || to == "" {
		return 0, native.ErrLabelEmpty
	}
	if from == to {
		return 0, nil
	}
	sweep := sweepCtx()
	return s.applyLabelRewrite(sweep, func(labels []string) ([]string, bool) {
		out := make([]string, 0, len(labels))
		changed := false
		seenTo := slices.Contains(labels, to)
		for _, l := range labels {
			if l == from {
				if seenTo {
					// `to` already on this issue → just drop `from`.
					changed = true
					continue
				}
				out = append(out, to)
				changed = true
				continue
			}
			out = append(out, l)
		}
		return out, changed
	}, native.EvtLabelRename, map[string]any{"from": from, "to": to})
}

// MergeLabels is rename's near-twin (audit event "label_merge"): every issue
// carrying `from` ends up carrying `to` and no longer `from`. Mirrors
// native.Store.MergeLabels.
func (s *Store) MergeLabels(from, to string) (int, error) {
	if from == "" || to == "" {
		return 0, native.ErrLabelEmpty
	}
	if from == to {
		return 0, nil
	}
	sweep := sweepCtx()
	return s.applyLabelRewrite(sweep, func(labels []string) ([]string, bool) {
		out := make([]string, 0, len(labels))
		changed := false
		seenTo := slices.Contains(labels, to)
		for _, l := range labels {
			if l == from {
				if !seenTo {
					out = append(out, to)
					seenTo = true
				}
				changed = true
				continue
			}
			out = append(out, l)
		}
		return out, changed
	}, native.EvtLabelMerge, map[string]any{"from": from, "to": to})
}

// DeleteLabel strips `label` from every issue that carries it. Mirrors
// native.Store.DeleteLabel.
func (s *Store) DeleteLabel(label string) (int, error) {
	if label == "" {
		return 0, native.ErrLabelEmpty
	}
	sweep := sweepCtx()
	return s.applyLabelRewrite(sweep, func(labels []string) ([]string, bool) {
		out := make([]string, 0, len(labels))
		changed := false
		for _, l := range labels {
			if l == label {
				changed = true
				continue
			}
			out = append(out, l)
		}
		return out, changed
	}, native.EvtLabelDelete, map[string]any{"label": label})
}

// ---------------------------------------------------------------------------
// Board-slice helpers. native's stateIndex/fieldIndex/reorderByName are
// unexported; these tenant-side equivalents operate on the *native.Board
// snapshot returned by s.Board().
// ---------------------------------------------------------------------------

func stateIndex(b *native.Board, name string) int {
	for i := range b.States {
		if b.States[i].Name == name {
			return i
		}
	}
	return -1
}

func fieldIndex(b *native.Board, name string) int {
	for i := range b.Fields {
		if b.Fields[i].Name == name {
			return i
		}
	}
	return -1
}

// reorderByName validates that `order` is a permutation of the names of
// `items` and returns a new slice in that order. Mirrors native's unexported
// reorderByName generic.
func reorderByName[T any](items []T, order []string, name func(T) string, kind string) ([]T, error) {
	if len(order) != len(items) {
		return nil, fmt.Errorf("boardmongo: reorder expects %d %ss, got %d", len(items), kind, len(order))
	}
	pos := make(map[string]int, len(items))
	for i, it := range items {
		pos[name(it)] = i
	}
	seen := map[string]bool{}
	out := make([]T, 0, len(order))
	for _, n := range order {
		if seen[n] {
			return nil, fmt.Errorf("boardmongo: duplicate %s %q in reorder", kind, n)
		}
		i, ok := pos[n]
		if !ok {
			return nil, fmt.Errorf("boardmongo: unknown %s %q in reorder", kind, n)
		}
		seen[n] = true
		out = append(out, items[i])
	}
	return out, nil
}
