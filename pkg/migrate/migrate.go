// Package migrate is the data-migration runner: every persisted-data
// migration is a registered Step of one runner, and a ledger records what
// each step counted, changed and left behind.
//
// The contract a step signs:
//
//   - Census reads, never writes. It receives a read-only Source and
//     returns the fingerprint of the snapshot it saw and the number of
//     records it would change. The fingerprint is the step's identity of
//     that snapshot: the same data yields the same fingerprint, a change
//     to a record the step would touch yields a different one.
//   - Apply changes the records and receives the count the census
//     recorded. It refuses (CountMismatchError) when the records it finds
//     do not number expected, and it is idempotent: a record already
//     migrated is not a record to change, so an Apply that is killed and
//     run again converges.
//   - Verify reads, never writes, and returns how many records still need
//     the step: zero means done.
//
// The runner adds the guarantees no single step can give itself: Apply
// runs only after a census of the same snapshot (the fingerprint is
// re-taken and compared before any write), the ledger transition that
// authorises it is a compare-and-swap on the entry's revision, state and
// census fingerprint, an interrupted Apply is resumable (--resume), a
// second Apply of a done step is a no-op recorded as such, and a step
// that needs a compiled capability refuses to apply on a binary that
// lacks it. A step whose records only some stores hold implements Scoped:
// on another store it is reported not applicable and recorded nowhere. A
// step with an AppliedNotes(changed int64) []string method adds its notes
// to the report of an apply that changed records.
//
// A census item (CensusItem) is a count with no apply: it reads the same
// read-only Source, the runner reports it beside the steps' censuses
// (Runner.CensusItems) and records nothing, so a cut's preflight is
// repeated as often as needed without touching the store or the ledger.
//
// The ledger has two twins behind one Ledger interface and one contract
// suite (pkg/migrate/migratetest): the JSON file under a filesystem store
// root (FSLedger) and the schema_migrations collection
// (pkg/store/mongo.SchemaMigrations). CheckFloor reads it at boot: the
// server and every runner pod refuse to start on a ledger that records a
// step this binary does not know, a step whose capability it lacks, a
// state it does not know, or a boot-required step not applied. The entry of
// a step whose apply writes only the ledger (Abortable) can be removed while
// it is censused or applying (Runner.Abort): a compare-and-delete that
// records who aborted beside the ledger (Remover, AbortRecord), never in it.
package migrate

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"reflect"
	"time"

	"go.mongodb.org/mongo-driver/v2/mongo"

	"github.com/iterion-cloud/iterion/pkg/secrets"
)

// Step is one registered data migration. Implementations are stateless
// values: every handle they touch arrives through Source or Target, which
// is what keeps Census and Verify on the read-only side.
type Step interface {
	// ID is the step's stable identity, the ledger key. It never changes
	// once a binary carrying it has shipped.
	ID() string
	// Summary is one line an operator reads in the census report.
	Summary() string
	// Requirements declares what the binary must carry for Apply to run
	// and whether the boot floor waits for the step.
	Requirements() Requirements
	// Census counts the records Apply would change and fingerprints the
	// snapshot it read.
	Census(ctx context.Context, src Source) (Census, error)
	// Apply changes the records. expected is the count the authorising
	// census recorded; a live count that differs is refused with a
	// CountMismatchError before any write. It returns how many records it
	// changed.
	Apply(ctx context.Context, dst Target, expected int64) (int64, error)
	// Verify returns how many records still need the step.
	Verify(ctx context.Context, src Source) (int64, error)
}

// Scoped is a Step whose records only some stores hold. On a backend it
// does not apply to, the runner reports it OutcomeNotApplicable with the
// reason, reads no record, never calls Census, Apply or Verify, and
// records nothing: a ledger entry authorises an apply, and a store that
// holds none of the records has nothing to authorise. A step that does not
// implement it applies to every backend. The boot floor does not read it:
// a step whose Requirements set Boot must apply to the Mongo store, the one
// the floor reads.
type Scoped interface {
	// AppliesTo reports whether backend b holds the records the step
	// migrates; when it does not, reason says why and names where the
	// records live instead.
	AppliesTo(b Backend) (applies bool, reason string)
}

