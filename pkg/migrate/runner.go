package migrate

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// recordTimeout bounds the ledger write that records a failed apply. It
// runs on a context detached from the caller's cancellation, so an
// operator's interrupt is still written down.
const recordTimeout = 10 * time.Second

// RecordedNotesBytes bounds the census notes the ledger records of one
// census, and RecordedErrorBytes the error it records of one failed apply.
// A ledger entry is one document — 16 MiB at most on Mongo — and what a
// step reports grows with the store it reads. The report and the returned
// error carry the whole text; the record keeps its head and says what it
// leaves out.
const (
	RecordedNotesBytes = 1 << 20
	RecordedErrorBytes = 16 << 10
)

// recordedNotes is what the ledger records of a census's notes: every note
// when they fit RecordedNotesBytes, else the notes that fit with room for
// a last line naming how many are left out, their bytes, and the digest of
// the whole list.
func recordedNotes(notes []string) []string {
	total := 0
	for _, n := range notes {
		total += len(n)
	}
	if total <= RecordedNotesBytes {
		return slices.Clone(notes)
	}
	const tailRoom = 256
	var out []string
	kept := 0
	for _, n := range notes {
		if kept+len(n) > RecordedNotesBytes-tailRoom {
			break
		}
		out = append(out, n)
		kept += len(n)
	}
	sum := sha256.Sum256([]byte(strings.Join(notes, "\n")))
	return append(out, fmt.Sprintf("… %d more note(s) (%d bytes) are not recorded: the census report carries all %d, sha256:%s of them joined by newlines",
		len(notes)-len(out), total-kept, len(notes), hex.EncodeToString(sum[:])))
}

// recordedError is what the ledger records of a failure: its whole text
// when it fits RecordedErrorBytes, else its head and how many bytes are
// left out.
func recordedError(err error) string {
	text := err.Error()
	if len(text) <= RecordedErrorBytes {
		return text
	}
	const tailRoom = 128
	head := strings.ToValidUTF8(text[:RecordedErrorBytes-tailRoom], "")
	return fmt.Sprintf("%s … %d more byte(s) are not recorded: the command's error carries them", head, len(text)-len(head))
}

// Runner executes registered steps against one store and its ledger.
type Runner struct {
	Registry     *Registry
	Ledger       Ledger
	Handles      *Handles
	Capabilities Capabilities
	// Actor names who runs the step (binary, host, pid) in every record.
	Actor string
	// Now is the clock; nil means time.Now. Recorded times are UTC and
	// truncated to the millisecond, the precision both twins keep.
	Now func() time.Time
}

// Outcome is what an operation did to one step.
type Outcome string

const (
	// OutcomeCensused: a census is recorded.
	OutcomeCensused Outcome = "censused"
	// OutcomeApplied: the apply finished, Verify at zero.
	OutcomeApplied Outcome = "applied"
	// OutcomeNoop: the step was already applied and the census finds
	// nothing to change; the replay is recorded and nothing is written.
	OutcomeNoop Outcome = "noop"
	// OutcomeVerified: applied and Verify at zero.
	OutcomeVerified Outcome = "verified"
	// OutcomePending: Verify found the step not applied or not at zero. A
	// step not applied is pending and its Verify is not recorded.
	OutcomePending Outcome = "pending"
	// OutcomeFailed: the operation failed or was refused on this step;
	// Error says why.
	OutcomeFailed Outcome = "failed"
	// OutcomeNotApplicable: the step does not apply to the runner's store
	// (Scoped); Notes say why. Nothing was read or recorded, and Verify
	// counts it done.
	OutcomeNotApplicable Outcome = "not-applicable"
	// OutcomeAborted: the step's censused or applying entry is removed and
	// the abort recorded (Runner.Abort); the step is absent from the ledger.
	OutcomeAborted Outcome = "aborted"
)

// Report is one step's result.
type Report struct {
	StepID  string  `json:"step_id"`
	Summary string  `json:"summary"`
	Outcome Outcome `json:"outcome"`
	// State is the ledger state after the operation; empty when the ledger
	// holds no entry for the step.
	State State `json:"state,omitempty"`
	// Count is the census count, the apply's changed count or Verify's
	// remaining count, by operation.
	Count       int64    `json:"count"`
	Fingerprint string   `json:"fingerprint,omitempty"`
	Notes       []string `json:"notes,omitempty"`
	Error       string   `json:"error,omitempty"`
}

// ApplyOptions tune Apply.
type ApplyOptions struct {
	// Resume continues a step whose apply was interrupted. Without it such
	// a step is refused with ErrInterrupted.
	Resume bool
}

func (r *Runner) check() error {
	switch {
	case r.Registry == nil:
		return errors.New("migrate: runner has no registry")
	case r.Ledger == nil:
		return errors.New("migrate: runner has no ledger")
	case r.Handles == nil:
		return errors.New("migrate: runner has no store handles")
	case r.Actor == "":
		return errors.New("migrate: runner has no actor")
	}
	return nil
}

