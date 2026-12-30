package main

import (
	"context"
	"fmt"

	"go.mongodb.org/mongo-driver/v2/mongo"

	iterconfig "github.com/iterion-cloud/iterion/pkg/config"
	gatewayadmin "github.com/iterion-cloud/iterion/pkg/llmgateway/admin"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/platformcfg"
)

// startLLMGateway connects this server to the LLM gateway it administers
// (ADR-196), or to none, and has every end of an access go through it. stop is
// for after the last request: one may still be ending an access.
func startLLMGateway(ctx context.Context, cfg iterconfig.LLMGatewayConfig, db *mongo.Database, auth *authStack, logger *iterlog.Logger) (link *gatewayadmin.Link, stop func(), err error) {
	link, err = gatewayadmin.NewLink(gatewayadmin.LinkOptions{
		URI: cfg.URI, DB: cfg.DB, Zone: cfg.Timezone,
		Directory:    gatewayadmin.Identities{Store: auth.identityStore},
		Installation: platformcfg.LLMGatewayMark{Store: platformcfg.NewMongoLLMGateway(db)},
		Log:          logger,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("server: the LLM gateway: %w", err)
	}
	auth.authSvc.SetGateway(link)
	ctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	done := make(chan struct{})
	go func() { defer close(done); link.Run(ctx) }()
	return link, func() { cancel(); <-done }, nil
}
