package preflight

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/iterion-cloud/iterion/pkg/migrate"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// The run store's collections a census reads; every name is the one
// pkg/store/mongo writes.
const (
	colRuns                = "runs"
	colEvents              = "events"
	colInteractions        = "interactions"
	colUserMessages        = "user_messages"
	colRunGitMeta          = "run_gitmeta"
	colRunPlans            = "run_plans"
	colRunNotes            = "run_notes"
	colRunTurns            = "run_turns"
	colRunLogs             = "run_logs"
	colRunTags             = "run_tags"
	colRouteDecisions      = "run_route_decisions"
	colRunDataEvents       = "run_data_v1_events"
	colRunDataLogs         = "run_data_v1_logs"
	colRunDataPlans        = "run_data_v1_plans"
	colRunDataNotes        = "run_data_v1_notes"
	colRunDataUserMessages = "run_data_v1_user_messages"
	colRunSeq              = "run_seq"
	colCredSlots           = "cred_slots"
)

// prURLInput is the launch input naming the pull request a run reviews.
const prURLInput = "pr_url"

// runRow is what the run items read of one run document, the same on
// both stores.
type runRow struct {
	id          string
	status      store.RunStatus
	failureCode store.FailureCode
	// endReason and runErr are the run's typed end reason and its message
	// (end_reason, error): why a cancelled run ended, read together
	// (endReasonKey).
	endReason store.RunEndReason
	runErr    string
	// links holds the run's links to other runs (runLinks), by field, blank
	// when the run sets none. Filesystem only: the cloud census groups the
	// runs collection by them server-side (runReferences).
	links map[string]string
	// inputsRead is false when the launch inputs are not a plain object —
	// an exact-format record, whose frame the census does not decode — so
	// gating says nothing about the run.
	inputsRead bool
	// gating: the launch inputs hold a forge publish grant on a pull
	// request, the run owes the pull request a merge-gate status.
	gating bool
	// incarnation: the run's data lives outside its run directory (the
	// incarnation run-data protocol). Filesystem only.
	incarnation bool
	// format and protocol are the run's data header (format_version,
	// data_protocol) as store.RunDataHeaderFromJSON reads it, and updatedAt
	// its updated_at as written, undecoded. Filesystem only: the census of
	// exact births reads them (EachRunDocument).
	format    store.ValueFormat
	protocol  store.RunDataProtocol
	updatedAt json.RawMessage
}

// gatingInputs reports whether a run's launch inputs hold a forge publish
// grant and the pull request it is presented for: the two inputs the
// merge-gate reconciler reads before it answers a run's pull request.
func gatingInputs(token, prURL any) bool {
	return nonBlank(token) && nonBlank(prURL)
}

func nonBlank(v any) bool {
	s, ok := v.(string)
	return ok && strings.TrimSpace(s) != ""
}

// eachRun visits the live runs of the source in id order: the filesystem
// store's run directories that hold a run document and no tombstone, the
// cloud runs collection's documents without deleted_at. match narrows the
// Mongo read; the visitor still decides on every row, so a store read with
// a wider match counts the same.
func eachRun(ctx context.Context, src migrate.Source, match bson.D, visit func(runRow) error) error {
	switch src.Backend {
	case migrate.BackendFS:
		return walkFSRuns(ctx, src.FS, func(d fsRunDir) error {
			if d.deleted || d.doc == nil {
				return nil
			}
			return visit(*d.doc)
		})
	case migrate.BackendMongo:
		return readMongoRuns(ctx, src.Mongo, match, visit)
	}
	return fmt.Errorf("unknown store backend %q", src.Backend)
}

// fsRunDir is one directory under a filesystem store's runs/.
type fsRunDir struct {
	id      string
	deleted bool
	// leftover: the directory of a deleted run holds an entry its delete
	// removes (store.FSRunDeletionKeeps).
	leftover bool
	// doc is nil when the directory holds no run document.
	doc *runRow
}

// walkFSRuns visits every directory under runs/ in name order. A root
// without runs/ is refused: the run store creates it when it opens, so such
// a root is not a run store — a mistyped --store-dir — and every count read
// from it would be a zero that says nothing.
func walkFSRuns(ctx context.Context, fsys fs.FS, visit func(fsRunDir) error) error {
	return walkFSRunDirs(ctx, fsys, nil, visit)
}

