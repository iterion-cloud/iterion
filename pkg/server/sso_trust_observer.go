package server

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/iterion-cloud/iterion/pkg/audit"
	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
	"github.com/iterion-cloud/iterion/pkg/auth/orgsso"
	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
)

// trustAuditActor names the provider trust observers in the audit log.
const trustAuditActor = "idp-trust"

// TrustObserverStep names what failed in a trust observer: the fence read
// before a discovery or the observation after it.
type TrustObserverStep string

const (
	TrustObserverFence   TrustObserverStep = "fence"
	TrustObserverObserve TrustObserverStep = "observe"
)

// ssoTrustObserver is an OIDC connector's DiscoveryObserver: it reads the
// provider's trust fence before each discovery the connector makes and
// hands the observation to the auth service after, which audits each write
// in its transaction (TrustAuditWriter); it reports each failure. A failed
// or stale fence or observation is never acknowledged: the connector
// refetches at its next use.
type ssoTrustObserver struct {
	svc  *auth.Service
	slug string
	// resolve names the provider's trust key, "" while it has no trust
	// record; a key is kept once named.
	resolve func(context.Context) (mfa.ProviderKey, error)
	failed  func(TrustObserverStep, error)
	// wrote, when set, also receives each write.
	wrote func(auth.TrustObservation)

	mu       sync.Mutex
	resolved bool
	key      mfa.ProviderKey
}

// DeploymentTrustObserver observes the discoveries of the deployment
// connector slug for svc; failed receives its failures. A service whose
// records are disabled observes nothing.
func DeploymentTrustObserver(svc *auth.Service, slug string, failed func(TrustObserverStep, error)) oidc.DiscoveryObserver {
	if !svc.RecordsEnabled() {
		return oidc.NoDiscoveryObserver
	}
	key := mfa.DeploymentKey(slug)
	return &ssoTrustObserver{svc: svc, slug: slug, failed: failed, resolve: func(context.Context) (mfa.ProviderKey, error) {
		return key, nil
	}}
}

// TrustAuditWriter audits a trust observer's write into store
// (auth.SetTrustAudit). The Mongo store writes the row inside the write's
// transaction, so the two share one outcome. Any other store takes no part
// in a transaction: its row is written once the transaction committed
// (credentialtx.AfterCommit), never for an aborted or retried attempt, and
// a failure to write it is said to warn.
func TrustAuditWriter(store audit.Store, warn func(format string, args ...any)) auth.TrustAudit {
	if store == nil {
		panic("server: a trust audit writer needs an audit store (auth.NoTrustAudit is the choice of a process without one)")
	}
	return func(tx context.Context, key mfa.ProviderKey, got auth.TrustObservation) error {
		e := TrustAuditEvent(key, got)
		e.ID, e.CreatedAt = uuid.NewString(), time.Now().UTC()
		if _, transactional := store.(*audit.MongoStore); transactional {
			return store.Insert(tx, e)
		}
		credentialtx.AfterCommit(tx, func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := store.Insert(ctx, e); err != nil && warn != nil {
				warn("idp trust: audit %s of %s: %v", e.Action, key, err)
			}
		})
		return nil
	}
}

// orgTrustObserver observes the discoveries of row's connector. The key is
// the row's under the org of its team, read at the first fence. While the
// team has no org, its provider has no trust record (auth.TrustKeys): its
// sign-ins pass, under an empty fence no evidence can match, and no discovery
// is acknowledged: the first one fenced under the org is compared with the
// record, if there is one.
func (s *Server) orgTrustObserver(row orgsso.OrgSSOProvider, wrote func(auth.TrustObservation)) oidc.DiscoveryObserver {
	if !s.authSvc.RecordsEnabled() {
		return oidc.NoDiscoveryObserver
	}
	slug := row.OIDCSlug()
	return &ssoTrustObserver{svc: s.authSvc, slug: slug, failed: s.trustObserverFailed, wrote: wrote,
		resolve: func(ctx context.Context) (mfa.ProviderKey, error) {
			team, err := s.authStore().GetTeam(ctx, row.TenantID)
			if err != nil {
				return "", fmt.Errorf("server: read the team %q of SSO provider %s: %w", row.TenantID, row.ID, err)
			}
			if team.OrgID == "" {
				return "", nil
			}
			return mfa.OrgKey(team.OrgID, slug), nil
		}}
}

