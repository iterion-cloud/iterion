package kubernetes

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/sandbox"
)

// The runner's Role holds create, patch and delete on secrets — never get
// or list (#4315): RBAC cannot scope a read by label, so a read verb would
// read every Secret of the namespace. These tests pin what the driver does
// to live inside that Role: the pod first, its UID read back, the Secrets
// written by server-side apply owned by that pod, and a reaper that lists
// no Secret.

// appliedCall is one `kubectl apply` the capture shim saw: its argv and the
// manifest piped to it.
type appliedCall struct {
	argv     string
	manifest map[string]any
}

// appliedCalls pairs the capture shim's argv log with its manifest log,
// in invocation order.
func appliedCalls(t *testing.T, capture string) []appliedCall {
	t.Helper()
	argvRaw, err := os.ReadFile(capture + ".apply")
	if err != nil {
		t.Fatalf("no kubectl apply was issued: %v", err)
	}
	argvs := strings.Split(strings.TrimRight(string(argvRaw), "\n"), "\n")
	raw, err := os.ReadFile(capture)
	if err != nil {
		t.Fatalf("no manifest was applied: %v", err)
	}
	var docs []map[string]any
	for _, doc := range strings.Split(string(raw), "\n---\n") {
		doc = strings.TrimSpace(doc)
		if doc == "" {
			continue
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(doc), &obj); err != nil {
			t.Fatalf("applied manifest is not JSON: %v", err)
		}
		docs = append(docs, obj)
	}
	if len(docs) != len(argvs) {
		t.Fatalf("%d apply invocations but %d manifests", len(argvs), len(docs))
	}
	calls := make([]appliedCall, len(docs))
	for i := range docs {
		calls[i] = appliedCall{argv: argvs[i], manifest: docs[i]}
	}
	return calls
}

func manifestName(m map[string]any) string {
	meta, _ := m["metadata"].(map[string]any)
	name, _ := meta["name"].(string)
	return name
}

// wantSandboxPodOwner asserts a Secret manifest is owned by the sandbox pod
// podUID and nothing else.
func wantSandboxPodOwner(t *testing.T, secret map[string]any, podName, podUID string) {
	t.Helper()
	meta, _ := secret["metadata"].(map[string]any)
	got := meta["ownerReferences"]
	want := []any{map[string]any{"apiVersion": "v1", "kind": "Pod", "name": podName, "uid": podUID}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Secret %s ownerReferences = %v, want exactly the sandbox pod %v", manifestName(secret), got, want)
	}
}

// wantServerSideApply asserts an apply argv is the server-side apply the
// Secrets need — one PATCH, no GET — under the field manager of the sandbox
// attempt podUID. The manager is spelled out, not derived from the code
// under test: a manager shared by every attempt would let a stale write
// replace the live attempt's ownerReference (#4315).
func wantServerSideApply(t *testing.T, argv, podUID string) {
	t.Helper()
	fields := strings.Fields(argv)
	managers := 0
	for _, f := range fields {
		if strings.HasPrefix(f, "--field-manager") {
			managers++
		}
	}
	if managers != 1 {
		t.Fatalf("Secret apply argv %q names %d field managers, want exactly one", argv, managers)
	}
	for _, flag := range []string{"apply", "--server-side", "--force-conflicts", "--field-manager=iterion-sandbox-" + podUID} {
		found := false
		for _, f := range fields {
			if f == flag {
				found = true
			}
		}
		if !found {
			t.Fatalf("Secret apply argv %q lacks %s — a Secret is written by one server-side apply (a client-side apply GETs it first, which the runner's Role does not grant), under its own sandbox attempt's field manager", argv, flag)
		}
	}
}

