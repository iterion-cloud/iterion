package chart_test

import (
	"fmt"
	"maps"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/internal/rendergate"
	"github.com/iterion-cloud/iterion/pkg/envspec"
)

const gatewayName = "iterion-llm-gateway"

func gatewayArgs(more ...string) []string {
	return append([]string{"-f", "values-prod.yaml", "-f", "testdata/values-llm-gateway.yaml"}, more...)
}

func TestLLMGatewayIsAnOption(t *testing.T) {
	for _, line := range strings.Split(mustRender(t, "-f", "values-prod.yaml", "--set", "networkPolicy.enabled=true", "--set", "metrics.prometheusRule.enabled=true"), "\n") {
		if strings.Contains(strings.ToLower(line), "llm-gateway") || strings.Contains(line, "LLM_GATEWAY") {
			t.Errorf("rendered without llmGateway.enabled: %s", line)
		}
	}
}

// `helm upgrade --reuse-values` keeps the values of a chart that had no such
// block, and none of the new defaults.
func TestLLMGatewayIsAbsentFromOlderValues(t *testing.T) {
	args := []string{"-f", "values-prod.yaml", "--set", "networkPolicy.enabled=true", "--set", "metrics.prometheusRule.enabled=true"}
	if before, now := mustRender(t, args...), mustRender(t, append(args, "--set", "llmGateway=null")...); before != now {
		t.Error("without the block, the chart renders something else than with it off")
	}
}

// The values the operator's guide shows are the ones the chart takes.
func TestLLMGatewayGuideRenders(t *testing.T) {
	guide, err := os.ReadFile("../../docs/cloud-deployment.md")
	if err != nil {
		t.Fatal(err)
	}
	_, section, _ := strings.Cut(string(guide), "\n## The LLM gateway\n")
	section, _, _ = strings.Cut(section, "\n## ")
	_, values, found := strings.Cut(section, "```yaml\n")
	values, _, closed := strings.Cut(values, "```")
	if !found || !closed || !strings.Contains(values, "sha256:…") {
		t.Fatalf("no values in the guide:\n%s", section)
	}
	lines := strings.Split(strings.Replace(values, "sha256:…", "sha256:"+strings.Repeat("a", 64), 1), "\n")
	for i := range lines {
		lines[i] = strings.TrimPrefix(lines[i], "   ") // the list it is written in
	}
	docs := manifests(t, mustRender(t, "-f", valuesFile(t, strings.Join(lines, "\n"))))
	for kind, name := range map[string]string{"Deployment": gatewayName, "ScaledObject": gatewayName, "Ingress": gatewayName, "NetworkPolicy": gatewayName, "PodMonitor": "iterion"} {
		must(t, docs, kind, name)
	}
	if monitored, err := rendergate.SelectorMatches(dig(must(t, docs, "PodMonitor", "iterion"), "spec", "selector"),
		stringMap(dig(must(t, docs, "Deployment", gatewayName), "spec", "template", "metadata", "labels"))); err != nil || !monitored {
		t.Errorf("Prometheus does not scrape what KEDA reads: %v", err)
	}
}

