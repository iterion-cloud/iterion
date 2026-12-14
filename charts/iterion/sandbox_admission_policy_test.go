package chart_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

// The sandbox Role holds secrets: create, patch, delete, pods: create and
// pods/exec — verbs RBAC cannot scope by name, label or owner, and a patch or
// a delete answers with the whole object. The chart confines the sandbox
// ServiceAccount by a ValidatingAdmissionPolicy rendered with the Role (#4315).
// These tests pin its shape; the policy's behaviour on a live apiserver is
// proved on kind (the #4315 commit records the run).

const (
	sandboxPolicySecrets = "iterion-iterion-sandbox-secrets"
	sandboxPolicyPods    = "iterion-iterion-sandbox-pods"
	sandboxUsername      = "request.userInfo.username == 'system:serviceaccount:iterion:iterion'"
)

// sandboxValidations maps each validation's message to a fragment its
// expression must hold: one promise per validation, each refusal naming it.
var sandboxValidations = map[string]map[string]string{
	sandboxPolicySecrets: {
		"the sandbox ServiceAccount sends no dry-run Secret request: a dry-run answers with the object and leaves nothing behind":  "!request.dryRun",
		"the sandbox ServiceAccount touches only per-run Secrets: iterion-run-<id>-secret-files or iterion-run-<id>-ca":            "variables.name.startsWith('iterion-run-') && (variables.name.endsWith('-secret-files') || variables.name.endsWith('-ca'))",
		"the sandbox ServiceAccount writes Opaque Secrets only: a service-account-token Secret would hand it a non-expiring token": "(has(object.type) ? object.type : 'Opaque') == 'Opaque'",
		"a per-run Secret is owned by its sandbox pod: ownerReferences must name the v1 Pod the Secret is named after":             "o.apiVersion == 'v1' && o.kind == 'Pod'",
		"a per-run Secret carries the label iterion.io/managed=true":                                                               "object.metadata.labels[?'iterion.io/managed'].orValue('') == 'true'",
		"the sandbox ServiceAccount updates or deletes only Secrets that already carry iterion.io/managed=true":                    "oldObject.metadata.labels[?'iterion.io/managed'].orValue('') == 'true'",
	},
	sandboxPolicyPods: {
		"the sandbox ServiceAccount creates and deletes only sandbox pods (iterion-run-<id>)":                                                                                     ".startsWith('iterion-run-')",
		"a sandbox pod mounts emptyDir, its own per-run Secrets (<pod>-secret-files, <pod>-ca) and the sources listed in runner.sandbox.admissionPolicy.listedVolumeSources only": "object.spec.volumes.all(v,",
		"a sandbox pod takes no env from a Secret or a ConfigMap (valueFrom.secretKeyRef, valueFrom.configMapKeyRef, envFrom)":                                                    "object.spec.initContainers.all(c,",
		"a sandbox pod sets automountServiceAccountToken: false":                                                                                                                  "object.spec.automountServiceAccountToken == false",
		"the sandbox ServiceAccount deletes only pods labelled iterion.io/component=sandbox-run":                                                                                  "oldObject.metadata.?labels[?'iterion.io/component'].orValue('') == 'sandbox-run'",
		"a sandbox pod shares no host namespace (hostPID, hostIPC, hostNetwork)":                                                                                                  "!object.spec.?hostPID.orValue(false) && !object.spec.?hostIPC.orValue(false) && !object.spec.?hostNetwork.orValue(false)",
		"every container of a sandbox pod runs non-root and unprivileged, without privilege escalation, with capabilities drop [ALL] and none added":                              "object.spec.?initContainers.orValue([]).all(c,",
		"the sandbox ServiceAccount execs, attaches, port-forwards and proxies only into sandbox pods (iterion-run-<id>)":                                                         "request.operation != 'CONNECT' || request.name.startsWith('iterion-run-')",
	},
}

