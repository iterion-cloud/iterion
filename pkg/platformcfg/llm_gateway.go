package platformcfg

import (
	"context"
	"time"
)

// LLMGateway is the mark that an LLM gateway was connected to this iterion
// (ADR-196): from then on no access ends here before the gateway closed it.
type LLMGateway struct {
	Installed bool `bson:"installed" json:"installed"`
	// UpdatedAt is the last time a server connected to the gateway.
	UpdatedAt time.Time `bson:"updated_at" json:"updated_at"`
}

// LLMGatewayMark reads and writes the mark.
type LLMGatewayMark struct{ Store Store[LLMGateway] }

// Installed reports whether a gateway was ever connected.
func (m LLMGatewayMark) Installed(ctx context.Context) (bool, error) {
	rec, err := m.Store.Get(ctx)
	return rec != nil && rec.Installed, err
}

// Install writes the mark. It writes it again when it is there: another server may
// have put it a moment ago, and only this write tells that a majority has it.
func (m LLMGatewayMark) Install(ctx context.Context) error {
	return m.Store.Put(ctx, LLMGateway{Installed: true})
}

// Remove takes the mark away.
func (m LLMGatewayMark) Remove(ctx context.Context) error {
	return m.Store.Put(ctx, LLMGateway{})
}
