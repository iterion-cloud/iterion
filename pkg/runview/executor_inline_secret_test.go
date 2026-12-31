package runview

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/connection"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/runtime"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// On a cloud process, the executor build — the runner's last step before the
// engine — refuses an inline secret whose launch var carries a forge token,
// so the runner records the refusal before anything of the run starts.
func TestBuildExecutor_CloudRefusesAnInlineSecretCarryingAForgeToken(t *testing.T) {
	prev := runtime.CloudInlineSecretPolicy()
	runtime.SetCloudInlineSecretPolicy(true)
	t.Cleanup(func() { runtime.SetCloudInlineSecretPolicy(prev) })

	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	sealer, err := secrets.NewAESGCMSealer(make([]byte, 32))
	if err != nil {
		t.Fatalf("sealer: %v", err)
	}
	token := "github_pat_" + strings.Repeat("Q7r8", 8)
	spec := ExecutorSpec{
		Ctx:   context.Background(),
		Store: st,
		RunID: "run-1",
		Workflow: &ir.Workflow{Name: "inline", Secrets: map[string]*ir.Secret{
			"forge_token": {As: "env", Value: "{{vars.tok}}"},
		}},
		Vars:         map[string]string{"tok": token},
		LocalSecrets: secrets.NewMemoryGenericSecretStore(),
		LocalSealer:  sealer,
	}
	_, err = BuildExecutor(preparedExecutorFixture(t, spec))
	if !errors.Is(err, connection.ErrRunValueForgeToken) {
		t.Fatalf("BuildExecutor = %v, want a refusal wrapping connection.ErrRunValueForgeToken", err)
	}
	if strings.Contains(err.Error(), token) {
		t.Fatalf("refusal echoes the token: %q", err)
	}
}
