package ciguard

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// sarifUploadAction publishes a SARIF file to code scanning, which a private
// repository on GitHub's Free plan does not have: the upload fails, and on a
// pull request a red check then means nothing.
const sarifUploadAction = "github/codeql-action/upload-sarif@"

// sarifPublicOnly is the condition an upload step names: the job's own
// reading of the repository's visibility, said false.
const sarifPublicOnly = "steps.visibility.outputs.private == 'false'"

// TestEverySARIFUploadWaitsForAPublicRepository: each SARIF upload of every
// workflow runs only once the repository is public, as its job's
// `visibility` step reads it from the API, and that job keeps the SARIF
// another way while it is private (a run artifact): a scan whose upload is
// skipped must not lose its findings.
//
// Mutations seen red: govulncheck's upload without its `if:`; its
// visibility step dropped; its artifact step dropped.
func TestEverySARIFUploadWaitsForAPublicRepository(t *testing.T) {
	entries, err := os.ReadDir(workflowDir)
	if err != nil {
		t.Fatal(err)
	}
	type step struct {
		ID   string `yaml:"id"`
		Name string `yaml:"name"`
		If   string `yaml:"if"`
		Uses string `yaml:"uses"`
		Run  string `yaml:"run"`
	}
	uploads := 0
	for _, e := range entries {
		if e.IsDir() || (!strings.HasSuffix(e.Name(), ".yml") && !strings.HasSuffix(e.Name(), ".yaml")) {
			continue
		}
		var wf struct {
			Jobs map[string]struct {
				Steps []step `yaml:"steps"`
			} `yaml:"jobs"`
		}
		if err := yaml.Unmarshal(mustRead(t, filepath.Join(workflowDir, e.Name())), &wf); err != nil {
			t.Fatalf("parse %s: %v", e.Name(), err)
		}
		for jobName, job := range wf.Jobs {
			var visibility, kept bool
			var jobUploads []step
			for _, s := range job.Steps {
				switch {
				case s.ID == "visibility" && strings.Contains(s.Run, `--jq .private`):
					visibility = true
				case strings.HasPrefix(s.Uses, sarifUploadAction):
					jobUploads = append(jobUploads, s)
				case strings.HasPrefix(s.Uses, "actions/upload-artifact@") && strings.Contains(s.If, "steps.visibility.outputs.private == 'true'"):
					kept = true
				}
			}
			for _, s := range jobUploads {
				uploads++
				where := e.Name() + " job " + jobName + " step " + `"` + s.Name + `"`
				if !strings.Contains(s.If, sarifPublicOnly) {
					t.Errorf("%s uploads SARIF with `if: %s`: it must name %s", where, s.If, sarifPublicOnly)
				}
				if !visibility {
					t.Errorf("%s: its job has no `visibility` step reading the repository's `.private` from the API", where)
				}
				if !kept {
					t.Errorf("%s: its job keeps no SARIF artifact while the repository is private", where)
				}
			}
		}
	}
	if uploads == 0 {
		t.Fatal("no workflow uploads SARIF: the guard reads the wrong files")
	}
}
