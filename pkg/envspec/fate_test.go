package envspec_test

import (
	"regexp"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/envspec"
	"github.com/iterion-cloud/iterion/pkg/removed"
)

// tierAUnit is the plan unit that unregisters the Tier A backends (L3-04,
// #3455) and with them every name under their prefixes.
const tierAUnit = "L3-04"

// claudeCodePrefix is the claude_code harness's namespace, retired in v9 by
// L9-29 (ADR-178); pkg/removed declares v8's removals only, so the v9 one is
// named here.
const (
	claudeCodePrefix = "ITERION_CLAUDE_CODE_"
	claudeCodeUnit   = "L9-29"
)

// condemned is every other name the plan removes, with its unit: L5-12
// retires the pin list, L5-13 the aliases and the fallback names (scan-shards'
// cloud mode with them, L5-D7), L5-15 the planted provenance, L5-16 the
// detached lane, and L6-07 the reliability lever's alias.
var condemned = map[string]string{
	"ITERION_BOT_VARS_ENV_PINS":        "L5-12",
	"ITERION_TOKEN":                    "L5-13",
	"ITERION_OTLP_GRPC_ENDPOINT":       "L5-13",
	"ITERION_SHARD_COUNT":              "L5-13",
	"ITERION_SHARD_INDEX":              "L5-13",
	"ITERION_SERVER_TOKEN":             "L5-13",
	"ITERION_DOTENV_PLANTED":           "L5-15",
	"ITERION_RUNS_DETACHED":            "L5-16",
	"ITERION_EXECUTION_CONTEXT_POLICY": "L6-07",
}

// tierAPrefixes are the namespaces of the backends pkg/removed declares
// retired in v8: ITERION_<BACKEND>_.
func tierAPrefixes(t *testing.T) []string {
	t.Helper()
	var prefixes []string
	for _, r := range removed.All() {
		if r.Kind == removed.KindBackend {
			prefixes = append(prefixes, "ITERION_"+strings.ToUpper(r.Name)+"_")
		}
	}
	if len(prefixes) == 0 {
		t.Fatal("pkg/removed declares no backend: the Tier A derivation reads nothing")
	}
	return prefixes
}

// expectedFate is the fate the plan decides for a row.
func expectedFate(t *testing.T, v envspec.Var) envspec.Fate {
	t.Helper()
	for _, prefix := range tierAPrefixes(t) {
		if strings.HasPrefix(v.Name, prefix) {
			return envspec.Fate{In: removed.V8, Unit: tierAUnit}
		}
	}
	if strings.HasPrefix(v.Name, claudeCodePrefix) {
		return envspec.Fate{In: envspec.V9, Unit: claudeCodeUnit}
	}
	if unit, ok := condemned[v.Name]; ok {
		return envspec.Fate{In: removed.V8, Unit: unit}
	}
	return envspec.Fate{}
}

// Every row under a Tier A backend's prefix is removed in v8, the set derived
// from pkg/removed's backends rather than listed.
func TestTierABackendNamesAreRemovedInV8(t *testing.T) {
	under := 0
	for _, prefix := range tierAPrefixes(t) {
		for _, v := range envspec.All() {
			if !strings.HasPrefix(v.Name, prefix) {
				continue
			}
			under++
			if want := (envspec.Fate{In: removed.V8, Unit: tierAUnit}); v.Fate != want {
				t.Errorf("%s is under %s, a backend v8 retires, and its fate is %+v, want %+v", v.Name, prefix, v.Fate, want)
			}
		}
	}
	if under == 0 {
		t.Fatal("no row is under a Tier A backend's prefix: the derivation matches nothing")
	}
}

var unitShape = regexp.MustCompile(`^L\d+-\d+$`)

func TestEveryRemovedRowNamesItsUnitAndRelease(t *testing.T) {
	removedRows := 0
	for _, v := range envspec.All() {
		if v.Fate.Kept() {
			continue
		}
		removedRows++
		if !unitShape.MatchString(v.Fate.Unit) {
			t.Errorf("%s: unit %q is not a plan unit (L<lot>-<n>)", v.Name, v.Fate.Unit)
		}
		if v.Fate.In != removed.V8 && v.Fate.In != envspec.V9 {
			t.Errorf("%s: release %q is neither %s nor %s", v.Name, v.Fate.In, removed.V8, envspec.V9)
		}
	}
	if removedRows == 0 {
		t.Fatal("no row is removed: the condemned names are not fated")
	}
}

// Every row's fate is the plan's: Tier A, claude_code and the condemned list
// removed by their unit, every other row kept.
func TestEveryFateIsThePlans(t *testing.T) {
	found := map[string]bool{}
	for _, v := range envspec.All() {
		if want := expectedFate(t, v); v.Fate != want {
			t.Errorf("%s: fate %+v, the plan decides %+v", v.Name, v.Fate, want)
		}
		found[v.Name] = true
	}
	for name := range condemned {
		if !found[name] {
			t.Errorf("%s is condemned by the plan and has no row", name)
		}
	}
}
