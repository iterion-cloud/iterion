package ciguard

import (
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// verdictStepIfs is the closed set of step-level `if:` carried by the jobs
// whose conclusion is a verdict — the gated legs, the required checks and the
// held ones — keyed by job and step (its name, or its `uses:` when it has
// none), each pinned byte for byte. A step its `if:` skips leaves the job's
// conclusion to the steps that ran: skip the step that runs the leg's tests,
// or the lint itself, and the job reports SUCCESS, its aggregator or the
// ruleset reads that success, and the check is green over work that never
// ran — the job-level trap of TestEveryJobPicksASide, one level down, and
// worse: the job reads `success`, not `skipped`, so no forgiveness rule is
// even consulted. The conditions pinned here pick a shard (the freshness gate,
// gofmt, vet and the capability census run on shard 2, the live compile
// on shard 0), check a pull request's own diff on a pull request alone, install a
// tool for the one event its check uses it on, note the runner, or collect
// diagnostics after a failure; none skips a verdict's work on an event where
// that work applies.
var verdictStepIfs = map[string]map[string]string{
	"test-unit": {
		"Go came from the runner image":             "runner.environment == 'self-hosted'",
		"Generated artefacts are fresh (fail fast)": "matrix.shard == 2",
		"gofmt (check)":                             "matrix.shard == 2",
		"go vet":                                    "matrix.shard == 2",
		"REST inventory annex is fresh (task restapi:check)":                    "matrix.shard == 2",
		"Dispatcher catalogue ships empty (task templates:dispatch-bots:check)": "matrix.shard == 2",
		"A reader change names itself":                                          "matrix.shard == 2 && github.event_name == 'pull_request'",
		"Test capability census":                                                "always() && matrix.shard == 2",
		"Publish test capabilities":                                             "always() && matrix.shard == 2",
		"Live e2e compile check":                                                "matrix.shard == 0",
	},
	"test-e2e": {
		"Go came from the runner image": "runner.environment == 'self-hosted'",
	},
	"mongo-conformance": {
		"Mongo diagnostics on failure": "failure()",
	},
	// cosign serves the tap formula check alone, which needs it on a tap
	// update only and verifies nothing on any other event; a condition that
	// skipped it on a tap update fails that check closed, without cosign.
	"brand": {
		"Install cosign": "${{ " + tapUpdate + " }}",
	},
}

// TestVerdictStepsCarryOnlyPinnedConditions refuses any step-level `if:` on a
// gated leg, a required or a held check outside verdictStepIfs, and any
// pinned one whose spelling moved.
// Like the job-level rule, it compares rather than evaluates: a new condition
// is added here, in the same change, by someone who read why it cannot skip a
// test run.
func TestVerdictStepsCarryOnlyPinnedConditions(t *testing.T) {
	var wf struct {
		Jobs map[string]struct {
			Steps []struct {
				Name string `yaml:"name"`
				Uses string `yaml:"uses"`
				If   string `yaml:"if"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(mustRead(t, workflowPaths[0]), &wf); err != nil {
		t.Fatalf("parse %s: %v", workflowPaths[0], err)
	}
	verdicts := map[string]bool{}
	for _, bucket := range []map[string]bool{gatedJobs, requiredChecks, heldChecks} {
		for job := range bucket {
			verdicts[job] = true
		}
	}
	for job := range verdictStepIfs {
		if !verdicts[job] {
			t.Errorf("verdictStepIfs names %q, which is neither a gated leg nor a required or held check", job)
		}
	}
	for job := range verdicts {
		steps := wf.Jobs[job].Steps
		if len(steps) == 0 {
			t.Errorf("verdict job %q has no steps in %s — the bucket drifted from the file", job, workflowPaths[0])
		}
		seen := map[string]bool{}
		for _, st := range steps {
			key := st.Name
			if key == "" {
				key = st.Uses
			}
			want, pinned := verdictStepIfs[job][key]
			switch {
			case pinned:
				seen[key] = true
				if st.If != want {
					t.Errorf("verdict job %q step %q carries `if:` %q, pinned to exactly %q", job, key, st.If, want)
				}
			case strings.TrimSpace(st.If) != "":
				t.Errorf("verdict job %q step %q carries `if:` %q — a skipped step leaves the job green, and its aggregator or the ruleset reads that success: a condition that skips the job's work on some event is a check green over nothing. Pin it in verdictStepIfs only once it provably skips none of that work", job, key, st.If)
			}
		}
		for key := range verdictStepIfs[job] {
			if !seen[key] {
				t.Errorf("verdictStepIfs pins %q in %q, which has no such step — the pin drifted from the file", key, job)
			}
		}
	}
}
