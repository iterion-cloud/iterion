package auth

import (
	"context"
	"errors"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
)

// evaluationsOf runs f and returns the number of evaluations the gate
// prepared meanwhile.
func evaluationsOf(f func()) (n int) {
	restore := mfa.CountEvaluationsForTest(func() { n++ })
	defer restore()
	f()
	return n
}

// A refused sensitive action runs no offer search: its own evaluation
// (evaluateAction) is one evaluation, and the step-up it issues costs one
// evaluation beside the search of Answerable for the ticket it binds,
// which alone reads the candidates.
func TestRefusedActionRunsOnlyTheSearchOfItsTicket(t *testing.T) {
	f := newOTPFixture(t, memoryActPods, false)
	ctx := t.Context()
	_, id, action := onRiskSkippedSession(t, f, emailOTPMethods(), []mfa.Kind{mfa.KindEmailOTP})
	var err error
	if n := evaluationsOf(func() { _, _, err = f.a.authorizeAction(ctx, id, action) }); !errors.Is(err, ErrStepUp) || n != 1 {
		t.Fatalf("the refused action ran %d evaluations (%v), want one refusal of step_up_required", n, err)
	}
	var r mfa.Request
	checkRecord(t, f.a.policyRead(ctx, func(tx context.Context) error {
		_, r, err = f.a.stepRequest(tx, id, action)
		return err
	}))
	b := mfa.Binding{UserID: id.UserID, Root: id.SessionLineage, Generation: id.SessionGeneration,
		Use: r.Use, Scope: r.Scope, Category: r.Category, Act: r.Act, Primary: r.Carried.Proofs[0],
		Step: &mfa.StepBinding{Action: r.Action.Clone(), MaximumAge: r.StepUpAge(), AccessExpires: id.ExpiresAt}}
	var ids []string
	search := evaluationsOf(func() { ids, _ = f.a.records.factors.Answerable(b, r) })
	if len(ids) == 0 || search < 2 {
		t.Fatalf("fixture: the ticket's search accepts %v in %d evaluations", ids, search)
	}
	var step StepUpPrompt
	issue := evaluationsOf(func() { step, err = f.a.IssueStepUp(ctx, id, action, nil) })
	checkRecord(t, err)
	if step.Challenge == nil {
		t.Fatal("the step-up issued no challenge")
	}
	if issue != 1+search {
		t.Fatalf("the step-up issue ran %d evaluations, want its decision and the %d of its ticket's search", issue, search)
	}
}