// appliedNoter is a Step whose apply leaves the operator something to act
// on once it has changed records: a step that has an AppliedNotes method
// sees the notes it returns for the records changed join the apply's
// report, a failed apply's included. A step without one reports an apply
// by its count alone.
type appliedNoter interface {
	AppliedNotes(changed int64) []string
}

// censusBound is a Step whose apply writes only what the census that
// authorised it read: the runner calls ApplyCensused in place of Apply,
// with the bound of the live census it takes before the apply (Census.Bound,
// the census's Fingerprint when the step sets none) — on an --apply that
// census fingerprints as the one the ledger recorded, on a --resume it is
// the census the resume runs under — and the step refuses a store it reads
// otherwise with ErrSnapshotMoved, before any write. On a first --apply,
// such a refusal with no record changed returns the entry to censused, its
// Apply record the one it held before the claim (a first claim is undone
// whole, its apply-start and claim snapshot with it, so the entry reads as
// never claimed), unless the step tracks its activation
// (Requirements.TrackActivation): the census no longer authorises an
// apply, so --census and then --apply take the step again. On
// a --resume the entry stays applying. A step without one is held, past the
// runner's own fingerprint check, to the census's count alone.
type censusBound interface {
	ApplyCensused(ctx context.Context, dst Target, expected int64, bound string) (int64, error)
}

// appliesTo is the runner's reading of Scoped: whether s applies to b, and
// why not when it does not.
func appliesTo(s Step, b Backend) (bool, string) {
	sc, ok := s.(Scoped)
	if !ok {
		return true, ""
	}
	applies, reason := sc.AppliesTo(b)
	if !applies && reason == "" {
		reason = fmt.Sprintf("the step does not apply to the %s store", b)
	}
	return applies, reason
}

// PreApplier is an optional Step hook the runner calls before it records
// anything of an apply: on an --apply, once the live census matched the
// recorded one, and again on every --resume — each time BEFORE the claim
// swap (the ledger swap that records the apply: state applying, an Apply
// record, the step's capabilities). A PreApply that refuses leaves the
// ledger entry exactly as it was (censused with no Apply record on a first
// apply, applying on a resume) and the step's records untouched — it must
// write nothing any reader names — and the runner answers ErrPreApplyRefused wrapping the
// step's error, the report carrying the ledger's state. A PreApply that
// succeeds may write (what the apply then depends on, a snapshot it
// takes); the runner records nothing of that write but the opaque id the
// step answers for it (empty: none), and a later refusal of the claim swap
// leaves the write in place, so such a write must be one a rerun can take
// again.
//
// The id is bound to the claim: the claim swap records it on the entry
// (Entry.ClaimSnapshot), in the same compare-and-set that records the
// apply, so of two runners racing an --apply the one that loses the swap
// records nothing and the recorded id names exactly the snapshot the
// winner took. Only the step's first claim sets it: a later claim after a
// re-census, a --resume and a --verify never replace it (a resume records
// its own only on an entry that holds none); every claim's id is also on
// its apply-start event, except a first claim the runner undoes on a moved
// snapshot (returnToCensus), which takes its apply-start and snapshot id
// with it. A step whose Apply depends on the check keeps it
// in Apply too: PreApply is the gate that keeps the ledger from
// contracting on a refused apply, not a substitute for the step's own
// refusal.
type PreApplier interface {
	PreApply(ctx context.Context, dst Target) (snapshot string, err error)
}