func (r *Runner) now() time.Time {
	now := time.Now
	if r.Now != nil {
		now = r.Now
	}
	return now().UTC().Truncate(time.Millisecond)
}

// Census runs each selected step's census on the read-only source and
// records it. It stops at the first failure. A step applying is refused
// with ErrInterrupted, since its apply runs under the census it claimed,
// and the census goes on to the next step; the refusals are joined into
// the returned error.
func (r *Runner) Census(ctx context.Context, ids []string) ([]Report, error) {
	var refused []error
	reports, err := r.each(ctx, ids, func(ctx context.Context, s Step) (Report, error) {
		rep, err := r.censusStep(ctx, s)
		if rep.State == StateApplying && errors.Is(err, ErrInterrupted) {
			rep.Outcome, rep.Error = OutcomeFailed, err.Error()
			refused = append(refused, err)
			return rep, nil
		}
		return rep, err
	})
	return reports, errors.Join(append(refused, err)...)
}

// Apply applies each selected step in registry order and stops at the
// first refusal or failure: a later step may rely on an earlier one.
func (r *Runner) Apply(ctx context.Context, ids []string, opts ApplyOptions) ([]Report, error) {
	return r.each(ctx, ids, func(ctx context.Context, s Step) (Report, error) {
		return r.applyStep(ctx, s, opts.Resume)
	})
}

// Verify runs each selected step's Verify and returns ErrNotDone naming
// every step not applied or not at zero. It records the Verify of an
// applied step only: on a step censused or applying it reports the
// remaining count and records nothing, so an --apply that runs meanwhile,
// from its census to its last swap, finds the revision it read.
func (r *Runner) Verify(ctx context.Context, ids []string) ([]Report, error) {
	var pending []string
	reports, err := r.each(ctx, ids, func(ctx context.Context, s Step) (Report, error) {
		rep, err := r.verifyStep(ctx, s)
		if err == nil && rep.Outcome != OutcomeVerified {
			pending = append(pending, s.ID())
		}
		return rep, err
	})
	if err != nil {
		return reports, err
	}
	if len(pending) > 0 {
		return reports, fmt.Errorf("%w: %s", ErrNotDone, strings.Join(pending, ", "))
	}
	return reports, nil
}

// Unknown returns the ledger entries of steps this binary does not know.
func (r *Runner) Unknown(ctx context.Context) ([]Entry, error) {
	if err := r.check(); err != nil {
		return nil, err
	}
	entries, err := r.Ledger.Entries(ctx)
	if err != nil {
		return nil, err
	}
	var out []Entry
	for _, e := range entries {
		if _, ok := r.Registry.Lookup(e.StepID); !ok {
			out = append(out, e)
		}
	}
	return out, nil
}

// each runs op on each selected step, in registry order, and stops at the
// first failure. A step that does not apply to the runner's store
// (Scoped) is reported OutcomeNotApplicable and op never sees it.
func (r *Runner) each(ctx context.Context, ids []string, op func(context.Context, Step) (Report, error)) ([]Report, error) {
	if err := r.check(); err != nil {
		return nil, err
	}
	steps, err := r.Registry.Select(ids)
	if err != nil {
		return nil, err
	}
	var reports []Report
	for _, s := range steps {
		if applies, reason := appliesTo(s, r.Handles.Backend()); !applies {
			reports = append(reports, Report{StepID: s.ID(), Summary: s.Summary(), Outcome: OutcomeNotApplicable, Notes: []string{reason}})
			continue
		}
		rep, err := op(ctx, s)
		if err != nil {
			rep.StepID, rep.Summary, rep.Outcome, rep.Error = s.ID(), s.Summary(), OutcomeFailed, err.Error()
		}
		reports = append(reports, rep)
		if err != nil {
			return reports, err
		}
	}
	return reports, nil
}

// checkPrerequisites accepts an interrupted or re-censused predecessor
// that retains its apply. A local claim alone is reversible on failover.
// A step cannot depend on a ledger without majority-read support.
func (r *Runner) checkPrerequisites(ctx context.Context, req Requirements) error {
	for _, id := range req.RequiresApplied {
		reader, ok := r.Ledger.(CommittedReader)
		if !ok {
			return fmt.Errorf("cannot read the committed apply of %s", id)
		}
		// A new primary can answer local reads while its majority is
		// unavailable. Do not let the prerequisite outlive the ledger bound.
		bound := r.Handles.Target().LedgerWriteTimeout
		if bound <= 0 {
			bound = 30 * time.Second
		}
		read, cancel := context.WithTimeout(ctx, bound)
		e, exists, err := reader.CommittedEntry(read, id)
		cancel()
		if err != nil {
			return fmt.Errorf("read committed prerequisite %s: %w", id, err)
		}
		if !exists || e.StepID != id || e.Apply == nil {
			return fmt.Errorf("requires a committed apply of %s", id)
		}
	}
	return nil
}