func TestLLMGatewayRefusesWhatWouldNotServe(t *testing.T) {
	keda := []string{"--set", "llmGateway.autoscaling.kind=keda", "--set", "llmGateway.autoscaling.prometheusAddress=http://prometheus:9090"}
	for want, args := range map[string][]string{
		"llmGateway.publicURL":                       {"--set", "llmGateway.publicURL=http://llm.example.org"},
		"without a path":                             {"--set", "llmGateway.publicURL=https://llm.example.org/v1"},
		"llmGateway.timezone":                        {"--set", "llmGateway.timezone="},
		"llmGateway.existingSecret":                  {"--set", "llmGateway.existingSecret="},
		"llmGateway.admin.existingSecret":            {"--set", "llmGateway.admin.existingSecret="},
		"llmGateway.replicas must be at least 2":     {"--set", "llmGateway.replicas=1"},
		"must be none, keda or hpa":                  {"--set", "llmGateway.autoscaling.kind=both"},
		"is under llmGateway.replicas":               append(slices.Clone(keda), "--set", "llmGateway.autoscaling.maxReplicas=1"),
		"llmGateway.autoscaling.prometheusAddress":   {"--set", "llmGateway.autoscaling.kind=keda"},
		"needs metrics.enabled":                      append(slices.Clone(keda), "--set", "metrics.enabled=false"),
		"is over llmGateway.maxCalls":                append(slices.Clone(keda), "--set", "llmGateway.maxCalls=100"),
		"llmGateway.networkPolicy.database":          {"--set-json", "llmGateway.networkPolicy.database=[]"},
		"llmGateway.networkPolicy.controllerNamespa": {"--set-json", "llmGateway.networkPolicy.controllerNamespaces=[]"},
		"needs mode=cloud":                           {"--set", "mode=local"},
		"llmGateway.image.digest must be":            {"--set", "llmGateway.image.digest=v7.0.0"},
		"llmGateway.image resolves to":               {"--set", "image.requireDigest=true", "--set", "image.digest=sha256:" + strings.Repeat("a", 64)},
		"providerPorts":                              {"--set-json", "llmGateway.networkPolicy.providerPorts=[65536]"},
		"replicaCount":                               {"--set", "llmGateway.replicaCount=3"}, // the schema: a misspelt value is not ignored
	} {
		t.Run(want, func(t *testing.T) { mustRefuse(t, want, gatewayArgs(args...)...) })
	}
}

// The pods have no right on the cluster, nothing to write, and restart for a
// release of iterion only if their own digest moved.
func TestLLMGatewayPodsStandAlone(t *testing.T) {
	digest := "sha256:" + strings.Repeat("a", 64)
	docs := manifests(t, mustRender(t, gatewayArgs("--set", "llmGateway.image.digest="+digest)...))
	pod := podSpec(t, docs, "Deployment", gatewayName)
	if pod["serviceAccountName"] != gatewayName || pod["automountServiceAccountToken"] != false ||
		must(t, docs, "ServiceAccount", gatewayName)["automountServiceAccountToken"] != false {
		t.Errorf("its account is %v, a token mounted: %v", pod["serviceAccountName"], pod["automountServiceAccountToken"])
	}
	for _, d := range docs {
		if kind := fmt.Sprint(d["kind"]); strings.HasSuffix(kind, "RoleBinding") && strings.Contains(fmt.Sprint(d["subjects"]), gatewayName) {
			t.Errorf("a %s names its account", kind)
		}
	}
	c := dig(pod, "containers", "0")
	if dig(pod, "securityContext", "runAsNonRoot") != true || dig(c, "securityContext", "readOnlyRootFilesystem") != true ||
		dig(c, "securityContext", "allowPrivilegeEscalation") != false || fmt.Sprint(dig(c, "securityContext", "capabilities", "drop")) != "[ALL]" {
		t.Errorf("it runs with %v and %v", pod["securityContext"], dig(c, "securityContext"))
	}
	if got := dig(c, "image"); got != "ghcr.io/iterion-cloud/iterion-llm-gateway@"+digest {
		t.Errorf("image %v", got)
	}
	if dig(c, "envFrom") != nil {
		t.Error("it reads a whole ConfigMap or Secret")
	}
	version := fmt.Sprint(dig(must(t, docs, "Deployment", gatewayName), "metadata", "labels", "app.kubernetes.io/version"))
	template := fmt.Sprint(dig(must(t, docs, "Deployment", gatewayName), "spec", "template"))
	if version == "" || strings.Contains(template, version) || strings.Contains(template, "checksum") {
		t.Errorf("a release of iterion (%s) changes its pods: %s", version, template)
	}
}

