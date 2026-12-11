package connection

import (
	"context"
	"sync"

	"github.com/iterion-cloud/iterion/pkg/secrets"
)

// recordingUses is a UseRecorder that keeps every use it is handed.
type recordingUses struct {
	mu   sync.Mutex
	uses []secrets.CredentialUse
}

func (r *recordingUses) RecordUse(_ context.Context, u secrets.CredentialUse) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.uses = append(r.uses, u)
}

func (r *recordingUses) recorded() []secrets.CredentialUse {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]secrets.CredentialUse(nil), r.uses...)
}
