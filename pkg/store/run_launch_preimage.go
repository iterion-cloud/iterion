package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/iterion-cloud/iterion/pkg/internal/appinfo"
	"github.com/iterion-cloud/iterion/pkg/valuecodec"
)

// ErrRunLaunchPreimage refuses a preimage a phase cannot take: a field the
// store mints set by the caller, an admission output given twice, a phase
// out of order. Nothing was written.
var ErrRunLaunchPreimage = errors.New("store: invalid run launch preimage")

// RunLaunchPreimage is one launch's birth, frozen (ADR-181 D3). A birth runs
// in four phases:
//
//   - phase 0, FreezeRunLaunch: the caller's launch values are copied,
//     stamped with what phase 0 records of the launcher (stampLaunchFacts)
//     and read once (readLaunch): exactly, or, where the exact codec refuses
//     the inputs, as a legacy record reads them back. It is the only refusal
//     that may claim "before any effect";
//   - phase 1, Admit: the admission outputs join the preimage: the stamps
//     the credentials derive, the pinned providers, the injected inputs, the
//     resolved execution context and, for a parked launch, the park. Each
//     admission effect keeps the compensation it already has;
//   - phase 2, a RunLaunchCreator's SealRunLaunch: the store reads its birth
//     policy and the parent, mints the birth identity, the execution epoch,
//     the timestamps and the binding (format and data protocol), and encodes
//     the document once; a birth that records its inputs exactly refuses
//     inputs the exact codec refused at phase 0 (SealLaunchBirth). The sealed
//     birth's Insert writes those bytes in one insert, the park's retry armed
//     by the same write;
//   - phase 3: the post-birth fields (attachment promotion, retry arming, the
//     pickup claim, the effective budget, the workspace reconciliation) go
//     through their granular writers, never through a second save of this
//     preimage or of the birth's receipt.
//
// A preimage belongs to one caller and is not safe for concurrent use.
type RunLaunchPreimage struct {
	spec   RunCreateSpec
	launch Run
	park   *CapacityPark
	// exact says phase 0 copied the launch through the exact codec, so the
	// preimage owns every value it holds.
	exact bool
	// inexact is the exact codec's refusal of the launch's inputs, nil when
	// it copies them: launch then holds each input it refuses as a legacy
	// record reads it back (readLaunch), and a birth that records its inputs
	// exactly is refused with it (SealLaunchBirth).
	inexact    error
	submission bool
	sealed     bool
	// injected names the inputs an admission injected: a later admission
	// that injects one of them again is refused.
	injected map[string]bool
	// admitted says phase 1 joined an output to the preimage.
	admitted bool
}

