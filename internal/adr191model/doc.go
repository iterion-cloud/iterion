// Package adr191model holds the executable model of ADR-191 (a session
// carries its assurance and every session mint passes the second-factor
// gate) as a frozen specification artifact, and the tests that keep the
// record and the model from drifting apart.
//
// model.py encodes, rule by rule, sections 2 to 9 of the record: anchors,
// protection, writers, re-anchoring, trust, counting, requirements and the
// held-factor challenge, the four contracts and the step-up rule, deadlines,
// holds, minimum levels and maximum ages, class withdrawals, the identity
// provider semantics, personal access tokens, resets and dormancy. Its 420
// scenarios are the record's Witnesses rows, each a W-id with its expected
// outcomes; its 550 mutants each reverse one rule, and every mutant turns at
// least one scenario red. model.run.log is the model's committed output:
// every scenario passes and every mutant is killed, each with the rows it
// reddens. The run is deterministic: its output does not depend on Python's
// hash seed.
//
// The model is frozen: it is not ported to Go and receives no new rules. The
// package's test checks, on every `go test ./...`, that the record's reversal
// table is the one model.run.log's killed mutants generate, byte for byte,
// that the record's witness W-ids are the log's scenario ids, and that the
// log reports no failed scenario and no surviving mutant. Running the model
// itself takes minutes and needs python3, so it stays out of the default
// run: `task adr:191:model:check` (or ITERION_ADR191_MODEL_RUN=1 with the
// package's test) runs it again and compares its output with the log, and
// `task adr:191:model` rewrites the log after a model edit.
//
// Slices 1 to 8 of the record turn the scenarios into Go tests against the
// real code, under epic #1407 and umbrella #4334. The model is retired once
// those tests cover all of its scenarios.
package adr191model
