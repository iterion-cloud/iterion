package server

import (
	"testing"
	"time"
)

// The operator's lifetime lever: unset is the default (0), a positive whole
// number of days is taken, anything else keeps the default and warns naming
// the variable.
func TestProjectBotLifetimeFromEnv(t *testing.T) {
	for _, c := range []struct {
		raw   string
		want  time.Duration
		warns bool
	}{
		{"", 0, false},
		{"3", 3 * 24 * time.Hour, false},
		{"30", 30 * 24 * time.Hour, true},
		{"0", 0, true},
		{"-2", 0, true},
		{"7d", 0, true},
	} {
		var warned []string
		got := projectBotLifetimeFromEnv(func(k string) string {
			if k == projectBotLifetimeEnv {
				return c.raw
			}
			return ""
		}, func(format string, _ ...any) { warned = append(warned, format) })
		if got != c.want {
			t.Errorf("%s=%q: lifetime %s, want %s", projectBotLifetimeEnv, c.raw, got, c.want)
		}
		if (len(warned) > 0) != c.warns {
			t.Errorf("%s=%q: warned=%v, want %v", projectBotLifetimeEnv, c.raw, warned, c.warns)
		}
	}
}
