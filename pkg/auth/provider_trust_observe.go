package auth

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sync/atomic"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/idpbind"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
	"github.com/iterion-cloud/iterion/pkg/auth/orgsso"
	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
)

// trustGenerationRead bounds TrustFence's majority read. A callback's
// request carries no deadline and the Mongo client sets no timeout, and a
// primary elected without its majority may never answer a majority read.
var trustGenerationRead = 2 * time.Second

// errNoTrustRecords refuses a trust read or write of a service whose
// records are disabled: its connectors observe nothing.
var errNoTrustRecords = errors.New("auth: provider trust records are disabled")

// trustRecords is the provider trust store of a service whose records are
// enabled. Records enabled without a trust store is a wiring error, never
// an absent record.
func (s *Service) trustRecords() (mfa.TrustStore, error) {
	if !s.RecordsEnabled() {
		return nil, errNoTrustRecords
	}
	b := s.records.backfill
	b.configure()
	var trust mfa.TrustStore
	if b.Evidence != nil {
		trust = b.Evidence.Trust()
	}
	if trust == nil || reflect.ValueOf(trust).Kind() == reflect.Pointer && reflect.ValueOf(trust).IsNil() {
		return nil, errors.New("auth: records are enabled without a provider trust store")
	}
	return trust, nil
}

// TrustFence reads the generation of key's trust record a connector fences
// a discovery or an exchange with: what a majority holds, read outside any
// transaction within trustGenerationRead. An absent record is {key, 0, 0}.
// A read that fails or does not answer in time is an error, never a weaker
// read in its place.
//
// The read's context carries no deadline: under a deadline the Mongo
// driver retries a retryable read without limit, and a majority read the
// primary cannot answer yet would be re-sent in a tight loop for the whole
// bound by every sign-in. A timer cancels the read instead, and the
// timer's own flag says the bound expired. The caller's cancellation still
// ends it.
func (s *Service) TrustFence(ctx context.Context, key mfa.ProviderKey) (oidc.Fence, error) {
	trust, err := s.trustRecords()
	if err != nil {
		return oidc.Fence{}, err
	}
	read, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	defer context.AfterFunc(ctx, cancel)()
	var expired atomic.Bool
	timer := time.AfterFunc(trustGenerationRead, func() {
		expired.Store(true)
		cancel()
	})
	defer timer.Stop()
	revision, epoch, err := trust.Generation(read, key)
	switch {
	case err != nil && expired.Load() && ctx.Err() == nil:
		return oidc.Fence{}, fmt.Errorf("auth: what a majority holds of %s's trust generation did not answer within %s: %w (%v)", key, trustGenerationRead, context.DeadlineExceeded, err)
	case err != nil:
		return oidc.Fence{}, fmt.Errorf("auth: read the trust generation of %s: %w", key, err)
	}
	return oidc.Fence{Key: string(key), Revision: revision, Epoch: epoch}, nil
}

// ErrObservationStale says an observation was not compared with the
// record as it stands: the record moved since the connector's fence, or the
// org row since the connector was built. Nothing is written; the
// connector's next use discovers again under a fresh fence.
var ErrObservationStale = errors.New("auth: the observation is stale: the trust record or the provider row moved since it was fenced")

// TrustAudit records an observation's write in the audit log, inside the
// transaction that commits the write: the write and its row share one
// outcome, an uncertain commit included, and a refused row refuses the
// write, which the next observation makes again.
type TrustAudit func(tx context.Context, key mfa.ProviderKey, got TrustObservation) error

// SetTrustAudit sets where the observers' writes are audited, before any
// connector or the boot observes. Until it is set, an observation that
// would write is refused: no void goes unaudited because a process forgot
// its wiring. NoTrustAudit is the explicit choice of a process without an
// audit store.
func (s *Service) SetTrustAudit(audit TrustAudit) { s.trustAudit.Store(&audit) }

// NoTrustAudit audits nothing: the explicit choice of a process without an
// audit store.
var NoTrustAudit TrustAudit = func(context.Context, mfa.ProviderKey, TrustObservation) error { return nil }

