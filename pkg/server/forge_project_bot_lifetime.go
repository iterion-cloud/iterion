package server

import (
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/iterion-cloud/iterion/pkg/forge"
)

// projectBotLifetimeEnv is the operator's lever over the lifetime bound of a
// minted GitLab project bot token, in whole days.
const projectBotLifetimeEnv = "ITERION_FORGE_PROJECT_BOT_LIFETIME_DAYS"

// projectBotLifetimeFromEnv reads projectBotLifetimeEnv: zero (the
// forge.ProjectBotLifetime default) when unset; a value that is not a
// positive whole number of days keeps the default and warns naming the
// variable — an operator's explicit choice is never dropped in silence. The
// orchestrator clamps the value to what GitLab accepts.
func projectBotLifetimeFromEnv(getenv func(string) string, warnf func(format string, args ...any)) time.Duration {
	raw := strings.TrimSpace(getenv(projectBotLifetimeEnv))
	if raw == "" {
		return 0
	}
	days, err := strconv.Atoi(raw)
	if err != nil || days <= 0 {
		if warnf != nil {
			warnf("forge: %s=%q is not a positive number of days — keeping the default project bot lifetime %s", projectBotLifetimeEnv, raw, forge.ProjectBotLifetime)
		}
		return 0
	}
	if warnf != nil && time.Duration(days)*24*time.Hour > forge.ProjectBotLifetime {
		warnf("forge: %s=%d widens the GitLab project bot token lifetime past the %s default — a leaked project bot token stays valid that long", projectBotLifetimeEnv, days, forge.ProjectBotLifetime)
	}
	return time.Duration(days) * 24 * time.Hour
}

// warnOverPrivilegedProjectBotsOnce names, in a WARN each, every minted
// project bot holding a wider role than its repository's bots call for
// (forge.OverPrivilegedProjectBots), with the step that narrows it. It runs
// on this replica's first forge sweep and again after a check that could
// not complete: a rotation keeps a bot's role, so the operator's re-mint is
// the one fix, and the warning stands until this process restarts.
func (s *Server) warnOverPrivilegedProjectBotsOnce(ctx context.Context) {
	if s.forgeOrchestrator == nil || s.projectBotRolesChecked.Load() {
		return
	}
	drifts, err := s.forgeOrchestrator.OverPrivilegedProjectBots(ctx)
	for _, d := range drifts {
		s.logWarn("forge: the project bot @%s of %s (tenant %s, connection %s, integration %s) holds GitLab access level %d, its bots call for %d — disable and re-enable the repository's bots to mint it at the narrower role (docs/forge-integrations.md)",
			d.Login, d.Repo, d.TenantID, d.ConnectionID, d.IntegrationID, d.Held, d.Want)
	}
	if err != nil {
		s.logWarn("forge: checking the roles of the minted project bots: %v", err)
		return
	}
	s.projectBotRolesChecked.Store(true)
}
