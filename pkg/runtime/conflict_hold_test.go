package runtime

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/internal/gittest"
)

// conflictPathWalk is what opening one conflicted path allocates and drops
// at once — its directories' handles and stats, the file's, its record's
// share of the growing slices — measured at about 1.7 KiB plus 0.7 KiB per
// parent directory (TestParseConflicts_AllocatesWithinItsHold logs it),
// rounded up.
func conflictPathWalk(path string) int64 {
	return 2048 + 1024*int64(strings.Count(path, "/"))
}

// listingAllocation runs ParseConflicts on dir and returns its result, the
// bytes it allocated (TotalAlloc, every allocation counted, freed or not)
// and the length of its encoded listing.
func listingAllocation(t *testing.T, dir string) (ConflictDetail, uint64, int) {
	t.Helper()
	var before, after goruntime.MemStats
	goruntime.GC()
	goruntime.ReadMemStats(&before)
	det, err := ParseConflicts(dir)
	goruntime.ReadMemStats(&after)
	if err != nil {
		t.Fatalf("ParseConflicts: %v", err)
	}
	enc, err := json.Marshal(det)
	if err != nil {
		t.Fatal(err)
	}
	return det, after.TotalAlloc - before.TotalAlloc, len(enc)
}

// writeConflicted replaces each conflicted file's worktree content.
func writeConflicted(t *testing.T, dir string, contents map[string][]byte) {
	t.Helper()
	for name, c := range contents {
		if err := os.WriteFile(filepath.Join(dir, filepath.FromSlash(name)), c, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// oneRegionOf is a conflicted file whose single region holds n lines of
// line on our side.
func oneRegionOf(line string, n int) []byte {
	return []byte("<<<<<<< HEAD\n" + strings.Repeat(line+"\n", n) + "=======\ntheirs\n>>>>>>> feature\n")
}

// A conflict listing allocates at most what its bounds hold
// (conflictListingHold: the listing's budget, the file buffer, the git call)
// and the transient walk of each path it opens (conflictPathWalk), and
// serves at most its budget, whatever the conflicted files are: a file
// that reads under the bound of one file but would cost far more than the
// listing's budget is measured and refused before it is parsed; an accepted
// listing of empty lines holds one reference per line, none copied; mid-size
// files refused one after the other share one buffer; and every listed path
// is charged its records.
func TestParseConflicts_AllocatesWithinItsHold(t *testing.T) {
	cases := []struct {
		name            string
		fileMB, totalMB string
		files           func(n int) []string
		contents        func(t *testing.T, names []string) map[string][]byte
		check           func(t *testing.T, det ConflictDetail)
	}{{
		name: "a file of empty lines refused before it is parsed", fileMB: "8", totalMB: "16",
		files: func(int) []string { return []string{"big.txt"} },
		contents: func(t *testing.T, names []string) map[string][]byte {
			return map[string][]byte{names[0]: oneRegionOf("", 8<<20-64)}
		},
		check: func(t *testing.T, det ConflictDetail) {
			if f := det.Files[0]; f.Content != "" || !strings.Contains(f.ReadErr, EnvConflictMaxTotalMB) {
				t.Errorf("big.txt: %d bytes, read_err %q; want the refusal naming %s", len(f.Content), f.ReadErr, EnvConflictMaxTotalMB)
			}
		},
	}, {
		name: "an accepted listing of empty lines", fileMB: "4", totalMB: "16",
		files: func(int) []string { return []string{"lines.txt"} },
		contents: func(t *testing.T, names []string) map[string][]byte {
			return map[string][]byte{names[0]: oneRegionOf("", 700_000)}
		},
		check: func(t *testing.T, det ConflictDetail) {
			if f := det.Files[0]; f.ReadErr != "" || len(f.Hunks) != 1 || len(f.Hunks[0].OursLines) != 700_000 {
				t.Errorf("lines.txt: read_err %q, %d hunks; want its region of 700000 lines shown", f.ReadErr, len(f.Hunks))
			}
		},
	}, {
		name: "mid-size files refused one after the other", fileMB: "1", totalMB: "2",
		files: func(int) []string {
			var names []string
			for i := range 40 {
				names = append(names, fmt.Sprintf("f%02d.txt", i))
			}
			return names
		},
		contents: func(t *testing.T, names []string) map[string][]byte {
			out := map[string][]byte{}
			for _, n := range names {
				out[n] = randomText(t, 1<<20-16)
			}
			return out
		},
		check: func(t *testing.T, det ConflictDetail) {
			refused := 0
			for _, f := range det.Files {
				if f.ReadErr != "" {
					refused++
				}
			}
			if refused < 38 {
				t.Errorf("%d of the 40 files refused, want all but the one or two the budget holds", refused)
			}
		},
	}, {
		// A content one byte past a size class takes a whole extra page
		// (32769 bytes take 40960): the listing charges what the allocator
		// takes, not the bytes it reads.
		name: "contents just past a size class", fileMB: "1", totalMB: "4",
		files: func(int) []string {
			var names []string
			for i := range 4<<20/32769 + 50 {
				names = append(names, fmt.Sprintf("s%03d.txt", i))
			}
			return names
		},
		contents: func(t *testing.T, names []string) map[string][]byte {
			out := map[string][]byte{}
			for _, n := range names {
				out[n] = []byte(strings.Repeat("a", 32769))
			}
			return out
		},
		check: func(t *testing.T, det ConflictDetail) {
			shown := 0
			for _, f := range det.Files {
				if f.ReadErr == "" {
					shown++
				}
			}
			if shown == 0 || shown == len(det.Files) {
				t.Errorf("%d of %d files shown, want the budget to show some and refuse the rest", shown, len(det.Files))
			}
		},
	}, {
		name: "many paths under directories", fileMB: "1", totalMB: "16",
		files: func(int) []string {
			var names []string
			for i := range 1500 {
				names = append(names, fmt.Sprintf("d%d/e%d/f%04d.txt", i%7, i%5, i))
			}
			return names
		},
		check: func(t *testing.T, det ConflictDetail) {
			for _, f := range det.Files {
				if f.ReadErr != "" || len(f.Hunks) != 1 {
					t.Fatalf("%s: read_err %q, %d hunks; want every small conflict shown", f.Path, f.ReadErr, len(f.Hunks))
				}
			}
		},
	}, {
		name: "paths twelve directories deep", fileMB: "1", totalMB: "8",
		files: func(int) []string {
			var names []string
			for i := range 200 {
				names = append(names, fmt.Sprintf("%sf%03d.txt", strings.Repeat("a/", 12), i))
			}
			return names
		},
	}}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv(EnvConflictMaxFileMB, c.fileMB)
			t.Setenv(EnvConflictMaxTotalMB, c.totalMB)
			names := c.files(0)
			dir := multiConflictRepoNested(t, names)
			if c.contents != nil {
				writeConflicted(t, dir, c.contents(t, names))
			}
			det, alloc, served := listingAllocation(t, dir)
			if len(det.Files) != len(names) {
				t.Fatalf("%d entries, want %d", len(det.Files), len(names))
			}
			maxFile, maxTotal, err := conflictBounds()
			if err != nil {
				t.Fatal(err)
			}
			hold := conflictListingHold(maxFile, maxTotal)
			for _, n := range names {
				hold += conflictPathWalk(n)
			}
			t.Logf("allocated %d bytes (%.0f per path), served %d, hold and walks %d", alloc, float64(alloc)/float64(len(names)), served, hold)
			if alloc > uint64(hold) {
				t.Errorf("the listing allocated %d bytes, past the %d its bounds hold and its paths' walks drop", alloc, hold)
			}
			if int64(served) > maxTotal+64 {
				t.Errorf("the listing encodes to %d bytes, past its %d budget", served, maxTotal)
			}
			if c.check != nil {
				c.check(t, det)
			}
		})
	}
}