// The gateway and the server count the same days in the same database, with the
// same sealing key, each under its own user; the runner knows nothing of it.
func TestLLMGatewayAndServerAgree(t *testing.T) {
	docs := manifests(t, mustRender(t, gatewayArgs("--set", "llmGateway.database=other", "--set", "llmGateway.allowPrivateProviders=true")...))
	its := envMap(dig(podSpec(t, docs, "Deployment", gatewayName), "containers", "0"))
	servers := envMap(dig(podSpec(t, docs, "Deployment", "iterion"), "containers", "0"))
	const gw, admin = "ITERION_LLM_GATEWAY_", "ITERION_LLM_GATEWAY_ADMIN_"
	for _, name := range []string{"MONGO_DB", "TIMEZONE", "ALLOW_PRIVATE_PROVIDERS", "SECRETS_KEY", "SECRETS_KEYS", "SECRETS_KEY_ID"} {
		mine, theirs := maps.Clone(its[gw+name]), maps.Clone(servers[admin+name])
		if mine == nil || theirs == nil {
			t.Errorf("%s: the gateway has %v, the server %v", name, mine, theirs)
			continue
		}
		delete(mine, "name")
		delete(theirs, "name")
		if fmt.Sprint(mine) != fmt.Sprint(theirs) {
			t.Errorf("%s: the gateway has %v, the server %v", name, mine, theirs)
		}
	}
	mine, theirs := its[gw+"MONGO_URI"], servers[admin+"MONGO_URI"]
	if a, b := dig(mine, "valueFrom", "secretKeyRef", "name"), dig(theirs, "valueFrom", "secretKeyRef", "name"); a == nil || b == nil || a == b {
		t.Errorf("the gateway's user is in %v, the server's in %v", a, b)
	}
	if got := servers[admin+"PUBLIC_URL"]["value"]; got != "https://llm.example.org" {
		t.Errorf("the studio shows %v", got)
	}
	for name := range its {
		if _, known := envspec.Lookup(name); !known {
			t.Errorf("no program reads %s", name)
		}
	}
	for _, d := range docs {
		kind, name := fmt.Sprint(d["kind"]), fmt.Sprint(dig(d, "metadata", "name"))
		if (kind == "Deployment" && (name == "iterion" || name == gatewayName)) || kind == "PrometheusRule" {
			continue
		}
		if strings.Contains(fmt.Sprint(d), gw) {
			t.Errorf("%s %s holds a variable of the gateway", kind, name)
		}
	}
}

// Whoever waits for a call waits longer than it lasts.
func TestLLMGatewayWaitsForTheLongestCall(t *testing.T) {
	const longest = 2400
	docs := manifests(t, mustRender(t, gatewayArgs("--set", fmt.Sprintf("llmGateway.callTimeoutSeconds=%d", longest),
		"--set-string", `llmGateway.ingress.annotations.nginx\.ingress\.kubernetes\.io/proxy-body-size=8m`)...))
	pod := podSpec(t, docs, "Deployment", gatewayName)
	if got := envMap(dig(pod, "containers", "0"))["ITERION_LLM_GATEWAY_CALL_TIMEOUT"]["value"]; got != fmt.Sprintf("%ds", longest) {
		t.Errorf("a call lasts %v", got)
	}
	// cmd/iterion-llm-gateway: 5 s of notice, the call, 3 min to settle it.
	if got, _ := strconv.Atoi(fmt.Sprint(pod["terminationGracePeriodSeconds"])); got < longest+185 {
		t.Errorf("a pod is killed after %d s", got)
	}
	ingress := must(t, docs, "Ingress", gatewayName)
	notes := stringMap(dig(ingress, "metadata", "annotations"))
	for _, name := range []string{"nginx.ingress.kubernetes.io/proxy-read-timeout", "nginx.ingress.kubernetes.io/proxy-send-timeout", "haproxy-ingress.github.io/timeout-server"} {
		if got, _ := strconv.Atoi(strings.TrimSuffix(notes[name], "s")); got <= longest {
			t.Errorf("%s: %q", name, notes[name])
		}
	}
	for _, name := range []string{"proxy-buffering", "proxy-request-buffering"} {
		if got := notes["nginx.ingress.kubernetes.io/"+name]; got != "off" {
			t.Errorf("%s: %q", name, got)
		}
	}
	if got := notes["nginx.ingress.kubernetes.io/proxy-body-size"]; got != "8m" {
		t.Errorf("the operator's own annotation became %q", got)
	}
	if host, tls := dig(ingress, "spec", "rules", "0", "host"), dig(ingress, "spec", "tls", "0", "hosts", "0"); host != "llm.example.org" || tls != host {
		t.Errorf("it serves %v, with a certificate for %v", host, tls)
	}
	if paths, _ := dig(ingress, "spec", "rules", "0", "http", "paths").([]any); len(paths) != 1 || dig(paths, "0", "path") != "/v1" {
		t.Errorf("it exposes %v", paths)
	}
}

