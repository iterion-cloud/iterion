package catalogcorpus

import (
	"bytes"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"
)

// The shell reading against bash itself. Hand-picked rows let twelve
// divergences through in two review rounds: each was a shape nobody had
// thought to pin. So the oracle is no longer a list — it is bash. Every
// program here prints a distinct marker from each of its print sites; bash's
// stdout names the sites that reach it, and the reading must name the same.

var stdoutMarker = regexp.MustCompile(`\{"m(\d\d)":`)

// bashStdoutMarkers runs a program under bash and returns the markers its
// stdout carries, sorted.
func bashStdoutMarkers(t *testing.T, dir, src, x string) []string {
	t.Helper()
	c := exec.Command("bash", "-c", src)
	c.Dir = dir
	c.Env = append(os.Environ(), "X="+x)
	var stdout bytes.Buffer
	c.Stdout = &stdout
	c.Stderr = &bytes.Buffer{}
	_ = c.Run() // a program that fails half-way still printed what it printed
	var markers []string
	for _, m := range stdoutMarker.FindAllStringSubmatch(stdout.String(), -1) {
		markers = append(markers, "m"+m[1])
	}
	sort.Strings(markers)
	return markers
}

// readStdoutMarkers is what the reading says the program hands to its
// stdout, as a shell recipe of the corpus would be read.
func readStdoutMarkers(src string) []string {
	var markers []string // a marker once: a body read at two calls prints the same key
	seen := map[string]bool{}
	for _, cmd := range shellCommands(src) {
		for _, o := range shellPrintedObjects(cmd, 0) {
			if o.read() {
				for _, k := range o.keys {
					if !seen[k] {
						seen[k], markers = true, append(markers, k)
					}
				}
			}
		}
	}
	sort.Strings(markers)
	return markers
}