// FreezeRunLaunch is phase 0: it copies launch, read once (readLaunch), into
// a new preimage, stamped with what phase 0 records of its launcher
// (stampLaunchFacts) as FreezeRunCreateSpec stamps it; the caller's launch is
// left untouched. The store mints the binding (ADR-181 D2, D4): a child
// shares its parent's, which ctx carries as it carries a NewRunInvocation
// child's; a root's ctx carries none. launch must leave every field the store
// mints at its zero value (runFieldPhases), carry no checkpoint, pause
// handoff or frozen program (a resume is not a birth), and not be a listing
// projection.
//
// The binding is read at the seal, so phase 0 refuses no input a legacy
// birth stores: inputs the exact codec refuses (a string or a name that is
// no UTF-8, a value with its own JSON or text codec such as a time.Time or a
// json.RawMessage, a struct) are held as the legacy record reads them back,
// and only a birth that records its inputs exactly refuses them, at its seal
// (SealLaunchBirth). Inputs neither the exact codec nor encoding/json holds
// (a non-finite number, a cycle) are refused here, as a legacy birth refuses
// them, and so is, beside a refused input, one a legacy JSON record nests
// deeper than encoding/json reads back (readLaunch).
func FreezeRunLaunch(ctx context.Context, launch *Run) (*RunLaunchPreimage, error) {
	if ctx == nil {
		return nil, fmt.Errorf("%w: nil context", ErrInvalidValueFormat)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if launch == nil {
		return nil, fmt.Errorf("%w: no launch", ErrRunLaunchPreimage)
	}
	if err := checkLaunchValues(launch); err != nil {
		return nil, err
	}
	spec, err := storeBindingSpec(ctx, RunCreateSpec{ID: launch.ID, WorkflowName: launch.WorkflowName, ParentRunID: launch.ParentRunID, FilePath: launch.FilePath, BotID: launch.BotID, Status: launch.Status})
	if err != nil {
		return nil, err
	}
	if spec, err = spec.Normalize(WithoutRunDataBinding(ctx)); err != nil {
		return nil, err
	}
	stamped := *launch
	stampLaunchFacts(ctx, &stamped)
	read, err := readLaunch(ctx, &stamped)
	if err != nil {
		return nil, err
	}
	return &RunLaunchPreimage{spec: spec, launch: read.run, exact: true, inexact: read.inexact}, nil
}

// FreezeRunCreateSpec is phase 0 of a RunCreateSpec birth, the creators'
// (RunValueFormatCreator): the spec names the launch, its binding explicit or
// the store's (a NewRunInvocation spec), and launch is the run it names, which
// each creator builds from the spec, its launch map carried unchanged. The
// inputs are not copied: the seal encodes them before the creator returns, and
// the receipt shares them with the caller, as the creators always have. The
// launch is stamped as FreezeRunLaunch stamps its own (stampLaunchFacts).
func FreezeRunCreateSpec(ctx context.Context, spec RunCreateSpec, launch Run) (*RunLaunchPreimage, error) {
	if err := checkLaunchValues(&launch); err != nil {
		return nil, err
	}
	spec, err := spec.Normalize(ctx)
	if err != nil {
		return nil, err
	}
	if launch.ID != spec.ID || launch.WorkflowName != spec.WorkflowName || launch.ParentRunID != spec.ParentRunID || launch.FilePath != spec.FilePath || launch.BotID != spec.BotID {
		return nil, fmt.Errorf("%w: run %s: the launch is not the run its creation spec names", ErrRunLaunchPreimage, spec.ID)
	}
	stampLaunchFacts(ctx, &launch)
	return &RunLaunchPreimage{spec: spec, launch: launch}, nil
}

// stampLaunchFacts records on launch what phase 0 knows of its launcher, the
// same in both constructors: this process's version and launch environment
// and, for a launch that names no tenant, the principal of ctx, its owner
// only where the launch names none. A launch that names its tenant names its
// principal, as the Mongo store's tenant stamp reads a run it persists. A run
// born on an authenticated server carries the tenant and owner that own it,
// on every store; with no identity (the ordinary CLI), both stay empty.
func stampLaunchFacts(ctx context.Context, launch *Run) {
	launch.LaunchEnv, launch.IterionVersion = CaptureLaunchEnv(), appinfo.FullVersion()
	if launch.TenantID == "" {
		launch.TenantID, _ = TenantFromContext(ctx)
		if launch.OwnerID == "" {
			launch.OwnerID, _ = OwnerFromContext(ctx)
		}
	}
}

// storeBindingSpec makes spec a birth whose binding the store mints. A child
// shares its parent's binding, which ctx carries: its format, and its data
// binding when it holds one; a root's ctx carries no binding (ADR-181 D4).
func storeBindingSpec(ctx context.Context, spec RunCreateSpec) (RunCreateSpec, error) {
	spec.storeBinding = true
	format, formatBound := ctx.Value(runValueFormatKey{}).(RunValueFormat)
	data, dataBound := RunDataBindingFrom(ctx)
	if spec.ParentRunID == "" {
		if formatBound || dataBound {
			boundTo := format.RunID
			if !formatBound {
				boundTo = data.header.RunID
			}
			return spec, fmt.Errorf("%w: root run %s has its binding minted by the store, and its context is already bound to run %q", ErrValueFormatChanged, spec.ID, boundTo)
		}
		return spec, nil
	}
	if err := RequireRunValueFormat(ctx, spec.ParentRunID); err != nil {
		return spec, fmt.Errorf("child run %s inherits the binding of parent %s from its context: %w", spec.ID, spec.ParentRunID, err)
	}
	spec.parentFormat = format
	if dataBound {
		if data.header.RunID != spec.ParentRunID {
			return spec, fmt.Errorf("%w: child run %s carries the data binding of run %s, not of its parent %s", ErrRunDataIdentityChanged, spec.ID, data.header.RunID, spec.ParentRunID)
		}
		spec.parentData = data
	}
	return spec, nil
}

// checkLaunchValues refuses a launch phase 0 cannot freeze: a field the
// store mints already set, a resume's state, a listing projection.
func checkLaunchValues(launch *Run) error {
	if launch.ExecutionGrantEpoch != "" {
		return fmt.Errorf("%w: run %s carries an execution grant before acquisition", ErrRunLaunchPreimage, launch.ID)
	}
	if minted := setMintedFields(launch); len(minted) > 0 {
		return fmt.Errorf("%w: run %s sets %s, which the store mints at the birth", ErrRunLaunchPreimage, launch.ID, strings.Join(minted, ", "))
	}
	if launch.Checkpoint != nil || launch.ResumePauseHandoff != nil || launch.FrozenProgram != nil {
		return fmt.Errorf("%w: run %s carries a checkpoint, a pause handoff or a frozen program: a resume is not a birth", ErrRunLaunchPreimage, launch.ID)
	}
	if launch.SourceOmitted {
		return fmt.Errorf("%w: run %s is a listing projection, not a launch", ErrRunLaunchPreimage, launch.ID)
	}
	return nil
}

// setMintedFields names the fields the store mints (runFieldPhases) that
// launch sets.
func setMintedFields(launch *Run) []string {
	v := reflect.ValueOf(launch).Elem()
	var set []string
	for name, phase := range runFieldPhases {
		if phase != mintedField || strings.Contains(name, ".") {
			continue
		}
		if !v.FieldByName(name).IsZero() {
			set = append(set, name)
		}
	}
	slices.Sort(set)
	return set
}

// launchReading is phase 0's reading of a launch (readLaunch).
type launchReading struct {
	// run is the launch, copied.
	run Run
	// inexact is the exact codec's refusal of the launch's inputs, nil when
	// run holds their exact copy.
	inexact error
}

// readLaunch is phase 0's one reading of a launch's inputs (ADR-181 D3). It
// copies launch through the exact codec (copyLaunchExact) when the codec
// copies the inputs. Otherwise it copies launch with each input the codec
// refuses as a legacy record reads it back (legacyLaunchInputs), and keeps
// the codec's refusal: a legacy birth stores those inputs, a birth that
// records its inputs exactly refuses them (SealLaunchBirth). A launch's
// inputs are the only values the codec owns (checkLaunchValues), so its
// refusal of the launch is theirs.
//
// A legacy birth records the copy: encoding/json writes each input the codec
// copies as it writes the input, and BSON gives each of its numbers the kind
// it gives the input. Only an input the codec refuses is read back, so a
// legacy JSON record is the one the inputs give, and a legacy BSON record
// holds that input's reading until a legacy start's save writes the
// launcher's own inputs: a number written as an integer text within int64 is
// a 64-bit integer, any other number a double (an integer text past int64
// loses its digits past a double's precision), a time.Time its RFC 3339 text.
// A number no double holds (a *big.Int of 10^400, a json.RawMessage of 1e400)
// is refused by the Mongo seal, naming its input. An input the codec copies
// reaches that seal as given, as it does when the codec refuses no input, so
// one the BSON driver cannot encode (a uint64 past int64, a uintptr) is
// refused there, naming it, whatever its siblings hold. An input that a
// legacy JSON record nests deeper than encoding/json reads back, the run and
// its inputs object counted, is refused here, naming it, whether the codec
// copies or refuses it: no legacy record holds it, a JSON one by that limit, a
// BSON one by the server's (180 levels) (legacyKeptInput,
// legacyLaunchInput). A name the codec refuses may read as a sibling's name:
// the reading keeps the one encoding/json writes later (legacyLaunchInputs).
// A reading its context ends is no refusal: it returns the context's error.
func readLaunch(ctx context.Context, launch *Run) (launchReading, error) {
	frozen, err := copyLaunchExact(ctx, launch)
	if err == nil || !errors.Is(err, valuecodec.ErrUnsupportedValue) {
		return launchReading{run: frozen}, err
	}
	inexact := err
	inputs, err := legacyLaunchInputs(ctx, launch.Inputs)
	if isContextEnd(ctx, err) {
		return launchReading{}, fmt.Errorf("run %s: read its launch inputs: %w", launch.ID, err)
	}
	if err != nil {
		return launchReading{}, fmt.Errorf("%w; a legacy record cannot hold them either: %w", inexact, err)
	}
	read := *launch
	read.Inputs = inputs
	if frozen, err = copyLaunchExact(ctx, &read); err != nil {
		return launchReading{}, err
	}
	return launchReading{run: frozen, inexact: inexact}, nil
}

// legacyLaunchInputs is inputs as a legacy record reads them back, read per
// top-level input: an input the exact codec copies is kept as given, and only
// one it refuses is written by encoding/json, as the legacy record codec
// writes a run (EncodeValueRecordJSON), and read back with each number kept
// as the text it was written as (json.Number), so that encoding/json writes
// the reading as it wrote the input. A name or a string that is no UTF-8
// reads one U+FFFD per byte that starts no UTF-8 sequence; two names that
// read the same read as the one encoding/json writes last, the later in byte
// order of the names as given.
func legacyLaunchInputs(ctx context.Context, inputs map[string]any) (map[string]any, error) {
	names := make([]string, 0, len(inputs))
	for name := range inputs {
		names = append(names, name)
	}
	slices.Sort(names)
	read := make(map[string]any, len(names))
	for _, name := range names {
		value := inputs[name]
		frame, err := valuecodec.EncodeValue(ctx, map[string]any{name: value})
		if err == nil {
			if err := legacyKeptInput(frame); err != nil {
				return nil, fmt.Errorf("input %q: %w", name, err)
			}
			read[name] = value
			continue
		}
		if !errors.Is(err, valuecodec.ErrUnsupportedValue) {
			return nil, err
		}
		readName, readValue, err := legacyLaunchInput(name, value)
		if err != nil {
			return nil, fmt.Errorf("input %q: %w", name, err)
		}
		read[readName] = readValue
	}
	return read, nil
}

// legacyJSONMaxDepth is the deepest nesting encoding/json reads back, the
// limit of the scanner json.Indent, json.Valid and its decoders share.
const legacyJSONMaxDepth = 10000

// legacyRunEnvelope is the nesting a legacy JSON record puts around its
// inputs object: the run object.
const legacyRunEnvelope = 1

// legacyKeptInput checks that a legacy JSON record reads back an input the
// exact codec copies, which the reading keeps as given (legacyLaunchInputs),
// from frame, the codec's encoding of {name: input}: encoding/json nests such
// a value as its frame nests arrays and objects, and phase 0 refuses one a
// record nests deeper than its reader reads back, as it refuses a refused
// input that deep (legacyLaunchInput). The depth is read off the frame, never
// through encoding/json, whose writer recurses once per level.
func legacyKeptInput(frame []any) error {
	depth, err := frameNesting(frame)
	if err != nil {
		return err
	}
	if legacyRunEnvelope+depth > legacyJSONMaxDepth {
		return fmt.Errorf("a legacy JSON record nests it %d levels deep, past the %d levels encoding/json reads back", legacyRunEnvelope+depth, legacyJSONMaxDepth)
	}
	return nil
}

// frameNesting is how deep the arrays and objects of an exact frame
// (valuecodec.EncodeValue) nest. The codec numbers a node before its
// children, so one pass in node order gives each child its parent's depth.
func frameNesting(frame []any) (int, error) {
	malformed := func(why string) (int, error) {
		return 0, fmt.Errorf("%w: exact frame: %s", ErrInvalidValueFormat, why)
	}
	if len(frame) != 2 {
		return malformed("not a version and its nodes")
	}
	nodes, ok := frame[1].([]any)
	if !ok {
		return malformed("no node list")
	}
	enclosing := make([]int, len(nodes))
	deepest := 0
	for id, n := range nodes {
		node, ok := n.([]any)
		if !ok || len(node) != 2 {
			return malformed(fmt.Sprintf("node %d is not a kind and its payload", id))
		}
		kind, _ := node[0].(string)
		if kind != "array" && kind != "object" {
			continue
		}
		items, ok := node[1].([]any)
		if !ok {
			return malformed(fmt.Sprintf("%s node %d holds no item list", kind, id))
		}
		depth := enclosing[id] + 1
		deepest = max(deepest, depth)
		for _, item := range items {
			if kind == "object" {
				pair, ok := item.([]any)
				if !ok || len(pair) != 2 {
					return malformed(fmt.Sprintf("object node %d holds a member that is no key and value", id))
				}
				item = pair[1]
			}
			child, ok := item.(int)
			if !ok || child <= id || child >= len(nodes) {
				return malformed(fmt.Sprintf("%s node %d names no later node", kind, id))
			}
			enclosing[child] = depth
		}
	}
	return deepest, nil
}

// legacyLaunchInput is one input as a legacy record reads it back
// (legacyLaunchInputs): its name and its value. A value the record nests
// deeper than encoding/json reads back is refused with the reader's error.
func legacyLaunchInput(name string, value any) (string, any, error) {
	raw, err := json.Marshal(map[string]any{name: value})
	if err != nil {
		return "", nil, err
	}
	record := slices.Concat([]byte(`{"inputs":`), raw, []byte(`}`))
	if !json.Valid(record) {
		// The reader refuses what json.Valid refuses, and its refusal states why.
		return "", nil, fmt.Errorf("a legacy JSON record cannot read it back: %w", json.Unmarshal(record, new(json.RawMessage)))
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var read map[string]any
	if err := dec.Decode(&read); err != nil {
		return "", nil, err
	}
	if len(read) == 1 {
		for readName, readValue := range read {
			return readName, readValue, nil
		}
	}
	return "", nil, fmt.Errorf("encoding/json read %d inputs back from one", len(read))
}

// isContextEnd reports whether err is ctx's end: ctx has ended, and err is a
// cancellation or a deadline. A value whose own encoding reports one under a
// live ctx is a launch value no record holds, refused as one.
func isContextEnd(ctx context.Context, err error) bool {
	return ctx.Err() != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded))
}