// Requirements is what a step asks of the binary that runs it.
type Requirements struct {
	// Capabilities the binary must compile in before Apply (or a resume)
	// may run. The ledger records them with the apply, and the boot floor
	// refuses a binary missing one of them once the step is applying or
	// applied, or censused after an apply: data written under a capability
	// is unreadable without it.
	Capabilities []string `json:"capabilities,omitempty"`
	// RequiresApplied names earlier steps whose apply records must be
	// visible at majority before this step can be censused or claimed.
	RequiresApplied []string `json:"requires_applied,omitempty"`
	// TrackActivation preserves when the store first confirmed that a
	// majority held the claim, separately from when the claim was made.
	TrackActivation bool `json:"track_activation,omitempty"`
	// Boot makes the boot floor refuse a server or a runner until the step
	// is applied.
	Boot bool `json:"boot,omitempty"`
	// ExplicitOnly excludes the step from every unnamed run. The boot
	// floor still knows its ID and capabilities.
	ExplicitOnly bool `json:"explicit_only,omitempty"`
	// StableCohort counts a fixed population, including records Apply has
	// already changed. A resume must still match the original census.
	StableCohort bool `json:"stable_cohort,omitempty"`
	// FleetGuard checks every live server and runner at census and claim.
	FleetGuard bool `json:"fleet_guard,omitempty"`
	// FleetEmpty holds the step to an empty fleet registry: no server and no
	// runner record, draining ones included. Its census reads the registry
	// once. Its claim (the first, a retry from the same census, one after a
	// re-census) and the resume of a claim whose acknowledgement was never
	// recorded watch it over 2*ClockSkew, every member seen a refusal that
	// names it; the resume of an acknowledged claim reads it once. A Mongo
	// store with no registry bound is refused. A filesystem store has no
	// fleet: the rule does not apply there and the report says so, and the
	// census, the live census and the claim swap run under the ledger's own
	// cross-process lock instead, held once (ExclusiveLedger). The registry
	// refuses it beside FleetGuard, which requires a live server.
	FleetEmpty bool `json:"fleet_empty,omitempty"`
	// QueueDrain declares that the step's census reads the queue's run and
	// dead-letter streams through Source.Queue. `iterion migrate epoch` binds
	// the queue's read-only drain reader (Handles.WithQueue) for such a step
	// on a Mongo store, at census, apply and resume; the step refuses a Mongo
	// census with no reader bound. A filesystem store has no queue.
	QueueDrain bool `json:"queue_drain,omitempty"`
	// BucketScan declares that the step's census lists the object-storage
	// bucket through Source.Bucket. `iterion migrate epoch` binds the
	// bucket's read-only lister (Handles.WithBucket) for such a step on a
	// Mongo store, at census, apply and resume, or records that the
	// configuration names no bucket (Handles.WithoutBucket); the step refuses
	// a Mongo census with neither. A filesystem store has no bucket.
	BucketScan bool `json:"bucket_scan,omitempty"`
}

// Abortable is a Step whose apply writes nothing beyond its own ledger
// entry, so removing that entry while it is censused or applying returns the
// store to where it stood before the census (ADR-181 D6). Runner.Abort
// removes the entry of such a step alone, by a compare-and-delete that
// records the abort (Remover). A step whose apply writes records is rolled
// back by restoring the dump taken before the window, never by an abort.
type Abortable interface {
	// ApplyWritesOnlyTheLedger declares the property; the runner never calls
	// it.
	ApplyWritesOnlyTheLedger()
}

// Census is what a step's census observed.
type Census struct {
	// Fingerprint identifies the snapshot the census read. Never empty.
	Fingerprint string `json:"fingerprint"`
	// Bound is the digest a census-bound step's apply is held to
	// (ApplyCensused): the part of the snapshot its writes depend on, so a
	// change to a record it never writes does not refuse it. Empty means the
	// Fingerprint. The ledger records the Fingerprint alone: the runner
	// hands ApplyCensused the Bound of the live census it takes before the
	// apply, which on an --apply fingerprints as the recorded one.
	Bound string `json:"bound,omitempty"`
	// Count is the number of records Apply would change. Never negative.
	Count int64 `json:"count"`
	// Notes are signals for the operator: records the step will not
	// change but someone should look at. Recorded with the census.
	Notes []string `json:"notes,omitempty"`
	// Cutoff, set by an AsOfCensus step's census, is the instant (on the
	// store's clock) before which the census counted records: recorded with
	// the census (CensusRecord.Cutoff) and handed back to the live census
	// of the --apply and the --resume it authorises.
	Cutoff time.Time `json:"cutoff,omitzero"`
}

// AsOfCensus is a Step whose census counts — and fingerprints — only the
// records written before a cutoff it takes on the store's clock (its own
// skew bound before the census), so a record written after the census
// (an account signing up) does not move what an --apply finds. The runner
// records the cutoff with the census (CensusRecord.Cutoff) and hands that
// recorded cutoff — never a new one — to the live census of an --apply
// and of a --resume (CensusAsOf) and to the apply (ApplyAsOf), which
// checks its count against the records written before the cutoff and
// changes every record that needs the step, whatever its age; Verify
// counts them all. A census recorded without a cutoff is honoured as
// before (Census, Apply).
type AsOfCensus interface {
	CensusAsOf(ctx context.Context, src Source, cutoff time.Time) (Census, error)
	ApplyAsOf(ctx context.Context, dst Target, expected int64, cutoff time.Time) (int64, error)
}

