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

	errLost     = errors.New("another server certifies this model, or the database did not answer in time")
	errOverrun  = errors.New("it cost more than what was allowed: the target uses more than its bound")
	errTooLong  = errors.New("it took too long")
	errReplaced = errors.New("the model changed meanwhile: certify it again")
	errUnkept   = errors.New("it passed, and the gateway's database did not say that it keeps it: read the model again")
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
	c := catalog.Certification{
		Model: name, Rev: last.Rev, Token: newID(), Digest: t.Digest(p.BaseURL), State: catalog.CertificationRuns,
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
	got, err := proxy.Certify(ctx, a.Transport, a.Sealer, p, t, func(calls int, spent ledger.Micros) error {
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
	if err == nil {
		err = a.certified(ctx, c, got.Certified)
	}
	if err != nil {
		state = catalog.CertificationFailed
		if life.Err() != nil {
			state, err = catalog.CertificationInterrupted, errors.New("the server that ran it left")
		}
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

// certified writes what c proved, the digest of a target, on its model, which must
// still have that target. A price that changed meanwhile takes nothing from it, nor
// does another server that took c. Why the database failed goes to the log alone.
func (a *Admin) certified(ctx context.Context, c catalog.Certification, digest string) error {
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
		if t.Digest(p.BaseURL) != digest {
			return errReplaced
		}
		if t.Certified == digest && t.CertifiedAt.Equal(at) {
			return nil // a write whose answer was lost
		}
		t.Certified, t.CertifiedAt = digest, at
		if last = a.Catalog.PutModel(ctx, m); last == nil {
			return nil
		}
	}
	a.Log.Error("LLM gateway: %s passed its certification, and that could not be written: %v", c.Model, last)
	return errUnkept
}

func (a *Admin) alive() context.Context {
	if a.life == nil {
		return context.Background()
	}
	return a.life
}
