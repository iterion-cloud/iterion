package runtime

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync/atomic"

	"github.com/iterion-cloud/iterion/pkg/backend/model"
	"github.com/iterion-cloud/iterion/pkg/connection"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
)

// A secret declared with an inline `value:` is resolved by the run itself —
// on a cloud runner, after the server's vetting of the secrets it resolved,
// which never sees such a value. A cloud process therefore judges the inline
// value where the run resolves it:
//   - the value expression must not read the process environment — its own
//     `$NAME` / `${NAME}` forms, nor, for a `{{vars.X}}` value, the text the
//     var X is resolved from (its launch value, else its declared default):
//     a cloud runner's environment holds the platform's credentials, never a
//     tenant's secret;
//   - the resolved value must not carry a GitHub- or GitLab-issued token
//     (connection.RunValueForgeTokenRefusal): a run receives only the forge
//     credential iterion provides it.
//
// Two sites apply it, each on the value its own channel delivers: the
// runner's executor build, before the engine (RefuseInlineSecrets, on the
// value the secret guard materialises), and the sandbox file mount, before
// the file is written (addSecretFileMounts, on the value the mount writes).
// A local process leaves the policy off: there the environment and the
// tokens are the operator's own to hand to their runs.

// cloudInlineSecrets arms the policy (SetCloudInlineSecretPolicy).
var cloudInlineSecrets atomic.Bool

// SetCloudInlineSecretPolicy arms the inline-secret policy of a cloud server
// or runner, at boot beside its process-env policy (ir.SetProcessEnvPolicy).
// false disarms it (a test restoring the local default).
func SetCloudInlineSecretPolicy(on bool) { cloudInlineSecrets.Store(on) }

// CloudInlineSecretPolicy reports whether the policy is armed.
func CloudInlineSecretPolicy() bool { return cloudInlineSecrets.Load() }

// ErrInlineSecretReadsProcessEnv identifies an inline secret refused on a
// cloud process because its value reads the process environment.
var ErrInlineSecretReadsProcessEnv = errors.New("inline secret value reads the process environment")

// inlineSecretRemedy is what a refusal of an inline secret value names.
const inlineSecretRemedy = "store the secret as a team or bot secret and declare it without `value:` so the server resolves and vets it, " +
	"or — for a forge credential — connect the forge so iterion provides the run's own token; " +
	"an inline `value:` on a cloud runner is a literal or a {{vars.X}} whose launch value and default read no environment"

// RefuseInlineSecrets applies the policy to every inline-valued secret of
// wf, judged on the value the secret guard materialises
// (model.ResolveInlineSecretValue over the launch vars). Names are judged in
// sorted order, so a run with two refused secrets names the same one on
// every attempt. nil off a cloud process (inlineSecretRefusal).
func RefuseInlineSecrets(wf *ir.Workflow, launch map[string]string) error {
	if wf == nil {
		return nil
	}
	inputs := make(map[string]any, len(launch))
	for k, v := range launch {
		inputs[k] = v
	}
	names := make([]string, 0, len(wf.Secrets))
	for name := range wf.Secrets {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		s := wf.Secrets[name]
		if !s.HasInlineValue() {
			continue
		}
		if err := inlineSecretRefusal(wf, name, s, inputs, model.ResolveInlineSecretValue(s.Value, launch)); err != nil {
			return err
		}
	}
	return nil
}

// inlineSecretRefusal applies the policy to one inline-valued secret whose
// resolved value is value; inputs are the launch values its `{{vars.X}}`
// var is resolved from. nil off a cloud process. The refusal is a
// RuntimeError of a deterministic code: the same declaration and the same
// launch meet the same verdict on every attempt, so the delivery is not
// redelivered.
func inlineSecretRefusal(wf *ir.Workflow, name string, s *ir.Secret, inputs map[string]any, value string) error {
	if !CloudInlineSecretPolicy() || !s.HasInlineValue() {
		return nil
	}
	if reads, from := inlineSecretEnvReads(wf, s, inputs); len(reads) > 0 {
		return &RuntimeError{
			Code: ErrCodeCapabilityUnsupported,
			Message: fmt.Sprintf("secret %q's inline value reads %s from the runner's environment through %s, and on a cloud runner a run secret never comes from the runner's own environment",
				name, strings.Join(reads, ", "), from),
			Hint:  inlineSecretRemedy,
			Cause: ErrInlineSecretReadsProcessEnv,
		}
	}
	if err := connection.RunValueForgeTokenRefusal(fmt.Sprintf("secret %q's inline value", name), value); err != nil {
		return &RuntimeError{
			Code:    ErrCodeCapabilityUnsupported,
			Message: fmt.Sprintf("secret %q's inline value is refused on a cloud runner", name),
			Hint:    inlineSecretRemedy,
			Cause:   err,
		}
	}
	return nil
}

// inlineSecretEnvReads names the process-environment names s's inline value
// reads (ir.ProcessEnvNamesRead), and through what: its own expression, or
// the launch value or declared default of the var a `{{vars.X}}` value names.
func inlineSecretEnvReads(wf *ir.Workflow, s *ir.Secret, inputs map[string]any) ([]string, string) {
	key, isVar := model.InlineSecretVarRef(s.Value)
	if !isVar {
		return ir.ProcessEnvNamesRead(strings.TrimSpace(s.Value), ir.VarString), "its own expression"
	}
	decl := wf.Vars[key]
	vt := ir.VarString
	if decl != nil {
		vt = decl.Type
	}
	if raw, launched := inputs[key]; launched {
		return ir.ProcessEnvNamesRead(raw, vt), fmt.Sprintf("the launch value of var %q", key)
	}
	if decl != nil && decl.HasDefault {
		return ir.ProcessEnvNamesRead(decl.Default, vt), fmt.Sprintf("the declared default of var %q", key)
	}
	return nil, ""
}