func (c Census) validate(stepID string) error {
	if c.Fingerprint == "" {
		return fmt.Errorf("migrate: step %s: census returned an empty fingerprint", stepID)
	}
	if c.Count < 0 {
		return fmt.Errorf("migrate: step %s: census returned a negative count %d", stepID, c.Count)
	}
	return nil
}

// Backend names the kind of store a runner migrates.
type Backend string

const (
	// BackendFS is a filesystem run store (a local .iterion root).
	BackendFS Backend = "fs"
	// BackendMongo is the cloud Mongo database.
	BackendMongo Backend = "mongo"
)

// Source is the read-only view Census and Verify receive. Exactly one of FS
// and Mongo is set, the one of the runner's backend. None carries a write
// path: FS opens every file read-only, Mongo refuses any write, Queue lists
// and reads streams and Bucket lists keys.
type Source struct {
	Backend Backend
	// FS is the store root as a read-only file system confined to it.
	FS fs.FS
	// Mongo is the database behind a read-only handle.
	Mongo *ReadDB
	// Queue reads the queue's run and dead-letter streams, for a step that
	// declares Requirements.QueueDrain (Handles.WithQueue); nil when none is
	// bound.
	Queue QueueReader
	// Bucket lists the keys of the object-storage bucket, for a step that
	// declares Requirements.BucketScan (Handles.WithBucket, which binds a
	// view carrying the two methods of BucketReader alone); nil when none is
	// bound.
	Bucket BucketReader
	// NoBucket says why the configuration names no object-storage bucket
	// (Handles.WithoutBucket): there is none to list. Empty when a lister is
	// bound, and when nothing is.
	NoBucket string
}

// BucketReader is the read-only view of the object-storage bucket
// (Source.Bucket): it lists keys, and reads, writes or deletes no object.
// The S3 blob client implements it (blob.PrefixLister); Handles.WithBucket
// hands a census the view bucketView makes of it, never the client.
type BucketReader interface {
	// Bucket names the bucket for a census's report and fingerprint: where
	// it is and its name, never a credential.
	Bucket() string
	// ListPrefix returns the first keys under prefix, in the order the
	// bucket lists them, at most limit (positive), and whether more keys
	// follow them.
	ListPrefix(ctx context.Context, prefix string, limit int) (keys []string, more bool, err error)
}

// QueueStream is one stream of the queue as a census reads it: a run stream
// (the shared one or a pool's) or a dead-letter stream.
type QueueStream struct {
	Name string
	// DeadLetter marks a dead-letter stream.
	DeadLetter bool
	// Messages is the number of messages the stream holds. A run stream is a
	// work queue, where a message stays until a runner acknowledges it: every
	// message pending, delivered and not acknowledged, or held back by a
	// delayed redelivery counts.
	Messages uint64
	// LastSeq is the sequence of the last message the stream took: it moves
	// with every message published, even one acknowledged since.
	LastSeq uint64
}

// QueueReader is the read-only view of the queue's run and dead-letter
// streams (Source.Queue). QueueStreams lists them once: every such stream
// the broker holds, in name order, and the configured shared streams it does
// not hold. It creates nothing and opens no stream that is not there.
type QueueReader interface {
	QueueStreams(ctx context.Context) (streams []QueueStream, absent []string, err error)
}

// Target is the writable view Apply receives.
type Target struct {
	// Claim is the ledger entry whose revision PreApply is about to
	// claim, or the acknowledged entry when Apply starts. It is a copy.
	Claim Entry
	// LedgerWriteTimeout bounds committed prerequisite reads and snapshot
	// writes before a claim. Zero uses the default ledger bound.
	LedgerWriteTimeout time.Duration
	Backend            Backend
	// StoreRoot is the filesystem store's root directory.
	StoreRoot string
	// Mongo is the database Apply writes to.
	Mongo *mongo.Database
	// Sealer is the secrets key ring, for a step that seals what it
	// writes (Handles.WithSealer); nil when the runner was given none, and
	// such a step refuses to apply.
	Sealer secrets.KeyedSealer
	// Source is the read-only view Census receives (Handles.Source), for an
	// apply that takes its census again before it decides: a census-bound
	// step's ApplyCensused reads the store, the queue and the bucket through
	// it.
	Source Source
}

