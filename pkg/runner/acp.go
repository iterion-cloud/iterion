package runner

import (
	"context"
	"strings"

	"github.com/iterion-cloud/iterion/pkg/backend/model"
	"github.com/iterion-cloud/iterion/pkg/queue"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// A fresh identity is required on every delivery, including a subbot's
// prepared invocation. Freeze only the identity, never the message.
func acpIdentity(ctx context.Context, msg *queue.RunMessage, run *store.Run) (tenant, runID string, verified bool) {
	tenant, scoped := store.TenantFromContext(ctx)
	lease, admitted := store.LeaseIdentityFromContext(ctx)
	if run == nil || msg == nil {
		return "", "", false
	}
	return tenant, run.ID, scoped && admitted && strings.TrimSpace(tenant) != "" && strings.TrimSpace(run.ID) != "" &&
		run.ID == msg.RunID && tenant == msg.TenantID && tenant == lease.TenantID && tenant == run.TenantID
}

func (r *Runner) withACPHost(ctx context.Context, msg *queue.RunMessage, run *store.Run) context.Context {
	if r.cfg.ACPHost == nil {
		return ctx
	}
	tenant, runID, verified := acpIdentity(ctx, msg, run)
	if !verified {
		// Mask a parent's binding even when a child cannot be authorized.
		return model.WithACPHost(ctx, "", "", nil)
	}
	return model.WithACPHost(ctx, tenant, runID, *r.cfg.ACPHost)
}