// walkFSRunDirs can also report the first record without a document. Only
// that observer needs a listing of a non-deleted directory missing run.json.
func walkFSRunDirs(ctx context.Context, fsys fs.FS, orphan func(id, entry string) error, visit func(fsRunDir) error) error {
	entries, err := fs.ReadDir(fsys, store.FSRunsDir)
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("the store root holds no %s/ directory: it is not a run store (the run store creates it when it opens); check --store-dir", store.FSRunsDir)
	}
	if err != nil {
		return fmt.Errorf("read %s: %w", store.FSRunsDir, err)
	}
	for _, e := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !e.IsDir() {
			continue
		}
		dir := fsRunDir{id: e.Name()}
		base := path.Join(store.FSRunsDir, e.Name())
		switch _, err := fs.Stat(fsys, path.Join(base, store.FSRunDeletionMarker)); {
		case err == nil:
			dir.deleted = true
		case !errors.Is(err, fs.ErrNotExist):
			return fmt.Errorf("run %s: read its tombstone: %w", e.Name(), err)
		}
		raw, err := fs.ReadFile(fsys, path.Join(base, store.FSRunDocument))
		switch {
		case errors.Is(err, fs.ErrNotExist):
		case err != nil:
			return fmt.Errorf("run %s: read its run document: %w", e.Name(), err)
		default:
			row, err := decodeFSRun(ctx, e.Name(), raw)
			if err != nil {
				return err
			}
			dir.doc = &row
		}
		checkOrphan := dir.doc == nil && orphan != nil
		if dir.deleted || checkOrphan {
			entries, err := fs.ReadDir(fsys, base)
			if err != nil {
				return fmt.Errorf("run %q: list run directory: %w", dir.id, err)
			}
			for _, entry := range entries {
				// The run-references item counts leftovers by name. When
				// judging a missing document, only regular files can be
				// deletion markers or held locks. Never open the entries.
				if store.FSRunDeletionKeeps(entry.Name()) && (!checkOrphan || entry.Type().IsRegular()) {
					continue
				}
				dir.leftover = true
				if checkOrphan {
					if err := orphan(dir.id, entry.Name()); err != nil {
						return err
					}
				}
				break
			}
		}
		if err := visit(dir); err != nil {
			return err
		}
	}
	return nil
}

// fsRunDoc is the part of a run document the census reads.
type fsRunDoc struct {
	ID          string             `json:"id"`
	Status      store.RunStatus    `json:"status"`
	FailureCode store.FailureCode  `json:"failure_code"`
	EndReason   store.RunEndReason `json:"end_reason"`
	Error       string             `json:"error"`
	ParentRunID string             `json:"parent_run_id"`
	ForkedFrom  string             `json:"forked_from"`
	Delegation  struct {
		SourceRunID string `json:"source_run_id"`
	} `json:"delegation"`
	ExecutionContext struct {
		Lineage struct {
			RootRunID string `json:"root_run_id"`
		} `json:"lineage"`
	} `json:"execution_context"`
	Inputs    json.RawMessage `json:"inputs"`
	UpdatedAt json.RawMessage `json:"updated_at"`
}

// links returns the document's runLinks, by field.
func (d fsRunDoc) links() map[string]string {
	return map[string]string{
		"parent_run_id":                         d.ParentRunID,
		"forked_from":                           d.ForkedFrom,
		"delegation.source_run_id":              d.Delegation.SourceRunID,
		"execution_context.lineage.root_run_id": d.ExecutionContext.Lineage.RootRunID,
	}
}