// TestTheShellReadingAgreesWithBash runs each program under bash and holds
// the reading to its stdout: a print site the reading names as the recipe's
// answer must be on bash's stdout — a false site is a guard that cries wolf
// on a correct recipe — and, outside the plumbing the reading has declared it
// does not follow, every marker on stdout must be a site the reading named.
// runs is the values of $X the program is run with, one run each: a branch
// the program does not take prints nothing, and the reading is static. A
// call chain is followed eight functions deep: a conditional recursion
// prints at its first level all the same.
func TestTheShellReadingAgreesWithBash(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skipf("bash not on PATH")
	}
	_, err := exec.LookPath("python3")
	hasPython := err == nil
	_, err = exec.LookPath("jq")
	hasJQ := err == nil
	for _, p := range []struct {
		name  string
		src   string
		runs  []string
		limit bool // plumbing the reading declares unread: its stdout markers are owed by nobody
	}{
		{"a plain print", `printf '{"m01":1}'`, nil, false},
		{"to a file", `printf '{"m01":1}' >f; printf '{"m02":1}'`, nil, false},
		{"appended to a file", `printf '{"m01":1}' >>f; printf '{"m02":1}'`, nil, false},
		{"to stderr, then a print on the next line", "printf '{\"m01\":1}' >&2\nprintf '{\"m02\":1}'", nil, false},
		{"2>&1 eats no next word", "true 2>&1\nprintf '{\"m01\":1}'", nil, false},
		{"3>&1 eats no next word", "true 3>&1\nprintf '{\"m01\":1}'", nil, false},
		{"1>&2 eats no next word", "true 1>&2\nprintf '{\"m01\":1}'", nil, false},
		{">&2 eats no next word", "true >&2\nprintf '{\"m01\":1}'", nil, false},
		{"a redirect whose target is a word", "true > f\nprintf '{\"m01\":1}'", nil, false},
		{"stderr merged keeps the print", `printf '{"m01":1}' 2>&1`, nil, false},
		{">&1 keeps stdout where it was", `printf '{"m01":1}' >&1`, nil, false},
		{"1>&1 keeps stdout where it was", `printf '{"m01":1}' 1>&1`, nil, false},
		{"2>&1 then a file", `printf '{"m01":1}' >f 2>&1`, nil, false},
		{"a file then 2>&1", `printf '{"m01":1}' 2>&1 >f`, nil, false},
		{"stderr to a file", `printf '{"m01":1}' 2>f`, nil, false},
		{"exec moves the shell's stdout", "exec >f\nprintf '{\"m01\":1}'", nil, false},
		{"exec appends the shell's stdout", "exec >>f\nprintf '{\"m01\":1}'", nil, false},
		{"exec with a command ends the program", "exec true\nprintf '{\"m01\":1}'", nil, false},
		{"exec with a command and a file", "exec true >f\nprintf '{\"m01\":1}'", nil, false},
		{"exec moves stderr only", "exec 2>f\nprintf '{\"m01\":1}'", nil, false},
		{"a brace group redirected", `{ printf '{"m01":1}'; } >f; printf '{"m02":1}'`, nil, false},
		{"a brace group appended", "{ printf '{\"m01\":1}'; } >>f\nprintf '{\"m02\":1}'", nil, false},
		{"a brace group, no redirect", "{ printf '{\"m01\":1}'; }\nprintf '{\"m02\":1}'", nil, false},
		{"a brace group, two prints, redirected", `{ printf '{"m01":1}'; printf '{"m02":1}'; } >f; printf '{"m03":1}'`, nil, false},
		{"a brace group nested in a redirected one", `{ printf '{"m01":1}'; { printf '{"m02":1}'; } >g; printf '{"m03":1}'; } >f; printf '{"m04":1}'`, nil, false},
		{"a brace group after an AND", `true && { printf '{"m01":1}'; } >f; printf '{"m02":1}'`, nil, false},
		{"a subshell redirected", `( printf '{"m01":1}' ) >f; printf '{"m02":1}'`, nil, false},
		{"a subshell, no redirect", "( printf '{\"m01\":1}' )\nprintf '{\"m02\":1}'", nil, false},
		{"a subshell of two commands, redirected", `( printf '{"m01":1}'; printf '{"m02":1}'; ) >f; printf '{"m03":1}'`, nil, false},
		{"a function defined with a redirect", "emit() { printf '{\"m01\":1}'; } >f\nemit\nprintf '{\"m02\":1}'", nil, false},
		{"a function, no redirect", "emit() { printf '{\"m01\":1}'; }\nemit\nprintf '{\"m02\":1}'", nil, false},
		{"a function called to a file", "emit() { printf '{\"m01\":1}'; }\nemit >f\nprintf '{\"m02\":1}'", nil, false},
		{"a function called twice, once to a file", "emit() { printf '{\"m01\":1}'; }\nemit >f\nemit\nprintf '{\"m02\":1}'", nil, false},
		{"a function called in a redirected subshell", "emit() { printf '{\"m01\":1}'; }\n( emit ) >f\nprintf '{\"m02\":1}'", nil, false},
		{"a function calling a function", "inner() { printf '{\"m01\":1}'; }\nouter() { inner; }\nouter >f\nprintf '{\"m02\":1}'", nil, false},
		{"a function calling a function, no redirect", "inner() { printf '{\"m01\":1}'; }\nouter() { inner; }\nouter\nprintf '{\"m02\":1}'", nil, false},
		{"a chain of four functions", "a() { printf '{\"m01\":1}'; }\nb() { a; }\nc() { b; }\nd() { c; }\nd\nprintf '{\"m02\":1}'", nil, false},
		{"a function whose body redirects its own print", "emit() { printf '{\"m01\":1}' >f; }\nemit\nprintf '{\"m02\":1}'", nil, false},
		{"a function never called", "emit() { printf '{\"m01\":1}'; }\nprintf '{\"m02\":1}'", nil, false},
		{"a function never called that moves stdout inside its body", "emit() { exec >g; }\nprintf '{\"m01\":1}'", nil, false},
		{"a function piped into another command", "emit() { printf '{\"m01\":1}'; }\nemit | cat >/dev/null\nprintf '{\"m02\":1}'", nil, false},
		{"a brace group piped into another command", "{ printf '{\"m01\":1}'; } | cat >/dev/null; printf '{\"m02\":1}'", nil, false},
		{"a subshell piped into another command", "( printf '{\"m01\":1}' ) | cat >/dev/null; printf '{\"m02\":1}'", nil, false},
		{"a function defined with a blank before its parentheses", "emit () { printf '{\"m01\":1}'; }\nemit\nprintf '{\"m02\":1}'", nil, false},
		{"a function defined with the keyword", "function emit { printf '{\"m01\":1}'; }\nemit\nprintf '{\"m02\":1}'", nil, false},
		{"a function defined inside one that moved stdout", "fx1() { exec >g; fx2() { printf '{\"m04\":1}'; } >/dev/stdout; fx2; printf '{\"m08\":1}'; }\nfx1", nil, false},
		{"an inner definition called under `>&1`, its print to a file", "fx1() { exec >g; fx2() { printf '{\"m04\":1}' >g; }; fx2 >&1; printf '{\"m08\":1}'; }\nfx1", nil, false},
		{"an inner definition stays inside the outer call", "fx1() { fx2() { printf '{\"m04\":1}'; }; }\nfx1\nfx2", nil, false},
		{"an inner definition whose body moves stdout, its definition under `>/dev/stdout`", "fx1() { exec >g; fx2() { exec >g; printf '{\"m04\":1}'; } >/dev/stdout; fx2 >&1; printf '{\"m08\":1}'; }\nfx1", nil, false},
		{"an outer call in a pipe defines nothing", "fx1() { fx2() { printf '{\"m04\":1}'; }; }\nfx1 | cat\nfx2", nil, false},
		{"a helper's definition reaches the shell that called it", "fx1() { printf '{\"m01\":1}'; helper; }\nhelper() { inner() { printf '{\"m02\":1}'; }; }\nfx1\ninner", nil, false},
		// A function defined on a conditional path is defined on some paths
		// only: the branches after it start without it, and once that path
		// is over, a call may find nothing — the shell runs on.
		{"a function defined and called in a branch", `if [ "$X" = a ]; then g() { printf '{"m02":1}'; }; g; fi; printf '{"m03":1}'`, []string{"a", "b"}, false},
		{"a function a sibling branch calls before it is defined", `if [ "$X" = a ]; then g() { printf '{"m02":1}'; }; elif [ "$X" = b ]; then g; fi; printf '{"m03":1}'`, []string{"a", "b"}, false},
		{"a branch's function ends the shell where it is defined only", `if [ "$X" = a ]; then g() { exit 1; }; fi; g; printf '{"m03":1}'`, []string{"a", "b"}, false},
		{"a function defined on the right of an AND", `[ "$X" = a ] && g() { printf '{"m02":1}'; }; g; printf '{"m03":1}'`, []string{"a", "b"}, false},
		{"a right-hand function ends the shell where it is defined only", `[ "$X" = a ] && g() { exit 1; }; g; printf '{"m03":1}'`, []string{"a", "b"}, false},
		{"a loop over a quoted word defines for good", `for f in "$X"; do g() { printf '{"m02":1}'; }; done; g; printf '{"m03":1}'`, []string{"a", "b"}, false},
		{"a loop that may not run defines on some paths only", `for f in $X; do g() { exit 1; }; done; g; printf '{"m03":1}'`, []string{"", "a"}, false},
		{"a clause's function, called in the next clause", `case "$X" in a) g() { printf '{"m02":1}'; };; b) g;; esac; g; printf '{"m03":1}'`, []string{"a", "b"}, false},
		{"a clause's function ends the shell where it is defined only", `case "$X" in a) g() { exit 1; };; esac; g; printf '{"m03":1}'`, []string{"a", "b"}, false},
		{"a nested branch's function, called in the outer branch", `if [ "$X" = a ]; then if true; then g() { printf '{"m02":1}'; }; fi; g; fi; g; printf '{"m03":1}'`, []string{"a", "b"}, false},
		{"a call before the definition finds nothing", `if [ "$X" = a ]; then g; fi; g() { printf '{"m02":1}'; }; g`, []string{"a", "b"}, false},
		{"a function defined and called in a group on the right of an AND", `[ "$X" = a ] && { g() { printf '{"m02":1}'; }; g; }; printf '{"m03":1}'`, []string{"a", "b"}, false},
		{"a group on the right of an AND whose function ends the shell", `[ "$X" = a ] && { g() { exit 1; }; g; }; printf '{"m03":1}'`, []string{"a", "b"}, false},
		{"a function defined inside a function", "outer() {\n  inner() { printf '{\"m01\":1}'; }\n  inner\n}\nouter\nprintf '{\"m02\":1}'", nil, false},
		{"a function's exec ends the program that called it", "emit() { exec true; }\nemit\nprintf '{\"m01\":1}'", nil, false},
		{"a function's exec in a subshell ends the subshell alone", "emit() { exec true; }\n( emit )\nprintf '{\"m01\":1}'", nil, false},
		{"a function called in a redirected brace group", "emit() { printf '{\"m01\":1}'; }\n{ emit; } >f\nprintf '{\"m02\":1}'", nil, false},
		{"a function called under a condition", "emit() { printf '{\"m01\":1}'; }\nif true; then emit; fi\nprintf '{\"m02\":1}'", nil, false},
		{"a function called in the background", "emit() { printf '{\"m01\":1}'; }\nemit &\nprintf '{\"m02\":1}'", nil, false},
		{"a function overriding printf", "printf() { echo '{\"m09\":1}'; }\nprintf '{\"m01\":1}'", nil, false},
		{"a loop redirected after done", "for f in a; do printf '{\"m01\":1}'; done >f; printf '{\"m02\":1}'", nil, false},
		{"a loop, no redirect", "for f in a; do printf '{\"m01\":1}'; done; printf '{\"m02\":1}'", nil, false},
		{"a loop whose own print goes to a file", "for f in a; do printf '{\"m01\":1}' >g; done >f; printf '{\"m02\":1}'", nil, false},
		{"a conditional redirected after fi, each branch", "if true; then printf '{\"m01\":1}'; else printf '{\"m03\":1}'; fi >f; printf '{\"m02\":1}'", nil, false},
		{"a conditional, no redirect", "if true; then printf '{\"m01\":1}'; fi; printf '{\"m02\":1}'", nil, false},
		{"a loop around a conditional, redirected after done", "for f in a b; do if true; then printf '{\"m01\":1}'; fi; done >f; printf '{\"m02\":1}'", nil, false},
		{"a case redirected after esac", "case a in a) printf '{\"m01\":1}';; esac >f; printf '{\"m02\":1}'", nil, false},
		{"a loop piped after done", "while false; do printf '{\"m01\":1}'; done | cat; printf '{\"m02\":1}'", nil, true},
		{"a case clause on its own line", "case $X in\na) printf '{\"m01\":1}' ;;\nesac\nprintf '{\"m02\":1}'", []string{"a", "b"}, false},
		{"a print timed", "time printf '{\"m01\":1}'", nil, false},
		{"a print negated", "! printf '{\"m01\":1}'", nil, false},
		{"the last stage of a pipe still answers", "true | printf '{\"m01\":1}'", nil, false},
		{"a brace group as the last stage of a pipe", "true | { printf '{\"m01\":1}'; }", nil, false},
		{"a redirected command inside a redirected group", "{ printf '{\"m01\":1}' >g; printf '{\"m02\":1}'; } >f; printf '{\"m03\":1}'", nil, false},
		{"a group inside a group, the outer one redirected", "{ printf '{\"m01\":1}'; { printf '{\"m02\":1}'; }; } >f; printf '{\"m03\":1}'", nil, false},
		{"a case, each clause", `case $X in (a) printf '{"m01":1}';; (b) printf '{"m02":1}';; esac`, []string{"a", "b", "c"}, false},
		{"a case without parentheses", `case $X in a) printf '{"m01":1}' ;; b) printf '{"m02":1}' ;; esac`, []string{"a", "b"}, false},
		{"a case clause redirected", `case $X in (a) printf '{"m01":1}' >f;; (b) printf '{"m02":1}';; esac`, []string{"a", "b"}, false},
		{"an if, each branch", `if [ "$X" = a ]; then printf '{"m01":1}'; else printf '{"m02":1}'; fi`, []string{"a", "b"}, false},
		{"an if branch redirected", `if [ "$X" = a ]; then printf '{"m01":1}' >f; else printf '{"m02":1}'; fi`, []string{"a", "b"}, false},
		{"a for loop", `for f in a b; do printf '{"m01":1}'; done`, nil, false},
		{"a heredoc body", "cat >x.sh <<'EOF'\nprintf '{\"m01\":1}'\nEOF\nprintf '{\"m02\":1}'", nil, false},
		{"a comment", "# printf '{\"m01\":1}'\nprintf '{\"m02\":1}'", nil, false},
		{"captured by a substitution", `X=$(printf '{"inner":1}')\nprintf '{"m02":%s}' "$X"`, nil, false},
		{"an AND list", `printf '{"m01":1}' && printf '{"m02":1}'`, nil, false},
		{"a background job", `printf '{"m01":1}' & printf '{"m02":1}'`, nil, false},
		{"a line continuation", "printf \\\n'{\"m01\":1}'", nil, false},
		{"an echo", `echo '{"m01":1}'`, nil, false},
		{"jq's object", `echo '{}' | jq -nc --arg s x '{m01: 1}'`, nil, false},
		{"an embedded python to a file", `python3 -c "print(1)" >f; printf '{"m01":1}'`, nil, false},
		{"an ANSI-C quoted program", `python3 -I -c $'import json\nprint(json.dumps({"m01": 1}))'`, nil, false},
		{"a group whose stderr is redirected", "{ printf '{\"m01\":1}'; } 2>f; printf '{\"m02\":1}'", nil, false},
		{"a subshell's exec ends the subshell alone", "( printf '{\"m01\":1}'; exec true; printf '{\"m03\":1}'; ); printf '{\"m02\":1}'", nil, false},
		{"a for loop over a glob", "for f in *.txt; do printf '{\"m02\":1}'; done", nil, false},
		{"a command substitution inside a word", "echo \"a$(printf '{\"inner\":1}')b\"; printf '{\"m02\":1}'", nil, false},
		{"an arithmetic substitution", "a=$((1 + 2)); printf '{\"m02\":%s}' \"$a\"", nil, false},
		{"a background job waited for", "printf '{\"m01\":1}' & wait; printf '{\"m02\":1}'", nil, false},
		{"appended with stderr merged", "printf '{\"m01\":1}' >> f 2>&1; printf '{\"m02\":1}'", nil, false},
		{"a conditional expression with a parenthesis", "if [[ ( -n a ) ]]; then printf '{\"m01\":1}'; fi; printf '{\"m02\":1}'", nil, false},
		{"a process substitution a reader does not print", "wc -c <(printf '{\"m01\":1}')", nil, false},
		{"process substitution feeding a command", "cat <(printf '{\"m01\":1}')", nil, true},
		{"process substitution after a redirect", "cat < <(printf '{\"m01\":1}')", nil, true},
		{"a printf whose text is an argument", `printf '%s' '{"m01":1}'`, nil, false},
		{"printf -v assigns and prints nothing", `printf -v out '{"m01":1}'`, nil, false},
		{"printf -v, then the variable printed", `printf -v out '%s' '{"m01":1}'; printf '%s' "$out"`, nil, true},
		{"`--` then a format that spells an option", `printf -- -v '{"m01":1}'`, nil, false},
		{"a format without a conversion ignores its argument", `printf done '{"m01":1}'`, nil, false},
		{"a literal percent consumes no argument", `printf '%%' '{"m01":1}'`, nil, false},
		{"env -u, then the print", `env -u VAR printf '{"m01":1}'`, nil, false},
		{"nice -n 5, then the print", `nice -n 5 printf '{"m01":1}'`, nil, false},
		{"timeout's duration, then the print", `timeout 30 printf '{"m01":1}'`, nil, false},
		{"timeout -s KILL and its duration", `timeout -s KILL 30 printf '{"m01":1}'`, nil, false},
		{"stdbuf -oL, then the print", `stdbuf -oL printf '{"m01":1}'`, nil, false},
		{"setsid -w, then the print", `setsid -w printf '{"m01":1}'`, nil, false},
		{"time -p, then the print", `time -p printf '{"m01":1}'`, nil, false},
		{"env --, then the print", `env -- printf '{"m01":1}'`, nil, false},
		{"a here-string", `cat <<< '{"m01":1}'`, nil, true},
		{"a trap's print", `trap 'printf "{\"m01\":1}"' EXIT; printf '{"m02":1}'`, nil, true},
		{"xargs", `printf '%s\n' '{"m01":1}' | xargs printf`, nil, true},
		// What flows out of a list, a stage, a background job and a definition.
		{"a moved stdout on the left of an AND", `exec >g && true; printf '{"m01":1}'`, nil, false},
		{"an exec in the background moves nothing", `exec >g & printf '{"m01":1}'`, nil, false},
		{"an exit in the background ends that shell alone", `exit 0 & printf '{"m01":1}'`, nil, false},
		{"a definition in a pipeline's stage defines nothing", `f() { printf '{"m01":1}'; } | cat >/dev/null; f`, nil, false},
		{"a call redirected before it", "emit() { printf '{\"m01\":1}'; }\n>f emit\nprintf '{\"m02\":1}'", nil, false},
		{"an else branch that moves stdout", `if [ "$X" = a ]; then :; else exec >g; fi; printf '{"m01":1}'`, []string{"a", "b"}, false},
		{"an else branch that ends the shell", `if [ "$X" = a ]; then :; else exit 0; fi; printf '{"m01":1}'`, []string{"a", "b"}, false},
		{"a then branch that moves stdout, an else that does not", `if [ "$X" = a ]; then exec >g; else :; fi; printf '{"m01":1}'`, []string{"a", "b"}, false},
		{"an elif branch that moves stdout", `if [ "$X" = a ]; then :; elif [ "$X" = b ]; then exec >g; fi; printf '{"m01":1}'`, []string{"a", "b"}, false},
		{"a call after an exit prints nothing", "f() { printf '{\"m01\":1}'; }\nexit 0\nf", nil, false},
		{"a function a loop that ran defines ends the shell for good", `for f in a; do g() { exit 1; }; done; g; printf '{"m01":1}'`, nil, false},
		{"a function a loop that ran defines is certain", `for f in a; do g() { printf '{"m02":1}'; }; done; g; printf '{"m01":1}'`, nil, false},
		{"a select whose body stdin never lets run", `select f in a; do exec >g; break; done </dev/null; printf '{"m02":1}'`, nil, false},
		{"a loop that may not run", `for f in $X; do exit 1; done; printf '{"m01":1}'`, []string{"", "a"}, false},
		{"an inner definition before the outer call finds nothing", "fx1() { fx2() { printf '{\"m04\":1}'; }; }\nfx2", nil, false},
		{"a helper's definition inside a body never called defines nothing", "helper() { inner() { printf '{\"m02\":1}'; }; }\nfx1() { helper; }\ninner", nil, false},
		{"a group's definition run in the background defines nothing", "{ f() { printf '{\"m01\":1}'; }; } & wait\nf", nil, false},
		{"a function defined before an if is the next branch's", "f() { printf '{\"m01\":1}'; }\nif [ \"$X\" = a ]; then :; elif [ \"$X\" = b ]; then f; fi", []string{"a", "b"}, false},
		{"`>/dev/stdout` is stdout", `printf '{"m01":1}' >/dev/stdout; printf '{"m02":1}'`, nil, false},
		// A construct's own redirections: bash saves the shell's stdout before
		// them and puts it back when it ends — only where one takes stdout
		// somewhere. `>&1` does not, and the `exec` inside stays.
		{"a call to a function that moves the shell's stdout", "emit() { exec >g; }\nemit\nprintf '{\"m01\":1}'", nil, false},
		{"a call to a function that moves stdout, called to a file", "emit() { exec >g; }\nemit >f\nprintf '{\"m01\":1}'", nil, false},
		{"a call that moves stdout, inside a group redirected", "emit() { exec >g; }\n{ emit; } >f\nprintf '{\"m01\":1}'", nil, false},
		{"a call that moves stdout, under `>&1`", "emit() { exec >g; }\nemit >&1\nprintf '{\"m01\":1}'", nil, false},
		{"a call that moves stdout, under `1>&1`", "emit() { exec >g; }\nemit 1>&1\nprintf '{\"m01\":1}'", nil, false},
		{"a call that moves stdout, under `>&2`", "emit() { exec >g; }\nemit >&2\nprintf '{\"m01\":1}'", nil, false},
		{"a call that moves stdout, under `>&1 >f`", "emit() { exec >g; }\nemit >&1 >f\nprintf '{\"m01\":1}'", nil, false},
		{"two calls, the first under `>&1`, the second under `>&2`", "emit() { exec >g; }\nemit >&1\nemit >&2\nprintf '{\"m01\":1}'", nil, false},
		{"a definition that moves stdout, under `>&1`", "emit() { exec >g; printf '{\"m01\":1}'; } >&1\nemit\nprintf '{\"m02\":1}'", nil, false},
		{"a definition that moves stdout, under `1>&2`", "emit() { exec >g; printf '{\"m01\":1}'; } 1>&2\nemit\nprintf '{\"m02\":1}'", nil, false},
		{"a group that moves stdout, under `>&1`", `{ exec >g; } >&1; printf '{"m01":1}'`, nil, false},
		{"a group that moves stdout, under `1>&1`", `{ exec >g; } 1>&1; printf '{"m01":1}'`, nil, false},
		{"a group that moves stdout, under `>&2`", `{ exec >g; } >&2; printf '{"m01":1}'`, nil, false},
		{"a group that moves stdout, under `>/dev/stdout`", `{ exec >g; } >/dev/stdout; printf '{"m01":1}'`, nil, false},
		{"a group that moves stdout, under `>&1 >f`", `{ exec >g; } >&1 >f; printf '{"m01":1}'`, nil, false},
		{"a group that moves stdout, under `>f >&1`", `{ exec >g; } >f >&1; printf '{"m01":1}'`, nil, false},
		{"a group that moves stdout, under `>&1 >>f`", `{ exec >g; } >&1 >>f; printf '{"m01":1}'`, nil, false},
		{"a group that moves stdout, under `>&1 >/dev/stdout`", `{ exec >g; } >&1 >/dev/stdout; printf '{"m01":1}'`, nil, false},
		{"a group that moves stdout, under `>&1 1>&2`", `{ exec >g; } >&1 1>&2; printf '{"m01":1}'`, nil, false},
		{"a group that moves stdout, under `>&1 2>&1`", `{ exec >g; } >&1 2>&1; printf '{"m01":1}'`, nil, false},
		{"a group that moves stdout, under `2>&1 >&1`", `{ exec >g; } 2>&1 >&1; printf '{"m01":1}'`, nil, false},
		{"a group that moves stdout, under `>&1 3>&1`", `{ exec >g; } >&1 3>&1; printf '{"m01":1}'`, nil, false},
		{"a group that moves stdout to stderr, under `>&1`", `{ exec >&2; } >&1; printf '{"m01":1}'`, nil, false},
		{"a group that moves stdout, under `2>/dev/null`", `{ exec >g; } 2>/dev/null; printf '{"m01":1}'`, nil, false},
		{"a group that moves stdout, under `3>&1`", `{ exec >g; } 3>&1; printf '{"m01":1}'`, nil, false},
		{"a group that moves stdout, under a stdin redirect", `{ exec >g; } 0<&1; printf '{"m01":1}'`, nil, false},
		{"a group that moves stdout, a subshell under `>&1`", `( exec >g ) >&1; printf '{"m01":1}'`, nil, false},
		{"an if that moves stdout, under `>&1`", `if [ "$X" = a ]; then exec >g; fi >&1; printf '{"m01":1}'`, []string{"a", "b"}, false},
		{"an if that moves stdout, under `>&1 2>&1`", `if [ "$X" = a ]; then exec >g; fi >&1 2>&1; printf '{"m01":1}'`, []string{"a", "b"}, false},
		{"an if that moves stdout, under `>&2`", `if [ "$X" = a ]; then exec >g; fi >&2; printf '{"m01":1}'`, []string{"a", "b"}, false},
		{"a loop that moves stdout, under `>&1`", `for f in a; do exec >g; done >&1; printf '{"m01":1}'`, nil, false},
		{"a loop that moves stdout, under `1>&1`", `for f in a; do exec >g; done 1>&1; printf '{"m01":1}'`, nil, false},
		{"a case that moves stdout, under `>&1`", `case "$X" in a) exec >g;; esac >&1; printf '{"m01":1}'`, []string{"a", "b"}, false},
		{"a case that moves stdout, under `>&2`", `case "$X" in a) exec >g;; esac >&2; printf '{"m01":1}'`, []string{"a", "b"}, false},
		{"a group under `>&1`, after the shell's stdout moved", `exec >g; { printf '{"m01":1}'; } >&1; printf '{"m02":1}'`, nil, false},
		{"a group under `>f`, after the shell's stdout moved", `exec >g; { printf '{"m01":1}'; } >f; printf '{"m02":1}'`, nil, false},
		{"a group under `>&2`, after the shell's stdout moved", `exec >g; { printf '{"m01":1}'; } >&2; printf '{"m02":1}'`, nil, false},
		{"a group with `exec >&1`, under `>f`", `{ exec >&1; printf '{"m01":1}'; } >f; printf '{"m02":1}'`, nil, false},
		{"`exec >&1` moves nothing", `exec >&1; printf '{"m01":1}'`, nil, false},
		{"`exec 1>&1` moves nothing", `exec 1>&1; printf '{"m01":1}'`, nil, false},
		{"`exec >/dev/stdout` moves nothing", `exec >/dev/stdout; printf '{"m01":1}'`, nil, false},
		{"`exec >&1` after the shell's stdout moved moves nothing", `exec >g; exec >&1; printf '{"m01":1}'`, nil, false},
		// What a function does to its caller, and what stays in a subshell.
		{"a function redefined in a subshell", "f() { printf '{\"m01\":1}'; }\n( f() { printf '{\"m02\":1}'; } )\nf\nprintf '{\"m03\":1}'", nil, false},
		{"a function defined in a subshell only", "( inner() { printf '{\"m01\":1}'; } )\ninner\nprintf '{\"m02\":1}'", nil, false},
		{"a definition run in the background defines nothing", "f() { printf '{\"m01\":1}'; } & wait\nf", nil, false},
		{"a return ends the body's path, not the caller's", "emit() { printf '{\"m01\":1}'; return; printf '{\"m02\":1}'; }\nemit\nprintf '{\"m03\":1}'", nil, false},
		{"a return before the body's print", "emit() { return; printf '{\"m01\":1}'; }\nemit\nprintf '{\"m02\":1}'", nil, false},
		{"an exit some runs take", `if [ "$X" = a ]; then exit 0; fi; printf '{"m01":1}'`, []string{"a", "b"}, false},
		{"an exit some clauses take, the others all end the shell", `case "$X" in a) exit 0;; *) exec true;; esac; printf '{"m01":1}'`, []string{"a", "b"}, false},
		{"a case inside a redirected subshell", `( case "$X" in a) printf '{"m01":1}';; esac ) >f; printf '{"m02":1}'`, []string{"a", "b"}, false},
		{"a loop over a quoted expansion runs once", `for f in "$X"; do exit 0; done; printf '{"m01":1}'`, []string{"a", "b"}, false},
		{"a moved stdout some branches take", `if [ "$X" = a ]; then exec >g; fi; printf '{"m01":1}'`, []string{"a", "b"}, false},
		{"exit as a pipeline's first stage ends that stage alone", `exit | cat; printf '{"m01":1}'`, nil, false},
		// The declared limits: bash's stdout carries more than the reading
		// names, and the reading must still name nothing bash did not print.
		{"piped on through cat", `printf '{"m01":1}' | cat`, nil, true},
		{"piped on through tee", `printf '{"m01":1}' | tee log`, nil, true},
		{"a brace group piped", "{ printf '{\"m01\":1}'; } | cat\nprintf '{\"m02\":1}'", nil, true},
		{"a function called in a pipe", "emit() { printf '{\"m01\":1}'; }\nemit | cat\nprintf '{\"m02\":1}'", nil, true},
		{"a saved descriptor", "exec 3>&1\nprintf '{\"m01\":1}' >&3", nil, true},
		{"process substitution", `printf '{"m01":1}' > >(cat)`, nil, true},
	} {
		p := p
		t.Run(p.name, func(t *testing.T) {
			if !hasPython && strings.Contains(p.src, "python3") {
				t.Skipf("python3 not on PATH")
			}
			if !hasJQ && strings.Contains(p.src, "jq ") {
				t.Skipf("jq not on PATH")
			}
			dir := t.TempDir()
			runs := p.runs
			if len(runs) == 0 {
				runs = []string{""}
			}
			bashSet := map[string]bool{}
			for _, x := range runs {
				for _, m := range bashStdoutMarkers(t, dir, p.src, x) {
					bashSet[m] = true
				}
			}
			var want []string
			for m := range bashSet {
				want = append(want, m)
			}
			sort.Strings(want)
			got := readStdoutMarkers(p.src)
			named, missed := "", ""
			for _, m := range got {
				if !bashSet[m] {
					named += " " + m
				}
			}
			if !p.limit {
				for m := range bashSet {
					if !slices.Contains(got, m) {
						missed += " " + m
					}
				}
			}
			if named != "" || missed != "" {
				t.Errorf("bash's stdout %v, the reading %v: named by the reading and never printed:%s; printed and never read:%s | %s",
					want, got, named, missed, strings.ReplaceAll(p.src, "\n", "⏎"))
			}
		})
	}
}

