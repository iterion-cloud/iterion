package admin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"time"

	"github.com/iterion-cloud/iterion/pkg/llmgateway/catalog"
	"github.com/iterion-cloud/iterion/pkg/llmgateway/ledger"
	"github.com/iterion-cloud/iterion/pkg/pricefeed"
)

// FeedName is the price feed that tells iterion of the gateway's models. It comes
// first among the platform's, and nobody else writes it.
const FeedName = "llm-gateway"

// feedEntry is what iterion is told of one model. A declared entry answers whole,
// so it states all that the gateway knows. The amounts are dollars per million
// tokens.
type feedEntry struct {
	Window    int      `json:"context_window"`
	MaxOutput int      `json:"max_output_tokens"`
	Input     float64  `json:"input_usd_per_mtok"`
	Output    float64  `json:"output_usd_per_mtok"`
	Cached    float64  `json:"cache_read_usd_per_mtok"`
	Reasoning bool     `json:"reasoning"`
	Images    bool     `json:"image_input"`
	Efforts   []string `json:"reasoning_efforts,omitempty"`
}

// dollars converts a price, rounded up to a millionth of a dollar and never below
// it: a feed takes zero for a price nobody knows, and iterion refuses a cap on
// what it cannot count.
func dollars(price ledger.Micros, rate catalog.Rate) float64 {
	const million = 1_000_000
	return float64(max(1, (price*rate.USD+million-1)/million)) / million
}

// Declare makes the platform's price feeds say what the models that are on cost,
// and what they can do. It writes nothing when they do already.
func (a *Admin) Declare(ctx context.Context) error { return a.declare(ctx, "") }

// declare also tells of turning, a model about to be on.
func (a *Admin) declare(ctx context.Context, turning string) error {
	for range 5 {
		// The feeds are read before the models, and written at the revision that was
		// read: whoever read older models finds that the feeds changed.
		rec, err := a.Feeds.Get(ctx, pricefeed.PlatformConfigDocID)
		if err != nil {
			return fmt.Errorf("gateway administration: read the platform's price feeds: %w", err)
		}
		if rec == nil {
			rec = &pricefeed.ConfigRecord{}
		}
		feeds, err := a.feeds(ctx, rec.Feeds, turning)
		if err != nil || reflect.DeepEqual(feeds, rec.Feeds) {
			return err
		}
		done, err := a.Feeds.PutIfUnchanged(ctx, pricefeed.PlatformConfigDocID, &pricefeed.ConfigRecord{Feeds: feeds, UpdatedBy: FeedName}, rec.UpdatedAt)
		if err != nil {
			return fmt.Errorf("gateway administration: write the platform's price feeds: %w", err)
		}
		if done {
			return nil
		}
	}
	return errors.New("gateway administration: the platform's price feeds change all the time")
}

// feeds returns the platform's feeds with the gateway's own as it must be, first,
// or without it when no model is on.
func (a *Admin) feeds(ctx context.Context, now []pricefeed.FeedConfig, turning string) ([]pricefeed.FeedConfig, error) {
	at := slices.IndexFunc(now, func(f pricefeed.FeedConfig) bool { return f.Name == FeedName })
	if at >= 0 && now[at].Type != pricefeed.TypeDeclared {
		return nil, fmt.Errorf("gateway administration: a price feed of the platform is named %s and is not the gateway's: rename it", FeedName)
	}
	others := slices.DeleteFunc(slices.Clone(now), func(f pricefeed.FeedConfig) bool { return f.Name == FeedName })
	s, err := a.shelf(ctx)
	if err != nil {
		return nil, err
	}
	entries := map[string]feedEntry{}
	for _, m := range s.models {
		if !m.Enabled && m.Name != turning {
			continue
		}
		t := m.Targets[0]
		rates, priced := t.Prices.Rates()
		if !priced || s.rate.USD == 0 {
			return nil, fmt.Errorf("gateway administration: iterion cannot be told of %s: a price or the exchange rate is unknown", m.Name)
		}
		entries[m.Name] = feedEntry{
			Window: t.Window, MaxOutput: t.MaxOutput,
			Input: dollars(rates.Input, s.rate), Output: dollars(rates.Output, s.rate), Cached: dollars(rates.Cached, s.rate),
			Reasoning: len(t.Efforts) > 0, Images: t.Images == catalog.ImagesInWindow, Efforts: t.Efforts,
		}
	}
	if len(entries) == 0 {
		if at < 0 {
			return now, nil
		}
		return others, nil
	}
	raw, err := json.Marshal(entries) // by name, in order
	if err != nil {
		return nil, err
	}
	own := pricefeed.FeedConfig{
		Name: FeedName, Type: pricefeed.TypeDeclared, Enabled: true, Params: map[string]string{pricefeed.DeclaredParamEntries: string(raw)},
		// It is read where it is written: nothing fetches it.
		Interval: pricefeed.D(24 * time.Hour), Timeout: pricefeed.D(10 * time.Second),
	}
	return append([]pricefeed.FeedConfig{own}, others...), nil
}
