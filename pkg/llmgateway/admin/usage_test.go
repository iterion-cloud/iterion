package admin

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/llmgateway/catalog"
	"github.com/iterion-cloud/iterion/pkg/llmgateway/ledger"
	"github.com/iterion-cloud/iterion/pkg/llmgateway/usage"
)

func (r *rig) spend(amount ledger.Micros) {
	r.Helper()
	a, err := r.led.Admit(r.Context(), ledger.Call{Holders: []ledger.HolderID{ledger.Global, ledger.Org("o1"), ledger.Team("t1")}, Model: "deep", Held: amount})
	r.must(err)
	r.must(r.led.Settle(r.Context(), a, ledger.Outcome{Amount: amount, Usage: &ledger.Usage{Input: 1}, Status: 200}))
}

func (r *rig) spent() usage.Report {
	r.Helper()
	today := usage.DayOf(time.Now(), time.UTC)
	got, err := r.Usage.Report(r.Context(), usage.Query{From: today, To: today, Most: 1})
	r.must(err)
	return got
}

// The catalog keeps the last certification of a model, and the bill of the provider
// has them all.
func TestWhatEveryCertificationCostIsKept(t *testing.T) {
	certifying(t, &company{slow: time.Second}, func(r *rig) {
		trials := func() []usage.Trial {
			r.Helper()
			got, err := r.Usage.Trials(r.Context(), "2000-01-01", "2000-01-02")
			r.must(err)
			return got
		}
		r.must(r.Certify(r.Context(), "deep", 1, r.cost(), "root"))
		r.must(r.Count(r.Context()))
		if got := trials(); len(got) != 0 {
			t.Errorf("before its first call: %+v", got)
		}
		time.Sleep(100 * time.Second)
		r.must(r.Count(r.Context()))
		if got := trials(); len(got) != 1 || got[0].Over || got[0].Calls < 85 || got[0].Calls > 100 || got[0].Spent == 0 || got[0].Provider != "scw" || got[0].Model != "deep" || got[0].Day != "2000-01-01" {
			t.Fatalf("while it runs: %+v", got)
		}
		r.trials.Wait()
		first := r.certification()
		// Another one takes its record, and nobody counted meanwhile.
		r.must(r.Certify(r.Context(), "deep", 2, r.cost(), "root"))
		if got := trials(); len(got) != 1 || !got[0].Over || got[0].Calls != first.Calls || got[0].Spent != first.Spent {
			t.Errorf("once another one begins: %+v, want %d calls for %d", got, first.Calls, first.Spent)
		}
		r.trials.Wait()
		r.must(r.Count(r.Context()))
		if got := trials(); len(got) != 2 || !got[1].Over || got[0].ID == got[1].ID {
			t.Errorf("after two: %+v", got)
		}
		if got := r.spent(); got.Total.Calls != 0 {
			t.Errorf("a budget counted them: %+v", got.Total)
		}
	})
}

// failingTrials cannot keep what a certification cost.
type failingTrials struct {
	usage.Store
	err error
}

func (f failingTrials) PutTrial(context.Context, usage.Trial) error { return f.err }

func TestACertificationDoesNotReplaceOneWhoseCostIsNotKept(t *testing.T) {
	certifying(t, &company{}, func(r *rig) {
		r.must(r.Certify(r.Context(), "deep", 1, r.cost(), "root"))
		r.trials.Wait()
		before := r.certification()
		down := errors.New("no majority")
		r.Usage = failingTrials{r.Usage, down}
		r.wants(r.Certify(r.Context(), "deep", 2, r.cost(), "root"), down)
		if now := r.certification(); now.StartedAt != before.StartedAt {
			t.Errorf("it began: %+v", now)
		}
		r.spend(5)
		r.wants(r.Count(r.Context()), down)
		if got := r.spent(); got.Total.Amount != 5 {
			t.Errorf("the calls wait for the certifications: %+v", got.Total)
		}
	})
}

// failingCertifications does not say which certifications there were.
type failingCertifications struct {
	catalog.Store
	err error
}

func (f failingCertifications) Certifications(context.Context) ([]catalog.Certification, error) {
	return nil, f.err
}

// slowDirectory answers once somebody lets it.
type slowDirectory struct {
	Directory
	asked, let chan struct{}
}

func (d slowDirectory) Org(ctx context.Context, org string) (Status, error) {
	select {
	case d.asked <- struct{}{}:
	default:
	}
	<-d.let
	return d.Directory.Org(ctx, org)
}

func TestTheCallsAreCountedWhileIterionIsSlow(t *testing.T) {
	r := newRig(t)
	r.spend(3)
	slow := slowDirectory{r.Directory, make(chan struct{}, 1), make(chan struct{})}
	r.Directory = slow
	done := make(chan error)
	go func() {
		_, err := LinkForTest(&r.Admin, &mark{}).Reconcile(t.Context())
		done <- err
	}()
	<-slow.asked
	for limit := time.Now().Add(10 * time.Second); r.spent().Total.Amount != 3; time.Sleep(time.Millisecond) {
		if time.Now().After(limit) {
			t.Error("the count waits for the reconciliation")
			break
		}
	}
	close(slow.let)
	r.must(<-done)
}

func TestTheCallsAreCountedWhateverElseFails(t *testing.T) {
	r := newRig(t)
	r.spend(3)
	down := errors.New("iterion's identities do not answer")
	r.dir.err = down
	unread := errors.New("the certifications do not read")
	r.Catalog = failingCertifications{r.Catalog, unread}
	_, err := LinkForTest(&r.Admin, &mark{}).Reconcile(t.Context())
	r.wants(err, down)
	r.wants(err, unread)
	if got := r.spent(); got.Total.Amount != 3 || got.Counted.IsZero() {
		t.Errorf("%+v", got)
	}
}
