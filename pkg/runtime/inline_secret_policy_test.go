package runtime

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/connection"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/sandbox"
)

// fakeGitHubToken is shaped like a GitHub installation token and is no token
// at all.
var fakeGitHubToken = "ghs_" + strings.Repeat("Zz09", 9)

// armCloudInlineSecretPolicy arms the policy for one test and restores the
// local default after it.
func armCloudInlineSecretPolicy(t *testing.T) {
	t.Helper()
	prev := CloudInlineSecretPolicy()
	SetCloudInlineSecretPolicy(true)
	t.Cleanup(func() { SetCloudInlineSecretPolicy(prev) })
}

// inlineFileSecretWorkflow declares one `as: file` secret whose inline value
// is expr, and the string var tok with the given default ("" for none).
func inlineFileSecretWorkflow(expr, tokDefault string) *ir.Workflow {
	wf := &ir.Workflow{
		Secrets: map[string]*ir.Secret{"forge_token": {As: "file", Value: expr}},
		Vars:    map[string]*ir.Var{"tok": {Name: "tok", Type: ir.VarString}},
	}
	if tokDefault != "" {
		wf.Vars["tok"].HasDefault = true
		wf.Vars["tok"].Default = tokDefault
	}
	return wf
}

func assertInlineSecretRefused(t *testing.T, err error, sentinel error, mentions ...string) {
	t.Helper()
	if !errors.Is(err, sentinel) {
		t.Fatalf("err = %v, want %v", err, sentinel)
	}
	var rt *RuntimeError
	if !errors.As(err, &rt) || rt.Code != ErrCodeCapabilityUnsupported {
		t.Fatalf("err = %#v, want a RuntimeError of code %s (deterministic: not redelivered)", err, ErrCodeCapabilityUnsupported)
	}
	for _, m := range append([]string{`secret "forge_token"`}, mentions...) {
		if !strings.Contains(err.Error(), m) {
			t.Errorf("refusal %q does not name %q", err, m)
		}
	}
	if strings.Contains(err.Error(), fakeGitHubToken) {
		t.Fatalf("refusal echoes the token: %q", err)
	}
}

// On a cloud process, the file mount refuses an inline value that resolves
// to a forge token — here through a launch var — before the file is written.
func TestAddSecretFileMounts_CloudRefusesAnInlineValueCarryingAForgeToken(t *testing.T) {
	armCloudInlineSecretPolicy(t)
	wf := inlineFileSecretWorkflow("{{vars.tok}}", "")
	var spec sandbox.Spec
	err := addSecretFileMounts(context.Background(), &spec, wf,
		map[string]any{"tok": fakeGitHubToken}, map[string]any{"tok": fakeGitHubToken})
	assertInlineSecretRefused(t, err, connection.ErrRunValueForgeToken, "GitHub-issued token (ghs_…)")
	if len(spec.SecretFiles) != 0 {
		t.Fatalf("the refused secret was mounted: %+v", spec.SecretFiles)
	}
}

// Off a cloud process the operator's own token reaches the operator's run.
func TestAddSecretFileMounts_LocalAdmitsAnInlineForgeToken(t *testing.T) {
	SetCloudInlineSecretPolicy(false)
	wf := inlineFileSecretWorkflow("{{vars.tok}}", "")
	var spec sandbox.Spec
	if err := addSecretFileMounts(context.Background(), &spec, wf,
		map[string]any{"tok": fakeGitHubToken}, map[string]any{"tok": fakeGitHubToken}); err != nil {
		t.Fatalf("addSecretFileMounts off a cloud process = %v, want nil", err)
	}
	if len(spec.SecretFiles) != 1 || string(spec.SecretFiles[0].Value) != fakeGitHubToken {
		t.Fatalf("SecretFiles = %+v, want the inline value mounted", spec.SecretFiles)
	}
}

// On a cloud process an inline value never reads the runner's environment:
// not through its own expression, nor through the var it names — whether
// the var's launch value or its declared default does the reading.
func TestAddSecretFileMounts_CloudRefusesAnInlineValueReadingTheRunnerEnv(t *testing.T) {
	armCloudInlineSecretPolicy(t)
	t.Setenv("RUNNER_OWN_VALUE", "runner-side")
	for _, tc := range []struct {
		name     string
		wf       *ir.Workflow
		inputs   map[string]any
		mentions string
	}{
		{"own expression", inlineFileSecretWorkflow("${RUNNER_OWN_VALUE}", ""), nil, "its own expression"},
		{"own expression, defaulted", inlineFileSecretWorkflow("${RUNNER_OWN_VALUE:-fallback}", ""), nil, "its own expression"},
		{"launch value of the var", inlineFileSecretWorkflow("{{vars.tok}}", ""), map[string]any{"tok": "${RUNNER_OWN_VALUE}"}, `the launch value of var "tok"`},
		{"declared default of the var", inlineFileSecretWorkflow("{{vars.tok}}", "${RUNNER_OWN_VALUE}"), nil, `the declared default of var "tok"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var spec sandbox.Spec
			err := addSecretFileMounts(context.Background(), &spec, tc.wf,
				map[string]any{"tok": "runner-side"}, tc.inputs)
			assertInlineSecretRefused(t, err, ErrInlineSecretReadsProcessEnv, "RUNNER_OWN_VALUE", tc.mentions)
			if len(spec.SecretFiles) != 0 {
				t.Fatalf("the refused secret was mounted: %+v", spec.SecretFiles)
			}
		})
	}
}

// A literal, or a var whose text reads only engine-supplied run state, is
// admitted on a cloud process.
func TestAddSecretFileMounts_CloudAdmitsALiteralInlineValue(t *testing.T) {
	armCloudInlineSecretPolicy(t)
	for _, wf := range []*ir.Workflow{
		inlineFileSecretWorkflow("not-a-token", ""),
		inlineFileSecretWorkflow("{{vars.tok}}", "${PROJECT_DIR}/key"),
	} {
		var spec sandbox.Spec
		if err := addSecretFileMounts(context.Background(), &spec, wf, map[string]any{"tok": "/workspace/key"}, nil); err != nil {
			t.Fatalf("addSecretFileMounts(%q) = %v, want nil", wf.Secrets["forge_token"].Value, err)
		}
		if len(spec.SecretFiles) != 1 {
			t.Fatalf("SecretFiles = %+v, want the inline value mounted", spec.SecretFiles)
		}
	}
}

// The executor-build site judges the value the secret guard materialises —
// an `as: env` secret never reaches the file mount — on the launch vars as
// given.
func TestRefuseInlineSecrets_JudgesTheGuardsValue(t *testing.T) {
	armCloudInlineSecretPolicy(t)
	wf := &ir.Workflow{Secrets: map[string]*ir.Secret{"forge_token": {As: "env", Value: "{{vars.tok}}"}}}
	err := RefuseInlineSecrets(wf, map[string]string{"tok": fakeGitHubToken})
	assertInlineSecretRefused(t, err, connection.ErrRunValueForgeToken, "GitHub-issued token (ghs_…)")
	if err := RefuseInlineSecrets(wf, map[string]string{"tok": "plain"}); err != nil {
		t.Fatalf("RefuseInlineSecrets with a plain launch var = %v, want nil", err)
	}
	SetCloudInlineSecretPolicy(false)
	if err := RefuseInlineSecrets(wf, map[string]string{"tok": fakeGitHubToken}); err != nil {
		t.Fatalf("RefuseInlineSecrets off a cloud process = %v, want nil", err)
	}
}
