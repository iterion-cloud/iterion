package store

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// birthHop is one step of a creation path toward the birth policy: the call
// the declaration's body makes, and the inventory entry that call lands in.
// An empty next ends the path: call is then a policy consult, or, for a
// decorator, the creation method of the store it wraps, which the inventory
// holds on its own.
type birthHop struct {
	call      string
	next      string
	decorates bool
}

// birthPolicyConsults are the calls that read the birth policy inside the
// birth (ADR-181 D2).
var birthPolicyConsults = map[string]bool{"ResolveBirth": true, "RequireLegacyBirth": true, "BirthPolicyOf": true}

// birthCreationNames name the declarations that birth a run: a method or
// function so named, outside tests, is a creation path. Publish counts when
// one of its parameters is a RunCreateSpec; PublishLaunch is a reservation's
// publication of a launch preimage (RunLaunchReservation).
var birthCreationNames = map[string]bool{"CreateRun": true, "CreateChildRun": true, "CreateRunWithValueFormat": true, "SaveRun": true, "SaveParkedLaunchRun": true, "Publish": true, "PublishLaunch": true, "SealRunLaunch": true, "PersistLaunchBirth": true}

const (
	fsCreate      = "pkg/store/run_create_fs.go FilesystemRunStore.CreateRunWithValueFormat"
	fsPublish     = "pkg/store/run_birth_fs.go filesystemRunBirth.publish"
	launchPersist = "pkg/store/launch_persistence.go PersistLaunchBirth"
	fsNewRun      = "pkg/store/run_create_fs.go FilesystemRunStore.newRunFromSpec"
	fsSeal        = "pkg/store/run_create_fs.go FilesystemRunStore.SealRunLaunch"
	fsWriteLocked = "pkg/store/store_run.go FilesystemRunStore.writeRunLockedContext"
	fsWriteTail   = "pkg/store/store_run.go FilesystemRunStore.writeRunLockedWithNextEpoch"
	mongoCreate   = "pkg/store/mongo/run_create.go Store.CreateRunWithValueFormat"
	mongoResolve  = "pkg/store/mongo/run_create.go Store.resolveLaunch"
	mongoSave     = "pkg/store/mongo/runs.go Store.saveRun"
	launchResolve = "pkg/store/birth_policy.go ResolveLaunchBirth"
	launchVerify  = "pkg/store/birth_policy.go LaunchResolution.Verify"
)

// birthPaths is the committed birth inventory (ADR-181 D5a): every creation
// path of the module, and every step between one and the birth policy,
// keyed "<file> <Receiver.>Name". TestEveryBirthPathConsultsThePolicy holds
// it to the tree both ways.
var birthPaths = map[string]birthHop{
	"pkg/store/store_run.go FilesystemRunStore.CreateRun":      {call: "CreateRunWithValueFormat", next: fsCreate},
	"pkg/store/store_run.go FilesystemRunStore.CreateChildRun": {call: "CreateRunWithValueFormat", next: fsCreate},
	fsCreate:      {call: "SealRunLaunch", next: fsSeal},
	launchPersist: {call: "SealRunLaunch", decorates: true},
	fsSeal:        {call: "Verify", next: launchVerify},
	fsNewRun:      {call: "ResolveLaunchBirth", next: launchResolve},
	launchResolve: {call: "ResolveBirth"},
	launchVerify:  {call: "ResolveBirth"},
	"pkg/store/run_birth_fs.go filesystemRunBirth.Publish":       {call: "publish", next: fsPublish},
	"pkg/store/run_birth_fs.go filesystemRunBirth.PublishLaunch": {call: "publish", next: fsPublish},
	fsPublish: {call: "newRunFromSpec", next: fsNewRun},
	"pkg/store/store_run.go FilesystemRunStore.SaveRun": {call: "writeRunLockedContext", next: fsWriteLocked},
	fsWriteLocked: {call: "writeRunLockedWithNextEpoch", next: fsWriteTail},
	fsWriteTail:   {call: "RequireLegacyBirth"},
	"pkg/store/run_create.go CreateRunWithValueFormat": {call: "RequireLegacyBirth"},
	"pkg/store/mongo/runs.go Store.CreateRun":          {call: "CreateRunWithValueFormat", next: mongoCreate},
	"pkg/store/mongo/runs.go Store.CreateChildRun":     {call: "CreateRunWithValueFormat", next: mongoCreate},
	mongoCreate:  {call: "resolveLaunch", next: mongoResolve},
	mongoResolve: {call: "ResolveLaunchBirth", next: launchResolve},
	"pkg/store/mongo/run_create.go Store.SealRunLaunch":             {call: "resolveLaunch", next: mongoResolve},
	"pkg/store/mongo/run_create.go Store.insertRunLaunchIn":         {call: "Verify", next: launchVerify},
	"pkg/store/mongo/run_birth.go runBirth.Publish":                 {call: "CreateRunWithValueFormat", next: mongoCreate},
	"pkg/store/mongo/run_birth.go runBirth.PublishLaunch":           {call: "PersistLaunchBirth", next: launchPersist},
	"pkg/store/mongo/runs.go Store.SaveRun":                         {call: "saveRun", next: mongoSave},
	mongoSave:                                                       {call: "RequireLegacyBirth"},
	"pkg/store/mongo/capacity_transit.go Store.SaveParkedLaunchRun": {call: "saveRun", next: mongoSave},
}