// errNoTrustAudit refuses an observer's write on a service whose audit was
// never chosen.
var errNoTrustAudit = errors.New("auth: no trust audit is set (SetTrustAudit): an observer's write is refused rather than left unaudited")

func (s *Service) trustAuditor() TrustAudit {
	if a := s.trustAudit.Load(); a != nil {
		return *a
	}
	return nil
}

// TrustObservation is what an observation wrote on a provider's trust
// record: the outcome, and the record before and after. The zero value
// wrote nothing.
type TrustObservation struct {
	Outcome       mfa.BindingOutcome
	Before, After mfa.ProviderTrust
	// ByWriter holds on a void an account act committed in its transaction
	// (ensureTrustCurrent), rather than an observer.
	ByWriter bool
}

// Written reports whether the observation wrote the record.
func (o TrustObservation) Written() bool { return o.Outcome.Kind != mfa.OutcomeUnchanged }

// ObserveDiscovery compares one discovery of key's provider with its trust
// record and commits what the observers' decision writes: the void of a
// flag that stood on another binding, or the rebind of a record that did
// not stand, audited in the same transaction (SetTrustAudit). f is the
// fence the connector read before the fetch; a record that moved since
// writes nothing and answers ErrObservationStale, the next observation
// deciding.
func (s *Service) ObserveDiscovery(ctx context.Context, key mfa.ProviderKey, f oidc.Fence, o oidc.Observation) (TrustObservation, error) {
	if f.Key == "" {
		// Fenced while the provider had no trust key, its team having no org.
		return TrustObservation{}, ErrObservationStale
	}
	if f.Key != string(key) {
		return TrustObservation{}, fmt.Errorf("auth: an observation of %s fenced by %q", key, f.Key)
	}
	if !o.Binding.Config().Bound() || !o.Binding.JWKSObserved {
		return TrustObservation{}, fmt.Errorf("auth: an observation of %s names no configured binding or no observed JWKS location", key)
	}
	return s.observeRecord(ctx, key, f, mfa.Live{Binding: o.Binding, Full: true, Row: mfa.RowPresent})
}

// BootFailure names the step of a boot comparison that failed, the outcome
// label of iterion_auth_trust_void_write_failures_total.
type BootFailure string

const (
	BootEnsureOff BootFailure = "ensure_off"
	BootFence     BootFailure = "fence"
	BootObserve   BootFailure = "observe"
)

// bootBindingBackoff is the wait before a boot comparison's next attempt.
var bootBindingBackoff = func(attempt int) time.Duration {
	return min(time.Second<<min(attempt, 6), time.Minute)
}

// BootBinding compares a deployment connector's configured binding with
// its trust record at boot (D10): it inserts the record off when absent,
// then observes the Config through observeRecord, so a configuration moved
// since the record was written voids a flag that stood on the old one, or
// rebinds a record on which settings stand. The JWKS is compared at the
// first discovery. An unbound live, a connector the deployment does not
// configure or one with no binding (Google, GitHub), only inserts the
// record.
//
// No later read redoes an off record's invalidation, so a store or read
// failure is reported to failed and retried with backoff until it succeeds
// or ctx ends; only then is an error returned. A record moved between the
// fence and the write is a lost compare-and-set, final: what moved it
// decided under the current configuration.
func (s *Service) BootBinding(ctx context.Context, key mfa.ProviderKey, live idpbind.Binding, failed func(BootFailure, error)) (TrustObservation, error) {
	if _, _, deployment, ok := key.Parse(); !ok || !deployment {
		return TrustObservation{}, fmt.Errorf("auth: %q is no deployment provider key", key)
	}
	for attempt := 0; ; attempt++ {
		got, step, err := s.bootBindingOnce(ctx, key, live)
		if err == nil {
			return got, nil
		}
		if failed != nil {
			failed(step, err)
		}
		wait := time.NewTimer(bootBindingBackoff(attempt))
		select {
		case <-ctx.Done():
			wait.Stop()
			return TrustObservation{}, fmt.Errorf("auth: boot comparison of %s stopped: %w (last failure at %s: %v)", key, ctx.Err(), step, err)
		case <-wait.C:
		}
	}
}