// trustObserverFailed logs a trust observer's failure and counts it on
// iterion_idp_trust_observation_failures_total.
func (s *Server) trustObserverFailed(step TrustObserverStep, err error) {
	if s.logger != nil {
		s.logger.Warn("idp trust: %s failed: %v", step, err)
	}
	if s.cfg.Metrics != nil && s.cfg.Metrics.IdPTrustObservationFailuresTotal != nil {
		s.cfg.Metrics.IdPTrustObservationFailuresTotal.WithLabelValues(string(step)).Inc()
	}
}

// errNoTrustRecord leaves unacknowledged a discovery fenced or observed while
// the provider had no trust record to compare with. It is no failure.
var errNoTrustRecord = errors.New("server: the provider has no trust record")

// target is the provider's trust key, "" while it has no trust record.
func (o *ssoTrustObserver) target(ctx context.Context) (mfa.ProviderKey, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if !o.resolved {
		key, err := o.resolve(ctx)
		if err != nil || key == "" {
			return "", err
		}
		o.key, o.resolved = key, true
	}
	return o.key, nil
}

func (o *ssoTrustObserver) fail(step TrustObserverStep, err error) error {
	if o.failed != nil {
		o.failed(step, err)
	}
	return err
}

// Fence reads the provider's trust generation before a discovery or an
// exchange of the connector slug.
func (o *ssoTrustObserver) Fence(ctx context.Context, slug string) (oidc.Fence, error) {
	if slug != o.slug {
		return oidc.Fence{}, o.fail(TrustObserverFence, fmt.Errorf("server: the trust observer of %s was asked to fence %s", o.slug, slug))
	}
	key, err := o.target(ctx)
	if err != nil {
		return oidc.Fence{}, o.fail(TrustObserverFence, err)
	}
	if key == "" {
		return oidc.Fence{}, nil
	}
	f, err := o.svc.TrustFence(ctx, key)
	if err != nil {
		return oidc.Fence{}, o.fail(TrustObserverFence, err)
	}
	return f, nil
}

// Observe hands one discovery's observation to the auth service. A stale
// observation is no failure: it is returned unacknowledged, so the
// connector discovers again under a fresh fence.
func (o *ssoTrustObserver) Observe(ctx context.Context, f oidc.Fence, obs oidc.Observation) error {
	key, err := o.target(ctx)
	if err != nil {
		return o.fail(TrustObserverObserve, err)
	}
	if key == "" || f.Key == "" {
		return errNoTrustRecord
	}
	got, err := o.svc.ObserveDiscovery(ctx, key, f, obs)
	if errors.Is(err, auth.ErrObservationStale) {
		return err
	}
	if err != nil {
		return o.fail(TrustObserverObserve, err)
	}
	if got.Written() && o.wrote != nil {
		o.wrote(got)
	}
	return nil
}

// TrustAuditEvent is the audit row of a trust observation's write: sso.*
// for a deployment provider, platform-scoped; org_sso.* for an org
// provider, visible to the org's admins. Each voiding is audited; one an
// account's act committed says observed_by writer.
func TrustAuditEvent(key mfa.ProviderKey, got auth.TrustObservation) audit.Event {
	action := "trust_rebound"
	if got.Outcome.Kind == mfa.OutcomeVoid {
		action = "trust_voided"
	}
	meta := map[string]any{"cause": string(got.Outcome.Cause), "before": trustAuditState(got.Before), "after": trustAuditState(got.After)}
	if got.ByWriter {
		meta["observed_by"] = "writer"
	}
	orgID, slug, deployment, _ := key.Parse()
	if deployment {
		return audit.Event{Scope: audit.ScopePlatform, ActorID: trustAuditActor, ActorKind: "system", Action: "sso." + action, Target: "sso_provider", TargetID: slug, Meta: meta}
	}
	id, _ := orgsso.ParseOIDCSlug(slug)
	return audit.Event{Scope: audit.ScopeTenant, TenantID: orgID, ActorID: trustAuditActor, ActorKind: "system", Action: "org_sso." + action, Target: "org_sso_provider", TargetID: id, Meta: meta}
}

// trustAuditState is what an audit row says of a trust record: whether its
// flag stood, its epoch and the binding it stood on.
func trustAuditState(r mfa.ProviderTrust) map[string]any {
	return map[string]any{
		"standing":      r.Stood(),
		"epoch":         r.Epoch,
		"issuer":        r.Binding.Issuer,
		"client_id":     r.Binding.ClientID,
		"jwks":          r.Binding.JWKS,
		"jwks_observed": r.Binding.JWKSObserved,
	}
}
