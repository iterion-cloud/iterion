package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/bundle"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/storetest"
)

// cliBirthSource is a bot of one compute node and two declared vars: it runs
// to its end with no backend.
const cliBirthSource = `vars:
  target: string = "main"
  count: int = 1

schema checked:
  ok: bool

compute check:
  output: checked
  expr:
    ok: "true"

workflow birth_probe:
  worktree: none
  sandbox: none
  entry: check
  check -> done
`

// cliBirthRun runs opts to its end and reads the run back from the store at
// dir through the read door.
func cliBirthRun(t *testing.T, opts RunOptions) {
	t.Helper()
	opts.Executor = &contextLaunchCloser{}
	if err := RunRun(t.Context(), opts, &Printer{W: io.Discard, Format: OutputJSON}); err != nil {
		t.Fatalf("RunRun(%s): %v", opts.RunID, err)
	}
}

// observeStoreRun reads run id from the filesystem store at dir through the
// read door.
func observeStoreRun(t *testing.T, dir, id string) *store.Run {
	t.Helper()
	_, r, err := store.ObserveRun(context.Background(), store.Open(dir), id)
	if err != nil {
		t.Fatalf("ObserveRun(%s, %s): %v", dir, id, err)
	}
	return r
}

// TestCLIFreshRunKeepsTheLegacyRecord is the default build's half of the
// CLI's move to the launch preimage port (ADR-181 D3, Exact P6): a fresh
// `iterion run` births its run from the preimage of the engine it runs, and
// on a store whose policy births legacy the finished run is the record
// today's path gives, field by field. Today's path is the creation spec's
// legacy birth (store.NewLegacyRunInvocation), then the same launch picking
// the run up by --run-id, which stamps and saves. Both runs live in the same
// store directory in turn, so the store's identity the execution context
// records is one.
func TestCLIFreshRunKeepsTheLegacyRecord(t *testing.T) {
	t.Chdir(t.TempDir())
	dir := t.TempDir()
	path := filepath.Join(dir, "launch.bot")
	writeFile(t, path, cliBirthSource)
	state := filepath.Join(dir, "state")
	opts := RunOptions{File: path, RunID: "run", StoreDir: state, NoInteractive: true, Sandbox: "none", Vars: map[string]string{"target": "prod", "count": "3"}}

	cliBirthRun(t, opts)
	fresh := filepath.Join(dir, "fresh")
	if err := os.Rename(state, fresh); err != nil {
		t.Fatal(err)
	}

	st, err := store.New(state)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.PrepareRunInvocation(t.Context(), st, store.NewLegacyRunInvocation{Spec: store.RunCreateSpec{ID: "run", WorkflowName: "birth_probe", Inputs: map[string]any{"target": "prod", "count": 3}}}); err != nil {
		t.Fatalf("the creation spec's legacy birth: %v", err)
	}
	cliBirthRun(t, opts)

	got := observeStoreRun(t, fresh, "run")
	if got.Status != store.RunStatusFinished || got.FormatVersion != int(store.LegacyValueFormat) || got.BirthBudget != nil {
		t.Fatalf("the fresh run reads status %s format %d birth budget %+v, want a finished legacy run", got.Status, got.FormatVersion, got.BirthBudget)
	}
	storetest.RequireSameRunRecord(t, observeStoreRun(t, state, "run"), got)
}

// TestCLIFreshRunReadsAVarAsItsLegacyRecord: a --var whose value holds bytes
// that start no UTF-8 sequence is launched, never refused by the launch
// preimage's exact codec, and the fresh run's record is today's: one U+FFFD
// per such byte, as the legacy birth's JSON record stored it.
func TestCLIFreshRunReadsAVarAsItsLegacyRecord(t *testing.T) {
	t.Chdir(t.TempDir())
	dir := t.TempDir()
	path := filepath.Join(dir, "launch.bot")
	writeFile(t, path, cliBirthSource)
	state := filepath.Join(dir, "state")
	opts := RunOptions{File: path, RunID: "run", StoreDir: state, NoInteractive: true, Sandbox: "none", Vars: map[string]string{"target": "caf\xe9\xe9"}}

	cliBirthRun(t, opts)
	fresh := filepath.Join(dir, "fresh")
	if err := os.Rename(state, fresh); err != nil {
		t.Fatal(err)
	}

	st, err := store.New(state)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.PrepareRunInvocation(t.Context(), st, store.NewLegacyRunInvocation{Spec: store.RunCreateSpec{ID: "run", WorkflowName: "birth_probe", Inputs: map[string]any{"target": "caf\xe9\xe9"}}}); err != nil {
		t.Fatalf("the creation spec's legacy birth: %v", err)
	}
	cliBirthRun(t, opts)

	got := observeStoreRun(t, fresh, "run")
	if got.Status != store.RunStatusFinished || got.Inputs["target"] != "caf\uFFFD\uFFFD" {
		t.Fatalf("the fresh run reads status %s and target %q, want a finished run whose target reads one U+FFFD per invalid byte", got.Status, got.Inputs["target"])
	}
	storetest.RequireSameRunRecord(t, observeStoreRun(t, state, "run"), got)
}

