package ciguard

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"gopkg.in/yaml.v3"
)

// TestRegenerateReleasePins rewrites testdata/release_pins from the
// workflows as they are: version.yml without its prepare job, release.yml's
// ref job, and the Sigstore qualification's two workflows whole, comments
// stripped. It runs only under `task
// ci:release-pins`, after a reviewed change of the trusted jobs — a
// Renovate bump of an action they pin included: the pin test is red until
// the pins are regenerated in the same change.
func TestRegenerateReleasePins(t *testing.T) {
	if os.Getenv("ITERION_REGEN_RELEASE_PINS") != "1" {
		t.Skip("regenerates testdata/release_pins: run it with `task ci:release-pins`")
	}
	strip := func(n *yaml.Node) {
		var walk func(*yaml.Node)
		walk = func(n *yaml.Node) {
			n.HeadComment, n.LineComment, n.FootComment = "", "", ""
			for _, c := range n.Content {
				walk(c)
			}
		}
		walk(n)
	}
	encode := func(n *yaml.Node, path string) {
		var buf bytes.Buffer
		enc := yaml.NewEncoder(&buf)
		enc.SetIndent(4)
		if err := enc.Encode(n); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	value := func(m *yaml.Node, key string) *yaml.Node {
		for i := 0; i+1 < len(m.Content); i += 2 {
			if m.Content[i].Value == key {
				return m.Content[i+1]
			}
		}
		t.Fatalf("no key %q", key)
		return nil
	}
	var doc yaml.Node
	if err := yamlSingle(mustRead(t, releaseWorkflowPath), &doc); err != nil {
		t.Fatal(err)
	}
	strip(&doc)
	jobs := value(doc.Content[0], "jobs")
	var kept []*yaml.Node
	for i := 0; i+1 < len(jobs.Content); i += 2 {
		if jobs.Content[i].Value != prepareJob {
			kept = append(kept, jobs.Content[i], jobs.Content[i+1])
		}
	}
	jobs.Content = kept
	encode(&doc, filepath.Join(releasePinsDir, "version.yml"))
	var tagRelease yaml.Node
	if err := yamlSingle(mustRead(t, tagReleaseWorkflowPath), &tagRelease); err != nil {
		t.Fatal(err)
	}
	strip(&tagRelease)
	encode(value(value(tagRelease.Content[0], "jobs"), "ref"), filepath.Join(releasePinsDir, "ref-job.yml"))
	for _, name := range []string{sigstoreQualification, sigstoreVerifyWorkflow} {
		var wf yaml.Node
		if err := yamlSingle(mustRead(t, filepath.Join(workflowDir, name)), &wf); err != nil {
			t.Fatal(err)
		}
		strip(&wf)
		encode(&wf, filepath.Join(releasePinsDir, name))
	}
}
