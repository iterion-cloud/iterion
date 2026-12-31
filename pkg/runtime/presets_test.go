package runtime

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/iterion-cloud/iterion/internal/enginefixture"
	"github.com/iterion-cloud/iterion/pkg/bundle"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
)

// focusExec is a minimal NodeExecutor that records SetPresetFocus calls.
type focusExec struct {
	prompt string
	skills []string
}

func (f *focusExec) Execute(context.Context, ir.Node, map[string]any) (map[string]any, error) {
	return nil, nil
}
func (f *focusExec) SetPresetFocus(p string, s []string) { f.prompt, f.skills = p, s }

func TestApplyPresetFocus_PushesToExecutor(t *testing.T) {
	wf := &ir.Workflow{Presets: map[string]ir.Preset{
		"sre": {Name: "sre", Prompt: "Be an SRE.", Skills: []string{"fallow"}},
	}}
	fe := &focusExec{}
	New(wf, tmpStore(t), fe, WithPreset("sre")).applyPresetFocus()
	if fe.prompt != "Be an SRE." {
		t.Errorf("prompt: %q", fe.prompt)
	}
	if len(fe.skills) != 1 || fe.skills[0] != "fallow" {
		t.Errorf("skills: %v", fe.skills)
	}
}

func TestApplyPresetFocus_NoPresetNoPush(t *testing.T) {
	wf := &ir.Workflow{Presets: map[string]ir.Preset{"sre": {Name: "sre", Prompt: "x"}}}
	fe := &focusExec{prompt: "SENTINEL"}
	New(wf, tmpStore(t), fe).applyPresetFocus() // no WithPreset
	if fe.prompt != "SENTINEL" {
		t.Errorf("expected no push, prompt became %q", fe.prompt)
	}
}

func TestApplyPresetFocus_VarOnlyPresetNoPush(t *testing.T) {
	wf := &ir.Workflow{Presets: map[string]ir.Preset{"q": {Name: "q", Values: map[string]any{"x": 1}}}}
	fe := &focusExec{prompt: "SENTINEL"}
	New(wf, tmpStore(t), fe, WithPreset("q")).applyPresetFocus()
	if fe.prompt != "SENTINEL" {
		t.Errorf("var-only preset must not push focus; got %q", fe.prompt)
	}
}

// TestMergeBundlePresets verifies that a bundle's presets/<name>.md files are
// folded into the workflow's preset set, carrying the prompt + skills the
// in-source presets: block can't express, and that a file preset OVERWRITES
// an in-source preset of the same name (the explicit, richer artifact wins).
func TestMergeBundlePresets(t *testing.T) {
	dir := t.TempDir()
	// assembleBundle only stats main.bot; it never parses it, so any content
	// is fine for exercising the presets/ discovery + merge.
	if err := os.WriteFile(filepath.Join(dir, "main.bot"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	pdir := filepath.Join(dir, "presets")
	if err := os.MkdirAll(pdir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pdir, "sre.md"), []byte("---\nname: sre\nskills: [fallow]\nvars:\n  focus: \"reliability\"\n---\nBe an SRE."), 0o644); err != nil {
		t.Fatal(err)
	}

	b, err := bundle.OpenDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if b.PresetsDir == "" {
		t.Fatal("PresetsDir not set by OpenDir")
	}

	wf := &ir.Workflow{Presets: map[string]ir.Preset{
		// An in-source, var-only preset of the same name — must be overwritten.
		"sre": {Name: "sre", Values: map[string]any{"focus": "STALE"}},
	}}
	MergeBundlePresets(wf, b, "", nil)

	p, ok := wf.Presets["sre"]
	if !ok {
		t.Fatal("sre preset missing after merge")
	}
	if p.Prompt != "Be an SRE." {
		t.Errorf("prompt: %q (file preset should win)", p.Prompt)
	}
	if got := p.Values["focus"]; got != "reliability" {
		t.Errorf("values.focus: %v (file should win over in-source STALE)", got)
	}
	if len(p.Skills) != 1 || p.Skills[0] != "fallow" {
		t.Errorf("skills: %v", p.Skills)
	}
}

func TestMergeBundlePresets_NilSafe(t *testing.T) {
	// None of these should panic.
	MergeBundlePresets(nil, nil, "", nil)
	wf := &ir.Workflow{}
	MergeBundlePresets(wf, nil, "", nil)
	MergeBundlePresets(wf, &bundle.Bundle{}, "", nil) // no PresetsDir
	if len(wf.Presets) != 0 {
		t.Fatalf("expected no presets, got %d", len(wf.Presets))
	}
}

// The parser and YAML reader give the engine different Go integer types.
// Both presets must take the same compute and edge through the workflow.
func TestPresetIntegerOperators(t *testing.T) {
	const src = `vars:
  count: int = 0

presets:
  inline:
    count: 3

schema results:
  neg: int
  arithmetic: bool
  ordering: bool
  logic: bool
  indexed: int

compute probe:
  output: results
  expr:
    neg: "-vars.count"
    arithmetic: "vars.count + 2 == 5 && vars.count - 2 == 1 && vars.count * 2 == 6 && vars.count / 2 == 1 && vars.count % 2 == 1"
    ordering: "vars.count < 4 && vars.count <= 3 && vars.count > 2 && vars.count >= 3 && vars.count != 0"
    logic: "!!vars.count && (false || vars.count)"
    indexed: "[6, 7, 8, 9][vars.count]"

workflow w:
  worktree: none
  sandbox: none
  entry: probe
  probe -> done when "neg == -3 && arithmetic && ordering && logic && indexed == 9"
  probe -> fail else
`
	dir := t.TempDir()
	enginefixture.WriteCheckoutFile(t, dir, "main.bot", src)
	enginefixture.WriteCheckoutFile(t, dir, "presets/external.md", "---\nname: external\nvars:\n  count: 3\n---\n")
	b, err := bundle.OpenDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"inline", "external"} {
		t.Run(name, func(t *testing.T) {
			wf := enginefixture.CompileBotText(t, src)
			MergeBundlePresets(wf, b, name, nil)
			values := wf.Presets[name].Values
			if values["count"] == nil {
				t.Fatal("preset count was not loaded")
			}
			e := New(wf, tmpStore(t), newStubExecutor(), WithPreset(name))
			if err := e.Run(t.Context(), "numbers", values); err != nil {
				t.Fatalf("count (%T) failed: %v", values["count"], err)
			}
		})
	}
}