func TestChartRenderSandboxAdmissionPolicy(t *testing.T) {
	for _, values := range [][]string{nil, {"-f", "values-prod.yaml"}} {
		t.Run(fmt.Sprintf("values %v", values), func(t *testing.T) {
			docs := manifests(t, mustRender(t, append(slices.Clip(values), "--set", "runner.sandbox.enabled=true")...))
			for policy, want := range sandboxValidations {
				vap := must(t, docs, "ValidatingAdmissionPolicy", policy)
				if got := dig(vap, "apiVersion"); got != "admissionregistration.k8s.io/v1" {
					t.Fatalf("%s apiVersion = %v, want admissionregistration.k8s.io/v1", policy, got)
				}
				if got := dig(vap, "spec", "failurePolicy"); got != "Fail" {
					t.Fatalf("%s failurePolicy = %v, want Fail — an unevaluable request must be refused, not admitted", policy, got)
				}
				conds, _ := dig(vap, "spec", "matchConditions").([]any)
				if len(conds) != 1 || dig(conds[0], "expression") != sandboxUsername {
					t.Fatalf("%s matchConditions = %v, want exactly %q — no other identity may be evaluated", policy, conds, sandboxUsername)
				}
				if got := dig(vap, "spec", "matchConstraints", "namespaceSelector", "matchLabels", "kubernetes.io/metadata.name"); got != renderNamespace {
					t.Fatalf("%s matches namespace %v, want the release namespace %q", policy, got, renderNamespace)
				}
				validations, _ := dig(vap, "spec", "validations").([]any)
				if len(validations) != len(want) {
					t.Fatalf("%s has %d validations, want %d (one per promise)", policy, len(validations), len(want))
				}
				for _, v := range validations {
					msg, _ := dig(v, "message").(string)
					fragment, ok := want[msg]
					if !ok {
						t.Fatalf("%s validation with unexpected message %q", policy, msg)
					}
					expr, _ := dig(v, "expression").(string)
					if !strings.Contains(expr, fragment) {
						t.Fatalf("%s validation %q: expression %q lacks %q", policy, msg, expr, fragment)
					}
				}

				binding := must(t, docs, "ValidatingAdmissionPolicyBinding", policy)
				if got := dig(binding, "spec", "policyName"); got != policy {
					t.Fatalf("binding %s binds %v, want %s", policy, got, policy)
				}
				if got := stringList(dig(binding, "spec", "validationActions")); !slices.Equal(got, []string{"Deny"}) {
					t.Fatalf("binding %s validationActions = %v, want [Deny]", policy, got)
				}
				if got := dig(binding, "spec", "matchResources", "namespaceSelector", "matchLabels", "kubernetes.io/metadata.name"); got != renderNamespace {
					t.Fatalf("binding %s matches namespace %v, want the release namespace %q", policy, got, renderNamespace)
				}
			}

			// The secrets policy sees every write and delete; the pods policy
			// every pod create and delete and every CONNECT subresource the
			// sandbox Role grants.
			wantRule(t, docs, sandboxPolicySecrets, "secrets", "CREATE", "UPDATE", "DELETE")
			wantRule(t, docs, sandboxPolicyPods, "pods", "CREATE", "DELETE")
			role := must(t, docs, "Role", "iterion-sandbox")
			rules, _ := role["rules"].([]any)
			connectable := []string{"pods/exec", "pods/attach", "pods/portforward", "pods/proxy"}
			granted := 0
			for _, r := range rules {
				for _, res := range stringList(dig(r, "resources")) {
					if slices.Contains(connectable, res) || res == "pods/*" || res == "*" {
						granted++
						wantRule(t, docs, sandboxPolicyPods, res, "CONNECT")
					}
				}
			}
			if granted == 0 {
				t.Fatal("the sandbox Role grants no CONNECT subresource — the test lost its subject")
			}
		})
	}
}

// wantRule asserts the policy's resourceRules match resource on every op.
func wantRule(t *testing.T, docs []map[string]any, policy, resource string, ops ...string) {
	t.Helper()
	rules, _ := dig(must(t, docs, "ValidatingAdmissionPolicy", policy), "spec", "matchConstraints", "resourceRules").([]any)
	for _, op := range ops {
		covered := false
		for _, r := range rules {
			if slices.Contains(stringList(dig(r, "resources")), resource) && slices.Contains(stringList(dig(r, "operations")), op) {
				covered = true
			}
		}
		if !covered {
			t.Fatalf("%s does not match %s %s", policy, op, resource)
		}
	}
}