// presetBirthSource is a bot of one compute node declaring the vars its
// bundle presets set: it runs to its end with no backend.
const presetBirthSource = `vars:
  target: string = "main"
  when: string = "never"

schema checked:
  ok: bool

compute check:
  output: checked
  expr:
    ok: "true"

workflow preset_probe:
  worktree: none
  sandbox: none
  entry: check
  check -> done
`

// writePresetBirthBundle writes a bundle of presetBirthSource whose presets
// set values the exact codec refuses: latin a string a YAML binary tag
// decodes to a byte that starts no UTF-8 sequence, stamp an unquoted YAML
// timestamp, which decodes to a time.Time, and cross a name that reads as
// the --var name "k\xe9" once JSON reads it back. It returns the bundle's
// directory.
func writePresetBirthBundle(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "bnd")
	writeFile(t, filepath.Join(dir, "main.bot"), presetBirthSource)
	writeFile(t, filepath.Join(dir, "presets", "latin.md"), "---\nname: latin\nvars:\n  target: !!binary 6Q==\n---\nA binary preset.\n")
	writeFile(t, filepath.Join(dir, "presets", "stamp.md"), "---\nname: stamp\nvars:\n  when: 2024-01-02T03:04:05Z\n---\nA timestamp preset.\n")
	writeFile(t, filepath.Join(dir, "presets", "cross.md"), "---\nname: cross\nvars:\n  \"k\uFFFD\": preset\n---\nA preset whose name reads like a --var's.\n")
	return dir
}

// presetValues reads preset name of the bundle at dir as the CLI decodes it.
func presetValues(t *testing.T, dir, name string) map[string]any {
	t.Helper()
	specs, errs := bundle.LoadPresets(filepath.Join(dir, "presets"))
	if len(errs) > 0 {
		t.Fatalf("load presets: %v", errs)
	}
	for _, ps := range specs {
		if ps.Name == name {
			return ps.Vars
		}
	}
	t.Fatalf("no preset %s", name)
	return nil
}