func decodeFSRun(ctx context.Context, dir string, raw []byte) (runRow, error) {
	header, err := store.RunDataHeaderFromJSON(ctx, raw)
	if err != nil {
		return runRow{}, fmt.Errorf("run %s: read its data header: %w", dir, err)
	}
	var doc fsRunDoc
	if err := json.Unmarshal(raw, &doc); err != nil {
		return runRow{}, fmt.Errorf("run %s: decode its run document: %w", dir, err)
	}
	if doc.ID != dir {
		return runRow{}, fmt.Errorf("run %s: its run document names run %q", dir, doc.ID)
	}
	row := runRow{id: dir, status: doc.Status, failureCode: doc.FailureCode, endReason: doc.EndReason, runErr: doc.Error,
		links: doc.links(), incarnation: header.Protocol == store.IncarnationRunData,
		format: header.Format, protocol: header.Protocol, updatedAt: doc.UpdatedAt}
	inputs := bytes.TrimSpace(doc.Inputs)
	switch {
	case len(inputs) == 0 || bytes.Equal(inputs, []byte("null")):
		row.inputsRead = true
	case inputs[0] == '{':
		var m map[string]any
		if err := json.Unmarshal(inputs, &m); err != nil {
			return runRow{}, fmt.Errorf("run %s: decode its inputs: %w", dir, err)
		}
		row.inputsRead = true
		row.gating = gatingInputs(m[store.ForgePublishTokenVar], m[prURLInput])
	}
	return row, nil
}

// mongoRunDoc is the projection readMongoRuns asks for.
type mongoRunDoc struct {
	ID          string `bson:"_id"`
	Status      string `bson:"status"`
	FailureCode string `bson:"failure_code"`
	EndReason   string `bson:"end_reason"`
	Error       string `bson:"error"`
	InputsType  string `bson:"inputs_type"`
	Token       any    `bson:"token"`
	PRURL       any    `bson:"pr_url"`
}

func readMongoRuns(ctx context.Context, db *migrate.ReadDB, match bson.D, visit func(runRow) error) error {
	runs, err := mongoRuns(ctx, db)
	if err != nil {
		return err
	}
	filter := append(bson.D{{Key: "deleted_at", Value: bson.D{{Key: "$exists", Value: false}}}}, match...)
	cur, err := runs.Aggregate(ctx, mongo.Pipeline{
		{{Key: "$match", Value: filter}},
		{{Key: "$sort", Value: bson.D{{Key: "_id", Value: 1}}}},
		{{Key: "$project", Value: bson.D{
			{Key: "status", Value: 1},
			{Key: "failure_code", Value: 1},
			{Key: "end_reason", Value: 1},
			{Key: "error", Value: 1},
			{Key: "inputs_type", Value: bson.D{{Key: "$type", Value: "$inputs"}}},
			{Key: "token", Value: "$inputs." + store.ForgePublishTokenVar},
			{Key: "pr_url", Value: "$inputs." + prURLInput},
		}}},
	})
	if err != nil {
		return fmt.Errorf("read %s: %w", colRuns, err)
	}
	defer func() { _ = cur.Close(ctx) }()
	for cur.Next(ctx) {
		var d mongoRunDoc
		if err := cur.Decode(&d); err != nil {
			return fmt.Errorf("decode a %s document: %w", colRuns, err)
		}
		row := runRow{id: d.ID, status: store.RunStatus(d.Status), failureCode: store.FailureCode(d.FailureCode),
			endReason: store.RunEndReason(d.EndReason), runErr: d.Error}
		switch d.InputsType {
		case "missing", "null":
			row.inputsRead = true
		case "object":
			row.inputsRead = true
			row.gating = gatingInputs(d.Token, d.PRURL)
		}
		if err := visit(row); err != nil {
			return err
		}
	}
	if err := cur.Err(); err != nil {
		return fmt.Errorf("read %s: %w", colRuns, err)
	}
	return nil
}

// drainMatch narrows a Mongo read to the runs drains keeps.
func drainMatch() bson.D {
	return bson.D{{Key: "status", Value: bson.D{{Key: "$nin", Value: notDrainedStatuses()}}}}
}

// runTally accumulates a run item: the count, its split by status, the
// runs it names and the fingerprint of every run it read.
type runTally struct {
	fp        *migrate.Fingerprint
	count     int64
	breakdown map[string]int64
	refs      []string
}

func newRunTally(id string) *runTally {
	return &runTally{fp: migrate.NewFingerprint(id), breakdown: map[string]int64{}}
}

func (t *runTally) add(r runRow, ref bool) {
	t.count++
	t.breakdown[statusKey(r.status)]++
	if ref {
		t.refs = append(t.refs, r.id)
	}
}