// Every path the listing reserved is listed: once shown files have used
// the budget, the next ones are refused, never the whole listing failed.
func TestParseConflicts_ListsEveryPathItReserved(t *testing.T) {
	t.Setenv(EnvConflictMaxTotalMB, "1")
	var names []string
	for i := range 60 {
		names = append(names, fmt.Sprintf("b%02d.txt", i))
	}
	dir := multiConflictRepoNested(t, append([]string{"a.txt"}, names...))
	contents := map[string][]byte{"a.txt": randomText(t, 700<<10)}
	for _, n := range names {
		contents[n] = randomText(t, 8<<10)
	}
	writeConflicted(t, dir, contents)
	det, _, served := listingAllocation(t, dir)
	if len(det.Files) != 61 || det.Files[0].ReadErr != "" {
		t.Fatalf("%d entries (first %q, read_err %q), want a.txt shown and its 60 neighbours listed", len(det.Files), det.Files[0].Path, det.Files[0].ReadErr)
	}
	refused := 0
	for _, f := range det.Files[1:] {
		if f.ReadErr != "" {
			if !strings.Contains(f.ReadErr, EnvConflictMaxTotalMB) {
				t.Errorf("%s: read_err %q, want the listing's bound named", f.Path, f.ReadErr)
			}
			refused++
		}
	}
	if refused == 0 {
		t.Fatal("no file refused: the fixture does not reach the bound")
	}
	if served > 1<<20+64 {
		t.Errorf("the listing encodes to %d bytes, past its 1 MiB", served)
	}
}

