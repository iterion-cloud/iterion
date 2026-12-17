package ciguard

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"text/template/parse"
	"unicode"

	"golang.org/x/text/cases"
	"gopkg.in/yaml.v3"

	"github.com/iterion-cloud/iterion/internal/gittest"
)

const sigstoreVerifyWorkflow = "_sigstore-verify.yml"

// sigstoreReserved names what neither file may carry in any YAML value:
// the variables cosign reads (COSIGN_<FLAG> binds every flag; SIGSTORE_
// and TUF_ the trust roots and the identity token), the files that carry
// an environment or a PATH to the steps after a step, and the runner's
// id-token request, which a step could fetch and hand on.
var sigstoreReserved = regexp.MustCompile(`\b(?:COSIGN|SIGSTORE|TUF)_|GITHUB_ENV|GITHUB_PATH|ACTIONS_ID_TOKEN_REQUEST`)

// TestTheSigstoreQualificationSignsOnlyItsSubject: sigstore-qualification.yml
// is the one workflow besides the release signers that runs a signing
// command (TestOnlyTheImageSignerSigns lets it), so it is held here to what
// it signs, in three layers.
//
//  1. The steps, as Go source: the sign job and the verify leg's job are
//     compared step for step, every field, each action by its full
//     owner/repo@sha, to sigstoreSignSteps and sigstoreVerifySteps
//     (cliPinFindings). No reading of shell holds what a run text does (a
//     continuation, an `initialize` that moves the trust root, an
//     environment dump, an `export`, another client); the text itself is
//     held, and `task ci:release-pins` does not write it.
//  2. Both files whole (comments aside) against testdata/release_pins, which
//     `task ci:release-pins` regenerates: a key this test does not name.
//  3. What lies outside the steps, read: dispatch alone, `permissions: {}`,
//     the jobs sign and verify; the sign job with contents read and
//     id-token write, no outputs, a hosted runner, no job-level `if:` or
//     continue-on-error (cliNoEscape), nothing set above its steps
//     (cliExecutionFindings); the verify job a call of _sigstore-verify.yml
//     with contents read, no secrets, `version` alone over the matrix
//     v3.1.5 and v2.5.2; the leg on workflow_call alone with `version` as
//     its one input, contents read alone, the same runner and escape
//     rules; no YAML value of either file naming sigstoreReserved; no other
//     workflow, Taskfile task, script or package.json naming the
//     qualification, by file or by display name (sigstoreOtherNamersFindings,
//     a heuristic).
//
// Mutations seen red with testdata/release_pins regenerated, as a mechanical
// regeneration would leave them: in the sign job, an image sign after `;`,
// `--key=k.key` after `2>&1`, another Fulcio after `>&2`, README.md through
// `<<<` and stdin, a signature over README.md, a backslash-newline splitting
// the verb and the subject, `cosign initialize --mirror=…` or `--staging`,
// a hand-written TUF remote.json, `curl --data-raw "$(env)"`, `export
// HTTPS_PROXY=…`, a python signing client, an eval-built cosign function, a
// download over the subject, a second writer through `q/./subject.txt` or
// `q/sub$'j'ect.txt`, `if: false` on a step or on the job, HTTPS_PROXY in a
// step's env; in the leg, `cosign initialize` in its version check, `jq -s`
// for `jq -s -e` in the hold, a job-level `if:`, continue-on-error on the
// hold; around them, a `push:` trigger, `id-token: write` on the verify
// call, `secrets: inherit`, a v2.5.2-only matrix, `outputs:` on the sign
// job, a `shell:` template, `COSIGN_KEY` as an escaped YAML key, a
// workflow dispatching the qualification by file, by display name, by
// `ſigstore`, by `sigstore-"qualification".yml`, a continuation, `$'q'`,
// `${{ 'qualification' }}` or an apostrophe in the display name, a Task
// template, a Task action that renders nothing, a Task string escape
// (`{{"qu\x61lification"}}`) inside a range, with, block or define body, a
// `{{/*` … `*/}}` cloak in
// a script, a workflow, a package.json or the Taskfile, a percent escape
// split by quotes, a package.json postinstall, a tracked package.json in a
// dot-directory, a tracked package.json whose path begins with a space
// beside a clean decoy at the trimmed path, a job of image.yml calling the
// leg, another commit of an action under a plain, quoted, next-line or
// flow-mapping `uses` key.
func TestTheSigstoreQualificationSignsOnlyItsSubject(t *testing.T) {
	var findings []string
	qualPath := filepath.Join(workflowDir, sigstoreQualification)
	legPath := filepath.Join(workflowDir, sigstoreVerifyWorkflow)
	for _, path := range []string{qualPath, legPath} {
		name := filepath.Base(path)
		got := yamlValue(t, mustRead(t, path))
		want := yamlValue(t, mustRead(t, filepath.Join(releasePinsDir, name)))
		if d := firstDifference(name, got, want); d != "" {
			findings = append(findings, fmt.Sprintf("%s differs from its pin %s: %s (a reviewed change regenerates it with `task ci:release-pins`)", name, filepath.Join(releasePinsDir, name), d))
		}
		findings = append(findings, sigstoreReservedFindings(t, path)...)
	}

	qual := readCLIWorkflow(t, qualPath)
	findings = append(findings, cliPinFindings(qualPath+" job sign", qual.Jobs["sign"].Steps, sigstoreSignSteps())...)
	findings = append(findings, cliHostedFindings(qualPath, qual, "sign")...)
	findings = append(findings, cliNoEscape(qualPath, qual, "sign", "verify")...)
	findings = append(findings, cliExecutionFindings(qualPath, qual, "sign")...)
	wf := readImageWorkflow(t, sigstoreQualification)
	// The decoded keys: an alias key reads as the trigger GitHub resolves.
	if keys := slices.Sorted(maps.Keys(qual.On)); !slices.Equal(keys, []string{"workflow_dispatch"}) {
		findings = append(findings, fmt.Sprintf("%s is triggered by %v, want workflow_dispatch alone", sigstoreQualification, keys))
	}
	if wf.Permissions.Kind != yaml.MappingNode || len(wf.Permissions.Content) != 0 {
		findings = append(findings, fmt.Sprintf("%s does not set `permissions: {}`: each job names its own", sigstoreQualification))
	}
	if jobs := slices.Sorted(maps.Keys(wf.Jobs)); !slices.Equal(jobs, []string{"sign", "verify"}) {
		findings = append(findings, fmt.Sprintf("%s has jobs %v, want sign and verify", sigstoreQualification, jobs))
	}
	if sign, ok := wf.Jobs["sign"]; ok {
		if want := map[string]string{"contents": "read", "id-token": "write"}; !maps.Equal(sign.Permissions, want) {
			findings = append(findings, fmt.Sprintf("%s job sign grants %v, want %v", sigstoreQualification, sign.Permissions, want))
		}
		if len(sign.Outputs) != 0 {
			findings = append(findings, fmt.Sprintf("%s job sign has outputs %v: what it hands on is the artifact, read by the probe", sigstoreQualification, slices.Sorted(maps.Keys(sign.Outputs))))
		}
	}
	doc, _ := yamlValue(t, mustRead(t, qualPath)).(map[string]any)
	jobs, _ := doc["jobs"].(map[string]any)
	verify, _ := jobs["verify"].(map[string]any)
	if keys := slices.Sorted(maps.Keys(verify)); !slices.Equal(keys, []string{"needs", "permissions", "strategy", "uses", "with"}) {
		findings = append(findings, fmt.Sprintf("%s job verify sets %v, want needs, permissions, strategy, uses and with alone (no secrets, no if)", sigstoreQualification, keys))
	}
	if verify["uses"] != "./.github/workflows/"+sigstoreVerifyWorkflow {
		findings = append(findings, fmt.Sprintf("%s job verify is not a call of %s", sigstoreQualification, sigstoreVerifyWorkflow))
	}
	if perms, _ := verify["permissions"].(map[string]any); len(perms) != 1 || perms["contents"] != "read" {
		findings = append(findings, fmt.Sprintf("%s job verify grants %v, want contents read alone", sigstoreQualification, verify["permissions"]))
	}
	if with, _ := verify["with"].(map[string]any); len(with) != 1 || with["version"] != "${{ matrix.version }}" {
		findings = append(findings, fmt.Sprintf("%s job verify passes %v, want version: ${{ matrix.version }} alone", sigstoreQualification, verify["with"]))
	}
	wantStrategy := map[string]any{"fail-fast": false, "matrix": map[string]any{"version": []any{"v3.1.5", "v2.5.2"}}}
	if d := firstDifference(sigstoreQualification+" jobs.verify.strategy", verify["strategy"], wantStrategy); d != "" {
		findings = append(findings, fmt.Sprintf("%s: the verify matrix is v3.1.5, held, and v2.5.2, recorded, neither failing the other: %s", sigstoreQualification, d))
	}

	leg := readCLIWorkflow(t, legPath)
	if keys := slices.Sorted(maps.Keys(leg.On)); !slices.Equal(keys, []string{"workflow_call"}) {
		findings = append(findings, fmt.Sprintf("%s is triggered by %v, want workflow_call alone", sigstoreVerifyWorkflow, keys))
	}
	legDoc, _ := yamlValue(t, mustRead(t, legPath)).(map[string]any)
	on, _ := legDoc["on"].(map[string]any)
	call, _ := on["workflow_call"].(map[string]any)
	inputs, _ := call["inputs"].(map[string]any)
	if keys := slices.Sorted(maps.Keys(call)); !slices.Equal(keys, []string{"inputs"}) || !slices.Equal(slices.Sorted(maps.Keys(inputs)), []string{"version"}) {
		findings = append(findings, fmt.Sprintf("%s takes %v (inputs %v), want the input version alone", sigstoreVerifyWorkflow, keys, slices.Sorted(maps.Keys(inputs))))
	}
	if len(leg.Permissions) != 0 {
		findings = append(findings, fmt.Sprintf("%s grants %v at the workflow level: the job names its own", sigstoreVerifyWorkflow, leg.Permissions))
	}
	if jobs := slices.Sorted(maps.Keys(leg.Jobs)); !slices.Equal(jobs, []string{"verify"}) {
		findings = append(findings, fmt.Sprintf("%s has jobs %v, want verify alone", sigstoreVerifyWorkflow, jobs))
	}
	if want := map[string]string{"contents": "read"}; !maps.Equal(leg.Jobs["verify"].Permissions, want) {
		findings = append(findings, fmt.Sprintf("%s job verify grants %v, want %v", sigstoreVerifyWorkflow, leg.Jobs["verify"].Permissions, want))
	}
	findings = append(findings, cliPinFindings(legPath+" job verify", leg.Jobs["verify"].Steps, sigstoreVerifySteps())...)
	findings = append(findings, cliHostedFindings(legPath, leg, "verify")...)
	findings = append(findings, cliNoEscape(legPath, leg, "verify")...)
	findings = append(findings, cliExecutionFindings(legPath, leg, "verify")...)

	findings = append(findings, sigstoreOtherNamersFindings(t)...)
	for _, f := range findings {
		t.Error(f)
	}
}

