//go:build clilive

package isolated

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/internal/envtrust"
	"github.com/iterion-cloud/iterion/pkg/backend/acp"
)

// Explicit scratch kind configuration for the offline test only.
// Production always uses the runner service account in cluster.
func TestACPKubernetesWorker(t *testing.T) {
	name := os.Getenv("ITERION_ACP_TEST_KIND")
	config := os.Getenv("ITERION_ACP_TEST_KUBECONFIG")
	image := os.Getenv("ITERION_ACP_TEST_KUBE_IMAGE")
	if name == "" && config == "" && image == "" {
		t.Skip("requires a disposable ACP kind cluster")
	}
	if !strings.HasPrefix(name, "acp-local-") || !namespaceName.MatchString(name) || !filepath.IsAbs(config) || !strings.HasPrefix(image, "localhost/"+name+"@") {
		t.Fatal("need an explicit scratch cluster, kubeconfig path and local image")
	}
	t.Setenv("HOME", t.TempDir())
	bin, err := envtrust.LookPath("kubectl")
	if err != nil || !filepath.IsAbs(bin) {
		t.Fatal("kubectl unavailable")
	}
	k := Kubernetes{Image: image, Namespace: "acp-qualification", ControlTimeout: 30 * time.Second, Lifetime: 2 * time.Minute}
	if err := k.validate("acp-witness"); err != nil {
		t.Fatal(err)
	}
	c := cluster{Kubernetes: k, path: bin, options: []string{"--kubeconfig=" + config, "--context=kind-" + name}}
	provision, err := c.provisioner(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Run("preflight", func(t *testing.T) {
		guest, err := provision(t.Context(), acp.Pair{}, acp.Limits{})
		if err != nil {
			t.Fatal(err)
		}
		guest.Release()
		guest.Release()
	})
	if !t.Failed() {
		testACPWorker(t, provision)
	}
}
