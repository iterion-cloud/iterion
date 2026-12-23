package envspec

import (
	"slices"
	"strings"
)

// Class says who a name binds (ADR-132 §1), as the engine treats it today.
type Class string

const (
	// Process configures the engine process, the deployment's posture or the
	// platform's governance: a store, a port, a cadence, a tenant quota
	// default, a ceiling the tenant cannot raise. It keeps its environment.
	Process Class = "process"
	// Guard lifts or weakens a guard: a security switch, a bound on what
	// untrusted input or a run's work may cost, the code and configuration
	// loaded from a repository or the host, workspace safety.
	Guard Class = "guard"
	// RunSetting changes what a run observes and is a target of the units
	// that give run settings their records (L5-07 to L5-09): a knob, a
	// routing default, a tenant-tunable ceiling, a launch knob.
	RunSetting Class = "run-setting"
	// EngineChild is written by the engine into the environment of a child
	// it starts: a run's identity, its stores, a marker the child reads.
	EngineChild Class = "engine-child"
	// Credential reads as a credential: internal/envtrust's
	// CredentialShapedName answers for the name, so the gates that ask it
	// (a stored bot var, a project .env) refuse the name as one, whatever
	// the value holds.
	Credential Class = "credential"
	// Harness is read by a test or live harness only, never by the server
	// or the runner.
	Harness Class = "harness"
	// NotEnv is spelled like a name and is not an environment variable: a
	// NATS stream name.
	NotEnv Class = "not-env"
	// BuildMetadata is baked into the published images by their build; no
	// Go source spells it.
	BuildMetadata Class = "build-metadata"
)

// Type is the shape of the value the engine parses for a name.
type Type string

const (
	// String is free text the reader takes as written.
	String Type = "string"
	// Int is a base-10 integer.
	Int Type = "int"
	// Uint is a non-negative base-10 integer.
	Uint Type = "uint"
	// Float is a decimal number: a ratio, a percentage, an amount of money.
	Float Type = "float"
	// Bool is a switch, whatever spellings its reader accepts (1/0,
	// true/false, on/off, yes/no).
	Bool Type = "bool"
	// Duration is a Go duration ("90s", "15m").
	Duration Type = "duration"
	// CSV is a comma-separated list.
	CSV Type = "csv"
	// URL is an endpoint: a URL, a URI or a scheme://host address.
	URL Type = "url"
	// Path is a filesystem path, a binary to run included.
	Path Type = "path"
	// Enum is one word of a fixed set the reader names.
	Enum Type = "enum"
)

// V9 is the release that retires the claude_code harness and its names
// (ADR-178). removed.V8 is the release of the v8 pruning.
const V9 = "9.0.0"

// Fate is what the pruning decides for a name: kept, or removed in a release
// by a unit of the plan.
type Fate struct {
	// In is the release that removes the name, a bare X.Y.Z; empty for a
	// name the pruning keeps.
	In string
	// Unit is the plan unit that removes the name ("L5-13"); empty for a
	// name the pruning keeps.
	Unit string
}

// Kept reports whether the pruning keeps the name.
func (f Fate) Kept() bool { return f == Fate{} }

// Var is one row of the registry.
type Var struct {
	// Name is the name as the engine spells it. A family's Name is its
	// prefix, which ends in an underscore.
	Name string
	// Family marks a row whose Name is a prefix the engine composes names
	// under at run time (a plugin's configuration key, a node session).
	Family bool
	// Class says who the name binds.
	Class Class
	// Type is the shape of the value; a family whose members differ says
	// so in its Note and is String. A reader that also takes what the type
	// does not spell — a word that disables a bound, a unit suffix, a count
	// in a float's notation — is described in the Note.
	Type Type
	// Writable says a stored bot var may set the name today:
	// internal/envtrust's OperatorGradeRefused, the inventory
	// pkg/platformcfg's bot-var gate asks, does not refuse it. Class alone
	// does not give this verdict for a RunSetting: the bot knobs are
	// writable today, and so is ITERION_COMPRESS, the one launch knob that
	// is a run-behaviour default; the tenant-tunable ceilings, the three
	// other launch knobs (ITERION_AMBIENT_CONTEXT, ITERION_AUTO_MEMORY,
	// ITERION_PERMISSION), the routing defaults and the usage-cap settings
	// are refused.
	Writable bool
	// Fate is what the pruning decides for the name.
	Fate Fate
	// Note says what the class alone does not: the reason a stored bot var
	// may carry the name, a spelling the credential shape reads as a
	// credential, a fate the plan leaves uncertain.
	Note string
}

// All returns every row, sorted by name. The slice is a copy: a caller
// cannot edit the registry through it.
func All() []Var { return slices.Clone(registryRows) }

// Lookup returns the row of name: the row that spells name exactly, else
// the family with the longest prefix of name. Names are compared as written,
// case included: the registry holds the spelling the engine reads.
func Lookup(name string) (Var, bool) { return lookupIn(registryRows, name) }

// lookupIn is Lookup over rows.
func lookupIn(rows []Var, name string) (Var, bool) {
	for _, v := range rows {
		if !v.Family && v.Name == name {
			return v, true
		}
	}
	best, found := Var{}, false
	for _, v := range rows {
		if v.Family && strings.HasPrefix(name, v.Name) && len(v.Name) > len(best.Name) {
			best, found = v, true
		}
	}
	return best, found
}
