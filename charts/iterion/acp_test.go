package chart_test

import (
	"fmt"
	"maps"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// runner.acp — the Kubernetes placement of ACP guests for `acp/` models
// (docs/acp-runner.md § Helm). Off, the render is byte-identical whatever
// the rest of the block says. On, the shared runner carries the eight
// placement flags, its ServiceAccount is bound to the guest-namespace verbs
// the launcher uses (pkg/backend/acp/isolated/kubernetes.go) and the render
// grows by exactly that Role and RoleBinding, createNamespace renders the
// namespace and its single default-deny policy, and a pool that resolves
// no sandbox mounts no token that would hold those verbs. The render
// refuses what the runner would refuse at start, a block no runner would
// carry, a boolean spelled as a string, and the `default` account.
//
// Mutations, each red on its own subtest:
//   - the deployment's ACP branch dropped → "on" and "empty runner.args
//     under a runner.command";
//   - a Role verb added or a rule widened → "on" (exact rules);
//   - a second RoleBinding, a ClusterRole, a ClusterRoleBinding, or a
//     change to an existing RBAC object under ACP → "on" and "a sandboxed
//     pool keeps its token" (RBAC delta);
//   - the pool's automount or any ACP text rendered with ACP off → "off";
//   - the RBAC template gated on anything but iterion.runnerACP → "off";
//   - the RoleBinding subject's namespace read from the guest namespace →
//     "on";
//   - the pool's ACP automount branch dropped → "on";
//   - the pool's automount condition ignoring `$sandbox` → "a sandboxed
//     pool keeps its token";
//   - each arm of the image regex loosened → its image row renders;
//   - each namespace arm dropped or narrowed → its row renders;
//   - a minimum of the range lowered → its zero row renders;
//   - runnerACPInt's kind or 2^53 check dropped → the string, fraction
//     and 2^53 rows render;
//   - the boolean, string, runner.enabled, subcommand, runner.command,
//     runner.args, separator, account-name or `default` refusal dropped →
//     its row renders;
//   - the namespace or account names unquoted → "names that read as
//     YAML scalars".
func TestChartRenderACPPlacement(t *testing.T) {
	const (
		runner    = "iterion-runner"
		guestRole = "iterion-acp-guest"
		guestNS   = "acp-guests"
	)
	digest := strings.Repeat("a", 64)
	image := "reg.example/iterion/acp-guest@sha256:" + digest
	pools := []string{"-f", "values-prod.yaml", "-f", "testdata/values-pools.yaml"}
	poolNames := []string{"iterion-runner-pool-alpha", "iterion-runner-pool-solo"}
	on := func(extra ...string) []string {
		return append(slices.Clip(pools),
			append([]string{
				"--set", "runner.acp.enabled=true",
				"--set", "runner.acp.kubernetes.image=" + image,
				"--set", "runner.acp.kubernetes.namespace=" + guestNS,
				"--set", "runner.acp.maxCalls=6",
			}, extra...)...)
	}
	args := func(t *testing.T, docs []map[string]any, name string) []string {
		t.Helper()
		return stringList(dig(podSpec(t, docs, "Deployment", name), "containers", "0", "args"))
	}
	acpArgs := func(list []string) []string {
		var out []string
		for _, a := range list {
			if strings.HasPrefix(a, "--acp-") {
				out = append(out, a)
			}
		}
		return out
	}
	noGuestObjects := func(t *testing.T, docs []map[string]any) {
		t.Helper()
		for _, kind := range []string{"Role", "RoleBinding"} {
			if find(docs, kind, guestRole) != nil {
				t.Fatalf("a %s %s rendered without runner.acp.enabled", kind, guestRole)
			}
		}
		if find(docs, "NetworkPolicy", "acp-guest-deny-all") != nil || find(docs, "Namespace", guestNS) != nil {
			t.Fatal("the guest namespace or its policy rendered without runner.acp.enabled")
		}
	}

	rbac := func(docs []map[string]any) []string {
		var out []string
		for _, d := range docs {
			switch d["kind"] {
			case "Role", "ClusterRole", "RoleBinding", "ClusterRoleBinding":
				out = append(out, fmt.Sprintf("%v %v/%v", d["kind"], dig(d, "metadata", "namespace"), dig(d, "metadata", "name")))
			}
		}
		slices.Sort(out)
		return out
	}
	// grownByGuestRBAC: the ACP render holds the RBAC objects of the plain
	// render plus the guest Role and RoleBinding, and nothing else.
	grownByGuestRBAC := func(t *testing.T, off, on []map[string]any) {
		t.Helper()
		want := append(rbac(off), "Role "+guestNS+"/"+guestRole, "RoleBinding "+guestNS+"/"+guestRole)
		slices.Sort(want)
		if got := rbac(on); !slices.Equal(got, want) {
			t.Fatalf("RBAC objects with runner.acp = %v, want those without it plus the guest Role and RoleBinding: %v", got, want)
		}
		for _, d := range off {
			switch d["kind"] {
			case "Role", "ClusterRole", "RoleBinding", "ClusterRoleBinding":
				name, ns := dig(d, "metadata", "name"), dig(d, "metadata", "namespace")
				var same map[string]any
				for _, o := range on {
					if o["kind"] == d["kind"] && dig(o, "metadata", "name") == name && dig(o, "metadata", "namespace") == ns {
						same = o
					}
				}
				if !reflect.DeepEqual(same, d) {
					t.Fatalf("runner.acp changes the existing %v %v/%v", d["kind"], ns, name)
				}
			}
		}
	}

	acpTrace := regexp.MustCompile(`acp-guest|--acp-|runner\.acp`)

	t.Run("off", func(t *testing.T) {
		configured := []string{
			"--set", "runner.acp.enabled=false",
			"--set", "runner.acp.kubernetes.image=" + image,
			"--set", "runner.acp.kubernetes.namespace=" + guestNS,
			"--set", "runner.acp.kubernetes.createNamespace=true",
			"--set", "runner.acp.maxCalls=6",
		}
		optedOut := append(slices.Clip(pools), "--set", "runner.sandbox.enabled=true", "--set", "runnerPools[0].sandbox.enabled=false")
		for _, values := range [][]string{nil, {"-f", "values-dev.yaml"}, pools, optedOut} {
			plain := mustRender(t, values...)
			if got := mustRender(t, append(slices.Clip(values), configured...)...); got != plain {
				t.Fatalf("values %v: a configured but disabled runner.acp changes the render", values)
			}
			if trace := acpTrace.FindString(plain); trace != "" {
				t.Fatalf("values %v: runner.acp off leaves %q in the render", values, trace)
			}
			docs := manifests(t, plain)
			if got := acpArgs(args(t, docs, runner)); len(got) != 0 {
				t.Fatalf("runner.acp off renders %v on the runner", got)
			}
			noGuestObjects(t, docs)
			if !slices.Equal(values, pools) {
				continue
			}
			for _, pool := range poolNames {
				if _, set := podSpec(t, docs, "Deployment", pool)["automountServiceAccountToken"]; set {
					t.Fatalf("runner.acp off changes the token mount of %s", pool)
				}
			}
		}
	})

	t.Run("on", func(t *testing.T) {
		offDocs := manifests(t, mustRender(t, pools...))
		docs := manifests(t, mustRender(t, on()...))
		grownByGuestRBAC(t, offDocs, docs)
		want := []string{
			"--acp-kubernetes-image=" + image,
			"--acp-kubernetes-namespace=" + guestNS,
			"--acp-kubernetes-lifetime=15m",
			"--acp-frame-bytes=0",
			"--acp-max-calls=6",
			"--acp-request-bytes=16777216",
			"--acp-response-bytes=16777216",
			"--acp-control-timeout=30s",
		}
		got := args(t, docs, runner)
		if base := args(t, offDocs, runner); !slices.Equal(got, append(slices.Clip(base), want...)) {
			t.Fatalf("runner args = %v, want runner.args %v then %v", got, base, want)
		}
		for _, pool := range poolNames {
			if got := acpArgs(args(t, docs, pool)); len(got) != 0 {
				t.Fatalf("pool %s carries %v — only the shared runner gets the placement", pool, got)
			}
			if mount, ok := podSpec(t, docs, "Deployment", pool)["automountServiceAccountToken"].(bool); !ok || mount {
				t.Fatalf("pool %s resolves no sandbox and mounts the shared token, which now holds the guest-namespace verbs", pool)
			}
		}

		role := must(t, docs, "Role", guestRole)
		if ns := dig(role, "metadata", "namespace"); ns != guestNS {
			t.Fatalf("Role %s in namespace %v, want %s", guestRole, ns, guestNS)
		}
		wantRules := map[string][]string{
			"batch/jobs":                        {"create", "get", "delete"},
			"/pods":                             {"get", "list"},
			"/pods/exec":                        {"get", "create"},
			"networking.k8s.io/networkpolicies": {"list"},
		}
		gotRules := map[string][]string{}
		for _, r := range role["rules"].([]any) {
			rule := r.(map[string]any)
			groups, resources := stringList(rule["apiGroups"]), stringList(rule["resources"])
			if len(groups) != 1 || len(resources) != 1 || len(rule) != 3 {
				t.Fatalf("Role rule %v is not one group, one resource and its verbs", rule)
			}
			key := groups[0] + "/" + resources[0]
			if _, dup := gotRules[key]; dup {
				t.Fatalf("Role grants %s twice", key)
			}
			gotRules[key] = stringList(rule["verbs"])
		}
		if !maps.EqualFunc(gotRules, wantRules, slices.Equal) {
			t.Fatalf("Role rules = %v, want exactly %v", gotRules, wantRules)
		}

		binding := must(t, docs, "RoleBinding", guestRole)
		if ns := dig(binding, "metadata", "namespace"); ns != guestNS {
			t.Fatalf("RoleBinding in namespace %v, want %s", ns, guestNS)
		}
		subjects, _ := binding["subjects"].([]any)
		wantSubject := map[string]any{"kind": "ServiceAccount", "name": "iterion", "namespace": renderNamespace}
		if len(subjects) != 1 || !maps.Equal(subjects[0].(map[string]any), wantSubject) {
			t.Fatalf("RoleBinding subjects = %v, want only %v", subjects, wantSubject)
		}
		if ref := dig(binding, "roleRef", "name"); ref != guestRole || dig(binding, "roleRef", "kind") != "Role" {
			t.Fatalf("RoleBinding roleRef = %v, want Role %s", binding["roleRef"], guestRole)
		}
		if sa := dig(podSpec(t, docs, "Deployment", runner), "serviceAccountName"); sa != "iterion" {
			t.Fatalf("the runner runs as %v, not the bound account", sa)
		}
		if find(docs, "Namespace", guestNS) != nil || find(docs, "NetworkPolicy", "acp-guest-deny-all") != nil {
			t.Fatal("the guest namespace rendered without createNamespace")
		}
	})

	t.Run("createNamespace", func(t *testing.T) {
		docs := manifests(t, mustRender(t, on("--set", "runner.acp.kubernetes.createNamespace=true")...))
		ns := must(t, docs, "Namespace", guestNS)
		if level := stringMap(dig(ns, "metadata", "labels"))["pod-security.kubernetes.io/enforce"]; level != "restricted" {
			t.Fatalf("guest namespace Pod Security level = %q, want restricted", level)
		}
		policies := 0
		for _, d := range docs {
			if d["kind"] == "NetworkPolicy" && dig(d, "metadata", "namespace") == guestNS {
				policies++
			}
		}
		if policies != 1 {
			t.Fatalf("%d NetworkPolicies in %s, want exactly the default-deny one — the launcher refuses any other", policies, guestNS)
		}
		spec, _ := must(t, docs, "NetworkPolicy", "acp-guest-deny-all")["spec"].(map[string]any)
		if sel, ok := spec["podSelector"].(map[string]any); !ok || len(sel) != 0 {
			t.Fatalf("policy podSelector = %v, want {}", spec["podSelector"])
		}
		if types := stringList(spec["policyTypes"]); !slices.Equal(types, []string{"Ingress", "Egress"}) {
			t.Fatalf("policyTypes = %v, want [Ingress Egress]", types)
		}
		if len(spec) != 2 {
			t.Fatalf("policy spec %v carries a rule; the launcher accepts only podSelector and policyTypes", spec)
		}
	})

	t.Run("a sandboxed pool keeps its token", func(t *testing.T) {
		offDocs := manifests(t, mustRender(t, append(slices.Clip(pools), "--set", "runner.sandbox.enabled=true")...))
		docs := manifests(t, mustRender(t, on("--set", "runner.sandbox.enabled=true")...))
		grownByGuestRBAC(t, offDocs, docs)
		for _, pool := range poolNames {
			if _, set := podSpec(t, docs, "Deployment", pool)["automountServiceAccountToken"]; set {
				t.Fatalf("pool %s resolves the sandbox and lost its token", pool)
			}
		}
	})

	t.Run("a named account", func(t *testing.T) {
		for _, name := range []string{"iterion-operator", "ops.iterion-runner"} {
			docs := manifests(t, mustRender(t, on("--set", "serviceAccount.create=false", "--set", "serviceAccount.name="+name)...))
			subjects, _ := must(t, docs, "RoleBinding", name+"-acp-guest")["subjects"].([]any)
			if len(subjects) != 1 || dig(subjects[0], "name") != name {
				t.Fatalf("RoleBinding subjects = %v, want the named account %s", subjects, name)
			}
		}
	})

	t.Run("integers from a values file", func(t *testing.T) {
		file := valuesFile(t, "runner:\n  acp:\n    requestBytes: 1048576\n    frameBytes: 33554432\n")
		got := acpArgs(args(t, manifests(t, mustRender(t, on("-f", file)...)), runner))
		for _, want := range []string{"--acp-request-bytes=1048576", "--acp-frame-bytes=33554432"} {
			if !slices.Contains(got, want) {
				t.Fatalf("args %v lack %s", got, want)
			}
		}
	})

	t.Run("empty runner.args under a runner.command", func(t *testing.T) {
		file := valuesFile(t, "runner:\n  command: [/usr/bin/tini, --, /usr/local/bin/iterion, runner]\n  args: []\n")
		got := args(t, manifests(t, mustRender(t, on("-f", file)...)), runner)
		if len(got) != 8 || len(acpArgs(got)) != 8 {
			t.Fatalf("runner args = %v, want the eight placement flags alone", got)
		}
	})

	t.Run("names that read as YAML scalars", func(t *testing.T) {
		for _, name := range []string{"null", "123", "yes"} {
			docs := manifests(t, mustRender(t, on("--set-string", "runner.acp.kubernetes.namespace="+name, "--set", "runner.acp.kubernetes.createNamespace=true")...))
			for _, kind := range []string{"Role", "RoleBinding", "NetworkPolicy"} {
				var d map[string]any
				for _, doc := range docs {
					if doc["kind"] == kind && (dig(doc, "metadata", "name") == guestRole || dig(doc, "metadata", "name") == "acp-guest-deny-all") {
						d = doc
					}
				}
				if got := dig(d, "metadata", "namespace"); got != name {
					t.Fatalf("namespace %q: %s lands in %#v — an unquoted name reads as another scalar and the object falls back to the release namespace", name, kind, got)
				}
			}
			if got := dig(must(t, docs, "Namespace", name), "metadata", "name"); got != name {
				t.Fatalf("Namespace name = %#v, want the string %q", got, name)
			}
		}
	})

	t.Run("accepted images", func(t *testing.T) {
		for _, ref := range []string{
			"reg.example:5000/iterion/acp-guest@sha256:" + digest,
			"localhost/acp@sha256:" + digest,
			"reg.example/iter_ion/acp.guest-v2@sha256:" + digest,
		} {
			got := acpArgs(args(t, manifests(t, mustRender(t, on("--set", "runner.acp.kubernetes.image="+ref)...)), runner))
			if !slices.Contains(got, "--acp-kubernetes-image="+ref) {
				t.Fatalf("image %s: args %v", ref, got)
			}
		}
	})

	refusals := []struct {
		name, want string
		args       []string
	}{
		{"a tag", "runner.acp.kubernetes.image", []string{"--set", "runner.acp.kubernetes.image=reg.example/iterion/acp-guest:v1"}},
		{"no repository", "runner.acp.kubernetes.image", []string{"--set", "runner.acp.kubernetes.image=acp@sha256:" + digest}},
		{"an uppercase registry", "runner.acp.kubernetes.image", []string{"--set", "runner.acp.kubernetes.image=Reg.example/acp@sha256:" + digest}},
		{"an uppercase digest", "runner.acp.kubernetes.image", []string{"--set", "runner.acp.kubernetes.image=reg.example/acp@sha256:" + strings.Repeat("A", 64)}},
		{"a short digest", "runner.acp.kubernetes.image", []string{"--set", "runner.acp.kubernetes.image=reg.example/acp@sha256:" + digest[:63]}},
		{"no namespace", "runner.acp.kubernetes.namespace", []string{"--set", "runner.acp.kubernetes.namespace="}},
		{"the release namespace", "runner.acp.kubernetes.namespace", []string{"--set", "runner.acp.kubernetes.namespace=" + renderNamespace}},
		{"default", "runner.acp.kubernetes.namespace", []string{"--set", "runner.acp.kubernetes.namespace=default"}},
		{"kube-system", "runner.acp.kubernetes.namespace", []string{"--set", "runner.acp.kubernetes.namespace=kube-system"}},
		{"not a label", "runner.acp.kubernetes.namespace", []string{"--set", "runner.acp.kubernetes.namespace=Acp_Guests"}},
		{"a long label", "runner.acp.kubernetes.namespace", []string{"--set", "runner.acp.kubernetes.namespace=" + strings.Repeat("a", 64)}},
		{"no calls", "runner.acp.maxCalls must be at least 1", []string{"--set", "runner.acp.maxCalls=0"}},
		{"no request bytes", "runner.acp.requestBytes must be at least 1", []string{"--set", "runner.acp.requestBytes=0"}},
		{"no response bytes", "runner.acp.responseBytes must be at least 1", []string{"--set", "runner.acp.responseBytes=0"}},
		{"negative frame bytes", "runner.acp.frameBytes must be at least 0", []string{"--set", "runner.acp.frameBytes=-1"}},
		{"a string", "runner.acp.frameBytes must be an integer", []string{"--set-string", "runner.acp.frameBytes=16Mi"}},
		{"a fraction", "runner.acp.requestBytes must be an integer", []string{"-f", valuesFile(t, "runner:\n  acp:\n    requestBytes: 1.5\n")}},
		{"a long digest", "runner.acp.kubernetes.image", []string{"--set", "runner.acp.kubernetes.image=reg.example/acp@sha256:" + digest + "a"}},
		{"trailing junk", "runner.acp.kubernetes.image", []string{"--set", "runner.acp.kubernetes.image=reg.example/acp@sha256:" + digest + "x"}},
		{"leading junk", "runner.acp.kubernetes.image", []string{"--set", "runner.acp.kubernetes.image=-reg.example/acp@sha256:" + digest}},
		{"a trailing newline", "runner.acp.kubernetes.image", []string{"--set-string", "runner.acp.kubernetes.image=reg.example/acp@sha256:" + digest + "\n"}},
		{"a named port", "runner.acp.kubernetes.image", []string{"--set", "runner.acp.kubernetes.image=reg.example:http/acp@sha256:" + digest}},
		{"an uppercase path", "runner.acp.kubernetes.image", []string{"--set", "runner.acp.kubernetes.image=reg.example/Acp@sha256:" + digest}},
		{"an underscore registry", "runner.acp.kubernetes.image", []string{"--set", "runner.acp.kubernetes.image=reg_example/acp@sha256:" + digest}},
		{"an IPv6 registry", "runner.acp.kubernetes.image", []string{"--set", "runner.acp.kubernetes.image=[::1]:5000/acp@sha256:" + digest}},
		{"kube-public", "runner.acp.kubernetes.namespace", []string{"--set", "runner.acp.kubernetes.namespace=kube-public"}},
		{"kube-node-lease", "runner.acp.kubernetes.namespace", []string{"--set", "runner.acp.kubernetes.namespace=kube-node-lease"}},
		{"a trailing dash", "runner.acp.kubernetes.namespace", []string{"--set", "runner.acp.kubernetes.namespace=acp-"}},
		{"2^53 from a values file", "runner.acp.requestBytes must be an integer", []string{"-f", valuesFile(t, "runner:\n  acp:\n    requestBytes: 9007199254740993\n")}},
		{"enabled as a string", "runner.acp.enabled must be a boolean", []string{"--set-string", "runner.acp.enabled=false"}},
		{"createNamespace as a string", "runner.acp.kubernetes.createNamespace must be a boolean", []string{"--set-string", "runner.acp.kubernetes.createNamespace=false"}},
		{"no shared runner", "runner.enabled=false", []string{"--set", "runner.enabled=false"}},
		{"a number as namespace", "runner.acp.kubernetes.namespace must be a string", []string{"--set", "runner.acp.kubernetes.namespace=123"}},
		{"a boolean as namespace", "runner.acp.kubernetes.namespace must be a string", []string{"--set", "runner.acp.kubernetes.namespace=true"}},
		{"a number as image", "runner.acp.kubernetes.image must be a string", []string{"--set", "runner.acp.kubernetes.image=1"}},
		{"no subcommand", "empty runner.command and runner.args", []string{"-f", valuesFile(t, "runner:\n  args: []\n")}},
		{"a flag in runner.command", "runner.command carries \"--acp-max-calls=2\"", []string{"--set", "runner.command={iterion,runner,--acp-max-calls=2}"}},
		{"a separator in runner.args", "runner.args carries \"--\"", []string{"--set", "runner.args={runner,--}"}},
		{"a flag in runner.args", "runner.args carries \"--acp-max-calls=2\"", []string{"--set", "runner.args={runner,--acp-max-calls=2}"}},
		{"a second placement in runner.args", "runner.args carries \"--acp-docker-image", []string{"--set", "runner.args={runner,--acp-docker-image=sha256:" + digest + "}"}},
		{"the default account", "`default` ServiceAccount", []string{"--set", "serviceAccount.create=false"}},
		{"the default account by name", "`default` ServiceAccount", []string{"--set", "serviceAccount.create=false", "--set", "serviceAccount.name=default"}},
		{"the default account created", "`default` ServiceAccount", []string{"--set", "serviceAccount.name=default"}},
		{"a double-dot account name", "is not a Kubernetes object name", []string{"--set", "serviceAccount.create=false", "--set", "serviceAccount.name=a..b"}},
		{"a dash-dot account name", "is not a Kubernetes object name", []string{"--set", "serviceAccount.create=false", "--set", "serviceAccount.name=a-.b"}},
		{"a spaced account name", "is not a Kubernetes object name", []string{"-f", valuesFile(t, "serviceAccount:\n  create: false\n  name: \" default\"\n")}},
		{"a trailing-space account name", "is not a Kubernetes object name", []string{"-f", valuesFile(t, "serviceAccount:\n  create: false\n  name: \"default \"\n")}},
	}
	for _, tc := range refusals {
		t.Run(fmt.Sprintf("refuses %s", tc.name), func(t *testing.T) {
			mustRefuse(t, tc.want, on(tc.args...)...)
		})
	}
}
