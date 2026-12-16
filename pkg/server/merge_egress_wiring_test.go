package server

import (
	"context"
	"testing"
	"time"

	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// A cloud server's run service merges a repo-targeted run under the strict
// egress guard; a local studio's does not.
func TestTheCloudRunServiceMergesUnderTheStrictEgressGuard(t *testing.T) {
	st, err := store.New(t.TempDir(), store.WithLogger(iterlog.Nop()))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		cfg  Config
		want bool
	}{
		{"cloud", Config{WorkDir: t.TempDir(), SkipProjectRegistration: true, DisableAuth: true, Mode: "cloud", Store: st}, true},
		{"local", Config{WorkDir: t.TempDir(), SkipProjectRegistration: true, DisableAuth: true}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := New(tc.cfg, iterlog.New(iterlog.LevelError, nil))
			t.Cleanup(func() {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				_ = srv.Shutdown(ctx)
			})
			if srv.runs == nil {
				t.Fatal("fixture: the server built no run service")
			}
			if got := srv.runs.StrictMergeEgress(); got != tc.want {
				t.Fatalf("StrictMergeEgress() = %v, want %v", got, tc.want)
			}
		})
	}
}
