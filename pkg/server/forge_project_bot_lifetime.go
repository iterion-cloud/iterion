package server

import (
	"strconv"
	"strings"
	"time"

	"github.com/SocialGouv/iterion/pkg/forge"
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
