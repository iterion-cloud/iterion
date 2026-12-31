package exactbirths

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/iterion-cloud/iterion/pkg/migrate"
	"github.com/iterion-cloud/iterion/pkg/migrate/preflight"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/blob"
)

// The Mongo collections of the incarnation run-data protocol (ADR-181 D7),
// named as pkg/store/mongo names them (stream_namespace.go,
// inbox_namespace.go). The census reads each by its name, which is what
// holds each one to a table of the org purge's completeness gate
// (pkg/cloud/orgsweep).
const (
	colRunDataEvents       = "run_data_v1_events"
	colRunDataLogs         = "run_data_v1_logs"
	colRunDataSeq          = "run_data_v1_seq"
	colRunDataPlans        = "run_data_v1_plans"
	colRunDataNotes        = "run_data_v1_notes"
	colRunDataUserMessages = "run_data_v1_user_messages"
)

// runDataNamePrefix starts the name of every incarnation run-data
// collection: one the database holds under it that the census does not read
// by name refuses the census, whatever it holds.
const runDataNamePrefix = "run_data_v1_"

// bucketKeyLimit bounds what the census lists under each root of the
// object-storage bucket only an exact run writes (blob.ExactRoots): the first
// keys, which its refusal names, and whether more follow. One key under a
// root refuses the census.
const bucketKeyLimit = 20

// ErrNotDrained is the census's refusal: the store holds what the flip must
// not find (NotDrainedError names it).
var ErrNotDrained = errors.New("exactbirths: the store is not drained")

// OffenderKind is what kind of record keeps the census from passing.
type OffenderKind string

const (
	// OffenderRun is a live run the cut strands (preflight.HeldAtExactBirths):
	// not terminal, or resumable, but not cancelled.
	OffenderRun OffenderKind = "run"
	// OffenderPrematureRun is a run document of the exact format or the
	// incarnation protocol, either one alone, a deleted run's included.
	OffenderPrematureRun OffenderKind = "premature-run"
	// OffenderRunDir is a filesystem run directory whose records have no
	// run document to establish their format.
	OffenderRunDir OffenderKind = "run-dir"
	// OffenderRunData is incarnation run data: an entry under the
	// filesystem store's .run-data-v1, a document of a run_data_v1_*
	// collection, or such a collection the census does not read by name.
	OffenderRunData OffenderKind = "run-data"
	// OffenderStream is a run or dead-letter stream of the queue holding a
	// message.
	OffenderStream OffenderKind = "stream"
	// OffenderObject is a root of the object-storage bucket that only an
	// exact run writes (blob.ExactRoots: run-data-v1/, the incarnation run
	// data, and the format-2 roots) holding an object, a deleted run's or an
	// orphan's included.
	OffenderObject OffenderKind = "object"
)

// Offender is one record the census refuses.
type Offender struct {
	Kind OffenderKind `json:"kind"`
	// Name identifies a run or directory, the run data's path or
	// collection, the stream, or the bucket's root.
	Name string `json:"name"`
	// Detail says what the census found: the run's status, its format and
	// protocol, a count of entries, documents or messages, the keys listed.
	Detail string `json:"detail"`
}

func (o Offender) String() string {
	if o.Kind == OffenderRunDir {
		// Directory names need not be valid run IDs.
		return fmt.Sprintf("%s %q (%s)", o.Kind, o.Name, o.Detail)
	}
	return fmt.Sprintf("%s %s (%s)", o.Kind, o.Name, o.Detail)
}

// NotDrainedError is the census's refusal of a store that is not drained,
// naming every offender in the order the census read them: runs in id
// order, then run data, then streams in name order, then the bucket's roots
// in the order of blob.ExactRoots.
type NotDrainedError struct {
	Offenders []Offender
}

