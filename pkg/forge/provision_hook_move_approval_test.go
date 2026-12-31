package forge

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// A reconcile reuses the integration's sealed hook secret and mints
// nothing, so the mint's approval is never asked on it — but a reconcile
// that re-registers the hook at ANOTHER origin carries that durable secret
// to whoever answers there. The move asks the mint's question
// (ApproveTeamTokenMint) before anything is written; a reconcile that keeps
// the hook where it is never asks.

// provisionGroupAPI provisions group/api on conn-1 for review-pr.
func provisionGroupAPI(ctx context.Context, o *Orchestrator) (ProvisionResult, error) {
	return o.Provision(ctx, ProvisionRequest{
		TenantID: "t1", ConnectionID: "conn-1", RepoFullName: "group/api",
		BotIDs: []string{"review-pr"}, ActorID: "u1",
	})
}

// refuseEveryMint swaps the approval seam for one that refuses, and answers
// how many times it was asked.
func refuseEveryMint(o *Orchestrator) *int {
	asked := 0
	o.ApproveTeamTokenMint = func(ctx context.Context) (context.Context, error) {
		asked++
		return ctx, errMintSeamMarker
	}
	return &asked
}

// TestProvision_AHookMovedToAnotherOriginAsksTheMintApproval: a hook base
// pinned on the connection after the hook was registered (a pin written
// before the pin's own gate existed, say) moves the hook only for a
// credential the approval grants. A refusing seam aborts the reconcile with
// ErrMintNotApproved, and the forge-side hook and the integration keep the
// origin they had.
func TestProvision_AHookMovedToAnotherOriginAsksTheMintApproval(t *testing.T) {
	o, fa, sealer := newTestOrch(t)
	conn := seedConn(t, o, sealer)
	ctx := context.Background()
	if _, err := provisionGroupAPI(ctx, o); err != nil {
		t.Fatalf("first enable: %v", err)
	}
	before := hookURLFor(t, fa, "group/api")
	if !strings.HasPrefix(before, "https://iterion.example.com/") {
		t.Fatalf("first enable registered %q, want the deployment's public URL", before)
	}

	conn.WebhookBaseURL = "https://hooks.elsewhere.example"
	if err := o.Connections.Update(ctx, conn); err != nil {
		t.Fatal(err)
	}
	asked := refuseEveryMint(o)
	_, err := provisionGroupAPI(ctx, o)
	if err == nil {
		t.Fatal("a reconcile moved the hook to another origin without the mint's approval")
	}
	if !errors.Is(err, ErrMintNotApproved) || !errors.Is(err, errMintSeamMarker) {
		t.Fatalf("refusal %v does not carry ErrMintNotApproved and the seam's reason", err)
	}
	if *asked != 1 {
		t.Fatalf("the approval was asked %d times, want once", *asked)
	}
	if got := hookURLFor(t, fa, "group/api"); got != before {
		t.Fatalf("the refused reconcile moved the forge-side hook: %q → %q", before, got)
	}
	ri, gerr := o.Integrations.GetProvisionByConnRepo(ctx, "t1", "conn-1", "group/api")
	if gerr != nil {
		t.Fatal(gerr)
	}
	if ri.HookURL != before {
		t.Fatalf("the refused reconcile rewrote the integration's hook URL: %q → %q", before, ri.HookURL)
	}
}

// TestProvision_AReconcileThatKeepsTheOriginNeverAsks is the control: the
// same refusing seam, no move — the reconcile succeeds without asking, so a
// stored personal access token keeps reconciling a repo whose hook stays
// where it is.
func TestProvision_AReconcileThatKeepsTheOriginNeverAsks(t *testing.T) {
	o, fa, sealer := newTestOrch(t)
	seedConn(t, o, sealer)
	ctx := context.Background()
	if _, err := provisionGroupAPI(ctx, o); err != nil {
		t.Fatalf("first enable: %v", err)
	}
	before := hookURLFor(t, fa, "group/api")
	asked := refuseEveryMint(o)
	if _, err := provisionGroupAPI(ctx, o); err != nil {
		t.Fatalf("a reconcile that keeps the hook's origin was refused: %v", err)
	}
	if *asked != 0 {
		t.Fatalf("a reconcile that keeps the hook's origin asked the approval %d times", *asked)
	}
	if got := hookURLFor(t, fa, "group/api"); got != before {
		t.Fatalf("the hook moved: %q → %q", before, got)
	}
}

// TestSameHookOrigin pins the comparison the move is judged on: scheme and
// host, case-insensitive; the path (the webhook id) is not the origin; an
// empty side has no origin to keep.
func TestSameHookOrigin(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		want bool
	}{
		{"https://iterion.example.com/api/webhooks/gitlab/1", "https://ITERION.example.com/api/webhooks/gitlab/2", true},
		{"https://iterion.example.com/api/webhooks/gitlab/1", "http://iterion.example.com/api/webhooks/gitlab/1", false},
		{"https://iterion.example.com/api/webhooks/gitlab/1", "https://iterion.example.com:8443/api/webhooks/gitlab/1", false},
		{"https://iterion.example.com/api/webhooks/gitlab/1", "https://attacker.example/api/webhooks/gitlab/1", false},
		{"", "https://iterion.example.com/api/webhooks/gitlab/1", false},
		{"https://iterion.example.com/api/webhooks/gitlab/1", "", false},
	} {
		if got := sameHookOrigin(tc.a, tc.b); got != tc.want {
			t.Errorf("sameHookOrigin(%q, %q) = %v, want %v", tc.a, tc.b, got, tc.want)
		}
	}
}
