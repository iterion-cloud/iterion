package memory

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/iterion-cloud/iterion/pkg/knowledge"
)

func quotaStore(t *testing.T) *FSStore {
	t.Helper()
	t.Setenv("ITERION_HOME", t.TempDir())
	return DefaultFSStore()
}

// botRef builds the SpaceRef a legacy `memory: scope:` block resolves to.
// LegacyBotRef maps that legacy path to PROJECT visibility (true per-bot
// isolation is an explicit visibility: bot space), so the per-space quota
// for these refs is keyed by ITERION_MEMORY_QUOTA_PROJECT.
func botRef(scope string) knowledge.SpaceRef { return LegacyBotRef("/tmp/proj", scope) }

func bytesOf(n int) []byte { return bytes.Repeat([]byte("x"), n) }

func TestFSStore_RejectsOversizeDocument(t *testing.T) {
	t.Setenv("ITERION_MEMORY_MAX_DOC", "5")
	s := quotaStore(t)
	ctx := context.Background()
	ref := botRef("notes")
	_, err := s.WriteDocument(ctx, ref, knowledge.DocumentInput{Path: "big.md", Content: bytesOf(10)})
	if !errors.Is(err, knowledge.ErrQuotaExceeded) {
		t.Fatalf("want ErrQuotaExceeded, got %v", err)
	}
	if _, rerr := s.ReadDocument(ctx, ref, "big.md"); !errors.Is(rerr, knowledge.ErrDocNotFound) {
		t.Fatalf("oversize doc must not be written, read err=%v", rerr)
	}
}

func TestFSStore_PerSpaceQuota(t *testing.T) {
	t.Setenv("ITERION_MEMORY_QUOTA_PROJECT", "30")
	s := quotaStore(t)
	ctx := context.Background()
	ref := botRef("notes")
	if _, err := s.WriteDocument(ctx, ref, knowledge.DocumentInput{Path: "a.md", Content: bytesOf(20)}); err != nil {
		t.Fatalf("first write: %v", err)
	}
	used, quota, _ := s.UsageBytes(ctx, ref)
	if used != 20 || quota != 30 {
		t.Fatalf("usage=%d quota=%d, want 20/30", used, quota)
	}
	// 20 + 15 = 35 > 30: per-space cap, NOT the org aggregate (default 1GiB).
	_, err := s.WriteDocument(ctx, ref, knowledge.DocumentInput{Path: "b.md", Content: bytesOf(15)})
	if !errors.Is(err, knowledge.ErrQuotaExceeded) || errors.Is(err, knowledge.ErrOrgQuotaExceeded) {
		t.Fatalf("want per-space ErrQuotaExceeded, got %v", err)
	}
	if used, _, _ := s.UsageBytes(ctx, ref); used != 20 {
		t.Fatalf("rejected write changed usage: %d", used)
	}
}

func TestFSStore_OrgAggregateQuota(t *testing.T) {
	t.Setenv("ITERION_MEMORY_QUOTA_ORG_TOTAL", "30") // per-space stays at the 256MiB project default
	s := quotaStore(t)
	ctx := context.Background()
	refA, refB := botRef("a"), botRef("b")
	if _, err := s.WriteDocument(ctx, refA, knowledge.DocumentInput{Path: "x.md", Content: bytesOf(20)}); err != nil {
		t.Fatalf("write A: %v", err)
	}
	// refB has its own roomy sub-cap, but the org aggregate (20+15>30) trips.
	_, err := s.WriteDocument(ctx, refB, knowledge.DocumentInput{Path: "y.md", Content: bytesOf(15)})
	if !errors.Is(err, knowledge.ErrOrgQuotaExceeded) {
		t.Fatalf("want ErrOrgQuotaExceeded, got %v", err)
	}
}

