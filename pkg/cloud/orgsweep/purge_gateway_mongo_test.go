package orgsweep

import (
	"context"
	"errors"
	"slices"
	"testing"
)

// The LLM gateway forgets the organization while its teams are still known, and
// an organization it cannot forget yet stays.
func TestPurgeOrg_Mongo_PurgesTheGatewayBeforeTheIdentities(t *testing.T) {
	o := newOddRecordOrg(t)
	held := errors.New("a call is not settled yet")
	var asked []string
	o.purger.Gateway = func(_ context.Context, org string, teams []string) error {
		if o.cascaded {
			t.Error("the identities went first")
		}
		asked = append([]string{org}, teams...)
		return held
	}
	if _, err := o.purger.PurgeOrg(o.ctx, "org-odd"); !errors.Is(err, held) || o.cascaded {
		t.Fatalf("answered %v, cascaded %v", err, o.cascaded)
	}
	if !slices.Equal(asked, []string{"org-odd", o.team}) {
		t.Fatalf("the gateway was asked for %v", asked)
	}
	held = nil
	if _, err := o.purger.PurgeOrg(o.ctx, "org-odd"); err != nil || !o.cascaded {
		t.Fatalf("answered %v, cascaded %v", err, o.cascaded)
	}
}
