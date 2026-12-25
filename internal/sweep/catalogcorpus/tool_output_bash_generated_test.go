package catalogcorpus

import (
	"bytes"
	"fmt"
	"math/rand"
	"os/exec"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// TestTheShellReadingHoldsOnGeneratedPrograms is the reading's guarantee,
// held the way a hand-picked list cannot hold it: two review rounds found
// a dozen divergences from bash between them, each on a shape nobody had
// thought to pin. So the programs are composed at random, from the
// constructs the reading models (shellRead's contract), and bash's stdout
// over the runs is the reading's answer, exactly.
//
// What a generated program may hold, and why nothing else:
//   - a print is `printf '{"mNN":1}'`, a distinct marker per site, with the
//     redirections a command, a group, a subshell, a block or a call can
//     take — `/dev/null` on stdin, never a missing file, which would fail
//     the command before it prints;
//   - every condition is on a variable of its own (V1, V2…, at most
//     maxConds of them), true for one of the runs and false for the other:
//     the reading evaluates nothing, and reads conditions as independent —
//     two on one variable are not (`if [ "$X" = a ]; then exec >log; fi`
//     before `if [ "$X" = a ]; then printf …` prints nothing in any run,
//     where the reading still answers), a limit this oracle declares by
//     staying out of it. So every branch is taken in some run, and so is
//     the path a `case` leaves to a value no clause names (one clause of a
//     two-valued variable, never one per value): none is dead by
//     construction — a dead branch is still a site to a static reading, and
//     bash would print nothing there;
//   - a `for` list is literal words (the body runs), an unquoted expansion
//     of a list variable of its own (it may not), a quoted one (one word,
//     empty or not: it runs), or a literal first (it runs);
//   - a pipeline carries no print upstream: what a stage prints into a pipe
//     is the next stage's, a shape the reading declares unread;
//   - no redirection chain that aliases stdout back (`2>&1 >f 1>&2`), and
//     no `2>&1` on a block or a call, which would bring its stderr back to
//     stdout: the reading follows neither through another descriptor;
//   - the right-hand side of `printf … &&` is a print or a no-op, never a
//     command that moves or ends the shell: the reading evaluates no
//     status, and reads `printf … && exit` as a path that may not exit;
//   - no `while`/`until` (a condition would loop for ever), no redefinition
//     of a function (read as its latest definition before the call), no
//     `break`/`continue`, no `$(…)`.
//
// What it leans on, because two review rounds and the hand-picked rows all
// missed it: a construct that moves the shell's stdout inside (`exec >g`)
// under each redirection bash may write after it — bash saves stdout before
// a construct's redirections and puts it back when it ends only where one
// takes it somewhere; `>&1` does not, and the move stays — and a function
// whose body moves stdout, defined and called under such redirections. A
// function defined inside another's body. And a function defined on a
// conditional path — in a branch, a clause, a loop that may not run, on the
// right of an AND-OR list — and called from its sibling, from its branch and
// after the construct: it is defined on some paths only, the branches after
// it start without it, and where a call finds nothing the shell runs on.
//
// Each program runs under bash once per valuation of its variables (V_i "a"
// or "b", L_i "" or "a b", together: no two of them share a valuation bit):
// the union of the markers its stdout carried is what SOME run prints,
// which is what the reading names (shellFlow).
func TestTheShellReadingHoldsOnGeneratedPrograms(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skipf("bash not on PATH")
	}
	dir := t.TempDir()
	syntaxError := regexp.MustCompile(`syntax error|unexpected`)
	for seed := int64(3047); seed < 3047+programs; seed++ {
		g := &shellProgramGen{r: rand.New(rand.NewSource(seed))}
		src := g.block(3, false)
		if g.marker == 0 {
			continue
		}
		runs := 1 << g.conds
		bashSet := map[string]bool{}
		for valuation := 0; valuation < runs; valuation++ {
			env := []string{"PATH=/usr/bin:/bin"}
			for v := 1; v <= g.conds; v++ {
				bit := valuation >> (v - 1) & 1
				env = append(env, fmt.Sprintf("V%d=%c", v, "ab"[bit]), "L"+strconv.Itoa(v)+"="+[]string{"", "a b"}[bit])
			}
			c := exec.Command("bash", "-c", src)
			c.Dir = dir
			c.Env = env
			var stdout, stderr bytes.Buffer
			c.Stdout, c.Stderr = &stdout, &stderr
			if err := c.Run(); err != nil && syntaxError.MatchString(stderr.String()) {
				t.Fatalf("seed %d: bash refuses the generated program: %v\n%s", seed, stderr.String(), src)
			}
			for _, m := range stdoutMarker.FindAllStringSubmatch(stdout.String(), -1) {
				bashSet["m"+m[1]] = true
			}
		}
		var want []string
		for m := range bashSet {
			want = append(want, m)
		}
		sort.Strings(want)
		if got := readStdoutMarkers(src); !sameMarkers(got, want) {
			t.Errorf("seed %d: bash's stdout over the runs %v, the reading %v\n%s", seed, want, got, src)
		}
	}
}