func TestStartWritesItsSecretsAfterThePodOwnedByIt(t *testing.T) {
	capture := kubectlCaptureShim(t)
	sched, err := schedulingFromEnv(envOf(nil))
	if err != nil {
		t.Fatal(err)
	}
	// The runner-pod owner is wired: the pod keeps it, the Secrets must not.
	t.Setenv(RunnerPodNameEnvVar, "iterion-runner-0")
	t.Setenv(RunnerPodUIDEnvVar, "runner-uid")
	d := &Driver{namespace: "ns", kubectl: "kubectl", logger: iterlog.New(iterlog.LevelInfo, io.Discard), sched: sched}
	prepared := &Prepared{spec: sandbox.Spec{
		Image:       "img",
		User:        "1000:1000",
		SecretFiles: []sandbox.SecretFileMount{{Name: "forge_token", MountPath: "/run/iterion/secrets/forge_token", Value: []byte("token-v1")}},
	}, workspace: "/workspace"}
	run, err := d.Start(context.Background(), prepared, sandbox.RunInfo{RunID: "01a0-run", ProxyCACert: testCAPEM(t)})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	podName := podNameFor("01a0-run")

	calls := appliedCalls(t, capture)
	podAt := -1
	secrets := map[string]appliedCall{}
	for i, c := range calls {
		switch c.manifest["kind"] {
		case "Pod":
			if podAt >= 0 {
				t.Fatalf("the pod was applied twice")
			}
			podAt = i
			if strings.Contains(c.argv, "--server-side") {
				t.Fatalf("the pod apply %q must keep its client-side path", c.argv)
			}
			if !strings.Contains(c.argv, "jsonpath={.metadata.uid}") {
				t.Fatalf("the pod apply %q must read back the pod's UID", c.argv)
			}
		case "Secret":
			if podAt < 0 {
				t.Fatalf("Secret %s applied before the pod — its owner does not exist yet", manifestName(c.manifest))
			}
			wantServerSideApply(t, c.argv, shimPodUID)
			wantSandboxPodOwner(t, c.manifest, podName, shimPodUID)
			secrets[manifestName(c.manifest)] = c
		}
	}
	if podAt < 0 {
		t.Fatal("Start applied no pod")
	}
	for _, name := range []string{podName + "-secret-files", podName + "-ca"} {
		if _, ok := secrets[name]; !ok {
			t.Fatalf("Start did not write Secret %s; wrote %v", name, secrets)
		}
	}

	// A prior attempt's Secrets (a resume reuses the pod name) are owned by
	// the stale pod: Start deletes them before creating the new pod, so the
	// garbage collector cannot delete them after this attempt re-owns them.
	callsRaw, err := os.ReadFile(capture + ".calls")
	if err != nil {
		t.Fatal(err)
	}
	podApply := -1
	staleDeleted := map[string]int{}
	for i, line := range strings.Split(string(callsRaw), "\n") {
		if strings.Contains(line, " apply ") && strings.Contains(line, "jsonpath={.metadata.uid}") && podApply < 0 {
			podApply = i
		}
		for _, name := range []string{podName + "-secret-files", podName + "-ca"} {
			if strings.Contains(line, "delete secret "+name+" ") {
				if _, seen := staleDeleted[name]; !seen {
					staleDeleted[name] = i
				}
			}
		}
	}
	for _, name := range []string{podName + "-secret-files", podName + "-ca"} {
		at, ok := staleDeleted[name]
		if !ok || at > podApply {
			t.Fatalf("Secret %s must be deleted before the pod is applied (resume), calls:\n%s", name, callsRaw)
		}
	}

	// The mid-run refresh writes the same way, with the same owner.
	if err := os.Remove(capture); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(capture + ".apply"); err != nil {
		t.Fatal(err)
	}
	if err := run.(*Run).RefreshSecretFile(context.Background(), "forge_token", []byte("token-v2")); err != nil {
		t.Fatalf("RefreshSecretFile: %v", err)
	}
	refresh := appliedCalls(t, capture)
	if len(refresh) != 1 || refresh[0].manifest["kind"] != "Secret" {
		t.Fatalf("the refresh must apply exactly the file-secrets Secret, got %d applies", len(refresh))
	}
	wantServerSideApply(t, refresh[0].argv, shimPodUID)
	wantSandboxPodOwner(t, refresh[0].manifest, podName, shimPodUID)
}

