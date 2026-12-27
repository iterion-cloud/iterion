package main

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/iterion-cloud/iterion/pkg/audit"
	iterauth "github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/idpbind"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
	iterconfig "github.com/iterion-cloud/iterion/pkg/config"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/server"
)

// trustAuditSink writes a provider trust observation's audit row to store,
// detached and bounded: an audit-store blip never fails or slows the
// discovery it reports.
func trustAuditSink(store audit.Store, logger *iterlog.Logger) func(audit.Event) {
	return func(e audit.Event) {
		if store == nil {
			return
		}
		e.ID, e.CreatedAt = uuid.NewString(), time.Now().UTC()
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := store.Insert(ctx, e); err != nil && logger != nil {
				logger.Warn("audit: could not record %s: %v", e.Action, err)
			}
		}()
	}
}

// trustObserverFailures logs a deployment connector's trust observer
// failure and counts it on iterion_idp_trust_observation_failures_total.
func trustObserverFailures(failures *prometheus.CounterVec, logger *iterlog.Logger) func(server.TrustObserverStep, error) {
	return func(step server.TrustObserverStep, err error) {
		if logger != nil {
			logger.Warn("idp trust: %s failed: %v", step, err)
		}
		if failures != nil {
			failures.WithLabelValues(string(step)).Inc()
		}
	}
}

// bootIdPTrust compares each deployment connector with its trust record
// (ADR-191 D10), in the background: it inserts the records of the
// compiled deployment slugs off, and compares the configured generic
// connector's Config with its record's. Each comparison retries until it
// lands or ctx ends; its failed attempts are logged and counted on
// iterion_auth_trust_void_write_failures_total, its writes audited.
func bootIdPTrust(ctx context.Context, cfg iterconfig.Config, svc *iterauth.Service, sink func(audit.Event), failures *prometheus.CounterVec, logger *iterlog.Logger) {
	if !svc.RecordsEnabled() {
		return
	}
	for _, slug := range oidc.DeploymentSlugs() {
		key := mfa.DeploymentKey(slug)
		var live idpbind.Binding
		if slug == "sso" && cfg.Auth.OIDC.Generic.Enabled {
			b, err := oidc.ConfigBinding(cfg.Auth.OIDC.Generic.IssuerURL, cfg.Auth.OIDC.Generic.ClientID)
			if err != nil {
				logger.Warn("idp trust: the generic connector has no binding, its trust record is not compared: %v", err)
			} else {
				live = b
			}
		}
		go func() {
			got, err := svc.BootBinding(ctx, key, live, func(step iterauth.BootFailure, err error) {
				logger.Warn("idp trust: boot comparison of %s failed at %s, retrying: %v", key, step, err)
				if failures != nil {
					failures.WithLabelValues(string(step)).Inc()
				}
			})
			if err != nil {
				logger.Warn("idp trust: %v", err)
				return
			}
			if got.Written() {
				logger.Warn("idp trust: the boot comparison of %s wrote %s (%s)", key, server.TrustAuditEvent(key, "", got).Action, got.Outcome.Cause)
				sink(server.TrustAuditEvent(key, "", got))
			}
		}()
	}
}
