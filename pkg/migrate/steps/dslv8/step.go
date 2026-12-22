// Package dslv8 is the migration step that rewrites the bot sources the
// cloud store holds (pkg/botsource) with the remedies of `iterion fix --to
// v8` (pkg/dsl/fix): v8 reads syntax profile 2 only, so every stored
// source is rewritten while 7.x still reads both profiles (#4216, plan
// amendment A6).
//
// Each live row is laid out in a scratch directory, every `.bot` of it is
// rewritten by the fixer on its own bytes — the remedy and its per-file
// proof are the fixer's, never re-implemented here — and the row's new
// file map is held to what the step can prove on the whole bundle before
// anything is written: the store accepts it (botsource.Validate), the
// server's syntax-floor admission accepts the floor it declares when it
// accepted the row's, and every unit re-parses and compiles to the
// diagnostics it had minus the ones the fixer says its rewrites remove.
// The floor is raised from the sources' syntax only, as `iterion fix --to
// v8` raises it: only on a bundle the rewrite moves to profile 2. There it
// is raised to the release the rewritten bundle needs — read from the
// release that first reads profile 2, raised to what its sources use and
// to what the keys its manifest declares ask (bundle.RequiredReleaseOf,
// the floor the server's admission reads), never below the floor the
// manifest declares — and never to the version of the build that runs the
// migration: a build below that one which reads the sources keeps
// launching the bot. A bundle the rewrite does not move keeps its
// manifest's floor as it is: a manifest key that already needs a higher
// floor than it declares keeps that gap. A row that passes is written
// through the store's own versioned writer, its version as the if-match,
// so a concurrent edit is reported and never overwritten. What the fixer
// leaves to the author is reported, never rewritten.
package dslv8

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/iterion-cloud/iterion/pkg/botsource"
	"github.com/iterion-cloud/iterion/pkg/dsl/fix"
	"github.com/iterion-cloud/iterion/pkg/dsl/parser"
	"github.com/iterion-cloud/iterion/pkg/internal/appinfo"
	"github.com/iterion-cloud/iterion/pkg/migrate"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// StepID is the step's ledger key. It never changes once shipped.
const StepID = "bot-sources-dsl-v8"

// UpdatedBy is the writer a row this step rewrites records.
const UpdatedBy = "iterion migrate epoch (" + StepID + ")"

// notOnFS is why the step does not apply to a filesystem store.
const notOnFS = "a filesystem store holds no bot sources: a local bot is a file of the working tree, and `iterion fix --to v8 <dir>` rewrites it"

// Step rewrites the stored bot sources toward v8. Its zero value is the
// step the epoch registers. An apply leaves on the value what AppliedNotes
// reports of it, so a Step serves one runner at a time: the epoch registry
// builds one per runner.
type Step struct {
	// Store opens the store Apply writes through: the bot-source store's
	// own versioned writer, whose Update matches the row's version as an
	// if-match. nil opens botsource.NewMongoStore on the target database.
	Store func(dst migrate.Target) botsource.Store
	// fixFile rewrites one file; nil is fix.ToV8.
	fixFile func(name string, src []byte, opts fix.Options) (*fix.TargetResult, error)
	// runs reads the runs a rewrite of the bots keys names strands; nil
	// reads the run store's runs collection: through the census's
	// read-only handle in a census, through the target once an apply has
	// written.
	runs func(ctx context.Context, keys []botKey) (map[botKey][]strandedRun, error)
	// applied is what the last apply read, once it had written, of the runs
	// its rewrites strand: AppliedNotes reports it, and each apply resets
	// it.
	applied appliedRuns
}

// appliedRuns is what an apply read of the runs its rewrites strand.
type appliedRuns struct {
	// written are the sources the apply wrote, in the order written.
	written []rewritten
	// runs are the runs of their bots a rewrite strands, read once the
	// write was done; err is why they could not be read.
	runs map[botKey][]strandedRun
	err  error
}

// rewritten is a source the apply wrote: its bot, as a run of it names it,
// the source as the census named it (rowPlan.source), and the instant its
// write returned, on the step's clock.
type rewritten struct {
	key    botKey
	source string
	at     time.Time
}

// ID implements migrate.Step.
func (*Step) ID() string { return StepID }

// Summary implements migrate.Step.
func (*Step) Summary() string {
	return "rewrite the stored bot sources with the remedies of iterion fix --to v8"
}

// Requirements implements migrate.Step: a rewritten source reads on every
// 7.x build, so the step asks for no capability, and the boot floor does
// not wait for it.
func (*Step) Requirements() migrate.Requirements { return migrate.Requirements{} }

