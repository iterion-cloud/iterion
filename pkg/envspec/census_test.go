package envspec

import (
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/scanner"
	"go/token"
	"io/fs"
	"maps"
	"os"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
	"unicode"

	"github.com/iterion-cloud/iterion/internal/gittest"
)

// The census holds the registry to the tree: every ITERION_ name the engine
// spells has exactly one row, and every row names something the engine
// spells. It reads the trees pkg/platformcfg's engineEnvNames reads — the Go
// source under pkg/, cmd/ and internal/ (tests excluded) and the manifests
// and scripts the engine embeds under pkg, with the same skipped directories
// and the same classification tables blanked — plus the chart's templates
// and the ENV instructions of the tracked Dockerfiles. Its Go read is Go's
// own scanner: a string literal, interpreted or raw, that is a name or heads
// an assignment, and every name engineEnvNames' pattern finds in a literal's
// source (`"ITERION_A"`, `"ITERION_A=`, inside a raw string or behind an
// escaped quote). Outside this package, it reads every name engineEnvNames
// reads in Go but one only a comment quotes, and also the bare name a raw
// string holds. It never reads this package, so the registry cannot certify
// itself.

// repoRoot is the repository root, seen from this package's directory.
const repoRoot = "../.."

// selfDir is this package's directory: the census never reads it.
const selfDir = "pkg/envspec"

// goRoots are the trees whose Go source the census reads.
var goRoots = []string{"pkg", "cmd", "internal"}

// configRoot is the tree whose embedded manifests and scripts the census
// reads, and configExts their extensions.
const configRoot = "pkg"

var configExts = []string{".yaml", ".yml", ".js", ".mjs", ".cjs", ".json"}

// chartTemplates is the chart's template tree.
const chartTemplates = "charts/iterion/templates"

// buildOutputs are the gitignored trees a local build writes under pkg, which
// the scan skips so its answer does not depend on whether a build ran first:
// the dispatch copies of the catalog bots and the studio bundle.
var buildOutputs = []string{"pkg/cli/templates/dispatch_bots", "pkg/server/static"}

// classificationTables are the declarations whose spellings are cut out of a
// file before the scan reads it, keyed by file, valued by the prefix of the
// variables to blank: envtrust's operator-grade inventory and the image
// screen's rows for the engine's namespace. A name a classification spells is
// not a name the engine reads. The registry is not here: the census does not
// read this package at all.
var classificationTables = map[string]string{
	"internal/envtrust/operator.go":                "operatorInfra",
	"pkg/sandbox/devcontainer/image_env_engine.go": "engineEnv",
}

var (
	// literalHead is the text of a Go string literal that is a name, or
	// the head of an assignment ("ITERION_SHARD_INDEX=%d"); a literal
	// ending in an underscore is a family prefix.
	literalHead = regexp.MustCompile(`^(ITERION_[A-Z0-9_]+)(=|$)`)
	// quotedInLiteral is engineEnvNames' pattern, run over a Go string
	// literal's source: a name quoted whole or as an assignment's head.
	quotedInLiteral = regexp.MustCompile(`"(ITERION_[A-Z0-9_]+)["=]`)
	// bareName is a whole name in a manifest, a script or a template.
	bareName = regexp.MustCompile(`\bITERION_[A-Z0-9_]*[A-Z0-9]\b`)
	// templateFamily is a template composing names under a prefix
	// (printf "ITERION_RUNS_POOL_%s").
	templateFamily = regexp.MustCompile(`"(ITERION_[A-Z0-9_]*_)%`)
	// dockerDirective is a Dockerfile parser directive (`# escape=``),
	// dockerBlank the whitespace BuildKit splits an instruction on,
	// dockerHeredoc a heredoc word as BuildKit's reHeredoc reads one
	// (`<<-EOF`, `3<<"EOF"`), dockerHeredocHead a `<<` word BuildKit's
	// lexer joins to the word after it, and dockerName a key that is an
	// ITERION_ name.
	dockerDirective   = regexp.MustCompile(`^#\s*([a-zA-Z][a-zA-Z0-9]*)\s*=\s*(.+?)\s*$`)
	dockerBlank       = regexp.MustCompile(`[\t\v\f\r ]+`)
	dockerHeredoc     = regexp.MustCompile(`^\d*<<(-?)\s*([^<]*)$`)
	dockerHeredocHead = regexp.MustCompile(`^\d*<<$`)
	dockerName        = regexp.MustCompile(`^ITERION_[A-Z0-9_]+$`)
)

// spellings maps each name the scan found to the files that spell it, in
// scan order.
type spellings map[string][]string