// globConflictRepo leaves, with core.symlinks=false like the server's
// merge clone, three unmerged paths: name (a regular conflict), l (a link
// at the merge base that ours deleted and theirs made a regular file) and
// m.txt (a regular conflict).
func globConflictRepo(t *testing.T, name string) (dir string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}
	dir = t.TempDir()
	run := func(args ...string) string {
		t.Helper()
		return gittest.Run(t, dir, args...)
	}
	write := func(n, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, n), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	run("init", "-q", "-b", "main")
	run("config", "core.symlinks", "false")
	write("l", "../outside")
	blob := strings.TrimSpace(run("hash-object", "-w", "l"))
	run("update-index", "--add", "--cacheinfo", "120000,"+blob+",l")
	write(name, "base\n")
	write("m.txt", "base\n")
	run("add", ":(literal)"+name, "m.txt")
	run("commit", "-qm", "base")
	run("checkout", "-qb", "feature")
	run("rm", "-q", "--cached", "l")
	write("l", "/etc/elsewhere")
	write(name, "feature\n")
	write("m.txt", "feature\n")
	run("add", "l", ":(literal)"+name, "m.txt")
	run("commit", "-qm", "feature")
	run("checkout", "-q", "main")
	run("rm", "-q", "l")
	write(name, "main\n")
	write("m.txt", "main\n")
	run("add", ":(literal)"+name, "m.txt")
	run("commit", "-qm", "main")
	_, _ = gittest.Try(dir, "merge", "--squash", "feature")
	return dir
}

// Resolving a conflicted file whose name is a pathspec pattern stages that
// file alone: the link the listing refused and the other conflict stay
// unmerged.
func TestStageResolvedFile_StagesOnlyItsOwnPath(t *testing.T) {
	for _, name := range []string{"?", "*", "[lm]*"} {
		t.Run(name, func(t *testing.T) {
			dir := globConflictRepo(t, name)
			if err := StageResolvedFile(dir, name, "resolved\n"); err != nil {
				t.Fatalf("StageResolvedFile(%q): %v", name, err)
			}
			staged := gittest.Run(t, dir, "ls-files", "-s")
			for _, rec := range strings.Split(strings.TrimSpace(staged), "\n") {
				mode, path, _ := indexRecord(rec)
				fields := strings.Fields(rec)
				if path != name && len(fields) >= 3 && fields[2] == "0" {
					t.Errorf("resolving %q staged %s (mode %s):\n%s", name, path, mode, staged)
				}
			}
			if !strings.Contains(staged, " 0\t"+name+"\n") && !strings.HasSuffix(staged, " 0\t"+name) {
				t.Errorf("%q is not staged:\n%s", name, staged)
			}
		})
	}
}