func TestFSStore_ConcurrentWritersSumCorrectly(t *testing.T) {
	s := quotaStore(t)
	ref := botRef("notes")
	const n, sz = 16, 100
	payload := func(i int) []byte { return bytes.Repeat([]byte{byte('a' + i)}, sz) }
	t.Setenv("ITERION_MEMORY_MAX_DOC", fmt.Sprint(sz))
	t.Setenv("ITERION_MEMORY_QUOTA_PROJECT", fmt.Sprint(n*sz))
	t.Setenv("ITERION_MEMORY_QUOTA_ORG_TOTAL", fmt.Sprint(n*sz))
	synctest.Test(t, func(t *testing.T) {
		// Hold the real lock until all writers are waiting. Only retry
		// sleeps spend virtual time, so slow disk writes cannot eat the
		// five-second contention budget of the other writers.
		lock, err := acquireQuotaLock(s.baseDir())
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan error, n)
		for i := range n {
			go func() {
				_, err := s.WriteDocument(t.Context(), ref, knowledge.DocumentInput{Path: fmt.Sprintf("doc-%02d.md", i), Content: payload(i)})
				if err != nil {
					err = fmt.Errorf("writer %d: %w", i, err)
				}
				done <- err
			}()
		}
		time.Sleep(100 * time.Millisecond)
		synctest.Wait()
		if got := len(done); got != 0 {
			t.Errorf("%d writers finished while the quota lock was held", got)
		}
		if err := lock.Unlock(); err != nil {
			t.Error(err)
		}
		for range n {
			if err := <-done; err != nil {
				t.Error(err)
			}
		}
	})

	for i := range n {
		path := fmt.Sprintf("doc-%02d.md", i)
		doc, err := s.ReadDocument(t.Context(), ref, path)
		if err != nil || !bytes.Equal(doc.Content, payload(i)) {
			t.Errorf("read %s: %v, got %d bytes, want the %d bytes from writer %d", path, err, len(doc.Content), sz, i)
		}
	}
	used, _, err := s.UsageBytes(t.Context(), ref)
	if err != nil || used != n*sz {
		t.Errorf("space used=%d, want %d: %v", used, n*sz, err)
	}
	agg, err := readSidecar(aggregatePath(s.baseDir()))
	if err != nil || agg.UsedBytes != n*sz {
		t.Errorf("aggregate used=%d, want %d: %v", agg.UsedBytes, n*sz, err)
	}
}

// A lock held past the production budget still refuses the write.
func TestFSStore_QuotaLockTimeout(t *testing.T) {
	s := quotaStore(t)
	t.Setenv("ITERION_MEMORY_MAX_DOC", "1")
	ref := botRef("notes")
	synctest.Test(t, func(t *testing.T) {
		lock, err := acquireQuotaLock(s.baseDir())
		if err != nil {
			t.Fatal(err)
		}
		// If the retry loop loses its deadline, release the lock so the
		// pending write can return and report the regression.
		watchdog := time.AfterFunc(6*time.Second, func() {
			t.Error("write did not time out under contention")
			if err := lock.Unlock(); err != nil {
				t.Error(err)
			}
		})
		start := time.Now()
		_, err = s.WriteDocument(t.Context(), ref, knowledge.DocumentInput{Path: "blocked.md", Content: bytesOf(1)})
		if watchdog.Stop() {
			if unlockErr := lock.Unlock(); unlockErr != nil {
				t.Error(unlockErr)
			}
		}
		// The first failed retry past the five-second deadline is at
		// most one 20 ms poll later.
		elapsed := time.Since(start)
		if elapsed < 5*time.Second || elapsed > 5*time.Second+20*time.Millisecond {
			t.Errorf("waited %s for the lock, want 5s through 5.02s", elapsed)
		}
		if err == nil || !strings.Contains(err.Error(), "quota lock busy") {
			t.Errorf("write under contention after %s: %v, want quota lock timeout", elapsed, err)
		}
	})
	if _, err := s.ReadDocument(t.Context(), ref, "blocked.md"); !errors.Is(err, knowledge.ErrDocNotFound) {
		t.Fatalf("read after quota lock timeout: %v, want no document", err)
	}
}

func TestFSStore_DeleteFreesQuota(t *testing.T) {
	t.Setenv("ITERION_MEMORY_QUOTA_PROJECT", "30")
	s := quotaStore(t)
	ctx := context.Background()
	ref := botRef("notes")
	if _, err := s.WriteDocument(ctx, ref, knowledge.DocumentInput{Path: "a.md", Content: bytesOf(25)}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.WriteDocument(ctx, ref, knowledge.DocumentInput{Path: "b.md", Content: bytesOf(10)}); !errors.Is(err, knowledge.ErrQuotaExceeded) {
		t.Fatalf("want quota exceeded with only 5 bytes free, got %v", err)
	}
	if err := s.DeleteDocument(ctx, ref, "a.md"); err != nil {
		t.Fatal(err)
	}
	if used, _, _ := s.UsageBytes(ctx, ref); used != 0 {
		t.Fatalf("after delete used=%d want 0", used)
	}
	if _, err := s.WriteDocument(ctx, ref, knowledge.DocumentInput{Path: "b.md", Content: bytesOf(10)}); err != nil {
		t.Fatalf("write after delete should fit: %v", err)
	}
}

func TestFSStore_OverwriteAdjustsUsage(t *testing.T) {
	s := quotaStore(t)
	ctx := context.Background()
	ref := botRef("notes")
	if _, err := s.WriteDocument(ctx, ref, knowledge.DocumentInput{Path: "a.md", Content: bytesOf(100)}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.WriteDocument(ctx, ref, knowledge.DocumentInput{Path: "a.md", Content: bytesOf(40)}); err != nil {
		t.Fatal(err)
	}
	if used, _, _ := s.UsageBytes(ctx, ref); used != 40 {
		t.Fatalf("overwrite usage=%d want 40", used)
	}
}