// birthPrimitiveExempt names the declarations that write a run document
// through a birth primitive (birthPrimitive) and birth no run, each with
// why. Every other declaration holding a primitive is in birthPaths.
var birthPrimitiveExempt = map[string]string{
	"pkg/store/store_run.go FilesystemRunStore.writeRunNewContext":          "the exclusive-create primitive itself: its callers are creation paths",
	"pkg/store/mongo/value_records.go Store.withValueRecordWrite":           "a placeholder inserted and deleted in one transaction: no run is born",
	"pkg/store/mongo/value_delete.go Store.beginValueDeletion":              "the tombstone of a run with no document: it records a deletion, no live run",
	"pkg/store/run_complete_fs.go FilesystemRunStore.writeLaunchCompletion": "a completion rewrites the run.json of a run its lock read at the completion's version: no run is born",
}

// TestEveryBirthPathConsultsThePolicy is the creation boundary's guard
// (ADR-181 D5a). It parses every non-test Go file of the module, of every
// build tag, and finds each creation path: a declaration named as one
// (birthCreationNames), or one whose body writes a run document through a
// birth primitive (birthPrimitive). It refuses a creation path missing from
// birthPaths (birthPrimitiveExempt excepted), an entry of either table that
// names no declaration, an exemption that holds no primitive, and a path
// whose bodies do not make their recorded calls down to a policy consult. It
// reads syntax: a consult behind a condition counts, and a run document
// written through a path held in a variable, an upsert option or insert
// model built in another declaration, or a helper the primitives do not
// name, escapes it.
func TestEveryBirthPathConsultsThePolicy(t *testing.T) {
	t.Parallel()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatalf("module root %s: %v", root, err)
	}
	if problems := checkBirthPaths(t, root, birthPaths, birthPrimitiveExempt); len(problems) > 0 {
		t.Errorf("birth inventory (birthPaths) and the tree disagree:\n  %s", strings.Join(problems, "\n  "))
	}
}

