package store

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	iterlog "github.com/iterion-cloud/iterion/pkg/log"
)

// maxEventLineSize is the maximum size of a single event JSON line.
// Events with large LLM outputs can exceed the default 64KB scanner buffer.
const maxEventLineSize = 10 * 1024 * 1024 // 10 MB

// Event-stream corruption thresholds. A skipped line is one that failed
// json.Unmarshal — typically a torn write at process kill. A single
// skipped line at EOF is benign; massive skipping means the audit
// trail is unreliable and callers should surface that rather than
// silently serving a near-empty event log as if it were complete.
const (
	eventsCorruptionAbsThreshold   = 100
	eventsCorruptionRatioThreshold = 2 // skipped > valid/2 i.e. > ~33% corruption
)

// ErrEventsCorrupted signals that an events.jsonl file had so many
// unparseable lines (above eventsCorruptionAbsThreshold absolute or
// eventsCorruptionRatioThreshold ratio) that the returned data should
// not be treated as a complete audit trail. The error wraps with the
// counts so callers can errors.As() it or display a banner.
var ErrEventsCorrupted = fmt.Errorf("store: events.jsonl is severely corrupted")

// eventsCorruptionExceeded returns true when skipped lines exceed the
// safety threshold. Single trailing skip lines (e.g. a torn write at
// the very end) are tolerated; mass corruption is not.
func eventsCorruptionExceeded(skipped, valid int) bool {
	if skipped <= 1 {
		return false
	}
	if skipped > eventsCorruptionAbsThreshold {
		return true
	}
	return valid > 0 && skipped*eventsCorruptionRatioThreshold > valid
}

// File and directory permissions for store data.
// Restrictive by default — artifacts and interactions may contain sensitive data.
const (
	dirPerm  os.FileMode = 0o700
	filePerm os.FileMode = 0o600
)

// sanitizePathComponent is SanitizePathComponent for the filesystem store's
// own call sites, where a run ID names a file or a directory: a run ID
// (runIDComponent) longer than a file name may be is refused too
// (errRunIDTooLong), before any path built from it reaches the OS. Every
// filesystem site that path-joins a run ID crosses it, the run write lock
// included (filesystemRunIDRefusal), so such an ID is ErrInvalidRunID at once
// wherever it arrives, never the OS's own ENAMETOOLONG.
func sanitizePathComponent(name, component string) error {
	if err := SanitizePathComponent(name, component); err != nil {
		return err
	}
	if name == runIDComponent && len(component) > maxFilesystemRunIDBytes {
		return errRunIDTooLong(component)
	}
	return nil
}

// writeFileAtomic is the legacy private alias; new code should call
// the exported WriteFileAtomic directly.
var writeFileAtomic = WriteFileAtomic

// ---------------------------------------------------------------------------
// FilesystemRunStore — file-backed persistence for runs
// ---------------------------------------------------------------------------

// FilesystemRunStore manages the on-disk layout:
//
//	<root>/runs/<run_id>/run.json
//	<root>/runs/<run_id>/events.jsonl
//	<root>/runs/<run_id>/artifacts/<node>/<version>.json
//	<root>/runs/<run_id>/interactions/<interaction_id>.json
type FilesystemRunStore struct {
	root   string // base directory
	logger *iterlog.Logger

	mu         sync.Mutex
	seq        map[string]int64       // selected event path → next sequence number
	seqFormat  map[string]ValueFormat // selected event path → cached format
	seqSeed    map[string]bool        // selected event path → cache has been seeded
	seqFile    map[string]os.FileInfo // identity/size/mtime of the cached append-only file
	signingKey []byte                 // HMAC key for presigned attachment URLs (lazy)

	// credSlotMu guards credSlots, the in-memory half of the credential-slot
	// ledger (CredSlotStore, credslot_fs.go). Its own lock: the reconcile
	// loads run documents while holding it, and nothing takes mu then it.
	credSlotMu sync.Mutex
	credSlots  map[string][]credSlotHolder

	// inboxVersion is incremented on every user-message write so a
	// hot-path consumer (the agent-loop inbox drainer) can cheap-skip
	// loading the JSONL when nothing changed. Read+write under `mu`.
	inboxVersion map[string]uint64

	// logPositionFn returns the current per-run log buffer byte total
	// for stamping Event.LogOffset at AppendEvent time. nil disables
	// stamping (LogOffset stays 0). Wired post-construction by the
	// runview Service, which owns the buffer registry; concrete-type
	// setter rather than constructor option because the buffer
	// lifecycle outlives any single store option pass.
	logPositionMu sync.RWMutex
	logPositionFn LogPositionFn
	// activeDurationFn is stamped onto Event.ActiveMs at AppendEvent
	// time; guarded by logPositionMu (same lifecycle — both are wired
	// once by the runview Service after the engine is ready). See
	// SetActiveDurationFn.
	activeDurationFn ActiveDurationFn
}

