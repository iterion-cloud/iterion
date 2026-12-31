package runtime

import (
	"context"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/sandbox"
	"github.com/iterion-cloud/iterion/pkg/sandbox/noop"
)

// The child devbox decorator only puts a directory first on PATH: whether its
// commands run on the engine's own host is still the inner run's answer.
func TestChildPathRunKeepsTheInnerRunsHost(t *testing.T) {
	d, err := noop.New()
	if err != nil {
		t.Fatal(err)
	}
	p, err := d.Prepare(context.Background(), sandbox.Spec{})
	if err != nil {
		t.Fatal(err)
	}
	inner, err := d.Start(context.Background(), p, sandbox.RunInfo{})
	if err != nil {
		t.Fatal(err)
	}
	var run sandbox.Run = &childPathRun{Run: inner, bin: "/opt/bin"}
	hr, ok := run.(sandbox.HostRun)
	if !ok || !hr.HostExecutesCommands() {
		t.Fatal("a child devbox over a host run hides that its commands run on the host")
	}
	var container sandbox.Run = &childPathRun{Run: containerRun{}, bin: "/opt/bin"}
	if hr, ok := container.(sandbox.HostRun); ok && hr.HostExecutesCommands() {
		t.Fatal("a child devbox over a container run claims its commands run on the host")
	}
}

// containerRun is a sandbox.Run that is not a HostRun.
type containerRun struct{ sandbox.Run }

// A child and its own children still run inside the parent's egress policy,
// whichever combination of file refreshers the driver provides.
type childProxyParent struct {
	sandbox.Run
	endpoint string
}

func (r *childProxyParent) ProxyEndpoint() string         { return r.endpoint }
func (r *childProxyParent) HostExecutesCommands() bool    { return true }
func (r *childProxyParent) OwnsCommandCancellation() bool { return true }

func TestChildPathRunPreservesProxyAndCapabilities(t *testing.T) {
	parent := &childProxyParent{endpoint: "http://proxy.test:18080"}
	files := &resourceCopyRun{}
	for _, tc := range []struct {
		name string
		run  sandbox.Run
	}{
		{"plain", parent},
		{"workspace", struct {
			*childProxyParent
			sandbox.WorkspaceFileRefresher
		}{parent, files}},
		{"secret", struct {
			*childProxyParent
			sandbox.SecretFileRefresher
		}{parent, files}},
		{"both", struct {
			*childProxyParent
			sandbox.WorkspaceFileRefresher
			sandbox.SecretFileRefresher
		}{parent, files, files}},
		{"empty-endpoint", &childProxyParent{}},
		{"direct", containerRun{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var endpoint string
			if proxy, ok := tc.run.(sandbox.ProxiedRun); ok {
				endpoint = proxy.ProxyEndpoint()
			}
			_, workspace := tc.run.(sandbox.WorkspaceFileRefresher)
			_, secret := tc.run.(sandbox.SecretFileRefresher)
			host, hasHost := tc.run.(sandbox.HostRun)
			run := tc.run
			for _, bin := range []string{"/child/bin", "/grandchild/bin"} {
				run = withChildSandboxPath(run, bin)
				if proxy, ok := run.(sandbox.ProxiedRun); !ok || proxy.ProxyEndpoint() != endpoint {
					t.Fatalf("%s changed the parent's proxy", bin)
				}
				if _, ok := run.(sandbox.WorkspaceFileRefresher); ok != workspace {
					t.Fatalf("%s changed workspace refresh support", bin)
				}
				if _, ok := run.(sandbox.SecretFileRefresher); ok != secret {
					t.Fatalf("%s changed secret refresh support", bin)
				}
				if h, ok := run.(sandbox.HostRun); !ok || h.HostExecutesCommands() != (hasHost && host.HostExecutesCommands()) {
					t.Fatalf("%s changed command placement", bin)
				}
				if sandbox.OwnsCommandCancellation(run) != sandbox.OwnsCommandCancellation(tc.run) {
					t.Fatalf("%s changed command cancellation", bin)
				}
			}
		})
	}
}
