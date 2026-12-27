package main

import (
	"context"

	"github.com/prometheus/client_golang/prometheus"

	iterauth "github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/idpbind"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
	iterconfig "github.com/iterion-cloud/iterion/pkg/config"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/server"
)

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
// iterion_auth_trust_void_write_failures_total, and its writes are audited
// in their transactions (SetTrustAudit) and logged.
func bootIdPTrust(ctx context.Context, cfg iterconfig.Config, svc *iterauth.Service, failures *prometheus.CounterVec, logger *iterlog.Logger) {
	if !svc.RecordsEnabled() {
		return
	}
	bindings := deploymentTrustBindings(cfg, logger)
	// The evaluation reads the same configured bindings (liveConfig) as
	// the boot comparison.
	svc.SetDeploymentBindings(bindings)
	for _, slug := range oidc.DeploymentSlugs() {
		key := mfa.DeploymentKey(slug)
		live := bindings[slug]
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
				logger.Warn("idp trust: the boot comparison of %s wrote %s (%s)", key, server.TrustAuditEvent(key, got).Action, got.Outcome.Cause)
			}
		}()
	}
}

// deploymentTrustBindings is the configured binding of each deployment
// connector this server's registry holds, by slug: the generic connector's
// when it is enabled and a binding is built on its configuration. Google's
// and GitHub's connectors are never trusted (decision 2), so they bind
// nothing.
func deploymentTrustBindings(cfg iterconfig.Config, logger *iterlog.Logger) map[string]idpbind.Binding {
	bindings := map[string]idpbind.Binding{}
	if cfg.Auth.OIDC.Generic.Enabled {
		b, err := oidc.ConfigBinding(cfg.Auth.OIDC.Generic.IssuerURL, cfg.Auth.OIDC.Generic.ClientID)
		if err != nil {
			logger.Warn("idp trust: the generic connector has no binding, its trust record is not compared: %v", err)
		} else {
			bindings["sso"] = b
		}
	}
	return bindings
}