// AppliesTo implements migrate.Scoped: bot sources live in the Mongo store
// only.
func (*Step) AppliesTo(b migrate.Backend) (bool, string) {
	if b == migrate.BackendMongo {
		return true, ""
	}
	return false, notOnFS
}

func (s *Step) fix() func(name string, src []byte, opts fix.Options) (*fix.TargetResult, error) {
	if s.fixFile != nil {
		return s.fixFile
	}
	return fix.ToV8
}

func (s *Step) store(dst migrate.Target) botsource.Store {
	if s.Store != nil {
		return s.Store(dst)
	}
	return botsource.NewMongoStore(dst.Mongo)
}

// Census implements migrate.Step: it plans every live row and writes
// nothing. The fingerprint folds each row's id, tenant, version and
// content and what its plan decides — the verdict and the files a rewrite
// writes — with the build that plans them and the floor a rewrite starts
// from: two builds whose fixers rewrite a row otherwise fingerprint it
// otherwise, so a census by one does not authorise the other's apply. The
// bound folds the same build and floor and, of the rows alone, the ones to
// rewrite as the apply pins them (id, version, the digest of the files it
// writes): what an apply that writes only those rows is held to. The count
// is the rows to rewrite; the notes are the report (docs/migrations/v8.md),
// with the runs each rewrite strands, read from the run store and never
// folded into the fingerprint: the apply writes bot sources, never a run.
func (s *Step) Census(ctx context.Context, src migrate.Source) (migrate.Census, error) {
	if src.Backend != migrate.BackendMongo || src.Mongo == nil {
		return migrate.Census{}, fmt.Errorf("dslv8: the census reads the Mongo store, got a %s source", src.Backend)
	}
	sv, err := s.survey(ctx, scanOf(src.Mongo.Collection(botsource.CollectionName)))
	if err != nil {
		return migrate.Census{}, err
	}
	var history []snapshot
	if err := botsource.EachVersion(ctx, src.Mongo.Collection(botsource.VersionsCollectionName), func(v botsource.BotSource) error {
		history = append(history, snapshotOf(v))
		return nil
	}); err != nil {
		return migrate.Census{}, err
	}
	stranded, err := s.readRuns(ctx, src.Mongo.Collection(runsCollection), sv.rewriteKeys())
	if err != nil {
		return migrate.Census{}, err
	}
	return migrate.Census{Fingerprint: sv.fingerprint, Bound: sv.bound, Count: sv.count, Notes: sv.report(history, stranded)}, nil
}

// Apply implements migrate.Step: it plans every live row again, refuses a
// count the census did not authorise, then reads the rows once more and
// writes each row the first read pinned to rewrite, at the version it was
// read at, with that version as the if-match. A row written or deleted
// since it was read is reported and left as it is; the others are still
// written, and the apply then fails naming them, so --resume reads them
// again. Once it has written, it reads the runs of the sources it wrote
// that the rewrite strands, for AppliedNotes. The runner calls
// ApplyCensused instead, which also holds the first read to the census's
// bound.
func (s *Step) Apply(ctx context.Context, dst migrate.Target, expected int64) (int64, error) {
	return s.apply(ctx, dst, expected, nil)
}

// ApplyCensused is the census-bound apply the runner calls: Apply, whose
// first read must pin the rows to rewrite as the census that authorised it
// did (Census.Bound) — a row to rewrite edited, added or deleted since that
// census, or a row edited into one, is refused with migrate.ErrSnapshotMoved
// before any write — so every row it writes is at the version that census
// read. An edit to a row it does not rewrite moves the fingerprint and not
// the bound, so it never refuses the apply: only the runner's comparison
// of the census fingerprints, before an --apply's claim, does.
func (s *Step) ApplyCensused(ctx context.Context, dst migrate.Target, expected int64, bound string) (int64, error) {
	return s.apply(ctx, dst, expected, &bound)
}

func (s *Step) apply(ctx context.Context, dst migrate.Target, expected int64, bound *string) (int64, error) {
	s.applied = appliedRuns{}
	if dst.Backend != migrate.BackendMongo || dst.Mongo == nil {
		return 0, fmt.Errorf("dslv8: the apply writes the Mongo store, got a %s target", dst.Backend)
	}
	each := scanOf(dst.Mongo.Collection(botsource.CollectionName))
	sv, err := s.survey(ctx, each)
	if err != nil {
		return 0, err
	}
	if bound != nil && sv.bound != *bound {
		return 0, fmt.Errorf("dslv8: the census that authorised this apply pinned the rows to rewrite as %s and the store now pins them as %s: nothing is written: %w", *bound, sv.bound, migrate.ErrSnapshotMoved)
	}
	if sv.count != expected {
		return 0, &migrate.CountMismatchError{StepID: StepID, Expected: expected, Live: sv.count}
	}
	changed, written, err := s.write(ctx, s.store(dst), each, sv.pins)
	if len(written) > 0 {
		s.noteRuns(ctx, dst.Mongo.Collection(runsCollection), written)
	}
	return changed, err
}

