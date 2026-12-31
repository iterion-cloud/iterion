package pricefeed

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/backend/modelspecs"
)

func TestSourceIDTracksSelectorsAndIgnoresCredentialRotation(t *testing.T) {
	feed := FeedConfig{Name: "gw", Type: TypeLiteLLM, Enabled: true, Interval: d(3600), Timeout: d(5),
		Params: map[string]string{
			"url":   "https://user:old@gw.example/info?plan=a&%74oken=old&plan=b#old",
			"token": "old", "provider": "private-provider", "api-key": "old",
		}}
	id := feed.SourceID()
	digest, err := hex.DecodeString(strings.TrimPrefix(id, "sha384:"))
	if !strings.HasPrefix(id, "sha384:") || err != nil || len(digest) != 48 {
		t.Fatal("source identifier must contain only the algorithm and SHA-384 digest")
	}
	rotated := FeedConfig{Name: "other", Type: TypeLiteLLM, Interval: d(60), Timeout: d(2),
		Params: map[string]string{
			"provider": "private-provider", "token": "new", "api-key": "new",
			"url": "https://user:new@gw.example/info?plan=a&plan=b&token=new#new",
		}}
	if rotated.SourceID() != id {
		t.Fatal("credential rotation, parameter order or cadence changed the source")
	}
	if (FeedConfig{Type: TypeScaleway}).SourceID() != (FeedConfig{Type: TypeScaleway, Params: map[string]string{}}).SourceID() {
		t.Fatal("empty parameters differ from absent parameters")
	}
	// A gateway may select a tariff document by its object key.
	object := FeedConfig{Type: TypeLiteLLM, Params: map[string]string{"url": "https://gw.example/info?key=eu.json"}}
	original := object.SourceID()
	object.Params["url"] = "https://gw.example/info?key=us.json"
	if object.SourceID() == original {
		t.Fatal("changing the object key left the source unchanged")
	}
	retyped := feed
	retyped.Type = TypeModelsDev
	if retyped.SourceID() == id {
		t.Fatal("two source types share an identity")
	}
	for key, value := range map[string]string{
		"url": "https://gw.example/info?plan=b&plan=a", "provider": "other",
		"keyspace": "other", "monkey": "other", "token_limit": "2048",
	} {
		changed := feed
		changed.Params = maps.Clone(feed.Params)
		changed.Params[key] = value
		if changed.SourceID() == id {
			t.Errorf("changing %q left the source unchanged", key)
		}
	}
	exec := FeedConfig{Type: TypeExec, Params: map[string]string{"command": "/tariffs", "args": "a"}}
	execID := exec.SourceID()
	exec.Params["args"] = "b"
	if exec.SourceID() == execID {
		t.Fatal("changing the command arguments left the source unchanged")
	}
	raw, err := json.Marshal(StateRecord{SourceID: id, Revision: "private-revision"})
	if err != nil || strings.Contains(string(raw), id) || strings.Contains(string(raw), "private-revision") {
		t.Fatal("internal state stamps reached JSON or failed to encode")
	}
}

