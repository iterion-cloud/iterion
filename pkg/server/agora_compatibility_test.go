package server

import (
	"maps"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

// Keep the embedded relay's HTTP boundary independent of the relay package.
// The other route tests walk what is mounted, so a dropped route would also
// disappear from their inputs. Here the inventory is the client's.
func TestAgoraRelayCompatibility(t *testing.T) {
	const (
		small   = 64 << 10
		payload = small + 266_668 // 200,000 bytes encoded as padded base64
	)
	want := map[RouteInfo]struct {
		request, response, statuses string
		limit                       int64
	}{
		{"GET", "/api/agora/versions"}:                          {"", "Versions", "200 400 401 403 429", small},
		{"GET", "/api/agora/v0/relay"}:                          {"", "Hello", "200 400 401 403 429", small},
		{"GET", "/api/agora/v0/logs"}:                           {"", "Logs", "200 400 401 403 429", small},
		{"POST", "/api/agora/v0/logs"}:                          {"CreateLog", "LogView", "200 400 401 403 409 429 507", small},
		{"DELETE", "/api/agora/v0/logs/{log}"}:                  {"", "", "204 400 401 403 404 429", small},
		{"GET", "/api/agora/v0/logs/{log}/entries"}:             {"", "Page", "200 400 401 403 404 429", small},
		{"POST", "/api/agora/v0/logs/{log}/entries"}:            {"Append", "Appended", "200 400 401 403 404 409 413 429 507", payload},
		{"POST", "/api/agora/v0/wait"}:                          {"Wait", "Ready", "200 400 401 403 429 503", small},
		{"GET", "/api/agora/v0/logs/{log}/access"}:              {"", "Access", "200 400 401 403 404 429", small},
		{"PUT", "/api/agora/v0/logs/{log}/access/{account}"}:    {"Grant", "", "204 400 401 403 404 429", small},
		{"DELETE", "/api/agora/v0/logs/{log}/access/{account}"}: {"", "", "204 400 401 403 404 429", small},
		{"GET", "/api/agora/v0/key-packages"}:                   {"", "Stock", "200 400 401 403 429", small},
		{"POST", "/api/agora/v0/key-packages"}:                  {"Publish", "Stock", "200 400 401 403 413 429 507", payload},
		{"POST", "/api/agora/v0/key-packages/take"}:             {"Take", "Taken", "200 400 401 403 404 409 429 507", small},
	}

	query := map[RouteInfo]struct{ name, kind string }{
		{"GET", "/api/agora/v0/logs"}:               {"all", "boolean"},
		{"GET", "/api/agora/v0/logs/{log}/entries"}: {"after", "integer"},
	}

	doc, err := BuildOpenAPISpec()
	if err != nil {
		t.Fatal(err)
	}
	operations := map[RouteInfo]map[string]any{}
	for path, item := range doc["paths"].(map[string]any) {
		if !strings.HasPrefix(path, "/api/agora/") {
			continue
		}
		pathItem := item.(map[string]any)
		// A path-level query would also apply to the other methods.
		params, _ := pathItem["parameters"].([]any)
		for _, raw := range params {
			param, _ := raw.(map[string]any)
			if param["in"] == "query" {
				t.Errorf("unexpected path-level query on %s", path)
			}
		}
		for method, value := range pathItem {
			if op, ok := value.(map[string]any); ok && op["responses"] != nil {
				operations[RouteInfo{strings.ToUpper(method), path}] = op
			}
		}
	}
	if len(operations) != len(want) {
		t.Errorf("documented %d relay operations, want %d", len(operations), len(want))
	}

	f := newAgoraFixture(t, agoraMemory(false), func(c *Config) { c.AgoraLimits.EntryBytes = 200_000 })
	mounted := agoraTable(t, f.s)
	if len(mounted) != len(want) {
		t.Errorf("mounted %d relay routes, want %d", len(mounted), len(want))
	}
	device := f.grant()
	f.openOrg(false)
	for route, contract := range want {
		t.Run(routeInfoString(route), func(t *testing.T) {
			if !slices.Contains(mounted, route) {
				t.Fatal("route is not mounted")
			}
			path := probePath(route.Pattern)
			policy := f.s.requestPolicy(httptest.NewRequest(route.Method, path, nil))
			if policy.streaming || policy.limit != contract.limit {
				t.Errorf("streaming=%t, limit=%d, want a buffered body of at most %d bytes", policy.streaming, policy.limit, contract.limit)
			}
			// Only a valid device learns that its organisation is disabled.
			// Both refusals come before interpreting the request or looking up a log.
			w := f.call("", route.Method, path, "")
			if w.Code != 401 || agoraErrorCode(w) != "token_refused" {
				t.Errorf("missing device: HTTP %d, want 401 token_refused", w.Code)
			}
			w = f.call(device.Token, route.Method, path, "")
			if w.Code != 403 || agoraErrorCode(w) != "not_enabled" {
				t.Errorf("disabled organisation: HTTP %d, want 403 not_enabled", w.Code)
			}

			op := operations[route]
			params, _ := op["parameters"].([]any)
			if expected, ok := query[route]; ok {
				if len(params) != 1 {
					t.Fatalf("OpenAPI: want exactly one parameter, %s", expected.name)
				}
				param, _ := params[0].(map[string]any)
				schema, _ := param["schema"].(map[string]any)
				if param["in"] != "query" || param["name"] != expected.name || param["required"] != false || schema["type"] != expected.kind {
					t.Errorf("OpenAPI: want optional %s query parameter %s", expected.kind, expected.name)
				}
			} else if len(params) != 0 {
				t.Errorf("OpenAPI: unexpected operation parameters")
			}
			body, _ := op["requestBody"].(map[string]any)
			if contract.request != "" && body["required"] != true {
				t.Error("OpenAPI: request body must be required")
			}
			responses, _ := op["responses"].(map[string]any)
			if got := strings.Join(slices.Sorted(maps.Keys(responses)), " "); got != contract.statuses {
				t.Errorf("OpenAPI statuses %q, want %q", got, contract.statuses)
			}
			if got := agoraJSONSchema(op["requestBody"]); got != contract.request {
				t.Errorf("OpenAPI request %q, want %q", got, contract.request)
			}
			if got := agoraJSONSchema(responses["200"]); got != contract.response {
				t.Errorf("OpenAPI response %q, want %q", got, contract.response)
			}
			if noContent, ok := responses["204"].(map[string]any); ok && noContent["content"] != nil {
				t.Error("OpenAPI declares a body for a 204")
			}
		})
	}
}

func agoraJSONSchema(body any) string {
	if body == nil {
		return ""
	}
	for _, key := range []string{"content", "application/json", "schema", "$ref"} {
		obj, _ := body.(map[string]any)
		body = obj[key]
	}
	ref, _ := body.(string)
	if name, ok := strings.CutPrefix(ref, "#/components/schemas/"); ok {
		return name
	}
	return "(missing JSON schema reference)"
}