func (e *NotDrainedError) Error() string {
	parts := make([]string, len(e.Offenders))
	for i, o := range e.Offenders {
		parts[i] = o.String()
	}
	return fmt.Sprintf("exactbirths: the store is not drained, %d offender(s): %s; drain or end every live run but a cancelled one, export and discard the dead-letter streams, empty the bucket's exact roots, and take the census again with an empty fleet registry",
		len(e.Offenders), strings.Join(parts, "; "))
}

// Is makes errors.Is(err, ErrNotDrained) hold.
func (e *NotDrainedError) Is(target error) bool { return target == ErrNotDrained }

// surveyed is what one census read.
type surveyed struct {
	fingerprint string
	offenders   []Offender
	notes       []string
}

// survey reads every run document, any filesystem records missing their
// document, the incarnation run data and, on Mongo, the queue and bucket.
func survey(ctx context.Context, src migrate.Source) (surveyed, error) {
	var out surveyed
	fp := migrate.NewFingerprint(StepID)
	var runs, cancelled int64
	var latest time.Time
	err := preflight.WalkRunDocuments(ctx, src, func(d preflight.RunDocument) error {
		runs++
		if d.UpdatedAt.After(latest) {
			latest = d.UpdatedAt
		}
		if d.Premature() {
			detail := fmt.Sprintf("format %d × protocol %d", d.Format, d.Protocol)
			if d.Tombstoned {
				detail += ", deleted"
			}
			out.offenders = append(out.offenders, Offender{Kind: OffenderPrematureRun, Name: d.ID, Detail: detail})
		}
		if d.Tombstoned {
			return nil
		}
		switch {
		case preflight.HeldAtExactBirths(d.Status):
			out.offenders = append(out.offenders, Offender{Kind: OffenderRun, Name: d.ID, Detail: statusDetail(d.Status)})
		case d.Status == store.RunStatusCancelled:
			cancelled++
		}
		return nil
	}, func(id, entry string) error {
		out.offenders = append(out.offenders, Offender{
			Kind: OffenderRunDir, Name: id,
			Detail: fmt.Sprintf("cannot determine the run format, no readable %s, found %q", store.FSRunDocument, entry),
		})
		return nil
	})
	if err != nil {
		return surveyed{}, fmt.Errorf("exactbirths: read the run documents: %w", err)
	}
	fp.Add("runs", strconv.FormatInt(runs, 10))
	if latest.IsZero() {
		fp.Add("updated_at", "")
	} else {
		fp.Add("updated_at", latest.UTC().Format(time.RFC3339Nano))
	}
	if cancelled > 0 {
		out.notes = append(out.notes, fmt.Sprintf("%d cancelled run(s) pass: nobody owes a cancelled run a resume, and the cancelled-runs census item lists each for the typed refusal of a pre-epoch resume (L6-14)", cancelled))
	}

	data, err := runData(ctx, src)
	if err != nil {
		return surveyed{}, err
	}
	out.offenders = append(out.offenders, data...)

	switch src.Backend {
	case migrate.BackendFS:
		out.notes = append(out.notes, "queue streams: not applicable to a filesystem store, where no queue holds a run",
			"object-storage bucket: not applicable to a filesystem store, which keeps its run data in its root")
	case migrate.BackendMongo:
		streams, notes, err := queueStreams(ctx, src.Queue, fp)
		if err != nil {
			return surveyed{}, err
		}
		out.offenders = append(out.offenders, streams...)
		out.notes = append(out.notes, notes...)
		objects, notes, err := bucketObjects(ctx, src, fp)
		if err != nil {
			return surveyed{}, err
		}
		out.offenders = append(out.offenders, objects...)
		out.notes = append(out.notes, notes...)
	}
	out.fingerprint = fp.Sum()
	return out, nil
}

// statusDetail names a held run's status, an empty one included.
func statusDetail(s store.RunStatus) string {
	if s == "" {
		return "no status"
	}
	return string(s)
}

