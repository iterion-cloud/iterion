package catalogcorpus

import (
	"encoding/json"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
)

// The reading behind TestCatalogToolRecipesPrintTheirDeclaredFields
// (catalog_tool_output_fields_test.go): the objects a recipe hands to its
// stdout, read out of its text. Three families — Python, JavaScript, shell —
// one answer per print site: the keys it names, or why it could not be read.

// printedObject is one place a recipe hands a JSON object to its stdout.
type printedObject struct {
	keys   []string // the object's keys, sorted — set when it was read
	opaque string   // why it could not be read — set when it was not
	site   string   // a short excerpt of the site, for the message
}

// read says whether the object's keys were read.
func (o printedObject) read() bool { return o.opaque == "" }

// missing returns the declared fields the read object does not name — the
// engine's own rule (model.OutputSchemaMismatchFields), read on the keys:
// every declared field is required, and an extra key is ignored.
func (o printedObject) missing(fields []*ir.SchemaField) []string {
	var missing []string
	for _, f := range fields {
		if at := sort.SearchStrings(o.keys, f.Name); at == len(o.keys) || o.keys[at] != f.Name {
			missing = append(missing, f.Name)
		}
	}
	return missing
}

func readObject(keys []string, site string) printedObject {
	sort.Strings(keys)
	return printedObject{keys: keys, site: excerpt(site)}
}

func opaqueObject(why, site string) printedObject {
	return printedObject{opaque: why, site: excerpt(site)}
}

func excerpt(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 120 {
		return s[:120] + "…"
	}
	return s
}

// printedObjects reads the objects a tool recipe hands to its stdout.
func printedObjects(body string, kind ir.ToolRecipeKind, language string) []printedObject {
	if kind == ir.ToolRecipeScript {
		switch language {
		case "", "sh", "bash", "shell", "zsh":
		case "py", "python", "python3":
			return pythonPrintedObjects(body)
		case "js", "javascript", "node", "ts":
			return jsPrintedObjects(body)
		default:
			return nil // an interpreter this reading does not know
		}
	}
	var objs []printedObject
	for _, cmd := range shellCommands(body) {
		objs = append(objs, shellPrintedObjects(cmd, 0)...)
	}
	return objs
}

// ═══ Python and JavaScript ═════════════════════════════════════════════════

// codeCall is a call read out of a Python or JavaScript program.
type codeCall struct {
	name string // the dotted name that was called
	args string // what sits between its parentheses
}

func isIdentStart(c byte) bool {
	return c == '_' || c == '$' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c >= utf8.RuneSelf
}

func isIdentChar(c byte) bool { return isIdentStart(c) || (c >= '0' && c <= '9') }

// codeCalls returns every call of one of names in src, in order. Strings —
// single-, double- and (Python) triple-quoted — and comments are skipped, so
// a call spelled inside a message is not read as a call.
func codeCalls(src string, py bool, names map[string]bool) []codeCall {
	var calls []codeCall
	for i, n := 0, len(src); i < n; {
		c := src[i]
		switch {
		case py && c == '#', !py && strings.HasPrefix(src[i:], "//"):
			j := strings.IndexByte(src[i:], '\n')
			if j < 0 {
				return calls
			}
			i += j
		case !py && strings.HasPrefix(src[i:], "/*"):
			j := strings.Index(src[i+2:], "*/")
			if j < 0 {
				return calls
			}
			i += 2 + j + 2
		case c == '\'', c == '"', (!py && c == '`'):
			i = codeStringEnd(src, i, py)
		case isIdentStart(c):
			j := i + 1
			for j < n && isIdentChar(src[j]) {
				j++
			}
			for j < n-1 && src[j] == '.' && isIdentStart(src[j+1]) {
				j += 2
				for j < n && isIdentChar(src[j]) {
					j++
				}
			}
			name := src[i:j]
			k := j
			for k < n && (src[k] == ' ' || src[k] == '\t' || src[k] == '\n') {
				k++
			}
			if k < n && src[k] == '(' && names[name] {
				calls = append(calls, codeCall{name, callArgs(src, k, py)})
			}
			i = j
		default:
			i++
		}
	}
	return calls
}

// codeStringEnd returns the index just past the string literal that starts at
// src[i]. A quoted literal does not span lines, so a quote that never closes
// ends at its line rather than swallowing the program. A JavaScript template
// literal does span them, and is read to its backtick.
func codeStringEnd(src string, i int, py bool) int {
	q := src[i]
	if !py && q == '`' {
		for j := i + 1; j < len(src); j++ {
			switch src[j] {
			case '\\':
				j++
			case q:
				return j + 1
			}
		}
		return len(src)
	}
	if py && strings.HasPrefix(src[i:], strings.Repeat(string(q), 3)) {
		if j := strings.Index(src[i+3:], strings.Repeat(string(q), 3)); j >= 0 {
			return i + 3 + j + 3
		}
		return len(src)
	}
	for j := i + 1; j < len(src); j++ {
		switch src[j] {
		case '\\':
			j++
		case q:
			return j + 1
		case '\n':
			return j + 1
		}
	}
	return len(src)
}

// codeWalk calls fn for every byte of src, strings and comments skipped,
// with the bracket depth the byte sits at; it stops when fn returns false. An
// opener is reported at the depth outside it, a closer at the depth it
// leaves.
func codeWalk(src string, py bool, fn func(depth, at int) bool) {
	depth := 0
	for i, n := 0, len(src); i < n; {
		c := src[i]
		switch {
		case py && c == '#', !py && strings.HasPrefix(src[i:], "//"):
			j := strings.IndexByte(src[i:], '\n')
			if j < 0 {
				return
			}
			i += j
		case !py && strings.HasPrefix(src[i:], "/*"):
			j := strings.Index(src[i+2:], "*/")
			if j < 0 {
				return
			}
			i += 2 + j + 2
		case c == '\'', c == '"', (!py && c == '`'):
			i = codeStringEnd(src, i, py)
		case c == '(' || c == '[' || c == '{':
			if !fn(depth, i) {
				return
			}
			depth++
			i++
		case c == ')' || c == ']' || c == '}':
			depth--
			if !fn(depth, i) {
				return
			}
			i++
		default:
			if !fn(depth, i) {
				return
			}
			i++
		}
	}
}

// callArgs returns what sits between the brackets of the group that opens
// at src[open] — a call's parentheses, a literal's braces — quotes respected.
func callArgs(src string, open int, py bool) string {
	end := -1 // a bracket that never closes runs to the end
	codeWalk(src[open:], py, func(depth, at int) bool {
		if at > 0 && depth == 0 {
			end = at
			return false
		}
		return true
	})
	if end < 0 {
		return src[open+1:]
	}
	return src[open+1 : open+end]
}

// codeSplit splits an argument list (or a brace body) at its top-level commas.
func codeSplit(src string, py bool) []string {
	var parts []string
	start := 0
	codeWalk(src, py, func(depth, at int) bool {
		if depth == 0 && src[at] == ',' {
			parts = append(parts, src[start:at])
			start = at + 1
		}
		return true
	})
	return append(parts, src[start:])
}

// codeHasTopLevelWord reports whether the identifier word sits at the top
// level of src.
func codeHasTopLevelWord(src string, py bool, word string) bool {
	found := false
	codeWalk(src, py, func(depth, at int) bool {
		if depth > 0 || !isIdentStart(src[at]) {
			return true
		}
		j := at
		for j < len(src) && isIdentChar(src[j]) {
			j++
		}
		if src[at:j] == word {
			found = true
			return false
		}
		return true
	})
	return found
}

// stripComment drops the leading comment lines of an argument, so
// `# why\n{…}` reads as the literal it is.
func stripComment(s string) string {
	for {
		s = strings.TrimLeft(s, " \t\r\n")
		if !strings.HasPrefix(s, "#") {
			return s
		}
		j := strings.IndexByte(s, '\n')
		if j < 0 {
			return ""
		}
		s = s[j+1:]
	}
}

// firstArg returns the first top-level argument of an argument list.
func firstArg(args string, py bool) string {
	return stripComment(codeSplit(args, py)[0])
}

// namesKeyword reports whether one of the arguments is `name=…` — print's
// `file=`, which sends the text to another stream.
func namesKeyword(args []string, name string) bool {
	for _, more := range args {
		more = stripComment(more)
		rest := strings.TrimLeft(strings.TrimPrefix(more, name), " \t")
		if len(more) > len(name) && strings.HasPrefix(rest, "=") && !strings.HasPrefix(rest, "==") {
			return true
		}
	}
	return false
}

var jsAccessor = regexp.MustCompile(`^(?:get|set|async)\s`)

// literalObjectKeys reads the keys of the dict/object literal that starts at
// src's first non-blank byte. ok is false when the literal carries keys this
// reading cannot see — a spread, a comprehension, a computed key.
func literalObjectKeys(src string, py bool) (keys []string, ok bool) {
	s := stripComment(src)
	if !strings.HasPrefix(s, "{") {
		return nil, false
	}
	inside := callArgs(s, 0, py)
	if py && codeHasTopLevelWord(inside, py, "for") {
		return nil, false // a comprehension
	}
	for _, raw := range codeSplit(inside, py) {
		item := strings.TrimSpace(stripComment(raw))
		if item == "" {
			continue
		}
		if strings.HasPrefix(item, "**") || strings.HasPrefix(item, "[") || (!py && (strings.HasPrefix(item, "...") || jsAccessor.MatchString(item))) {
			return nil, false
		}
		key, rest, read := literalKey(item, py)
		if !read || (py && !literalStringKey(item)) {
			return nil, false // a Python key that is not a string literal is computed: `{k: 1}` names the value of k
		}
		switch {
		case strings.HasPrefix(rest, ":"):
		case !py && rest == "" && !jsReserved(key): // shorthand: {a, b}
		default:
			return nil, false
		}
		keys = append(keys, key)
	}
	return keys, true
}

func jsReserved(word string) bool {
	switch word {
	case "true", "false", "null", "async", "static":
		return true
	}
	return false
}

func literalKey(item string, py bool) (key, rest string, ok bool) {
	// a Python prefix (r'', b"", f'') does not change what the key is
	if py && len(item) > 1 && strings.ContainsRune("rbfuRBFU", rune(item[0])) && (item[1] == '\'' || item[1] == '"') {
		item = item[1:]
	}
	if item[0] == '\'' || item[0] == '"' {
		end := codeStringEnd(item, 0, py)
		return unescapeLiteral(item[:end]), strings.TrimLeft(item[end:], " \t\r\n"), true
	}
	if !isIdentStart(item[0]) {
		return "", "", false
	}
	j := 1
	for j < len(item) && isIdentChar(item[j]) {
		j++
	}
	return item[:j], strings.TrimLeft(item[j:], " \t\r\n"), true
}