// readsItsOwnPods says that a query selects this release's replicas, and neither
// another release's nor another namespace's.
func readsItsOwnPods(query string) bool {
	pods := regexp.MustCompile(`pod=~"([^"]*)"`).FindStringSubmatch(query)
	if pods == nil || !strings.Contains(query, `namespace="`+renderNamespace+`"`) {
		return false
	}
	matches := regexp.MustCompile("^(?:" + pods[1] + ")$").MatchString
	return matches(gatewayName+"-6d5f7c9b8-x2x7k") && !matches("iterion-staging-llm-gateway-6d5f7c9b8-x2x7k") && !matches("iterion-6d5f7c9b8-x2x7k")
}

func TestLLMGatewayScales(t *testing.T) {
	byKind := func(kind string, more ...string) (deployment, keda, hpa map[string]any) {
		docs := manifests(t, mustRender(t, gatewayArgs(append(more, "--set", "llmGateway.autoscaling.kind="+kind, "--set", "llmGateway.replicas=3",
			"--set", "llmGateway.autoscaling.prometheusAddress=http://prometheus:9090")...)...))
		if must(t, docs, "PodDisruptionBudget", gatewayName) == nil {
			t.Error("no budget for its disruptions")
		}
		return must(t, docs, "Deployment", gatewayName), find(docs, "ScaledObject", gatewayName), find(docs, "HorizontalPodAutoscaler", gatewayName)
	}

	d, keda, hpa := byKind("none")
	if fmt.Sprint(dig(d, "spec", "replicas")) != "3" || keda != nil || hpa != nil {
		t.Errorf("none: %v replicas, %v, %v", dig(d, "spec", "replicas"), keda, hpa)
	}
	if up := dig(d, "spec", "strategy", "rollingUpdate"); fmt.Sprint(dig(up, "maxUnavailable")) != "0" {
		t.Errorf("a rollout: %v", up)
	}

	d, keda, hpa = byKind("keda")
	if dig(d, "spec", "replicas") != nil || keda == nil || hpa != nil {
		t.Fatalf("keda: %v replicas, %v, %v", dig(d, "spec", "replicas"), keda, hpa)
	}
	trigger := dig(keda, "spec", "triggers", "0")
	if fmt.Sprint(dig(keda, "spec", "minReplicaCount")) != "3" || fmt.Sprint(dig(keda, "spec", "maxReplicaCount")) != "10" ||
		dig(keda, "spec", "scaleTargetRef", "name") != gatewayName || dig(trigger, "metadata", "ignoreNullValues") != "false" || dig(trigger, "metricType") != "AverageValue" {
		t.Errorf("keda: %v", keda["spec"])
	}
	query := fmt.Sprint(dig(trigger, "metadata", "query"))
	series := seriesSelectors(t, query)
	if len(series) != 1 || len(bootSeries(t)[series[0].name]) == 0 || !strings.HasPrefix(query, "sum(") {
		t.Errorf("keda reads %s, which no replica serves", query)
	}
	if !readsItsOwnPods(query) {
		t.Errorf("keda reads %s, which are not this release's pods", query)
	}

	d, keda, hpa = byKind("hpa")
	if dig(d, "spec", "replicas") != nil || keda != nil || hpa == nil {
		t.Fatalf("hpa: %v replicas, %v, %v", dig(d, "spec", "replicas"), keda, hpa)
	}
	if fmt.Sprint(dig(hpa, "spec", "minReplicas")) != "3" || dig(hpa, "spec", "scaleTargetRef", "name") != gatewayName ||
		dig(hpa, "spec", "metrics", "0", "resource", "name") != "memory" || dig(hpa, "spec", "metrics", "1", "resource", "name") != "cpu" {
		t.Errorf("hpa: %v", hpa["spec"])
	}
}