// LogPositionFn is the callback signature the store uses to stamp
// Event.LogOffset. Returns the byte position in the run's log
// buffer at the moment of invocation; 0 when no buffer exists yet
// for runID (early bootstrap events before the buffer is created).
type LogPositionFn func(runID string) int64

// ActiveDurationFn is the callback signature the store uses to stamp
// Event.ActiveMs. Returns the run's monotonic active duration in
// milliseconds (engine SharedBudget elapsed), or 0 when unknown (run
// not held by this process, or the workflow declares no budget). The
// value MUST be monotonic-derived (CLOCK_MONOTONIC, suspend-excluded),
// never recomputed from wall-clock timestamps.
type ActiveDurationFn func(runID string) int64

// StoreOption configures a FilesystemRunStore.
type StoreOption func(*FilesystemRunStore)

// WithLogger sets a leveled logger on the store.
func WithLogger(l *iterlog.Logger) StoreOption {
	return func(s *FilesystemRunStore) { s.logger = l }
}

// SetLogPositionFn installs (or replaces) the callback used by
// AppendEvent to stamp Event.LogOffset. Pass nil to disable stamping.
// Setter rather than constructor option because the per-run log
// buffer that backs the callback is created on demand by the runview
// Service AFTER the store is wired; the same Service instance
// installs the callback once it's ready.
func (s *FilesystemRunStore) SetLogPositionFn(fn LogPositionFn) {
	s.logPositionMu.Lock()
	s.logPositionFn = fn
	s.logPositionMu.Unlock()
}

// SetActiveDurationFn installs (or replaces) the callback AppendEvent
// uses to stamp Event.ActiveMs with the run's monotonic active duration
// (engine SharedBudget elapsed). Same lifecycle rationale as
// SetLogPositionFn — wired by the runview Service once the per-run
// engine is registered. Pass nil to disable stamping.
func (s *FilesystemRunStore) SetActiveDurationFn(fn ActiveDurationFn) {
	s.logPositionMu.Lock()
	s.activeDurationFn = fn
	s.logPositionMu.Unlock()
}

// New creates a FilesystemRunStore rooted at the given directory.
// The directory is created if it does not exist. An empty root is refused:
// joined, it would create and use the working directory's runs/.
func New(root string, opts ...StoreOption) (*FilesystemRunStore, error) {
	if root == "" {
		return nil, errors.New("store: no root directory: name the store directory")
	}
	if err := os.MkdirAll(filepath.Join(root, "runs"), dirPerm); err != nil {
		return nil, fmt.Errorf("store: create root: %w", err)
	}
	// Best-effort: drop a self-ignoring .gitignore so the store dir is
	// never accidentally committed.
	// Failures (read-only FS, permission, etc.) are non-fatal.
	_ = ensureGitignore(root)
	return Open(root, opts...), nil
}