// runData names the incarnation run data the store holds: on a filesystem
// store each entry under store.FSRunDataDir, down to the run directories
// (f<format>/<run id>); on Mongo each run_data_v1_* collection holding a
// document, with its count, and each one the census does not read by name.
func runData(ctx context.Context, src migrate.Source) ([]Offender, error) {
	switch src.Backend {
	case migrate.BackendFS:
		return fsRunData(ctx, src.FS)
	case migrate.BackendMongo:
		return mongoRunData(ctx, src.Mongo)
	}
	return nil, fmt.Errorf("exactbirths: unknown store backend %q", src.Backend)
}

func fsRunData(ctx context.Context, fsys fs.FS) ([]Offender, error) {
	top, err := fs.ReadDir(fsys, store.FSRunDataDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("exactbirths: read %s: %w", store.FSRunDataDir, err)
	}
	var out []Offender
	for _, e := range top {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		p := path.Join(store.FSRunDataDir, e.Name())
		if !e.IsDir() {
			out = append(out, Offender{Kind: OffenderRunData, Name: p, Detail: "an entry of the protocol-1 run data root"})
			continue
		}
		runs, err := fs.ReadDir(fsys, p)
		if err != nil {
			return nil, fmt.Errorf("exactbirths: read %s: %w", p, err)
		}
		if len(runs) == 0 {
			out = append(out, Offender{Kind: OffenderRunData, Name: p + "/", Detail: "an empty format directory of the protocol-1 run data root"})
			continue
		}
		for _, r := range runs {
			out = append(out, Offender{Kind: OffenderRunData, Name: path.Join(p, r.Name()), Detail: "protocol-1 run data"})
		}
	}
	return out, nil
}

func mongoRunData(ctx context.Context, db *migrate.ReadDB) ([]Offender, error) {
	read := map[string]*migrate.ReadCollection{
		colRunDataEvents:       db.Collection(colRunDataEvents),
		colRunDataLogs:         db.Collection(colRunDataLogs),
		colRunDataSeq:          db.Collection(colRunDataSeq),
		colRunDataPlans:        db.Collection(colRunDataPlans),
		colRunDataNotes:        db.Collection(colRunDataNotes),
		colRunDataUserMessages: db.Collection(colRunDataUserMessages),
	}
	names, err := db.ListCollectionNames(ctx, bson.D{{Key: "name", Value: bson.Regex{Pattern: "^" + regexp.QuoteMeta(runDataNamePrefix)}}})
	if err != nil {
		return nil, fmt.Errorf("exactbirths: list the %s* collections: %w", runDataNamePrefix, err)
	}
	slices.Sort(names)
	var out []Offender
	for _, name := range names {
		coll, known := read[name]
		if !known {
			out = append(out, Offender{Kind: OffenderRunData, Name: name,
				Detail: "a collection of the incarnation run-data protocol this binary does not read: the census cannot vouch for it"})
			continue
		}
		n, err := coll.CountDocuments(ctx, bson.D{})
		if err != nil {
			return nil, fmt.Errorf("exactbirths: count %s: %w", name, err)
		}
		if n > 0 {
			out = append(out, Offender{Kind: OffenderRunData, Name: name, Detail: fmt.Sprintf("%d document(s)", n)})
		}
	}
	return out, nil
}