// legacyBirthThenRun is today's record of a launch: the creation spec's legacy
// birth of inputs (store.NewLegacyRunInvocation, the CLI's birth before the
// port) into the store at opts.StoreDir, then the same launch picking the run
// up by --run-id, which stamps and saves.
func legacyBirthThenRun(t *testing.T, opts RunOptions, inputs map[string]any) *store.Run {
	t.Helper()
	st, err := store.New(opts.StoreDir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.PrepareRunInvocation(t.Context(), st, store.NewLegacyRunInvocation{Spec: store.RunCreateSpec{ID: opts.RunID, WorkflowName: "preset_probe", Inputs: inputs}}); err != nil {
		t.Fatalf("the creation spec's legacy birth: %v", err)
	}
	cliBirthRun(t, opts)
	return observeStoreRun(t, opts.StoreDir, opts.RunID)
}

// TestCLIRunAndValidateTakeAPresetTheExactCodecRefuses: a bundle preset value
// the exact codec refuses (a string that is no UTF-8 through a YAML binary
// tag, a YAML timestamp) is launched by `iterion run --preset` and run by
// `iterion validate --exec --preset`, never refused by the launch preimage
// (#3953), and the fresh run's record is today's: the creation spec's legacy
// birth of the preset's values picked up by the same launch, field by field,
// each value as the legacy JSON record reads it back.
func TestCLIRunAndValidateTakeAPresetTheExactCodecRefuses(t *testing.T) {
	t.Chdir(t.TempDir())
	dir := writePresetBirthBundle(t)
	if _, isTime := presetValues(t, dir, "stamp")["when"].(time.Time); !isTime {
		t.Fatalf("fixture: the stamp preset decodes %T, want a time.Time", presetValues(t, dir, "stamp")["when"])
	}
	for preset, read := range map[string]map[string]any{
		"latin": {"target": "\uFFFD"},
		"stamp": {"when": "2024-01-02T03:04:05Z"},
	} {
		t.Run(preset, func(t *testing.T) {
			state := filepath.Join(t.TempDir(), "state")
			opts := RunOptions{File: dir, Preset: preset, RunID: "run", StoreDir: state, NoInteractive: true, Sandbox: "none"}
			cliBirthRun(t, opts)
			got := observeStoreRun(t, state, "run")
			fresh := filepath.Join(filepath.Dir(state), "fresh")
			if err := os.Rename(state, fresh); err != nil {
				t.Fatal(err)
			}
			for name, value := range read {
				if got.Status != store.RunStatusFinished || got.Inputs[name] != value {
					t.Fatalf("the fresh run reads status %s and %s %q, want a finished run reading %q", got.Status, name, got.Inputs[name], value)
				}
			}
			storetest.RequireSameRunRecord(t, legacyBirthThenRun(t, opts, presetValues(t, dir, preset)), got)

			jp, out := jsonPrinter()
			if err := RunValidateWith(dir, jp, ValidateOptions{Preset: preset}); err != nil {
				t.Fatalf("validate --exec --preset %s: %v\n%s", preset, err, out.String())
			}
			var res ValidateResult
			if err := json.Unmarshal(out.Bytes(), &res); err != nil {
				t.Fatal(err)
			}
			if res.ExecError != "" || res.Exec == nil || len(res.Exec.Passes) == 0 {
				t.Fatalf("validate --exec --preset %s ran no pass: %+v", preset, res)
			}
			for _, pass := range res.Exec.Passes {
				if pass.Status != string(store.RunStatusFinished) || pass.Failure != "" {
					t.Fatalf("pass (bias %v) reads status %q failure %q, want finished", pass.Bias, pass.Status, pass.Failure)
				}
			}
		})
	}
}

// TestCLIVarBesideAPresetNameItReadsAsKeepsTheLegacyRecord: a --var whose
// name is no UTF-8 and reads, once JSON reads it back, as a name its preset
// sets keeps today's record (#3953): the preset's value, which encoding/json
// writes last of the two, the later in byte order of the names as given.
func TestCLIVarBesideAPresetNameItReadsAsKeepsTheLegacyRecord(t *testing.T) {
	t.Chdir(t.TempDir())
	dir := writePresetBirthBundle(t)
	state := filepath.Join(t.TempDir(), "state")
	opts := RunOptions{File: dir, Preset: "cross", RunID: "run", StoreDir: state, NoInteractive: true, Sandbox: "none", AllowUnknownInputs: true, Vars: map[string]string{"k\xe9": "var"}}
	cliBirthRun(t, opts)
	got := observeStoreRun(t, state, "run")
	if got.Status != store.RunStatusFinished || got.Inputs["k\uFFFD"] != "preset" {
		t.Fatalf("the fresh run reads status %s and the name both set reads %q, want a finished run reading the preset's value", got.Status, got.Inputs["k\uFFFD"])
	}
	fresh := filepath.Join(filepath.Dir(state), "fresh")
	if err := os.Rename(state, fresh); err != nil {
		t.Fatal(err)
	}
	storetest.RequireSameRunRecord(t, legacyBirthThenRun(t, opts, map[string]any{"k\uFFFD": "preset", "k\xe9": "var"}), got)
}

// toolBytesSource is a bot of one tool node writing the bytes of its target
// var to the file its out var names.
const toolBytesSource = `vars:
  target: string = "main"
  out: string = ""

schema written:
  ok: bool

tool probe:
  command: "printf %s {{vars.target}} > {{vars.out}}; printf '{\"ok\":true}'"
  output: written

workflow tool_bytes:
  worktree: none
  sandbox: none
  entry: probe
  probe -> done
`

// TestCLIToolNodeReadsTheBytesOfAVar: a --var whose value holds a byte that
// starts no UTF-8 sequence reaches the first execution's tool as given, as
// it reached it before the launch preimage port (#3953): the engine and the
// executor read the same bytes, while the run's record reads the value as
// its legacy JSON record reads it back.
func TestCLIToolNodeReadsTheBytesOfAVar(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("TMPDIR", t.TempDir())
	t.Chdir(t.TempDir())
	dir := t.TempDir()
	path := filepath.Join(dir, "tool.bot")
	writeFile(t, path, toolBytesSource)
	out := filepath.Join(t.TempDir(), "target.bytes")
	state := filepath.Join(dir, "state")
	err := RunRun(context.Background(), RunOptions{File: path, RunID: "run", StoreDir: state, NoInteractive: true, MergeInto: "none", Vars: map[string]string{"target": "caf\xe9", "out": out}}, &Printer{W: io.Discard, Format: OutputJSON})
	if err != nil {
		t.Fatalf("RunRun: %v", err)
	}
	written, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(written, []byte("caf\xe9")) {
		t.Fatalf("the tool read the bytes % x, want % x", written, []byte("caf\xe9"))
	}
	if got := observeStoreRun(t, state, "run"); got.Status != store.RunStatusFinished || got.Inputs["target"] != "caf\uFFFD" {
		t.Fatalf("the run reads status %s and target %q, want a finished run whose record reads one U+FFFD", got.Status, got.Inputs["target"])
	}
}
