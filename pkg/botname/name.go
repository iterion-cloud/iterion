// Package botname defines the shared identity normalization used by bot
// discovery, dispatch and persistent name uniqueness, without discovery's
// compiler and provider dependencies.
package botname

import "strings"

// Normalize folds case, surrounding whitespace, underscores and spaces so
// feature_dev, Feature Dev and feature-dev identify the same bot.
func Normalize(name string) string {
	name = strings.ToLower(strings.TrimSpace(name))
	name = strings.ReplaceAll(name, "_", "-")
	return strings.ReplaceAll(name, " ", "-")
}