// sigstoreScalars lists every scalar of a YAML document as decoded, keys
// included: an escape in a quoted scalar spells what GitHub reads.
func sigstoreScalars(t *testing.T, src []byte) []string {
	t.Helper()
	var doc yaml.Node
	if err := yamlSingle(src, &doc); err != nil {
		t.Fatal(err)
	}
	var out []string
	var walk func(*yaml.Node)
	walk = func(n *yaml.Node) {
		if n.Kind == yaml.ScalarNode {
			out = append(out, n.Value)
		}
		for _, c := range n.Content {
			walk(c)
		}
	}
	walk(&doc)
	return out
}

// sigstoreReservedFindings: a decoded YAML value of a file that names
// sigstoreReserved.
func sigstoreReservedFindings(t *testing.T, path string) []string {
	t.Helper()
	var findings []string
	for _, s := range sigstoreScalars(t, mustRead(t, path)) {
		for _, line := range strings.Split(s, "\n") {
			if m := sigstoreReserved.FindString(shellQuoteRemoval(line)); m != "" {
				findings = append(findings, fmt.Sprintf("%s names %s in %q: no value of the qualification sets a variable cosign reads, carries an environment or PATH to later steps, or requests the id-token", filepath.Base(path), m, strings.TrimSpace(line)))
			}
		}
	}
	return findings
}

