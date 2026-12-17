package ciguard

import (
	"bufio"
	"bytes"
	"fmt"
	"go/ast"
	"go/types"
	"os"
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
// A binary64 sink is a target whose type, behind its pointer, is an
// interface (`any`), a type parameter, or a map, slice or array whose
// elements are one: what encoding/json fills with float64 numbers. A target
// with its own UnmarshalJSON decodes itself and is no sink; its body is
// judged where it calls the decoder. A struct target is judged by its type's
// own decode, not walked: a struct holding an untyped field (IOResult.Output)
// is read by the transport's own reader (delegate.DecodeIOResult), whose
// exact arm this guard cannot see into — the witnesses of
// pkg/backend/model/exact_transport_test.go hold those.
//
// A decode inside a dependency is out of the guard's reach: the MCP client
// (go-sdk) decodes a tool's structuredContent into binary64 numbers before
// pkg/backend/mcp reads it, so its reader refuses it in an Exact run
// (exactStructuredRefusal), held by pkg/backend/mcp/exact_values_test.go.
//
// The census is debt with an owner, not a licence (valuePathDecodeTags): a
// new value-path decode goes through the run's value contract, not onto the
// census.

// valuePathPackages are the packages a run's values cross a backend or a
// sandbox in: the tools a node calls (the registry and the MCP client) among
// them, since a tool node's output is its tool's text.
var valuePathPackages = []string{
	"github.com/iterion-cloud/iterion/pkg/backend/delegate",
	"github.com/iterion-cloud/iterion/pkg/backend/mcp",
	"github.com/iterion-cloud/iterion/pkg/backend/model",
	"github.com/iterion-cloud/iterion/pkg/backend/tool",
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

// isJSONDecode reports which argument of call is its decode target: the
// second of encoding/json.Unmarshal, the first of (*json.Decoder).Decode.
func jsonDecodeTarget(info *types.Info, call *ast.CallExpr) (ast.Expr, bool) {
	var id *ast.Ident
	switch fun := ast.Unparen(call.Fun).(type) {
	case *ast.Ident:
		id = fun
	case *ast.SelectorExpr:
		id = fun.Sel
	default:
		return nil, false
	}
	fn, ok := info.Uses[id].(*types.Func)
	if !ok {
		return nil, false
	}
	switch fn.Origin().FullName() {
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
	case *types.Map:
		return sinkType(u.Elem(), seen)
	case *types.Slice:
		return sinkType(u.Elem(), seen)
	case *types.Array:
		return sinkType(u.Elem(), seen)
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
			ast.Inspect(n, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				target, ok := jsonDecodeTarget(p.Info, call)
				if !ok {
					return true
				}
				if tv, ok := p.Info.Types[target]; ok && binary64Sink(tv.Type) {
					out[valuePathDecodeSite{rel, fn}]++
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

func intoTyped(b []byte)  { var v typed; _ = json.Unmarshal(b, &v) }
func intoRaw(b []byte)    { var v raw; _ = json.Unmarshal(b, &v) }
func intoSelf(b []byte)   { var v self; _ = json.Unmarshal(b, &v) }
func intoString(b []byte) { var v string; _ = json.Unmarshal(b, &v) }
func intoSlice(b []byte)  { var v []string; _ = json.Unmarshal(b, &v) }
`
	p, err := m.CheckSource("review/probe", "probe.go", src)
	if err != nil {
		t.Fatal(err)
	}
	got := valuePathDecodes(p)
	want := []string{"intoAny", "intoInterface", "intoMap", "intoAlias", "intoNamed", "intoList", "intoNested", "intoPointer", "intoGeneric", "viaDecoder", "inLiteral"}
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
