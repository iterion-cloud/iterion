package main

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/iterion-cloud/iterion/pkg/audit"
	"github.com/iterion-cloud/iterion/pkg/auth"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
)

// The bootstrap reconcile and offline recovery run without an HTTP server.
// Keep the platform audit bounded and synchronous, including at process exit.
func recordObserver(store audit.Store, logger *iterlog.Logger) func(auth.RecordEvent) {
	return func(change auth.RecordEvent) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		e := audit.Event{
			ID: uuid.NewString(), Scope: audit.ScopePlatform, ActorID: "mfa", ActorKind: "system",
			Action: change.Action, Target: "user", TargetID: change.AccountID, CreatedAt: time.Now().UTC(),
		}
		if change.Method != "" {
			e.Meta = map[string]any{"method": string(change.Method)}
		}
		if err := store.Insert(ctx, e); err != nil && logger != nil {
			logger.Warn("audit: could not record %s", e.Action)
		}
	}
}