func (t *runTally) census() migrate.ItemCensus {
	return migrate.ItemCensus{Applies: true, Fingerprint: t.fp.Sum(), Count: t.count, Breakdown: t.breakdown, Refs: t.refs}
}

// runsToDrain counts the runs the cut must drain, by status.
type runsToDrain struct{}

func (runsToDrain) ID() string   { return "runs-to-drain" }
func (runsToDrain) Version() int { return 1 }
func (runsToDrain) Summary() string {
	return "runs the cut must drain: every run not terminal, and the failed_resumable runs an operator may still resume"
}

func (i runsToDrain) Census(ctx context.Context, src migrate.Source) (migrate.ItemCensus, error) {
	t := newRunTally(i.ID())
	err := eachRun(ctx, src, drainMatch(), func(r runRow) error {
		if !drains(r.status) {
			return nil
		}
		t.fp.Add(r.id, string(r.status))
		t.add(r, false)
		return nil
	})
	if err != nil {
		return migrate.ItemCensus{}, err
	}
	return t.census(), nil
}

// humanQueue counts the runs someone owes an answer or a resume
// (TierHumanQueue: amendment A5, decision C on #4375): the queue must be at
// zero, exported or exempted by name before the cut, since v8 refuses every
// pre-epoch resume.
type humanQueue struct{}

func (humanQueue) ID() string   { return "human-queue" }
func (humanQueue) Version() int { return 2 }
func (humanQueue) Summary() string {
	return "runs waiting on a human (paused_waiting_human) or an operator resume (paused_operator, failed_resumable): zero, exported or exempted before the cut"
}

func (i humanQueue) Census(ctx context.Context, src migrate.Source) (migrate.ItemCensus, error) {
	t := newRunTally(i.ID())
	err := eachRun(ctx, src, bson.D{{Key: "status", Value: bson.D{{Key: "$in", Value: statusesIn(TierHumanQueue)}}}}, func(r runRow) error {
		if !inTier(r.status, TierHumanQueue) {
			return nil
		}
		t.fp.Add(r.id, string(r.status))
		t.add(r, true)
		return nil
	})
	if err != nil {
		return migrate.ItemCensus{}, err
	}
	return t.census(), nil
}

// cancelledRuns counts the cancelled runs (TierCancelled, decision C on
// #4375) by why they ended: a cancelled run is resumable in v7, and v8
// refuses every pre-epoch resume (L6-14), so each is a loss the v8
// migration page names. No one owes it a resume, so it is not gated; its
// refs list every cancelled run, in id order, for L6-14.
type cancelledRuns struct{}

func (cancelledRuns) ID() string   { return "cancelled-runs" }
func (cancelledRuns) Version() int { return 1 }
func (cancelledRuns) Summary() string {
	return "cancelled runs by end reason (a pull-request-closed message counts as pr_closed): resumable in v7, lost at the cut; listed for L6-14, not gated"
}

func (i cancelledRuns) Census(ctx context.Context, src migrate.Source) (migrate.ItemCensus, error) {
	t := newRunTally(i.ID())
	err := eachRun(ctx, src, bson.D{{Key: "status", Value: bson.D{{Key: "$in", Value: statusesIn(TierCancelled)}}}}, func(r runRow) error {
		if !inTier(r.status, TierCancelled) {
			return nil
		}
		key := endReasonKey(r.endReason, r.runErr)
		t.fp.Add(r.id, string(r.status), key)
		t.count++
		t.breakdown[key]++
		t.refs = append(t.refs, r.id)
		return nil
	})
	if err != nil {
		return migrate.ItemCensus{}, err
	}
	return t.census(), nil
}

// forgeGatedRuns counts the runs to drain that owe a pull request its
// merge-gate status.
type forgeGatedRuns struct{}

func (forgeGatedRuns) ID() string   { return "forge-gated-runs" }
func (forgeGatedRuns) Version() int { return 1 }
func (forgeGatedRuns) Summary() string {
	return "runs to drain holding a forge publish grant on a pull request: each owes the pull request its merge-gate status"
}

