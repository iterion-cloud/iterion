// Package pairorder is the migration step that rewrites the routing pair
// orders the cloud store holds from the codex harness to claw, before the
// codex pairs are refused: `codex+chatgpt_forfait` becomes
// `claw+chatgpt_forfait` and `codex+openai_key` becomes `claw+openai_key`
// (v8 L2-02). Each rule changes the harness half of a pair and keeps its
// credential slot; a claw pair the list already named keeps the earlier
// of its two positions, so the set of slots a list names is the same
// after the rewrite and no pair is named twice.
//
// The step reads the persisted homes of an *llmroute.Policy (the seats,
// seats.go): the platform level, the org and team levels, the trigger
// subscriptions, the parked provisioning approvals, the forge
// integrations, the schedules, the pending launch intents (each holds the
// snapshot of its schedule the ticker launches it from) and the webhook
// configs. A guard (pkg/migrate/epoch) holds that list to every
// bson-tagged field of the tree holding a policy, directly or through a
// type that does. Each rewrite is one update whose filter is the
// document as the apply read it — its pair order and, where its own
// writers commit against one, its version or updated_at — and that bumps
// the version where the document carries one, so a concurrent edit is
// reported and kept, never overwritten. An editor holding the document
// as it was conflicts and reads it again where its writes commit against
// that token: the trigger subscriptions, the forge integrations and the
// webhook configs (their version) and the routing-policy records
// (updated_at). The other seats' writers check no token the apply moves,
// so one that read the document before the apply can write the codex
// pair back: Verify counts it, and a later apply rewrites it (--resume,
// or once the step is applied --census then --apply).
//
// A webhook config sealed by a forge webhook migration (provision_frozen)
// is never written: the seal holds the migration's snapshot, and no
// writer unsets it, the migration once finished included. The census
// reports it, and Verify counts it while it names a pair a rule
// rewrites, so the step does not verify at zero while one remains.
//
// What the step does not rewrite, the census reports, one line per
// finding, each opening with its kind:
//
//	rewrite         a seat document's pair order and the one the apply writes
//	sealed          a sealed webhook config naming a pair a rule rewrites,
//	                left as it is and counted by Verify
//	codex           codex pairs no rule rewrites, left as they are
//	no-gateway      a pair order naming no claw+openai_compatible_key
//	override        an Override cell pinning backend codex
//	approval        a parked approval that reviewed an integration or webhook
//	                config the apply rewrites: approving it afterwards is refused
//	manifest        a bot source whose manifest pair_order names a codex pair
//	undecodable     a bot source whose manifest does not decode
//	run             a run that may run again and froze a codex pair
//	key-and-forfait a scope holding an OpenAI key and a ChatGPT forfait
//	env             ITERION_PLATFORM_PAIR_ORDER, as the census's process reads it
//
// The step is not Boot and asks no capability: a rewritten pair order reads
// on every 7.x build. Its apply belongs after the release that gives claw
// its chatgpt_forfait stage is deployed: before it, claw+chatgpt_forfait
// maps no rung.
package pairorder

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/iterion-cloud/iterion/pkg/llmroute"
	"github.com/iterion-cloud/iterion/pkg/migrate"
)

// StepID is the step's ledger key. It never changes once shipped.
const StepID = "pair-order"

// UpdatedBy is the writer a document this step rewrites records, where it
// records one.
const UpdatedBy = "iterion migrate epoch (" + StepID + ")"

// notOnFS is why the step does not apply to a filesystem store.
const notOnFS = "the routing seats are documents of the cloud store; a filesystem store holds none of them but the trigger-subscription journal, whose routing block no writer sets"

// ErrMoved is what a seat document written or deleted between the apply's
// read and its write is reported with: it is left as it is.
var ErrMoved = errors.New("pairorder: the document moved since the apply read it")

// Step rewrites the stored pair orders from codex to claw. Its zero value
// is the step the epoch registers.
type Step struct {
	// open reads the census's and the verify's source; nil reads the
	// Mongo database through the read-only handle.
	open func(src migrate.Source) source
	// openTarget reads and writes the apply's target; nil is the Mongo
	// database.
	openTarget func(dst migrate.Target) target
	// env is the pair order ITERION_PLATFORM_PAIR_ORDER names in this
	// process; nil reads it (llmroute.FromEnv).
	env func() []string
	// now stamps a rewritten document; nil is the wall clock.
	now func() time.Time
}

// ID implements migrate.Step.
func (*Step) ID() string { return StepID }