// copyLaunchExact copies launch through the exact run codec: the round trip
// validates every value the codec owns (Inputs) and detaches every value the
// caller still holds. The fields JSON omits (SchemaVersion, FrozenProgram,
// SourceOmitted) are zero in a launch (checkLaunchValues). A copy its context
// ends is no refusal: it returns the context's error, untyped.
func copyLaunchExact(ctx context.Context, launch *Run) (Run, error) {
	codec, err := ExactRecordCodec(ExactRun)
	if err != nil {
		return Run{}, err
	}
	raw, err := codec.EncodeJSON(ctx, launch)
	if isContextEnd(ctx, err) {
		return Run{}, fmt.Errorf("run %s: copy its launch values: %w", launch.ID, err)
	}
	if err != nil {
		return Run{}, fmt.Errorf("%w: run %s: the exact codec refuses its launch values: %w", ErrRunLaunchPreimage, launch.ID, err)
	}
	var out Run
	if err := codec.DecodeJSON(ctx, raw, &out); isContextEnd(ctx, err) {
		return Run{}, fmt.Errorf("run %s: copy its launch values: %w", launch.ID, err)
	} else if err != nil {
		return Run{}, fmt.Errorf("%w: run %s: copy its launch values: %w", ErrRunLaunchPreimage, launch.ID, err)
	}
	return out, nil
}

