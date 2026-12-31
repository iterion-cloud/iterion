package main

import (
	"fmt"
	"strings"
	"testing"
)

func TestW3003WarnOnArbitersOnly(t *testing.T) {
	var logs []string
	warn := func(msg string, args ...any) { logs = append(logs, fmt.Sprintf(msg, args...)) }
	warnArbiterCount(0, warn)
	if len(logs) != 0 {
		t.Fatal("warning for a data-bearing majority")
	}
	warnArbiterCount(1, warn)
	if len(logs) != 1 || !strings.Contains(logs[0], "arbiter") || !strings.Contains(logs[0], "iterion_access_removals_not_durable_total") {
		t.Fatal("missing arbiter warning")
	}
}
