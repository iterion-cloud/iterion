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
// stays in the command; a comment inside a backquote substitution ends at
// its closing backquote. Quotes are read as bash reads them across lines: a
// quote left open by a line, a `$'...'` string whose `\'` closes nothing, a
// here-document body, whose quotes open nothing past their line, and the
// substitutions and expansions a double quote holds, whose own quotes open
// and close inside them.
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
		{"msg=\"$(printf '%s' \"it's\")\"\ngo test ./x # -count=1\n# don't forget", []string{"msg=\"$(printf '%s' \"it's\")\"", "go test ./x"}},
		{"echo \"title=$(jq -n --arg m \"it's\" '{m:$m}')\" >> \"$GITHUB_OUTPUT\"", []string{"echo \"title=$(jq -n --arg m \"it's\" '{m:$m}')\" >> \"$GITHUB_OUTPUT\""}},
		{"echo \"$( (echo \"a\"); echo \"it's\" )\" # dropped", []string{"echo \"$( (echo \"a\"); echo \"it's\" )\""}},
		{"x=\"$(echo a # it's\n)\" # dropped\ngo test ./x # -count=1", []string{"x=\"$(echo a", ")\"", "go test ./x"}},
		{"x=\"$(cat <<EOF\nit's\nEOF\n)\"\nmsg='a\n# b' go test ./x", []string{"x=\"$(cat <<EOF", "it's", ")\"", "msg='a", "# b' go test ./x"}},
		{"echo $(echo a)#kept # dropped", []string{"echo $(echo a)#kept"}},
		{"echo \"$(( 1 << 2 ))\"\nmsg='a\n# b' go test ./x", []string{"echo \"$(( 1 << 2 ))\"", "msg='a", "# b' go test ./x"}},
		{"echo \"`printf \"it's\"`\"\ngo test ./x # -count=1", []string{"echo \"`printf \"it's\"`\"", "go test ./x"}},
		{"echo \"${U:-\"it's\"}\"\ngo test ./x # -count=1", []string{"echo \"${U:-\"it's\"}\"", "go test ./x"}},
		{"echo \"${U:-'\"'}\" # dropped", []string{"echo \"${U:-'\"'}\""}},
		{"echo ${U:-$'a\\'b'} # dropped", []string{"echo ${U:-$'a\\'b'}"}},
		{"go test `echo ./x # -count=1`", []string{"go test `echo ./x `"}},
		{"echo `echo a # b` c # dropped", []string{"echo `echo a ` c"}},
		{"x=`echo a # b`; go test ./y", []string{"x=`echo a `; go test ./y"}},
		{"x=`echo a # it's\necho b`; go test ./x # -count=1", []string{"x=`echo a", "echo b`; go test ./x"}},
		{"echo `echo \"a #b\" 'c #d' e\\ #f` # dropped", []string{"echo `echo \"a #b\" 'c #d' e\\ #f`"}},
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
	for _, script := range []string{
		"echo 'never closed\ngo test ./x # -count=1",
		"echo \"$(echo a\ngo test ./x # -count=1",
		"echo \"${U:-$'a\\'}\" # -count=1\ngo test ./x",
		"echo `echo '`'`",
	} {
		if cmds, err := shellCommands(script); err == nil {
			t.Errorf("shellCommands read %q from %q, a script that ends inside what it opens, with no error", cmds, script)
		}
	}
}

// shellCommands splits a `run:` script into logical commands: comments
// dropped (a comment line, and the comment that ends a line), a line ending
// in a backslash joined with the next. A trailing ` # -count=1` is no flag of
// the command it follows. What a line leaves open (a quote, a substitution,
// an expansion) is still open at the start of the next, so a `#` it holds
// starts no comment there. The body of a here-document is data: each of its
// lines is read alone, as a command of its own, so a quote in it opens
// nothing past its line. It starts after the first line that ends in code
// (the top level, a subshell, a command substitution), where bash's newline
// ends a command rather than continuing a string. A script that ends inside
// what it opens holds a construct lexShellLine does not model, and the
// commands read from it are not the ones bash runs: that is an error.
func shellCommands(script string) ([]string, error) {
	var cmds []string
	var cur strings.Builder
	var open string
	var opened, body []heredoc
	for _, line := range strings.Split(script, "\n") {
		if len(body) > 0 {
			end := line
			if body[0].stripTabs {
				end = strings.TrimLeft(line, "\t")
			}
			if end == body[0].delim {
				body = body[1:]
			} else if s := strings.TrimSpace(lexShellLine(line, "").code); s != "" {
				cmds = append(cmds, s)
			}
			continue
		}
		l := lexShellLine(line, open)
		open = l.open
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
		if inCode(open) {
			body, opened = opened, nil
		}
	}
	if s := strings.TrimSpace(cur.String()); s != "" {
		cmds = append(cmds, s)
	}
	if open != "" {
		return cmds, fmt.Errorf("the script ends with %s still open: it holds a construct the -count=1 reader does not model (extend lexShellLine), so the commands it reads are not the ones bash runs", contextOpening(open[len(open)-1]))
	}
	return cmds, nil
}

