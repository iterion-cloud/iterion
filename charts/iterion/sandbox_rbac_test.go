package chart_test

import (
	"fmt"
	"slices"
	"testing"
)

// The runner's sandbox Role holds no read verb on secrets (#4315): a Role
// cannot scope a verb by label, so get/list/watch on secrets would read every
// Secret of the namespace — the auth ring and the platform's LLM keys
// included. The kubernetes sandbox driver writes its per-run Secrets by
// server-side apply (create + patch) and deletes them by name; nothing else
// is granted. A patch or a delete still answers with the object, so the
// admission policy (sandbox_admission_policy_test.go) confines those verbs.
// The server shares the account and never calls the Kubernetes API, so its
// pod mounts no token at all.
func TestChartRenderSandboxSecretsLeastPrivilege(t *testing.T) {
	for _, values := range [][]string{nil, {"-f", "values-prod.yaml"}} {
		t.Run(fmt.Sprintf("values %v", values), func(t *testing.T) {
			docs := manifests(t, mustRender(t, append(slices.Clip(values), "--set", "runner.sandbox.enabled=true")...))
			role := must(t, docs, "Role", "iterion-sandbox")
			rules, _ := role["rules"].([]any)
			secretRules := 0
			for _, r := range rules {
				rule, _ := r.(map[string]any)
				if !grants(rule["apiGroups"], "") || !grants(rule["resources"], "secrets") {
					continue
				}
				secretRules++
				verbs := stringList(rule["verbs"])
				if !slices.Equal(verbs, []string{"create", "patch", "delete"}) {
					t.Fatalf("the sandbox Role grants %v on secrets, want exactly [create patch delete] — a read verb reads every Secret of the namespace", verbs)
				}
			}
			if secretRules != 1 {
				t.Fatalf("the sandbox Role has %d rules reaching secrets, want exactly 1", secretRules)
			}
			// A log read is a GET: no admission policy sees it, so only the
			// Role can keep the platform pods' logs out of the account's reach.
			for _, r := range rules {
				rule, _ := r.(map[string]any)
				if grants(rule["apiGroups"], "") && grants(rule["resources"], "pods/log") {
					t.Fatalf("the sandbox Role grants %v on pods/log — it reads the logs of every pod of the namespace, and no admission policy sees a GET", stringList(rule["verbs"]))
				}
			}
		})
	}

	for _, tc := range []struct {
		kind string
		args []string
	}{
		{"Deployment", nil},
		{"StatefulSet", []string{"--set", "mode=local"}},
	} {
		t.Run("server "+tc.kind+" mounts no token", func(t *testing.T) {
			docs := manifests(t, mustRender(t, append(slices.Clip(tc.args), "--set", "runner.sandbox.enabled=true")...))
			spec := podSpec(t, docs, tc.kind, "iterion")
			if got, ok := spec["automountServiceAccountToken"].(bool); !ok || got {
				t.Fatalf("server %s automountServiceAccountToken = %v, want false — the server shares the runner's account and its sandbox grants", tc.kind, spec["automountServiceAccountToken"])
			}
		})
	}
}

// grants reports whether a rule's list names want or the wildcard.
func grants(list any, want string) bool {
	return slices.Contains(stringList(list), want) || slices.Contains(stringList(list), "*")
}

func stringList(v any) []string {
	items, _ := v.([]any)
	out := make([]string, 0, len(items))
	for _, it := range items {
		out = append(out, fmt.Sprint(it))
	}
	return out
}
