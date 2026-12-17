package ciguard

import (
	"bufio"
	"bytes"
	"fmt"
	"go/ast"
	"go/types"
	"os"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/internal/modtypes"
	"github.com/iterion-cloud/iterion/internal/sweepwalk"
)

// The class guard of the value transports (ADR-181 D8, Exact P9b, #3961).
// In an Exact run a value that crosses a backend or a sandbox keeps its
// lexeme and its integer range: it is read through the run's value contract
// (delegate.ValueContract — valuecodec.DecodeJSON under the exact contract),
// never through encoding/json into an untyped Go value, which turns every
// JSON number into a float64. This guard holds every such decode of the
// value-path packages to a census built from the tree:
//
//   - TestValuePathDecodesAreOnTheCensus: each (file, function) that calls
//     json.Unmarshal or (*json.Decoder).Decode into a binary64 sink, and its
//     count, is on testdata/value-path-decodes.tsv with a tagged reason, and
//     each line of the census still names such a site, both ways;
//   - TestValuePathDecodeDetectorSeesEverySink: the detector answers on the
//     types the checker resolved — an alias, a named map, a generic target, a
//     decoder whatever its name — and on no typed target;
//   - TestValuePathDecodeCensusRefusesAPlantedDecode: a decode planted in a
//     value-path function is off the census and refused.
//
// A binary64 sink is a target whose type, behind its pointers, is an
// interface (`any`), a type parameter, a map, slice or array whose elements
// are one, or a struct with a field encoding/json fills that is one (an
// exported or promoted field no `json:"-"` tag skips and no shallower field
// of its JSON name shadows): what encoding/json fills with float64 numbers.
// So the exact arm of delegate.DecodeIOResult, whose json.RawMessage Output
// shadows IOResult.Output, is no sink, and its legacy arm is one. A target
// with its own UnmarshalJSON decodes itself and is no sink; its body is
// judged where it calls the decoder. A decoder taken as a value
// (`decode := json.Unmarshal`, a method value `dec.Decode`, an argument) is
// a site whatever it decodes into: the guard cannot see its target.
//
// A decode outside the swept packages is out of the guard's reach, and the
// path that reaches it is held where it enters them. The MCP client
// (go-sdk) decodes a tool's structuredContent into binary64 numbers before
// pkg/backend/mcp reads it, so its reader refuses it in an Exact run
// (exactStructuredRefusal), held by pkg/backend/mcp/exact_values_test.go.
// The board's native action transport (pkg/dispatcher/native/boardops)
// decodes its answer into binary64 numbers, so the executor refuses an Exact
// run's call to it before it runs (refuseInexactActionTransport), held by
// pkg/backend/model/exact_actions_test.go.
//
// The census is debt with an owner, not a licence (valuePathDecodeTags): a
// new value-path decode goes through the run's value contract, not onto the
// census.

// valuePathPackages are the packages a run's values cross a backend or a
// sandbox in: the tools a node calls (the registry and the MCP client) among
// them, since a tool node's output is its tool's text, and the connector
// executor, whose decoded answer is an action node's output.
var valuePathPackages = []string{
	"github.com/iterion-cloud/iterion/pkg/backend/delegate",
	"github.com/iterion-cloud/iterion/pkg/backend/mcp",
	"github.com/iterion-cloud/iterion/pkg/backend/model",
	"github.com/iterion-cloud/iterion/pkg/backend/tool",
	"github.com/iterion-cloud/iterion/pkg/connector/exec",
	"github.com/iterion-cloud/iterion/pkg/scripthost",
}

// valuePathDecodeTags are the reasons a census line may give. The tag opens
// the reason ("config: ...").
var valuePathDecodeTags = map[string]string{
	"legacy":     "the legacy arm of a reading the run's value contract selects: byte for byte the reading a legacy run has always had",
	"lexeme":     "a decoder that keeps every number as its lexeme (UseNumber): no binary64 on the way",
	"config":     "an operator or workspace configuration document, never a run value: settings hooks, a schema, a persisted envelope's own fields",
	"error":      "a provider's error body or frame, read for its message",
	"decision":   "a tool's input read to decide on the call (permission, hook, routing, a hint for a log line) while the call runs on the raw bytes",
	"transcript": "a model conversation (history, capture, replay): the transcript, not a run value; its exact twin is a named P9b follow-up",
	"frozen":     "a backend that refuses an Exact run's task before it runs (ADR-178: claude_code and the CLI agents, refuseInexactBackend), so no Exact value reaches it",
	"tool":       "a built-in tool's own arguments, consumed by the tool; a built-in whose arguments cross into its result or an outbound request reads them through the run's value contract",
	"typed":      "an `any` parameter its callers hand a pointer to a typed wire struct, whose value fields stay json.RawMessage or text",
}