func (s spellings) note(name, file string) {
	if !slices.Contains(s[name], file) {
		s[name] = append(s[name], file)
	}
}

// scan reads fsys, rooted at the repository, and returns every ITERION_
// spelling with its files, and how many declarations each classification
// table had blanked. dockerfiles are the Dockerfiles to read, relative to the
// root.
func scan(fsys fs.FS, dockerfiles []string) (spellings, map[string]int, error) {
	seen := spellings{}
	blanked := map[string]int{}
	walk := func(root string, keep func(name string) bool, read func(file, src string) error) error {
		return fs.WalkDir(fsys, root, func(file string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				if d.Name() == "testdata" || d.Name() == "node_modules" || slices.Contains(buildOutputs, file) || file == selfDir {
					return fs.SkipDir
				}
				return nil
			}
			if !d.Type().IsRegular() || !keep(file) {
				return nil
			}
			src, err := fs.ReadFile(fsys, file)
			if err != nil {
				return err
			}
			return read(file, string(src))
		})
	}
	for _, root := range goRoots {
		err := walk(root, func(file string) bool {
			return path.Ext(file) == ".go" && !strings.HasSuffix(file, "_test.go")
		}, func(file, src string) error {
			if prefix, classifies := classificationTables[file]; classifies {
				var cut int
				var err error
				if src, cut, err = withoutDeclarations(file, src, prefix); err != nil {
					return err
				}
				blanked[file] += cut
			}
			names, err := literalNames(file, src)
			if err != nil {
				return err
			}
			for _, name := range names {
				seen.note(name, file)
			}
			return nil
		})
		if err != nil {
			return nil, nil, fmt.Errorf("walk %s: %w", root, err)
		}
	}
	err := walk(configRoot, func(file string) bool {
		return slices.Contains(configExts, path.Ext(file))
	}, func(file, src string) error {
		for _, name := range bareName.FindAllString(src, -1) {
			seen.note(name, file)
		}
		return nil
	})
	if err != nil {
		return nil, nil, fmt.Errorf("walk %s: %w", configRoot, err)
	}
	err = walk(chartTemplates, func(string) bool { return true }, func(file, src string) error {
		for _, name := range bareName.FindAllString(src, -1) {
			seen.note(name, file)
		}
		for _, m := range templateFamily.FindAllStringSubmatch(src, -1) {
			seen.note(m[1], file)
		}
		return nil
	})
	if err != nil {
		return nil, nil, fmt.Errorf("walk %s: %w", chartTemplates, err)
	}
	for _, file := range dockerfiles {
		raw, err := fs.ReadFile(fsys, file)
		if err != nil {
			return nil, nil, fmt.Errorf("read %s: %w", file, err)
		}
		names, err := dockerEnvNames(string(raw))
		if err != nil {
			return nil, nil, fmt.Errorf("read %s: %w", file, err)
		}
		for _, name := range names {
			seen.note(name, file)
		}
	}
	return seen, blanked, nil
}

// literalNames returns the names the string literals of a Go source spell,
// interpreted or raw: a literal whose text is a name or heads an assignment,
// and every name quotedInLiteral finds in a literal's source. Scanned, not
// pattern-matched over the whole text, so a name a comment quotes is not
// read, and a raw string is.
func literalNames(file, src string) ([]string, error) {
	fset := token.NewFileSet()
	var sc scanner.Scanner
	var scanErr error
	sc.Init(fset.AddFile(file, -1, len(src)), []byte(src), func(pos token.Position, msg string) {
		if scanErr == nil {
			scanErr = fmt.Errorf("scan %s: %s", pos, msg)
		}
	}, 0)
	var names []string
	for {
		_, tok, lit := sc.Scan()
		if tok == token.EOF {
			return names, scanErr
		}
		if tok != token.STRING {
			continue
		}
		text, err := strconv.Unquote(lit)
		if err != nil {
			return nil, fmt.Errorf("unquote %s in %s: %w", lit, file, err)
		}
		if m := literalHead.FindStringSubmatch(text); m != nil {
			names = append(names, m[1])
		}
		for _, m := range quotedInLiteral.FindAllStringSubmatch(lit, -1) {
			names = append(names, m[1])
		}
	}
}