func TestChartRenderSandboxAdmissionPolicyFollowsTheRole(t *testing.T) {
	for _, tc := range []struct {
		name       string
		args       []string
		wantRole   bool
		wantPolicy bool
	}{
		{"sandbox off", nil, false, false},
		{"sandbox on", []string{"--set", "runner.sandbox.enabled=true"}, true, true},
		{"escape hatch", []string{"--set", "runner.sandbox.enabled=true", "--set", "runner.sandbox.admissionPolicy.enabled=false"}, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			docs := manifests(t, mustRender(t, tc.args...))
			if got := find(docs, "Role", "iterion-sandbox") != nil; got != tc.wantRole {
				t.Fatalf("sandbox Role rendered = %v, want %v", got, tc.wantRole)
			}
			for _, kind := range []string{"ValidatingAdmissionPolicy", "ValidatingAdmissionPolicyBinding"} {
				for _, name := range []string{sandboxPolicySecrets, sandboxPolicyPods} {
					if got := find(docs, kind, name) != nil; got != tc.wantPolicy {
						t.Fatalf("%s %s rendered = %v, want %v", kind, name, got, tc.wantPolicy)
					}
				}
			}
		})
	}
}

// The policy is cluster-scoped: its name carries the release's fullname and
// namespace, so two releases never overwrite each other's.
func TestChartRenderSandboxAdmissionPolicyNamePerRelease(t *testing.T) {
	out, err := renderAs(t, "other", "--set", "runner.sandbox.enabled=true")
	if err != nil {
		t.Fatal(err)
	}
	docs := manifests(t, out)
	for _, suffix := range []string{"secrets", "pods"} {
		name := "other-iterion-" + renderNamespace + "-sandbox-" + suffix
		must(t, docs, "ValidatingAdmissionPolicy", name)
		if got := dig(must(t, docs, "ValidatingAdmissionPolicyBinding", name), "spec", "policyName"); got != name {
			t.Fatalf("binding %s binds %v", name, got)
		}
	}
}

func TestChartRenderSandboxAdmissionPolicyListedVolumeSources(t *testing.T) {
	docs := manifests(t, mustRender(t, "--set", "runner.sandbox.enabled=true",
		"--set", "runner.sandbox.admissionPolicy.listedVolumeSources={pvc:shared-cache,configmap:tool.config,secret:registry-ca}"))
	vars, _ := dig(must(t, docs, "ValidatingAdmissionPolicy", sandboxPolicyPods), "spec", "variables").([]any)
	var listed any
	for _, v := range vars {
		if dig(v, "name") == "listedVolumeSources" {
			listed = dig(v, "expression")
		}
	}
	if want := `["pvc:shared-cache","configmap:tool.config","secret:registry-ca"]`; listed != want {
		t.Fatalf("listedVolumeSources variable = %v, want the CEL list %s", listed, want)
	}

	for _, bad := range []string{"pvc", "disk:x", "pvc:Upper", "pvc:-lead", "secret:", "pvc:a'b"} {
		t.Run(bad, func(t *testing.T) {
			mustRefuse(t, "is not a type:name pair", "--set", "runner.sandbox.enabled=true",
				"--set-json", fmt.Sprintf("runner.sandbox.admissionPolicy.listedVolumeSources=[%q]", bad))
		})
	}
	t.Run("not a list", func(t *testing.T) {
		mustRefuse(t, "must be a list of type:name pairs", "--set", "runner.sandbox.enabled=true",
			"--set", "runner.sandbox.admissionPolicy.listedVolumeSources=pvc:shared")
	})
}

// A release whose fullname starts with iterion-run- would name its own
// server and runner pods like sandbox pods, which the policy lets the
// sandbox ServiceAccount exec into and delete: the render refuses it.
func TestChartRenderSandboxAdmissionPolicyRefusesASandboxShapedFullname(t *testing.T) {
	for _, args := range [][]string{
		{"--set", "runner.sandbox.enabled=true", "--set", "fullnameOverride=iterion-run-eu"},
	} {
		mustRefuse(t, "starts with iterion-run-", args...)
	}
	_, err := renderAs(t, "iterion-run-eu", "--set", "runner.sandbox.enabled=true")
	if err == nil || !strings.Contains(err.Error(), "starts with iterion-run-") {
		t.Fatalf("release iterion-run-eu rendered or refused for another reason: %v", err)
	}
	if _, err := renderAs(t, "iterion-runner", "--set", "runner.sandbox.enabled=true"); err != nil {
		t.Fatalf("release iterion-runner (no iterion-run- prefix) refused: %v", err)
	}
}