// census runs a step's census on the read-only source.
// With a non-zero cutoff (the one a recorded census took) an AsOfCensus
// step counts as of it; otherwise the step takes its own.
func (r *Runner) census(ctx context.Context, s Step, cutoff time.Time) (Census, error) {
	if err := r.checkPrerequisites(ctx, s.Requirements()); err != nil {
		return Census{}, fmt.Errorf("migrate: step %s: census: %w", s.ID(), err)
	}
	var c Census
	var err error
	if ac, ok := s.(AsOfCensus); ok && !cutoff.IsZero() {
		c, err = ac.CensusAsOf(ctx, r.Handles.Source(), cutoff)
		c.Cutoff = cutoff
	} else {
		c, err = s.Census(ctx, r.Handles.Source())
	}
	if err != nil {
		return Census{}, fmt.Errorf("migrate: step %s: census: %w", s.ID(), err)
	}
	if err := c.validate(s.ID()); err != nil {
		return Census{}, err
	}
	return c, nil
}

func (r *Runner) entry(ctx context.Context, id string) (Entry, bool, error) {
	e, ok, err := r.Ledger.Entry(ctx, id)
	if err != nil {
		return Entry{}, false, fmt.Errorf("migrate: step %s: read the ledger: %w", id, err)
	}
	return e, ok, nil
}

func (r *Runner) swap(ctx context.Context, prev, next Entry) (Entry, error) {
	stored, err := r.Ledger.Swap(ctx, prev, next)
	if err != nil {
		return Entry{}, fmt.Errorf("migrate: step %s: record in the ledger: %w", next.StepID, err)
	}
	return stored, nil
}

// exclusive runs fn on r, except for a step held to an empty fleet registry
// (FleetEmpty) on a filesystem store, which has no registry to keep the
// other processes out: there fn runs on a copy of r whose ledger is the view
// held inside the ledger's cross-process lock (ExclusiveLedger), taken once,
// so no other process swaps the ledger, nor reads it under that lock,
// between what fn reads and what it swaps.
func (r *Runner) exclusive(ctx context.Context, s Step, fn func(*Runner) error) error {
	if !s.Requirements().FleetEmpty || r.Handles.Backend() != BackendFS {
		return fn(r)
	}
	x, ok := r.Ledger.(ExclusiveLedger)
	if !ok {
		return fmt.Errorf("migrate: step %s: on a filesystem store its census and claim run under the ledger's cross-process lock, and ledger %T has none", s.ID(), r.Ledger)
	}
	return x.Exclusive(ctx, func(held Ledger) error {
		in := *r
		in.Ledger = held
		return fn(&in)
	})
}

// censusStep runs a step's census and records it, inside the step's
// exclusive section (Runner.exclusive).
func (r *Runner) censusStep(ctx context.Context, s Step) (Report, error) {
	rep := Report{StepID: s.ID(), Summary: s.Summary()}
	var stepErr error
	if err := r.exclusive(ctx, s, func(r *Runner) error {
		rep, stepErr = r.censusIn(ctx, s)
		return nil
	}); err != nil {
		return rep, err
	}
	return rep, stepErr
}