// Handles hold the store a runner migrates: the read-only Source handed to
// Census and Verify, and the Target handed to Apply.
type Handles struct {
	fleet    FleetWatcher
	location string
	source   Source
	target   Target
	close    func() error
}

// OpenFS opens the filesystem store rooted at root. The root must exist:
// a census of a store that is not there is a mistyped path, not an empty
// store.
func OpenFS(root string) (*Handles, error) {
	if root == "" {
		return nil, errors.New("migrate: filesystem store root is empty")
	}
	r, err := os.OpenRoot(root)
	if err != nil {
		return nil, fmt.Errorf("migrate: open store root %s: %w", root, err)
	}
	return &Handles{
		location: root,
		source:   Source{Backend: BackendFS, FS: r.FS()},
		target:   Target{Backend: BackendFS, StoreRoot: root},
		close:    r.Close,
	}, nil
}

// ForMongo wraps a Mongo database. The caller owns the client and closes
// it; Close on the returned handles is a no-op.
func ForMongo(db *mongo.Database) (*Handles, error) {
	if db == nil {
		return nil, errors.New("migrate: mongo database is nil")
	}
	return &Handles{
		location: db.Name(),
		source:   Source{Backend: BackendMongo, Mongo: &ReadDB{db: db}},
		target:   Target{Backend: BackendMongo, Mongo: db},
		close:    func() error { return nil },
	}, nil
}

// WithLedgerWriteTimeout also bounds prerequisite reads and claim snapshots.
func (h *Handles) WithLedgerWriteTimeout(timeout time.Duration) *Handles {
	h.target.LedgerWriteTimeout = timeout
	return h
}

// WithSealer hands the secrets key ring to every Apply through Target
// and returns h. A nil sealer, including a typed nil, clears the binding.
func (h *Handles) WithSealer(sealer secrets.KeyedSealer) *Handles {
	if unbound(sealer) {
		sealer = nil
	}
	h.target.Sealer = sealer
	return h
}

// WithQueue binds the queue's read-only drain reader: Census, Verify and a
// census-bound apply read it through Source.Queue. A nil q unbinds the
// reader, and so does a q holding a nil pointer, map, slice, func or chan
// (unbound): Source.Queue stays nil and a census refuses with its own error
// rather than calling a method on nothing. It returns h.
func (h *Handles) WithQueue(q QueueReader) *Handles {
	if unbound(q) {
		q = nil
	}
	h.source.Queue = q
	return h
}

// WithBucket binds the object-storage bucket's read-only lister: Census,
// Verify and a census-bound apply list it through Source.Bucket, which
// carries a bucketView of b, so a type assertion on it reaches no other
// method of b (the S3 client's writes and deletes among them). A nil b
// unbinds the lister, and so does a b holding a nil pointer, map, slice,
// func or chan, a nil *blob.S3Client among them (unbound): Source.Bucket
// stays nil and a census refuses with its own error rather than calling a
// method on nothing. It clears what WithoutBucket recorded, and returns h.
func (h *Handles) WithBucket(b BucketReader) *Handles {
	h.source.Bucket, h.source.NoBucket = readOnlyBucket(b), ""
	return h
}

// bucketView is the BucketReader Source.Bucket carries: its unexported named
// field keeps every method of the reader it wraps but Bucket and ListPrefix
// from being promoted, the way ReadDB keeps the *mongo.Database.
type bucketView struct{ r BucketReader }

// Bucket implements BucketReader.
func (v bucketView) Bucket() string { return v.r.Bucket() }

// ListPrefix implements BucketReader.
func (v bucketView) ListPrefix(ctx context.Context, prefix string, limit int) ([]string, bool, error) {
	return v.r.ListPrefix(ctx, prefix, limit)
}

// readOnlyBucket is the view WithBucket binds of b: nil for an unbound b,
// b itself when it is already a view, a bucketView of it otherwise.
func readOnlyBucket(b BucketReader) BucketReader {
	if unbound(b) {
		return nil
	}
	if v, ok := b.(bucketView); ok {
		return v
	}
	return bucketView{r: b}
}