// A refusal names the conflicted path as the repository does, never the
// server's path of the clone: a parent component that is a regular file
// fails os.Root with the clone's absolute path, which the listing and the
// resolution both leave out.
func TestConflictRefusals_NameNoServerPath(t *testing.T) {
	dir := regularConflictRepo(t, "d/f.txt")
	if err := os.Rename(filepath.Join(dir, "d"), filepath.Join(t.TempDir(), "d")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "d"), []byte("a file where a directory was\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	det, err := ParseConflicts(dir)
	if err != nil {
		t.Fatalf("ParseConflicts: %v", err)
	}
	if len(det.Files) != 1 {
		t.Fatalf("Files = %+v, want d/f.txt", det.Files)
	}
	if f := det.Files[0]; f.ReadErr == "" || strings.Contains(f.ReadErr, dir) || !strings.HasPrefix(f.ReadErr, "d/f.txt ") {
		t.Errorf("read_err = %q, want the refusal of d/f.txt with no server path (%s)", f.ReadErr, dir)
	}
	err = StageResolvedFile(dir, "d/f.txt", "resolved\n")
	if err == nil || strings.Contains(err.Error(), dir) {
		t.Errorf("StageResolvedFile = %v, want a refusal with no server path (%s)", err, dir)
	}
}

// What one listing takes under the default bounds is what the operator
// doc states: a 57 MiB hold, 32 MiB of files JSON.
func TestConflictListingBounds_Defaults(t *testing.T) {
	t.Setenv(EnvConflictMaxFileMB, "")
	t.Setenv(EnvConflictMaxTotalMB, "")
	b, err := ConflictListingBounds()
	if err != nil || b.Hold>>20 != 57 || b.FilesJSON != 32<<20 {
		t.Fatalf("ConflictListingBounds() = %+v (hold %d MiB), %v; want a 57 MiB hold and 32 MiB of files JSON", b, b.Hold>>20, err)
	}
}

// A bound past maxConflictBoundMB (1 TiB) fails naming its variable: the
// weights a server builds from the bounds stay positive int64s.
func TestConflictBounds_RefuseAValuePastTheCap(t *testing.T) {
	for _, env := range []string{EnvConflictMaxFileMB, EnvConflictMaxTotalMB} {
		t.Run(env, func(t *testing.T) {
			t.Setenv(env, strconv.Itoa(maxConflictBoundMB+1))
			if _, err := ConflictListingBounds(); err == nil || !strings.Contains(err.Error(), env) {
				t.Fatalf("ConflictListingBounds() = %v, want an error naming %s", err, env)
			}
			t.Setenv(env, strconv.Itoa(maxConflictBoundMB))
			b, err := ConflictListingBounds()
			if err != nil || b.Hold <= 0 || b.FilesJSON <= 0 || b.Hold > math.MaxInt64/16 {
				t.Fatalf("at the cap: %+v, %v; want positive sizes far inside an int64", b, err)
			}
		})
	}
}

// A contract file whose name is a pathspec pattern is re-judged as itself:
// the verdict names "?", which as a pattern also matches "a", and a
// resolution leaving it as judged lands.
func TestFinalizeConflictMerge_JudgesAContractNamedLikeAPattern(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}
	dir := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		gittest.Run(t, dir, args...)
	}
	write := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	run("init", "-q", "-b", "main")
	run("config", "user.email", "t@t.t")
	run("config", "user.name", "t")
	run("config", "commit.gpgsign", "false")
	write("file.txt", "alpha\nbravo\ncharlie\n")
	write("?", "the contract\n")
	write("a", "another one-letter file\n")
	run("add", "-A")
	run("commit", "-qm", "base")
	judged := gittest.Run(t, dir, "rev-parse", "HEAD")
	run("checkout", "-qb", "feature")
	write("file.txt", "alpha\nBRAVO-FEATURE\ncharlie\n")
	run("commit", "-qam", "feat")
	run("checkout", "-q", "main")
	write("file.txt", "alpha\nbravo-main\ncharlie\n")
	run("commit", "-qam", "main-change")
	_, _ = gittest.Try(dir, "merge", "--squash", "feature")
	if err := StageResolvedFile(dir, "file.txt", "alpha\nresolved\ncharlie\n"); err != nil {
		t.Fatalf("StageResolvedFile: %v", err)
	}
	verdict := &LandingVerdict{JudgedHead: judged,
		JudgedTree: `{"table":{"?":{"w":"file:y","i":"y","t":"H","f":"unspecified"}},"rest":{"count":0,"digest":"x"}}`}
	if _, err := FinalizeConflictMerge(dir, "resolved squash", verdict); err != nil {
		t.Fatalf("a resolution leaving the contract \"?\" as judged was refused: %v", err)
	}
}