// A state is addressed by (scope, name). Even a fresh entry under the
// right name needs evidence of the same source before it can answer,
// delay a fetch, or survive a failed attempt.
func TestFeedReadsOnlyItsOwnSourceState(t *testing.T) {
	now := time.Now()
	feed := fetchedFeed("pliage")
	feed.Params = map[string]string{"command": "/nonexistent/iterion-feed"}
	other := feed
	other.Params = map[string]string{"command": "/other/iterion-feed"}
	cfg := &ConfigRecord{UpdatedAt: now, Feeds: []FeedConfig{feed}}
	var missing *StateRecord
	if missing.For(feed) != nil {
		t.Fatal("missing state answered")
	}
	for _, tc := range []struct {
		name, typ, sourceID string
		matches             bool
	}{
		{"same", TypeExec, feed.SourceID(), true},
		{"changed-command", TypeExec, other.SourceID(), false},
		{"retyped", TypeLiteLLM, feed.SourceID(), false},
		{"declaration", TypeDeclared, feed.SourceID(), false},
		{"missing-type", "", feed.SourceID(), false},
		{"missing-source", TypeExec, "", false},
		{"unstamped", "", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prev := freshState(feed.Name, now.Add(-time.Minute), map[string]modelspecs.Spec{
				"glm-5.3": {InputCostPerM: 2.01, OutputCostPerM: 6.15, ReasoningEfforts: []string{"max"}},
			})
			prev.Type, prev.SourceID = tc.typ, tc.sourceID
			prev.FreshFor, prev.LastAttempt = d(60*86400), prev.RefreshedAt
			table := Fold(FoldConfig{Now: now}, ScopeState{Config: cfg, States: map[string]*StateRecord{feed.Name: prev}})
			if (table != nil) != tc.matches {
				t.Errorf("fold answered=%v, want %v", table != nil, tc.matches)
			}
			if due := Due(feed, prev, now); due == tc.matches {
				t.Errorf("due=%v, want %v", due, !tc.matches)
			}
			state, outcome := Refresh(context.Background(), feed, prev, nil, now)
			if outcome.Status != StateFailing || state.Type != feed.Type || state.SourceID != feed.SourceID() || state.LastAttempt != now {
				t.Fatal("failed attempt did not record its own source and time")
			}
			if tc.matches {
				if !state.Fresh(now) || len(state.Entries) != 1 || !SpecEqual(state.Entries["glm-5.3"], prev.Entries["glm-5.3"]) ||
					state.RefreshedAt != prev.RefreshedAt || state.FreshFor != prev.FreshFor {
					t.Fatal("failed refresh lost or restamped its own entries")
				}
			} else if len(state.Entries) != 0 || state.FreshFor != 0 || !state.RefreshedAt.IsZero() || state.Fresh(now) || state.Status != StateFailing {
				t.Fatal("failed refresh inherited a predecessor's entries or freshness")
			}
		})
	}
}

func TestRefreshStartsANewDiffAfterURLChange(t *testing.T) {
	stubHTTP(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"data":[{"model_name":"m","model_info":{"input_cost_per_token":0.000001,"output_cost_per_token":0.000002}}]}`))
	})
	now := time.Now()
	feed := FeedConfig{Name: "gw", Type: TypeLiteLLM, Enabled: true, Interval: d(3600), Timeout: d(5),
		Params: map[string]string{"url": os.Getenv("PRICEFEED_TEST_URL") + "/old"}}
	prev, outcome := Refresh(context.Background(), feed, nil, nil, now)
	if outcome.Status != StateOK || prev.For(feed) != &prev {
		t.Fatal("initial success did not identify its source")
	}
	feed.Params["url"] = os.Getenv("PRICEFEED_TEST_URL") + "/new"
	state, outcome := Refresh(context.Background(), feed, &prev, nil, now.Add(time.Second))
	if outcome.Status != StateOK || state.For(feed) != &state || len(outcome.Changes) != 1 ||
		outcome.Changes[0].ID != "m" || outcome.Changes[0].Old != nil || outcome.Changes[0].New == nil {
		t.Fatal("the new URL's identical entry must be reported as new")
	}
}

func TestRepeatedFailuresAgeTheOriginalSourceWindow(t *testing.T) {
	at := time.Now()
	feed := FeedConfig{Name: "gw", Type: TypeLiteLLM, Enabled: true, Interval: d(60), Timeout: d(5),
		Params: map[string]string{"url": "https://gw.example/info", "token": "old"}}
	entry := modelspecs.Spec{InputCostPerM: 1, OutputCostPerM: 2, ReasoningEfforts: []string{"high"}}
	prev := StateRecord{Feed: feed.Name, Type: feed.Type, SourceID: feed.SourceID(), Entries: map[string]modelspecs.Spec{"m": entry},
		RefreshedAt: at, FreshFor: feed.FreshFor(), LastAttempt: at}
	feed.Params["token"] = "new"
	feed.Interval, feed.Timeout = d(86400), d(30)
	for i, want := range []string{StateOK, StateOK, StateStale} {
		now := at.Add(time.Duration(i+1) * time.Minute)
		state, outcome := FailedRefresh(feed, &prev, errors.New("unavailable"), now)
		if state.Status != want || state.LastAttempt != now || state.RefreshedAt != at || state.FreshFor != d(120) ||
			len(state.Entries) != 1 || !SpecEqual(state.Entries["m"], entry) || state.SourceID != feed.SourceID() ||
			outcome.Status != StateFailing || outcome.RefreshedAt != at || outcome.FreshFor != d(120) {
			t.Fatalf("attempt %d must leave the original entries %s at their original age", i+1, want)
		}
		prev = state
	}
}