// TestDollarQuotedWordsAgreeWithBash hands bash and the reading the same
// `$'…'` word and requires the same bytes. The escapes are bash's to define:
// an earlier hand-written pin was wrong about `\q`, which bash keeps whole.
// A NUL byte ends what bash's builtin printf hands over (`$'a\0b'` prints
// `a`), so the reading is compared up to its first NUL.
func TestDollarQuotedWordsAgreeWithBash(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skipf("bash not on PATH")
	}
	for _, body := range []string{
		`a`, `é`, `\n`, `\t`, `\r`, `\a`, `\b`, `\f`, `\v`, `\e`, `\E`, `\\`, `\'`, `\"`, `\?`,
		`\q`, `\;`, `\x`, `\ `, `\-`, `\z\Z`, `\_`, `\8`, `\9`, `\é`,
		`\x41`, `\x4`, `\xzz`, `\x4g`, `\xff`, `\xFF`, `\x7f`, `\x00`,
		`\101`, `\1`, `\7`, `\777`, `\400`, `\0`, `\08`, `\1234`, `\7777`,
		`\cA`, `\ca`, `\c?`, `\cz`, `\c1`, `\c\\`, `\c`, `\c\'`, `\c"`, `\c$`,
		`\c\z`, `\c\\z`, `\c\\\z`, `\c\n`, `\c\\n`, `\c\\\n`, `\c\\x41`, `\c\\`, `\cA\x41`, `\ca\\n`,
		`\u0041`, `\u041`, `\u4`, `\u`, `\uzzzz`, `\uFFFD`, `\uD800`, `\u00000041`,
		`\U00000041`, `\U41`, `\U0001F600`, `\U`, `\Uzz`, `\U00110000`, `\U0010FFFF`,
		`\U00200000`, `\U04000000`, `\U7FFFFFFF`, `\U80000000`, `\UFFFFFFFF`, `\U0000000001`,
		`x\ny\qz`, `it\'s`, `\\n`,
		"\n", "\\\n",
	} {
		body := body
		t.Run(body, func(t *testing.T) {
			src := "printf '%s' $'" + body + "'"
			c := exec.Command("bash", "-c", src)
			var stdout, stderr bytes.Buffer
			c.Stdout, c.Stderr = &stdout, &stderr
			if err := c.Run(); err != nil && stderr.Len() > 0 {
				t.Skipf("bash refuses the word %q: %v %s", body, err, stderr.String())
			}
			cmds := shellCommands(src)
			if len(cmds) != 1 || len(cmds[0].argv) != 3 {
				t.Fatalf("the reading splits the word: %+v", wordTexts(cmds[0].argv))
			}
			got, _, _ := strings.Cut(cmds[0].argv[2].text, "\x00")
			if got != stdout.String() {
				t.Errorf("$'%s': bash hands %q, the reading %q", body, stdout.String(), got)
			}
		})
	}
}