// Summary implements migrate.Step.
func (*Step) Summary() string {
	return "rewrite the stored routing pair orders from codex to claw (" + ruleText() + ")"
}

// Requirements implements migrate.Step: a rewritten pair order reads on
// every 7.x build, so the step asks for no capability, and the boot floor
// does not wait for it.
func (*Step) Requirements() migrate.Requirements { return migrate.Requirements{} }

// AppliesTo implements migrate.Scoped: the seats live in the Mongo store.
func (*Step) AppliesTo(b migrate.Backend) (bool, string) {
	if b == migrate.BackendMongo {
		return true, ""
	}
	return false, notOnFS
}

func (s *Step) source(src migrate.Source) source {
	if s.open != nil {
		return s.open(src)
	}
	return readOnly(src)
}

func (s *Step) target(dst migrate.Target) target {
	if s.openTarget != nil {
		return s.openTarget(dst)
	}
	return writable(dst)
}

func (s *Step) envOrder() []string {
	if s.env != nil {
		return s.env()
	}
	return llmroute.FromEnv().PairOrder
}

func (s *Step) clock() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

// Census implements migrate.Step: it plans every seat document and writes
// nothing. The fingerprint folds the rules, every stored pair order with
// its seat and document, and what the plan decides of each — the order a
// rewrite writes, with the fence value it writes against — so a document
// whose pair order moved, or a document to rewrite written since, moves
// it. The count is the pair orders the apply writes, a sealed one not
// among them; the notes are the report
// (the package doc lists its kinds), whose reads beside the seats — the
// bot sources, the runs, the credential owners and the env — are never
// folded into the fingerprint: the apply writes seat documents alone.
func (s *Step) Census(ctx context.Context, src migrate.Source) (migrate.Census, error) {
	if src.Backend != migrate.BackendMongo || src.Mongo == nil {
		return migrate.Census{}, fmt.Errorf("pairorder: the census reads the Mongo store, got a %s source", src.Backend)
	}
	in := s.source(src)
	sv, err := surveyOf(ctx, in)
	if err != nil {
		return migrate.Census{}, err
	}
	obs, err := s.observe(ctx, in)
	if err != nil {
		return migrate.Census{}, err
	}
	return migrate.Census{Fingerprint: sv.fingerprint, Count: sv.count, Notes: sv.report(obs)}, nil
}

// Apply implements migrate.Step: it plans every seat document again,
// refuses a count the census did not authorise, then writes each pair
// order to rewrite against the document as it read it. A document written
// or deleted since is reported and left as it is; the others are still
// written, and the apply then fails naming them, so --resume reads them
// again. The runner calls ApplyCensused instead, which also holds the
// read to the census's fingerprint.
func (s *Step) Apply(ctx context.Context, dst migrate.Target, expected int64) (int64, error) {
	return s.apply(ctx, dst, expected, nil)
}

// ApplyCensused is the census-bound apply the runner calls: Apply, whose
// read must fingerprint as the census that authorised it did — a pair
// order moved, or a document to rewrite written, since that census is
// refused with migrate.ErrSnapshotMoved before any write.
func (s *Step) ApplyCensused(ctx context.Context, dst migrate.Target, expected int64, fingerprint string) (int64, error) {
	return s.apply(ctx, dst, expected, &fingerprint)
}

func (s *Step) apply(ctx context.Context, dst migrate.Target, expected int64, fingerprint *string) (int64, error) {
	if dst.Backend != migrate.BackendMongo || dst.Mongo == nil {
		return 0, fmt.Errorf("pairorder: the apply writes the Mongo store, got a %s target", dst.Backend)
	}
	t := s.target(dst)
	sv, err := surveyOf(ctx, t)
	if err != nil {
		return 0, err
	}
	if fingerprint != nil && sv.fingerprint != *fingerprint {
		return 0, fmt.Errorf("pairorder: the census that authorised this apply recorded %s and the store now reads %s: nothing is written; --resume censuses it again: %w", *fingerprint, sv.fingerprint, migrate.ErrSnapshotMoved)
	}
	if sv.count != expected {
		return 0, &migrate.CountMismatchError{StepID: StepID, Expected: expected, Live: sv.count}
	}
	return s.write(ctx, t, sv)
}