func (r *Runner) censusIn(ctx context.Context, s Step) (Report, error) {
	rep := Report{StepID: s.ID(), Summary: s.Summary()}
	// The entry is read before the count, so the swap below fails when
	// the ledger moves while the census counts: an apply ending meanwhile
	// keeps its applied entry.
	prev, ok, err := r.entry(ctx, s.ID())
	if err != nil {
		return rep, err
	}
	if ok && prev.State == StateApplying {
		rep.State = prev.State
		return rep, fmt.Errorf("%w: step %s %s; a census would replace the one it applies under: wait for it to finish, or run --resume if it stopped",
			ErrInterrupted, s.ID(), applyingSince(prev))
	}
	var fleetNote string
	switch req := s.Requirements(); {
	case req.FleetEmpty && r.Handles.Backend() == BackendFS:
		fleetNote = fsFleetNote
	case req.FleetEmpty:
		if err := CheckEmptyFleet(ctx, r.Handles.fleet); err != nil {
			return rep, fmt.Errorf("migrate: step %s: census: %w", s.ID(), err)
		}
	case req.FleetGuard:
		if err := CheckFleet(ctx, r.Handles.fleet, req.Capabilities); err != nil {
			return rep, fmt.Errorf("migrate: step %s: census: %w", s.ID(), err)
		}
	}
	c, err := r.census(ctx, s, time.Time{})
	if err != nil {
		return rep, err
	}
	rep.Count, rep.Fingerprint, rep.Notes = c.Count, c.Fingerprint, slices.Clone(c.Notes)
	// The runner's notes lead the step's own.
	if fleetNote != "" {
		rep.Notes = slices.Insert(rep.Notes, 0, fleetNote)
	}
	next := Entry{StepID: s.ID()}
	if ok {
		next = prev.Clone()
	}
	at := r.now()
	next.Census = &CensusRecord{Fingerprint: c.Fingerprint, Count: c.Count, At: at, Actor: r.Actor, Cutoff: c.Cutoff}
	// A stable census counts the older cohort. Even an empty cohort can
	// have newer rows that need a first annotation.
	stable := s.Requirements().StableCohort
	// An AsOfCensus census counts only the records older than its cutoff:
	// on a step an apply changed it can count none while Verify counts a
	// record written since, which the apply changes under this census
	// whatever its age. A census keeps the entry's apply record, so the
	// next census of the censused entry measures it again; the record of
	// an apply that never finished does not count. Without this the
	// replay's refusal would send the operator back to a census that
	// leaves the step applied.
	applied := next.State == StateApplied || next.Apply != nil && !next.Apply.FinishedAt.IsZero()
	var outstanding int64
	if _, asOf := s.(AsOfCensus); asOf && applied && !stable && c.Count == 0 {
		if outstanding, err = s.Verify(ctx, r.Handles.Source()); err != nil {
			return rep, fmt.Errorf("migrate: step %s: census: verify: %w", s.ID(), err)
		}
	}
	if next.State != StateApplied || c.Count != 0 || stable || outstanding != 0 {
		if applied && !stable {
			// The runner's note leads the step's own: the ledger's bound on
			// recorded notes keeps their head.
			switch {
			case outstanding != 0:
				rep.Notes = slices.Insert(rep.Notes, 0, fmt.Sprintf("the step was applied; its census counts no record older than its cutoff and Verify counts %d written since: --apply changes them", outstanding))
			case c.Count != 0:
				rep.Notes = slices.Insert(rep.Notes, 0, fmt.Sprintf("the step was applied and has %d records to change again", c.Count))
			}
		}
		next.State = StateCensused
	}
	// The ledger records what the report carries, within its bound.
	next.Census.Notes = recordedNotes(rep.Notes)
	rep.Outcome = OutcomeCensused
	next.record(Event{Kind: EventCensus, At: at, Actor: r.Actor, Count: c.Count, Fingerprint: c.Fingerprint})
	next.UpdatedAt = at
	stored, err := r.swap(ctx, prev, next)
	if errors.Is(err, ErrLedgerUnacknowledged) {
		return rep, fmt.Errorf("migrate: step %s: a census is recorded in the ledger, which needs a majority of the replica set: run it again once every member is back (%w)", s.ID(), err)
	}
	if err != nil {
		return rep, err
	}
	rep.State = stored.State
	return rep, nil
}

// applyStep claims the step inside its exclusive section (claimStep,
// Runner.exclusive), then, outside it, acknowledges the claim and applies.
func (r *Runner) applyStep(ctx context.Context, s Step, resume bool) (Report, error) {
	rep := Report{StepID: s.ID(), Summary: s.Summary()}
	req := s.Requirements()
	if missing := r.Capabilities.Missing(req.Capabilities); len(missing) > 0 {
		return rep, fmt.Errorf("%w: step %s needs %s", ErrCapabilityMissing, s.ID(), strings.Join(missing, ", "))
	}
	var c *claim
	var stepErr error
	if err := r.exclusive(ctx, s, func(r *Runner) error {
		rep, c, stepErr = r.claimStep(ctx, s, resume, rep)
		return nil
	}); err != nil {
		return rep, err
	}
	if stepErr != nil || c == nil {
		return rep, stepErr
	}
	cur, err := r.acknowledgeClaim(ctx, c.entry)
	r.reportFleet(ctx, s, &rep)
	if err != nil {
		return rep, err
	}
	return r.run(ctx, s, cur, c.authority, rep)
}

// claim is the entry a claim (or a resume's token) swap stored, and the
// census the apply it authorises runs under.
type claim struct {
	entry     Entry
	authority authority
}

