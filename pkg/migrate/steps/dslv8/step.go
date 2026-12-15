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
// The floor a rewrite declares is the release its rewritten sources need
// (bundle.RequiredRelease, read from the release that first reads profile
// 2), never the version of the build that runs the migration: a build
// below that one which reads the sources keeps launching the bot. A row
// that passes is
// written through the store's own versioned writer, its version as the
// if-match, so a concurrent edit is reported and never overwritten. What
// the fixer leaves to the author is reported, never rewritten.
package dslv8

import (
	"context"
	"errors"
	"fmt"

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
// step the epoch registers.
type Step struct {
	// Store opens the store Apply writes through: the bot-source store's
	// own versioned writer, whose Update matches the row's version as an
	// if-match. nil opens botsource.NewMongoStore on the target database.
	Store func(dst migrate.Target) botsource.Store
	// fixFile rewrites one file; nil is fix.ToV8.
	fixFile func(name string, src []byte, opts fix.Options) (*fix.TargetResult, error)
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
// content, the build that plans them (its fixer decides the rewrite) and
// the floor a rewrite starts from; the count is the rows to rewrite; the
// notes are the report (docs/migrations/v8.md).
func (s *Step) Census(ctx context.Context, src migrate.Source) (migrate.Census, error) {
	if src.Backend != migrate.BackendMongo || src.Mongo == nil {
		return migrate.Census{}, fmt.Errorf("dslv8: the census reads the Mongo store, got a %s source", src.Backend)
	}
	rows, err := botsource.ScanRows(ctx, src.Mongo.Collection(botsource.CollectionName))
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
	sv, err := s.survey(ctx, rows)
	if err != nil {
		return migrate.Census{}, err
	}
	return migrate.Census{Fingerprint: sv.fingerprint, Count: sv.count, Notes: sv.report(history)}, nil
}

// Apply implements migrate.Step: it plans every live row again, refuses a
// count the census did not authorise, and writes each row to rewrite with
// its version as the if-match. A row written or deleted since it was read
// is reported and left as it is; the others are still written, and the
// apply then fails naming them, so --resume reads them again.
func (s *Step) Apply(ctx context.Context, dst migrate.Target, expected int64) (int64, error) {
	if dst.Backend != migrate.BackendMongo || dst.Mongo == nil {
		return 0, fmt.Errorf("dslv8: the apply writes the Mongo store, got a %s target", dst.Backend)
	}
	rows, err := botsource.ScanRows(ctx, dst.Mongo.Collection(botsource.CollectionName))
	if err != nil {
		return 0, err
	}
	sv, err := s.survey(ctx, rows)
	if err != nil {
		return 0, err
	}
	if sv.count != expected {
		return 0, &migrate.CountMismatchError{StepID: StepID, Expected: expected, Live: sv.count}
	}
	return s.write(ctx, s.store(dst), sv.plans)
}

// write writes every row to rewrite through st, each under its version.
func (s *Step) write(ctx context.Context, st botsource.Store, plans []rowPlan) (int64, error) {
	var changed int64
	var moved []error
	for _, p := range plans {
		if p.verdict != verdictRewrite {
			continue
		}
		if err := ctx.Err(); err != nil {
			return changed, err
		}
		_, err := st.Update(store.WithTenant(ctx, p.row.TenantID), botsource.BotSource{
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
			return changed, fmt.Errorf("dslv8: write %s: %w", p.source(), err)
		default:
			changed++
		}
	}
	if len(moved) > 0 {
		return changed, fmt.Errorf("dslv8: %d source(s) moved under the apply, none overwritten; --resume reads them again: %w", len(moved), errors.Join(moved...))
	}
	return changed, nil
}

// Verify implements migrate.Step: the rows still to rewrite.
func (s *Step) Verify(ctx context.Context, src migrate.Source) (int64, error) {
	if src.Backend != migrate.BackendMongo || src.Mongo == nil {
		return 0, fmt.Errorf("dslv8: the verify reads the Mongo store, got a %s source", src.Backend)
	}
	rows, err := botsource.ScanRows(ctx, src.Mongo.Collection(botsource.CollectionName))
	if err != nil {
		return 0, err
	}
	sv, err := s.survey(ctx, rows)
	if err != nil {
		return 0, err
	}
	return sv.count, nil
}

// survey is every live row planned.
type survey struct {
	plans       []rowPlan
	count       int64
	fingerprint string
}

// survey plans each row, in the order read (by id), from the engine
// floor of profile 2.
func (s *Step) survey(ctx context.Context, rows []botsource.BotSource) (survey, error) {
	floor := engineFloor()
	fp := migrate.NewFingerprint(StepID)
	fp.Add("build", appinfo.Version)
	fp.Add("floor", floor)
	sv := survey{plans: make([]rowPlan, 0, len(rows))}
	for _, row := range rows {
		if err := ctx.Err(); err != nil {
			return survey{}, err
		}
		fp.Add(row.ID, row.TenantID, fmt.Sprint(row.Version), botsource.Digest(row.Files))
		p, err := s.plan(row, floor)
		if err != nil {
			return survey{}, err
		}
		if p.verdict == verdictRewrite {
			sv.count++
		}
		sv.plans = append(sv.plans, p)
	}
	sv.fingerprint = fp.Sum()
	return sv, nil
}

// engineFloor is the engine version a bundle moved to profile 2 is made to
// require at least: the release that first reads profile 2, which each
// bundle's plan raises to what its rewritten sources need — what `iterion
// fix --to v8 --floor <that release>` writes.
func engineFloor() string {
	return parser.ProfileSince[2]
}