const valuePathDecodeCensusFile = "testdata/value-path-decodes.tsv"

// valuePathDecodeSite is one function's decodes into a binary64 sink.
type valuePathDecodeSite struct {
	file, function string
}

func (s valuePathDecodeSite) String() string { return s.file + "\t" + s.function }

// valuePathDecodeEntry is one census line.
type valuePathDecodeEntry struct {
	count  int
	reason string
	line   int
}

// jsonDecodeIdent is the identifier call names its function by: the call
// itself for `f(...)`, the selector for `x.f(...)`; nil for any other form.
func jsonDecodeIdent(call *ast.CallExpr) *ast.Ident {
	switch fun := ast.Unparen(call.Fun).(type) {
	case *ast.Ident:
		return fun
	case *ast.SelectorExpr:
		return fun.Sel
	}
	return nil
}

// jsonDecodeName is the decoder id refers to — encoding/json.Unmarshal or
// (*encoding/json.Decoder).Decode — or "".
func jsonDecodeName(info *types.Info, id *ast.Ident) string {
	if id == nil {
		return ""
	}
	fn, ok := info.Uses[id].(*types.Func)
	if !ok {
		return ""
	}
	switch name := fn.Origin().FullName(); name {
	case "encoding/json.Unmarshal", "(*encoding/json.Decoder).Decode":
		return name
	}
	return ""
}

// jsonDecodeFunc reports whether id refers to a JSON decoder.
func jsonDecodeFunc(info *types.Info, id *ast.Ident) bool {
	return jsonDecodeName(info, id) != ""
}

// jsonDecodeTarget reports which argument of call is its decode target: the
// second of encoding/json.Unmarshal, the first of (*json.Decoder).Decode.
func jsonDecodeTarget(info *types.Info, call *ast.CallExpr) (ast.Expr, bool) {
	switch jsonDecodeName(info, jsonDecodeIdent(call)) {
	case "encoding/json.Unmarshal":
		if len(call.Args) == 2 {
			return call.Args[1], true
		}
	case "(*encoding/json.Decoder).Decode":
		if len(call.Args) == 1 {
			return call.Args[0], true
		}
	}
	return nil, false
}

// binary64Sink reports whether a decode target of type t is a binary64 sink.
func binary64Sink(t types.Type) bool {
	if p, ok := types.Unalias(t).(*types.Pointer); ok {
		t = p.Elem()
	}
	return sinkType(t, map[types.Type]bool{})
}

func sinkType(t types.Type, seen map[types.Type]bool) bool {
	t = types.Unalias(t)
	if seen[t] {
		return false
	}
	seen[t] = true
	if decodesItself(t) {
		return false
	}
	switch u := t.(type) {
	case *types.TypeParam:
		return true
	case *types.Named:
		return sinkType(u.Underlying(), seen)
	case *types.Interface:
		return true
	case *types.Pointer:
		return sinkType(u.Elem(), seen)
	case *types.Map:
		return sinkType(u.Elem(), seen)
	case *types.Slice:
		return sinkType(u.Elem(), seen)
	case *types.Array:
		return sinkType(u.Elem(), seen)
	case *types.Struct:
		return structSink(u, seen)
	}
	return false
}

// structSink reports whether encoding/json fills a binary64 sink through a
// field of s it decodes into: an exported field, or a field promoted from an
// embedded struct, that no `json:"-"` tag skips and no shallower field of
// the same JSON name shadows (encoding/json's dominance rule; two fields of
// one name at one depth both count, so an ambiguity is judged a sink).
func structSink(s *types.Struct, seen map[types.Type]bool) bool {
	level := []*types.Struct{s}
	taken := map[string]bool{}
	walked := map[types.Type]bool{}
	for len(level) > 0 {
		var next []*types.Struct
		named := map[string]bool{}
		for _, st := range level {
			for i := range st.NumFields() {
				f := st.Field(i)
				tag := reflect.StructTag(st.Tag(i)).Get("json")
				if tag == "-" {
					continue
				}
				name, _, _ := strings.Cut(tag, ",")
				if f.Embedded() && name == "" {
					inner := types.Unalias(f.Type())
					if p, ok := inner.(*types.Pointer); ok {
						inner = types.Unalias(p.Elem())
					}
					if body, ok := inner.Underlying().(*types.Struct); ok {
						if !walked[inner] {
							walked[inner] = true
							next = append(next, body)
						}
						continue
					}
				}
				if !f.Exported() {
					continue
				}
				if name == "" {
					name = f.Name()
				}
				if taken[name] {
					continue
				}
				named[name] = true
				if sinkType(f.Type(), seen) {
					return true
				}
			}
		}
		for name := range named {
			taken[name] = true
		}
		level = next
	}
	return false
}