// sigstoreTaskReadings: a Taskfile value as written, as Task's template
// parser leaves it (comments gone, the whitespace a trim marker eats gone,
// every other action kept), as its top-level text alone (every action
// dropped, one that renders nothing included), as its literal text (each
// template text and each string literal's decoded value, so
// {{"qu\x61lification"}} reads as qualification), and the same two readings
// (its own text alone, its literal text) of each associated template (the
// body a {{define}} or {{block}} names), read on its own so two templates'
// texts are never joined into a name. A value the parser refuses is read
// as written.
func sigstoreTaskReadings(s string) []string {
	trees := map[string]*parse.Tree{}
	tr := parse.New("taskfile")
	tr.Mode = parse.SkipFuncCheck
	if _, err := tr.Parse(s, "", "", trees); err != nil {
		return []string{s}
	}
	readings := []string{s, tr.Root.String(), sigstoreTaskText(tr.Root), sigstoreTaskLiterals(tr.Root)}
	for _, name := range slices.Sorted(maps.Keys(trees)) {
		if t := trees[name]; t != tr && t.Root != nil {
			readings = append(readings, sigstoreTaskText(t.Root), sigstoreTaskLiterals(t.Root))
		}
	}
	return readings
}

// sigstoreTaskText is a tree's own text: the text nodes directly in its root
// list, every action left out as one that renders nothing would be.
func sigstoreTaskText(root *parse.ListNode) string {
	if root == nil {
		return ""
	}
	var b strings.Builder
	for _, n := range root.Nodes {
		if tn, ok := n.(*parse.TextNode); ok {
			b.Write(tn.Text)
		}
	}
	return b.String()
}