// literalStringKey reports whether a Python dict literal's key is a string
// literal: bare, or under a prefix that keeps its bytes (`r'…'`, `u'…'`). Any
// other key is computed at run time.
func literalStringKey(item string) bool {
	if item == "" {
		return false
	}
	if item[0] == '\'' || item[0] == '"' {
		return true
	}
	return len(item) > 1 && (item[1] == '\'' || item[1] == '"') && strings.ContainsAny(item[:1], "ruRU")
}

// plainString reports whether src is a string literal and nothing else, with
// a prefix that keeps its bytes (`r'…'`, `u'…'`) or none: what it prints is
// what it says.
func plainString(src string) (string, bool) {
	if src == "" {
		return "", false
	}
	if src[0] == '\'' || src[0] == '"' {
		return src, true
	}
	if len(src) > 1 && (src[1] == '\'' || src[1] == '"') && strings.ContainsAny(src[:1], "ruRU") {
		return src[1:], true
	}
	return "", false
}

// unescapeLiteral reads a quoted literal's content: the escapes a key can
// carry, and nothing fancier.
func unescapeLiteral(s string) string {
	body := s[1 : len(s)-1]
	if !strings.ContainsRune(body, '\\') {
		return body
	}
	var b strings.Builder
	for i := 0; i < len(body); i++ {
		if body[i] != '\\' || i+1 >= len(body) {
			b.WriteByte(body[i])
			continue
		}
		i++
		switch body[i] {
		case 'n':
			b.WriteByte('\n')
		case 't':
			b.WriteByte('\t')
		case 'r':
			b.WriteByte('\r')
		case 'u':
			if r, err := strconv.ParseUint(body[i+1:min(i+5, len(body))], 16, 32); err == nil && i+4 < len(body) {
				b.WriteRune(rune(r))
				i += 4
			} else {
				b.WriteString("\\u")
			}
		default:
			b.WriteByte(body[i])
		}
	}
	return b.String()
}

// dictCallKeys reads the keyword names of a Python dict(…) call.
func dictCallKeys(args string) (keys []string, ok bool) {
	for _, raw := range codeSplit(args, true) {
		key, rest, read := literalKey(strings.TrimSpace(stripComment(raw)), true)
		if !read || !strings.HasPrefix(rest, "=") || strings.HasPrefix(rest, "==") {
			return nil, false // a positional or **argument: keys this reading cannot see
		}
		keys = append(keys, key)
	}
	return keys, true
}

// pyPrintNames are the calls a shipped recipe writes its answer through.
var pyPrintNames = map[string]bool{"print": true, "sys.stdout.write": true, "L.out": true, "L.refuse": true}

// jsPrintNames are the calls a shipped recipe writes its answer through.
var jsPrintNames = map[string]bool{"console.log": true, "console.info": true, "process.stdout.write": true, "process.stdout.end": true}

// pythonPrintedObjects reads the objects a Python program hands to its stdout.
func pythonPrintedObjects(src string) []printedObject {
	var objs []printedObject
	for _, c := range codeCalls(src, true, pyPrintNames) {
		args := codeSplit(c.args, true)
		if len(args) == 0 || namesKeyword(args[1:], "file") {
			continue // another stream, or nothing: the stdout lint judges it
		}
		first := firstArg(c.args, true)
		if c.name != "L.out" && c.name != "L.refuse" {
			if lit, isString := plainString(first); isString && len(codeSplit(c.args, true)) == 1 {
				// the text itself: `print('{"a": 1}')`
				if keys, ok := literalObjectKeys(unescapeLiteral(lit), true); ok {
					objs = append(objs, readObject(keys, c.name+"("+first))
					continue
				}
			}
			if !strings.HasPrefix(first, "json.dumps(") {
				objs = append(objs, opaqueObject("print() does not hand json.dumps an object literal", c.name+"("+first))
				continue
			}
			first = firstArg(callArgs(first, len("json.dumps(")-1, true), true)
		}
		objs = append(objs, codeObject(first, true, c.name+"("+first))
	}
	return objs
}

// jsPrintedObjects reads the objects a JavaScript program hands to its stdout.
func jsPrintedObjects(src string) []printedObject {
	var objs []printedObject
	for _, c := range codeCalls(src, false, jsPrintNames) {
		if strings.TrimSpace(c.args) == "" {
			continue
		}
		first := firstArg(c.args, false)
		if lit, isString := plainString(first); isString && len(codeSplit(c.args, false)) == 1 {
			// the text itself: `console.log('{"a": 1}')`
			if keys, ok := literalObjectKeys(unescapeLiteral(lit), false); ok {
				objs = append(objs, readObject(keys, c.name+"("+first))
				continue
			}
		}
		if !strings.HasPrefix(first, "JSON.stringify(") {
			objs = append(objs, opaqueObject("the call does not hand JSON.stringify an object literal", c.name+"("+first))
			continue
		}
		first = firstArg(callArgs(first, len("JSON.stringify(")-1, false), false)
		objs = append(objs, codeObject(first, false, c.name+"("+first))
	}
	return objs
}

// codeObject reads the argument a print hands to json.dumps/JSON.stringify,
// or the object L.out prints.
func codeObject(arg string, py bool, site string) printedObject {
	arg = stripComment(arg)
	if py && strings.HasPrefix(arg, "dict(") {
		if keys, ok := dictCallKeys(callArgs(arg, len("dict(")-1, true)); ok {
			return readObject(keys, site)
		}
		return opaqueObject("a dict(…) whose keys this reading cannot see", site)
	}
	if !strings.HasPrefix(arg, "{") {
		return opaqueObject("an object built before it is printed", site)
	}
	if keys, ok := literalObjectKeys(arg, py); ok {
		return readObject(keys, site)
	}
	return opaqueObject("a literal whose keys this reading cannot see", site)
}

// ═══ Shell ═══════════════════════════════════════════════════════════════

type shToken struct {
	text     string // the word with its quotes resolved
	expanded bool   // it carried an expansion: its value is not the literal
}

// shellCommand is one simple command of a shell program.
type shellCommand struct {
	argv   []shToken
	stdout bool // what it prints reaches the recipe's stdout
}

// shellCommands reads a shell program's simple commands.
func shellCommands(src string) []shellCommand {
	var out []shellCommand
	shellRead(src, shellFlow{on: true}, &out, map[string]shellFunc{}, 0)
	return out
}

func isBlank(c byte) bool { return c == ' ' || c == '\t' || c == '\r' }

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

// isWordEnd reports whether c ends a word outside quotes.
func isWordEnd(c byte) bool {
	return isBlank(c) || c == '\n' || c == '|' || c == '&' || c == ';' || c == '(' || c == ')' || c == '<' || c == '>'
}

// shellFunc is a function a program defines: its body, and what the stdout
// redirection of its definition does to every call — bash applies it each
// time. redirected: it takes stdout somewhere else, so no call prints to the
// recipe's; restores: bash puts the caller's stdout back when the call
// returns, so an `exec >g` in the body reaches no further than the call.
type shellFunc struct {
	body       string
	redirected bool
	restores   bool
	certain    bool // defined on every path that reaches a later call: false once the branch, the loop body or the list's right-hand side that defined it is over
}

// snapshotFuncs is the function table a conditional construct begins with:
// its next branches start from it. Nothing is copied for no function.
func snapshotFuncs(funcs map[string]shellFunc) map[string]shellFunc {
	if len(funcs) == 0 {
		return nil // restoreFuncs to nothing clears the table, as to an empty one
	}
	return cloneFuncs(funcs)
}

// cloneFuncs is a function table a subshell may define in without the
// definition reaching the shell that spawned it.
func cloneFuncs(funcs map[string]shellFunc) map[string]shellFunc {
	out := make(map[string]shellFunc, len(funcs))
	for k, v := range funcs {
		out[k] = v
	}
	return out
}

// restoreFuncs puts back what definitions changed since before: a
// pipeline's stage and a background list define their functions in a
// subshell, where they stay.
func restoreFuncs(funcs, before map[string]shellFunc) {
	for k, v := range funcs {
		if w, ok := before[k]; !ok {
			delete(funcs, k)
		} else if w != v {
			funcs[k] = w
		}
	}
}

// carry hands a list that ends — a group's, a branch's, a clause's — what it
// touched to the list around it: a function defined in a subshell of the
// outer list's (a background list, a pipeline's stage) is the outer list's
// to put back. The table before is the inner one's where the outer list had
// recorded none: nothing was defined in it before.
func carry(outer *listState, inner listState) {
	if !outer.segTouched && inner.segTouched {
		outer.segBefore, outer.segTouched = inner.segBefore, true
	}
	if !outer.listTouched && inner.listTouched {
		outer.listBefore, outer.listTouched = inner.listBefore, true
	}
}

// funcCapture is a function's body being skipped over where it is defined:
// nothing in it runs there. It is read where it is called (shellRead's
// default branch). The bodies nest — a function defined inside one — and
// only the outermost is stored where it stands: an inner one is defined
// when the outer's body runs, and is stored when that body is read.
type funcCapture struct {
	name      string
	depth     int // how many groups were open outside the body
	start     int // where its commands begin in the list: they are dropped
	bodyStart int
}

// stop is how a shell stopped running what follows a point of its program.
type stop int

const (
	runs     stop = iota // nothing stopped it
	returned             // a `return`: the function's caller runs on
	exited               // `exit`, or an `exec cmd`: nothing of this shell runs on
)

// shellFlow is what a program did, up to a point, to the shell that runs
// it — as far as what reaches the recipe's stdout goes: on, the shell's
// stdout is still the recipe's; stop, whether and how it stopped running
// what follows.
//
// The reading follows every path a program may take — it evaluates no
// condition: a branch no run takes is still read, as a site like any other.
// Where paths meet — the end of an AND-OR list, of an if, a loop or a case —
// the state is join's: stdout is off only where every path arriving there
// turned it off, and the shell ended only where every path ended it. So a
// print is an answer when SOME run can print it to stdout, and none is read
// where no run can: after `if cond; then exec >log; fi`, the answer printed
// next is read; after `if cond; then exit 0; fi`, so is the one after it.
type shellFlow struct {
	on   bool
	stop stop
}