// claimStep reads the step's entry and takes its claim: on a censused entry,
// a live census matching the recorded one, the step's fleet guard and
// PreApply, then the claim swap; on an applying one under --resume, the same
// through resumeClaim. On an applied entry it replays the step (replayStep)
// and answers no claim, the report complete.
func (r *Runner) claimStep(ctx context.Context, s Step, resume bool, rep Report) (Report, *claim, error) {
	req := s.Requirements()
	prev, ok, err := r.entry(ctx, s.ID())
	if err != nil {
		return rep, nil, err
	}
	// An applying entry is resumed from its apply record and a live
	// census; the census it was claimed under is not read again.
	if !ok || (prev.Census == nil && prev.State != StateApplying) {
		return rep, nil, fmt.Errorf("%w for step %s: run --census first", ErrNoCensus, s.ID())
	}
	rep.State = prev.State
	switch prev.State {
	case StateApplying:
		if prev.Apply == nil {
			return rep, nil, fmt.Errorf("migrate: step %s: the ledger records it applying without an apply record", s.ID())
		}
		if !resume {
			return rep, nil, fmt.Errorf("%w: step %s %s; wait for it to finish, or run --resume if it stopped",
				ErrInterrupted, s.ID(), applyingSince(prev))
		}
		return r.resumeClaim(ctx, s, prev, rep)
	case StateApplied:
		rep, err := r.replayStep(ctx, s, prev, rep)
		return rep, nil, err
	}

	live, err := r.census(ctx, s, prev.Census.Cutoff)
	if err != nil {
		return rep, nil, err
	}
	if err := checkCohort(s.ID(), live, prev.Census.Fingerprint, prev.Census.Count, false); err != nil {
		return rep, nil, err
	}
	snapshot, err := r.preApply(ctx, s, prev)
	if err != nil {
		return rep, nil, err
	}
	token, err := newToken()
	if err != nil {
		return rep, nil, err
	}
	at := r.now()
	next := prev.Clone()
	next.State = StateApplying
	if req.TrackActivation && next.Activation == nil {
		next.Activation = &Activation{}
	}
	next.Apply = &ApplyRecord{
		Fingerprint:  prev.Census.Fingerprint,
		Expected:     prev.Census.Count,
		Token:        token,
		Capabilities: slices.Clone(req.Capabilities),
		StartedAt:    at,
		Actor:        r.Actor,
	}
	// Bound to the claim: written by the same compare-and-set, the first
	// claim's id kept by every later one.
	if next.ClaimSnapshot == "" {
		next.ClaimSnapshot = snapshot
	}
	next.record(Event{Kind: EventApplyStart, At: at, Actor: r.Actor, Count: prev.Census.Count, Fingerprint: prev.Census.Fingerprint, Snapshot: snapshot})
	next.UpdatedAt = at
	cur, err := r.swap(ctx, prev, next)
	if err != nil {
		return rep, nil, err
	}
	return rep, &claim{entry: cur, authority: authority{
		expected:    prev.Census.Count,
		fingerprint: prev.Census.Fingerprint,
		bound:       boundOf(live),
		cutoff:      prev.Census.Cutoff,
		firstApply:  true,
		preClaim:    prev.Clone(),
	}}, nil
}

// authority is the census an apply runs under.
type authority struct {
	// expected and fingerprint are the census's count and fingerprint: the
	// recorded census on an --apply, the live one on a --resume.
	expected    int64
	fingerprint string
	// bound is what a census-bound step holds its writes to: the live
	// census's bound (boundOf) on both paths.
	bound  string
	cutoff time.Time
	// firstApply is set on an --apply's claim, and preClaim is then the
	// entry as it stood before that claim: no Apply record before the
	// step's first claim, the last apply's after a re-census.
	firstApply bool
	preClaim   Entry
}

// boundOf is the digest a census-bound step's apply under c is held to:
// c.Bound, or c.Fingerprint when the step sets none.
func boundOf(c Census) string {
	if c.Bound != "" {
		return c.Bound
	}
	return c.Fingerprint
}

// preApply runs the step's PreApply, when it has one, before the ledger
// records anything of the apply, and answers the snapshot id it gave.
func (r *Runner) preApply(ctx context.Context, s Step, prev Entry) (string, error) {
	if err := r.guardClaim(ctx, s.Requirements(), prev); err != nil {
		return "", fmt.Errorf("%w: step %s: %w", ErrPreApplyRefused, s.ID(), err)
	}
	// The fleet watch can take minutes. Re-read the prerequisites after
	// it, including on resume, before authorizing the claim swap.
	if err := r.checkPrerequisites(ctx, s.Requirements()); err != nil {
		return "", fmt.Errorf("%w: step %s: %w", ErrPreApplyRefused, s.ID(), err)
	}
	pa, ok := s.(PreApplier)
	if !ok {
		return "", nil
	}
	dst := r.Handles.Target()
	dst.Claim = prev.Clone()
	snapshot, err := pa.PreApply(ctx, dst)
	if err != nil {
		return "", fmt.Errorf("%w: step %s: %w", ErrPreApplyRefused, s.ID(), err)
	}
	return snapshot, nil
}

func checkCohort(stepID string, live Census, fingerprint string, expected int64, applying bool) error {
	if live.Fingerprint != fingerprint {
		hint := "; run --census again"
		if applying {
			hint = "; restore the census population before resuming"
		}
		return fmt.Errorf("%w: step %s: the census recorded %s, the store now reads %s%s",
			ErrSnapshotMoved, stepID, fingerprint, live.Fingerprint, hint)
	}
	if live.Count != expected {
		return &CountMismatchError{StepID: stepID, Expected: expected, Live: live.Count, Applying: applying, StableCohort: true}
	}
	return nil
}