// sigstoreTaskLiterals renders a parse tree as its literal text: every
// template text and every string literal's decoded value, in source order,
// the rest left out. It descends into every node that carries a body or a
// pipeline: an action, a command, a pipeline, a chain, a template call, and
// the branches and lists of if, range and with.
func sigstoreTaskLiterals(n parse.Node) string {
	var b strings.Builder
	var walk func(parse.Node)
	walk = func(n parse.Node) {
		switch x := n.(type) {
		case *parse.ListNode:
			if x == nil {
				return
			}
			for _, c := range x.Nodes {
				walk(c)
			}
		case *parse.TextNode:
			if x != nil {
				b.Write(x.Text)
			}
		case *parse.StringNode:
			if x != nil {
				b.WriteString(x.Text)
			}
		case *parse.ActionNode:
			if x != nil {
				walk(x.Pipe)
			}
		case *parse.PipeNode:
			if x == nil {
				return
			}
			for _, c := range x.Cmds {
				walk(c)
			}
		case *parse.CommandNode:
			if x == nil {
				return
			}
			for _, a := range x.Args {
				walk(a)
			}
		case *parse.IfNode:
			if x != nil {
				walk(x.Pipe)
				walk(x.List)
				walk(x.ElseList)
			}
		case *parse.RangeNode:
			if x != nil {
				walk(x.Pipe)
				walk(x.List)
				walk(x.ElseList)
			}
		case *parse.WithNode:
			if x != nil {
				walk(x.Pipe)
				walk(x.List)
				walk(x.ElseList)
			}
		case *parse.ChainNode:
			if x != nil {
				walk(x.Node)
			}
		case *parse.TemplateNode:
			if x != nil {
				walk(x.Pipe)
			}
		}
	}
	walk(n)
	return b.String()
}

// sigstorePercent is a percent escape, which GitHub decodes in an API path
// (a workflow's file name at /actions/workflows/<name>).
var sigstorePercent = regexp.MustCompile(`%[0-9A-Fa-f]{2}`)