// dockerEnvNames returns the ITERION_ names a Dockerfile's ENV instructions
// set, an ONBUILD ENV's included, reading the file the way BuildKit's parser
// (moby/buildkit frontend/dockerfile/parser) does: the escape parser
// directive among the leading directives, CR and LF line ends, a line
// continued by the escape token joined to the next as written, the comment
// and empty lines inside a continuation dropped, the body of a RUN, COPY or
// ADD heredoc skipped ([dockerHeredocs]), and the arguments split into words
// with quotes and escapes before the KEY=value form is told from the legacy
// KEY value one. A heredoc no later line ends is an error, as it is to
// BuildKit ("unterminated heredoc"): the rest of the file is not dropped.
func dockerEnvNames(src string) ([]string, error) {
	lines := strings.SplitAfter(strings.TrimPrefix(src, "\ufeff"), "\n")
	escape := `\`
	for _, line := range lines {
		m := dockerDirective.FindStringSubmatch(strings.TrimLeftFunc(strings.TrimRight(line, "\r\n"), unicode.IsSpace))
		key := ""
		if m != nil {
			key = strings.ToLower(m[1])
		}
		if key != "syntax" && key != "escape" && key != "check" {
			break
		}
		if key == "escape" && (m[2] == "`" || m[2] == `\`) {
			escape = m[2]
		}
	}
	q := regexp.QuoteMeta(escape)
	continuation := regexp.MustCompile(`([^` + q + `])` + q + `[ \t]*$|^` + q + `[ \t]*$`)
	trim := func(line string) (string, bool) {
		if continuation.MatchString(line) {
			return continuation.ReplaceAllString(line, "$1"), false
		}
		return line, true
	}
	var names []string
	for i := 0; i < len(lines); i++ {
		first := strings.TrimLeftFunc(strings.TrimRight(lines[i], "\r\n"), unicode.IsSpace)
		if strings.HasPrefix(first, "#") {
			continue
		}
		line, end := trim(first)
		if end && line == "" {
			continue
		}
		var b strings.Builder
		b.WriteString(line)
		for !end && i+1 < len(lines) {
			i++
			next := strings.TrimRight(lines[i], "\r\n")
			if bare := strings.TrimLeftFunc(next, unicode.IsSpace); bare == "" || strings.HasPrefix(bare, "#") {
				continue
			}
			next, end = trim(next)
			b.WriteString(next)
		}
		cmd, args := dockerSplit(b.String())
		if strings.EqualFold(cmd, "onbuild") {
			cmd, args = dockerSplit(args)
		}
		switch strings.ToLower(cmd) {
		case "env":
			names = append(names, dockerEnvKeys(args, rune(escape[0]))...)
		case "run", "copy", "add":
			// BuildKit's exec form, a JSON array, opens no heredoc; a
			// shell form starting with a bracket (`RUN [ -f x ] && cat
			// <<EOF`) may.
			var exec []any
			if strings.HasPrefix(args, "[") && json.Unmarshal([]byte(args), &exec) == nil {
				continue
			}
			for _, doc := range dockerHeredocs(args) {
				terminated := false
				for !terminated && i+1 < len(lines) {
					i++
					body := strings.TrimRight(lines[i], "\r\n")
					if doc.chomp {
						body = strings.TrimLeft(body, "\t")
					}
					terminated = body == doc.name
				}
				if !terminated {
					return nil, fmt.Errorf("unterminated heredoc: no line after %q is %q", b.String(), doc.name)
				}
			}
		}
	}
	return names, nil
}

// heredoc is a heredoc an instruction opens: the line that ends its body,
// and whether that line's leading tabs are stripped before the compare.
type heredoc struct {
	name  string
	chomp bool
}

// dockerHeredocs returns the heredocs a RUN, COPY or ADD instruction's
// arguments open, found as BuildKit's heredocsFromLine finds them: the words
// split with their quotes kept and the backslash as the escape, whatever the
// escape directive says, so a quoted `<<` opens none; a `<<` word joined to
// the word after it, as BuildKit's lexer joins `<<` and the blanks after it;
// and a word reHeredoc matches with a name, the name's enclosing quotes
// dropped. An empty name (`<<-`, `<<""`) opens none. Two lines read
// otherwise: one whose quote is left open (`cat <<EOF it's`), on which
// BuildKit's lexer fails and opens none, and a name quoted in part
// (`<<E"O"F`), which BuildKit unquotes whole; here each opens a heredoc
// named as written.
func dockerHeredocs(args string) []heredoc {
	words := dockerWords(args, '\\')
	var docs []heredoc
	for j := 0; j < len(words); j++ {
		word := words[j]
		if dockerHeredocHead.MatchString(word) && j+1 < len(words) {
			j++
			word += " " + words[j]
		}
		m := dockerHeredoc.FindStringSubmatch(word)
		if m == nil {
			continue
		}
		if name := strings.Trim(m[2], `'"`); name != "" {
			docs = append(docs, heredoc{name: name, chomp: m[1] == "-"})
		}
	}
	return docs
}

