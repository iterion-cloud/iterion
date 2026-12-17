package model

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	connexec "github.com/iterion-cloud/iterion/pkg/connector/exec"
	"github.com/iterion-cloud/iterion/pkg/connector/spec"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// An action tool node's answer in an Exact run (ADR-181 P9b): a vendor's
// JSON reaches the node's output with every number its lexeme, on a single
// call and through a paginated walk; an operation an outcome predicate
// judges, and a native action transport that does not declare it carries
// exact values, are refused, typed, before they run. A legacy run reads as
// it always has.

// exactActionResolver serves the operations of one package by action id.
type exactActionResolver struct {
	pkg  *spec.Package
	base string
}

func (r *exactActionResolver) ResolveAction(_ context.Context, actionID, _ string) (*spec.Package, spec.Operation, connexec.Credential, string, error) {
	op, ok := r.pkg.Operation(actionID)
	if !ok {
		return nil, spec.Operation{}, connexec.Credential{}, "", errors.New("no operation " + actionID)
	}
	return r.pkg, op, connexec.Credential{SchemeID: "token", Value: "s3cret"}, r.base, nil
}

// exactActionPackage is a read-only package: a single GET, a cursor walk,
// and a GET whose success the vendor's body decides with a numeric outcome
// predicate.
func exactActionPackage(base string) *spec.Package {
	get := spec.Operation{
		ID: "probe.item.get", Resource: "item", Verb: "get",
		HTTP:    spec.HTTPBinding{Method: "GET", Path: "/get"},
		Results: []spec.ResultCase{{Status: 200}}, Effect: spec.EffectRead, Deterministic: true,
	}
	judged := spec.Operation{
		ID: "probe.item.judged", Resource: "item", Verb: "judged",
		HTTP:    spec.HTTPBinding{Method: "GET", Path: "/judged"},
		Outcome: &spec.OutcomePolicy{SuccessWhen: "body.code == 0"},
		Results: []spec.ResultCase{{Status: 200}}, Effect: spec.EffectRead, Deterministic: true,
	}
	walk := spec.Operation{
		ID: "probe.item.walk", Resource: "item", Verb: "walk",
		HTTP:       spec.HTTPBinding{Method: "GET", Path: "/walk"},
		Params:     []spec.Param{{Key: "after", Name: "after", In: spec.InQuery, Type: "string"}},
		Pagination: &spec.Pagination{Style: spec.PageCursor, CursorParam: "after", CursorField: "next", ItemsField: "items"},
		Results:    []spec.ResultCase{{Status: 200}}, Effect: spec.EffectRead, Deterministic: true,
	}
	return &spec.Package{
		Connector: spec.Connector{
			SchemaVersion: spec.SchemaVersion, ID: "probe", Version: "1.0.0",
			BaseURL:  spec.BaseURL{Default: base},
			Auth:     []spec.AuthScheme{{ID: "token", Kind: spec.AuthAPIKey, In: "header", Name: "Authorization"}},
			Maturity: spec.MaturityExperimental,
		},
		Ops: []spec.OpsFile{{
			SchemaVersion: spec.SchemaVersion, Connector: "probe", Domain: "item",
			Operations: []spec.Operation{get, walk, judged},
		}},
	}
}

