package admin

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/iterion-cloud/iterion/pkg/llmgateway/catalog"
	"github.com/iterion-cloud/iterion/pkg/llmgateway/ledger"
	"github.com/iterion-cloud/iterion/pkg/llmgateway/proxy"
	"github.com/iterion-cloud/iterion/pkg/textclip"
)

var (
	// ErrCertifying means a certification of the model is under way.
	ErrCertifying = errors.New("gateway administration: this model is being certified already")
	// ErrDearer means a certification may cost more than its administrator allows.
	ErrDearer = errors.New("gateway administration: the certification may cost more than what you allow")

	errLeft     = errors.New("the server that ran it left")
	errLost     = errors.New("another server certifies this model, or the database did not answer in time")
	errOverrun  = errors.New("it cost more than what was allowed: the target uses more than its bound")
	errTooLong  = errors.New("it took too long")
	errReplaced = errors.New("the model changed meanwhile: certify it again")
	errUnkept   = errors.New("it passed, and the gateway's database did not say that it keeps it: read the model again")

	errDisproved = errors.New("the model uses more than its bound, and serves nothing until a certification passes")
	errMayServe  = errors.New("the model uses more than its bound, and the gateway's database did not say that it stops it: turn it off")
)

const (
	// certifyLease is how long a certification holds without a word of the server
	// that runs it, and certifyBeat how often that one says so.
	certifyLease = time.Minute
	certifyBeat  = 15 * time.Second
	// certifyWithin bounds one certification. A provider that has no place for its
	// calls would make it wait for days.
	certifyWithin = 2 * time.Hour
	// whyMost bounds what is kept of a failure, in bytes.
	whyMost = 4000
)

// Certify starts the certification of a model that its administrator saw at rev,
// and returns while it runs: its record says how far it is. It may cost most, which
// is refused before the first call if it is not enough. It counts in no budget of
// the gateway.
func (a *Admin) Certify(ctx context.Context, name string, rev int64, most ledger.Micros, by string) error {
	m, err := a.model(ctx, name, rev)
	if err != nil {
		return err
	}
	t := m.Targets[0]
	p, err := a.Catalog.Provider(ctx, t.Provider)
	if err != nil {
		return err
	}
	if len(p.Sealed) == 0 {
		return invalid("the provider %s has no key", p.ID)
	}
	calls, cost, err := proxy.CertifyCost(t)
	if err != nil {
		return invalid("%w", err)
	}
	if cost > most {
		return fmt.Errorf("%w: up to %d micro-euros", ErrDearer, cost)
	}
	last, err := a.Catalog.Certification(ctx, name)
	if err != nil && !errors.Is(err, catalog.ErrNotFound) {
		return err
	}
	began := time.Now()
	now, err := a.Ledger.Clock()
	if err != nil {
		return err
	}
	if last.StateAt(now) == catalog.CertificationRuns {
		return ErrCertifying
	}
	// Its record is about to be another one's.
	if err := a.keepTrial(ctx, last); err != nil {
		return err
	}
	c := catalog.Certification{
		Model: name, Rev: last.Rev, Token: newID(), Digest: t.Digest(p.BaseURL), Provider: p.ID, State: catalog.CertificationRuns,
		Lease: until(now), Calls: calls, Most: most, Started: now.UTC().Truncate(time.Millisecond), By: by,
	}
	// An answer nobody understood leaves a record that no server runs, until its
	// lease is over.
	if err := a.Catalog.PutCertification(ctx, c); errors.Is(err, catalog.ErrConflict) {
		return ErrCertifying
	} else if err != nil {
		return err
	}
	a.trials.Go(func() { a.certify(c, began, p, t) })
	return nil
}

func until(now time.Time) time.Time { return now.Add(certifyLease).UTC().Truncate(time.Millisecond) }

// progress is how far a certification is, told by it and read by its beats.
type progress struct {
	mu    sync.Mutex
	calls int
	spent ledger.Micros
}

func (p *progress) say(calls int, spent ledger.Micros) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls, p.spent = calls, spent
}

func (p *progress) into(c *catalog.Certification) {
	p.mu.Lock()
	defer p.mu.Unlock()
	c.Done, c.Spent = p.calls, p.spent
}