// A resume reuses the pod name but gets a new pod UID: the new attempt
// writes its Secrets, and refreshes them, under ITS OWN field manager, so
// a write the previous attempt's handle still makes cannot drop the new
// attempt's ownerReference (server-side apply removes only the list
// entries the writing manager owns).
func TestResumedAttemptWritesItsSecretsUnderItsOwnFieldManager(t *testing.T) {
	capture := kubectlCaptureShim(t)
	sched, err := schedulingFromEnv(envOf(nil))
	if err != nil {
		t.Fatal(err)
	}
	d := &Driver{namespace: "ns", kubectl: "kubectl", logger: iterlog.New(iterlog.LevelInfo, io.Discard), sched: sched}
	prepared := &Prepared{spec: sandbox.Spec{
		Image:       "img",
		User:        "1000:1000",
		SecretFiles: []sandbox.SecretFileMount{{Name: "forge_token", MountPath: "/run/iterion/secrets/forge_token", Value: []byte("token-v1")}},
	}, workspace: "/workspace"}
	info := sandbox.RunInfo{RunID: "01a0-run", ProxyCACert: testCAPEM(t)}
	podName := podNameFor("01a0-run")
	resetCapture := func() {
		t.Helper()
		for _, f := range []string{capture, capture + ".apply"} {
			if err := os.Remove(f); err != nil {
				t.Fatal(err)
			}
		}
	}

	const firstUID, resumedUID = "aaaa0001-first-attempt", "bbbb0002-resumed-attempt"
	t.Setenv("ITERION_TEST_APPLY_POD_UID", firstUID)
	first, err := d.Start(context.Background(), prepared, info)
	if err != nil {
		t.Fatalf("Start (first attempt): %v", err)
	}
	for _, c := range appliedCalls(t, capture) {
		if c.manifest["kind"] == "Secret" {
			wantServerSideApply(t, c.argv, firstUID)
		}
	}
	resetCapture()

	t.Setenv("ITERION_TEST_APPLY_POD_UID", resumedUID)
	resumed, err := d.Start(context.Background(), prepared, info)
	if err != nil {
		t.Fatalf("Start (resumed attempt): %v", err)
	}
	secrets := 0
	for _, c := range appliedCalls(t, capture) {
		if c.manifest["kind"] == "Secret" {
			secrets++
			wantServerSideApply(t, c.argv, resumedUID)
			wantSandboxPodOwner(t, c.manifest, podName, resumedUID)
		}
	}
	if secrets != 2 {
		t.Fatalf("the resumed Start wrote %d Secrets, want the file-secrets and the CA Secret", secrets)
	}
	resetCapture()

	// The resumed pod is the live one: its handle refreshes under its own
	// manager, the first attempt's handle is refused before any write.
	t.Setenv("ITERION_TEST_LIVE_POD_UID", resumedUID)
	if err := resumed.(*Run).RefreshSecretFile(context.Background(), "forge_token", []byte("token-v2")); err != nil {
		t.Fatalf("RefreshSecretFile (resumed attempt): %v", err)
	}
	refresh := appliedCalls(t, capture)
	if len(refresh) != 1 {
		t.Fatalf("the refresh must apply exactly the file-secrets Secret, got %d applies", len(refresh))
	}
	wantServerSideApply(t, refresh[0].argv, resumedUID)
	wantSandboxPodOwner(t, refresh[0].manifest, podName, resumedUID)
	resetCapture()

	if err := first.(*Run).RefreshSecretFile(context.Background(), "forge_token", []byte("token-v3")); err == nil {
		t.Fatal("the first attempt's handle refreshed the resumed attempt's Secret")
	}
	if _, err := os.Stat(capture + ".apply"); !os.IsNotExist(err) {
		t.Fatalf("the first attempt's handle applied a Secret (stat: %v)", err)
	}
}

// A Secret write names its attempt's field manager, so one with no pod UID
// is refused before kubectl runs rather than written under a bare prefix.
func TestApplySecretRefusesWithoutAPodUID(t *testing.T) {
	capture := kubectlCaptureShim(t)
	err := Kubectl("kubectl").applySecret(context.Background(), iterlog.Nop(), "ns", "refresh file-secret", "", []byte(`{"kind":"Secret"}`))
	if err == nil || !strings.Contains(err.Error(), "no sandbox pod UID") {
		t.Fatalf("a Secret apply with no pod UID must be refused, got %v", err)
	}
	if _, statErr := os.Stat(capture + ".apply"); !os.IsNotExist(statErr) {
		t.Fatalf("a Secret apply with no pod UID reached kubectl (stat: %v)", statErr)
	}
}