// write writes every pair order the survey plans to rewrite, against its
// document as the survey read it. A document that no longer holds it is
// reported and left as it is.
func (s *Step) write(ctx context.Context, t target, sv survey) (int64, error) {
	at := s.clock().UTC().Truncate(time.Millisecond)
	var changed int64
	var moved []error
	for _, p := range sv.plans {
		if p.verdict != verdictRewrite {
			continue
		}
		if err := ctx.Err(); err != nil {
			return changed, err
		}
		st := seats[p.seat]
		ok, err := t.swap(ctx, st, p.row, p.next, at)
		if err != nil {
			return changed, err
		}
		if !ok {
			moved = append(moved, fmt.Errorf("%s was written or deleted since this apply read it: left as it is: %w", where(st, p.row), ErrMoved))
			continue
		}
		changed++
	}
	if len(moved) > 0 {
		return changed, fmt.Errorf("pairorder: %d seat document(s) moved under the apply, none overwritten; --resume reads them again: %w", len(moved), errors.Join(moved...))
	}
	return changed, nil
}

// AppliedNotes is what an apply that rewrote pair orders tells the
// operator (the runner joins it to the apply's report).
func (*Step) AppliedNotes(changed int64) []string {
	return []string{fmt.Sprintf("%d pair order(s) rewritten (%s): a run launched before keeps the pair order it froze, and the bot manifests, the env and the Override cells are left to their owners (the census names them); a forge integration and its webhook config are written one after the other, so a re-provision that restates no routing is refused as diverged until the apply has written both, and for as long as the integration's webhook config is a sealed one, which the apply never writes (the census names it): restate the routing block",
		changed, ruleText())}
}

// Verify implements migrate.Step: the pair orders still to rewrite, the
// sealed ones included — a sealed webhook config the apply never writes
// still names a pair a rule rewrites.
func (s *Step) Verify(ctx context.Context, src migrate.Source) (int64, error) {
	if src.Backend != migrate.BackendMongo || src.Mongo == nil {
		return 0, fmt.Errorf("pairorder: the verify reads the Mongo store, got a %s source", src.Backend)
	}
	sv, err := surveyOf(ctx, s.source(src))
	if err != nil {
		return 0, err
	}
	return sv.count + sv.sealed, nil
}

// verdict is what the plan decides of one seat document.
type verdict int

const (
	// verdictKeep: no rule rewrites its pair order.
	verdictKeep verdict = iota
	// verdictRewrite: the apply writes its rewritten pair order.
	verdictRewrite
	// verdictSealed: a rule rewrites its pair order, and the document is
	// sealed against the write.
	verdictSealed
)

// plan is one seat document read, and what the step does with it.
type plan struct {
	seat    int
	row     row
	next    []string
	verdict verdict
}

// survey is every seat document planned, in the order read: the seats in
// order, each by id. count is the plans the apply writes, sealed the
// plans a seal keeps it from writing.
type survey struct {
	plans       []plan
	count       int64
	sealed      int64
	fingerprint string
}

// surveyOf reads and plans every seat document of src.
func surveyOf(ctx context.Context, src seatReader) (survey, error) {
	fp := migrate.NewFingerprint(StepID)
	fp.Add("rules", ruleText())
	var sv survey
	for i, st := range seats {
		err := src.rows(ctx, st, func(r row) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			p := plan{seat: i, row: r, verdict: verdictKeep}
			order := r.policy.PairOrder
			if len(order) > 0 {
				fp.Add(append([]string{"row", st.name, r.label}, order...)...)
			}
			if next, changed := rewrite(order); changed {
				if err := checkSlots(order, next); err != nil {
					return fmt.Errorf("%s: %w", where(st, r), err)
				}
				p.next, p.verdict = next, verdictRewrite
				if r.sealed {
					p.verdict = verdictSealed
					sv.sealed++
				} else {
					sv.count++
				}
				fp.Add(append([]string{"plan", fmt.Sprint(p.verdict), fenceText(r.fenced)}, next...)...)
			}
			sv.plans = append(sv.plans, p)
			return nil
		})
		if err != nil {
			return survey{}, err
		}
	}
	sv.fingerprint = fp.Sum()
	return sv, nil
}

// fenceText is a fence value as a fingerprint folds it.
func fenceText(v bson.RawValue) string {
	if v.Type == 0 {
		return "absent"
	}
	return v.Type.String() + " " + v.String()
}

// where names a seat document in a report: its seat, its id unless the
// seat is one document, and its tenant when it has one.
func where(st seat, r row) string {
	out := st.name
	if !st.single {
		out += " " + r.label
	}
	if r.tenant != "" {
		out += " (tenant " + r.tenant + ")"
	}
	return out
}