// The autoscaler has the labels by which the guide looks for it, which KEDA copies
// on the one it creates, and a name that KEDA takes.
func TestLLMGatewayAutoscalerIsFound(t *testing.T) {
	guide, err := os.ReadFile("../../docs/cloud-deployment.md")
	if err != nil {
		t.Fatal(err)
	}
	const labels = "app.kubernetes.io/instance=<release>,app.kubernetes.io/component=llm-gateway"
	if !strings.Contains(string(guide), "kubectl get hpa -l "+labels) {
		t.Error("the guide looks for another autoscaler")
	}
	for kind, object := range map[string]string{"keda": "ScaledObject", "hpa": "HorizontalPodAutoscaler"} {
		for _, long := range []string{"", strings.Repeat("r", 63)} {
			docs := manifests(t, mustRender(t, gatewayArgs("--set", "llmGateway.autoscaling.kind="+kind, "--set", "fullnameOverride="+long,
				"--set", "llmGateway.autoscaling.prometheusAddress=http://prometheus:9090")...))
			found := 0
			for _, d := range docs {
				if d["kind"] != object || dig(d, "metadata", "labels", "app.kubernetes.io/component") != "llm-gateway" || dig(d, "metadata", "labels", "app.kubernetes.io/instance") != "iterion" {
					continue
				}
				found++
				name := fmt.Sprint(dig(d, "metadata", "name"))
				if kind == "keda" {
					name = fmt.Sprint(dig(d, "spec", "advanced", "horizontalPodAutoscalerConfig", "name"))
				}
				if len(name) > 63 || !strings.Contains(name, "llm-gateway") {
					t.Errorf("%s: its autoscaler is %q, of %d characters", kind, name, len(name))
				}
			}
			if found != 1 {
				t.Errorf("%s: the guide finds %d autoscalers", kind, found)
			}
		}
	}
}

