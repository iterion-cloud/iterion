package server

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/pricefeed"
)

const platformFeedsPath = "/api/admin/price-feeds"

func (l *priceFeedLive) putPlatformFeeds(t *testing.T, feeds ...pricefeed.FeedConfig) {
	t.Helper()
	raw, err := json.Marshal(feeds)
	if err != nil {
		t.Fatal(err)
	}
	code, _ := l.do(t, "PUT", platformFeedsPath, l.root, `{"feeds":`+string(raw)+`}`)
	if code != http.StatusOK {
		t.Fatalf("PUT price feeds returned %d", code)
	}
}

func (l *priceFeedLive) syncPlatformFeed(t *testing.T, want string) pricefeed.SyncOutcome {
	t.Helper()
	code, out := l.do(t, "POST", platformFeedsPath+"/sync", l.root, `{}`)
	var resp priceFeedsSyncResponse
	if err := json.Unmarshal(out, &resp); code != http.StatusOK || err != nil || len(resp.Results) != 1 {
		t.Fatalf("sync returned %d with %d results (%v)", code, len(resp.Results), err)
	}
	got := resp.Results[0]
	if got.Status != want {
		t.Fatalf("sync status %q, want %q", got.Status, want)
	}
	return got
}

// Check both what the operator sees and what a launch actually seals.
// The fixtures carry a single priced id. A zero expectation means no table.
func (l *priceFeedLive) checkPlatformPrice(t *testing.T, status string, price float64) {
	t.Helper()
	code, out := l.do(t, "GET", platformFeedsPath, l.root, "")
	var view priceFeedsViewWire
	if err := json.Unmarshal(out, &view); code != http.StatusOK || err != nil || len(view.Feeds) != 1 {
		t.Fatalf("GET returned %d with %d feeds (%v)", code, len(view.Feeds), err)
	}
	f := view.Feeds[0]
	entries := 0
	if price != 0 {
		entries = 1
	}
	if f.Status != status || f.Entries != entries {
		t.Errorf("GET status %q with %d entries, want %q with %d", f.Status, f.Entries, status, entries)
	}
	raw := mustTable(t)(EffectivePriceFeed(t.Context(), l.configs, l.states, "org1", "team-pf", nil, nil))
	if price == 0 {
		if raw != nil {
			t.Errorf("the %s feed still contributes to a launch", status)
		}
		return
	}
	table := pricefeed.ParseTable(string(raw))
	if table == nil || table.Entries["glm-5.3"].Spec.InputCostPerM != price {
		t.Errorf("launch lacks the expected glm-5.3 input price %v", price)
	}
}

func syncedPlatformFeed(t *testing.T) (*priceFeedLive, pricefeed.FeedConfig) {
	t.Helper()
	priceFeedScratchEnv(t)
	live := newPriceFeedLive(t)
	feed := liteLLMStub(t, 1, 3)
	live.putPlatformFeeds(t, feed)
	live.syncPlatformFeed(t, pricefeed.StateOK)
	live.checkPlatformPrice(t, pricefeed.StateOK, 1)
	return live, feed
}