// dockerSplit splits an instruction into its keyword and its arguments.
func dockerSplit(line string) (cmd, args string) {
	parts := dockerBlank.Split(strings.TrimSpace(line), 2)
	if len(parts) < 2 {
		return parts[0], ""
	}
	return parts[0], parts[1]
}

// dockerEnvKeys returns the ITERION_ keys of an ENV instruction's arguments:
// every key of the KEY=value form, or the one key of the legacy KEY value
// form, told apart as BuildKit's parseNameVal does, by whether the first
// word holds an equals sign.
func dockerEnvKeys(args string, escape rune) []string {
	words := dockerWords(args, escape)
	if len(words) == 0 {
		return nil
	}
	var keys []string
	if !strings.Contains(words[0], "=") {
		keys = []string{dockerBlank.Split(args, 2)[0]}
	} else {
		for _, word := range words {
			if key, _, ok := strings.Cut(word, "="); ok {
				keys = append(keys, key)
			}
		}
	}
	var names []string
	for _, key := range keys {
		if dockerName.MatchString(key) {
			names = append(names, key)
		}
	}
	return names
}

// dockerWords splits arguments into words as BuildKit's parseWords does:
// whitespace separates words outside quotes, a quote runs to its match, and
// the escape token keeps the character after it in the word, except inside
// single quotes. The quotes stay in the word.
func dockerWords(args string, escape rune) []string {
	const (
		inSpaces = iota
		inWord
		inQuote
	)
	var words []string
	var word strings.Builder
	phase, blankOK := inSpaces, false
	var quote rune
	rs := []rune(args)
	for pos := 0; pos <= len(rs); pos++ {
		var ch rune
		if pos != len(rs) {
			ch = rs[pos]
		}
		if phase == inSpaces {
			if pos == len(rs) {
				break
			}
			if unicode.IsSpace(ch) {
				continue
			}
			phase = inWord
		}
		if pos == len(rs) {
			if blankOK || word.Len() > 0 {
				words = append(words, word.String())
			}
			break
		}
		switch phase {
		case inWord:
			if unicode.IsSpace(ch) {
				phase = inSpaces
				if blankOK || word.Len() > 0 {
					words = append(words, word.String())
				}
				word.Reset()
				blankOK = false
				continue
			}
			if ch == '\'' || ch == '"' {
				quote, blankOK, phase = ch, true, inQuote
			}
			if ch == escape {
				if pos+1 == len(rs) {
					continue
				}
				word.WriteRune(ch)
				pos++
				ch = rs[pos]
			}
			word.WriteRune(ch)
		case inQuote:
			if ch == quote {
				phase = inWord
			}
			if ch == escape && quote != '\'' {
				if pos+1 == len(rs) {
					phase = inWord
					continue
				}
				pos++
				word.WriteRune(ch)
				ch = rs[pos]
			}
			word.WriteRune(ch)
		}
	}
	return words
}

// withoutDeclarations blanks every var declaration of src whose name starts
// with prefix, keeping the newlines, and says how many it blanked. Parsed,
// not pattern-matched, so a list however it is written is blanked as long as
// it carries the prefix.
func withoutDeclarations(file, src, prefix string) (string, int, error) {
	fset := token.NewFileSet()
	parsed, err := parser.ParseFile(fset, file, src, parser.SkipObjectResolution)
	if err != nil {
		return "", 0, fmt.Errorf("parse %s: %w", file, err)
	}
	out := []byte(src)
	cut := 0
	for _, decl := range parsed.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.VAR {
			continue
		}
		for _, spec := range gen.Specs {
			vs := spec.(*ast.ValueSpec)
			if !slices.ContainsFunc(vs.Names, func(n *ast.Ident) bool { return strings.HasPrefix(n.Name, prefix) }) {
				continue
			}
			for i := fset.Position(vs.Pos()).Offset; i < fset.Position(vs.End()).Offset; i++ {
				if out[i] != '\n' {
					out[i] = ' '
				}
			}
			cut++
		}
	}
	return string(out), cut, nil
}

