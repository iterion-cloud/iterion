package runview

import (
	"testing"

	"github.com/iterion-cloud/iterion/internal/subbottest"
)

// TestSubbotChildKeepsTheLegacyRecord witnesses
// subbottest.ChildKeepsTheLegacyRecord (ADR-181 D3, Exact P7a) on the child
// the runview service births, against this launcher's own subbotLegacyChildGolden.
func TestSubbotChildKeepsTheLegacyRecord(t *testing.T) {
	subbottest.ChildKeepsTheLegacyRecord(t, runviewSubbotLauncher, subbotLegacyChildGolden)
}
