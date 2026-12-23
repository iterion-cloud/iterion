package orgsweep

import (
	"errors"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/identity"
)

// TestWithheldSweepNamesTheWayOut: a pass withheld on runs it could not
// delete says how an operator ends a refusal no retry changes — repair the
// record, or name the org in the escape hatch (ForceSweepEnv) — so a
// permanent refusal does not read like a failure the next night clears.
func TestWithheldSweepNamesTheWayOut(t *testing.T) {
	err := withheldSweep(identity.Org{ID: "org-hint"}, []error{errors.New("run r-1: invalid cleanup state")})
	for _, want := range []string{"withheld", "repaired", ForceSweepEnv} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("the withheld pass %q does not say %q", err, want)
		}
	}
}