// judge holds rows to the spellings and returns every breach: a duplicated
// row, a spelled name with no row, a family prefix with no Family row, and a
// row that names nothing the tree spells.
func judge(rows []Var, seen spellings) []string {
	var breaches []string
	count := map[string]int{}
	for _, v := range rows {
		count[v.Name]++
	}
	for _, name := range slices.Sorted(maps.Keys(count)) {
		if count[name] > 1 {
			breaches = append(breaches, fmt.Sprintf("duplicate: %s has %d rows", name, count[name]))
		}
	}
	has := func(name string, family bool) bool {
		return slices.ContainsFunc(rows, func(v Var) bool { return v.Name == name && v.Family == family })
	}
	for _, name := range slices.Sorted(maps.Keys(seen)) {
		switch family := strings.HasSuffix(name, "_"); {
		case family && !has(name, true):
			breaches = append(breaches, fmt.Sprintf("unclassified family: %s, spelled first by %s, ends in an underscore and has no Family row", name, seen[name][0]))
		case !family && !has(name, false):
			breaches = append(breaches, fmt.Sprintf("unclassified: %s, spelled first by %s, has no row", name, seen[name][0]))
		}
	}
	for _, v := range rows {
		if _, spelled := seen[v.Name]; !spelled {
			breaches = append(breaches, fmt.Sprintf("stale: the row %s names nothing the engine spells", v.Name))
		}
	}
	return breaches
}

// trackedDockerfiles are git's tracked files whose base name spells
// dockerfile, minus vendor/ (a dependency's images) and Go source.
func trackedDockerfiles(t *testing.T) []string {
	t.Helper()
	var files []string
	for _, line := range strings.Split(gittest.Run(t, repoRoot, "ls-files"), "\n") {
		tracked := strings.TrimSpace(line)
		if tracked == "" || strings.HasPrefix(tracked, "vendor/") || path.Ext(tracked) == ".go" {
			continue
		}
		if strings.Contains(strings.ToLower(path.Base(tracked)), "dockerfile") {
			files = append(files, tracked)
		}
	}
	return files
}

// treeAnchors are names each found in the tree whose reading they prove:
// not anywhere, which a name spelled by a new list would satisfy.
var treeAnchors = map[string]string{
	"ITERION_PERMISSION":        "pkg/",
	"ITERION_SHARD_INDEX":       "cmd/",
	"ITERION_DOTENV_PLANTED":    "internal/",
	"ITERION_TOOL_INPUT":        "pkg/claw/",
	"ITERION_RTK_BIN":           "pkg/plugin/builtin/",
	"ITERION_PI_RUN_ID":         "pkg/backend/delegate/piext/asset/",
	"ITERION_BOT_VARS_ENV_PINS": chartTemplates + "/",
	"ITERION_VERSION":           "Dockerfile",
}

