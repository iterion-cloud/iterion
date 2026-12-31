package secrets

import (
	"context"
	"sync"
)

// recordingUses is a UseRecorder that keeps every use it is handed.
type recordingUses struct {
	mu   sync.Mutex
	uses []CredentialUse
}

func (r *recordingUses) RecordUse(_ context.Context, u CredentialUse) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.uses = append(r.uses, u)
}

func (r *recordingUses) recorded() []CredentialUse {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]CredentialUse(nil), r.uses...)
}
