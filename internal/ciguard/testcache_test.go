package ciguard

import (
	"fmt"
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
			cmds, err := shellCommands(st.Run)
			if err != nil {
				t.Errorf("job %q, step %q: %v", job, st.Name, err)
			}
			for _, cmd := range cmds {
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
// stays in the command. Quotes are read as bash reads them across lines: a
// quote left open by a line, a `$'...'` string whose `\'` closes nothing, and
// a here-document body, whose quotes open nothing past their line.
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
		{"x=$'a\\'b' # dropped\ngo test ./x # -count=1", []string{"x=$'a\\'b'", "go test ./x"}},
		{"echo \\$'a\\' # dropped", []string{"echo \\$'a\\'"}},
		{"cat > f <<'EOF'\nit's data\nEOF\necho 'a # b' go test ./x", []string{"cat > f <<'EOF'", "it's data", "echo 'a # b' go test ./x"}},
		{"cat <<-EOF\n\tx\n\tEOF\nmsg='a\n# b' go test ./x", []string{"cat <<-EOF", "x", "msg='a", "# b' go test ./x"}},
		{"cat <<< x\nmsg='a\n# b' go test ./x", []string{"cat <<< x", "msg='a", "# b' go test ./x"}},
	} {
		got, err := shellCommands(tc.script)
		if err != nil || !slices.Equal(got, tc.want) {
			t.Errorf("shellCommands(%q) = %q, %v; want %q, nil", tc.script, got, err, tc.want)
		}
	}
	cmds, err := shellCommands("go test ./x # -count=1")
	if err != nil {
		t.Fatal(err)
	}
	for _, cmd := range cmds {
		if goTestCommand.MatchString(cmd) && strings.Contains(cmd, "-count=1") {
			t.Errorf("the -count=1 check reads %q as skipping the test cache: its -count=1 is a comment", cmd)
		}
	}
	if cmds, err := shellCommands("echo 'never closed\ngo test ./x # -count=1"); err == nil {
		t.Errorf("shellCommands read %q from a script that ends inside a quote, with no error", cmds)
	}
}

// shellCommands splits a `run:` script into logical commands: comments
// dropped (a comment line, and the comment that ends a line), a line ending
// in a backslash joined with the next. A trailing ` # -count=1` is no flag of
// the command it follows. A quote left open at the end of a line is still
// open at the start of the next, so a `#` it holds starts no comment there.
// The body of a here-document is data: each of its lines is read alone, as a
// command of its own, so a quote in it opens nothing past its line. A script
// that ends inside a quote holds a construct lexShellLine does not model, and
// the commands read from it are not the ones bash runs: that is an error.
func shellCommands(script string) ([]string, error) {
	var cmds []string
	var cur strings.Builder
	var quote byte
	var opened, body []heredoc
	for _, line := range strings.Split(script, "\n") {
		if len(body) > 0 {
			end := line
			if body[0].stripTabs {
				end = strings.TrimLeft(line, "\t")
			}
			if end == body[0].delim {
				body = body[1:]
			} else if s := strings.TrimSpace(lexShellLine(line, 0).code); s != "" {
				cmds = append(cmds, s)
			}
			continue
		}
		l := lexShellLine(line, quote)
		quote = l.quote
		opened = append(opened, l.heredocs...)
		trimmed := strings.TrimSpace(l.code)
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
		if quote == 0 {
			body, opened = opened, nil
		}
	}
	if s := strings.TrimSpace(cur.String()); s != "" {
		cmds = append(cmds, s)
	}
	if quote != 0 {
		return cmds, fmt.Errorf("the script ends inside a %s string: it holds a construct the -count=1 reader does not model (extend lexShellLine), so the commands it reads are not the ones bash runs", quoteOpening(quote))
	}
	return cmds, nil
}

// ansiCQuote marks an open `$'...'` string, where a backslash escapes the
// next character, a single quote included.
const ansiCQuote = '$'

// quoteOpening is the text that opens the quote lexShellLine reports as q.
func quoteOpening(q byte) string {
	if q == ansiCQuote {
		return "$'"
	}
	return string(q)
}

// shellLine is one line of a script as lexShellLine reads it.
type shellLine struct {
	code     string    // the line without the comment that ends it
	quote    byte      // the quote it leaves open: '\'', '"', ansiCQuote, or 0
	heredocs []heredoc // the here-documents it opens, in order
}

// heredoc is a here-document a line opens: its body runs to the first line
// that is delim, once its leading tabs are dropped when stripTabs (`<<-`).
type heredoc struct {
	delim     string
	stripTabs bool
}

// lexShellLine reads one line of a script as bash reads it, from the quote
// the previous line left open (0 for none). A `#` that starts a word outside
// quotes, at the line's start or after a blank or an operator character,
// begins a comment that runs to the end of the line. A `#` inside a word
// (`$#`, `a#b`), inside quotes or after a backslash is part of the command,
// and a backslash inside the comment continues nothing. A backslash escapes
// the next character outside quotes, inside double quotes and inside a
// `$'...'` string, never inside single quotes. A `<<` or `<<-` outside quotes
// opens a here-document (`<<<` is a here-string, which opens none).
func lexShellLine(line string, quote byte) shellLine {
	var docs []heredoc
	wordStart := quote == 0
	dollar := false
	for i := 0; i < len(line); i++ {
		c := line[i]
		afterDollar := dollar
		dollar = false
		switch {
		case quote == '\'':
			if c == '\'' {
				quote = 0
			}
		case quote == '"' || quote == ansiCQuote:
			switch {
			case c == '\\':
				i++
			case quote == '"' && c == '"', quote == ansiCQuote && c == '\'':
				quote = 0
			}
		case c == '\\':
			i++
			wordStart = false
		case c == '\'' && afterDollar:
			quote = ansiCQuote
			wordStart = false
		case c == '\'' || c == '"':
			quote = c
			wordStart = false
		case c == '#' && wordStart:
			return shellLine{code: line[:i], heredocs: docs}
		case strings.HasPrefix(line[i:], "<<"):
			doc, n := readHeredocOperator(line[i:])
			if doc.delim != "" {
				docs = append(docs, doc)
			}
			i += n - 1
			wordStart = doc.delim == ""
		default:
			dollar = c == '$'
			wordStart = strings.IndexByte(" \t;&|()<>", c) >= 0
		}
	}
	return shellLine{code: line, quote: quote, heredocs: docs}
}

// readHeredocOperator reads the here-document operator s starts with (`<<`
// or `<<-`, blanks, then the delimiter word) and returns the here-document
// and the length it read. Quotes and backslashes in the word are dropped
// from the delimiter, as bash drops them. A word that ends the line or
// starts with an operator character gives no delimiter.
func readHeredocOperator(s string) (heredoc, int) {
	var doc heredoc
	j := 2
	if j < len(s) && s[j] == '-' {
		doc.stripTabs = true
		j++
	}
	for j < len(s) && (s[j] == ' ' || s[j] == '\t') {
		j++
	}
	var word strings.Builder
	var quote byte
	for ; j < len(s); j++ {
		c := s[j]
		switch {
		case quote != 0 && c == quote:
			quote = 0
		case quote != 0:
			word.WriteByte(c)
		case c == '\'' || c == '"':
			quote = c
		case c == '\\' && j+1 < len(s):
			j++
			word.WriteByte(s[j])
		case strings.IndexByte(" \t;&|()<>", c) >= 0:
			doc.delim = word.String()
			return doc, j
		default:
			word.WriteByte(c)
		}
	}
	doc.delim = word.String()
	return doc, j
}