func TestEveryNameTheEngineSpellsHasExactlyOneRow(t *testing.T) {
	seen, blanked, err := scan(os.DirFS(repoRoot), trackedDockerfiles(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range slices.Sorted(maps.Keys(classificationTables)) {
		if blanked[file] == 0 {
			t.Fatalf("blanked no %s* declaration of %s: the classification moved or was renamed, and the census is reading its answer back as names the engine reads", classificationTables[file], file)
		}
	}
	for _, anchor := range slices.Sorted(maps.Keys(treeAnchors)) {
		tree := treeAnchors[anchor]
		if !slices.ContainsFunc(seen[anchor], func(file string) bool { return strings.HasPrefix(file, tree) }) {
			t.Fatalf("the census did not find %s under %s (found in %v): it is not reading what the engine ships", anchor, tree, seen[anchor])
		}
	}
	for _, name := range slices.Sorted(maps.Keys(seen)) {
		if !slices.ContainsFunc(seen[name], func(file string) bool { _, classifies := classificationTables[file]; return !classifies }) {
			t.Fatalf("%s is spelled only by %v, which classify names rather than read them: blank the declaration in classificationTables", name, seen[name])
		}
	}
	for _, breach := range judge(registryRows, seen) {
		t.Error(breach)
	}
}

// The build outputs the census skips must be gitignored whole (a `<dir>/*`
// line): the directories hold build outputs only.
func TestTheCensusSkipsOnlyGitignoredBuildOutputs(t *testing.T) {
	raw, err := os.ReadFile(path.Join(repoRoot, ".gitignore"))
	if err != nil {
		t.Fatalf("read .gitignore: %v", err)
	}
	lines := strings.Split(string(raw), "\n")
	for _, dir := range buildOutputs {
		if !slices.ContainsFunc(lines, func(line string) bool { return strings.TrimSpace(line) == dir+"/*" }) {
			t.Errorf("the census skips %s but .gitignore has no %q line ignoring it whole", dir, dir+"/*")
		}
	}
}

// fixtureTree is a repository holding one spelling per source the census
// reads, and one per place it must skip.
func fixtureTree() fstest.MapFS {
	file := func(s string) *fstest.MapFile { return &fstest.MapFile{Data: []byte(s)} }
	return fstest.MapFS{
		"pkg/a/a.go":                         file(`package a; var _ = "ITERION_FX_PKG"; var _ = "ITERION_FX_FAMILY_"`),
		"pkg/a/exact.go":                     file("//go:build iterion_exact\n\npackage a\n\nvar _ = \"ITERION_FX_TAGGED=%d\"\n"),
		"pkg/a/a_windows.go":                 file(`package a; var _ = "ITERION_FX_WINDOWS"`),
		"pkg/a/raw.go":                       file("package a\n\n// A comment quoting \"ITERION_FX_COMMENT\" and `ITERION_FX_COMMENT_RAW`.\nvar _ = `ITERION_FX_RAW`\nvar _ = \"a sentence naming ITERION_FX_PROSE\"\n"),
		"pkg/a/quoted.go":                    file("package a\n\nvar _ = `export \"ITERION_FX_RAW_QUOTED\"=1`\nvar _ = `process.env[\"ITERION_FX_RAW_INDEX\"]`\nvar _ = \"--env=\\\"ITERION_FX_QUOTE_ESCAPED=1\\\"\"\n"),
		"pkg/a/a_test.go":                    file(`package a; var _ = "ITERION_FX_TEST"`),
		"pkg/a/testdata/t.go":                file(`package t; var _ = "ITERION_FX_TESTDATA"`),
		"pkg/a/manifest.yaml":                file("env: [ITERION_FX_YAML]\n"),
		"pkg/a/ext.mjs":                      file(`const v = process.env.ITERION_FX_MJS;`),
		"pkg/a/notes.md":                     file("ITERION_FX_MARKDOWN\n"),
		"pkg/a/node_modules/m/m.js":          file(`process.env.ITERION_FX_NODE_MODULES`),
		"pkg/server/static/app.js":           file(`process.env.ITERION_FX_STATIC`),
		"pkg/envspec/registry.go":            file(`package envspec; var registryRows = "ITERION_FX_SELF"`),
		"cmd/c/c.go":                         file(`package c; var _ = "ITERION_FX_CMD"`),
		"internal/i/i.go":                    file(`package i; var _ = "ITERION_FX_INTERNAL"`),
		"internal/envtrust/operator.go":      file("package envtrust\n\nvar operatorInfraNames = map[string]bool{\"ITERION_FX_CLASSIFIED\": true}\n\nvar _ = \"ITERION_FX_OPERATOR\"\n"),
		"charts/iterion/templates/d.yaml":    file("- name: ITERION_FX_CHART\n  value: {{ printf \"ITERION_FX_POOL_%s\" .name | quote }}\n"),
		"charts/iterion/fixture/values.yaml": file("ITERION_FX_VALUES: 1\n"),
		"Dockerfile":                         file("ARG ITERION_FX_ARG=1\nENV ITERION_FX_DOCKER=1 \\\n    ITERION_FX_CONTINUED=2\nRUN echo ITERION_FX_RUN=3\nenv ITERION_FX_LOWER=4\nENV ITERION_FX_LEGACY a value=5\nENV A=1\\\nITERION_FX_GLUED=2\n"),
		"crlf/Dockerfile":                    file("FROM scratch\r\nENV A=1 \\\r\n    ITERION_FX_CRLF=2\r\n"),
		"escape/Dockerfile": file("# syntax=docker/dockerfile:1\n# escape=`\nFROM scratch\n" +
			"ENV A=1 `\n# a comment inside the continuation\n    ITERION_FX_COMMENTED=2 `\n\n    ITERION_FX_BLANK=3\n" +
			"ONBUILD ENV ITERION_FX_ONBUILD=4\n" +
			"ENV NOTE=\"ITERION_FX_INVALUE=5 x\" ESCAPED=a`\"ITERION_FX_ESCAPED=6\n" +
			"RUN <<-EOT\n\tENV ITERION_FX_HEREDOC=7\n\tEOT\nENV ITERION_FX_AFTER_HEREDOC=8\n" +
			"RUN echo \\\"x <<EOF\nENV ITERION_FX_IN_BACKSLASH=9\nEOF\n"),
		"heredoc/Dockerfile": file("FROM scratch\n" +
			"RUN echo 'a <<EOF b'\nENV ITERION_FX_AFTER_QUOTED=1\n" +
			"RUN printf '%s\\n' \"x <<END\"\nENV ITERION_FX_AFTER_DQUOTED=2\n" +
			"RUN echo <<-\nENV ITERION_FX_AFTER_BARE_DASH=3\n" +
			"RUN cat > /x << EOF\nENV ITERION_FX_IN_SPACED=4\nEOF\n" +
			"RUN [ -d /x ] || cat <<EOF\nENV ITERION_FX_IN_BRACKET=5\nEOF\n" +
			"RUN [\"sh\", \"-c\", \"cat <<EOF\"]\nENV ITERION_FX_AFTER_EXEC=6\n"),
	}
}

// fixtureDockerfiles are fixtureTree's Dockerfiles.
var fixtureDockerfiles = []string{"Dockerfile", "crlf/Dockerfile", "escape/Dockerfile", "heredoc/Dockerfile"}

func TestTheCensusReadsEverySourceAndSkipsTheRest(t *testing.T) {
	seen, blanked, err := scan(fixtureTree(), fixtureDockerfiles)
	if err != nil {
		t.Fatal(err)
	}
	for name, file := range map[string]string{
		"ITERION_FX_PKG":             "pkg/a/a.go",
		"ITERION_FX_FAMILY_":         "pkg/a/a.go",
		"ITERION_FX_TAGGED":          "pkg/a/exact.go",
		"ITERION_FX_WINDOWS":         "pkg/a/a_windows.go",
		"ITERION_FX_RAW":             "pkg/a/raw.go",
		"ITERION_FX_RAW_QUOTED":      "pkg/a/quoted.go",
		"ITERION_FX_RAW_INDEX":       "pkg/a/quoted.go",
		"ITERION_FX_QUOTE_ESCAPED":   "pkg/a/quoted.go",
		"ITERION_FX_YAML":            "pkg/a/manifest.yaml",
		"ITERION_FX_MJS":             "pkg/a/ext.mjs",
		"ITERION_FX_CMD":             "cmd/c/c.go",
		"ITERION_FX_INTERNAL":        "internal/i/i.go",
		"ITERION_FX_OPERATOR":        "internal/envtrust/operator.go",
		"ITERION_FX_CHART":           "charts/iterion/templates/d.yaml",
		"ITERION_FX_POOL_":           "charts/iterion/templates/d.yaml",
		"ITERION_FX_DOCKER":          "Dockerfile",
		"ITERION_FX_CONTINUED":       "Dockerfile",
		"ITERION_FX_LOWER":           "Dockerfile",
		"ITERION_FX_LEGACY":          "Dockerfile",
		"ITERION_FX_CRLF":            "crlf/Dockerfile",
		"ITERION_FX_COMMENTED":       "escape/Dockerfile",
		"ITERION_FX_BLANK":           "escape/Dockerfile",
		"ITERION_FX_ONBUILD":         "escape/Dockerfile",
		"ITERION_FX_AFTER_HEREDOC":   "escape/Dockerfile",
		"ITERION_FX_AFTER_QUOTED":    "heredoc/Dockerfile",
		"ITERION_FX_AFTER_DQUOTED":   "heredoc/Dockerfile",
		"ITERION_FX_AFTER_BARE_DASH": "heredoc/Dockerfile",
		"ITERION_FX_AFTER_EXEC":      "heredoc/Dockerfile",
	} {
		if !slices.Equal(seen[name], []string{file}) {
			t.Errorf("%s: spelled by %v, want [%s]", name, seen[name], file)
		}
	}
	for _, name := range []string{
		"ITERION_FX_TEST", "ITERION_FX_TESTDATA", "ITERION_FX_MARKDOWN", "ITERION_FX_NODE_MODULES",
		"ITERION_FX_STATIC", "ITERION_FX_SELF", "ITERION_FX_CLASSIFIED", "ITERION_FX_VALUES",
		"ITERION_FX_ARG", "ITERION_FX_RUN", "ITERION_FX_COMMENT", "ITERION_FX_COMMENT_RAW", "ITERION_FX_PROSE",
		"ITERION_FX_GLUED", "ITERION_FX_INVALUE", "ITERION_FX_ESCAPED", "ITERION_FX_HEREDOC",
		"ITERION_FX_IN_BACKSLASH", "ITERION_FX_IN_SPACED", "ITERION_FX_IN_BRACKET",
	} {
		if files, ok := seen[name]; ok {
			t.Errorf("%s: read from %v, a place the census skips", name, files)
		}
	}
	if blanked["internal/envtrust/operator.go"] != 1 {
		t.Errorf("blanked %d declarations of the fixture's operator.go, want 1", blanked["internal/envtrust/operator.go"])
	}
	if len(seen) != 28 {
		t.Errorf("scanned %d names, want the 28 above: %v", len(seen), slices.Sorted(maps.Keys(seen)))
	}
}

// dockerHeredocs opens the heredocs BuildKit's parser opens: each row's want
// is what BuildKit v0.35.1's parser.Parse makes of `RUN <args>`.
func TestDockerHeredocsOpenWhatBuildKitOpens(t *testing.T) {
	for _, c := range []struct {
		args string
		want []heredoc
	}{
		{`echo 'a <<EOF b'`, nil},
		{`printf '%s\n' "x <<END"`, nil},
		{`echo <<-`, nil},
		{`cat <<''`, nil},
		{`cat <<""`, nil},
		{`cat << EOF`, []heredoc{{name: "EOF"}}},
		{`cat <<- EOF`, nil},
		{`cat << -EOF`, []heredoc{{name: "-EOF"}}},
		{`<<-EOT sh`, []heredoc{{name: "EOT", chomp: true}}},
		{`3<<EOF cat`, []heredoc{{name: "EOF"}}},
		{`cat x<<EOF`, nil},
		{`echo \'<<EOF`, nil},
		{`echo \"x <<EOF`, []heredoc{{name: "EOF"}}},
		{`<<A cat - <<B`, []heredoc{{name: "A"}, {name: "B"}}},
		{`cat <<"EOF"`, []heredoc{{name: "EOF"}}},
		{`cat <<'EOF'`, []heredoc{{name: "EOF"}}},
	} {
		if got := dockerHeredocs(c.args); !slices.Equal(got, c.want) {
			t.Errorf("dockerHeredocs(%q) = %v, want %v", c.args, got, c.want)
		}
	}
}

// A heredoc no line ends fails the scan, naming the Dockerfile, rather than
// dropping the rest of the file.
func TestAnUnterminatedHeredocFailsTheScan(t *testing.T) {
	fsys := fixtureTree()
	fsys["open/Dockerfile"] = &fstest.MapFile{Data: []byte("FROM scratch\nRUN cat <<EOF\nENV ITERION_FX_IN_UNTERMINATED=1\n")}
	seen, _, err := scan(fsys, append(slices.Clone(fixtureDockerfiles), "open/Dockerfile"))
	if err == nil {
		t.Fatalf("scan of a Dockerfile whose heredoc no line ends = %v, nil error", slices.Sorted(maps.Keys(seen)))
	}
	if !strings.Contains(err.Error(), "open/Dockerfile") || !strings.Contains(err.Error(), "unterminated heredoc") {
		t.Fatalf("scan error %q, want an unterminated heredoc in open/Dockerfile", err)
	}
}

// The census never reads this package: a row whose only spelling is the
// registry's own is stale, whatever the registry says.
func TestTheRegistryNeverCertifiesItself(t *testing.T) {
	seen, _, err := scan(fixtureTree(), fixtureDockerfiles)
	if err != nil {
		t.Fatal(err)
	}
	breaches := judge([]Var{{Name: "ITERION_FX_SELF", Class: Process, Type: String}}, seen)
	if !slices.Contains(breaches, "stale: the row ITERION_FX_SELF names nothing the engine spells") {
		t.Fatalf("a row spelled only by pkg/envspec/registry.go is not reported stale: %q", breaches)
	}
}

func TestJudgeReportsEveryBreach(t *testing.T) {
	seen := spellings{
		"ITERION_FX_KEPT":    {"pkg/a/a.go"},
		"ITERION_FX_LOST":    {"pkg/b/b.go", "pkg/a/a.go"},
		"ITERION_FX_FAMILY_": {"pkg/c/c.go"},
		"ITERION_FX_TWICE":   {"pkg/a/a.go"},
	}
	rows := []Var{
		{Name: "ITERION_FX_KEPT", Class: Process, Type: String},
		{Name: "ITERION_FX_FAMILY_", Class: Process, Type: String},
		{Name: "ITERION_FX_TWICE", Class: Process, Type: String},
		{Name: "ITERION_FX_TWICE", Class: Guard, Type: String},
		{Name: "ITERION_FX_GONE", Class: Process, Type: String},
	}
	want := []string{
		"duplicate: ITERION_FX_TWICE has 2 rows",
		"unclassified family: ITERION_FX_FAMILY_, spelled first by pkg/c/c.go, ends in an underscore and has no Family row",
		"unclassified: ITERION_FX_LOST, spelled first by pkg/b/b.go, has no row",
		"stale: the row ITERION_FX_GONE names nothing the engine spells",
	}
	if got := judge(rows, seen); !slices.Equal(got, want) {
		t.Fatalf("judge =\n%q\nwant\n%q", got, want)
	}
	rows[1].Family = true
	rows = rows[:3]
	rows = append(rows, Var{Name: "ITERION_FX_LOST", Class: Guard, Type: String})
	if got := judge(rows, seen); len(got) != 0 {
		t.Fatalf("judge of a registry that matches the spellings = %q, want none", got)
	}
}
