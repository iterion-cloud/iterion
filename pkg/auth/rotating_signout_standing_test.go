package auth

import (
	"context"
	"errors"
	"testing"
)

// A lineage signed out while its rotation is in flight: the sign-out records
// the lineage, and its pass (RevokeLineageSessions) leaves the retired row as
// it is, rotation record included, so LineageStanding alone still answers
// "rotating". The revocation record (sessionNotRevoked) is what refuses the
// lineage's access token, and this is the one scenario where it alone does.
func TestALineageSignedOutMidRotationDoesNotStand(t *testing.T) {
	ctx := context.Background()
	f := newRotationFixture(t, errStoreUnreachable)
	access := fixtureAccess(t, f)
	f.sessions.failCreateArmed.Store(true)
	if _, err := f.svc.Refresh(ctx, f.token, "ua", "ip"); err == nil {
		t.Fatal("the refresh whose successor write failed reported success")
	}
	if _, err := f.svc.CheckStanding(ctx, access); err != nil {
		t.Fatalf("control: the access token of a lineage mid-rotation: %v, want it standing", err)
	}
	if err := f.svc.Logout(ctx, f.token); err != nil {
		t.Fatalf("Logout of the retired token: %v", err)
	}
	f.svc.WaitRevocationPasses()
	st, err := f.sessions.LineageStanding(ctx, f.userID, access.SessionLineage, f.svc.rotationStandingWindow())
	if err != nil {
		t.Fatalf("read the lineage standing after the sign-out: %v", err)
	}
	if st != LineageRotating {
		t.Fatalf("control: LineageStanding after the sign-out = %v, want rotating — the lineage store refuses it alone, so this is not the scenario the test isolates", st)
	}
	if _, err := f.svc.CheckStanding(ctx, access); !errors.Is(err, ErrSessionRevoked) {
		t.Fatalf("the access token of a lineage signed out mid-rotation: %v, want ErrSessionRevoked", err)
	}
}