// The contexts lexShellLine reads a line in. shellCommands carries the ones
// a line leaves open into the next as a string, innermost last.
const (
	ctxSingle    = '\'' // '...'
	ctxDouble    = '"'  // "..."
	ctxANSIC     = '$'  // $'...', where a backslash escapes the next character, a single quote included
	ctxBackquote = '`'  // `...`
	ctxBqSingle  = 'q'  // '...' inside a backquote
	ctxBqDouble  = 'd'  // "..." inside a backquote
	ctxSubshell  = '('  // ( ... ) in code: a subshell, a process substitution
	ctxCommand   = 'c'  // $( ... )
	ctxArith     = 'a'  // $(( ... ))
	ctxArithGrp  = 'g'  // ( ... ) inside $(( ... ))
	ctxParam     = '{'  // ${ ... }
)

// contextOpening is the text that opens the context c.
func contextOpening(c byte) string {
	switch c {
	case ctxANSIC:
		return "$'"
	case ctxCommand:
		return "$("
	case ctxArith:
		return "$(("
	case ctxArithGrp:
		return "("
	case ctxBqSingle:
		return "'"
	case ctxBqDouble:
		return `"`
	case ctxParam:
		return "${"
	}
	return string(c)
}

// inCode reports whether the contexts open, innermost last, end in code:
// the top level, a subshell or a command substitution, where a newline ends
// a command.
func inCode(open string) bool {
	return open == "" || open[len(open)-1] == ctxSubshell || open[len(open)-1] == ctxCommand
}

// shellLine is one line of a script as lexShellLine reads it.
type shellLine struct {
	code     string    // the line without its comments
	open     string    // the contexts it leaves open, innermost last; "" for none
	heredocs []heredoc // the here-documents it opens, in order
}

// heredoc is a here-document a line opens: its body runs to the first line
// that is delim, once its leading tabs are dropped when stripTabs (`<<-`).
type heredoc struct {
	delim     string
	stripTabs bool
}