// decodesItself reports whether t or *t has an UnmarshalJSON method.
func decodesItself(t types.Type) bool {
	for _, candidate := range []types.Type{t, types.NewPointer(t)} {
		set := types.NewMethodSet(candidate)
		for i := range set.Len() {
			if set.At(i).Obj().Name() == "UnmarshalJSON" {
				return true
			}
		}
	}
	return false
}

// valuePathDecodes returns the binary64-sink decodes of p's files by
// (file, function), the function as the bare-read census writes it
// (funcDeclName). A function literal counts toward the declaration that
// holds it; a package-level initializer toward "<package>".
func valuePathDecodes(p *modtypes.Package) map[valuePathDecodeSite]int {
	out := map[valuePathDecodeSite]int{}
	for i, f := range p.Files {
		rel := p.FileRels[i]
		inspect := func(fn string, n ast.Node) {
			called := map[*ast.Ident]bool{}
			ast.Inspect(n, func(n ast.Node) bool {
				switch n := n.(type) {
				case *ast.CallExpr:
					target, ok := jsonDecodeTarget(p.Info, n)
					if !ok {
						return true
					}
					called[jsonDecodeIdent(n)] = true
					if tv, ok := p.Info.Types[target]; ok && binary64Sink(tv.Type) {
						out[valuePathDecodeSite{rel, fn}]++
					}
				case *ast.Ident:
					// A decoder taken as a value (`decode := json.Unmarshal`,
					// a method value `dec.Decode`, an argument) decodes where
					// the guard cannot see its target: the reference itself is
					// the site.
					if !called[n] && jsonDecodeFunc(p.Info, n) {
						out[valuePathDecodeSite{rel, fn}]++
					}
				}
				return true
			})
		}
		for _, d := range f.Decls {
			if fd, ok := d.(*ast.FuncDecl); ok {
				inspect(funcDeclName(fd), fd)
				continue
			}
			inspect("<package>", d)
		}
	}
	return out
}

// parseValuePathDecodeCensus parses the census: comment lines open with #,
// every other line is file, function, count and reason, tab-separated, the
// reason opening with a known tag.
func parseValuePathDecodeCensus(raw []byte) (map[valuePathDecodeSite]valuePathDecodeEntry, error) {
	out := map[valuePathDecodeSite]valuePathDecodeEntry{}
	sc := bufio.NewScanner(bytes.NewReader(raw))
	line := 0
	for sc.Scan() {
		line++
		text := sc.Text()
		if strings.TrimSpace(text) == "" || strings.HasPrefix(text, "#") {
			continue
		}
		fields := strings.Split(text, "\t")
		if len(fields) != 4 {
			return nil, fmt.Errorf("%s:%d: want file, function, count and reason, tab-separated, got %d fields", valuePathDecodeCensusFile, line, len(fields))
		}
		count, err := strconv.Atoi(fields[2])
		if err != nil || count < 1 {
			return nil, fmt.Errorf("%s:%d: count %q is no positive integer", valuePathDecodeCensusFile, line, fields[2])
		}
		tag, rest, ok := strings.Cut(fields[3], ": ")
		if _, known := valuePathDecodeTags[tag]; !ok || !known || strings.TrimSpace(rest) == "" {
			return nil, fmt.Errorf("%s:%d: the reason %q opens with no known tag and a reason (%v)", valuePathDecodeCensusFile, line, fields[3], sortedTags())
		}
		site := valuePathDecodeSite{fields[0], fields[1]}
		if _, dup := out[site]; dup {
			return nil, fmt.Errorf("%s:%d: %s is listed twice", valuePathDecodeCensusFile, line, site)
		}
		out[site] = valuePathDecodeEntry{count: count, reason: fields[3], line: line}
	}
	return out, sc.Err()
}

func sortedTags() []string {
	tags := make([]string, 0, len(valuePathDecodeTags))
	for tag := range valuePathDecodeTags {
		tags = append(tags, tag)
	}
	sort.Strings(tags)
	return tags
}