// Open returns a FilesystemRunStore over root WITHOUT creating anything: a
// root that does not exist reads as a store with no runs (LoadRun answers
// ErrRunNotFound). Reads are the contract — a caller that must not
// materialize the store (a pre-compile peek) opens through here so a launch
// it then refuses leaves no directory behind. Writes behave exactly as on a
// New store: they create their own directory, so a WRITE through Open does
// adopt the path.
func Open(root string, opts ...StoreOption) *FilesystemRunStore {
	s := &FilesystemRunStore{
		root:         root,
		seq:          make(map[string]int64),
		seqSeed:      make(map[string]bool),
		seqFormat:    make(map[string]ValueFormat),
		inboxVersion: make(map[string]uint64),
		seqFile:      make(map[string]os.FileInfo),
	}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// ensureGitignore writes a self-ignoring .gitignore at the store root if none
// exists. Existing files are left untouched so user customizations are kept.
func ensureGitignore(root string) error {
	path := filepath.Join(root, ".gitignore")
	if _, err := os.Stat(path); err == nil {
		return nil
	} else if !os.IsNotExist(err) {
		return err
	}
	return os.WriteFile(path, []byte("**\n"), filePerm)
}

// Root returns the store root directory.
func (s *FilesystemRunStore) Root() string { return s.root }

// ---------------------------------------------------------------------------
// Internal helpers
// ---------------------------------------------------------------------------

// maxFilesystemRunIDBytes is the longest run ID the filesystem store names a
// run by: the file name bound every platform shares. It bounds every read,
// write and delete of a run, so a run stored under a longer ID than a new
// one may take (maxNewRunIDBytes) stays readable and deletable.
const maxFilesystemRunIDBytes = 255

// maxNewRunIDBytes is the longest ID the creation port (newRunFromSpec) and a
// birth reservation (BeginRunBirth) take for a new run: a file name
// (maxFilesystemRunIDBytes) less the ".lock" suffix git writes beside a ref
// it updates. A run's default storage branch is the ref
// refs/heads/iterion/run/<id>, whose last component is the run ID, and git
// locks it as <id>.lock: a longer ID leaves the run without its branch.
//
// It bounds the run ID alone, for that branch lock. A whole-document birth,
// SaveRun of an ID no run is stored under, is bounded by
// maxFilesystemRunIDBytes only, as every write is. A name the store derives
// from the run ID and more is bounded by neither: an interaction's file is
// named after its ID, <runID>_<node> with an iteration or a loop path
// appended inside a loop, so a run under either bound can still pause on an
// interaction no file can be named after.
const maxNewRunIDBytes = maxFilesystemRunIDBytes - len(".lock")

// errRunIDTooLong refuses a run ID longer than a file name may be, before
// the OS refuses a path named by it in its own words. It is ErrInvalidRunID.
func errRunIDTooLong(id string) error {
	return fmt.Errorf("store: run id is %d bytes, longer than a file name may be (%d): %w", len(id), maxFilesystemRunIDBytes, ErrInvalidRunID)
}

// newRunIDRefusal refuses the ID of a run the creation port creates or a
// reservation births when it is longer than maxNewRunIDBytes, naming the
// limit and why. It is ErrInvalidRunID and ErrInvalidRunDataIdentity, as
// every other refusal of a creation's run ID by its length.
func newRunIDRefusal(id string) error {
	if len(id) <= maxNewRunIDBytes {
		return nil
	}
	return errors.Join(ErrInvalidRunDataIdentity, fmt.Errorf("store: run id is %d bytes, longer than a new run's ID may be (%d): its storage branch iterion/run/<id> is locked by git as <id>.lock, a file name of at most %d bytes: %w", len(id), maxNewRunIDBytes, maxFilesystemRunIDBytes, ErrInvalidRunID))
}

// filesystemRunIDRefusal refuses, before any file is opened, a run ID the
// filesystem store cannot name a run by: one SanitizePathComponent refuses,
// or one longer than a file name may be (sanitizePathComponent). Both are
// ErrInvalidRunID. The run write lock asks it before it names its lock file
// (acquireRunWriteLock), and so do the reads that take no lock: the
// listing's header observation and LoadRun's raw read.
func filesystemRunIDRefusal(id string) error {
	return sanitizePathComponent(runIDComponent, id)
}

// RunIDChecker is a store that refuses, by its form alone and without
// reading anything, a run ID it can hold no run under: ErrInvalidRunID.
type RunIDChecker interface {
	CheckRunID(id string) error
}

var _ RunIDChecker = (*FilesystemRunStore)(nil)

// CheckRunID is the filesystem store's run-ID refusal
// (filesystemRunIDRefusal): the same verdict every one of its reads and
// writes gives the ID before it opens a file.
func (s *FilesystemRunStore) CheckRunID(id string) error { return filesystemRunIDRefusal(id) }

// CheckRunID answers s's refusal of id for its form (RunIDChecker), nil for
// a store that refuses no run ID by its form: such a store answers id with
// its own reads.
func CheckRunID(s RunStore, id string) error {
	checker := capability[RunIDChecker](s)
	if checker == nil {
		return nil
	}
	return checker.CheckRunID(id)
}

func (s *FilesystemRunStore) runDir(runID string) string {
	return filepath.Join(s.root, "runs", runID)
}

func (s *FilesystemRunStore) runJSONPath(runID string) string {
	return filepath.Join(s.runDir(runID), "run.json")
}

func (s *FilesystemRunStore) eventsPath(runID string) string {
	return filepath.Join(s.runDir(runID), "events.jsonl")
}
