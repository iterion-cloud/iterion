package kubernetes

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/sandbox"
)

// manifestEnv extracts the workload container's env as a name→value map
// from a rendered pod manifest.
func manifestEnv(t *testing.T, manifest []byte) map[string]string {
	t.Helper()
	var pod struct {
		Spec struct {
			Containers []struct {
				Env []struct {
					Name  string `json:"name"`
					Value string `json:"value"`
				} `json:"env"`
			} `json:"containers"`
		} `json:"spec"`
	}
	if err := json.Unmarshal(manifest, &pod); err != nil {
		t.Fatalf("unmarshal manifest: %v", err)
	}
	if len(pod.Spec.Containers) != 1 {
		t.Fatalf("containers = %d, want 1", len(pod.Spec.Containers))
	}
	env := map[string]string{}
	for _, e := range pod.Spec.Containers[0].Env {
		env[e.Name] = e.Value
	}
	return env
}

// TestBuildPodManifest_GitSafeDirectoryEnv pins the fix for the live
// prod failure (run 019f8a50): the workspace emptyDir mountpoint is
// root-owned (kubelet; fsGroup only sets the group) while every exec
// runs as the non-root workload user, so git ≥2.35.2 flags the repo at
// the workspace root as dubiously owned and `git -C <ws> config` dies
// with "fatal: not in a git directory" (exit 128) — killing sandbox
// start at fixupWorkspaceGit. The pod env must carry safe.directory for
// the workspace via the protected GIT_CONFIG_* command scope, which
// every kubectl exec (fixup, agent git, tool nodes) inherits.
func TestBuildPodManifest_GitSafeDirectoryEnv(t *testing.T) {
	t.Run("default workspace", func(t *testing.T) {
		out, err := BuildPodManifest(PodManifestInput{
			Namespace: "ns", Name: "iterion-run-x", Spec: sandbox.Spec{Image: "img"},
		})
		if err != nil {
			t.Fatalf("BuildPodManifest: %v", err)
		}
		env := manifestEnv(t, out)
		if env["GIT_CONFIG_COUNT"] != "1" || env["GIT_CONFIG_KEY_0"] != "safe.directory" || env["GIT_CONFIG_VALUE_0"] != "/workspace" {
			t.Fatalf("safe.directory env not injected for the default workspace: %v", env)
		}
	})

	t.Run("host-mirror workspace mount (the repo-targeted cloud shape)", func(t *testing.T) {
		out, err := BuildPodManifest(PodManifestInput{
			Namespace: "ns", Name: "iterion-run-x",
			Spec:           sandbox.Spec{Image: "img"},
			WorkspaceMount: "/tmp/iterion/repos/run-1",
		})
		if err != nil {
			t.Fatalf("BuildPodManifest: %v", err)
		}
		env := manifestEnv(t, out)
		if env["GIT_CONFIG_VALUE_0"] != "/tmp/iterion/repos/run-1" {
			t.Fatalf("safe.directory must target the mounted workspace path: %v", env)
		}
	})

	t.Run("pre-existing GIT_CONFIG entries are preserved, ours appended", func(t *testing.T) {
		out, err := BuildPodManifest(PodManifestInput{
			Namespace: "ns", Name: "iterion-run-x",
			Spec: sandbox.Spec{Image: "img", Env: map[string]string{
				"GIT_CONFIG_COUNT":   "1",
				"GIT_CONFIG_KEY_0":   "commit.gpgsign",
				"GIT_CONFIG_VALUE_0": "false",
			}},
		})
		if err != nil {
			t.Fatalf("BuildPodManifest: %v", err)
		}
		env := manifestEnv(t, out)
		if env["GIT_CONFIG_KEY_0"] != "commit.gpgsign" || env["GIT_CONFIG_VALUE_0"] != "false" {
			t.Fatalf("pre-existing git-config env clobbered: %v", env)
		}
		if env["GIT_CONFIG_COUNT"] != "2" || env["GIT_CONFIG_KEY_1"] != "safe.directory" || env["GIT_CONFIG_VALUE_1"] != "/workspace" {
			t.Fatalf("safe.directory not appended after existing entries: %v", env)
		}
	})

	t.Run("malformed GIT_CONFIG_COUNT is a hard error", func(t *testing.T) {
		_, err := BuildPodManifest(PodManifestInput{
			Namespace: "ns", Name: "iterion-run-x",
			Spec: sandbox.Spec{Image: "img", Env: map[string]string{"GIT_CONFIG_COUNT": "banana"}},
		})
		if err == nil {
			t.Fatal("expected a hard error on a malformed GIT_CONFIG_COUNT")
		}
	})
}