// join is the state where two paths meet. A path that stopped — a `return`,
// an `exit` — does not arrive: it neither keeps stdout on nor ends the
// program for the paths that do. Where every path stopped, so did the shell
// at that point.
func (a shellFlow) join(b shellFlow) shellFlow {
	switch {
	case a.stop != runs && b.stop != runs:
		return shellFlow{stop: exited}
	case a.stop != runs:
		return b
	case b.stop != runs:
		return a
	}
	return shellFlow{on: a.on || b.on, stop: runs}
}

// meet folds a path's state into the paths met so far.
func meet(acc shellFlow, any bool, s shellFlow) (shellFlow, bool) {
	if !any {
		return s, true
	}
	return acc.join(s), true
}

// finish is the state a function's body, or a program, leaves its caller
// in: a path that returned hands the caller the stdout it had there; one
// that ended the shell does so for the caller only where every path did.
func finish(flow shellFlow, retSeen, retOn bool) shellFlow {
	if flow.stop == runs || retSeen {
		return shellFlow{on: flow.stop == runs && flow.on || retOn}
	}
	return shellFlow{stop: exited}
}

// listState is the AND-OR list being read: where it began, the paths that
// have reached its end so far, and the segment (one pipeline) being read —
// with the state it began in, which is the one it ends in when it ran in a
// subshell, as every stage of a pipeline does: what it moved or ended
// stays there, and so do the functions it defined.
type listState struct {
	start    shellFlow
	acc      shellFlow
	any      bool
	segStart shellFlow
	segStage bool // the segment is a pipeline's stage: its end state is its start
	// The function table before a definition was read in the segment, and
	// before the first in the list: known only once one is (touched), so
	// that a program without functions copies nothing.
	segBefore, listBefore   map[string]shellFunc
	segTouched, listTouched bool
	// An AND-OR list: the table before its right-hand side, where a function
	// defined on one outcome of the last is defined on some paths only.
	joined    bool
	rhsBefore map[string]shellFunc
}

// groupFrame is a compound command read in place — a `{…}` group, a loop, a
// conditional, a case, a function's definition: where its commands begin in
// the list (a redirection written after it is its), the state it began in
// (its own redirection is undone when it ends), and the list around it,
// which its own lists must not disturb. The paths through it — the branches
// of an if, the clauses of a case, the body of a loop read once — meet in
// acc at its end.
type groupFrame struct {
	start    int
	entry    shellFlow
	outer    listState
	kind     string    // "", "if", "for", "while", "until", "case"
	fall     shellFlow // after the last condition: the path that took no branch
	acc      shellFlow
	any      bool
	clauses  int  // a case's clauses begun
	catchAll bool // one of them is `*)`: no value takes the path no clause names
	hasElse  bool // an if's last condition leads to no branch only without one
	// The function table the construct began with, and the functions its
	// branches defined: a branch runs alone, so the next one starts without
	// them, and after the construct they stand on some paths only.
	entryFuncs map[string]shellFunc
	defined    map[string]shellFunc
	listed     bool // a `for` with an `in`: its list follows
	empty      bool // every word of that list so far may expand to nothing
	runs       bool // read at `do`: the list cannot be empty, so the body runs
}