// valuePathCensusProblems compares the sites of the tree with the census.
func valuePathCensusProblems(sites map[valuePathDecodeSite]int, census map[valuePathDecodeSite]valuePathDecodeEntry) []string {
	var problems []string
	for site, n := range sites {
		entry, listed := census[site]
		switch {
		case !listed:
			problems = append(problems, fmt.Sprintf("%s %s decodes %d JSON value(s) into a binary64 sink and is not on the census: read a run's value through its value contract (delegate.ValueContract, ADR-181 D8); a decode that is no value path is listed with its reason in %s:\n\t%s\t%d\t<tag>: <reason>", site.file, site.function, n, valuePathDecodeCensusFile, site, n))
		case entry.count < n:
			problems = append(problems, fmt.Sprintf("%s:%d: %s %s decodes %d JSON value(s) into a binary64 sink, the census allows %d: read the new one through the run's value contract (ADR-181 D8)", valuePathDecodeCensusFile, entry.line, site.file, site.function, n, entry.count))
		case entry.count > n:
			problems = append(problems, fmt.Sprintf("%s:%d: %s %s decodes %d JSON value(s) into a binary64 sink now, the census still allows %d: lower the count, so the census says only what is true", valuePathDecodeCensusFile, entry.line, site.file, site.function, n, entry.count))
		}
	}
	for site, entry := range census {
		if _, ok := sites[site]; !ok {
			problems = append(problems, fmt.Sprintf("%s:%d: %s %s no longer decodes into a binary64 sink: drop the line, so the census says only what is true", valuePathDecodeCensusFile, entry.line, site.file, site.function))
		}
	}
	sort.Strings(problems)
	return problems
}

func loadValuePathSites(t *testing.T) (*modtypes.Module, map[valuePathDecodeSite]int) {
	t.Helper()
	m, err := modtypes.Load(sweepwalk.ModuleRoot(t))
	if err != nil {
		t.Fatal(err)
	}
	sites := map[valuePathDecodeSite]int{}
	for _, path := range valuePathPackages {
		p := m.Package(path)
		if p == nil || len(p.Files) == 0 {
			t.Fatalf("the module has no package %s to sweep: a sweep that reads nothing passes over anything", path)
		}
		for site, n := range valuePathDecodes(p) {
			sites[site] += n
		}
	}
	return m, sites
}

func TestValuePathDecodesAreOnTheCensus(t *testing.T) {
	raw, err := os.ReadFile(valuePathDecodeCensusFile)
	if err != nil {
		t.Fatalf("read the census: %v", err)
	}
	census, err := parseValuePathDecodeCensus(raw)
	if err != nil {
		t.Fatal(err)
	}
	_, sites := loadValuePathSites(t)
	// The legacy arm of the contract's own reading is a site of the sweep:
	// a sweep that does not see it sees nothing.
	if sites[valuePathDecodeSite{"pkg/backend/delegate/value_contract.go", "ValueContract.DecodeObject"}] == 0 {
		t.Fatal("the sweep does not see the legacy arm of delegate.ValueContract.DecodeObject: a sweep that sees nothing passes over anything")
	}
	for _, p := range valuePathCensusProblems(sites, census) {
		t.Error(p)
	}
}