// noteRuns reads, once the apply has written, the runs of the sources it
// wrote that the rewrite strands — a run that parked after the census
// included, which no census names once its source is rewritten — and
// keeps them for AppliedNotes. A run created after its source's write
// returned was launched from the rewritten source, which it resumes
// under: it is not one the rewrite strands, and is left out. A run created
// at that instant or before, or that records no creation time, is kept, so
// a run whose order with the write is unknown is named rather than
// dropped. The cut compares the run's creation time, on the clock of the
// process that created it, with the write's, on the step's: a skew between
// the two clocks moves it by as much. A read that fails is kept to be
// named: the rows are written, so it never fails the apply.
func (s *Step) noteRuns(ctx context.Context, runs botsource.Finder, written []rewritten) {
	keys := make([]botKey, len(written))
	for i, w := range written {
		keys[i] = w.key
	}
	read, err := s.readRuns(ctx, runs, keys)
	if err != nil {
		s.applied = appliedRuns{written: written, err: err}
		return
	}
	stranded := map[botKey][]strandedRun{}
	for _, w := range written {
		for _, r := range read[w.key] {
			if !r.createdAt.After(w.at) {
				stranded[w.key] = append(stranded[w.key], r)
			}
		}
	}
	s.applied = appliedRuns{written: written, runs: stranded}
}

// AppliedNotes is what an apply that rewrote sources tells the operator
// (the runner joins it to the apply's report): a rewrite changes the
// bot's program, so a run of it in a status that admits a resume resumes
// only forced. The count line comes first, then one strands line per
// source the apply wrote whose bot has such runs, read once the write was
// done (noteRuns), or the error that kept them from being read.
func (s *Step) AppliedNotes(changed int64) []string {
	head := fmt.Sprintf("%d source(s) rewritten: a run of one of them in a status a resume starts from (%s) is refused on resume once its source is rewritten (the workflow source changed) unless the resume is forced (iterion resume --force)",
		changed, strandingStatusList())
	a := s.applied
	if a.err != nil {
		return []string{head, fmt.Sprintf("%s: the runs of the rewritten sources could not be read once they were written, so none is named here: %v", strandsKind, a.err)}
	}
	lines := []string{head}
	named := 0
	for _, w := range a.written {
		if runs := a.runs[w.key]; len(runs) > 0 {
			named += len(runs)
			lines = append(lines, strandsLine(w.source, runs, appliedAdvice))
		}
	}
	if named == 0 {
		lines[0] += "; read once the rewrite was written, no run of them is in such a status"
	} else {
		lines[0] += fmt.Sprintf("; read once the rewrite was written, %d such run(s) are named below", named)
	}
	return lines
}

// rowScan visits the live rows in id order, one at a time.
type rowScan func(ctx context.Context, visit func(botsource.BotSource) error) error

// scanOf is the scan of the bot-source collection rows.
func scanOf(rows botsource.Finder) rowScan {
	return func(ctx context.Context, visit func(botsource.BotSource) error) error {
		return botsource.EachRow(ctx, rows, visit)
	}
}

// pin is what the survey read of a row to rewrite: its version and the
// digest of the files its plan writes. The write takes the row only as
// pinned.
type pin struct {
	version int
	planned string
}