// shellRead walks a shell program and appends each simple command, with
// whether its stdout is the program's own: a command inside `$(…)`, piped
// into another, or redirected to a file or to stderr does not answer.
//
// It returns the state the program leaves its shell in (shellFlow): a bare
// `exec >file` moves the shell's stdout from here on; `exec cmd` and `exit`
// end it — a subshell's, a pipeline stage's or a background job's ends that
// subshell alone, so nothing of theirs flows out, no more than a function
// they define; a `return` ends the function's body alone. A function's body
// is read where it is called, and what it does to its caller's shell flows
// on from the call — unless the call, or its definition, carries a stdout
// redirection, which bash undoes when the call returns, as it undoes a
// group's, a loop's or a conditional's own.
//
// A redirection written after a group `{…}`, a subshell, a loop or a
// conditional (`done`, `fi`, `esac`), a function's definition or a call is
// read by the next token, so it is applied to what preceded it: the commands
// since that one opened. A pipe after any of them pipes what it printed.
//
// Not modelled, and read as if it changed nothing: a descriptor saved and
// restored through another (`exec 3>&1`, then `exec >&3`; `2>&1 >f 1>&2`),
// and what stderr becomes — a print sent to stderr is not an answer, even
// where a later `2>&1` would bring it back; `break` and `continue`; a loop
// whose body may not run — a `while`, a `select` (whose menu reads stdin the
// reading cannot see, and whose body is read like any loop's), or a `for`
// whose every word is an unquoted expansion: the state after it meets the
// state before its body.
// No status is evaluated, and conditions are read as independent: `printf …
// && exit` is a path that may not exit, and two conditions on one variable
// are not correlated. A function redefined along the way is read as its
// latest definition before the call — and one defined on a conditional path
// (a branch, a loop body that may not run, the right-hand side of an AND-OR
// list) is defined on some paths only once that path is over: the branches
// after it start without it, and a later call reads as one that may find
// nothing, the shell running on. A definition written as a condition
// (`if f() { …; }; then`) is not modelled.
//
// TestTheShellReadingAgreesWithBash runs bash on the same programs and
// holds this reading to its stdout; TestTheShellReadingHoldsOnGeneratedPrograms
// composes programs at random from these constructs and holds it too.
func shellRead(src string, in shellFlow, out *[]shellCommand, funcs map[string]shellFunc, depth int) shellFlow {
	i, n := 0, len(src)
	var argv []shToken
	var heredocs []string
	lastWordEnd := -1
	cmdPos := true      // the next word starts a command
	stdoutHere := true  // this command's own stdout is not redirected off the recipe's
	piped := false      // a `|` follows: another stage decides what reaches stdout
	listMode := false   // a for/case/[[ list: its words are not commands
	pattern := false    // a case clause's pattern list
	clause := 0         // inside case … esac
	timeOption := false // the word after `time` is its option, not a command
	flow := in          // the state the shell is in on the path being read
	list := listState{start: in, segStart: in}
	// deferred: a group, a subshell or a call just closed here, in the state
	// deferredAt — a redirection read next is its own
	deferred, deferredAt := -1, in
	defPending := "" // a function's definition just closed: a redirection read next is the definition's
	defName := ""    // `name()` was read: the `{…}` that follows is its body
	var captures []funcCapture
	groups := []groupFrame{}
	retSeen, retOn := false, false // a `return` was read on a live path, and whether stdout was on there

	// touch remembers the function table before a definition is stored, or
	// a body that may store one is read: a segment or a list that turns out
	// to run in a subshell puts it back.
	touch := func() {
		if !list.segTouched {
			list.segBefore, list.segTouched = cloneFuncs(funcs), true
		}
		if !list.listTouched {
			list.listBefore, list.listTouched = cloneFuncs(funcs), true
		}
	}
	flush := func() {
		// Nothing runs where a function is defined: its body is read at
		// its calls.
		live := flow.on && flow.stop == runs // read before the command's own effect on the shell
		if len(argv) > 0 && len(captures) == 0 && flow.stop == runs {
			switch {
			case argv[0].text == "exec" && len(argv) > 1:
				flow.stop = exited // `exec cmd` replaces the shell
			case argv[0].text == "exit":
				flow.stop = exited
			case argv[0].text == "return" && depth > 0:
				flow.stop = returned
				retSeen, retOn = true, retOn || flow.on
			case argv[0].text == "exec" && !stdoutHere:
				// `exec >file` names no command: its redirection is the
				// shell's own from here on (`exec >&1` moves nothing)
				flow.on = false
			}
		}
		if len(argv) > 0 {
			*out = append(*out, shellCommand{argv: argv, stdout: live && stdoutHere && !piped})
		}
		argv, stdoutHere, piped = nil, true, false
	}
	// endSegment folds the segment just read into its list's paths: a
	// pipeline's stage ends where it began, and keeps its functions.
	endSegment := func() {
		end := flow
		if list.segStage {
			end = list.segStart
			if list.segTouched {
				restoreFuncs(funcs, list.segBefore)
			}
		}
		list.acc, list.any = meet(list.acc, list.any, end)
		list.segStart, list.segStage = flow, false
		list.segBefore, list.segTouched = nil, false
	}
	// operator joins the paths of an AND-OR list at `&&`, `||` or `|` and
	// starts the next segment where they meet.
	operator := func(stage bool) {
		flush()
		list.segStage = stage || list.segStage
		endSegment()
		flow, list.segStart, list.segStage = list.acc, list.acc, stage
		if !stage && !list.joined { // the right-hand side runs on one outcome of the last
			list.rhsBefore, list.joined = snapshotFuncs(funcs), true
		}
	}
	// endList ends the list at `;`, a newline, `&` (the whole list ran in
	// the background: nothing of it flows out, no more than its functions),
	// or a block's keyword.
	// endList ends the list at `;`, a newline, `&` or a block's keyword, and
	// returns it as it stood: the list a construct's close carries from.
	endList := func(background bool) listState {
		flush()
		endSegment()
		flow = list.start
		if list.any && !background {
			flow = list.acc
		}
		if background && list.listTouched {
			restoreFuncs(funcs, list.listBefore)
		}
		if list.joined {
			for name, fn := range funcs {
				if before, ok := list.rhsBefore[name]; !ok || before != fn {
					fn.certain = false // defined on one outcome of the last only
					funcs[name] = fn
				}
			}
		}
		ended := list
		list = listState{start: flow, segStart: flow}
		if len(groups) > 0 { // inside a construct: a later list of its may end backgrounded, with the whole
			if !list.listTouched && ended.listTouched {
				list.listBefore, list.listTouched = ended.listBefore, true
			}
		}
		return ended
	}
	terminate := func(background bool) {
		endList(background)
		cmdPos, listMode, timeOption, deferred, defPending, defName = true, false, false, -1, "", ""
	}
	// offStdout moves what was printed since `since` off the recipe's stdout.
	offStdout := func(since int) {
		for k := since; k < len(*out); k++ {
			(*out)[k].stdout = false
		}
	}
	// closeGroup ends the compound command whose frame is f, its paths met
	// in flow: the list around it is back — carrying what the group's own
	// lists touched — and a redirection read next is its own.
	closeGroup := func(f *groupFrame, flowAfter shellFlow, inner listState) {
		list, flow = f.outer, flowAfter
		carry(&list, inner)
		deferred, deferredAt = f.start, f.entry
	}
	// closeBranch ends a branch of an if, a clause of a case, the body of a
	// loop that may not have run: the functions defined there are the
	// construct's to put back as uncertain, and the next branch starts from
	// the table the construct began with — on its path, they did not run.
	closeBranch := func(f *groupFrame) {
		for name, fn := range funcs {
			if before, ok := f.entryFuncs[name]; !ok || before != fn {
				if f.defined == nil {
					f.defined = map[string]shellFunc{}
				}
				f.defined[name] = fn
			}
		}
		restoreFuncs(funcs, f.entryFuncs)
	}
	// closeConditional ends the construct: its branches' functions are
	// defined on some paths only.
	closeConditional := func(f *groupFrame) {
		for name, fn := range f.defined {
			fn.certain = false
			funcs[name] = fn
		}
	}
	// redirect applies a redirection of stdout read after a command, a
	// group, a subshell, a block, a call or a definition. One that moves
	// stdout off the recipe's takes the command's own prints with it — and
	// a construct's: the first such redirection of a construct turns its
	// prints off for good.
	//
	// bash saves the shell's stdout before a construct's redirections and
	// puts it back when the construct ends — only where one of them takes
	// stdout somewhere: `>f`, `>&2`, `>/dev/stdout` (which moves nothing the
	// reading can see) do, and what the construct did to the shell's stdout,
	// an `exec >g`, is undone with them. `>&1` does not: a duplication of
	// stdout onto itself, bash applies it without a save (`savesStdout`), and
	// the `exec >g` stays.
	redirect := func(tok, target string) {
		if !touchesStdout(tok) {
			return
		}
		moves, saves := redirectsStdout(tok, target), savesStdout(tok, target)
		switch {
		case deferred < 0:
			stdoutHere = !moves
		case saves:
			if moves {
				offStdout(deferred)
			}
			flow.on = deferredAt.on
		}
		if f, ok := funcs[defPending]; ok {
			f.redirected, f.restores = f.redirected || moves, f.restores || saves
			funcs[defPending] = f
		}
	}
	// clauseStart begins a case clause's commands: the clause before it
	// ended, its paths met; the clause starts where the case did, and so
	// does its list. catchAll: the clause's pattern is `*)`.
	clauseStart := func(catchAll bool) {
		inner := endList(false)
		deferred, defPending = -1, ""
		if len(groups) == 0 {
			return
		}
		f := &groups[len(groups)-1]
		carry(&f.outer, inner) // the clause's list ends: what it touched is the case's
		if f.clauses > 0 {
			closeBranch(f) // the next clause runs where the last did not
			f.acc, f.any = meet(f.acc, f.any, flow)
		}
		f.clauses++
		f.catchAll = f.catchAll || catchAll
		flow = f.entry
		list = listState{start: flow, segStart: flow}
	}

	for i < n {
		c := src[i]
		switch {
		case isBlank(c):
			i++
		case c == '\\' && i+1 < n && src[i+1] == '\n':
			i += 2 // a line continuation
		case c == '\n':
			terminate(false)
			i++
			for _, delim := range heredocs {
				i = skipHeredoc(src, i, delim)
			}
			heredocs, lastWordEnd = nil, -1
		case c == '#': // at a word's start, a comment runs to the line's end
			if j := strings.IndexByte(src[i:], '\n'); j < 0 {
				i = n
			} else {
				i += j
			}
		case c == '(':
			// `name()` — a function's header. A `{…}` body is skipped over
			// here and read where the function is called.
			if lastWordEnd >= 0 && onlyBlanks(src[lastWordEnd:i]) && (len(argv) == 1 || defName != "") {
				if j := skipBlanks(src, i+1); j < n && src[j] == ')' {
					if k := skipBlanks(src, j+1); k < n && src[k] == '{' && (k+1 >= n || isWordEnd(src[k+1])) {
						if defName == "" {
							defName = argv[0].text
						}
						argv, stdoutHere, piped = nil, true, false
						i, lastWordEnd, cmdPos = j+1, -1, true
						continue
					}
					// another body shape: read where it stands
					flush()
					defName = ""
					i, lastWordEnd, cmdPos = j+1, -1, true
					continue
				}
			}
			if clause > 0 && (listMode || pattern) {
				// a case clause's pattern may open with a parenthesis —
				// `in (a|b) cmd` — and closes with its own; its commands follow
				i = subshellEnd(src, i)
				clauseStart(false)
				pattern, listMode, cmdPos, lastWordEnd = false, false, true, -1
				continue
			}
			// a subshell: nothing of its shell flows out, and a function it
			// defines is its own
			end := subshellEnd(src, i)
			start := len(*out)
			shellRead(src[i+1:end-1], shellFlow{on: flow.on && stdoutHere && !piped, stop: flow.stop}, out, cloneFuncs(funcs), depth)
			i, lastWordEnd, cmdPos, deferred, defPending, deferredAt = end, -1, true, start, "", flow
		case c == ')':
			if clause > 0 { // a case clause's pattern list ends; its commands follow
				clauseStart(i > 0 && src[i-1] == '*')
				pattern, listMode, cmdPos, i = false, false, true, i+1
				continue
			}
			flush()
			return finish(flow, retSeen, retOn)
		case (c == '{' || c == '}') && (i+1 >= n || isWordEnd(src[i+1])):
			if c == '{' {
				groups = append(groups, groupFrame{start: len(*out), entry: flow, outer: list, fall: flow})
				list = listState{start: flow, segStart: flow}
				if defName != "" {
					captures = append(captures, funcCapture{name: defName, depth: len(groups) - 1, start: len(*out), bodyStart: i})
					defName = ""
				}
			} else {
				if len(groups) == 0 {
					terminate(false)
				} else {
					f := groups[len(groups)-1]
					groups = groups[:len(groups)-1]
					inner := endList(false)
					if len(captures) > 0 && len(groups) == captures[len(captures)-1].depth {
						// the function's body closes: nothing in it ran here, and
						// a redirection after the definition is every call's
						c := captures[len(captures)-1]
						captures = captures[:len(captures)-1]
						*out = (*out)[:c.start]
						closeGroup(&f, f.entry, inner)
						if len(captures) == 0 { // not inside another body: it is this shell's definition
							touch() // a list that runs in a subshell defines nothing
							funcs[c.name] = shellFunc{body: src[c.bodyStart : i+1], certain: true}
						}
						defPending = c.name
					} else {
						closeGroup(&f, flow, inner)
					}
				}
			}
			cmdPos, i, lastWordEnd = true, i+1, -1
		case c == '|' || c == '&' || c == ';' || c == '<' || c == '>' || (isDigit(c) && i+1 < n && (src[i+1] == '<' || src[i+1] == '>')):
			tok, next := shellOperator(src, i)
			switch {
			case strings.Contains(tok, "<<") && !strings.Contains(tok, "<<<"):
				delim, after := nextWord(src, next)
				heredocs = append(heredocs, delim.text)
				i = after
			case strings.ContainsAny(tok, "<>"):
				i = next
				target := ""
				if attachedTarget(tok) {
					target = strings.TrimLeft(strings.TrimLeft(tok, "0123456789"), "<>&")
				} else if next < n && src[next] == '(' && (strings.HasSuffix(tok, "<") || strings.HasSuffix(tok, ">")) && !strings.Contains(tok, "<<") {
					// a process substitution, `<(cmd)` or `>(cmd)`: what it
					// prints is the outer command's to read or to drop — not read
					end := subshellEnd(src, next)
					shellRead(src[next+1:end-1], shellFlow{}, out, cloneFuncs(funcs), depth)
					i, lastWordEnd = end, -1
					continue
				} else if !strings.HasSuffix(tok, "-") {
					w, after := nextWord(src, next)
					target, i = w.text, after
				}
				redirect(tok, target)
				// The construct the redirections belong to stays in sight:
				// `} 2>&1 >f` is one redirection list, read token by token.
				lastWordEnd = -1
				continue
			case tok == "|" || tok == "|&":
				piped = true
				if deferred >= 0 {
					offStdout(deferred) // a call piped on: what it printed is the next stage's input
				}
				operator(true)
				cmdPos, i = true, next
				deferred, defPending, defName, lastWordEnd = -1, "", "", -1
				continue
			case tok == "&&" || tok == "||":
				operator(false)
				cmdPos, i = true, next
				deferred, defPending, defName, lastWordEnd = -1, "", "", -1
				continue
			case strings.HasPrefix(tok, ";;") && clause > 0:
				// the clause's commands end; what follows is the next
				// clause's pattern (skipped as one, below) or `esac`
				endList(false)
				pattern, cmdPos, i = true, true, next
			case tok == "&":
				terminate(true)
				i = next
			default:
				terminate(false)
				i = next
			}
			deferred, defPending, defName, lastWordEnd = -1, "", "", -1
		default:
			w, next := readShellWord(src, i)
			raw := src[i:next]
			i, lastWordEnd = next, next
			if (listMode || pattern) && w.text != "esac" {
				// a `for`'s list is empty only when every word of it expands
				// to nothing: an unquoted expansion alone can
				if f := lastFrame(groups); listMode && f != nil && f.kind == "for" && f.listed {
					if !w.expanded || strings.ContainsAny(raw, `'"`) {
						f.empty = false
					}
				}
				continue
			}
			switch w.text {
			case "in": // a for/case list runs to its terminator
				listMode = true
				if f := lastFrame(groups); f != nil && f.kind == "for" {
					f.listed, f.empty = true, true // … until its first word; a `for` without `in` names "$@"
				}
				continue
			case "]]":
				listMode = false
				continue
			}
			if !cmdPos {
				if defName == "function" { // the name after the keyword
					defName, cmdPos = w.text, true
					continue
				}
				argv = append(argv, w)
				continue
			}
			if timeOption { // `time -p cmd`: the option is not the command
				timeOption = false
				if strings.HasPrefix(w.text, "-") {
					continue
				}
			}
			deferred, defPending = -1, ""
			switch w.text {
			case "time":
				timeOption = true
			case "!":
			case "function": // `function name {…}`: the name and the body follow
				defName, cmdPos = "function", false
				continue
			case "then", "do":
				inner := endList(false)
				if f := lastFrame(groups); f != nil {
					carry(&f.outer, inner) // the condition's list ends
					f.fall = flow
					f.runs = f.listed && !f.empty
				}
				continue
			case "elif", "else":
				inner := endList(false)
				if len(groups) > 0 {
					f := &groups[len(groups)-1]
					carry(&f.outer, inner) // the branch's list ends
					closeBranch(f)         // this branch runs where the last did not
					f.acc, f.any = meet(f.acc, f.any, flow)
					flow = f.fall // the branch starts where the last condition left
					list = listState{start: flow, segStart: flow}
					f.hasElse = f.hasElse || w.text == "else"
				}
				continue
			case "fi", "done":
				inner := endList(false)
				if len(groups) > 0 {
					f := groups[len(groups)-1]
					groups = groups[:len(groups)-1]
					carry(&f.outer, inner) // the body's list ends
					f.acc, f.any = meet(f.acc, f.any, flow)
					// a loop's body may not have run (a `for` over literal
					// words runs), and an if without an else has the path
					// that took no branch: their state before meets the rest
					if (f.kind != "for" || !f.runs) && (f.kind != "if" || !f.hasElse) {
						f.acc, _ = meet(f.acc, f.any, f.fall)
					}
					// a `for` over words that run defines its functions for
					// good; an if's branch, a loop that may not run, on some paths
					if f.kind != "for" || !f.runs {
						closeBranch(&f)
						closeConditional(&f)
					}
					flow = f.acc
					closeGroup(&f, flow, inner)
				}
			case "esac":
				if clause > 0 {
					clause--
					pattern = false
				}
				inner := endList(false)
				if len(groups) > 0 {
					f := groups[len(groups)-1]
					groups = groups[:len(groups)-1]
					carry(&f.outer, inner) // the last clause's list ends
					if f.clauses > 0 {
						closeBranch(&f)
						closeConditional(&f)
						f.acc, f.any = meet(f.acc, f.any, flow)
					}
					if !f.catchAll {
						f.acc, f.any = meet(f.acc, f.any, f.entry) // the path that matched no clause
					}
					flow = f.acc
					closeGroup(&f, flow, inner)
				}
			case "[[":
				listMode = true
			case "if", "while", "until", "select":
				flush()
				groups = append(groups, groupFrame{start: len(*out), entry: flow, outer: list, kind: w.text, fall: flow, entryFuncs: snapshotFuncs(funcs)})
				list = listState{start: flow, segStart: flow}
				continue
			case "for", "case":
				flush()
				groups = append(groups, groupFrame{start: len(*out), entry: flow, outer: list, kind: w.text, fall: flow, entryFuncs: snapshotFuncs(funcs)})
				if w.text == "case" {
					clause++
				}
				list = listState{start: flow, segStart: flow}
				argv, cmdPos = append(argv, w), false
			default:
				// a call to a function the program defined: its body is read
				// here, under this call's own stdout, and what it does to the
				// shell flows on from the call
				if def, ok := funcs[w.text]; ok && depth < 8 && (next >= n || src[next] != '(') {
					start, at := len(*out), flow
					// The body may define a function: it is this shell's — or this
					// subshell's. Inside a body being skipped over, it is nobody's:
					// the table is a copy, and what the call prints is dropped with
					// the body.
					table := funcs
					if len(captures) > 0 {
						table = cloneFuncs(funcs)
					}
					touch()
					// The body runs under the SHELL's stdout, and its state flows back
					// from it as such; what it prints to the call's own stdout —
					// redirected before the call (`>f emit`), or by the definition —
					// is turned off after, as a redirection read after the call does.
					body := shellRead(def.body, shellFlow{on: at.on, stop: at.stop}, out, table, depth+1)
					if !stdoutHere || def.redirected {
						offStdout(start)
					}
					flow = body
					if def.restores { // the definition's redirection is undone when the call returns
						flow = shellFlow{on: at.on, stop: body.stop}
					}
					if !def.certain {
						// defined on some paths only: where it is not, the call is
						// nothing and the shell runs on as it was. The body's state
						// never says more: its stdout can only be the call's, turned
						// off, and where the body ended, that path does not arrive.
						flow = at
					}
					deferred, deferredAt, cmdPos = start, at, false
					continue
				}
				// `VAR=x cmd …`: the assignment is a prefix, the command follows
				if len(argv) == 0 && isAssignment(w.text) {
					cmdPos = true
					continue
				}
				argv, cmdPos = append(argv, w), false
			}
		}
	}
	endList(false)
	return finish(flow, retSeen, retOn)
}