// queueStreams reads the queue's run and dead-letter streams once, folds
// each stream's last sequence and each absent shared stream into fp, and
// names every stream holding a message. A Mongo store with no reader bound
// is refused: an unread queue is never an empty one.
func queueStreams(ctx context.Context, q migrate.QueueReader, fp *migrate.Fingerprint) ([]Offender, []string, error) {
	if q == nil {
		return nil, nil, errors.New("exactbirths: no queue reader is bound: the census of a Mongo store reads the run and dead-letter streams (`iterion migrate epoch` binds the queue's drain reader for this step, migrate.Handles.WithQueue)")
	}
	streams, absent, err := q.QueueStreams(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("exactbirths: read the queue's run and dead-letter streams: %w", err)
	}
	streams = slices.Clone(streams)
	slices.SortFunc(streams, func(a, b migrate.QueueStream) int { return strings.Compare(a.Name, b.Name) })
	absent = slices.Clone(absent)
	slices.Sort(absent)
	var out []Offender
	for _, s := range streams {
		kind := "run"
		if s.DeadLetter {
			kind = "dead-letter"
		}
		fp.Add("stream", s.Name, kind, strconv.FormatUint(s.LastSeq, 10))
		if s.Messages > 0 {
			out = append(out, Offender{Kind: OffenderStream, Name: s.Name, Detail: fmt.Sprintf("%s stream, %d message(s)", kind, s.Messages)})
		}
	}
	for _, name := range absent {
		fp.Add("absent", name)
	}
	var notes []string
	if len(absent) > 0 {
		notes = append(notes, fmt.Sprintf("queue stream(s) %s: not on the broker, nothing is queued there", strings.Join(absent, ", ")))
	}
	return out, notes, nil
}

// bucketObjects lists the first keys, at most bucketKeyLimit, under each root
// of the object-storage bucket only an exact run writes (blob.ExactRoots),
// folds the bucket's name and what it read under each root into fp, and names
// every root holding an object with the keys it listed. A Mongo store with
// no lister bound is refused, unless the configuration names no bucket
// (Source.NoBucket), which a note says: an unread bucket is never an empty
// one, and a listing that fails, or answers what was not asked, refuses the
// census with its error.
func bucketObjects(ctx context.Context, src migrate.Source, fp *migrate.Fingerprint) ([]Offender, []string, error) {
	if src.Bucket == nil {
		if src.NoBucket == "" {
			return nil, nil, errors.New("exactbirths: no bucket lister is bound: the census of a Mongo store lists the object-storage bucket under the roots only an exact run writes (`iterion migrate epoch` binds the bucket's lister for this step, migrate.Handles.WithBucket, or records that the configuration names none, migrate.Handles.WithoutBucket)")
		}
		fp.Add("bucket", "none", src.NoBucket)
		return nil, []string{fmt.Sprintf("object-storage bucket: none configured (%s), so no object is listed", src.NoBucket)}, nil
	}
	name := src.Bucket.Bucket()
	fp.Add("bucket", name)
	roots := blob.ExactRoots()
	var out []Offender
	for _, root := range roots {
		keys, more, err := src.Bucket.ListPrefix(ctx, root, bucketKeyLimit)
		if err != nil {
			return nil, nil, fmt.Errorf("exactbirths: list the bucket %s under %s: %w", name, root, err)
		}
		if len(keys) > bucketKeyLimit {
			return nil, nil, fmt.Errorf("exactbirths: list the bucket %s under %s: %d keys listed, %d asked for", name, root, len(keys), bucketKeyLimit)
		}
		if more && len(keys) == 0 {
			return nil, nil, fmt.Errorf("exactbirths: list the bucket %s under %s: more keys follow, none listed", name, root)
		}
		keys = slices.Sorted(slices.Values(keys))
		for _, k := range keys {
			if !strings.HasPrefix(k, root) {
				return nil, nil, fmt.Errorf("exactbirths: list the bucket %s under %s: the listing answered a key outside it", name, root)
			}
		}
		fp.Add(append([]string{"root", root, strconv.FormatBool(more)}, keys...)...)
		if len(keys) == 0 {
			continue
		}
		detail := fmt.Sprintf("%d object(s): %s", len(keys), strings.Join(keys, ", "))
		if more {
			detail = fmt.Sprintf("the first %d object(s): %s, and more", len(keys), strings.Join(keys, ", "))
		}
		out = append(out, Offender{Kind: OffenderObject, Name: root, Detail: detail})
	}
	var notes []string
	if len(out) == 0 {
		notes = append(notes, fmt.Sprintf("object-storage bucket %s: no object under %s", name, strings.Join(roots, ", ")))
	}
	return out, notes, nil
}
