package main

import (
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/agora"
	iterconfig "github.com/iterion-cloud/iterion/pkg/config"
	"github.com/iterion-cloud/iterion/pkg/pat"
)

func TestAgoraSettings(t *testing.T) {
	for _, tc := range []struct {
		enabled, ttl string
		on           bool
		max          time.Duration
		refused      bool
	}{
		{on: false, max: pat.DefaultMaxTTL},
		{enabled: "true", on: true, max: pat.DefaultMaxTTL},
		{enabled: "false", ttl: "24h", max: 24 * time.Hour},
		{enabled: "1", ttl: "none", on: true, max: pat.NoMaxTTL},
		{enabled: "yes please", refused: true},
		{enabled: "true", ttl: "90", refused: true},
	} {
		on, max, err := agoraSettings(func(name string) string {
			return map[string]string{"ITERION_AGORA_ENABLED": tc.enabled, "ITERION_AGORA_TOKEN_MAX_TTL": tc.ttl}[name]
		})
		if (err != nil) != tc.refused || !tc.refused && (on != tc.on || max != tc.max) {
			t.Errorf("%q, %q: %v, %s, %v", tc.enabled, tc.ttl, on, max, err)
		}
	}
}

func TestAgoraLimits(t *testing.T) {
	got := agoraLimits(iterconfig.AgoraConfig{
		EntryBytes: 1, WaitSeconds: 2, RetentionDays: 3, RequestsPerMinute: 4, TakesPerMinute: 5, WaitsPerDevice: 6,
		OrganisationBytes: 7, DirectoryBytes: 8,
	})
	want := agora.Limits{
		EntryBytes: 1, Wait: 2 * time.Second, RetentionDays: 3, RequestsPerMinute: 4, TakesPerMinute: 5, WaitsPerDevice: 6,
		OrganisationBytes: 7, DirectoryBytes: 8,
	}
	if got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	if iterconfig.MaxAgoraEntryBytes != agora.MaxEntryBytes {
		t.Fatalf("the configuration admits entries of %d bytes, the relay of %d", iterconfig.MaxAgoraEntryBytes, agora.MaxEntryBytes)
	}
}