// onlyBlanks reports whether s is made of blanks alone: a word ended right
// before it.
func onlyBlanks(s string) bool {
	return strings.TrimLeft(s, " \t\r") == ""
}

// lastFrame is the innermost compound command being read, if any.
func lastFrame(groups []groupFrame) *groupFrame {
	if len(groups) == 0 {
		return nil
	}
	return &groups[len(groups)-1]
}

func skipBlanks(src string, i int) int {
	for i < len(src) && (isBlank(src[i]) || src[i] == '\n') {
		i++
	}
	return i
}

func nextWord(src string, i int) (shToken, int) {
	i = skipBlanks(src, i)
	if i >= len(src) {
		return shToken{}, i
	}
	return readShellWord(src, i)
}

// shellOperator reads the operator token that starts at src[i]: a run of
// `<>|&;`, behind an optional descriptor (`2>`, `1>&2`), with an attached
// target (`>&2`, `2>&1`) and the `-` of `<<-`.
func shellOperator(src string, i int) (string, int) {
	j := i
	if isDigit(src[j]) && j+1 < len(src) && (src[j+1] == '<' || src[j+1] == '>') {
		j++
	}
	for j < len(src) && strings.IndexByte("<>|&;", src[j]) >= 0 {
		j++
	}
	if j < len(src) && src[j] == '-' && strings.HasSuffix(src[i:j], "<<") {
		j++
	}
	if j > i && src[j-1] == '&' {
		for j < len(src) && isDigit(src[j]) {
			j++
		}
	}
	return src[i:j], j
}

// attachedTarget reports whether a duplication token carries the descriptor
// it names in itself — `>&2`, `2>&1`, `3>&1` — so that no next word is its
// target. `>& file` and `>&-` do not: one takes the next word, the other
// closes the descriptor.
func attachedTarget(tok string) bool {
	op := strings.TrimLeft(tok, "0123456789")
	digits := strings.TrimRight(op, "0123456789")
	return len(op) > len(digits) && strings.HasSuffix(digits, "&")
}

// touchesStdout reports whether the redirection is stdout's at all — `>f`,
// `>>f`, `>&2`, `&>f`, with no descriptor or `1` — wherever it sends it.
func touchesStdout(tok string) bool {
	_, ok := stdoutRedirection(tok)
	return ok
}

// stdoutRedirection reports whether the redirection is stdout's, and the
// operator behind its descriptor: `>f` is `>`, `>&2` is `>&`, `2>&1` is
// another descriptor's.
func stdoutRedirection(tok string) (op string, ok bool) {
	op = strings.TrimLeft(tok, "0123456789")
	if op == "" || op[0] == '<' {
		return "", false
	}
	if fd := tok[:len(tok)-len(op)]; fd != "" && fd != "1" {
		return "", false // another descriptor: `2>&1` moves stderr, not stdout
	}
	return strings.TrimRight(op, "0123456789"), true
}

// savesStdout reports whether the redirection makes bash save the shell's
// stdout before a construct (a group, a call, a definition) and put it back
// when it ends: one that takes stdout somewhere — a file, another descriptor
// (`>&2`) — does; `>&1`, a duplication of stdout onto itself, does not, and
// what the construct did to the shell's stdout stays (`{ exec >g; } >&1;
// printf …` prints nothing). Measured on every form in
// TestTheShellReadingAgreesWithBash.
func savesStdout(tok, target string) bool {
	op, ok := stdoutRedirection(tok)
	return ok && (!strings.HasSuffix(op, "&") || target != "1")
}

// redirectsStdout reports whether the redirection takes the command's stdout
// off the recipe's stdout — to a file, or to another descriptor than stdout.
// `/dev/stdout` and its aliases are stdout.
// Not read: a descriptor saved from stdout earlier (`exec 3>&1`, then `>&3`)
// reaches stdout all the same, and is taken for a move.
func redirectsStdout(tok, target string) bool {
	op, ok := stdoutRedirection(tok)
	if !ok || (strings.HasSuffix(op, "&") && target == "1") {
		return false // not stdout's, or `>&1`: it keeps stdout where it was
	}
	if strings.HasSuffix(op, "&") {
		return true
	}
	// a file that IS stdout keeps it there
	return target != "/dev/stdout" && target != "/dev/fd/1" && target != "/proc/self/fd/1"
}

func isAssignment(w string) bool {
	eq := strings.IndexByte(w, '=')
	if eq <= 0 || !isIdentStart(w[0]) {
		return false
	}
	for k := 1; k < eq; k++ {
		if !isIdentChar(w[k]) {
			return false
		}
	}
	return true
}

// readShellWord reads one word starting at src[i], its quotes resolved.
func readShellWord(src string, i int) (shToken, int) {
	var b strings.Builder
	var w shToken
	for i < len(src) && !isWordEnd(src[i]) {
		switch c := src[i]; c {
		case '\'':
			if j := strings.IndexByte(src[i+1:], '\''); j >= 0 {
				b.WriteString(src[i+1 : i+1+j])
				i += j + 2
			} else {
				b.WriteString(src[i+1:])
				i = len(src)
			}
		case '"':
			i++
			for i < len(src) && src[i] != '"' {
				switch src[i] {
				case '\\':
					if i+1 >= len(src) {
						i++
					} else if src[i+1] == '\n' {
						i += 2
					} else {
						switch src[i+1] {
						case '$', '`', '"', '\\':
							b.WriteByte(src[i+1])
						default:
							b.WriteByte('\\')
							b.WriteByte(src[i+1])
						}
						i += 2
					}
				case '$':
					i, w.expanded = skipExpansion(src, i, &b)
				case '`':
					i = backtickEnd(src, i)
					w.expanded = true
				default:
					b.WriteByte(src[i])
					i++
				}
			}
			i++
		case '\\':
			if i+1 < len(src) && src[i+1] != '\n' {
				b.WriteByte(src[i+1])
			}
			i += 2
		case '`':
			i = backtickEnd(src, i)
			w.expanded = true
		case '$':
			if i+1 < len(src) && src[i+1] == '"' {
				i++ // `$"…"` is a double-quoted string the locale may translate: read as one
				continue
			}
			if i+1 < len(src) && src[i+1] == '\'' {
				i = readDollarQuoted(src, i, &b)
				continue
			}
			i, w.expanded = skipExpansion(src, i, &b)
		default:
			b.WriteByte(c)
			i++
		}
	}
	w.text = b.String()
	return w, i
}