// TestBirthPathGuardBites runs the guard over a fixture tree: a creation
// path that never reaches a consult, one the inventory misses, a declaration
// under another name that writes a run document through each birth
// primitive (a staged run directory published whole in a file that names no
// other primitive, an upsert option and models held in variables included),
// an entry that names nothing and an exemption that holds no primitive are
// each reported; a read of the run document, a rename that moves it or its
// directory away, a file written under the run directory, an update without
// upsert, an upsert on another collection and an exempt primitive are not.
func TestBirthPathGuardBites(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	src := `package x

type S struct{}
type Spec struct{}
type RunCreateSpec struct{}

func (s *S) CreateRun() { s.create() }
func (s *S) create()    { ResolveBirth() }
func (s *S) SaveRun()   { s.write() }
func (s *S) write()     {}
func (s *S) CreateChildRun() {}
func (s *S) Publish(RunCreateSpec) { s.create() }
func (s *S) Publish2(Spec) {}
func ResolveBirth() {}

func (s *S) Import()      { s.writeRunNewContext(nil, nil) }
func (s *S) Stage()       { WriteFileAtomicNew(filepath.Join(s.stage, "run.json"), nil, 0) }
func (s *S) Rewrite()     { writeFileAtomic(s.runJSONPath("r"), nil, 0) }
func (s *S) Insert()      { s.runs.InsertOne(nil, nil) }
func (s *S) Upsert()      { s.primaryRuns().UpdateOne(nil, nil, nil, options.UpdateOne().SetUpsert(true)) }
func (s *S) Placeholder() { s.runs.InsertOne(nil, nil) }
func (s *S) Read()        { os.ReadFile(s.runJSONPath("r")) }
func (s *S) Touch()       { s.runs.UpdateOne(nil, nil, nil) }
func (s *S) Turns()       { s.runTurns.ReplaceOne(nil, nil, nil, options.Replace().SetUpsert(true)) }
func (s *S) Stale()       {}
func (s *S) Restore()     { os.Rename(s.tmp, s.runJSONPath("r")) }
func (s *S) Linked()      { os.Link(s.tmp, filepath.Join(s.stage, "run.json")) }
func (s *S) Pointed()     { os.Symlink(s.tmp, s.runJSONPath("r")) }
func (s *S) Archive()     { os.Rename(s.runJSONPath("r"), s.backup) }
func (s *S) Evict()       { os.Rename(s.runDir("r"), s.trash) }
func (s *S) Scratch()     { WriteFileAtomic(filepath.Join(s.runDir("r"), "scratch.json"), nil, 0) }
func (s *S) Opts() {
	o := options.UpdateOne().SetUpsert(true)
	s.runs.UpdateOne(nil, nil, nil, o)
}
func (s *S) Bulk() {
	models := []mongo.WriteModel{mongo.NewReplaceOneModel().SetUpsert(true)}
	s.runs.BulkWrite(nil, models)
}
func (s *S) BulkInsert() {
	models := []mongo.WriteModel{mongo.NewInsertOneModel()}
	s.runs.BulkWrite(nil, models)
}
`
	if err := os.MkdirAll(filepath.Join(root, "x"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "x", "x.go"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "x", "adopt.go"), []byte("package x\n\nfunc (s *S) Adopt() { RenameNoReplace(s.stage, s.runDir(\"r\")) }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "x", "x_test.go"), []byte("package x\n\nfunc (s *S) CreateRunWithValueFormat() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	inventory := map[string]birthHop{
		"x/x.go S.CreateRun": {call: "create", next: "x/x.go S.create"},
		"x/x.go S.create":    {call: "ResolveBirth"},
		"x/x.go S.SaveRun":   {call: "write", next: "x/x.go S.write"},
		"x/x.go S.write":     {call: "RequireLegacyBirth"},
		"x/x.go S.Gone":      {call: "ResolveBirth"},
	}
	exempt := map[string]string{
		"x/x.go S.Placeholder": "inserted and deleted in one transaction",
		"x/x.go S.Stale":       "holds no primitive",
		"x/x.go S.Vanished":    "names nothing",
	}
	got := checkBirthPaths(t, root, inventory, exempt)
	for _, want := range []string{
		"x/x.go S.write does not call RequireLegacyBirth",
		"x/x.go S.CreateChildRun is a creation path missing from the inventory",
		"x/x.go S.Publish is a creation path missing from the inventory",
		"x/x.go S.Import is a creation path missing from the inventory",
		"x/x.go S.Stage is a creation path missing from the inventory",
		"x/x.go S.Rewrite is a creation path missing from the inventory",
		"x/x.go S.Insert is a creation path missing from the inventory",
		"x/x.go S.Upsert is a creation path missing from the inventory",
		"x/adopt.go S.Adopt is a creation path missing from the inventory",
		"x/x.go S.Restore is a creation path missing from the inventory",
		"x/x.go S.Linked is a creation path missing from the inventory",
		"x/x.go S.Pointed is a creation path missing from the inventory",
		"x/x.go S.Opts is a creation path missing from the inventory",
		"x/x.go S.Bulk is a creation path missing from the inventory",
		"x/x.go S.BulkInsert is a creation path missing from the inventory",
		"x/x.go S.Gone names no declaration",
		"x/x.go S.Stale is exempt and holds no birth primitive",
		"x/x.go S.Vanished is exempt and names no declaration",
	} {
		if !slices.Contains(got, want) {
			t.Errorf("guard missed %q; reported %q", want, got)
		}
	}
	for _, unwanted := range []string{"S.CreateRun ", "S.create ", "Publish2", "CreateRunWithValueFormat", "S.Placeholder ", "S.Read ", "S.Touch ", "S.Turns ", "S.Archive ", "S.Evict ", "S.Scratch "} {
		for _, p := range got {
			if strings.Contains(p+" ", unwanted) {
				t.Errorf("guard reported %q", p)
			}
		}
	}
}

// birthSite is one entry of the D5b inventory (ADR-181 D5(b)): a site
// outside the store packages that names a denied creation (deniedBirthCalls)
// or a denied invocation type (deniedBirthTypes) count times, the unit of the ADR-181 series that
// moves it to the launch preimage port (arm), and the policy it is born
// under until then.
type birthSite struct {
	count  int
	arm    string
	policy string
}

// deniedBirthCalls are the creations D5b denies outside the store packages,
// named by a call or a method value: a selector naming one of them.
var deniedBirthCalls = map[string]bool{"CreateRun": true, "CreateChildRun": true, "CreateRunWithValueFormat": true, "AsRunValueFormatCreator": true, "SaveParkedLaunchRun": true}

// deniedBirthTypes are the invocation types D5b denies outside the store
// packages: each births through a creation spec, never through a launch
// preimage. A value of one is made from a selector naming it, wherever the
// selector stands: a literal's type, a variable's, an alias's or a
// conversion's, new's argument, a type argument.
var deniedBirthTypes = map[string]bool{"NewLegacyRunInvocation": true, "ReservedRunInvocation": true}

// birthStoreImport is the import path of the store packages: pkg/store and
// every package below it.
const birthStoreImport = "github.com/iterion-cloud/iterion/pkg/store"

// birthSites is the committed D5b inventory, keyed "<file> <declaration>
// <name>": the declaration is "<Receiver.>Name" of the function the site is
// in, "-" outside any. TestEveryBirthSiteIsInventoried holds it to the tree
// both ways. The local launchers (Exact P6) birth through the launch
// preimage port and hold no entry: cli run (pkg/cli/run.go), the
// dispatcher's engine runner (pkg/dispatcher/engine_runner.go), the runview
// in-process launch (pkg/runview/service_launch.go), dryrun (pkg/dryrun),
// botreplay's record (pkg/botreplay) and the engine's own direct birth
// (pkg/runtime/engine_run.go). Nor does the fork (Exact P7b,
// pkg/runview/fork.go): a legacy child through store.NewRunInvocation, an
// Exact one from its launch preimage. Neither do the sub-bot children of the
// four sub-bot launchers, through the lease seam
// (pkg/runview/subbot_invocation.go), the pipeline-queued root
// (pkg/runview/pipeline_scheduler.go) and the dispatcher's heartbeat
// decorator, which births nothing of its own (Exact P7a). The operator MCP's
// local run (pkg/operatormcp/tools_local.go) births nothing either: its
// detached `iterion run --background` births the run as cli run does
// (#4418). A denied name at any of them is red. The sub-bot birth scenarios
// the four launchers' tests share (internal/subbottest) birth their fixture
// parents directly: test support, listed with its arm.
var birthSites = map[string]birthSite{
	"internal/subbottest/birth.go ChildKeepsTheLegacyRecord CreateRunWithValueFormat":                         {count: 1, arm: "test support (no launcher)", policy: "the scenario's legacy parent fixture, born on its throw-away store under a legacy policy; compiled into test binaries only"},
	"internal/subbottest/birth.go OriginalParentBinding CreateRunWithValueFormat":                             {count: 1, arm: "test support (no launcher)", policy: "the scenario's parent fixture, legacy or Exact by format, born on its throw-away store under a legacy policy; compiled into test binaries only"},
	"internal/subbottest/birth_exact.go ChildOfALegacyParentOnAnExactStoreIsRefused CreateRunWithValueFormat": {count: 1, arm: "test support (no launcher)", policy: "the scenario's legacy parent fixture, born before its store's exact ledger is set; compiled into test binaries only"},
	"internal/subbottest/launch_rows.go ChildScreensLegacyRowsOnly CreateRun":                                 {count: 1, arm: "test support (no launcher)", policy: "the legacy override scenario creates its parent on a fresh filesystem store, compiled into test binaries only"},
	"pkg/runview/detached.go Service.launchDetached CreateRun":                                                {count: 1, arm: "detached launcher (no unit yet)", policy: "the detached launch births legacy through CreateRun for its `iterion run --background` subprocess, which holds the engine, refused under an exact policy (ResolveBirth)"},
	"pkg/server/cloudpublisher/publisher.go Publisher.SubmitLaunch SaveParkedLaunchRun":                       {count: 1, arm: "P8a #3957", policy: "the publisher's parked launch saves a whole document, refused under an exact policy (RequireLegacyBirth)"},
}

// TestEveryBirthSiteIsInventoried is the AST guard of ADR-181 D5(b). It
// parses every non-test Go file of the module outside the store packages
// (pkg/store and below, whose creation paths TestEveryBirthPathConsultsThePolicy
// holds), of every build tag, and counts per declaration each selector naming
// a denied creation (a call or a method value) or a denied invocation type,
// in any position. It refuses a site missing from birthSites, a count that
// differs from the inventory's, an entry that names no site, and a file
// spelling a denied name that dot-imports a store package: a name it spells
// unqualified is no selector. It reads syntax: a creation reached through
// reflection, by a method name written in a string or built from strings
// (reflect.Value.MethodByName), is no selector and escapes it.
func TestEveryBirthSiteIsInventoried(t *testing.T) {
	t.Parallel()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatalf("module root %s: %v", root, err)
	}
	if problems := checkBirthSites(t, root, birthSites); len(problems) > 0 {
		t.Errorf("birth site inventory (birthSites) and the tree disagree:\n  %s", strings.Join(problems, "\n  "))
	}
}

// TestBirthSiteGuardBites runs the D5(b) guard over a fixture tree: a
// NewLegacyRunInvocation literal (qualified, behind a pointer, in a
// package-level variable), a ReservedRunInvocation literal, a call and a
// method value of a denied creation, an AsRunValueFormatCreator call, an
// inventoried site whose count grew and an entry naming nothing are each
// reported; so is a denied type named outside a literal (an alias, a zero
// value's variable, the outer literal of an elided element type, new's
// argument, a conversion, a type argument), and a dot import of pkg/store
// or of a package below it; an inventoried site, a mention in a comment, an
// interface's method, a test file, a file of the store packages, a dot
// import of another package and the uses of an alias are not.
func TestBirthSiteGuardBites(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	write := func(rel, src string) {
		t.Helper()
		path := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("x/x.go", `package x

// CreateRun and NewLegacyRunInvocation{} named in a comment birth nothing.
type creator interface{ CreateRun() }

var preset = &store.NewLegacyRunInvocation{}

type L struct{ s *S }

func (l *L) Launch() {
	_ = store.PrepareRunInvocation(nil, nil, store.NewLegacyRunInvocation{Spec: store.RunCreateSpec{}})
	_ = store.ReservedRunInvocation{}
}
func (l *L) Fresh()   { l.s.CreateRun(nil, "id", "wf", nil) }
func (l *L) Value()   { f := l.s.CreateRunWithValueFormat; _ = f }
func (l *L) Creator() { _ = store.AsRunValueFormatCreator(l.s) }
func (l *L) Kept()    { l.s.CreateChildRun(); l.s.CreateChildRun() }
func (l *L) Known()   { l.s.SaveParkedLaunchRun() }
`)
	write("y/y.go", `package y

type legacy = store.NewLegacyRunInvocation

func Alias()   { _ = legacy{Spec: store.RunCreateSpec{}} }
func ZeroVar() { var p store.NewLegacyRunInvocation; _ = store.PrepareRunInvocation(nil, nil, p) }
func Elided()  { _ = []store.NewLegacyRunInvocation{{Spec: store.RunCreateSpec{}}}[0] }
func New()     { _ = new(store.ReservedRunInvocation) }
func Conv()    { _ = store.NewLegacyRunInvocation(struct{ Spec store.RunCreateSpec }{}) }
func Generic() { _ = G[store.NewLegacyRunInvocation]{} }
`)
	write("z/z.go", `package z

import (
	. "strings"
	. "github.com/iterion-cloud/iterion/pkg/store"
)

func DotCall() { _, _ = CreateRunWithValueFormat(nil, nil, RunCreateSpec{}); _ = TrimSpace("") }
`)
	write("z/m.go", "package z\n\nimport . \"github.com/iterion-cloud/iterion/pkg/store/mongo\"\n\nfunc DotMongo(s *Store) { s.CreateRun() }\n")
	write("w/w.go", "package w\n\nimport . \"strings\"\n\nfunc Other() { _ = TrimSpace(\"CreateRun\") }\n")
	write("x/x_test.go", "package x\n\nfunc (l *L) T() { _ = store.NewLegacyRunInvocation{} }\n")
	write("pkg/store/own.go", "package store\n\nfunc own() { _ = NewLegacyRunInvocation{}; s.CreateRun() }\n")
	inventory := map[string]birthSite{
		"x/x.go L.Kept CreateChildRun":       {count: 1},
		"x/x.go L.Known SaveParkedLaunchRun": {count: 1},
		"x/x.go L.Gone CreateRun":            {count: 1},
	}
	got := checkBirthSites(t, root, inventory)
	for _, want := range []string{
		"x/x.go - NewLegacyRunInvocation is a birth site missing from the inventory (1 site)",
		"x/x.go L.Launch NewLegacyRunInvocation is a birth site missing from the inventory (1 site)",
		"x/x.go L.Launch ReservedRunInvocation is a birth site missing from the inventory (1 site)",
		"x/x.go L.Fresh CreateRun is a birth site missing from the inventory (1 site)",
		"x/x.go L.Value CreateRunWithValueFormat is a birth site missing from the inventory (1 site)",
		"x/x.go L.Creator AsRunValueFormatCreator is a birth site missing from the inventory (1 site)",
		"x/x.go L.Kept CreateChildRun names 2 sites, and the inventory 1",
		"x/x.go L.Gone CreateRun names no site",
		"y/y.go - NewLegacyRunInvocation is a birth site missing from the inventory (1 site)",
		"y/y.go ZeroVar NewLegacyRunInvocation is a birth site missing from the inventory (1 site)",
		"y/y.go Elided NewLegacyRunInvocation is a birth site missing from the inventory (1 site)",
		"y/y.go New ReservedRunInvocation is a birth site missing from the inventory (1 site)",
		"y/y.go Conv NewLegacyRunInvocation is a birth site missing from the inventory (1 site)",
		"y/y.go Generic NewLegacyRunInvocation is a birth site missing from the inventory (1 site)",
		"z/m.go DotMongo CreateRun is a birth site missing from the inventory (1 site)",
		"z/m.go dot-imports github.com/iterion-cloud/iterion/pkg/store/mongo: a denied name it spells unqualified is no selector, and escapes the count",
		"z/z.go dot-imports github.com/iterion-cloud/iterion/pkg/store: a denied name it spells unqualified is no selector, and escapes the count",
	} {
		if !slices.Contains(got, want) {
			t.Errorf("guard missed %q; reported %q", want, got)
		}
	}
	if len(got) != 17 {
		t.Errorf("guard reported %d problems, want the 17 above: %q", len(got), got)
	}
}

// checkBirthSites reports where inventory and the tree under root disagree
// (TestEveryBirthSiteIsInventoried).
func checkBirthSites(t *testing.T, root string, inventory map[string]birthSite) []string {
	t.Helper()
	found := map[string]int{}
	var problems []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name := d.Name()
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			if path != root && (strings.HasPrefix(name, ".") || name == "vendor" || name == "node_modules" || name == "testdata" || rel == "pkg/store") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			return nil
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if !mentionsDeniedBirth(src) {
			return nil
		}
		f, err := parser.ParseFile(token.NewFileSet(), path, src, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		for _, imp := range f.Imports {
			if imp.Name == nil || imp.Name.Name != "." {
				continue
			}
			imported, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				return fmt.Errorf("%s: import %s: %w", rel, imp.Path.Value, err)
			}
			if imported == birthStoreImport || strings.HasPrefix(imported, birthStoreImport+"/") {
				problems = append(problems, fmt.Sprintf("%s dot-imports %s: a denied name it spells unqualified is no selector, and escapes the count", rel, imported))
			}
		}
		for _, decl := range f.Decls {
			owner := "-"
			if fd, ok := decl.(*ast.FuncDecl); ok {
				owner = funcDeclName(fd)
			}
			for _, denied := range deniedBirthNames(decl) {
				found[rel+" "+owner+" "+denied]++
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for key, n := range found {
		site, ok := inventory[key]
		switch {
		case !ok:
			problems = append(problems, fmt.Sprintf("%s is a birth site missing from the inventory (%d site)", key, n))
		case site.count != n:
			problems = append(problems, fmt.Sprintf("%s names %d sites, and the inventory %d", key, n, site.count))
		}
	}
	for key := range inventory {
		if found[key] == 0 {
			problems = append(problems, key+" names no site")
		}
	}
	slices.Sort(problems)
	return problems
}

// mentionsDeniedBirth is a cheap prefilter: a file that spells no denied
// name holds no denied site.
func mentionsDeniedBirth(src []byte) bool {
	for name := range deniedBirthCalls {
		if bytes.Contains(src, []byte(name)) {
			return true
		}
	}
	for name := range deniedBirthTypes {
		if bytes.Contains(src, []byte(name)) {
			return true
		}
	}
	return false
}

// deniedBirthNames lists the denied names node holds, once per site: a
// selector naming a denied creation or a denied invocation type, wherever it
// stands. Outside the store packages a denied name is the store's only as a
// selector: unqualified, it names the file's own declaration, or the store's
// through a dot import, which checkBirthSites refuses.
func deniedBirthNames(node ast.Node) []string {
	var names []string
	ast.Inspect(node, func(n ast.Node) bool {
		if v, ok := n.(*ast.SelectorExpr); ok && (deniedBirthCalls[v.Sel.Name] || deniedBirthTypes[v.Sel.Name]) {
			names = append(names, v.Sel.Name)
		}
		return true
	})
	return names
}

// checkBirthPaths reports where inventory, exempt and the tree under root
// disagree.
func checkBirthPaths(t *testing.T, root string, inventory map[string]birthHop, exempt map[string]string) []string {
	t.Helper()
	decls := map[string]*ast.FuncDecl{}
	creations := map[string]bool{}
	primitives := map[string]bool{}
	files := map[string]bool{}
	for key := range inventory {
		file, _, _ := strings.Cut(key, " ")
		files[file] = true
	}
	for key := range exempt {
		file, _, _ := strings.Cut(key, " ")
		files[file] = true
	}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name := d.Name()
		if d.IsDir() {
			if path != root && (strings.HasPrefix(name, ".") || name == "vendor" || name == "node_modules" || name == "testdata") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if !files[rel] && !mentionsBirthCreation(src) {
			return nil
		}
		f, err := parser.ParseFile(token.NewFileSet(), path, src, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		for _, decl := range f.Decls {
			fd, ok := decl.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}
			key := rel + " " + funcDeclName(fd)
			decls[key] = fd
			if birthCreationNames[fd.Name.Name] && (fd.Name.Name != "Publish" || takesRunCreateSpec(fd)) {
				creations[key] = true
			}
			if holdsBirthPrimitive(fd.Body) {
				primitives[key] = true
				if _, ok := exempt[key]; !ok {
					creations[key] = true
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	var problems []string
	for key := range creations {
		if _, ok := inventory[key]; !ok {
			problems = append(problems, key+" is a creation path missing from the inventory")
		}
	}
	for key := range exempt {
		switch {
		case decls[key] == nil:
			problems = append(problems, key+" is exempt and names no declaration")
		case !primitives[key]:
			problems = append(problems, key+" is exempt and holds no birth primitive")
		}
	}
	for key, hop := range inventory {
		fd, ok := decls[key]
		if !ok {
			problems = append(problems, key+" names no declaration")
			continue
		}
		if !callsName(fd.Body, hop.call) {
			problems = append(problems, fmt.Sprintf("%s does not call %s", key, hop.call))
		}
		switch {
		case hop.next != "":
			if _, ok := inventory[hop.next]; !ok {
				problems = append(problems, fmt.Sprintf("%s steps to %s, which the inventory does not hold", key, hop.next))
			}
		case hop.decorates:
			if !birthCreationNames[hop.call] {
				problems = append(problems, fmt.Sprintf("%s decorates through %s, which is no creation method", key, hop.call))
			}
		case !birthPolicyConsults[hop.call]:
			problems = append(problems, fmt.Sprintf("%s ends its path at %s, which does not consult the birth policy", key, hop.call))
		}
		seen := map[string]bool{key: true}
		for next := hop.next; next != ""; next = inventory[next].next {
			if seen[next] {
				problems = append(problems, key+" steps into a cycle at "+next)
				break
			}
			seen[next] = true
		}
	}
	slices.Sort(problems)
	return problems
}

// mentionsBirthCreation is a cheap prefilter: a file that names no creation
// method and no birth primitive declares no creation path.
func mentionsBirthCreation(src []byte) bool {
	for name := range birthCreationNames {
		if bytes.Contains(src, []byte(") "+name+"(")) || bytes.Contains(src, []byte("func "+name+"(")) {
			return true
		}
	}
	for _, word := range []string{"writeRunNewContext", "runJSONPath", `"run.json"`, "runDir(", "InsertOne", "InsertMany", "SetUpsert"} {
		if bytes.Contains(src, []byte(word)) {
			return true
		}
	}
	return false
}

// runDocumentWrites are the file writes that, given the run document's path,
// create or replace it.
var runDocumentWrites = map[string]bool{"WriteFileAtomicNew": true, "writeFileAtomic": true, "WriteFileAtomic": true, "WriteFile": true, "OpenFile": true, "Create": true}

// runDocumentMoves are the calls that make their second argument, the
// destination, out of an existing path: given the run document or the run
// directory as destination, they create or replace it.
var runDocumentMoves = map[string]bool{"Rename": true, "RenameNoReplace": true, "Link": true, "Symlink": true}

// runsCollectionInserts and runsCollectionUpserts are the writes on the runs
// collection that can create a run document: an insert always, the others
// in a declaration that builds an upsert option, and BulkWrite also in one
// that builds an insert model.
var (
	runsCollectionInserts = map[string]bool{"InsertOne": true, "InsertMany": true}
	runsCollectionUpserts = map[string]bool{"UpdateOne": true, "UpdateMany": true, "ReplaceOne": true, "FindOneAndUpdate": true, "FindOneAndReplace": true, "BulkWrite": true}
)

// holdsBirthPrimitive reports whether body calls a birth primitive
// (birthPrimitive).
func holdsBirthPrimitive(body *ast.BlockStmt) bool {
	upserts, inserts := callsName(body, "SetUpsert"), callsName(body, "NewInsertOneModel")
	found := false
	ast.Inspect(body, func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok && !found {
			found = birthPrimitive(call, upserts, inserts)
		}
		return !found
	})
	return found
}

// birthPrimitive reports whether call writes a run document in a way that
// can birth one: the filesystem's exclusive create (writeRunNewContext), a
// file write whose arguments name the run document (a runJSONPath call or a
// "run.json" literal), a move whose destination names it or is a runDir call
// (a staged run directory published whole), an insert into the runs
// collection, or a write on it in a declaration that builds an upsert option
// (upserts) or, for BulkWrite, an insert model (inserts). The runs collection
// is any receiver that mentions runs or primaryRuns (s.runs, a clone of it, a
// local named runs).
func birthPrimitive(call *ast.CallExpr, upserts, inserts bool) bool {
	name := calleeName(call)
	switch {
	case name == "writeRunNewContext":
		return true
	case runDocumentWrites[name]:
		return slices.ContainsFunc(call.Args, namesRunDocument)
	case runDocumentMoves[name]:
		return len(call.Args) == 2 && (namesRunDocument(call.Args[1]) || isCallTo(call.Args[1], "runDir"))
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || !mentionsRunsCollection(sel.X) {
		return false
	}
	if runsCollectionInserts[name] {
		return true
	}
	return runsCollectionUpserts[name] && (upserts || name == "BulkWrite" && inserts)
}

// isCallTo reports whether expr is itself a call to a function or method
// named name.
func isCallTo(expr ast.Expr, name string) bool {
	call, ok := expr.(*ast.CallExpr)
	return ok && calleeName(call) == name
}

// calleeName is the name a call invokes: the identifier or the selector.
func calleeName(call *ast.CallExpr) string {
	switch fun := call.Fun.(type) {
	case *ast.Ident:
		return fun.Name
	case *ast.SelectorExpr:
		return fun.Sel.Name
	}
	return ""
}

// namesRunDocument reports whether expr names the run document's path: it
// calls runJSONPath or holds the literal "run.json".
func namesRunDocument(expr ast.Expr) bool {
	found := false
	ast.Inspect(expr, func(n ast.Node) bool {
		switch v := n.(type) {
		case *ast.CallExpr:
			found = found || calleeName(v) == "runJSONPath"
		case *ast.BasicLit:
			found = found || v.Kind == token.STRING && v.Value == `"run.json"`
		}
		return !found
	})
	return found
}

// mentionsRunsCollection reports whether expr mentions an identifier named
// runs or primaryRuns.
func mentionsRunsCollection(expr ast.Expr) bool {
	found := false
	ast.Inspect(expr, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok && (id.Name == "runs" || id.Name == "primaryRuns") {
			found = true
		}
		return !found
	})
	return found
}

// funcDeclName is "Receiver.Name" for a method and "Name" for a function.
func funcDeclName(fd *ast.FuncDecl) string {
	if fd.Recv == nil || len(fd.Recv.List) == 0 {
		return fd.Name.Name
	}
	t := fd.Recv.List[0].Type
	if star, ok := t.(*ast.StarExpr); ok {
		t = star.X
	}
	if idx, ok := t.(*ast.IndexExpr); ok {
		t = idx.X
	}
	if id, ok := t.(*ast.Ident); ok {
		return id.Name + "." + fd.Name.Name
	}
	return fd.Name.Name
}

// takesRunCreateSpec reports whether one of fd's parameters is a
// RunCreateSpec, local or qualified.
func takesRunCreateSpec(fd *ast.FuncDecl) bool {
	for _, p := range fd.Type.Params.List {
		switch v := p.Type.(type) {
		case *ast.Ident:
			if v.Name == "RunCreateSpec" {
				return true
			}
		case *ast.SelectorExpr:
			if v.Sel.Name == "RunCreateSpec" {
				return true
			}
		}
	}
	return false
}

// callsName reports whether body calls a function or method named name.
func callsName(body *ast.BlockStmt, name string) bool {
	found := false
	ast.Inspect(body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || found {
			return !found
		}
		switch fun := call.Fun.(type) {
		case *ast.Ident:
			found = fun.Name == name
		case *ast.SelectorExpr:
			found = fun.Sel.Name == name
		}
		return !found
	})
	return found
}