// programs is how many random programs the oracle composes; maxConds is
// how many conditions one may hold — each a variable of its own, so a
// program is run under 2^conds valuations.
const (
	programs = 400
	maxConds = 5
)

func sameMarkers(a, b []string) bool {
	return strings.Join(a, " ") == strings.Join(b, " ")
}

// shellProgramGen composes shell programs at random.
type shellProgramGen struct {
	r        *rand.Rand
	marker   int
	funcs    []string // the functions defined so far: the ones a call may name
	defining []string // the functions whose body is being composed: no call, no redefinition
	conds    int
}

func (g *shellProgramGen) pick(options ...string) string { return options[g.r.Intn(len(options))] }

// mayCond reports whether another condition fits the valuation budget.
func (g *shellProgramGen) mayCond() bool { return g.conds < maxConds }

// print is a new marker, printed — or `true`, once the markers are spent.
func (g *shellProgramGen) print() string {
	g.marker++
	if g.marker > 90 {
		return "true"
	}
	return fmt.Sprintf(`printf '{"m%02d":1}'`, g.marker)
}

// cond is a condition on a variable no other condition reads: true for one
// valuation, false for the other.
func (g *shellProgramGen) cond() string {
	g.conds++
	return fmt.Sprintf(`[ "$V%d" = %s ]`, g.conds, g.pick("a", "b"))
}

// redirect is what follows a simple command: what moves stdout off the
// recipe's, and what leaves it there. No chain that brings stdout BACK
// through another descriptor (`2>&1 >f 1>&2` ends where it began): the
// reading follows no aliasing of descriptors.
func (g *shellProgramGen) redirect() string {
	return g.pick("", "", "", " >f", " >>f", " 2>&1", " >&2", " 2>f", " >&1", " 1>&2", " 2>&1 >f", " 3>g", " &>h",
		" < /dev/null", " >f 2>&1", " 1>&2 2>&1", " >/dev/stdout")
}

// blockRedirect is what follows a group, a subshell, a block or a call: a
// redirection, or the list bash reads as one (`>&1 >f`). No redirection that
// makes stderr the recipe's stdout (`2>&1` alone or first): a print sent to
// stderr inside would come back to stdout, which the reading does not follow.
func (g *shellProgramGen) blockRedirect() string {
	return g.pick("", "", " >f", " >>f", " >&2", " 2>f", " >&1", " 1>&1", " 1>&2", " 3>g", " &>h",
		" < /dev/null", " >f 2>&1", " 1>&2 2>&1", " >/dev/stdout", " >&1 >f", " >f >&1", " >&1 3>&1")
}

// block is one to three statements at a depth budget d.
func (g *shellProgramGen) block(d int, inFunc bool) string {
	var st []string
	for k := 1 + g.r.Intn(3); k > 0; k-- {
		st = append(st, g.statement(d, inFunc))
	}
	return strings.Join(st, g.pick("; ", "\n", "; ", "\n"))
}

// statement is one command of a program; d is the depth budget left for
// compound commands, inFunc whether a `return` here returns.
func (g *shellProgramGen) statement(d int, inFunc bool) string {
	if d == 0 {
		return g.simple(inFunc)
	}
	switch roll := g.r.Intn(100); {
	case roll < 20:
		return g.simple(inFunc)
	case roll < 32:
		return g.plain(inFunc)
	case roll < 44 && g.mayCond():
		return g.ifStmt(d, inFunc)
	case roll < 54:
		return g.forStmt(d, inFunc)
	case roll < 61 && g.mayCond():
		return g.caseStmt(d, inFunc)
	case roll < 67:
		return "{ " + g.block(d-1, inFunc) + "; }" + g.blockRedirect()
	case roll < 72:
		return "( " + g.block(d-1, inFunc) + " )" + g.blockRedirect()
	case roll < 77 && g.mayCond():
		return g.list(d, inFunc)
	case roll < 81:
		return g.pipeline(d, inFunc)
	case roll < 95:
		return g.mover(d, inFunc)
	default:
		return g.pick("exit 0", "exit 1", "exec true", "exec >g", "exec >>g", "exec 2>g", "exec >&2")
	}
}

