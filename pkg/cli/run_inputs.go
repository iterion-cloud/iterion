package cli

import (
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/platformcfg"
)

// buildRunInputs assembles the input map for [runtime.Engine.Run]
// according to the documented precedence:
//
//  1. vars: defaults (applied by the engine, not visible here)
//  2. --preset <name>: in-source named preset values
//  3. --var key=value: CLI overrides
//
// Recipe presets are applied earlier in resolveWorkflow and are not
// in scope here. An unknown preset name returns a user-readable error
// listing the available names, since this is a CLI argument mistake
// the operator can correct.
//
// A --var is argv bytes, which no encoding binds: its name and its value
// are read as the run's JSON record reads them back (jsonText), so the
// launch carries the input the record stores, a value the exact codec of
// the launch preimage copies. Two names that read the same keep the value
// of the one that sorts last, as the record's JSON object reads a repeated
// name.
func buildRunInputs(wf *ir.Workflow, presetName string, vars map[string]string, allowUnknown bool) (map[string]any, error) {
	inputs := make(map[string]any)
	if presetName != "" {
		preset, ok := wf.Presets[presetName]
		if !ok {
			available := make([]string, 0, len(wf.Presets))
			for name := range wf.Presets {
				available = append(available, name)
			}
			sort.Strings(available)
			if len(available) == 0 {
				return nil, fmt.Errorf("--preset %q: workflow has no presets declared", presetName)
			}
			return nil, fmt.Errorf("--preset %q: unknown preset (available: %s)", presetName, strings.Join(available, ", "))
		}
		for k, v := range preset.Values {
			inputs[k] = v
		}
	}
	for _, k := range slices.Sorted(maps.Keys(vars)) {
		inputs[jsonText(k)] = jsonText(vars[k])
	}
	// A --var that names no var of the workflow is refused, not dropped:
	// the run would execute on defaults while the operator believes it was
	// parameterised (#1757). The same refusal lives at the cloud chokepoint
	// (pkg/runview) and again at the runner — one rule at every door, one
	// helper. allowUnknown is the operator's explicit opt-out
	// (--allow-unknown-inputs): the keys ride, said — forwarding an
	// undeclared payload key to a subbot through {{input.*}} is their
	// legitimate use (C149). The engine-injected names are carved out
	// (#2416): an env-shaped bot-var dial (a provision's stamped ITERION_* name)
	// names no var and is none the less a real input — and this CLI is
	// also the detached runner's subprocess, so refusing here would kill a
	// launch the server already admitted.
	if unknown := ir.UnknownInputNames(wf, vars); len(unknown) > 0 && !allowUnknown {
		if _, refused := platformcfg.SplitEngineInjectedInputs(unknown); len(refused) > 0 {
			return nil, fmt.Errorf("--var %q, which names no var of the workflow (declared: %s)",
				strings.Join(refused, ", "), strings.Join(ir.DeclaredVarNames(wf), ", "))
		}
	}
	return inputs, nil
}

// jsonText is s as encoding/json writes it and reads it back: each byte
// that starts no UTF-8 sequence reads U+FFFD, one per byte.
func jsonText(s string) string {
	if utf8.ValidString(s) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			b.WriteRune(utf8.RuneError)
		} else {
			b.WriteString(s[i : i+size])
		}
		i += size
	}
	return b.String()
}
