package server

import (
	"context"
	"errors"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/auth/orgsso"
	"github.com/iterion-cloud/iterion/pkg/botsource"
	"github.com/iterion-cloud/iterion/pkg/credpool"
	"github.com/iterion-cloud/iterion/pkg/forge"
	"github.com/iterion-cloud/iterion/pkg/platformcfg"
	"github.com/iterion-cloud/iterion/pkg/pricefeed"
	"github.com/iterion-cloud/iterion/pkg/usagecap"
)

func TestPlatformMemoryReadsRespectCanceledRequests(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	check := func(name string, err error) {
		t.Helper()
		if !errors.Is(err, context.Canceled) {
			t.Errorf("%s read returned %v, want cancellation", name, err)
		}
	}
	_, err := orgsso.NewMemoryStore().Get(ctx, "provider")
	check("provider", err)
	_, err = orgsso.NewMemoryDomainStore().Get(ctx, "domain")
	check("domain", err)
	_, err = botsource.NewMemoryStore().GetBySlug(ctx, "team", "source")
	check("bot source", err)
	_, err = credpool.NewMemoryPoolStore().Get(ctx, "pool")
	check("pool", err)
	_, err = credpool.NewMemoryPledgeStore().Get(ctx, "pledge")
	check("pledge", err)
	_, err = credpool.NewMemoryAttachmentStore().Get(ctx, "attachment")
	check("attachment", err)
	_, err = forge.NewMemoryOAuthAppStore().Get(ctx, "app")
	check("forge application", err)
	_, err = platformcfg.NewMemoryStore[struct{}]().Get(ctx)
	check("platform settings", err)
	_, err = pricefeed.NewMemoryConfigStore().List(ctx)
	check("price feed configs", err)
	_, err = usagecap.NewMemorySettingsStore().GetSettings(ctx)
	check("usage settings", err)
	_, err = usagecap.NewMemStore().Latest(ctx, "scope")
	check("usage readings", err)
}