// readDollarQuoted reads the `$'…'` (ANSI-C) word that starts at src[i] and
// returns the index just past its closing quote. The escapes are bash's (5.2),
// each answer here measured against it by TestDollarQuotedWordsAgreeWithBash:
// `\n` `\t` `\r` `\a` `\b` `\f` `\v` `\e` `\E`; `\xHH` and up to three octal
// digits, a byte; `\uHHHH` and `\UHHHHHHHH` a code point in UTF-8 — six bytes
// at most, as bash's table predates RFC 3629, a surrogate like any other, and
// a value bash cannot encode is dropped; `\cX`, X masked to five bits (`?` is
// DEL); `\'` `\"` `\\` `\?`. An escape that names nothing is no escape: bash
// keeps its backslash, so `\q` and backslash-newline are two characters each.
// A `\c` that masks a backslash drops one more backslash after it, and still
// escapes a quote — measured, not explained.
func readDollarQuoted(src string, i int, b *strings.Builder) int {
	keep := func(c byte) {
		b.WriteByte('\\')
		b.WriteByte(c)
	}
	for i += 2; i < len(src) && src[i] != '\''; {
		if src[i] != '\\' || i+1 >= len(src) {
			b.WriteByte(src[i])
			i++
			continue
		}
		c := src[i+1]
		i += 2
		switch {
		case c == 'x' || c == 'X':
			value, width := 0, 0
			for width < 2 && i+width < len(src) && isHexDigit(src[i+width]) {
				value, width = value*16+hexDigit(src[i+width]), width+1
			}
			if width == 0 {
				keep(c)
				continue
			}
			i += width
			b.WriteByte(byte(value))
		case c == 'u' || c == 'U':
			digits := 4
			if c == 'U' {
				digits = 8
			}
			value, width := uint32(0), 0
			for width < digits && i+width < len(src) && isHexDigit(src[i+width]) {
				value, width = value*16+uint32(hexDigit(src[i+width])), width+1
			}
			if width == 0 {
				keep(c)
				continue
			}
			i += width
			b.Write(utf8AsBash(value))
		case c == 'c':
			if i >= len(src) || src[i] == '\'' {
				keep(c) // nothing left to mask
				continue
			}
			t := src[i]
			i++
			if t == '?' {
				t = 0x7f
			} else {
				t &= 0x1f
			}
			b.WriteByte(t)
			if t == 0x1c { // a backslash was masked
				if i < len(src) && src[i] == '\\' {
					i++
				} else if i < len(src) && src[i] == '\'' {
					b.WriteByte('\'')
					i++
				}
			}
		case c >= '0' && c <= '7':
			value, width := int(c-'0'), 0
			for width < 2 && i+width < len(src) && src[i+width] >= '0' && src[i+width] <= '7' {
				value, width = value*8+int(src[i+width]-'0'), width+1
			}
			i += width
			b.WriteByte(byte(value))
		default:
			switch c {
			case 'n':
				c = '\n'
			case 't':
				c = '\t'
			case 'r':
				c = '\r'
			case 'a':
				c = '\a'
			case 'b':
				c = '\b'
			case 'f':
				c = '\f'
			case 'v':
				c = '\v'
			case 'e', 'E':
				c = 0x1b
			case '\\', '\'', '"', '?':
			default:
				keep(c)
				continue
			}
			b.WriteByte(c)
		}
	}
	return i + 1
}

// utf8AsBash is a code point as bash writes it: the UTF-8 of before RFC 3629,
// five and six bytes for the planes above U+10FFFF, a surrogate like any
// other value, and nothing above 0x7fffffff.
func utf8AsBash(v uint32) []byte {
	var b [6]byte
	var n int
	switch {
	case v < 0x80:
		b[0], n = byte(v), 1
	case v < 0x800:
		b[0], b[1], n = 0xc0|byte(v>>6), 0x80|byte(v&0x3f), 2
	case v < 0x10000:
		b[0], b[1], b[2], n = 0xe0|byte(v>>12), 0x80|byte((v>>6)&0x3f), 0x80|byte(v&0x3f), 3
	case v < 0x200000:
		b[0], b[1], b[2], b[3], n = 0xf0|byte(v>>18), 0x80|byte((v>>12)&0x3f), 0x80|byte((v>>6)&0x3f), 0x80|byte(v&0x3f), 4
	case v < 0x4000000:
		b[0], b[1], b[2], b[3], b[4], n = 0xf8|byte(v>>24), 0x80|byte((v>>18)&0x3f), 0x80|byte((v>>12)&0x3f), 0x80|byte((v>>6)&0x3f), 0x80|byte(v&0x3f), 5
	case v < 0x80000000:
		b[0], b[1], b[2], b[3], b[4], b[5], n = 0xfc|byte(v>>30), 0x80|byte((v>>24)&0x3f), 0x80|byte((v>>18)&0x3f), 0x80|byte((v>>12)&0x3f), 0x80|byte((v>>6)&0x3f), 0x80|byte(v&0x3f), 6
	}
	return b[:n]
}