// write reads the rows through each and writes every row pins names
// through st, planned again at the version pinned and under that version,
// and returns the count and the sources it wrote. A pinned row read at
// another version, or not read at all, moved since the survey: it is
// reported and left as it is.
func (s *Step) write(ctx context.Context, st botsource.Store, each rowScan, pins map[string]pin) (int64, []rewritten, error) {
	floor := engineFloor()
	var changed int64
	var written []rewritten
	var moved []error
	seen := map[string]bool{}
	err := each(ctx, func(row botsource.BotSource) error {
		pinned, ok := pins[row.ID]
		if !ok {
			return nil
		}
		seen[row.ID] = true
		if err := ctx.Err(); err != nil {
			return err
		}
		if row.Version != pinned.version {
			moved = append(moved, fmt.Errorf("%s/%s (%s) is at version %d where this apply planned version %d: left as it is: %w", row.TenantID, row.Slug, row.ID, row.Version, pinned.version, botsource.ErrVersionConflict))
			return nil
		}
		p, err := s.plan(row, floor)
		if err != nil {
			return err
		}
		if p.verdict != verdictRewrite || botsource.Digest(p.files) != pinned.planned {
			return fmt.Errorf("dslv8: %s plans otherwise on a second read of the same version: nothing of it is written", p.source())
		}
		_, err = st.Update(store.WithTenant(ctx, p.row.TenantID), botsource.BotSource{
			ID:        p.row.ID,
			TenantID:  p.row.TenantID,
			Slug:      p.row.Slug,
			Files:     p.files,
			Origin:    p.row.Origin,
			UpdatedBy: UpdatedBy,
			Version:   p.row.Version,
		})
		switch {
		case errors.Is(err, botsource.ErrVersionConflict), errors.Is(err, botsource.ErrNotFound):
			moved = append(moved, fmt.Errorf("%s was written or deleted since this apply read it at version %d: left as it is: %w", p.source(), p.row.Version, err))
		case err != nil:
			return fmt.Errorf("dslv8: write %s: %w", p.source(), err)
		default:
			changed++
			written = append(written, rewritten{key: botKey{tenant: p.row.TenantID, slug: p.row.Slug}, source: p.source(), at: time.Now().UTC()})
		}
		return nil
	})
	if err != nil {
		return changed, written, err
	}
	for _, id := range slices.Sorted(maps.Keys(pins)) {
		if !seen[id] {
			moved = append(moved, fmt.Errorf("%s was deleted since this apply read it at version %d: %w", id, pins[id].version, botsource.ErrNotFound))
		}
	}
	if len(moved) > 0 {
		return changed, written, fmt.Errorf("dslv8: %d source(s) moved under the apply, none overwritten; --resume reads them again: %w", len(moved), errors.Join(moved...))
	}
	return changed, written, nil
}

// Verify implements migrate.Step: the rows still to rewrite.
func (s *Step) Verify(ctx context.Context, src migrate.Source) (int64, error) {
	if src.Backend != migrate.BackendMongo || src.Mongo == nil {
		return 0, fmt.Errorf("dslv8: the verify reads the Mongo store, got a %s source", src.Backend)
	}
	sv, err := s.survey(ctx, scanOf(src.Mongo.Collection(botsource.CollectionName)))
	if err != nil {
		return 0, err
	}
	return sv.count, nil
}

// survey is every live row planned. Its plans keep what the report says
// of each row and none of its files: a row's files and its rewrite are
// released once it is planned, so a survey holds the rows it reads one at
// a time.
type survey struct {
	plans       []rowPlan
	count       int64
	fingerprint string
	// bound folds the build, the floor and the pins in id order
	// (Census.Bound): what changes it changes what a write writes.
	bound string
	// pins are the rows to rewrite, by id.
	pins map[string]pin
}

// rewriteKeys are the bots of the rows to rewrite, in the order read.
func (sv survey) rewriteKeys() []botKey {
	var keys []botKey
	for _, p := range sv.plans {
		if p.verdict == verdictRewrite {
			keys = append(keys, botKey{tenant: p.row.TenantID, slug: p.row.Slug})
		}
	}
	return keys
}

// survey plans each row, in the order read (by id), from the engine
// floor of profile 2.
func (s *Step) survey(ctx context.Context, each rowScan) (survey, error) {
	floor := engineFloor()
	fp := migrate.NewFingerprint(StepID)
	fp.Add("build", appinfo.Version)
	fp.Add("floor", floor)
	sv := survey{pins: map[string]pin{}}
	err := each(ctx, func(row botsource.BotSource) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		fp.Add(row.ID, row.TenantID, fmt.Sprint(row.Version), botsource.Digest(row.Files))
		p, err := s.plan(row, floor)
		if err != nil {
			return err
		}
		planned := botsource.Digest(p.files)
		fp.Add("plan", fmt.Sprint(p.verdict), planned)
		if p.verdict == verdictRewrite {
			sv.count++
			sv.pins[row.ID] = pin{version: row.Version, planned: planned}
		}
		p.row.Files, p.files = nil, nil
		sv.plans = append(sv.plans, p)
		return nil
	})
	if err != nil {
		return survey{}, err
	}
	sv.fingerprint = fp.Sum()
	bound := migrate.NewFingerprint(StepID)
	bound.Add("build", appinfo.Version)
	bound.Add("floor", floor)
	for _, id := range slices.Sorted(maps.Keys(sv.pins)) {
		p := sv.pins[id]
		bound.Add(id, fmt.Sprint(p.version), p.planned)
	}
	sv.bound = bound.Sum()
	return sv, nil
}

// engineFloor is the engine version a bundle moved to profile 2 is made to
// require at least: the release that first reads profile 2, which each
// bundle's plan raises to what its rewritten sources need — what `iterion
// fix --to v8 --floor <that release>` writes.
func engineFloor() string {
	return parser.ProfileSince[2]
}