// certify runs c to its end, or until this server leaves or loses its lease, taken
// at began.
func (a *Admin) certify(c catalog.Certification, began time.Time, p catalog.Provider, t catalog.Target) {
	life := a.alive()
	ctx, cancel := context.WithTimeoutCause(life, certifyWithin, errTooLong)
	defer cancel()
	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	var at progress
	var beats sync.WaitGroup
	beats.Go(func() {
		if err := a.hold(ctx, c, began, &at); err != nil {
			stop(err)
		}
	})
	_, err := proxy.Certify(ctx, a.Transport, a.Sealer, p, t, func(calls int, spent ledger.Micros) error {
		at.say(calls, spent)
		if spent > c.Most {
			return errOverrun
		}
		return context.Cause(ctx)
	})
	stop(nil)
	beats.Wait() // the record is this one's alone from here on, if it still is

	ctx, cancel = context.WithTimeout(context.WithoutCancel(life), rememberWithin)
	defer cancel()
	state := catalog.CertificationPassed
	over := errors.Is(err, proxy.ErrOverBound)
	if err == nil {
		err = a.prove(ctx, c, func(t *catalog.Target, at time.Time) bool {
			if t.Certified == c.Digest && t.CertifiedAt.Equal(at) {
				return false // a write whose answer was lost
			}
			t.Certified, t.CertifiedAt = c.Digest, at
			return true
		})
	}
	if err != nil {
		state = catalog.CertificationFailed
		if life.Err() != nil {
			state = catalog.CertificationInterrupted
			if over {
				err = fmt.Errorf("%w: %w", errLeft, err)
			} else {
				err = errLeft
			}
		}
	}
	if over {
		err = a.disprove(ctx, c, t.CertifiedAt, err)
	}
	if werr := a.record(ctx, c, func(c *catalog.Certification, now time.Time) {
		at.into(c)
		c.State, c.Ended = state, now.UTC().Truncate(time.Millisecond)
		if err != nil {
			c.Why = textclip.Clip(err.Error(), whyMost, "…")
		}
	}); werr != nil && !errors.Is(werr, errLost) {
		a.Log.Error("LLM gateway: the certification of %s ended as %s, and its record does not say so: %v", c.Model, state, werr)
	}
}

// hold says again and again that c runs. It returns errLost once another server
// may have taken it, before one can.
func (a *Admin) hold(ctx context.Context, c catalog.Certification, held time.Time, at *progress) error {
	tick := time.NewTicker(certifyBeat)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
		}
		began := time.Now()
		err := a.record(ctx, c, func(c *catalog.Certification, now time.Time) {
			at.into(c)
			c.Lease = until(now)
		})
		switch {
		case err == nil:
			held = began
		case errors.Is(err, errLost), time.Since(held) >= certifyLease-certifyBeat:
			return errLost
		}
	}
}

// record changes the record of c, as long as it is this run's: errLost otherwise.
func (a *Admin) record(ctx context.Context, c catalog.Certification, change func(c *catalog.Certification, now time.Time)) error {
	last, err := a.Catalog.Certification(ctx, c.Model)
	if err != nil {
		return err
	}
	if last.Token != c.Token {
		return errLost
	}
	now, err := a.Ledger.Clock()
	if err != nil {
		return err
	}
	change(&last, now)
	if err := a.Catalog.PutCertification(ctx, last); !errors.Is(err, catalog.ErrConflict) {
		return err
	}
	return errLost
}

// disprove takes from the model of c what an earlier certification had proved, at
// proved, since this one measured a call that passed the bound. The gateway would
// otherwise learn it from a client's call. What passed since, on a server that took
// c, is newer than this one's word. It returns why, and what became of the model.
func (a *Admin) disprove(ctx context.Context, c catalog.Certification, proved time.Time, why error) error {
	a.Log.Error("LLM gateway: the certification of %s measured more than its bound: %v", c.Model, why)
	switch err := a.prove(ctx, c, func(t *catalog.Target, _ time.Time) bool {
		if t.Certified != c.Digest || !t.CertifiedAt.Equal(proved) {
			return false
		}
		t.Certified = "" // CertifiedAt says that the name served
		return true
	}); {
	case errors.Is(err, errReplaced): // it says nothing of the target there is now
		return why
	case err != nil:
		return fmt.Errorf("%w: %w", errMayServe, why)
	}
	return fmt.Errorf("%w: %w", errDisproved, why)
}

// prove writes on the model of c what c proved: change does it, now, and says
// whether there was something to write. The model must still have the target of c. A
// price that changed meanwhile takes nothing from the proof, nor does another server
// that took c. Why the database failed goes to the log alone.
func (a *Admin) prove(ctx context.Context, c catalog.Certification, change func(t *catalog.Target, now time.Time) bool) error {
	at := a.mark("").At
	var last error
	for try := 0; try < 5 && ctx.Err() == nil; try++ {
		m, err := a.Catalog.Model(ctx, c.Model)
		if err != nil {
			last = err
			continue
		}
		t := &m.Targets[0]
		p, err := a.Catalog.Provider(ctx, t.Provider)
		if err != nil {
			last = err
			continue
		}
		if t.Digest(p.BaseURL) != c.Digest {
			return errReplaced
		}
		if !change(t, at) {
			return nil
		}
		if last = a.Catalog.PutModel(ctx, m); last == nil {
			return nil
		}
	}
	a.Log.Error("LLM gateway: what the certification of %s proved could not be written: %v", c.Model, last)
	return errUnkept
}

func (a *Admin) alive() context.Context {
	if a.life == nil {
		return context.Background()
	}
	return a.life
}