// resumeClaim continues an interrupted apply: a fresh census of what is
// left, then a new token taken by compare-and-swap, which applyStep follows
// with the same apply path as a claim.
func (r *Runner) resumeClaim(ctx context.Context, s Step, prev Entry, rep Report) (Report, *claim, error) {
	live, err := r.census(ctx, s, censusCutoff(prev))
	if err != nil {
		return rep, nil, err
	}
	if s.Requirements().StableCohort {
		if err := checkCohort(s.ID(), live, prev.Apply.Fingerprint, prev.Apply.Expected, true); err != nil {
			return rep, nil, err
		}
	} else if live.Count > prev.Apply.Expected {
		rep.Notes = append(rep.Notes, fmt.Sprintf("%d records to change exceed the %d the interrupted apply was authorised for: records were added since it started", live.Count, prev.Apply.Expected))
	}
	snapshot, err := r.preApply(ctx, s, prev)
	if err != nil {
		return rep, nil, err
	}
	token, err := newToken()
	if err != nil {
		return rep, nil, err
	}
	at := r.now()
	next := prev.Clone()
	next.Apply.Token = token
	// A resume never replaces the claim's snapshot id; it records its own
	// only on an entry a claim left without one (an older runner's).
	if next.ClaimSnapshot == "" {
		next.ClaimSnapshot = snapshot
	}
	next.Apply.Actor = r.Actor
	next.record(Event{Kind: EventResume, At: at, Actor: r.Actor, Count: live.Count, Fingerprint: live.Fingerprint})
	next.UpdatedAt = at
	cur, err := r.swap(ctx, prev, next)
	if err != nil {
		return rep, nil, err
	}
	return rep, &claim{entry: cur, authority: authority{
		expected:    live.Count,
		fingerprint: live.Fingerprint,
		bound:       boundOf(live),
		cutoff:      censusCutoff(prev),
	}}, nil
}

// censusCutoff is the cutoff of the census an applying entry was claimed
// under, zero when it recorded none.
func censusCutoff(e Entry) time.Time {
	if e.Census == nil {
		return time.Time{}
	}
	return e.Census.Cutoff
}

// acknowledgeClaim records, on the entry a claim (or a resume's token)
// swap just stored, that the swap returned: ApplyRecord.ClaimAcknowledgedAt.
// The claim's swap waits for a majority of a replicated ledger, so an entry
// carrying the mark holds a claim no failover rolls back — what a reader of
// the primary's own entry needs when no majority answers it. A mark that
// cannot be recorded stops the apply before it changes anything: the claim
// stands, and --resume continues it.
func (r *Runner) acknowledgeClaim(ctx context.Context, cur Entry) (Entry, error) {
	next := cur.Clone()
	at := r.now()
	next.Apply.ClaimAcknowledgedAt = at
	next.UpdatedAt = at
	stored, err := r.swap(ctx, cur, next)
	if err != nil {
		return cur, fmt.Errorf("migrate: step %s: the claim is recorded, its acknowledgement is not — nothing was changed; run --resume: %w", cur.StepID, err)
	}
	return stored, nil
}

// replayStep is Apply on an applied step: nothing to change is a no-op
// recorded as such; records to change again are refused until a census
// re-authorises them.
func (r *Runner) replayStep(ctx context.Context, s Step, prev Entry, rep Report) (Report, error) {
	var cutoff time.Time
	stable := s.Requirements().StableCohort
	if stable {
		cutoff = censusCutoff(prev)
	}
	live, err := r.census(ctx, s, cutoff)
	if err != nil {
		return rep, err
	}
	if stable {
		if err := checkCohort(s.ID(), live, prev.Census.Fingerprint, prev.Census.Count, false); err != nil {
			return rep, err
		}
	}
	// A stable census counts every older account, even after it has been
	// migrated, and an AsOfCensus step's census counts only the records
	// older than its cutoff, missing one written since. Only Verify
	// measures the outstanding work of either.
	if _, asOf := s.(AsOfCensus); stable || asOf {
		live.Count, err = s.Verify(ctx, r.Handles.Source())
		if err != nil {
			return rep, fmt.Errorf("migrate: step %s: verify after apply: %w", s.ID(), err)
		}
	}
	if live.Count != 0 {
		return rep, fmt.Errorf("%w: step %s was applied and the store now has %d records to change; run --census, then --apply",
			ErrDrift, s.ID(), live.Count)
	}
	at := r.now()
	next := prev.Clone()
	next.record(Event{Kind: EventApplyNoop, At: at, Actor: r.Actor, Fingerprint: live.Fingerprint})
	next.UpdatedAt = at
	stored, err := r.swap(ctx, prev, next)
	if err != nil {
		return rep, err
	}
	rep.Outcome, rep.State, rep.Fingerprint = OutcomeNoop, stored.State, live.Fingerprint
	return rep, nil
}

