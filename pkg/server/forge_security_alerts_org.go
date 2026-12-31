package server

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/iterion-cloud/iterion/pkg/forge"
	forgegithub "github.com/iterion-cloud/iterion/pkg/forge/github"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// An organization's Dependabot alerts through the deterministic publish
// surface. A bot that declares the security_alerts_org scope carries the
// org alert-read capability on its repo-bound schedule's grant and reads
// POST /api/v1/forge/security-alerts with kind "org_alerts" and the org.
// The server reads through the team's GitHub App connection installed on
// that organization with security read enabled, on the grant connection's
// forge, with an installation token it mints for that one call
// (forgeSecurityTokenMinter: vulnerability_alerts and metadata, read). The
// token stays on the server: the answer carries the alerts, never it. This
// is what replaces a dependabot_tokens map mounted in the run.

// alertsRefusedOrgNotEnabled is an organization no security-read connection
// of the team serves on the grant's forge.
const alertsRefusedOrgNotEnabled = "security_alerts_org_not_enabled"

// alertsRefusedOrgAmbiguous is an organization two security-read
// connections of the team claim on the grant's forge.
const alertsRefusedOrgAmbiguous = "security_alerts_org_ambiguous"

// orgSecurityReadConnection finds the connection that reads org's alerts
// for call's grant: of the grant's team, a GitHub App connection, active,
// with security read enabled, installed on org, on the grant connection's
// forge. None, or more than one, is a typed refusal.
func (s *Server) orgSecurityReadConnection(ctx context.Context, call securityAlertsCall, org string) (forge.Connection, *securityAlertsRefusal) {
	conns, err := s.forgeConnections.ListByTenant(store.WithTenant(ctx, call.grant.TeamID), call.grant.TeamID)
	if err != nil {
		return forge.Connection{}, &securityAlertsRefusal{status: http.StatusServiceUnavailable, code: alertsUnavailable,
			reason: fmt.Sprintf("the forge connections of team %s could not be read: %v", call.grant.TeamID, err)}
	}
	base := strings.TrimRight(call.conn.BaseURL(), "/")
	var ids []string
	var found forge.Connection
	for _, c := range conns {
		if c.Provider != forge.ProviderGitHub || c.Kind != forge.KindGitHubApp || c.Status != forge.StatusActive || !c.SecurityReadEnabled {
			continue
		}
		if !strings.EqualFold(strings.TrimSpace(c.InstallationAccount), org) || !strings.EqualFold(strings.TrimRight(c.BaseURL(), "/"), base) {
			continue
		}
		ids = append(ids, c.ID)
		found = c
	}
	switch len(ids) {
	case 0:
		return forge.Connection{}, &securityAlertsRefusal{status: http.StatusForbidden, code: alertsRefusedOrgNotEnabled,
			reason: fmt.Sprintf("no active GitHub App connection of team %s on %s is installed on organization %q with security read enabled — enable security read on the App connection installed there", call.grant.TeamID, base, org)}
	case 1:
		return found, nil
	default:
		slices.Sort(ids)
		return forge.Connection{}, &securityAlertsRefusal{status: http.StatusConflict, code: alertsRefusedOrgAmbiguous,
			reason: fmt.Sprintf("connections %v of team %s all read organization %q's alerts — disable security read on all but one", ids, call.grant.TeamID, org)}
	}
}

// readOrgSecurityAlerts serves kind "org_alerts" for an authorized call:
// the organization's Dependabot alerts, read with a token minted for this
// call from the connection orgSecurityReadConnection finds. The read is
// audited against the grant's team.
func (s *Server) readOrgSecurityAlerts(ctx context.Context, call securityAlertsCall, req securityAlertsRequest) (int, securityAlertsResponse) {
	out := securityAlertsResponse{Repo: call.grant.Repo, Kind: req.Kind, Source: string(forge.AlertSourceDependabot), Org: req.Org}
	status := http.StatusOK
	conn, ref := s.orgSecurityReadConnection(ctx, call, req.Org)
	if ref != nil {
		status, out.Code, out.Reason = ref.status, ref.code, ref.reason
	} else if tok, _, err := s.forgeSecurityTokenMinter(ctx, conn); err != nil {
		status, out.Code, out.Reason = securityAlertsMintFailure(err)
	} else {
		cred := forgeCredentialForConnection(conn, tok, s.outboundStrict())
		client := &forgegithub.AdminClient{
			HTTP:    forge.InstallationClient(s.forgeEgressClient(cred), conn.InstallationID),
			APIBase: forgegithub.APIBaseFor(conn.BaseURL()),
			Token:   cred.token,
		}
		q := forge.AlertQuery{Source: forge.AlertSourceDependabot, States: req.States, MaxPages: req.MaxPages}
		if req.UpdatedSince != nil {
			q.UpdatedSince = *req.UpdatedSince
		}
		alerts, err := client.ListOrgDependabotAlerts(ctx, req.Org, q)
		if err != nil {
			status, out.Code, out.Reason = securityAlertsReadFailure(err)
		} else {
			if alerts == nil {
				alerts = []forge.SecurityAlert{}
			}
			out.Alerts, out.Count, out.ReadAt = &alerts, intPtr(len(alerts)), time.Now().UTC()
		}
	}
	count := 0
	if out.Count != nil {
		count = *out.Count
	}
	s.auditSystem(call.grant.TeamID, auditActorSecurityAlerts, auditActionSecurityAlertsRead, "run", call.run.ID, map[string]any{
		"repo": call.grant.Repo, "org": req.Org, "kind": req.Kind, "source": out.Source, "count": count, "code": out.Code, "bot": call.grant.Bot,
	})
	if out.Code != "" {
		s.logWarn("forge security alerts: run %s: organization %s read failed (%s): %s", call.run.ID, req.Org, out.Code, out.Reason)
	}
	return status, out
}