// plain is a compound command with no condition in it, or a print on its
// own: the budget of conditions spent, a statement is one of these.
func (g *shellProgramGen) plain(inFunc bool) string {
	switch g.r.Intn(6) {
	case 0, 1, 2:
		return g.print() + g.redirect()
	case 3:
		return "{ " + g.block(0, inFunc) + "; }" + g.blockRedirect()
	case 4:
		return "( " + g.block(0, inFunc) + " )" + g.blockRedirect()
	default:
		return g.print() + " && " + g.inert()
	}
}

// simple is a command with no block in it.
func (g *shellProgramGen) simple(inFunc bool) string {
	switch roll := g.r.Intn(100); {
	case roll < 64:
		return g.print() + g.redirect()
	case roll < 78:
		return g.pick("true", "false", ":", "cd .")
	case roll < 88 && inFunc:
		return "return" + g.pick("", "", " 0", " 1")
	case roll < 94:
		return g.pick("exit 0", "exit 1", "exec true")
	default:
		return g.call()
	}
}

// list is an AND-OR list: a condition, or a print (which succeeds), then a
// statement that runs on one of its outcomes.
func (g *shellProgramGen) list(d int, inFunc bool) string {
	if g.r.Intn(2) == 0 {
		return g.cond() + g.pick(" && ", " || ") + g.statement(d-1, inFunc)
	}
	return g.print() + " && " + g.inert()
}

// inert is a command that moves nothing: the right-hand side of a list
// whose head always succeeds.
func (g *shellProgramGen) inert() string {
	return g.pick(g.print()+g.redirect(), "true", "false", "cd .", ":", "( true )")
}

// pipeline carries no print upstream: what a stage prints into the pipe is
// the next stage's, which the reading declares unread.
func (g *shellProgramGen) pipeline(d int, inFunc bool) string {
	switch g.r.Intn(4) {
	case 0:
		return "{ " + g.block(d-1, inFunc) + "; } | cat >/dev/null"
	case 1:
		return "( " + g.block(d-1, inFunc) + " ) | cat >/dev/null"
	case 2:
		return "true | " + g.simple(inFunc)
	default:
		return "cat /dev/null | " + g.simple(inFunc)
	}
}

// call calls a defined function, in each context a call can have.
func (g *shellProgramGen) call() string {
	if len(g.funcs) == 0 {
		return "true"
	}
	f := g.funcs[g.r.Intn(len(g.funcs))]
	switch g.r.Intn(10) {
	case 0:
		return f
	case 1:
		return f + " >f"
	case 2:
		return f + " | cat >/dev/null"
	case 3:
		return "( " + f + " )"
	case 4:
		return "( " + f + " ) >f"
	case 5:
		return "{ " + f + "; } >f"
	case 6:
		return f + " & wait"
	case 7:
		if !g.mayCond() {
			return f
		}
		return "if " + g.cond() + "; then " + f + "; fi"
	case 8:
		return f + g.pick(" >&1", " 1>&1", " >&2", " >/dev/stdout", " >&1 >f", " 2>g", " < /dev/null")
	default:
		return g.pick("true | ", "") + f + g.pick("", " & wait", " | cat >/dev/null")
	}
}

// function defines a function — its body may return, exit or move stdout,
// and may call the functions defined before it, never itself — with or
// without a redirection on its definition, then calls it.
func (g *shellProgramGen) function(d int) string {
	if len(g.funcs)+len(g.defining) >= 4 {
		return g.simple(false)
	}
	name := fmt.Sprintf("fx%d", len(g.funcs)+len(g.defining)+1)
	g.defining = append(g.defining, name)
	def := name + "() { " + g.block(d-1, true) + "; }" + g.pick("", "", "", " >/dev/null", " >f", " 2>g")
	g.defining = g.defining[:len(g.defining)-1]
	g.funcs = append(g.funcs, name)
	return def + g.pick("", "", "; "+g.call(), "\n"+g.call(), "; "+g.call()+"; "+g.call())
}