// The detector answers on the checker's types, in every spelling a decode
// into a binary64 sink takes, and on no typed target.
func TestValuePathDecodeDetectorSeesEverySink(t *testing.T) {
	m, err := modtypes.Load(sweepwalk.ModuleRoot(t))
	if err != nil {
		t.Fatal(err)
	}
	src := `package probe

import (
	"bytes"
	stdjson "encoding/json"
	"encoding/json"
)

type object = map[string]any
type named map[string]any
type list []any
type typed struct{ N int }
type raw map[string]json.RawMessage
type self struct{ m map[string]any }
type wrapped struct{ Output map[string]any }
type inner struct{ Output map[string]any }
type promoted struct{ inner }
type shadowed struct {
	inner
	Output json.RawMessage
}

func (s *self) UnmarshalJSON(b []byte) error { return nil }

func intoAny(b []byte)        { var v any; _ = json.Unmarshal(b, &v) }
func intoInterface(b []byte)  { var v interface{}; _ = stdjson.Unmarshal(b, &v) }
func intoMap(b []byte)        { var v map[string]any; _ = json.Unmarshal(b, &v) }
func intoAlias(b []byte)      { var v object; _ = json.Unmarshal(b, &v) }
func intoNamed(b []byte)      { v := named{}; _ = json.Unmarshal(b, &v) }
func intoList(b []byte)       { var v list; _ = json.Unmarshal(b, &v) }
func intoNested(b []byte)     { var v []map[string]any; _ = json.Unmarshal(b, &v) }
func intoPointer(b []byte)    { v := new(map[string]any); _ = json.Unmarshal(b, v) }
func intoGeneric[T any](b []byte) { var v T; _ = json.Unmarshal(b, &v) }
func viaDecoder(b []byte) {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var v map[string]any
	_ = dec.Decode(&v)
}
func inLiteral(b []byte) { f := func() { var v any; _ = json.Unmarshal(b, &v) }; f() }

func intoWrapped(b []byte)   { var v wrapped; _ = json.Unmarshal(b, &v) }
func intoAnonymous(b []byte) { var v struct{ V any }; _ = json.Unmarshal(b, &v) }
func intoStructs(b []byte)   { var v []struct{ V any }; _ = json.Unmarshal(b, &v) }
func intoPromoted(b []byte)  { var v promoted; _ = json.Unmarshal(b, &v) }
func intoFieldPtr(b []byte)  { var v struct{ P *map[string]any }; _ = json.Unmarshal(b, &v) }
var decode = json.Unmarshal
func viaFuncValue(b []byte) { d := json.Unmarshal; var v typed; _ = d(b, &v) }
func viaMethodValue(b []byte) {
	f := json.NewDecoder(bytes.NewReader(b)).Decode
	var v typed
	_ = f(&v)
}

func intoTyped(b []byte)    { var v typed; _ = json.Unmarshal(b, &v) }
func intoRaw(b []byte)      { var v raw; _ = json.Unmarshal(b, &v) }
func intoSelf(b []byte)     { var v self; _ = json.Unmarshal(b, &v) }
func intoString(b []byte)   { var v string; _ = json.Unmarshal(b, &v) }
func intoSlice(b []byte)    { var v []string; _ = json.Unmarshal(b, &v) }
func intoSkipped(b []byte)  { var v struct{ V any "json:\"-\"" }; _ = json.Unmarshal(b, &v) }
func intoHidden(b []byte)   { var v struct{ v any }; _ = json.Unmarshal(b, &v) }
func intoShadowed(b []byte) { var v shadowed; _ = json.Unmarshal(b, &v) }
`
	p, err := m.CheckSource("review/probe", "probe.go", src)
	if err != nil {
		t.Fatal(err)
	}
	got := valuePathDecodes(p)
	want := []string{"intoAny", "intoInterface", "intoMap", "intoAlias", "intoNamed", "intoList", "intoNested", "intoPointer", "intoGeneric", "viaDecoder", "inLiteral",
		"intoWrapped", "intoAnonymous", "intoStructs", "intoPromoted", "intoFieldPtr", "<package>", "viaFuncValue", "viaMethodValue"}
	for _, fn := range want {
		if got[valuePathDecodeSite{"probe.go", fn}] != 1 {
			t.Errorf("the detector misses the decode of %s: %v", fn, got)
		}
	}
	if len(got) != len(want) {
		t.Errorf("the detector found %d sites, want %d: %v", len(got), len(want), got)
	}
}

// A decode planted in a value-path function is off the census and refused,
// whatever census the tree carries: the census does not grow by itself.
func TestValuePathDecodeCensusRefusesAPlantedDecode(t *testing.T) {
	raw, err := os.ReadFile(valuePathDecodeCensusFile)
	if err != nil {
		t.Fatal(err)
	}
	census, err := parseValuePathDecodeCensus(raw)
	if err != nil {
		t.Fatal(err)
	}
	m, sites := loadValuePathSites(t)
	planted := `package model

import "encoding/json"

func readToolNodeOutputPlanted(stdout string) map[string]any {
	var output map[string]any
	_ = json.Unmarshal([]byte(stdout), &output)
	return output
}
`
	p, err := m.CheckSource("github.com/iterion-cloud/iterion/pkg/backend/model", "pkg/backend/model/planted.go", planted)
	if err != nil {
		t.Fatal(err)
	}
	for site, n := range valuePathDecodes(p) {
		sites[site] += n
	}
	problems := valuePathCensusProblems(sites, census)
	if len(problems) != 1 || !strings.Contains(problems[0], "readToolNodeOutputPlanted") || !strings.Contains(problems[0], "not on the census") {
		t.Fatalf("a planted value-path decode was not refused alone: %q", problems)
	}

	for _, bad := range []string{
		"pkg/x.go\tf\t1\tbecause: no tag",
		"pkg/x.go\tf\t0\tconfig: zero",
		"pkg/x.go\tf\t1",
		"pkg/x.go\tf\t1\tconfig: ",
	} {
		if _, err := parseValuePathDecodeCensus([]byte(bad)); err == nil {
			t.Errorf("the census line %q parsed", bad)
		}
	}
}