// run applies the step under the apply cur records and the census a
// authorises it by, verifies, and records the outcome. A failure leaves
// the entry applying, so --resume continues it, except on an --apply whose
// census-bound step refused the store as moved before it changed a record
// (returnToCensus). The notes of a step that changed records join the
// report whether the apply then fails or not.
func (r *Runner) run(ctx context.Context, s Step, cur Entry, a authority, rep Report) (Report, error) {
	var changed int64
	var err error
	dst := r.Handles.Target()
	dst.Claim = cur.Clone()
	bound := false
	if ac, ok := s.(AsOfCensus); ok && !a.cutoff.IsZero() {
		changed, err = ac.ApplyAsOf(ctx, dst, a.expected, a.cutoff)
	} else if cb, ok := s.(censusBound); ok {
		bound = true
		changed, err = cb.ApplyCensused(ctx, dst, a.expected, a.bound)
	} else {
		changed, err = s.Apply(ctx, dst, a.expected)
	}
	if n, ok := s.(appliedNoter); ok && changed > 0 {
		rep.Notes = append(rep.Notes, n.AppliedNotes(changed)...)
	}
	if err != nil {
		// The entry is applying: the way out of a count refusal is a
		// resume, never the census the runner refuses here.
		var mismatch *CountMismatchError
		if errors.As(err, &mismatch) {
			mismatch.Applying = true
			mismatch.StableCohort = s.Requirements().StableCohort
		}
		failure := fmt.Errorf("migrate: step %s: apply: %w", s.ID(), err)
		if errors.Is(err, ErrSnapshotMoved) {
			if bound && a.firstApply && changed == 0 && !s.Requirements().TrackActivation {
				state, returned := r.returnToCensus(ctx, s, cur, a.preClaim, failure)
				rep.State = state
				return rep, returned
			}
			failure = fmt.Errorf("%w; the step is applying, where a census is refused: %s", failure, resumeAdvice(s.Requirements().StableCohort))
		}
		return rep, r.recordFailure(ctx, cur, failure)
	}
	remaining, err := s.Verify(ctx, r.Handles.Source())
	if err != nil {
		return rep, r.recordFailure(ctx, cur, fmt.Errorf("migrate: step %s: verify after apply: %w", s.ID(), err))
	}
	at := r.now()
	next := cur.Clone()
	next.Apply.Changed += changed
	next.Verify = &VerifyRecord{Remaining: remaining, At: at, Actor: r.Actor}
	next.UpdatedAt = at
	if remaining != 0 {
		incomplete := fmt.Errorf("%w: step %s: apply changed %d records and verify still counts %d; run --resume",
			ErrIncomplete, s.ID(), changed, remaining)
		next.record(Event{Kind: EventApplyFailed, At: at, Actor: r.Actor, Count: remaining, Error: recordedError(incomplete)})
		if _, err := r.swap(ctx, cur, next); err != nil {
			return rep, errors.Join(incomplete, err)
		}
		return rep, incomplete
	}
	next.State = StateApplied
	next.Apply.FinishedAt = at
	next.record(Event{Kind: EventApplyDone, At: at, Actor: r.Actor, Count: changed, Fingerprint: a.fingerprint})
	stored, err := r.swap(ctx, cur, next)
	switch {
	case errors.Is(err, ErrLedgerUnacknowledged):
		return rep, fmt.Errorf("migrate: step %s: the records are migrated, and the ledger record of the apply's end was not acknowledged by a majority of the replica set: once every member is back, --resume records it: %w", s.ID(), err)
	case errors.Is(err, ErrLedgerConflict):
		return rep, fmt.Errorf("migrate: step %s: the records are migrated, and the ledger refused to record it: another runner took the step since (a --resume replaces this run's token): %w", s.ID(), err)
	case err != nil:
		return rep, fmt.Errorf("migrate: step %s: the records are migrated, and recording the apply's end failed: run --resume to record it: %w", s.ID(), err)
	}
	rep.Outcome, rep.State, rep.Count = OutcomeApplied, stored.State, changed
	return rep, nil
}

// resumeAdvice is what an apply refused as a moved snapshot or a count the
// census did not authorise, and left applying, tells the operator to run.
// A --resume takes a live census and applies under it, except for a
// StableCohort step (stableCohort): its resume holds the store to the
// claim's census (checkCohort) and refuses a moved cohort until the store
// reads that census again.
func resumeAdvice(stableCohort bool) string {
	if stableCohort {
		return "restore the census population, then run --resume"
	}
	return "run --resume, which censuses it again"
}