// sigstoreOtherNamersFindings: another file a workflow runs that names the
// qualification (by file or display name) or its leg: a workflow, the
// Taskfile, a script under scripts/, ci/ or docs/scripts/, a tracked
// package.json (its scripts run on install) outside node_modules and vendor.
// The names and the text are read through one normalisation: whitespace,
// quotes, backslashes, backquotes, `$`, `(`, `)`, `{` and `}` dropped, then
// percent escapes decoded (GitHub decodes an API path once), then the drop
// again, and the rest case-folded (full folding, at least as broad as gh's
// strings.EqualFold for a display name: ſ is s). What bash or a GitHub
// expression joins back (`sigstore-"qualification"`, a continuation, `$'q'`,
// `$()`, `${{ 'qualification' }}`, `%2"D"`) reads as the name. A workflow
// is read as decoded YAML values (its comments aside); the Taskfile too,
// each value also through sigstoreTaskReadings, as Task renders it
// (`{{- "qualification"}}`, `{{/* */}}`, `{{$x := 1}}`); a package.json as
// decoded JSON keys and strings; a script as text. Only the Taskfile is
// read as a template: elsewhere `{{/*` is text, and what follows it runs.
// This is a heuristic: an ANSI-C escape, a glob, a name split across a
// template's control structure, computed at run time, or the workflow's
// numeric id escapes it. The Taskfile readings do not execute the template
// (#4494): a declaration or assignment renders no text yet its string
// literal joins the literal reading and nothing joins the text-alone one,
// so `sigstore-{{$x := "x"}}{{"qualification"}}.yml` reads as
// `sigstore-xqualification.yml` there and `sigstore-.yml` in the text
// reading, while Task renders sigstore-qualification.yml.
func sigstoreOtherNamersFindings(t *testing.T) []string {
	t.Helper()
	fold := cases.Fold()
	drop := func(s string) string {
		return strings.Map(func(r rune) rune {
			if unicode.IsSpace(r) || strings.ContainsRune("'\"\\`$(){}", r) {
				return -1
			}
			return r
		}, s)
	}
	norm := func(s string) string {
		s = sigstorePercent.ReplaceAllStringFunc(drop(s), func(m string) string {
			b, err := strconv.ParseUint(m[1:], 16, 8)
			if err != nil {
				return m
			}
			return string(rune(b))
		})
		return fold.String(drop(s))
	}
	display, _ := yamlValue(t, mustRead(t, filepath.Join(workflowDir, sigstoreQualification))).(map[string]any)["name"].(string)
	if display == "" {
		t.Fatalf("%s has no name:", sigstoreQualification)
	}
	var names []string
	for _, n := range []string{"sigstore-qualification", strings.TrimSuffix(sigstoreVerifyWorkflow, ".yml"), display} {
		names = append(names, norm(n))
	}
	named := func(s string) bool {
		s = norm(s)
		return slices.ContainsFunc(names, func(n string) bool { return strings.Contains(s, n) })
	}
	var findings []string
	paths, err := filepath.Glob(filepath.Join(workflowDir, "*.y*ml"))
	if err != nil || len(paths) < 10 {
		t.Fatalf("read %d workflows from %s (err %v): the guard would hold nothing", len(paths), workflowDir, err)
	}
	const taskfile = "../../Taskfile.yml"
	paths = append(paths, taskfile)
	for _, path := range paths {
		base := filepath.Base(path)
		if base == sigstoreQualification || base == sigstoreVerifyWorkflow {
			continue
		}
		for _, s := range sigstoreScalars(t, mustRead(t, path)) {
			readings := []string{s}
			if path == taskfile {
				readings = sigstoreTaskReadings(s)
			}
			if slices.ContainsFunc(readings, named) {
				findings = append(findings, fmt.Sprintf("%s names the Sigstore qualification or its leg in %q: only an operator's dispatch runs it", path, firstLine(s)))
			}
		}
	}
	// Every tracked manifest, dot-directories included; a checkout nested
	// in the tree (a worktree, a clone) is not part of it.
	manifests := 0
	// git's stdout as it is, NUL-terminated paths: a helper that trims would
	// eat a leading space of a path, and the trimmed path is another file.
	listed, err := gittest.Cmd("../..", "ls-files", "-z", "--", ":(glob)**/package.json").Output()
	if err != nil {
		t.Fatalf("git ls-files: %v", err)
	}
	for _, f := range strings.Split(string(listed), "\x00") {
		if f == "" || slices.ContainsFunc(strings.Split(f, "/"), func(c string) bool { return c == "node_modules" || c == "vendor" }) {
			continue
		}
		manifests++
		path := filepath.Join("../..", f)
		dec := json.NewDecoder(bytes.NewReader(bytes.TrimPrefix(mustRead(t, path), []byte("\xef\xbb\xbf"))))
		dec.UseNumber()
		var doc any
		if err := dec.Decode(&doc); err != nil {
			t.Fatalf("decode %s: %v", path, err)
		}
		if _, err := dec.Token(); err != io.EOF {
			t.Fatalf("decode %s: data after the JSON document", path)
		}
		for _, s := range sigstoreJSONStrings(doc) {
			if named(s) {
				findings = append(findings, fmt.Sprintf("%s names the Sigstore qualification or its leg in %q: only an operator's dispatch runs it", path, firstLine(s)))
			}
		}
	}
	if manifests < 5 {
		t.Fatalf("read %d tracked package.json files: the guard would miss what an install runs", manifests)
	}
	for _, dir := range []string{"../../scripts", "../../ci", "../../docs/scripts"} {
		files := 0
		err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			files++
			src, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			if named(string(src)) {
				findings = append(findings, fmt.Sprintf("%s names the Sigstore qualification or its leg: only an operator's dispatch runs it", path))
			}
			return nil
		})
		if err != nil || files == 0 {
			t.Fatalf("read %d files under %s (err %v): the guard would hold nothing there", files, dir, err)
		}
	}
	return findings
}

// sigstoreJSONStrings lists every key and string value of a decoded JSON
// document.
func sigstoreJSONStrings(v any) []string {
	switch x := v.(type) {
	case string:
		return []string{x}
	case map[string]any:
		var out []string
		for _, k := range slices.Sorted(maps.Keys(x)) {
			out = append(out, k)
			out = append(out, sigstoreJSONStrings(x[k])...)
		}
		return out
	case []any:
		var out []string
		for _, e := range x {
			out = append(out, sigstoreJSONStrings(e)...)
		}
		return out
	}
	return nil
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	return strings.TrimSpace(line)
}