// TestBuildPodManifest_GitGatewayEnv pins the pod shape of a run's git
// gateway (step 10): the runtime's GIT_CONFIG entries pointing the workload's
// git at the gateway survive into the pod in their order, the workspace's
// safe.directory is appended after them, and the runner pod IP the gateway is
// advertised at joins NO_PROXY so a proxied run's git goes to the gateway
// directly. (That the spec the runtime renders holds no forge token is
// pkg/runtime's TestSandboxGitGateway_TheTrustedContainerReachesTheRepoThroughTheGateway.)
func TestBuildPodManifest_GitGatewayEnv(t *testing.T) {
	const (
		podIP  = "10.42.0.7"
		gw     = "http://10.42.0.7:41234"
		repo   = "https://forge.example.test/org/repo.git"
		bearer = "gateway-bearer-of-the-run-0123456789abcdef0123456789"
	)
	out, err := BuildPodManifest(PodManifestInput{
		Namespace: "ns", Name: "iterion-run-x",
		Spec: sandbox.Spec{Image: "img", Env: map[string]string{
			"GIT_CONFIG_COUNT":   "4",
			"GIT_CONFIG_KEY_0":   "commit.gpgsign",
			"GIT_CONFIG_VALUE_0": "false",
			"GIT_CONFIG_KEY_1":   "url." + gw + "/r/0.git.insteadOf",
			"GIT_CONFIG_VALUE_1": repo,
			"GIT_CONFIG_KEY_2":   "url." + gw + "/r/0.git.insteadOf",
			"GIT_CONFIG_VALUE_2": "https://forge.example.test/org/repo",
			"GIT_CONFIG_KEY_3":   "http." + gw + "/.extraHeader",
			"GIT_CONFIG_VALUE_3": "Authorization: Bearer " + bearer,
		}},
		ProxyEndpoint:    "http://" + podIP + ":40000",
		HostGatewayAlias: true,
		RunnerPodIP:      podIP,
	})
	if err != nil {
		t.Fatalf("BuildPodManifest: %v", err)
	}
	env := manifestEnv(t, out)
	want := map[string]string{
		"GIT_CONFIG_KEY_1":   "url." + gw + "/r/0.git.insteadOf",
		"GIT_CONFIG_VALUE_1": repo,
		"GIT_CONFIG_KEY_3":   "http." + gw + "/.extraHeader",
		"GIT_CONFIG_VALUE_3": "Authorization: Bearer " + bearer,
		"GIT_CONFIG_KEY_4":   "safe.directory",
		"GIT_CONFIG_VALUE_4": "/workspace",
		"GIT_CONFIG_COUNT":   "5",
	}
	for k, v := range want {
		if env[k] != v {
			t.Fatalf("pod env %s = %q, want %q (env: %v)", k, env[k], v, env)
		}
	}
	for _, k := range []string{"NO_PROXY", "no_proxy"} {
		if !strings.Contains(","+env[k]+",", ","+podIP+",") {
			t.Fatalf("pod env %s = %q does not exempt the runner pod IP %s the git gateway is advertised at", k, env[k], podIP)
		}
	}
}