// EnsureTrustRecord inserts key's record off and unbound when absent, in
// its own act transaction: the boot's insertion of the deployment records.
// A record already there opens no transaction, so a pod start on a set
// without a majority waits on nothing.
func (s *Service) EnsureTrustRecord(ctx context.Context, key mfa.ProviderKey) error {
	trust, err := s.trustRecords()
	if err != nil {
		return err
	}
	rec, err := trust.Get(ctx, key)
	if err != nil {
		return fmt.Errorf("auth: read the trust record of %s: %w", key, err)
	}
	if rec.Exists() {
		return nil
	}
	a := s.records.acts
	return credentialtx.Retry(ctx, a.timeout, func(attempt context.Context) error {
		return a.runner.Run(attempt, func(tx context.Context) error {
			_, err := trust.EnsureOff(tx, key, s.now().UTC())
			return err
		})
	})
}

func (s *Service) bootBindingOnce(ctx context.Context, key mfa.ProviderKey, live idpbind.Binding) (TrustObservation, BootFailure, error) {
	if err := s.EnsureTrustRecord(ctx, key); err != nil {
		return TrustObservation{}, BootEnsureOff, fmt.Errorf("auth: insert the trust record of %s: %w", key, err)
	}
	if !live.Bound() {
		return TrustObservation{}, "", nil
	}
	f, err := s.TrustFence(ctx, key)
	if err != nil {
		return TrustObservation{}, BootFence, err
	}
	got, err := s.observeRecord(ctx, key, f, mfa.Live{Binding: live.Config(), Row: mfa.RowPresent})
	switch {
	case errors.Is(err, ErrObservationStale):
		return TrustObservation{}, "", nil
	case err != nil:
		return TrustObservation{}, BootObserve, err
	}
	return got, "", nil
}

// errObservationDecidesNothing aborts an observation's transaction whose
// reads decide no write, instead of committing it at majority.
var errObservationDecidesNothing = errors.New("auth: the observation writes nothing")

// observeVerdict is what an observation's reads decide.
type observeVerdict uint8

const (
	// observeNothing: no record, or a current observation that changes
	// nothing.
	observeNothing observeVerdict = iota
	// observeStale: the record moved since the fence, or the org row since
	// the connector was built.
	observeStale
	observeWrites
)

