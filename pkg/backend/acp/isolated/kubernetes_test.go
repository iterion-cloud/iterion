package isolated

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"text/template"
	"time"
)

// Exercise the same projection kubectl evaluates, including absent fields.
func project(t *testing.T, fields string, items ...object) string {
	t.Helper()
	tmpl, err := template.New("fields").Parse(fields)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := tmpl.Execute(&out, object{"items": items}); err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(out.String())
}

func testPlacement() Kubernetes {
	return Kubernetes{Image: "localhost:5000/iterion/acp@sha256:" + strings.Repeat("a", 64), Namespace: "acp-workers", Lifetime: 123 * time.Second}
}

func TestKubernetesPlacement(t *testing.T) {
	if err := testPlacement().validate("runner"); err != nil {
		t.Fatal(err)
	}
	for label, change := range map[string]func(*Kubernetes){
		"own":          func(k *Kubernetes) { k.Namespace = "runner" },
		"default":      func(k *Kubernetes) { k.Namespace = "default" },
		"system":       func(k *Kubernetes) { k.Namespace = "kube-system" },
		"empty":        func(k *Kubernetes) { k.Namespace = "" },
		"tag":          func(k *Kubernetes) { k.Image = "example.com/test:latest" },
		"missing repo": func(k *Kubernetes) { k.Image = "sha256:" + strings.Repeat("0", 64) },
		"deadline":     func(k *Kubernetes) { k.Lifetime = 0 },
		"fractional":   func(k *Kubernetes) { k.Lifetime += time.Millisecond },
		"control":      func(k *Kubernetes) { k.ControlTimeout = -1 },
		"request":      func(k *Kubernetes) { k.MaxRequestBytes = -1 },
	} {
		t.Run(label, func(t *testing.T) {
			k := testPlacement()
			change(&k)
			if k.validate("runner") == nil {
				t.Fatal("invalid configuration accepted")
			}
		})
	}
}

func TestKubernetesPolicy(t *testing.T) {
	policy := func(types ...string) object {
		return object{"metadata": object{}, "spec": object{"policyTypes": types, "podSelector": object{}}}
	}
	good := policy("Ingress", "Egress")
	allowed := func(items ...object) bool { return validPolicy(project(t, policyFields, items...)) }
	if !allowed(good) || !allowed(policy("Egress", "Ingress")) || allowed() || allowed(good, good) || allowed(policy("Ingress")) || allowed(policy("Egress")) {
		t.Fatal("wrong policy set admitted")
	}
	for _, key := range []string{"ingress", "egress", "podSelector", "deletionTimestamp"} {
		p := policy("Ingress", "Egress")
		switch key {
		case "deletionTimestamp":
			p["metadata"].(object)[key] = "now"
		case "podSelector":
			p["spec"].(object)[key] = object{"matchLabels": object{"role": "test"}}
		default:
			p["spec"].(object)[key] = []object{{}}
		}
		if allowed(p) {
			t.Errorf("accepted policy with %s", key)
		}
	}
}

func TestKubernetesAdmittedPod(t *testing.T) {
	const name, uid = "iterion-acp-abcde", "12345678-0000-0000-0000-123456789abc"
	k := testPlacement()
	data, err := k.job()
	if err != nil {
		t.Fatal(err)
	}
	sample := func() object {
		var job object
		if err := json.Unmarshal(data, &job); err != nil {
			t.Fatal(err)
		}
		spec := job["spec"].(object)
		if spec["activeDeadlineSeconds"] != float64(123) || spec["ttlSecondsAfterFinished"] != float64(0) || spec["backoffLimit"] != float64(0) {
			t.Fatal("unexpected Job lifetime or retry")
		}
		p := spec["template"].(object)
		p["metadata"] = object{"name": name + "-pod", "ownerReferences": []object{{"uid": uid, "name": name, "controller": true, "kind": "Job"}}}
		p["status"] = object{"phase": "Running", "containerStatuses": []object{{"ready": true, "restartCount": 0}}}
		return p
	}
	ready := func(pods ...object) (string, error) { return k.readyPod(project(t, podFields, pods...), name, uid) }
	if got, err := ready(sample()); err != nil || got != name+"-pod" {
		t.Fatalf("expected admitted guest, got %q %v", got, err)
	}
	if got, err := ready(); err != nil || got != "" {
		t.Fatal("waiting for pod")
	}
	if _, err := ready(sample(), sample()); err == nil {
		t.Fatal("duplicate pods")
	}
	pending := sample()
	pending["status"] = object{"phase": "Pending"}
	if got, err := ready(pending); err != nil || got != "" {
		t.Fatal("pending")
	}
	pending["status"] = object{"phase": "Running", "containerStatuses": []object{{"ready": false, "restartCount": 0}}}
	if got, err := ready(pending); err != nil || got != "" {
		t.Fatal("not yet ready")
	}

	for label, change := range map[string]func(pod, spec, guest object){
		"owner":       func(p, _, _ object) { p["metadata"].(object)["ownerReferences"].([]object)[0]["uid"] = "other" },
		"deleted":     func(p, _, _ object) { p["metadata"].(object)["deletionTimestamp"] = "now" },
		"restarted":   func(p, _, _ object) { p["status"].(object)["containerStatuses"].([]object)[0]["restartCount"] = 1 },
		"expired":     func(p, _, _ object) { p["status"].(object)["phase"] = "Failed" },
		"deadline":    func(_, s, _ object) { delete(s, "activeDeadlineSeconds") },
		"sidecar":     func(_, s, g object) { s["containers"] = []object{g, g} },
		"host":        func(_, s, _ object) { s["hostNetwork"] = true },
		"services":    func(_, s, _ object) { delete(s, "enableServiceLinks") },
		"token":       func(_, s, _ object) { s["automountServiceAccountToken"] = true },
		"volume":      func(_, s, _ object) { s["volumes"] = []object{{"name": "scratch", "emptyDir": object{}}} },
		"image":       func(_, _, g object) { g["image"] = "other" },
		"environment": func(_, _, g object) { g["envFrom"] = []object{{}} },
		"mount":       func(_, _, g object) { g["volumeMounts"].([]any)[0].(object)["mountPath"] = "/var" },
		"command":     func(_, _, g object) { g["command"] = []string{"/bin/sleep", "0"} },
		"privileged":  func(_, _, g object) { g["securityContext"].(object)["privileged"] = true },
		"identity":    func(_, _, g object) { g["securityContext"].(object)["runAsUser"] = 0 },
	} {
		t.Run(label, func(t *testing.T) {
			p := sample()
			s := p["spec"].(object)
			g := s["containers"].([]any)[0].(object)
			change(p, s, g)
			if _, err := ready(p); err == nil {
				t.Fatal("unexpected guest accepted")
			}
		})
	}
}