// A freshly synced name alone never authorizes retaining entries, even if
// the very first refresh of the replacement fails.
func TestPriceFeedRepointRejectsPreviousPrices(t *testing.T) {
	for _, change := range []string{"url", "type", "remove and re-add", "declaration", "missing type", "missing source ID"} {
		t.Run(change, func(t *testing.T) {
			live, feed := syncedPlatformFeed(t)
			stateID := pricefeed.StateDocID(pricefeed.PlatformConfigDocID, feed.Name)
			if change == "type" {
				// The same endpoint speaks LiteLLM, not the preset's format.
				feed.Type = pricefeed.TypeScaleway
			} else {
				feed.Params["url"] = priceFeedDeadSource(t)
			}
			switch change {
			case "remove and re-add":
				live.putPlatformFeeds(t)
			case "declaration":
				live.putPlatformFeeds(t, declaredFeed(feed.Name, pliageEntries))
				live.s.priceFeedSyncSweep(t.Context())
			case "missing type", "missing source ID":
				// Leave exactly one matching stamp on a fresh legacy row.
				prev, err := live.states.Get(t.Context(), stateID)
				if err != nil || prev == nil {
					t.Fatalf("read initial state: %v", err)
				}
				if change == "missing type" {
					prev.Type, prev.SourceID = "", feed.SourceID()
				} else {
					prev.SourceID = ""
				}
				if err := live.states.Put(t.Context(), stateID, prev); err != nil {
					t.Fatal(err)
				}
			}
			live.putPlatformFeeds(t, feed)
			live.checkPlatformPrice(t, pricefeed.StateNever, 0)
			failed := live.syncPlatformFeed(t, pricefeed.StateFailing)
			if failed.Error == "" || !failed.RefreshedAt.IsZero() || failed.FreshFor != 0 || len(failed.Changes) != 0 {
				t.Error("the sync must report a failure with no earlier price or window")
			}
			live.checkPlatformPrice(t, pricefeed.StateFailing, 0)
			state, err := live.states.Get(t.Context(), stateID)
			if err != nil || state == nil || state.Type != feed.Type || state.SourceID != feed.SourceID() ||
				len(state.Entries) != 0 || !state.RefreshedAt.IsZero() || state.FreshFor != 0 {
				t.Fatalf("the failed refresh must record only the current source's failure (%v)", err)
			}
		})
	}
}

func TestPriceFeedTokenRotationAndDeclarationPreserveFreshState(t *testing.T) {
	live, feed := syncedPlatformFeed(t)
	feed.Params["token"] = "rotated"
	live.putPlatformFeeds(t, feed)
	live.checkPlatformPrice(t, pricefeed.StateOK, 1)

	live.putPlatformFeeds(t, declaredFeed(feed.Name, `{"glm-5.3":{"input_usd_per_mtok":2,"output_usd_per_mtok":4}}`))
	live.s.priceFeedSyncSweep(t.Context())
	live.checkPlatformPrice(t, pricefeed.StateDeclared, 2)
	live.putPlatformFeeds(t, feed)
	live.checkPlatformPrice(t, pricefeed.StateOK, 1)
}

func TestPriceFeedRepointStartsANewDiffAndIsDueImmediately(t *testing.T) {
	live, _ := syncedPlatformFeed(t)
	live.putPlatformFeeds(t, liteLLMStub(t, 2, 4))
	got := live.syncPlatformFeed(t, pricefeed.StateOK)
	if len(got.Changes) != 1 || got.Changes[0].Old != nil || got.Changes[0].New == nil {
		t.Fatal("the replacement's first sync must report the entry as new")
	}
	live.checkPlatformPrice(t, pricefeed.StateOK, 2)
	live.putPlatformFeeds(t, liteLLMStub(t, 3, 5))
	live.s.priceFeedSyncSweep(t.Context())
	live.checkPlatformPrice(t, pricefeed.StateOK, 3)
}

// Missing scope and removed name are both orphans. A disabled feed in a
// different scope owns its state even when its name matches an orphan.
func TestPriceFeedSweepRemovesOnlyOrphans(t *testing.T) {
	live, feed := syncedPlatformFeed(t)
	ctx := t.Context()
	platformID := pricefeed.StateDocID(pricefeed.PlatformConfigDocID, feed.Name)
	prev, err := live.states.Get(ctx, platformID)
	if err != nil || prev == nil {
		t.Fatalf("read platform state: %v", err)
	}
	live.putPlatformFeeds(t) // null clears the entire document
	feed.Enabled = false
	org := pricefeed.OrgConfigDocID("org1")
	putFeedDoc(t, live.configs, org, feed)
	kept := pricefeed.StateDocID(org, feed.Name)
	if err := live.states.Put(ctx, kept, prev); err != nil {
		t.Fatal(err)
	}
	prev.Feed = "removed"
	removed := pricefeed.StateDocID(org, prev.Feed)
	if err := live.states.Put(ctx, removed, prev); err != nil {
		t.Fatal(err)
	}
	live.s.priceFeedSyncSweep(ctx)
	for id, want := range map[string]bool{platformID: false, removed: false, kept: true} {
		state, err := live.states.Get(ctx, id)
		if err != nil || (state != nil) != want {
			t.Errorf("after sweep %s present=%t, want %t (%v)", id, state != nil, want, err)
		}
	}
}