// observeRecord applies the observers' binding decision to key's record
// through MaterializeBinding, fenced by f.Revision, and audits the write in
// its transaction. It opens a transaction only on a difference: a
// pre-check outside any transaction reads what the transaction reads and
// opens nothing when the observation is stale or changes nothing. The
// transaction re-reads and aborts read-only when its reads decide nothing.
// A stale observation, or a compare-and-set lost to a writer, writes
// nothing and answers ErrObservationStale.
//
// No writer stores a provider reopen, so the pre-check and the transaction
// both observe with reopened false: the pre-check opens a transaction
// exactly when the transaction can write.
func (s *Service) observeRecord(ctx context.Context, key mfa.ProviderKey, f oidc.Fence, live mfa.Live) (TrustObservation, error) {
	if credentialtx.InTransaction(ctx) {
		return TrustObservation{}, fmt.Errorf("auth: an observation of %s opens its own transaction", key)
	}
	trust, err := s.trustRecords()
	if err != nil {
		return TrustObservation{}, err
	}
	_, slug, deployment, ok := key.Parse()
	if !ok {
		return TrustObservation{}, fmt.Errorf("auth: %q is no provider trust key", key)
	}
	// reopened is what the last decision read of the platform policy, on the
	// record it read: whether a reopened class stands on its binding.
	var reopened bool
	decide := func(read context.Context) (mfa.ProviderTrust, observeVerdict, error) {
		reopened = false
		rec, err := trust.Get(read, key)
		if err != nil {
			return mfa.ProviderTrust{}, observeNothing, fmt.Errorf("auth: read the trust record of %s: %w", key, err)
		}
		if rec.Exists() && mfa.ObserveOutcome(rec, live, false) != mfa.ObserveOutcome(rec, live, true) {
			// Only then does the answer decide anything.
			if reopened, err = s.reopenBinds(read, rec); err != nil {
				return mfa.ProviderTrust{}, observeNothing, err
			}
		}
		switch {
		case !rec.Exists():
			return rec, observeNothing, nil
		case mfa.ObserveOutcome(rec, live, reopened).Kind == mfa.OutcomeUnchanged:
			// Compared with the record as it stands and equal: nothing to
			// write needs no fence, even one a lagging majority trails.
			return rec, observeNothing, nil
		case rec.Revision != f.Revision:
			return rec, observeStale, nil
		}
		if !deployment {
			current, err := s.orgObservationCurrent(read, slug, live)
			if err != nil {
				return rec, observeNothing, err
			}
			if !current {
				return rec, observeStale, nil
			}
		}
		return rec, observeWrites, nil
	}
	_, verdict, err := decide(ctx)
	switch {
	case err != nil:
		return TrustObservation{}, err
	case verdict == observeStale:
		return TrustObservation{}, ErrObservationStale
	case verdict == observeNothing:
		return TrustObservation{}, nil
	}
	audit := s.trustAuditor()
	if audit == nil {
		return TrustObservation{}, errNoTrustAudit
	}
	var result TrustObservation
	stale := false
	a := s.records.acts
	err = credentialtx.Retry(ctx, a.timeout, func(attempt context.Context) error {
		result, stale = TrustObservation{}, false
		return a.runner.Run(attempt, func(tx context.Context) error {
			before, verdict, err := decide(tx)
			if err != nil {
				return err
			}
			if verdict != observeWrites {
				stale = verdict == observeStale
				return errObservationDecidesNothing
			}
			now, err := s.sessions.Now(tx)
			if err != nil {
				return err
			}
			after, out, err := trust.MaterializeBinding(tx, key, f.Revision, live, "", reopened, now)
			switch {
			case errors.Is(err, mfa.ErrTrustMoved):
				stale = true
				return errObservationDecidesNothing
			case err != nil:
				return err
			case out.Kind == mfa.OutcomeUnchanged:
				return errObservationDecidesNothing
			}
			result = TrustObservation{Outcome: out, Before: before, After: after}
			if err := audit(tx, key, result); err != nil {
				return fmt.Errorf("auth: audit the trust write of %s: %w", key, err)
			}
			return nil
		})
	})
	switch {
	case errors.Is(err, errObservationDecidesNothing) && stale:
		return TrustObservation{}, ErrObservationStale
	case errors.Is(err, errObservationDecidesNothing):
		return TrustObservation{}, nil
	case err != nil:
		return TrustObservation{}, fmt.Errorf("auth: observe the trust record of %s: %w", key, err)
	}
	return result, nil
}

// orgObservationCurrent reports whether an observation of the org provider
// slug names the Config of the provider's row as read now. A connector
// built before an edit of the row observes the old Config, which says
// nothing of the row as it stands: it writes nothing. An absent row, a row
// of another kind and a row no binding is built on (no connector observes
// one) are never current.
func (s *Service) orgObservationCurrent(ctx context.Context, slug string, live mfa.Live) (bool, error) {
	id, ok := orgsso.ParseOIDCSlug(slug)
	if !ok {
		return false, fmt.Errorf("auth: %q is no org provider slug", slug)
	}
	if s.orgSSO == nil {
		return false, fmt.Errorf("auth: no org SSO store to read provider %s", id)
	}
	row, err := s.orgSSO.Get(ctx, id)
	if errors.Is(err, orgsso.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("auth: read SSO provider %s: %w", id, err)
	}
	if row.Kind != orgsso.KindOIDC {
		return false, nil
	}
	b, err := oidc.ConfigBinding(row.IssuerURL, row.ClientID)
	if err != nil {
		return false, nil
	}
	return b.Config() == live.Binding.Config(), nil
}
