package server

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/lease"
	gatewayadmin "github.com/iterion-cloud/iterion/pkg/llmgateway/admin"
	"github.com/iterion-cloud/iterion/pkg/llmgateway/ledger"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/platformcfg"
)

// A replica that does not know where the gateway is gives the lease to one that
// does. An iterion without a gateway has nothing to reconcile.
func TestTheReconciliationNeedsTheGatewayOnceThereWasOne(t *testing.T) {
	mark := platformcfg.LLMGatewayMark{Store: platformcfg.NewMemoryStore[platformcfg.LLMGateway]()}
	link, err := gatewayadmin.NewLink(gatewayadmin.LinkOptions{Installation: mark, Log: iterlog.Nop()})
	if err != nil {
		t.Fatal(err)
	}
	if (&Server{}).llmGatewayStarts() {
		t.Error("a server without cloud stores reconciles")
	}
	s := &Server{cfg: Config{LLMGateway: link}}
	if !s.llmGatewayStarts() {
		t.Error("the reconciliation does not start")
	}
	if got := s.reconcileLLMGateway(t.Context()); got != lease.VerdictProgressed {
		t.Errorf("without a gateway: %v", got)
	}
	for range 2 {
		if err := mark.Install(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if got := s.reconcileLLMGateway(t.Context()); got == lease.VerdictProgressed || got == lease.VerdictIdle {
		t.Errorf("with one that is not configured here: %v", got)
	}
}

// closing is a gateway that notes what it closed, and may refuse to.
type closing struct {
	closed  []ledger.HolderID
	refuses func(ledger.HolderID) error
	settled func()
}

func (c *closing) Ending(_ context.Context, _ string, holders []ledger.HolderID, _ string) error {
	var errs []error
	for _, h := range holders {
		errs = append(errs, c.refuses(h))
	}
	c.closed = append(c.closed, holders...)
	return errors.Join(errs...)
}

func (c *closing) Settle(context.Context, string, []ledger.HolderID) error {
	if f := c.settled; f != nil {
		c.settled = nil
		f()
	}
	return nil
}

// Once the organization membership is gone, a grant that came meanwhile goes too,
// whatever the gateway says.
func TestARemovalThatBeganIsFinishedWithoutTheGateway(t *testing.T) {
	s := newOrgCredsTestServer(t)
	seedRacer(t, s) // org member of o1
	seedTeamGrant(t, s, racerID, "t1", identity.RoleMember)
	gateway := &closing{refuses: func(ledger.HolderID) error { return nil }}
	gateway.settled = func() { // the first pass is over
		seedTeamGrant(t, s, racerID, "t2", identity.RoleMember)
		gateway.refuses = func(ledger.HolderID) error { return errors.New("no majority") }
	}
	s.authSvc.SetGateway(gateway)
	w := newErrorRecorder()
	s.handleRemoveOrgMember(w, teamReq(orgAdminCtx(), "DELETE", "/api/orgs/o1/members/"+racerID, "", "o1", racerID))
	if w.Code != http.StatusNoContent {
		t.Errorf("answered %d %s", w.Code, w.Body.String())
	}
	if _, there := teamGrantRole(t, s, racerID, "t2"); there {
		t.Error("the grant that came during the removal stands")
	}
	if !slices.Contains(gateway.closed, ledger.Member("t2", racerID)) {
		t.Error("the gateway was not even asked")
	}
}

// A gateway that cannot close the accesses leaves the member as they were, and
// the caller is told to try again.
func TestARemovalTheGatewayRefusesChangesNothing(t *testing.T) {
	s := newOrgCredsTestServer(t)
	seedRacer(t, s) // org member of o1
	for _, team := range []string{"t1", "t2"} {
		seedTeamGrant(t, s, racerID, team, identity.RoleMember)
	}
	down := errors.New("mongo-0.internal: no majority")
	gateway := &closing{}
	s.authSvc.SetGateway(gateway)
	standing := func() (rows int) {
		if _, err := s.authStore().GetOrgMembership(t.Context(), racerID, "o1"); err == nil {
			rows++
		}
		for _, team := range []string{"t1", "t2"} {
			if _, there := teamGrantRole(t, s, racerID, team); there {
				rows++
			}
		}
		return rows
	}
	remove := func() *errorRecorder {
		w := newErrorRecorder()
		s.handleRemoveOrgMember(w, teamReq(orgAdminCtx(), "DELETE", "/api/orgs/o1/members/"+racerID, "", "o1", racerID))
		return w
	}
	members := []ledger.HolderID{ledger.Member("t1", racerID), ledger.Member("t2", racerID)}
	// Whichever of the two it is.
	for _, kept := range members {
		gateway.refuses = func(h ledger.HolderID) error {
			if h == kept {
				return down
			}
			return nil
		}
		w := remove()
		if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "llm_gateway_unavailable") || strings.Contains(w.Body.String(), "mongo-0") {
			t.Errorf("%s refused: %d %s", kept, w.Code, w.Body.String())
		}
		if n := standing(); n != 3 {
			t.Errorf("%s refused: %d rows left of 3", kept, n)
		}
	}
	gateway.refuses = func(ledger.HolderID) error { return down }
	if w := deleteTeamAs(s, orgAdminCtx(), "t2"); w.Code != http.StatusServiceUnavailable || standing() != 3 {
		t.Errorf("a team the gateway keeps: %d %s, %d rows", w.Code, w.Body.String(), standing())
	}

	gateway.refuses, gateway.closed = func(ledger.HolderID) error { return nil }, nil
	if w := remove(); w.Code != http.StatusNoContent || standing() != 0 {
		t.Errorf("removed: %d %s, %d rows left", w.Code, w.Body.String(), standing())
	}
	slices.Sort(gateway.closed)
	if !slices.Equal(gateway.closed, members) {
		t.Errorf("closed %v, want %v", gateway.closed, members)
	}
	gateway.closed = nil
	seedTeamGrant(t, s, "orgadmin", "t2", identity.RoleMember)
	if w := deleteTeamAs(s, orgAdminCtx(), "t2"); w.Code != http.StatusNoContent || !slices.Equal(gateway.closed, []ledger.HolderID{ledger.Team("t2")}) {
		t.Errorf("a deleted team: %d %s, closed %v", w.Code, w.Body.String(), gateway.closed)
	}
}

// A placement whose organization membership vanished takes its grant back,
// whatever the gateway says.
func TestAPlacementThatIsUnwoundDoesNotWaitForTheGateway(t *testing.T) {
	s := newOrgCredsTestServer(t)
	seedRacer(t, s)
	s.authSvc.SetGateway(&closing{refuses: func(ledger.HolderID) error { return errors.New("no majority") }})
	real := s.authStore()
	gate := newPlacementReadGate(real, racerID, "o1")
	s.authSvc.SetStoreForTest(gate)
	placed, done := newErrorRecorder(), make(chan struct{})
	go func() {
		defer close(done)
		s.handlePutTeamMember(placed, teamReq(orgAdminCtx(), "PUT", "/api/teams/t1/members/"+racerID, `{"role":"member"}`, "t1", racerID))
	}()
	awaitGate(t, gate.reached, "the handler reaching the gated store call")
	err := real.DeleteOrgMembership(t.Context(), racerID, "o1")
	close(gate.release)
	awaitGate(t, done, "the gated handler returning")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := real.GetMembership(t.Context(), racerID, "t1"); !errors.Is(err, identity.ErrNotFound) || placed.Code != http.StatusConflict {
		t.Errorf("the grant: %v; the placement: %d %s", err, placed.Code, placed.Body.String())
	}
}