// A pod apply that reads back no UID leaves nothing to own the Secrets:
// Start refuses before writing any, and removes the pod it may have made.
func TestStartRefusesAPodWithoutAUID(t *testing.T) {
	isolateExecEnvironment(t)
	dir := t.TempDir()
	log := filepath.Join(dir, "argv.log")
	script := "#!/bin/sh\n" +
		"echo \"$*\" >> \"$ITERION_TEST_KUBECTL_ARGV\"\n" +
		"case \"$*\" in\n" +
		"  *\" apply \"*) cat > /dev/null; exit 0 ;;\n" +
		"esac\n" +
		"exit 0\n"
	if err := os.WriteFile(filepath.Join(dir, "kubectl"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("ITERION_TEST_KUBECTL_ARGV", log)
	sched, _ := schedulingFromEnv(envOf(nil))
	d := &Driver{namespace: "ns", kubectl: "kubectl", logger: iterlog.New(iterlog.LevelInfo, io.Discard), sched: sched}
	prepared := &Prepared{spec: sandbox.Spec{
		Image:       "img",
		User:        "1000:1000",
		SecretFiles: []sandbox.SecretFileMount{{Name: "forge_token", MountPath: "/run/iterion/secrets/forge_token", Value: []byte("token-v1")}},
	}, workspace: "/workspace"}
	_, err := d.Start(context.Background(), prepared, sandbox.RunInfo{RunID: "01a0-run"})
	if err == nil || !strings.Contains(err.Error(), "no metadata.uid") {
		t.Fatalf("Start must refuse a pod apply with no UID, got %v", err)
	}
	raw, readErr := os.ReadFile(log)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if strings.Contains(string(raw), "--server-side") {
		t.Fatalf("no Secret may be written without an owner UID, argv:\n%s", raw)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if last := lines[len(lines)-1]; !strings.Contains(last, "delete pod "+podNameFor("01a0-run")) {
		t.Fatalf("the pod the failed apply may have created must be deleted last, argv:\n%s", raw)
	}
}

// renderRefreshedSecret refuses a run with no pod UID rather than writing
// a Secret with no owner, which would outlive its pod.
func TestRenderRefreshedSecretRefusesWithoutAPodUID(t *testing.T) {
	r := &Run{
		namespace:             "ns",
		podName:               "iterion-run-x",
		secretFilesSecretName: "iterion-run-x-secret-files",
		info:                  sandbox.RunInfo{RunID: "x"},
		secretFiles:           []sandbox.SecretFileMount{{Name: "forge_token", MountPath: "/run/iterion/secrets/forge_token", Value: []byte("token-v1")}},
	}
	if _, err := r.renderRefreshedSecret("forge_token", []byte("token-v2")); err == nil || !strings.Contains(err.Error(), "no sandbox pod UID") {
		t.Fatalf("a refresh with no pod UID must be refused, got %v", err)
	}
}

// The reaper lists pods and NetworkPolicies only — a Secret list is
// Forbidden by the Role — and deletes a reaped pod's Secrets by the names
// Start derives from it.
func TestReapOrphanResourcesDeletesAReapedPodsSecretsByName(t *testing.T) {
	isolateExecEnvironment(t)
	dir := t.TempDir()
	log := filepath.Join(dir, "argv.log")
	script := "#!/bin/sh\n" +
		"echo \"$*\" >> \"$ITERION_TEST_KUBECTL_ARGV\"\n" +
		"case \"$*\" in\n" +
		"  *\" get pod \"*) printf '%s' '{\"items\":[{\"metadata\":{\"name\":\"iterion-run-dead\",\"labels\":{\"iterion.io/run-id\":\"dead\"}}},{\"metadata\":{\"name\":\"iterion-run-live\",\"labels\":{\"iterion.io/run-id\":\"live\"}}}]}'; exit 0 ;;\n" +
		"  *\" get networkpolicy \"*) printf '%s' '{\"items\":[]}'; exit 0 ;;\n" +
		"  *\" get secret\"*) echo 'Error from server (Forbidden): secrets is forbidden: cannot list resource \"secrets\"' >&2; exit 1 ;;\n" +
		"esac\n" +
		"exit 0\n"
	kubectl := Kubectl(filepath.Join(dir, "kubectl"))
	if err := os.WriteFile(string(kubectl), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ITERION_TEST_KUBECTL_ARGV", log)
	reaped, err := kubectl.ReapOrphanResources(context.Background(), "ns", func(runID string) bool { return runID == "dead" })
	if err != nil {
		t.Fatalf("ReapOrphanResources: %v", err)
	}
	if len(reaped) != 1 || reaped[0].Kind != "pod" || reaped[0].Name != "iterion-run-dead" {
		t.Fatalf("reaped = %+v, want the dead run's pod only", reaped)
	}
	raw, readErr := os.ReadFile(log)
	if readErr != nil {
		t.Fatal(readErr)
	}
	argv := string(raw)
	if strings.Contains(argv, "get secret") {
		t.Fatalf("the reaper listed Secrets, which the runner's Role does not grant:\n%s", argv)
	}
	for _, want := range []string{"delete secret iterion-run-dead-secret-files", "delete secret iterion-run-dead-ca"} {
		if !strings.Contains(argv, want) {
			t.Fatalf("the reaped pod's Secret was not deleted by name (%q):\n%s", want, argv)
		}
	}
	if strings.Contains(argv, "iterion-run-live-") {
		t.Fatalf("a live run's Secret was touched:\n%s", argv)
	}
}

// A refresh re-owns the file-secrets Secret to its handle's pod. A handle
// whose pod is gone, replaced by a resume (same name, another UID), or
// cleaned up must write nothing: its Secret would point at a dead owner
// and the garbage collector would delete the live attempt's Secret.
func TestRefreshSecretFileRefusesAStaleHandle(t *testing.T) {
	newRun := func() *Run {
		return &Run{
			driver:                &Driver{namespace: "ns", kubectl: "kubectl", logger: iterlog.Nop()},
			namespace:             "ns",
			podName:               "iterion-run-01a0-run",
			podUID:                shimPodUID,
			secretFilesSecretName: "iterion-run-01a0-run-secret-files",
			info:                  sandbox.RunInfo{RunID: "01a0-run"},
			secretFiles:           []sandbox.SecretFileMount{{Name: "forge_token", MountPath: "/run/iterion/secrets/forge_token", Value: []byte("token-v1")}},
		}
	}
	applied := func(t *testing.T, capture string) bool {
		t.Helper()
		_, err := os.Stat(capture + ".apply")
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		return err == nil
	}

	for _, tc := range []struct {
		name    string
		liveUID string
		want    string
	}{
		{"replaced by a resume", "1a2b3c4d-new-attempt", `is "1a2b3c4d-new-attempt"`},
		{"pod gone", "", `is ""`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			capture := kubectlCaptureShim(t)
			t.Setenv("ITERION_TEST_LIVE_POD_UID", tc.liveUID)
			err := newRun().RefreshSecretFile(context.Background(), "forge_token", []byte("token-v2"))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("a refresh from a stale handle must be refused naming the live pod (%s), got %v", tc.want, err)
			}
			if applied(t, capture) {
				t.Fatal("a stale handle applied the Secret")
			}
		})
	}

	t.Run("live pod unreadable", func(t *testing.T) {
		capture := kubectlCaptureShim(t)
		t.Setenv("ITERION_TEST_LIVE_POD_ERR", "Unable to connect to the server: dial tcp: i/o timeout")
		err := newRun().RefreshSecretFile(context.Background(), "forge_token", []byte("token-v2"))
		if err == nil || !strings.Contains(err.Error(), "read the pod's UID") || !strings.Contains(err.Error(), "i/o timeout") {
			t.Fatalf("a refresh whose live-pod read fails must be refused with that failure, got %v", err)
		}
		if applied(t, capture) {
			t.Fatal("a refresh applied the Secret without knowing the live pod")
		}
	})

	t.Run("after Cleanup", func(t *testing.T) {
		capture := kubectlCaptureShim(t)
		r := newRun()
		if err := r.Cleanup(context.Background()); err != nil {
			t.Fatal(err)
		}
		err := r.RefreshSecretFile(context.Background(), "forge_token", []byte("token-v2"))
		if err == nil || !strings.Contains(err.Error(), "cleaned up") {
			t.Fatalf("a refresh after Cleanup must be refused, got %v", err)
		}
		if applied(t, capture) {
			t.Fatal("a cleaned-up run applied the Secret")
		}
	})

	t.Run("live pod", func(t *testing.T) {
		capture := kubectlCaptureShim(t)
		if err := newRun().RefreshSecretFile(context.Background(), "forge_token", []byte("token-v2")); err != nil {
			t.Fatalf("a refresh from the live pod's handle: %v", err)
		}
		if !applied(t, capture) {
			t.Fatal("the live handle's refresh applied nothing")
		}
	})
}