func isHexDigit(c byte) bool {
	return isDigit(c) || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

func hexDigit(c byte) int {
	switch {
	case c >= 'a':
		return int(c-'a') + 10
	case c >= 'A':
		return int(c-'A') + 10
	}
	return int(c - '0')
}

// skipExpansion steps over the `$…` that starts at src[i] and returns the
// index just past it, with whether it was an expansion — a lone `$` is a
// literal dollar sign.
func skipExpansion(src string, i int, b *strings.Builder) (int, bool) {
	if i+1 >= len(src) {
		b.WriteByte('$')
		return i + 1, false
	}
	switch src[i+1] {
	case '{':
		depth := 0
		for j := i + 1; j < len(src); j++ {
			switch src[j] {
			case '{':
				depth++
			case '}':
				if depth--; depth == 0 {
					return j + 1, true
				}
			}
		}
		return len(src), true
	case '(':
		return subshellEnd(src, i+1), true
	}
	if isIdentStart(src[i+1]) {
		j := i + 1
		for j < len(src) && isIdentChar(src[j]) {
			j++
		}
		return j, true
	}
	b.WriteByte('$')
	return i + 1, false
}

// backtickEnd returns the index just past the backtick that closes the one at
// src[i].
func backtickEnd(src string, i int) int {
	for j := i + 1; j < len(src); j++ {
		switch src[j] {
		case '\\':
			j++
		case '`':
			return j + 1
		}
	}
	return len(src)
}

// subshellEnd returns the index just past the `)` that closes the `(` at
// src[i], quotes and nested substitutions respected. A `case` clause's
// pattern ends with a `)` of its own (`in a) cmd`), which closes nothing:
// inside a `case … esac`, a `)` counts only when a `(` of the clause's
// commands is open.
func subshellEnd(src string, i int) int {
	depth := 0
	var cases []int // the paren depth where each open `case` began
	word := -1      // where the word being scanned began; -1 between words
	for n := len(src); i < n; {
		c := src[i]
		if isIdentChar(c) {
			if word < 0 {
				word = i
			}
			i++
			continue
		}
		if word >= 0 {
			switch src[word:i] {
			case "case":
				cases = append(cases, depth)
			case "esac":
				if len(cases) > 0 {
					cases = cases[:len(cases)-1]
				}
			}
			word = -1
		}
		switch c {
		case '\'':
			j := strings.IndexByte(src[i+1:], '\'')
			if j < 0 {
				return n
			}
			i += j + 2
		case '"':
			i++
			for i < n && src[i] != '"' {
				switch {
				case src[i] == '\\':
					i += 2
				case src[i] == '$' && i+1 < n && src[i+1] == '(':
					i = subshellEnd(src, i+1)
				case src[i] == '`':
					i = backtickEnd(src, i)
				default:
					i++
				}
			}
			i++
		case '`':
			i = backtickEnd(src, i)
		case '(':
			depth++
			i++
		case ')':
			if len(cases) > 0 && depth == cases[len(cases)-1] {
				i++ // a clause's pattern
				continue
			}
			if depth--; depth == 0 {
				return i + 1
			}
			i++
		default:
			i++
		}
	}
	return len(src)
}

// skipHeredoc returns the index just past the body of a heredoc whose
// delimiter is delim, whose first line starts at src[i].
func skipHeredoc(src string, i int, delim string) int {
	for i < len(src) {
		j := strings.IndexByte(src[i:], '\n')
		if j < 0 {
			return len(src)
		}
		if strings.TrimLeft(src[i:i+j], "\t") == delim {
			return i + j + 1
		}
		i += j + 1
	}
	return len(src)
}

// shellPrintedObjects returns what one command hands to its stdout.
func shellPrintedObjects(cmd shellCommand, depth int) []printedObject {
	argv := cmd.argv
	if len(argv) == 0 || !cmd.stdout || depth > 3 {
		return nil
	}
	switch name := filepath.Base(argv[0].text); name {
	case "env", "exec", "command", "nohup", "builtin", "nice", "timeout", "stdbuf", "sudo", "setsid":
		return shellPrintedObjects(shellCommand{argv: wrapperCommand(name, argv[1:]), stdout: true}, depth+1)
	case "printf":
		// `-v var` assigns to a variable and prints nothing; `--` ends the options
		for rest := argv[1:]; len(rest) > 0 && rest[0].text != "--"; rest = rest[1:] {
			if rest[0].text == "-v" {
				return nil
			}
		}
		if len(argv) > 1 && argv[1].text == "--" {
			argv = argv[1:]
		}
		if len(argv) < 2 {
			return nil
		}
		if !strings.Contains(argv[1].text, "{") && printfConsumes(argv[1].text) {
			// a conversion and no object in the format: the text is an argument's
			// (`printf '%s' '{"a": 1}'`); a format with none prints itself alone
			for _, arg := range argv[2:] {
				if strings.HasPrefix(arg.text, "{") && !arg.expanded {
					return []printedObject{shellObject(arg.text)}
				}
			}
		}
		return []printedObject{shellObject(argv[1].text)}
	case "echo":
		var text []string
		for _, w := range argv[1:] {
			if isEchoFlag(w.text) {
				continue
			}
			text = append(text, w.text)
		}
		return []printedObject{shellObject(strings.Join(text, " "))}
	case "jq":
		filter, ok := jqFilter(argv[1:])
		if !ok {
			return []printedObject{opaqueObject("a jq filter this reading cannot find", strings.Join(wordTexts(argv), " "))}
		}
		if !strings.HasPrefix(filter.text, "{") {
			return []printedObject{opaqueObject("a jq filter that is not an object literal", filter.text)}
		}
		if keys, ok := literalObjectKeys(filter.text, false); ok {
			return []printedObject{readObject(keys, filter.text)}
		}
		return []printedObject{opaqueObject("a jq object whose keys this reading cannot see", filter.text)}
	case "python3", "python":
		return interpreterObjects(argv[1:], 'c', "python", depth)
	case "node", "nodejs":
		return interpreterObjects(argv[1:], 'e', "node", depth)
	case "sh", "bash", "dash", "zsh", "ksh":
		return interpreterObjects(argv[1:], 'c', "shell", depth)
	}
	return nil
}

// wrapperValueOptions are the options of each wrapper that take the next
// word for their value: `env -u VAR cmd`, `nice -n 5 cmd`, `timeout -s K 5
// cmd`, `stdbuf -o L cmd`, `sudo -u user cmd`. A cluster of short options
// carrying one (`sudo -nu user`) is not followed.
var wrapperValueOptions = map[string]map[string]bool{
	"env":     {"-u": true, "-C": true, "--unset": true, "--chdir": true, "-S": true, "--split-string": true},
	"nice":    {"-n": true, "-N": true, "--adjustment": true},
	"timeout": {"-s": true, "--signal": true, "-k": true, "--kill-after": true},
	"stdbuf":  {"-i": true, "-o": true, "-e": true, "--input": true, "--output": true, "--error": true},
	"sudo":    {"-u": true, "-g": true, "-p": true, "-C": true, "-h": true, "-T": true, "-r": true, "-t": true, "-D": true, "-R": true, "-U": true, "-a": true, "-c": true},
}

// wrapperCommand is the command a wrapper runs: its options, their values
// and its `VAR=x` prefixes left out, and `timeout`'s duration with them.
func wrapperCommand(name string, args []shToken) []shToken {
	for len(args) > 0 {
		w := args[0].text
		switch {
		case w == "--":
			return args[1:]
		case isAssignment(w), w == "-":
			args = args[1:]
		case strings.HasPrefix(w, "-"):
			args = args[1:]
			if len(args) > 0 && wrapperValueOptions[name][w] {
				args = args[1:]
			}
		default:
			if name == "timeout" && len(args) > 0 {
				args = args[1:] // the duration
			}
			return args
		}
	}
	return args
}

func isEchoFlag(w string) bool {
	return strings.HasPrefix(w, "-") && strings.Trim(w, "-neE") == ""
}

func wordTexts(argv []shToken) []string {
	texts := make([]string, len(argv))
	for k, w := range argv {
		texts[k] = w.text
	}
	return texts
}

// jqFilter returns a jq invocation's filter: its first argument that is
// neither an option nor what an option takes (`--arg name value`).
func jqFilter(args []shToken) (shToken, bool) {
	takes := map[string]int{"--arg": 2, "--argjson": 2, "--rawfile": 2, "--slurpfile": 2, "--from-file": 1, "-f": 1}
	for k := 0; k < len(args); k++ {
		w := args[k]
		switch {
		case w.text == "--":
			if k+1 < len(args) {
				return args[k+1], true
			}
			return shToken{}, false
		case takes[w.text] > 0:
			k += takes[w.text]
		case strings.HasPrefix(w.text, "-") && w.text != "-":
		default:
			return w, true
		}
	}
	return shToken{}, false
}

// interpreterObjects reads the program an interpreter is given inline (`-c`,
// `-e`). One fed from a file or from stdin is not opened.
func interpreterObjects(args []shToken, flag byte, kind string, depth int) []printedObject {
	for k, w := range args {
		switch {
		case w.text == "-":
			return []printedObject{opaqueObject("a "+kind+" program read from stdin: not opened", kind+" -")}
		case w.text == "--" || isAssignment(w.text):
			continue
		case strings.HasPrefix(w.text, "--"):
			if (kind == "node" && (w.text == "--eval" || w.text == "--print")) && k+1 < len(args) {
				return programObjects(args[k+1].text, kind, depth)
			}
			continue
		case strings.HasPrefix(w.text, "-"):
			if strings.IndexByte(w.text[1:], flag) >= 0 && k+1 < len(args) {
				return programObjects(args[k+1].text, kind, depth)
			}
		default:
			return nil // a script file, a module: a program this reading does not open
		}
	}
	return nil
}

func programObjects(program, kind string, depth int) []printedObject {
	switch kind {
	case "python":
		return pythonPrintedObjects(program)
	case "node":
		return jsPrintedObjects(program)
	}
	var objs []printedObject
	for _, cmd := range shellCommands(program) {
		objs = append(objs, shellPrintedObjects(cmd, depth+1)...)
	}
	return objs
}

// printfConversion is a printf(1) conversion, with its flags, width and
// length modifiers — and `%%`, which is a literal percent sign.
var printfConversion = regexp.MustCompile(`%[#+\- 0']*[0-9]*(?:\.\*)?(?:\.[0-9]+)?(?:hh|h|ll|l|j|z|t|L)?[a-zA-Z%]`)

// printfConsumes reports whether the format has a conversion an argument
// fills — `%s`; `%%` is a literal percent sign.
func printfConsumes(format string) bool {
	for _, m := range printfConversion.FindAllString(format, -1) {
		if m != "%%" {
			return true
		}
	}
	return false
}

// shellObject reads the one JSON object a printf format or an echo argument
// carries, each conversion filled with a value: the keys do not depend on it.
func shellObject(text string) printedObject {
	open, close := strings.IndexByte(text, '{'), strings.LastIndexByte(text, '}')
	if open < 0 || close < open {
		return opaqueObject("no JSON object in what it prints", text)
	}
	body := text[open : close+1]
	for _, fill := range []string{"0", "x"} {
		candidate := printfConversion.ReplaceAllStringFunc(body, func(m string) string {
			if m == "%%" {
				return "%"
			}
			return fill
		})
		var obj map[string]json.RawMessage
		if err := json.Unmarshal([]byte(candidate), &obj); err == nil {
			keys := make([]string, 0, len(obj))
			for k := range obj {
				keys = append(keys, k)
			}
			return readObject(keys, text)
		}
	}
	return opaqueObject("an object this reading cannot parse", text)
}

// The reading's own witnesses: each family on the shape it exists for, and on
// the nearest shape it must leave alone. One entry per object read — its
// keys, or `?` when it could not be — and none for a print that is not the
// recipe's answer.
func TestPrintedObjectsReadTheShapesTheyName(t *testing.T) {
	const shell, script = ir.ToolRecipeShell, ir.ToolRecipeScript
	cases := []struct {
		name, body, language string
		kind                 ir.ToolRecipeKind
		want                 []string
	}{
		{"python: the incident — a refusal omitting a field added later", `print(json.dumps({'passed': False, 'skipped': False, 'exit_code': 5, 'log_tail': 'MASKED EXIT STATUS'}))`, "py", script,
			[]string{"exit_code,log_tail,passed,skipped"}},
		{"python: the same refusal carrying the field", `print(json.dumps({'passed': False, 'skipped': False, 'new_test_code': False, 'exit_code': 5, 'log_tail': 'NET DIRTY'}))`, "py", script,
			[]string{"exit_code,log_tail,new_test_code,passed,skipped"}},
		{"python: a verdict built before it is printed", "report = {'a': 1}\nprint(json.dumps(report))", "py", script,
			[]string{"?"}},
		{"python: a print to another stream is not an answer", `print(json.dumps({'a': 1}), file=sys.stderr)`, "py", script, nil},
		{"python: a call spelled inside a message is not a call", `raise SystemExit('print(json.dumps({"a": 1})) never runs')`, "py", script, nil},
		{"python: a spread", `print(json.dumps({**base, 'a': 1}))`, "py", script, []string{"?"}},
		{"python: a comprehension", `print(json.dumps({k: v for k, v in x.items()}))`, "py", script, []string{"?"}},
		{"python: a nested literal is one object", `print(json.dumps({'a': {'b': 1}, 'c': [1, 2]}))`, "py", script, []string{"a,c"}},
		{"python: dict() keywords", `print(json.dumps(dict(a=1, b=f(x))))`, "py", script, []string{"a,b"}},
		{"python: a triple-quoted string holding a brace", "doc = \"\"\"{\"a\": 1}\"\"\"\nprint(json.dumps({'b': doc}))", "py", script, []string{"b"}},
		{"python: a comment before the literal", "print(json.dumps(\n    # why\n    {'a': 1}))", "py", script, []string{"a"}},
		{"python: rgaa-audit's library prints the object", `L.out({'ok': True})`, "py", script, []string{"ok"}},
		{"javascript: the object", `console.log(JSON.stringify({ok: true, out}))`, "js", script, []string{"ok,out"}},
		{"javascript: a spread", `console.log(JSON.stringify({...base}))`, "js", script, []string{"?"}},
		{"javascript: a text", `console.log('done')`, "js", script, []string{"?"}},
		{"javascript: built before it is printed", "const o = {a: 1}; process.stdout.write(JSON.stringify(o))", "js", script, []string{"?"}},
		{"shell: both exits of a commit are answers", `git -C {{input.ws}} commit -m {{input.msg}} >&2 && if git -C {{input.ws}} diff --cached --quiet; then printf '{"success": true, "output": "nothing to commit"}'; else printf '{"success": true, "output": "committed %s"}' "$SHA"; fi`, "", shell,
			[]string{"output,success", "output,success"}},
		{"shell: a printf captured by a substitution is not an answer", `X=$(printf '{"inner": 1}'); printf '{"outer": "%s"}' "$X"`, "", shell,
			[]string{"outer"}},
		{"shell: a printf piped on is not the answer", `printf '{"a": 1}' | jq .a`, "", shell, []string{"?"}},
		{"shell: a printf sent to stderr", `printf '{"a": 1}' >&2`, "", shell, nil},
		{"shell: an echo", `echo '{"a": true}'`, "", shell, []string{"a"}},
		{"shell: jq's object literal", `jq -n --arg s "$SHA" '{success: true, output: $s}'`, "", shell,
			[]string{"output,success"}},
		{"shell: an embedded python program", "mkdir -p d && OUT=d/x.json python3 -I -c \"\nimport json\nprint(json.dumps({'a': 1}))\n\"", "", shell,
			[]string{"a"}},
		{"shell: an embedded program captured by a substitution", `N=$(python3 -c "print(json.dumps({'inner': 1}))"); printf '{"n": %s}' "$N"`, "", shell,
			[]string{"n"}},
		{"shell: an embedded program written to a file", `python3 -c "print(json.dumps({'x': 1}))" > out.json; printf '{"ok": true}'`, "", shell,
			[]string{"ok"}},
		{"shell: the program a quote cut short — scan_adrs as bash read it", "python3 -I -c \"\nimport json\nprint(json.dumps({'adrs': adrs, 'adrs_index': [f\"{a['x']} {a['y']}\" for a in adrs], 'adr_count': 1}))\n\"", "", shell,
			[]string{"adrs,adrs_index"}},
		{"shell: a case clause's commands", `case $x in a) printf '{"a": 1}';; b) printf '{"b": 2}' ;; esac`, "", shell,
			[]string{"a", "b"}},
		{"shell: a for list is not a command", `for f in a b; do printf '{"f": "%s"}' "$f"; done`, "", shell, []string{"f"}},
		{"shell: a function's print", "emit() { printf '{\"a\": 1}'; }\nemit", "", shell, []string{"a"}},
		{"shell: a heredoc body is not read", "cat <<'EOF' > f\n{\"x\": 1}\nEOF\nprintf '{\"ok\": true}'", "", shell,
			[]string{"ok"}},
		{"shell: a print inside a heredoc body is not read", "cat >f <<'EOF'\nprintf '{\"x\": 1}'\nEOF\nprintf '{\"ok\": true}'", "", shell,
			[]string{"ok"}},
		{"shell: a function never called is not read", "emit() { printf '{\"x\": 1}'; }\nprintf '{\"ok\": true}'", "", shell,
			[]string{"ok"}},
		{"shell: a function called to a file", "emit() { printf '{\"x\": 1}'; }\nemit >f\nprintf '{\"ok\": true}'", "", shell,
			[]string{"ok"}},
		{"shell: a function whose definition redirects: every call does", "emit() { printf '{\"x\": 1}'; } >f\nemit\nprintf '{\"ok\": true}'", "", shell,
			[]string{"ok"}},
		{"shell: a group redirected after it", "{ printf '{\"x\": 1}'; } >f; printf '{\"ok\": true}'", "", shell,
			[]string{"ok"}},
		{"shell: a loop redirected after done", "for f in a; do printf '{\"x\": 1}'; done >f; printf '{\"ok\": true}'", "", shell,
			[]string{"ok"}},
		{"shell: a case clause after ;; closes with esac on the same line", "case $x in a) printf '{\"a\": 1}';; b) printf '{\"b\": 2}' ;; esac\nprintf '{\"ok\": true}'", "", shell,
			[]string{"a", "b", "ok"}},
		{"shell: a case whose clause is on its own line, then a print", "case $x in\na) printf '{\"a\": 1}' ;;\nesac\nprintf '{\"ok\": true}'", "", shell,
			[]string{"a", "ok"}},
		{"shell: a function defined with the keyword", "function emit { printf '{\"a\": 1}'; }\nemit\nprintf '{\"ok\": true}'", "", shell,
			[]string{"a", "ok"}},
		{"an interpreter this reading does not know", `puts({'a': 1})`, "ruby", script, nil},
		{"shell: a redirect with an attached target eats no next word — `3>&1`", "cmd 3>&1\nprintf '{\"a\": 1}'", "", shell,
			[]string{"a"}},
		{"shell: `>&2` eats no next word", "python3 -c \"x\" >&2\nprintf '{\"ok\": true}'", "", shell,
			[]string{"ok"}},
		{"shell: `2>&1` eats no next word", "cmd 2>&1\nprintf '{\"ok\": true}'", "", shell,
			[]string{"ok"}},
		{"shell: `1>&2` eats no next word", "cmd 1>&2\nprintf '{\"ok\": true}'", "", shell,
			[]string{"ok"}},
		{"shell: `>&1` keeps stdout where it was", "cmd >&1\nprintf '{\"ok\": true}'", "", shell,
			[]string{"ok"}},
		{"shell: `2>&1` on the printing command keeps the print", `printf '{"a": 1}' 2>&1`, "", shell, []string{"a"}},
		{"shell: `>&1` on the printing command keeps it on stdout", `printf '{"a": 1}' >&1`, "", shell, []string{"a"}},
		{"shell: `1>&1` on the printing command keeps it on stdout", `printf '{"a": 1}' 1>&1`, "", shell, []string{"a"}},
		{"shell: `1>&2` on the printing command moves it to stderr", `printf '{"a": 1}' 1>&2`, "", shell, nil},
		{"shell: `2>&1` then a file takes the print with it", `printf '{"a": 1}' 2>&1 >f`, "", shell, nil},
		{"shell: `exec >file` moves the shell's stdout from here on", "exec >out.json\nprintf '{\"to_file\": 1}'", "", shell, nil},
		{"shell: `exec >>file` moves the shell's stdout from here on", "exec >>out.json; printf '{\"to_file\": 1}'", "", shell, nil},
		{"shell: `exec cmd >file` ends the program all the same", "exec cmd >out.json\nprintf '{\"never\": true}'", "", shell, nil},
		{"shell: `exec 2>file` leaves stdout where it was", "exec 2>err.log\nprintf '{\"ok\": true}'", "", shell,
			[]string{"ok"}},
		{"shell: `exec >file` inside a subshell stays inside it", "( exec >out.json; printf '{\"to_file\": 1}' ); printf '{\"ok\": true}'", "", shell,
			[]string{"ok"}},
		{"shell: a descriptor saved from stdout is not followed", "exec 3>&1\nprintf '{\"a\": 1}' >&3", "", shell, nil},
		{"shell: a printf piped on through cat is not read", `printf '{"a": 1}' | cat`, "", shell, nil},
		{"shell: a printf piped on through tee is not read", `printf '{"a": 1}' | tee log`, "", shell, nil},
		{"shell: a case clause's pattern may open with a parenthesis", `case $x in (a) printf '{"a": 1}';; b) printf '{"b": 2}' ;; esac`, "", shell,
			[]string{"a", "b"}},
		{"shell: a parenthesised pattern list", `case $x in (a|b) printf '{"ab": 1}';; (c|d) printf '{"cd": 2}';; esac`, "", shell,
			[]string{"ab", "cd"}},
		{"shell: a subshell inside a clause's commands is still one", `case $x in (a) (printf '{"a": 1}');; esac`, "", shell,
			[]string{"a"}},
		{"shell: a printf whose text is an argument", `printf '%s' '{"a": 1}'`, "", shell, []string{"a"}},
		{"shell: printf -v assigns and prints nothing", `printf -v out '{"a": 1}'`, "", shell, nil},
		{"shell: `--` then a format that spells an option", `printf -- -v '{"a": 1}'`, "", shell, []string{"?"}},
		{"shell: a format without a conversion prints itself alone", `printf done '{"a": 1}'`, "", shell, []string{"?"}},
		{"shell: a literal percent consumes no argument", `printf '%%' '{"a": 1}'`, "", shell, []string{"?"}},
		{"shell: a printf whose argument is a variable is not read", `printf '%s' "$OUT"`, "", shell, []string{"?"}},
		{"shell: env -u, then the command", `env -u VAR printf '{"a": 1}'`, "", shell, []string{"a"}},
		{"shell: nice -n 5, then the command", `nice -n 5 printf '{"a": 1}'`, "", shell, []string{"a"}},
		{"shell: timeout's duration, then the command", `timeout 30 printf '{"a": 1}'`, "", shell, []string{"a"}},
		{"shell: timeout -s KILL and its duration", `timeout -s KILL 30 printf '{"a": 1}'`, "", shell, []string{"a"}},
		{"shell: stdbuf -oL, then the command", `stdbuf -oL printf '{"a": 1}'`, "", shell, []string{"a"}},
		{"shell: sudo -u user, then the command", `sudo -u ci printf '{"a": 1}'`, "", shell, []string{"a"}},
		{"shell: setsid -w, then the command", `setsid -w printf '{"a": 1}'`, "", shell, []string{"a"}},
		{"shell: time -p, then the command", `time -p printf '{"a": 1}'`, "", shell, []string{"a"}},
		{"shell: env -- then the command", `env -- printf '{"a": 1}'`, "", shell, []string{"a"}},
		{"python: a literal object printed as it is", `print('{"a": 1}')`, "py", script, []string{"a"}},
		{"python: a literal under a raw prefix", `print(r'{"a": 1}')`, "py", script, []string{"a"}},
		{"python: an f-string is not read as a literal", `print(f'{"a": 1}')`, "py", script, []string{"?"}},
		{"python: a literal beside another argument", `print('{"a": 1}', x)`, "py", script, []string{"?"}},
		{"python: an f-string key", "print(json.dumps({f'a{k}': 1}))", "py", script, []string{"?"}},
		{"python: a computed key", `print(json.dumps({key: 1}))`, "py", script, []string{"?"}},
		{"python: a bytes key is not read", `print(json.dumps({b'a': 1}))`, "py", script, []string{"?"}},
		{"python: a numeric key is not read", `print(json.dumps({1: 'x'}))`, "py", script, []string{"?"}},
		{"javascript: a literal object printed as it is", `console.log('{"a": 1}')`, "js", script, []string{"a"}},
		{"javascript: a template literal is not read as a literal", "console.log(`{\"a\": 1}`)", "js", script, []string{"?"}},
		{"javascript: a computed key", `console.log(JSON.stringify({[k]: 1}))`, "js", script, []string{"?"}},
		{"javascript: a method shorthand", `console.log(JSON.stringify({run() { return 1 }}))`, "js", script, []string{"?"}},
		{"javascript: shorthand properties", `console.log(JSON.stringify({ok, out}))`, "js", script, []string{"ok,out"}},
		{"javascript: a template literal spanning lines is one string", "const s = `line one\nconsole.log(JSON.stringify({ghost: 1}))`\nconsole.log(JSON.stringify({real: 2}))", "js", script,
			[]string{"real"}},
	}
	for _, c := range cases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			var got []string
			for _, o := range printedObjects(c.body, c.kind, c.language) {
				if o.read() {
					got = append(got, strings.Join(o.keys, ","))
				} else {
					got = append(got, "?")
				}
			}
			if strings.Join(got, " | ") != strings.Join(c.want, " | ") {
				t.Errorf("read %q, want %q", got, c.want)
			}
		})
	}
}
