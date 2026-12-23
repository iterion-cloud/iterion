package ciguard

import (
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

var goTestCommand = regexp.MustCompile(`\bgo test\b`)

// TestEveryGoTestInTheWorkflowSkipsTheTestCache holds ADR-105's first
// decision: CI never replays a test result from a cache. Go replays a cached
// result when the test binary and the files the test itself opened are
// unchanged — a file a child process reads is not tracked, and iterion's e2e
// tests build ./cmd/iterion in a child `go build`, so with a restored
// GOCACHE a change confined to cmd/iterion would replay `ok (cached)`.
// -count=1 turns the test cache off for the run, whatever GOCACHE the job
// restored.
func TestEveryGoTestInTheWorkflowSkipsTheTestCache(t *testing.T) {
	src, err := os.ReadFile(workflowPaths[0])
	if err != nil {
		t.Fatalf("read %s: %v", workflowPaths[0], err)
	}
	var wf workflowSteps
	if err := yaml.Unmarshal(src, &wf); err != nil {
		t.Fatalf("parse %s: %v", workflowPaths[0], err)
	}
	found := 0
	for job, j := range wf.Jobs {
		for _, st := range j.Steps {
			for _, cmd := range shellCommands(st.Run) {
				if !goTestCommand.MatchString(cmd) {
					continue
				}
				found++
				if !strings.Contains(cmd, "-count=1") {
					t.Errorf("job %q, step %q runs `go test` without -count=1 — a result cached by another run would be replayed as a pass:\n  %s", job, st.Name, cmd)
				}
			}
		}
	}
	if found < 5 {
		t.Fatalf("found %d `go test` commands in %s — the workflow no longer has the shape this guard reads", found, workflowPaths[0])
	}
}

// TestShellCommandsDropTrailingComments: a comment that ends a line is no
// part of its command, so ` # -count=1` after a `go test` does not satisfy
// the -count=1 check, while a `#` bash keeps (quoted, escaped, inside a word)
// stays in the command.
func TestShellCommandsDropTrailingComments(t *testing.T) {
	for _, tc := range []struct {
		script string
		want   []string
	}{
		{"go test ./x # -count=1", []string{"go test ./x"}},
		{"go test -count=1 ./x # every package", []string{"go test -count=1 ./x"}},
		{"go test ./x; # -count=1", []string{"go test ./x;"}},
		{"# -count=1\ngo test ./x", []string{"go test ./x"}},
		{"go test ./x # -count=1 \\\n  ./y", []string{"go test ./x", "./y"}},
		{"go test \\\n  ./x # -count=1", []string{"go test  ./x"}},
		{"echo '# -count=1' \"#kept\" \\#kept a#kept $# # dropped", []string{"echo '# -count=1' \"#kept\" \\#kept a#kept $#"}},
		{"echo \"it's # kept\" # dropped", []string{"echo \"it's # kept\""}},
		{"go test ./x;# -count=1", []string{"go test ./x;"}},
		{"echo \\ #kept", []string{"echo \\ #kept"}},
		{"echo ' # kept' # dropped", []string{"echo ' # kept'"}},
		{"echo \"a \\\" # kept\" # dropped", []string{"echo \"a \\\" # kept\""}},
		{"msg=\"first line\nsecond # line\" go test ./x", []string{"msg=\"first line", "second # line\" go test ./x"}},
		{"msg='first line\n# second line' go test ./x # dropped", []string{"msg='first line", "# second line' go test ./x"}},
	} {
		if got := shellCommands(tc.script); !slices.Equal(got, tc.want) {
			t.Errorf("shellCommands(%q) = %q, want %q", tc.script, got, tc.want)
		}
	}
	for _, cmd := range shellCommands("go test ./x # -count=1") {
		if goTestCommand.MatchString(cmd) && strings.Contains(cmd, "-count=1") {
			t.Errorf("the -count=1 check reads %q as skipping the test cache: its -count=1 is a comment", cmd)
		}
	}
}

// shellCommands splits a `run:` script into logical commands: comments
// dropped (a comment line, and the comment that ends a line), a line ending
// in a backslash joined with the next. A trailing ` # -count=1` is no flag of
// the command it follows. A quote left open at the end of a line is still
// open at the start of the next, so a `#` it holds starts no comment there.
func shellCommands(script string) []string {
	var cmds []string
	var cur strings.Builder
	var quote byte
	for _, line := range strings.Split(script, "\n") {
		var code string
		code, quote = stripShellComment(line, quote)
		trimmed := strings.TrimSpace(code)
		if trimmed == "" && cur.Len() == 0 {
			continue
		}
		if strings.HasSuffix(trimmed, `\`) {
			cur.WriteString(strings.TrimSuffix(trimmed, `\`))
			cur.WriteString(" ")
			continue
		}
		cur.WriteString(trimmed)
		if s := strings.TrimSpace(cur.String()); s != "" {
			cmds = append(cmds, s)
		}
		cur.Reset()
	}
	if s := strings.TrimSpace(cur.String()); s != "" {
		cmds = append(cmds, s)
	}
	return cmds
}

// stripShellComment drops the comment that ends one line of a script, as
// bash reads it: a `#` that starts a word outside quotes, at the line's start
// or after a blank or an operator character, begins a comment that runs to
// the end of the line. A `#` inside a word (`$#`, `a#b`), inside quotes or
// after a backslash is part of the command. A backslash inside the comment
// continues nothing. quote is the quote character the previous line left
// open (0 for none); the second result is the one this line leaves open.
func stripShellComment(line string, quote byte) (string, byte) {
	wordStart := quote == 0
	for i := 0; i < len(line); i++ {
		c := line[i]
		switch {
		case quote == '\'':
			if c == '\'' {
				quote = 0
			}
		case quote == '"':
			switch c {
			case '\\':
				i++
			case '"':
				quote = 0
			}
		case c == '\\':
			i++
			wordStart = false
		case c == '\'' || c == '"':
			quote = c
			wordStart = false
		case c == '#' && wordStart:
			return line[:i], 0
		default:
			wordStart = strings.IndexByte(" \t;&|()<>", c) >= 0
		}
	}
	return line, quote
}
