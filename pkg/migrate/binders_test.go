package migrate_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/auth/passwordseal"
	"github.com/iterion-cloud/iterion/pkg/migrate"
	"github.com/iterion-cloud/iterion/pkg/secrets"
)

// A typed nil must clear a previous binding. Neither a census nor a claim
// can use that stale registry, even for a step that needs an empty fleet.
func TestWithFleetTypedNil(t *testing.T) {
	for _, tc := range []struct {
		name string
		req  migrate.Requirements
	}{
		{"guarded", migrate.Requirements{FleetGuard: true, Capabilities: []string{recordsCapability}}},
		{"empty", migrate.Requirements{FleetEmpty: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			env := mongoShapedBackend{}.New(t)
			step := &requirementsStep{req: tc.req, fixedCensus: fixedCensus{c: migrate.Census{Fingerprint: "first"}}}
			reg, err := migrate.NewRegistry(step)
			if err != nil {
				t.Fatal(err)
			}
			f := &fleetProbe{}
			if tc.req.FleetGuard {
				f.members = compatibleFleet()
			}
			r := &migrate.Runner{Ledger: env.Ledger, Handles: env.Handles.WithFleet(f), Registry: reg,
				Actor: "test", Capabilities: migrate.NewCapabilities(recordsCapability)}
			if _, err := r.Census(ctx, nil); err != nil {
				t.Fatal(err)
			}
			var missing *fleetProbe
			r.Handles.WithFleet(missing)
			const refusal = "no fleet registry reader"
			if _, err := r.Apply(ctx, nil, migrate.ApplyOptions{}); !errors.Is(err, migrate.ErrPreApplyRefused) || !strings.Contains(err.Error(), refusal) {
				t.Fatalf("claim with a typed-nil fleet: %v, want the missing registry refusal", err)
			}
			if _, err := r.Census(ctx, nil); err == nil || !strings.Contains(err.Error(), refusal) {
				t.Fatalf("census with a typed-nil fleet: %v, want the missing registry refusal", err)
			}
			if e, ok, err := r.Ledger.Entry(ctx, step.ID()); err != nil || !ok || e.Apply != nil || e.Revision != 1 {
				t.Fatal("a refused claim or census moved the ledger")
			}
		})
	}
}

func TestWithSealerTypedNil(t *testing.T) {
	type ring struct{ secrets.KeyedSealer }
	h := mongoShapedBackend{}.New(t).Handles
	present := &ring{}
	if h.WithSealer(present).Target().Sealer != present {
		t.Fatal("a non-nil sealer did not reach the target")
	}
	var missing *ring
	dst := h.WithSealer(missing).Target()
	if dst.Sealer != nil {
		t.Errorf("a typed-nil sealer left %T bound", dst.Sealer)
	}
	step := passwordseal.New()
	const refusal = "no secrets key ring"
	if _, err := step.PreApply(t.Context(), dst); err == nil || !strings.Contains(err.Error(), refusal) {
		t.Error("pre-apply did not refuse the missing key ring")
	}
	if _, err := step.Apply(t.Context(), dst, 0); err == nil || !strings.Contains(err.Error(), refusal) {
		t.Error("apply did not refuse the missing key ring")
	}
}