// exactActionServer answers the package's operations and counts the calls
// to the judged one.
func exactActionServer(t *testing.T, judged *atomic.Int32) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/get":
			_, _ = w.Write([]byte(`{"id":9007199254740993,"dec":1.10}`))
		case r.URL.Path == "/judged":
			judged.Add(1)
			_, _ = w.Write([]byte(`{"code":0,"id":9007199254740993}`))
		case r.URL.Path == "/walk" && r.URL.Query().Get("after") == "":
			_, _ = w.Write([]byte(`{"items":[{"id":9007199254740993}],"next":"p2"}`))
		case r.URL.Path == "/walk":
			_, _ = w.Write([]byte(`{"items":[{"dec":1.10}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestExactRunKeepsTheLexemesOfAnActionNodesAnswer(t *testing.T) {
	t.Parallel()
	var judgedCalls atomic.Int32
	srv := exactActionServer(t, &judgedCalls)
	e := NewClawExecutor(NewRegistry(), &ir.Workflow{},
		WithConnectors(&exactActionResolver{pkg: exactActionPackage(srv.URL), base: srv.URL}, connexec.MarkGuarded(srv.Client())))
	get := &ir.ToolNode{BaseNode: ir.BaseNode{ID: "get"}, Action: "probe.item.get", Connection: "main"}
	walk := &ir.ToolNode{BaseNode: ir.BaseNode{ID: "walk"}, Action: "probe.item.walk", Connection: "main"}
	judged := &ir.ToolNode{BaseNode: ir.BaseNode{ID: "judged"}, Action: "probe.item.judged", Connection: "main"}

	ctx := exactRunContext(t, "run-action-exact", store.ExactValueFormat)
	out, err := e.Execute(ctx, get, map[string]any{})
	if err != nil {
		t.Fatalf("an Exact run's action node: %v", err)
	}
	data, _ := out["data"].(map[string]any)
	requireLexeme(t, data["id"], "9007199254740993", "the action node's data.id")
	requireLexeme(t, data["dec"], "1.10", "the action node's data.dec")

	out, err = e.Execute(ctx, walk, map[string]any{})
	if err != nil {
		t.Fatalf("an Exact run's paginated action node: %v", err)
	}
	items, _ := out["items"].([]any)
	if len(items) != 2 || out["complete"] != true {
		t.Fatalf("the walk = %d items, complete %v, want both pages", len(items), out["complete"])
	}
	first, _ := items[0].(map[string]any)
	second, _ := items[1].(map[string]any)
	requireLexeme(t, first["id"], "9007199254740993", "the walk's items[0].id")
	requireLexeme(t, second["dec"], "1.10", "the walk's items[1].dec")

	// The predicate would read the lexeme 0 as unequal to the literal 0:
	// the call is refused before it runs, not judged on a misreading.
	_, err = e.Execute(ctx, judged, map[string]any{})
	var refused *delegate.ErrCapabilityUnsupported
	if !errors.As(err, &refused) || refused.Capability != delegate.CapabilityExactValues || refused.NodeID != "judged" {
		t.Fatalf("an Exact run's predicate-judged action = %v, want the typed refusal of %q", err, delegate.CapabilityExactValues)
	}
	if n := judgedCalls.Load(); n != 0 {
		t.Fatalf("the vendor served the refused call %d time(s), want none: the refusal comes before the call", n)
	}

	// The legacy twins: the binary64 reading a legacy run has always had,
	// and the predicate judging it.
	legacy := exactRunContext(t, "run-action-legacy", store.LegacyValueFormat)
	out, err = e.Execute(legacy, get, map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	data, _ = out["data"].(map[string]any)
	if data["id"] != float64(9007199254740992) || data["dec"] != 1.1 {
		t.Fatalf("a legacy run's data = %#v, want the legacy binary64 reading", data)
	}
	out, err = e.Execute(legacy, judged, map[string]any{})
	if err != nil {
		t.Fatalf("a legacy run's predicate-judged action: %v", err)
	}
	data, _ = out["data"].(map[string]any)
	if judgedCalls.Load() != 1 || data["id"] != float64(9007199254740992) {
		t.Fatalf("a legacy run's judged call = %d call(s), data %#v, want one call read binary64", judgedCalls.Load(), data)
	}
}

// exactProbeTransport is a native action transport that counts its calls.
type exactProbeTransport struct {
	calls atomic.Int32
}

func (*exactProbeTransport) Connector() string { return "native" }

func (*exactProbeTransport) Package() *spec.Package {
	return &spec.Package{
		Connector: spec.Connector{SchemaVersion: spec.SchemaVersion, ID: "native", Version: "1.0.0", Maturity: spec.MaturityExperimental},
		Ops: []spec.OpsFile{{
			SchemaVersion: spec.SchemaVersion, Connector: "native", Domain: "item",
			Operations: []spec.Operation{{ID: "native.item.get", Resource: "item", Verb: "get", Effect: spec.EffectRead, Deterministic: true}},
		}},
	}
}

func (t *exactProbeTransport) Call(context.Context, spec.Operation, map[string]any, []string) (any, error) {
	t.calls.Add(1)
	return map[string]any{"id": json.Number("9007199254740993")}, nil
}

// exactCarryingTransport declares it carries an Exact run's values.
type exactCarryingTransport struct{ exactProbeTransport }

func (*exactCarryingTransport) CarriesExactValues() bool { return true }

func TestExactRunRefusesANativeActionTransportThatDoesNotCarryItsValues(t *testing.T) {
	t.Parallel()
	node := &ir.ToolNode{BaseNode: ir.BaseNode{ID: "native"}, Action: "native.item.get"}

	plain := &exactProbeTransport{}
	e := NewClawExecutor(NewRegistry(), &ir.Workflow{}, WithActionTransports(plain))
	_, err := e.Execute(exactRunContext(t, "run-native-exact", store.ExactValueFormat), node, map[string]any{})
	var refused *delegate.ErrCapabilityUnsupported
	if !errors.As(err, &refused) || refused.Capability != delegate.CapabilityExactValues || refused.NodeID != "native" {
		t.Fatalf("an Exact run's native action = %v, want the typed refusal of %q", err, delegate.CapabilityExactValues)
	}
	if n := plain.calls.Load(); n != 0 {
		t.Fatalf("the refused transport was called %d time(s), want none: the refusal comes before the call", n)
	}

	// The legacy twin runs on the same transport.
	if _, err := e.Execute(exactRunContext(t, "run-native-legacy", store.LegacyValueFormat), node, map[string]any{}); err != nil {
		t.Fatalf("a legacy run's native action: %v", err)
	}
	if n := plain.calls.Load(); n != 1 {
		t.Fatalf("the legacy run called the transport %d time(s), want 1", n)
	}

	// A transport that declares it carries an Exact run's values serves it.
	carrying := &exactCarryingTransport{}
	e = NewClawExecutor(NewRegistry(), &ir.Workflow{}, WithActionTransports(carrying))
	out, err := e.Execute(exactRunContext(t, "run-native-carrying", store.ExactValueFormat), node, map[string]any{})
	if err != nil {
		t.Fatalf("an Exact run's native action on a carrying transport: %v", err)
	}
	data, _ := out["data"].(map[string]any)
	requireLexeme(t, data["id"], "9007199254740993", "the carrying transport's data.id")
}
