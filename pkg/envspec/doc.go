// Package envspec classifies every ITERION_ environment name the engine
// spells: one typed row per name, or per family a prefix composes, saying who
// the name binds, what its value is and what the v8 pruning decides for it.
//
// # The rows
//
// A row's Class answers ADR-132 §1's question — who does the name bind? — as
// the engine treats the name today: the process, a guard, a run, a child the
// engine starts, a credential, a test harness; or nobody, for a stream name
// spelled like a variable and the build metadata an image bakes. Its Type is
// the shape of the value the reader parses, and its Note says what else the
// reader takes (a word that disables a bound, a unit suffix). Writable says
// whether a stored bot var may set the name today. Its Fate is Kept, or the
// release and the plan unit that remove the name; the condemned names are
// fated here before any reader changes, so the units that remove them, and
// the typed refusals pkg/removed renders, find the decision in one place.
//
// The registry only declares: no reader goes through it yet, and no name is
// read, refused or redacted differently because of a row.
//
// # What holds it
//
// The census test holds the registry to the tree: every ITERION_ string
// literal of the engine's Go source under pkg/, cmd/ and internal/ (whatever
// its build tags, raw strings included, comments not), every name spelled by
// the manifests and scripts it embeds under pkg or by the chart's templates,
// and every name an ENV instruction of a tracked Dockerfile sets, has exactly
// one row; every spelling ending in an underscore has a Family row; and every
// row names something the tree spells. The scan reads the trees
// pkg/platformcfg's engineEnvNames reads, with the same skips and the same
// classification tables blanked — a test holds the two tables equal — plus
// the chart and the Dockerfiles; it never reads this package, so the
// registry cannot certify itself. internal/envtrust's claude_code freeze
// test skips only envtrust's own inventory, so registry.go keeps every
// frozen knob spelled for it: the stale-row check here is what reports a
// knob whose last reader left.
//
// The agreement test holds each class to the gates of internal/envtrust —
// Credential exactly where CredentialShapedName answers, Guard, EngineChild
// and Process only where OperatorGradeRefused does, Harness and NotEnv only
// where it does not, and Writable exactly where it does not — and each Type
// to the typed read pkg/config makes of the name; a name a stored bot var
// may carry says why in its Note, and every name internal/isolationenv reads
// is classed Guard or Process. The fate test derives the Tier A removals
// from pkg/removed's backends, minus the names the claw backend reads, which
// the L3 chapter keeps, and holds every other removal to the plan's list.
//
// # The one declaration
//
// registryRows in registry.go is the only declaration of this package that
// spells a name: no other string literal of a non-test file holds ITERION_.
// pkg/platformcfg's census blanks that declaration before it reads the file,
// as it blanks envtrust's inventory: a classification is not a name the
// engine reads.
//
// The package is a leaf: it imports the standard library and pkg/removed,
// itself a leaf, so internal/envtrust may import it.
package envspec
