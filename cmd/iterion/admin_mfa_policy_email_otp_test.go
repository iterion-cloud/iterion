package main

import (
	"errors"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
)

// F12, offline path: the super-admin requirement binds for the platform,
// where an email OTP never counts, so an offline relaxation that only the
// email OTP could meet is refused. The refusal is the policy's feasibility
// (AdminFeasible), which no store decides: the offline editor's memory
// store stands in, and pkg/auth's TestEmailOTPAllowanceAwaitsIdPTrustStep
// pins the online refusal of that requirement on both stores.
func TestOfflineEmailOTPOnlyAdminRequirementRefused(t *testing.T) {
	yes := true
	relax := mfa.OfflineChange{Role: "super_admin", Required: &yes, Minimum: mfa.AAL1}
	for _, tc := range []struct {
		name    string
		methods []mfa.Kind
		want    error
	}{
		{"EmailOTPOnly", []mfa.Kind{mfa.KindEmailOTP}, auth.ErrPolicyNotMet},
		{"BesideTOTP", []mfa.Kind{mfa.KindTOTP, mfa.KindEmailOTP}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, store := offlineEditor(t, resetPolicy{}, mfa.PolicySpec{Methods: tc.methods})
			ctx, err := auth.WithActID(t.Context(), "")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := svc.OfflineMFAPolicy(ctx, relax); !errors.Is(err, tc.want) && (tc.want != nil || err != nil) {
				t.Fatalf("offline relaxation: got %v, want %v", err, tc.want)
			}
			snap, err := store.PolicySnapshot(t.Context(), []string{"platform"}, 0)
			if err != nil {
				t.Fatal(err)
			}
			if committed := snap.Effective(mfa.PlatformScope()).Roles["super_admin"].Minimum == mfa.AAL1; committed != (tc.want == nil) {
				t.Fatalf("relaxation committed: %v", committed)
			}
		})
	}
}
