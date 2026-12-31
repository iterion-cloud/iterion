package ciguard

import (
	"encoding/json"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TestTheGatewayImageIsRebuiltWithItsSources: llm-gateway-image.yml builds
// `:edge` on a push that touches the packages the binary is made of, and those
// are the ones the Go toolchain resolves. A package the list misses would leave
// `:edge` at older code with every workflow green.
//
// Mutations seen red: pkg/secure/seal/** taken off the list; pkg/runner/**
// added to it.
func TestTheGatewayImageIsRebuiltWithItsSources(t *testing.T) {
	const module = "github.com/iterion-cloud/iterion/"
	cmd := exec.Command("go", "list", "-mod=vendor", "-deps", "-f", "{{if not .Standard}}{{.ImportPath}}{{end}}", "./cmd/iterion-llm-gateway")
	cmd.Dir = repoRoot
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("go list: %v", err)
	}
	// What is not Go code of this module.
	want := []string{"Dockerfile.llm-gateway", ".github/workflows/llm-gateway-image.yml", ".github/workflows/_build-image.yml", "go.mod", "go.sum", "vendor/**"}
	for _, path := range strings.Fields(string(out)) {
		if own, ok := strings.CutPrefix(path, module); ok {
			if strings.HasPrefix(own, "pkg/llmgateway/") {
				own = "pkg/llmgateway"
			}
			want = append(want, own+"/**")
		}
	}
	slices.Sort(want)
	want = slices.Compact(want)

	var wf struct {
		On struct {
			Push struct {
				Paths []string `yaml:"paths"`
			} `yaml:"push"`
		} `yaml:"on"`
	}
	if err := yamlSingle(mustRead(t, filepath.Join(workflowDir, "llm-gateway-image.yml")), &wf); err != nil {
		t.Fatal(err)
	}
	got := slices.Sorted(slices.Values(wf.On.Push.Paths))
	if !slices.Equal(got, want) {
		g, _ := json.Marshal(got)
		w, _ := json.Marshal(want)
		t.Errorf("llm-gateway-image.yml is started by\n%s\nand the binary is made of\n%s", g, w)
	}
}