// RunLaunchAdmission is what a launch's admission (phase 1) joins to its
// preimage. A nil or empty field joins nothing.
type RunLaunchAdmission struct {
	// Inputs are the inputs the admission injects (a review mode, the derived
	// plan_review and llm_families): each replaces the launch's value of its
	// name, and an input an earlier admission injected is refused.
	Inputs map[string]any
	// PinnedProviders are the providers the launch's routes pin.
	PinnedProviders []string
	// CredStamp is the stamp the sealed credentials derive (RunCredStamp.Apply).
	CredStamp *RunCredStamp
	// ContentBoundary is the content boundary the credentials resolve.
	ContentBoundary *RunContentBoundary
	// ExecutionContext is the resolved execution context, normalized here.
	ExecutionContext *ExecutionContext
	// Park parks the launch: the run is born failed_resumable on the park's
	// code and error, its retry armed by the birth's own insert. Only a store
	// that hosts the capacity park (CapacityParker) seals a parked preimage.
	Park *CapacityPark
}

// Admit is phase 1: it joins a's outputs to the preimage, each copied and
// validated by the exact codec. An output the launch or an earlier
// admission already set is refused, never overwritten; injected inputs
// replace the launch's value of their name. An empty field joins nothing
// (RunLaunchAdmission): an empty pin list leaves the pins to a later
// admission. A sealed preimage admits nothing: its birth is already
// encoded.
func (p *RunLaunchPreimage) Admit(ctx context.Context, a RunLaunchAdmission) error {
	if p == nil {
		return fmt.Errorf("%w: no preimage", ErrRunLaunchPreimage)
	}
	if ctx == nil {
		return fmt.Errorf("%w: nil context", ErrInvalidValueFormat)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if p.sealed {
		return fmt.Errorf("%w: run %s is sealed: admission outputs join the preimage before its birth is encoded", ErrRunLaunchPreimage, p.spec.ID)
	}
	if !p.exact {
		return fmt.Errorf("%w: run %s was frozen from a creation spec, which admits no output", ErrRunLaunchPreimage, p.spec.ID)
	}
	next := p.launch
	twice := func(what string) error {
		return fmt.Errorf("%w: run %s already holds %s: an admission output has one source", ErrRunLaunchPreimage, p.spec.ID, what)
	}
	if len(a.Inputs) > 0 {
		// A plain range, not maps.Keys: the launch-map pin reads any `maps.…`
		// on a field named Inputs as a rewrite, and this one only reads the
		// names an admission injects, which are not a run's.
		names := make([]string, 0, len(a.Inputs))
		for name := range a.Inputs {
			names = append(names, name)
		}
		slices.Sort(names)
		for _, name := range names {
			if p.injected[name] {
				return twice(fmt.Sprintf("the injected input %q", name))
			}
		}
		inputs := make(map[string]any, len(next.Inputs)+len(a.Inputs))
		maps.Copy(inputs, next.Inputs)
		maps.Copy(inputs, a.Inputs)
		next.Inputs = inputs
	}
	if a.PinnedProviders != nil {
		if len(next.PinnedProviders) > 0 {
			return twice("pinned providers")
		}
		next.PinnedProviders = a.PinnedProviders
	}
	if a.CredStamp != nil {
		if len(next.CredFingerprints) > 0 || len(next.CapacitySubjects) > 0 || next.CapacityStampedFor != "" || len(next.CredentialTiers) > 0 || next.SkippedCredReopensAt != nil {
			return twice("a credential stamp")
		}
		a.CredStamp.Apply(&next)
	}
	if a.ContentBoundary != nil {
		if next.ContentBoundary != nil {
			return twice("a content boundary")
		}
		next.ContentBoundary = a.ContentBoundary
	}
	if a.ExecutionContext != nil {
		if next.ExecutionContext != nil {
			return twice("an execution context")
		}
		ec := a.ExecutionContext.Clone()
		if err := ec.Normalize(); err != nil {
			return err
		}
		next.ExecutionContext = ec
	}
	var park *CapacityPark
	if a.Park != nil {
		if p.park != nil {
			return twice("a park")
		}
		if err := a.Park.ValidateRetry(); err != nil {
			return err
		}
		if a.Park.Frozen != nil {
			return fmt.Errorf("%w: run %s: a launch's park freezes no program, the launch never started", ErrRunLaunchPreimage, p.spec.ID)
		}
		if p.spec.Status != "" && p.spec.Status != RunStatusQueued {
			return fmt.Errorf("%w: run %s: a park parks a queued launch, and this one is born %s", ErrRunLaunchPreimage, p.spec.ID, p.spec.Status)
		}
		next.Status, next.FailureCode = RunStatusFailedResumable, a.Park.Code
		if a.Park.Error != "" {
			next.Error = a.Park.Error
		}
		copy := *a.Park
		park = &copy
	}
	frozen, err := copyLaunchExact(ctx, &next)
	if err != nil {
		return err
	}
	p.launch = frozen
	for name := range a.Inputs {
		if p.injected == nil {
			p.injected = make(map[string]bool, len(a.Inputs))
		}
		p.injected[name] = true
	}
	if park != nil {
		p.park = park
		p.spec.Status = RunStatusQueued
	}
	p.admitted = true
	return nil
}

// creationSpec is the creation spec of the launch p freezes, for a store
// that births no preimage (LaunchBirthInvocation): its run ID, workflow
// name, parent, bot and inputs, the binding left to the store's creation
// path. A preimage holding what no creation spec states (an admission
// output, a park, a submission attempt, a birth status) has none.
func (p *RunLaunchPreimage) creationSpec() (RunCreateSpec, error) {
	if p.spec.Status != "" {
		return RunCreateSpec{}, fmt.Errorf("%w: run %s holds a birth status, which no creation spec states", ErrRunLaunchPreimage, p.spec.ID)
	}
	return p.reservedCreationSpec()
}

// reservedCreationSpec is creationSpec with the birth status the launch
// states, which a reservation's Publish takes (LaunchBirthInvocation with a
// reservation that publishes no preimage).
func (p *RunLaunchPreimage) reservedCreationSpec() (RunCreateSpec, error) {
	if p.admitted || p.park != nil || p.submission {
		return RunCreateSpec{}, fmt.Errorf("%w: run %s holds an admission output, a park or a submission attempt, which no creation spec states", ErrRunLaunchPreimage, p.spec.ID)
	}
	inputs := p.launch.Inputs
	return RunCreateSpec{ID: p.spec.ID, WorkflowName: p.spec.WorkflowName, ParentRunID: p.spec.ParentRunID, BotID: p.spec.BotID, Inputs: inputs, Status: p.spec.Status}, nil
}

// RunID is the ID of the run p births.
func (p *RunLaunchPreimage) RunID() string { return p.spec.ID }

// ParentRunID is the parent p's run names, empty for a root.
func (p *RunLaunchPreimage) ParentRunID() string { return p.spec.ParentRunID }

// CheckReservedLaunch is a RunLaunchReservation's check of p before it reads
// anything: p is the launch of the run id the reservation holds, and a birth
// the reservation can publish. A child shares its parent's format (ADR-181
// D4), which its preimage captured, so a child whose parent is in another
// format than the reservation's is refused here; any other birth is held to
// format by the store's own check of what it minted. A park parks a queued
// launch, never a reserved one, which executes at once.
func CheckReservedLaunch(p *RunLaunchPreimage, id string, format ValueFormat) error {
	if p == nil {
		return fmt.Errorf("%w: no preimage", ErrRunLaunchPreimage)
	}
	if p.spec.ID != id {
		return fmt.Errorf("%w: the reservation holds run %s, and the preimage is run %s's", ErrValueFormatChanged, id, p.spec.ID)
	}
	if p.park != nil || p.submission {
		return fmt.Errorf("%w: run %s is reserved for an execution that starts at once, and its preimage parks or records a queued submission", ErrRunLaunchPreimage, id)
	}
	inherited := p.spec.Format
	if p.spec.storeBinding {
		if p.spec.ParentRunID == "" {
			return nil
		}
		inherited = p.spec.parentFormat.Format
	}
	if inherited != format {
		return fmt.Errorf("%w: run %s was reserved in format %d, and its preimage is born in format %d", ErrValueFormatChanged, id, format, inherited)
	}
	return nil
}

// RecordSubmissionAttempt makes the birth record its queued attempt as the
// launch's submission attempt: the store mints Run.SubmissionAttemptAt equal
// to the QueuedAt it mints, which a keyed submission reads
// (runview.QueuedBySubmission). The birth must be queued.
func (p *RunLaunchPreimage) RecordSubmissionAttempt() error {
	if p == nil {
		return fmt.Errorf("%w: no preimage", ErrRunLaunchPreimage)
	}
	if p.sealed {
		return fmt.Errorf("%w: run %s is sealed", ErrRunLaunchPreimage, p.spec.ID)
	}
	p.submission = true
	return nil
}

// Format is the value format the resolution births.
func (r *LaunchResolution) Format() ValueFormat { return ValueFormat(r.run.FormatVersion) }

// Park is the park the launch is born on, nil when it is not parked.
func (r *LaunchResolution) Park() *CapacityPark {
	if r.park == nil {
		return nil
	}
	park := *r.park
	return &park
}

// Mint returns the run the resolution births, with what the store mints:
// the birth identity, the execution epoch, version 1, and now as its
// creation, update and, for a queued launch, its queued attempt (and its
// submission attempt when the preimage records one). Call it once per seal.
// Only an Exact × Incarnation birth keeps the birth budget its launch
// carries (Run.BirthBudget): a run of any other binding is born without it.
func (r *LaunchResolution) Mint(now time.Time) *Run {
	born := r.run
	if format, protocol := ExactBirths.Binding(); ValueFormat(born.FormatVersion) != format || born.DataProtocol != protocol {
		born.BirthBudget = nil
	}
	born.BirthID = NewRunBirthID()
	born.ExecutionEpoch = NewExecutionEpoch()
	born.CASVersion = 1
	born.CreatedAt, born.UpdatedAt = now, now
	if r.spec.Status == RunStatusQueued {
		at := now
		born.QueuedAt = &at
		if r.submission {
			submitted := now
			born.SubmissionAttemptAt = &submitted
		}
	}
	return &born
}

// birthContext is the context a preimage is born under: a store-bound
// birth reads its parent under the binding phase 0 captured, never under the
// caller's; an explicit binding keeps the caller's context, as the creators
// always have.
func (p *RunLaunchPreimage) birthContext(ctx context.Context) context.Context {
	if p.spec.storeBinding {
		return WithoutRunDataBinding(ctx)
	}
	return ctx
}

// RunLaunchCreator is a store that births a preimage in one insert
// (ADR-181 D3, phase 2). SealRunLaunch reads the birth policy and the parent
// (ResolveLaunchBirth), mints once and encodes once; it writes nothing. The
// returned birth's Insert performs only database operations on those bytes,
// so a guard may replay it (PersistLaunchBirth).
type RunLaunchCreator interface {
	SealRunLaunch(context.Context, *RunLaunchPreimage) (RunLaunchBirth, error)
}

// AsRunLaunchCreator returns s as RunLaunchCreator, or nil.
func AsRunLaunchCreator(s RunStore) RunLaunchCreator { return capability[RunLaunchCreator](s) }

// RunLaunchBirth is a sealed preimage: the one encoding of the run its store
// minted, and the database operations that insert it. It hands out no
// receipt: an Insert may run in a transaction its caller still aborts, so
// the born run is adopted only by PersistLaunchBirth, once its guard
// returned nil, and by the store's own creators, once their own transaction
// committed (ADR-181 D3).
type RunLaunchBirth interface {
	// Insert performs the birth's database operations on its encoding: each
	// call writes the same bytes, so a guard's replay inserts the same birth.
	Insert(context.Context) error
	// Encoding is a copy of the bytes every Insert writes.
	Encoding() []byte
	// BirthID is the birth identity the store minted at the seal.
	BirthID() string
	// receipt is the born run once an Insert returned nil. Write a
	// post-birth field through its granular writer, never by saving it.
	receipt() (*Run, error)
}

// sealedLaunchBirth is the RunLaunchBirth SealLaunchBirth returns.
type sealedLaunchBirth struct {
	mu       sync.Mutex
	run      Run
	encoding []byte
	insert   func(context.Context, []byte) error
	inserted bool
}

// SealLaunchBirth is how a RunLaunchCreator returns its phase 2: born is the
// run res minted, encoding its document's one encoding, and insert the
// store's database operations, which receive a copy of encoding on every
// call and call res.Verify first. Sealing p ends its admission.
//
// A birth in a format other than the legacy one records its inputs exactly:
// it is refused when the exact codec refused the launch's inputs at phase 0
// (readLaunch), whose reading the store would otherwise record in their
// place. The preimage stays unsealed, and nothing was written.
func SealLaunchBirth(p *RunLaunchPreimage, res *LaunchResolution, born *Run, encoding []byte, insert func(context.Context, []byte) error) (RunLaunchBirth, error) {
	if p == nil || res == nil || born == nil || insert == nil || len(encoding) == 0 {
		return nil, fmt.Errorf("%w: an incomplete seal", ErrRunLaunchPreimage)
	}
	if born.ID != res.spec.ID || born.BirthID == "" || born.ExecutionEpoch == "" || born.CASVersion != 1 || born.CreatedAt.IsZero() {
		return nil, fmt.Errorf("%w: run %s: the seal holds no minted birth", ErrRunLaunchPreimage, res.spec.ID)
	}
	if p.inexact != nil {
		if format, err := NormalizeValueFormat(born.FormatVersion); err != nil || format != LegacyValueFormat {
			return nil, fmt.Errorf("%w, and its birth in format %d × protocol %d records them exactly", p.inexact, born.FormatVersion, born.DataProtocol)
		}
	}
	p.sealed = true
	return &sealedLaunchBirth{run: *born, encoding: slices.Clone(encoding), insert: insert}, nil
}

func (b *sealedLaunchBirth) Insert(ctx context.Context) error {
	if err := b.insert(ctx, slices.Clone(b.encoding)); err != nil {
		return err
	}
	b.mu.Lock()
	b.inserted = true
	b.mu.Unlock()
	return nil
}

func (b *sealedLaunchBirth) receipt() (*Run, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.inserted {
		return nil, fmt.Errorf("%w: run %s was never inserted", ErrRunLaunchPreimage, b.run.ID)
	}
	r := b.run
	return &r, nil
}

func (b *sealedLaunchBirth) Encoding() []byte { return slices.Clone(b.encoding) }

func (b *sealedLaunchBirth) BirthID() string { return b.run.BirthID }