// unbound reports whether a seam's value binds nothing: a nil interface, or
// a non-nil one whose dynamic value is a nil pointer, map, slice, func or
// chan. Comparing the interface to nil sees the first alone, so a typed nil
// would pass a consumer's "nothing bound" check and panic at its first call.
// The check is by kind, not by the types the tree binds today: every
// implementer of an exported seam, a test fake or a future binder, takes it.
func unbound(v any) bool {
	if v == nil {
		return true
	}
	switch r := reflect.ValueOf(v); r.Kind() {
	case reflect.Pointer, reflect.Map, reflect.Slice, reflect.Func, reflect.Chan, reflect.UnsafePointer:
		return r.IsNil()
	}
	return false
}

// WithoutBucket records that the configuration names no object-storage
// bucket, and why (Source.NoBucket), unbinding any lister WithBucket bound.
// It returns h.
func (h *Handles) WithoutBucket(reason string) *Handles {
	h.source.Bucket, h.source.NoBucket = nil, reason
	return h
}

// Backend reports which store the handles reach.
func (h *Handles) Backend() Backend { return h.source.Backend }

// Location names the store for a report: the root directory or the
// database name.
func (h *Handles) Location() string { return h.location }

// Source returns the read-only view.
func (h *Handles) Source() Source { return h.source }

// Target returns the writable view, the read-only one in its Source.
func (h *Handles) Target() Target {
	t := h.target
	t.Source = h.source
	return t
}

// Close releases what OpenFS opened.
func (h *Handles) Close() error { return h.close() }

// CountMismatchError is Apply's refusal when the live count of records to
// change is not the count the authorising census recorded.
type CountMismatchError struct {
	StepID   string
	Expected int64
	Live     int64
	// Applying is a refusal met inside an apply the ledger records as
	// applying: a census is refused on that entry, and the way out is the
	// resume resumeAdvice names for the step.
	Applying bool
	// StableCohort is the refusal of a StableCohort step, whose resume
	// holds the store to the claim's census: its advice is to restore that
	// census population before the resume.
	StableCohort bool
}

func (e *CountMismatchError) Error() string {
	if e.Applying {
		return fmt.Sprintf("migrate: step %s: %d records to change, the census authorised %d: the data moved since the census; the step is applying, where a census is refused: %s",
			e.StepID, e.Live, e.Expected, resumeAdvice(e.StableCohort))
	}
	return fmt.Sprintf("migrate: step %s: %d records to change, the census authorised %d: the data moved since the census; run --census again",
		e.StepID, e.Live, e.Expected)
}

// Is makes errors.Is(err, ErrCountMismatch) hold.
func (e *CountMismatchError) Is(target error) bool { return target == ErrCountMismatch }

// Errors the runner returns; each wraps into the step's own message.
var (
	// ErrCountMismatch: the live count differs from the census count.
	ErrCountMismatch = errors.New("migrate: live count differs from the census count")
	// ErrNoCensus: Apply was asked for a step the ledger holds no census of.
	ErrNoCensus = errors.New("migrate: no census recorded")
	// ErrSnapshotMoved: the snapshot fingerprint taken before Apply is not
	// the one the census recorded.
	ErrSnapshotMoved = errors.New("migrate: snapshot moved since the census")
	// ErrInterrupted: the step's last Apply has not finished, running or
	// interrupted; only --resume may continue it, and a census of the step
	// is refused until it is applied.
	ErrInterrupted = errors.New("migrate: interrupted apply")
	// ErrPreApplyRefused: the step's PreApply refused; the ledger records
	// nothing of the apply.
	ErrPreApplyRefused = errors.New("migrate: the step refused to start its apply")
	// ErrCapabilityMissing: the step needs a capability this binary does
	// not compile in.
	ErrCapabilityMissing = errors.New("migrate: capability not compiled in")
	// ErrIncomplete: Apply returned but Verify still counts records.
	ErrIncomplete = errors.New("migrate: apply left records behind")
	// ErrDrift: an applied step's census counts records again.
	ErrDrift = errors.New("migrate: applied step has records to change again")
	// ErrNotDone: Verify found a step not applied or with records left.
	ErrNotDone = errors.New("migrate: steps not done")
	// ErrAbortRefused: Runner.Abort, or a ledger's Remove, refused to remove
	// a step's entry; nothing was written.
	ErrAbortRefused = errors.New("migrate: abort refused")
)