// lexShellLine reads one line of a script as bash reads it, from the
// contexts the previous line left open ("" for none, innermost last).
//
// In code (the top level, a `( ... )` subshell, a `$( ... )` substitution)
// a `#` that starts a word, at the line's start or after a blank or an
// operator character, begins a comment that runs to the end of the line,
// and a backslash inside the comment continues nothing. A `#` inside a word
// (`$#`, `a#b`, `$(x)#y`), in a quote, in an expansion or after a backslash
// is part of the command. A `<<` or `<<-` in code opens a here-document
// (`<<<` is a here-string, which opens none). A backquote runs to the first
// unescaped backquote whatever quotes it holds, as bash scans it; inside it
// a quote keeps a `#`, and a `#` that starts a word begins a comment that
// runs to that backquote or to the end of the line.
//
// A backslash escapes the next character everywhere but in single quotes
// (inside a backquote it still escapes a backquote), so a `$'...'` string
// ends at its first unescaped single quote. A double quote holds
// `$( ... )`, `$(( ... ))`, `${ ... }` and backquotes, each of which reads
// its own quotes: the `"` in `"$(printf "it's")"` opens a string inside the
// substitution instead of closing the outer one, and the apostrophe in it
// opens nothing. `${ ... }` reads quotes as code does, a `$'...'` string
// among them, and has no comment. `$(( ... ))` has neither comment nor
// here-document. A `case` pattern's `)` inside `$( ... )` closes the
// substitution here: a construct this reader does not model.
func lexShellLine(line, open string) shellLine {
	ctx := []byte(open)
	var docs []heredoc
	var dropped [][2]int // the comments inside backquotes, as [start, end) of line
	wordStart := inCode(open) || open[len(open)-1] == ctxBackquote
	dollar := false
	for i := 0; i < len(line); i++ {
		c := line[i]
		afterDollar := dollar
		dollar = false
		var top byte
		if len(ctx) > 0 {
			top = ctx[len(ctx)-1]
		}
		backquoteNext := i+1 < len(line) && line[i+1] == '`'
		if c == '\\' && (top != ctxSingle && top != ctxBqSingle || top == ctxBqSingle && backquoteNext) {
			i++
			wordStart = false
			continue
		}
		switch {
		case top == ctxSingle || top == ctxANSIC:
			if c == '\'' {
				ctx = ctx[:len(ctx)-1]
			}
		case top == ctxBqSingle || top == ctxBqDouble:
			switch {
			case c == '`':
				ctx = ctx[:len(ctx)-2]
				wordStart = false
			case top == ctxBqSingle && c == '\'', top == ctxBqDouble && c == '"':
				ctx = ctx[:len(ctx)-1]
				wordStart = false
			}
		case top == ctxBackquote:
			switch {
			case c == '`':
				ctx = ctx[:len(ctx)-1]
				wordStart = false
			case c == '\'':
				ctx = append(ctx, ctxBqSingle)
			case c == '"':
				ctx = append(ctx, ctxBqDouble)
			case c == '#' && wordStart:
				end := backquoteEnd(line, i)
				dropped = append(dropped, [2]int{i, end})
				i = end - 1
			default:
				wordStart = strings.IndexByte(" \t;&|()<>", c) >= 0
			}
		case top == ctxDouble && c == '"', top == ctxParam && c == '}':
			ctx = ctx[:len(ctx)-1]
			wordStart = false
		case strings.HasPrefix(line[i:], "$(("):
			ctx = append(ctx, ctxArith)
			i += 2
			wordStart = false
		case strings.HasPrefix(line[i:], "$("):
			ctx = append(ctx, ctxCommand)
			i++
			wordStart = true
		case strings.HasPrefix(line[i:], "${"):
			ctx = append(ctx, ctxParam)
			i++
			wordStart = false
		case c == '`':
			ctx = append(ctx, ctxBackquote)
			wordStart = true
		case top == ctxDouble:
			dollar = c == '$'
		case c == '"':
			ctx = append(ctx, ctxDouble)
			wordStart = false
		case c == '\'':
			if afterDollar {
				ctx = append(ctx, ctxANSIC)
			} else {
				ctx = append(ctx, ctxSingle)
			}
			wordStart = false
		case top == ctxParam:
			dollar = c == '$'
		case top == ctxArith || top == ctxArithGrp:
			switch {
			case c == '(':
				ctx = append(ctx, ctxArithGrp)
			case c == ')' && top == ctxArithGrp:
				ctx = ctx[:len(ctx)-1]
			case c == ')' && i+1 < len(line) && line[i+1] == ')':
				ctx = ctx[:len(ctx)-1]
				i++
			}
			dollar = c == '$'
			wordStart = false
		case c == '(':
			ctx = append(ctx, ctxSubshell)
			wordStart = true
		case c == ')':
			if top != 0 {
				ctx = ctx[:len(ctx)-1]
			}
			wordStart = top != ctxCommand
		case c == '#' && wordStart:
			return shellLine{code: withoutSpans(line[:i], dropped), open: string(ctx), heredocs: docs}
		case strings.HasPrefix(line[i:], "<<"):
			doc, n := readHeredocOperator(line[i:])
			if doc.delim != "" {
				docs = append(docs, doc)
			}
			i += n - 1
			wordStart = doc.delim == ""
		default:
			dollar = c == '$'
			wordStart = strings.IndexByte(" \t;&|<>", c) >= 0
		}
	}
	return shellLine{code: withoutSpans(line, dropped), open: string(ctx), heredocs: docs}
}

// backquoteEnd is the index of the first unescaped backquote of line at or
// after i, or len(line) when the line has none.
func backquoteEnd(line string, i int) int {
	for ; i < len(line); i++ {
		switch line[i] {
		case '\\':
			i++
		case '`':
			return i
		}
	}
	return len(line)
}

// withoutSpans is s without the [start, end) spans, in order, that spans
// lists.
func withoutSpans(s string, spans [][2]int) string {
	var b strings.Builder
	at := 0
	for _, sp := range spans {
		b.WriteString(s[at:sp[0]])
		at = sp[1]
	}
	b.WriteString(s[at:])
	return b.String()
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