func TestLLMGatewayNetwork(t *testing.T) {
	selects := func(policy map[string]any, labels map[string]string) bool {
		ok, err := rendergate.SelectorMatches(dig(policy, "spec", "podSelector"), labels)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	docs := manifests(t, mustRender(t, gatewayArgs("--set", "networkPolicy.enabled=true", "--set", "metrics.enabled=true",
		"--set-json", `llmGateway.networkPolicy.providerPorts=[443,8443]`,
		"--set-json", `llmGateway.networkPolicy.extraEgress=[{"to":[{"ipBlock":{"cidr":"10.1.2.3/32"}}]}]`)...))
	labels := func(name string) map[string]string {
		return stringMap(dig(must(t, docs, "Deployment", name), "spec", "template", "metadata", "labels"))
	}
	its, iterions := must(t, docs, "NetworkPolicy", gatewayName), must(t, docs, "NetworkPolicy", "iterion")
	if !selects(its, labels(gatewayName)) || selects(iterions, labels(gatewayName)) {
		t.Error("its pods are not under its policy alone: what iterion's allows is added to it")
	}
	for _, name := range []string{"iterion", "iterion-runner"} {
		if selects(its, labels(name)) || !selects(iterions, labels(name)) {
			t.Errorf("%s is not under iterion's policy alone", name)
		}
	}
	if from := dig(its, "spec", "ingress", "0", "from"); fmt.Sprint(from) != "[map[namespaceSelector:map[matchLabels:map[kubernetes.io/metadata.name:ingress-nginx]]]]" {
		t.Errorf("it is called from %v", from)
	}
	if got := fmt.Sprint(dig(its, "spec", "ingress", "0", "ports")); got != "[map[port:8080 protocol:TCP]]" {
		t.Errorf("the ingress reaches %s", got)
	}
	egress, _ := dig(its, "spec", "egress").([]any)
	if len(egress) != 4 || dig(egress, "1", "to", "0", "namespaceSelector", "matchLabels", "kubernetes.io/metadata.name") != "databases" ||
		dig(egress, "3", "to", "0", "ipBlock", "cidr") != "10.1.2.3/32" {
		t.Fatalf("it calls %v", egress)
	}
	if got := fmt.Sprint(dig(egress, "2", "ports")); got != "[map[port:443 protocol:TCP] map[port:8443 protocol:TCP]]" {
		t.Errorf("its providers answer on %s", got)
	}
	public := fmt.Sprint(dig(egress, "2", "to"))
	for _, private := range []string{"10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "169.254.0.0/16", "172.16.0.0/12", "192.168.0.0/16", "fc00::/7", "fe80::/10"} {
		if !strings.Contains(public, private) {
			t.Errorf("a provider may be in %s: %s", private, public)
		}
	}

	// Without a port, no public address: a rule without one would allow them all.
	for _, none := range []string{"[]", "null"} {
		closed := manifests(t, mustRender(t, gatewayArgs("--set-json", "llmGateway.networkPolicy.providerPorts="+none)...))
		if egress := dig(must(t, closed, "NetworkPolicy", gatewayName), "spec", "egress"); strings.Contains(fmt.Sprint(egress), "0.0.0.0/0") {
			t.Errorf("providerPorts %s: it calls %v", none, egress)
		}
	}

	// The dev store is its database, and lets it in.
	docs = manifests(t, mustRender(t, "-f", "values-dev.yaml", "-f", "testdata/values-llm-gateway.yaml",
		"--set", "networkPolicy.enabled=true", "--set-json", "llmGateway.networkPolicy.database=[]"))
	store := stringMap(dig(must(t, docs, "Deployment", "iterion-mongodb"), "spec", "template", "metadata", "labels"))
	for _, end := range []struct {
		selector any
		labels   map[string]string
	}{
		{dig(must(t, docs, "NetworkPolicy", gatewayName), "spec", "egress", "1", "to", "0", "podSelector"), store},
		{dig(must(t, docs, "NetworkPolicy", "iterion-dev-stores"), "spec", "ingress", "0", "from", "0", "podSelector"), labels(gatewayName)},
	} {
		if ok, err := rendergate.SelectorMatches(end.selector, end.labels); err != nil || !ok {
			t.Errorf("%v does not select %v: %v", end.selector, end.labels, err)
		}
	}
}

// A PodMonitor in the monitoring's own namespace still finds the pods in theirs.
func TestThePodMonitorFindsThePodsFromElsewhere(t *testing.T) {
	names := func(args ...string) any {
		return dig(must(t, manifests(t, mustRender(t, gatewayArgs(append(args, "--set", "metrics.enabled=true", "--set", "metrics.podMonitor.enabled=true")...)...)), "PodMonitor", "iterion"),
			"spec", "namespaceSelector", "matchNames")
	}
	if got := names("--set", "metrics.podMonitor.namespace=monitoring"); fmt.Sprint(got) != "["+renderNamespace+"]" {
		t.Errorf("from elsewhere, it looks in %v", got)
	}
	if got := names(); got != nil {
		t.Errorf("beside them, it looks in %v", got)
	}
}

// Two releases may share a Prometheus: each alert speaks of its own replicas.
func TestLLMGatewayAlertsAreItsOwn(t *testing.T) {
	docs := manifests(t, mustRender(t, gatewayArgs("--set", "metrics.prometheusRule.enabled=true")...))
	rules := ruleGroups(t, docs)["iterion.llm-gateway"]
	series := regexp.MustCompile(`iterion_llm_gateway_[a-z_]+(\{[^}]*\})?`)
	for _, r := range rules {
		for _, m := range series.FindAllStringSubmatch(fmt.Sprint(r["expr"]), -1) {
			if !readsItsOwnPods(m[1]) {
				t.Errorf("%s reads %s", r["alert"], m[0])
			}
		}
		if labels := stringMap(r["labels"]); labels["namespace"] != renderNamespace || labels["release"] != "iterion" {
			t.Errorf("%s does not say whose it is: %v", r["alert"], labels)
		}
	}
	for alert, start := range map[string]string{"IterionLlmGatewayAbsent": "absent(", "IterionLlmGatewayRefusing": "min(", "IterionLlmGatewayReplicaRefusing": "max(", "IterionLlmGatewayDegraded": "max("} {
		if r := rule(rules, alert, nil); r == nil || !strings.HasPrefix(fmt.Sprint(r["expr"]), start) {
			t.Errorf("%s: %v", alert, r)
		}
	}
}

func TestLLMGatewaySelectorsAreAlive(t *testing.T) {
	for _, kind := range []string{"none", "keda", "hpa"} {
		judgeClean(t, mustRender(t, gatewayArgs("--set", "llmGateway.autoscaling.kind="+kind, "--set", "llmGateway.autoscaling.prometheusAddress=http://prometheus:9090",
			"--set", "networkPolicy.enabled=true")...), 6)
	}
}
