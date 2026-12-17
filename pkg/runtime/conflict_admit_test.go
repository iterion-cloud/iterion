package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	mrand "math/rand/v2"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"testing"
	"time"
)

// allocSink keeps each measured allocation alive past its measurement.
var allocSink []byte

// allocSize bounds what the allocator takes for one object: its own count
// (MemStats.TotalAlloc, which adds an object's size class or its whole
// pages) never exceeds it, for every size up to 4 KiB and, past it, sizes
// every 17 bytes and each side of every page edge up to 64 KiB. Each size
// takes the least of three trials: what else the process allocates
// meanwhile only adds to a trial.
func TestAllocSize_BoundsTheAllocator(t *testing.T) {
	var sizes []int
	for n := 1; n <= 4096; n++ {
		sizes = append(sizes, n)
	}
	for n := 4097; n <= 64<<10; n += 17 {
		sizes = append(sizes, n)
	}
	for k := 1; k <= 8; k++ {
		sizes = append(sizes, k*8192-1, k*8192, k*8192+1)
	}
	var before, after goruntime.MemStats
	const batch = 16
	for _, n := range sizes {
		least := int64(-1)
		for range 3 {
			goruntime.ReadMemStats(&before)
			for range batch {
				allocSink = make([]byte, n)
			}
			goruntime.ReadMemStats(&after)
			if got := int64(after.TotalAlloc-before.TotalAlloc) / batch; least < 0 || got < least {
				least = got
			}
		}
		if least > allocSize(int64(n)) {
			t.Fatalf("an object of %d bytes took %d of the allocator, past allocSize's %d", n, least, allocSize(int64(n)))
		}
	}
}

// A listing whose caller left before it begins lists nothing and says so:
// the error is the context's.
func TestParseConflictsCtx_ListsNothingForACallerThatLeft(t *testing.T) {
	dir := multiConflictRepo(t, "a.txt")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if det, err := ParseConflictsCtx(ctx, dir); !errors.Is(err, context.Canceled) || len(det.Files) != 0 {
		t.Fatalf("ParseConflictsCtx = %d files, %v; want no listing and context.Canceled", len(det.Files), err)
	}
	if paths, err := UnmergedPathsCtx(ctx, dir); !errors.Is(err, context.Canceled) || len(paths) != 0 {
		t.Fatalf("UnmergedPathsCtx = %v, %v; want nothing and context.Canceled", paths, err)
	}
}

// A git that does not answer is stopped when the caller leaves: the
// listing returns the context's error at once, never after git's own
// timeout.
func TestParseConflictsCtx_StopsAGitThatHangsWhenTheCallerLeaves(t *testing.T) {
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte("#!/bin/sh\nexec sleep 60\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := ParseConflictsCtx(ctx, t.TempDir())
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("ParseConflictsCtx over a hanging git = %v, want context.DeadlineExceeded", err)
	}
	if el := time.Since(start); el > 5*time.Second {
		t.Fatalf("the listing returned after %s, want soon after its caller left", el)
	}
}

// AppendConflictFilesJSON writes what encoding/json writes, byte for byte,
// and ConflictFilesJSONLen bytes: for every byte alone and for files whose
// hunks are parsed from random conflicted content weighted toward what the
// encoder escapes.
func TestAppendConflictFilesJSON_IsTheEncodersOutput(t *testing.T) {
	check := func(files []ConflictFile) {
		t.Helper()
		want, err := json.Marshal(files)
		if err != nil {
			t.Fatal(err)
		}
		got := AppendConflictFilesJSON(nil, files)
		if string(got) != string(want) {
			t.Fatalf("AppendConflictFilesJSON wrote\n%q\nencoding/json wrote\n%q", got, want)
		}
		if n := ConflictFilesJSONLen(files); n != int64(len(want)) {
			t.Fatalf("ConflictFilesJSONLen = %d, encoding/json wrote %d bytes", n, len(want))
		}
	}
	check(nil)
	check([]ConflictFile{})
	for b := range 256 {
		check([]ConflictFile{{Path: string([]byte{byte(b)}), Content: string([]byte{byte(b), 'x', byte(b)}), ReadErr: string([]byte{byte(b)})}})
	}
	seed := uint64(time.Now().UnixNano())
	t.Logf("seed %d", seed)
	r := mrand.New(mrand.NewPCG(seed, 2))
	for range 300 {
		var files []ConflictFile
		for range 1 + r.IntN(4) {
			var content strings.Builder
			for range r.IntN(5) {
				content.WriteString(randomJSONText(r, r.IntN(4)) + "\n")
				content.WriteString("<<<<<<<" + []string{"", " HEAD", " " + randomJSONText(r, 3)}[r.IntN(3)] + "\n")
				for range r.IntN(3) {
					content.WriteString(randomJSONText(r, r.IntN(8)) + "\n")
				}
				if r.IntN(2) == 0 {
					content.WriteString("||||||| base\n" + randomJSONText(r, r.IntN(5)) + "\n")
				}
				content.WriteString("=======\n")
				for range r.IntN(3) {
					content.WriteString(randomJSONText(r, r.IntN(8)) + "\n")
				}
				content.WriteString(">>>>>>>" + []string{"", " feature", " " + randomJSONText(r, 3)}[r.IntN(3)] + "\n")
			}
			f := ConflictFile{Path: randomJSONText(r, 1+r.IntN(6)), Content: content.String()}
			f.Hunks = parseConflictHunks(f.Content)
			if r.IntN(4) == 0 {
				f = ConflictFile{Path: f.Path, ReadErr: randomJSONText(r, 1+r.IntN(20))}
			}
			files = append(files, f)
		}
		check(files)
	}
}

// A built listing holds no more than its bound: with contents one byte past
// a size class (32769 bytes take 40960), the live heap the listing keeps —
// measured after a collection, the listing alive — stays within
// ITERION_MERGE_CONFLICT_MAX_TOTAL_MB, which charges what the allocator
// takes, not the bytes read.
func TestParseConflicts_HoldsWithinItsBoundOnceBuilt(t *testing.T) {
	t.Setenv(EnvConflictMaxFileMB, "1")
	t.Setenv(EnvConflictMaxTotalMB, "4")
	var names []string
	for i := range 4<<20/32769 + 50 {
		names = append(names, fmt.Sprintf("s%03d.txt", i))
	}
	dir := multiConflictRepoNested(t, names)
	content := []byte(strings.Repeat("a", 32769))
	for _, n := range names {
		if err := os.WriteFile(filepath.Join(dir, n), content, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	var before, after goruntime.MemStats
	goruntime.GC()
	goruntime.ReadMemStats(&before)
	det, err := ParseConflicts(dir)
	if err != nil {
		t.Fatalf("ParseConflicts: %v", err)
	}
	goruntime.GC()
	goruntime.ReadMemStats(&after)
	shown := 0
	for _, f := range det.Files {
		if f.ReadErr == "" {
			shown++
		}
	}
	live := int64(after.HeapAlloc) - int64(before.HeapAlloc)
	t.Logf("%d of %d files shown; the listing holds %d bytes (%.2f MiB) for a 4 MiB bound", shown, len(det.Files), live, float64(live)/(1<<20))
	if shown == 0 || live > 4<<20 {
		t.Fatalf("%d files shown, %d bytes held: want some shown and at most the 4 MiB bound held", shown, live)
	}
	goruntime.KeepAlive(det)
}