func (i forgeGatedRuns) Census(ctx context.Context, src migrate.Source) (migrate.ItemCensus, error) {
	t := newRunTally(i.ID())
	var unread int64
	err := eachRun(ctx, src, drainMatch(), func(r runRow) error {
		if !drains(r.status) {
			return nil
		}
		switch {
		case !r.inputsRead:
			t.fp.Add(r.id, string(r.status), "inputs-unread")
			unread++
		case r.gating:
			t.fp.Add(r.id, string(r.status), "gating")
			t.add(r, true)
		}
		return nil
	})
	if err != nil {
		return migrate.ItemCensus{}, err
	}
	c := t.census()
	if unread > 0 {
		c.Breakdown["inputs-unread"] = unread
		c.Notes = append(c.Notes, fmt.Sprintf("%d runs to drain carry exact-format inputs the census does not decode: whether they gate a pull request is not counted", unread))
	}
	return c, nil
}

// dlqParkedRuns counts the runs the queue parked on a dead-letter stream.
type dlqParkedRuns struct{}

func (dlqParkedRuns) ID() string   { return "dlq-parked-runs" }
func (dlqParkedRuns) Version() int { return 1 }
func (dlqParkedRuns) Summary() string {
	return "runs the queue parked on a dead-letter stream (failure code " + string(store.FailureDLQParked) + "): the store's side of the DLQ export"
}

func (i dlqParkedRuns) Census(ctx context.Context, src migrate.Source) (migrate.ItemCensus, error) {
	t := newRunTally(i.ID())
	err := eachRun(ctx, src, bson.D{{Key: "failure_code", Value: string(store.FailureDLQParked)}}, func(r runRow) error {
		if r.failureCode != store.FailureDLQParked {
			return nil
		}
		t.fp.Add(r.id, string(r.status))
		t.add(r, true)
		return nil
	})
	if err != nil {
		return migrate.ItemCensus{}, err
	}
	c := t.census()
	c.Notes = append(c.Notes, "the dead-letter streams themselves are not read here: read the shared one with `"+DLQReadCommand+"`, again with cursor=<next_cursor> until next_cursor is 0 (one page per call), and each dedicated pool's with "+DLQPoolQuery+" in the query")
	return c, nil
}

// RunDocument is one run document as the census of exact births reads it
// (pkg/migrate/steps/exactbirths, ADR-181 D6): its status, its data header,
// when it was last written, and whether the run is deleted.
type RunDocument struct {
	ID     string
	Status store.RunStatus
	// Format and Protocol are the run's data header as the store's own
	// parser reads it (store.RunDataHeaderFromJSON, RunDataHeaderFromBSON):
	// format_version 0 and 1 both read as the legacy format.
	Format   store.ValueFormat
	Protocol store.RunDataProtocol
	// UpdatedAt is the run's updated_at, in UTC; zero when it records none.
	UpdatedAt time.Time
	// Tombstoned: the run is deleted as the store reads it (its directory
	// holds the deletion marker, or LoadRun decodes a deletion mark from its
	// document) and its document is still there.
	Tombstoned bool
}

// Premature reports whether d records what only a store the exact-births
// step migrated may hold: the exact format or the incarnation protocol,
// either one alone (format 2 × protocol 0, format 1 × protocol 1).
func (d RunDocument) Premature() bool {
	return d.Format != store.LegacyValueFormat || d.Protocol != store.HistoricalRunData
}

// EachRunDocument visits every run document of the source in id order,
// tombstoned ones included: on a filesystem store the run.json of each run
// directory, a deleted run's directory included when its delete left the
// document behind; on Mongo every document of the runs collection, deleted_at
// or not. A source that is not a run store is refused, as every run item
// refuses it, and so is a document whose header or updated_at does not read:
// the census never counts a document it could not judge.
func EachRunDocument(ctx context.Context, src migrate.Source, visit func(RunDocument) error) error {
	return WalkRunDocuments(ctx, src, visit, nil)
}

