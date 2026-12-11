package connection_test

import (
	"context"
	"sync"

	"github.com/iterion-cloud/iterion/pkg/secrets"
)

// extUses is a UseRecorder that keeps every use it is handed.
type extUses struct {
	mu   sync.Mutex
	uses []secrets.CredentialUse
}

func (r *extUses) RecordUse(_ context.Context, u secrets.CredentialUse) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.uses = append(r.uses, u)
}