// mover is a construct that moves the shell's stdout inside — `exec >g`
// before its prints — followed by the redirections bash undoes when it ends
// and the one it does not (`>&1`): whether the shell's stdout is still the
// recipe's after it is what this shape exists to ask. In the conditional
// forms, a run takes the other path, where stdout never moved.
func (g *shellProgramGen) mover(d int, inFunc bool) string {
	switch g.r.Intn(9) {
	case 0, 1:
		return g.function(d) // a body that returns, ends the shell, or calls
	case 2:
		return g.moverFunction(d)
	}
	body := g.block(d-1, inFunc)
	switch g.r.Intn(6) {
	case 0, 1:
		return "{ exec >g; " + body + "; }" + g.blockRedirect()
	case 2:
		return "( exec >g; " + body + " )" + g.blockRedirect()
	case 3:
		if !g.mayCond() {
			return "for f in a; do exec >g; " + body + "; done" + g.blockRedirect()
		}
		return "if " + g.cond() + "; then exec >g; " + body + "; fi" + g.blockRedirect()
	case 4:
		return "for f in a; do exec >g; " + body + "; done" + g.blockRedirect()
	default:
		if !g.mayCond() { // no variable left: a loop over literal words runs all the same
			return "for f in a; do exec >g; " + body + "; done" + g.blockRedirect()
		}
		g.conds++
		return fmt.Sprintf("case \"$V%d\" in a) exec >g; ", g.conds) + body + ";; esac" + g.blockRedirect()
	}
}

// moverFunction defines a function whose body moves stdout, under a
// redirection of its definition or none, and calls it under a redirection of
// the call or none: the definition's applies to every call, and bash puts
// the caller's stdout back after it only where one of them takes it
// somewhere.
func (g *shellProgramGen) moverFunction(d int) string {
	if len(g.funcs)+len(g.defining) >= 4 {
		return "{ exec >g; " + g.block(d-1, false) + "; }" + g.blockRedirect()
	}
	name := fmt.Sprintf("fx%d", len(g.funcs)+len(g.defining)+1)
	g.defining = append(g.defining, name)
	def := name + "() { exec >g; " + g.block(d-1, true) + "; }" + g.pick("", " >&1", " >&2", " >f", " >/dev/stdout")
	g.defining = g.defining[:len(g.defining)-1]
	g.funcs = append(g.funcs, name)
	return def + g.pick("", "; "+name, "; "+name, "; "+name+" >&1", "; "+name+" >&2", "; "+name+" >f", "; "+name+" >/dev/stdout", "; "+name+" >&1 >f")
}

// ifStmt is an if whose every branch some run takes: an elif's condition is
// on a variable of its own too, so the path that takes no branch exists.
func (g *shellProgramGen) ifStmt(d int, inFunc bool) string {
	s := "if " + g.cond() + "; then " + g.block(d-1, inFunc)
	switch {
	case g.r.Intn(3) == 0: // no else: the path that took no branch
	case g.mayCond():
		s += "; elif " + g.cond() + "; then " + g.block(d-1, inFunc)
	default:
		s += "; else " + g.block(d-1, inFunc)
	}
	return s + "; fi" + g.blockRedirect()
}

// forStmt is a loop over literal words (it runs), over an unquoted
// expansion (it may not), over a quoted one (one word: it runs), or over a
// literal first word (it runs). An expansion names a list variable of its
// own, valued like a condition's: two loops over one list are correlated.
func (g *shellProgramGen) forStmt(d int, inFunc bool) string {
	list := g.pick("a b", "a", "'a b'")
	if g.mayCond() {
		g.conds++
		v := fmt.Sprintf("$L%d", g.conds)
		list = g.pick(list, list, v, "a "+v, "\""+v+"\"")
	}
	return "for f in " + list + "; do " + g.block(d-1, inFunc) + "; done" + g.blockRedirect()
}

// caseStmt is a case whose every clause some run takes. A clause ends with
// `;;` and nothing else: bash reads no other separator there.
func (g *shellProgramGen) caseStmt(d int, inFunc bool) string {
	g.conds++
	s := fmt.Sprintf("case \"$V%d\" in ", g.conds)
	switch g.r.Intn(2) {
	case 0: // one clause: the other value takes the path no clause names
		s += g.pick("a", "b") + ") " + g.block(d-1, inFunc) + ";; "
	default:
		s += g.pick("a", "b") + ") " + g.block(d-1, inFunc) + ";; *) " + g.block(d-1, inFunc) + ";; "
	}
	return s + "esac" + g.blockRedirect()
}