// WalkRunDocuments visits the same documents as EachRunDocument. When
// orphan is supplied, the same walk also reports filesystem directories
// with records but no run.json, in run order. It passes the directory's
// ID and the first remaining record name, without opening that record.
func WalkRunDocuments(ctx context.Context, src migrate.Source, visit func(RunDocument) error, orphan func(id, entry string) error) error {
	switch src.Backend {
	case migrate.BackendFS:
		return walkFSRunDirs(ctx, src.FS, orphan, func(d fsRunDir) error {
			if d.doc == nil {
				return nil
			}
			updated, err := fsUpdatedAt(d.id, d.doc.updatedAt)
			if err != nil {
				return err
			}
			return visit(RunDocument{ID: d.id, Status: d.doc.status, Format: d.doc.format, Protocol: d.doc.protocol,
				UpdatedAt: updated, Tombstoned: d.deleted})
		})
	case migrate.BackendMongo:
		return readMongoRunDocuments(ctx, src.Mongo, visit)
	}
	return fmt.Errorf("unknown store backend %q", src.Backend)
}

// fsUpdatedAt reads a run document's updated_at as written: absent and null
// read as zero.
func fsUpdatedAt(id string, raw json.RawMessage) (time.Time, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return time.Time{}, nil
	}
	var at time.Time
	if err := json.Unmarshal(raw, &at); err != nil {
		return time.Time{}, fmt.Errorf("run %s: read its updated_at: %w", id, err)
	}
	return at.UTC(), nil
}

// mongoRunDocument is what the census of exact births decodes of a whole run
// document: its status and deletion mark under the keys and Go types
// store.Run decodes them into, and its updated_at as stored.
type mongoRunDocument struct {
	Status    store.RunStatus `bson:"status"`
	UpdatedAt bson.RawValue   `bson:"updated_at"`
	DeletedAt *time.Time      `bson:"deleted_at"`
}

// readMongoRunDocuments reads every document of the runs collection, the
// deleted ones included, in id order, and judges each whole document as
// stored (MongoRunDocument).
func readMongoRunDocuments(ctx context.Context, db *migrate.ReadDB, visit func(RunDocument) error) error {
	runs, err := mongoRuns(ctx, db)
	if err != nil {
		return err
	}
	cur, err := runs.Find(ctx, bson.D{}, options.Find().SetSort(bson.D{{Key: "_id", Value: 1}}))
	if err != nil {
		return fmt.Errorf("read %s: %w", colRuns, err)
	}
	defer func() { _ = cur.Close(ctx) }()
	for cur.Next(ctx) {
		d, err := MongoRunDocument(ctx, cur.Current)
		if err != nil {
			return err
		}
		if err := visit(d); err != nil {
			return err
		}
	}
	if err := cur.Err(); err != nil {
		return fmt.Errorf("read %s: %w", colRuns, err)
	}
	return nil
}

// MongoRunDocument judges one whole document of the runs collection, raw as
// stored, the way LoadRun reads it: its data header through the store's
// parser (store.RunDataHeaderFromBSON), which refuses a duplicate or
// noncanonical header key, and its status and deletion mark through the
// driver's struct decode, LoadRun's decode of a legacy record. That decode
// reads a key in another ASCII case as the same field, lets the last entry
// of a repeated key win, and reads a deletion mark of null or undefined as
// no mark. A format-2 record is premature whatever its deletion mark. A
// document whose header, status, deletion mark or updated_at does not read
// is refused.
func MongoRunDocument(ctx context.Context, raw bson.Raw) (RunDocument, error) {
	header, err := store.RunDataHeaderFromBSON(ctx, raw)
	if err != nil {
		return RunDocument{}, fmt.Errorf("a %s document (%s): read its data header: %w", colRuns, raw.Lookup("_id"), err)
	}
	var d mongoRunDocument
	if err := bson.Unmarshal(raw, &d); err != nil {
		return RunDocument{}, fmt.Errorf("run %s: decode its %s document: %w", header.RunID, colRuns, err)
	}
	var updated time.Time
	switch d.UpdatedAt.Type {
	case 0, bson.TypeNull:
	case bson.TypeDateTime:
		updated = d.UpdatedAt.Time().UTC()
	default:
		return RunDocument{}, fmt.Errorf("run %s: its updated_at is a BSON %s, not a date", header.RunID, d.UpdatedAt.Type)
	}
	return RunDocument{ID: header.RunID, Status: d.Status, Format: header.Format, Protocol: header.Protocol,
		UpdatedAt: updated, Tombstoned: d.DeletedAt != nil}, nil
}