// returnToCensus records an --apply whose census-bound step refused the
// store as moved since its census before it changed a record: that census
// no longer authorises an apply, so the entry swaps from the claim back to
// censused, its Apply record the one preClaim held. A step's first claim
// (preClaim without an Apply record) is undone whole: its history and
// claim snapshot are preClaim's too, so the entry reads as never claimed
// — no apply record and no claim time (FirstApplyAt), as a failover that
// rolls a claim back leaves it — and a store the step never changed reads
// as unmigrated to the floor and the MFA reset guard alike. A claim after
// a re-census keeps its apply-start in the history, where an earlier one
// already dates the step's first claim. The activation stays as the claim
// left it, and the history records the failure; --census, then --apply
// take the step again. It returns the state the ledger records. A swap
// that fails leaves the entry applying, as far as the runner knows: both
// errors are returned.
func (r *Runner) returnToCensus(ctx context.Context, s Step, cur Entry, preClaim Entry, moved error) (State, error) {
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), recordTimeout)
	defer cancel()
	failure := fmt.Errorf("%w; nothing was changed, and the step is censused again: run --census, then --apply", moved)
	at := r.now()
	next := cur.Clone()
	next.State = StateCensused
	next.Apply = preClaim.Apply
	if preClaim.Apply == nil {
		next.History = slices.Clone(preClaim.History)
		next.ClaimSnapshot = preClaim.ClaimSnapshot
	}
	next.record(Event{Kind: EventApplyFailed, At: at, Actor: r.Actor, Error: recordedError(failure)})
	next.UpdatedAt = at
	stored, err := r.swap(rctx, cur, next)
	if err != nil {
		return StateApplying, errors.Join(fmt.Errorf("%w; recording the step's return to censused failed, so the ledger may still record it applying: %s", moved, resumeAdvice(s.Requirements().StableCohort)), err)
	}
	return stored.State, failure
}

// recordFailure appends the failure to the entry's history; the entry
// stays applying. A failure to record is returned with the failure.
func (r *Runner) recordFailure(ctx context.Context, cur Entry, failure error) error {
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), recordTimeout)
	defer cancel()
	at := r.now()
	next := cur.Clone()
	next.record(Event{Kind: EventApplyFailed, At: at, Actor: r.Actor, Error: recordedError(failure)})
	next.UpdatedAt = at
	if _, err := r.swap(rctx, cur, next); err != nil {
		return errors.Join(failure, err)
	}
	return failure
}

func (r *Runner) verifyStep(ctx context.Context, s Step) (Report, error) {
	rep := Report{StepID: s.ID(), Summary: s.Summary(), Outcome: OutcomePending}
	remaining, err := s.Verify(ctx, r.Handles.Source())
	if err != nil {
		return rep, fmt.Errorf("migrate: step %s: verify: %w", s.ID(), err)
	}
	rep.Count = remaining
	prev, ok, err := r.entry(ctx, s.ID())
	if err != nil {
		return rep, err
	}
	if !ok {
		rep.Notes = append(rep.Notes, "the ledger holds no entry: run --census, then --apply")
		return rep, nil
	}
	// An apply's compare-and-swaps expect the revision it read: the claim
	// a censused one, the last swap the applying one it wrote. A verify
	// record on either would make that apply fail.
	switch prev.State {
	case StateApplied:
	case StateApplying:
		rep.State = prev.State
		rep.Notes = append(rep.Notes, fmt.Sprintf("the step %s: this verify is not recorded; --resume continues an apply that stopped", applyingSince(prev)))
		return rep, nil
	default:
		rep.State = prev.State
		rep.Notes = append(rep.Notes, fmt.Sprintf("the step is %s, not applied: this verify is not recorded", prev.State))
		return rep, nil
	}
	at := r.now()
	next := prev.Clone()
	next.Verify = &VerifyRecord{Remaining: remaining, At: at, Actor: r.Actor}
	next.record(Event{Kind: EventVerify, At: at, Actor: r.Actor, Count: remaining})
	next.UpdatedAt = at
	// The record is best effort: the count read above is the answer, and a
	// ledger that cannot take the record (a replica set missing its
	// majority, a concurrent change) does not turn it into a failure.
	rctx, cancel := context.WithTimeout(ctx, recordTimeout)
	stored, err := r.swap(rctx, prev, next)
	cancel()
	if err != nil {
		stored = prev
		rep.Notes = append(rep.Notes, fmt.Sprintf("this verify is not recorded in the ledger: %v", err))
	}
	rep.State = stored.State
	if stored.State == StateApplied && remaining == 0 {
		rep.Outcome = OutcomeVerified
	}
	return rep, nil
}

// applyingSince names the apply an applying entry records, for a refusal
// or a note.
func applyingSince(e Entry) string {
	if e.Apply == nil {
		return "is applying without an apply record"
	}
	return fmt.Sprintf("is applying since %s (%s), running or interrupted", e.Apply.StartedAt.Format(time.RFC3339), e.Apply.Actor)
}

func newToken() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("migrate: draw an apply token: %w", err)
	}
	return hex.EncodeToString(b[:]), nil
}
