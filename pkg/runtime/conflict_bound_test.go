package runtime

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	mrand "math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/internal/gittest"
)

// baseLinkConflictRepo leaves an unmerged p whose merge base recorded it as
// a symbolic link (stage 1), in a repository with core.symlinks=false like
// the server's merge clone: theirs made p a regular file, and ours either
// made it a regular file too (stage 2) or deleted it (no stage 2).
func baseLinkConflictRepo(t *testing.T, oursDeletes bool) (dir string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}
	dir = t.TempDir()
	run := func(args ...string) string {
		t.Helper()
		return gittest.Run(t, dir, args...)
	}
	p := filepath.Join(dir, "p")
	regular := func(content string) {
		t.Helper()
		run("rm", "-q", "--cached", "p")
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		run("add", "p")
	}
	run("init", "-q", "-b", "main")
	run("config", "core.symlinks", "false")
	if err := os.WriteFile(p, []byte("../outside"), 0o644); err != nil {
		t.Fatal(err)
	}
	blob := strings.TrimSpace(run("hash-object", "-w", "p"))
	run("update-index", "--add", "--cacheinfo", "120000,"+blob+",p")
	run("commit", "-qm", "base")
	run("checkout", "-qb", "feature")
	regular("feature\n")
	run("commit", "-qm", "feature")
	run("checkout", "-q", "main")
	if oursDeletes {
		run("rm", "-q", "p")
	} else {
		regular("main\n")
	}
	run("commit", "-qm", "main")
	_, _ = gittest.Try(dir, "merge", "--squash", "feature")
	if out := run("ls-files", "-u"); !strings.Contains(out, "120000") {
		t.Fatalf("fixture: the index holds no base link:\n%s", out)
	}
	return dir
}

// A conflicted path whose merge base recorded a symbolic link is neither
// shown nor resolved, whatever ours did: with ours deleted, `git add` under
// core.symlinks=false would stage the resolution as a link (mode 120000)
// whose target is the resolved text; the index keeps the path unmerged.
func TestConflictFiles_ABaseLinkRefusesTheConflict(t *testing.T) {
	for _, oursDeletes := range []bool{true, false} {
		t.Run(map[bool]string{true: "ours-deleted", false: "both-regular"}[oursDeletes], func(t *testing.T) {
			dir := baseLinkConflictRepo(t, oursDeletes)
			det, err := ParseConflicts(dir)
			if err != nil {
				t.Fatalf("ParseConflicts: %v", err)
			}
			if len(det.Files) != 1 || det.Files[0].Content != "" || !strings.Contains(det.Files[0].ReadErr, "symbolic link") {
				t.Errorf("Files = %+v, want p refused as a symbolic link, showing nothing", det.Files)
			}
			if err := StageResolvedFile(dir, "p", "resolved\n"); err == nil || !strings.Contains(err.Error(), "symbolic link") {
				t.Errorf("StageResolvedFile = %v, want the refusal of a symbolic link", err)
			}
			if staged := gittest.Run(t, dir, "ls-files", "-s", "p"); !strings.Contains(staged, "\t") || strings.Contains(staged, " 0\tp") {
				t.Fatalf("the index resolved p: %q", staged)
			}
		})
	}
}

// A conflicted path reached through a directory that is a symbolic link to
// another directory of the repository (.git) is neither read nor written:
// os.Root keeps the path inside the repository, and the walk keeps it off
// the link.
func TestConflictFiles_RefuseALinkedParentInsideTheRepository(t *testing.T) {
	dir := regularConflictRepo(t, "d/f.txt")
	if err := os.Rename(filepath.Join(dir, "d"), filepath.Join(t.TempDir(), "d")); err != nil {
		t.Fatal(err)
	}
	canary := filepath.Join(dir, ".git", "f.txt")
	const content = "GIT-DIRECTORY-CONTENT\n"
	if err := os.WriteFile(canary, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(".git", filepath.Join(dir, "d")); err != nil {
		t.Fatal(err)
	}
	det, err := ParseConflicts(dir)
	if err != nil {
		t.Fatalf("ParseConflicts: %v", err)
	}
	if len(det.Files) != 1 || det.Files[0].Path != "d/f.txt" {
		t.Fatalf("Files = %+v, want d/f.txt", det.Files)
	}
	if f := det.Files[0]; strings.Contains(f.Content, strings.TrimSpace(content)) || !strings.Contains(f.ReadErr, "symbolic link") {
		t.Errorf("conflict = %+v, want the refusal of a linked parent, reading nothing", f)
	}
	if err := StageResolvedFile(dir, "d/f.txt", "WRITTEN-THROUGH-THE-LINK\n"); err == nil || !strings.Contains(err.Error(), "symbolic link") {
		t.Errorf("StageResolvedFile = %v, want the refusal of a linked parent", err)
	}
	if after, _ := os.ReadFile(canary); string(after) != content {
		t.Fatalf("the file under .git now holds %q", after)
	}
}

// A conflicted file that has another name (a hard link to a file of .git)
// is neither read nor written.
func TestConflictFiles_RefuseAHardLinkedFile(t *testing.T) {
	if goruntime.GOOS == "windows" {
		t.Skip("the platform's file info carries no link count")
	}
	dir := regularConflictRepo(t, "f.txt")
	canary := filepath.Join(dir, ".git", "canary")
	const content = "GIT-DIRECTORY-CONTENT\n"
	if err := os.WriteFile(canary, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "f.txt")
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(canary, p); err != nil {
		t.Fatal(err)
	}
	det, err := ParseConflicts(dir)
	if err != nil {
		t.Fatalf("ParseConflicts: %v", err)
	}
	if len(det.Files) != 1 {
		t.Fatalf("Files = %+v, want f.txt", det.Files)
	}
	if f := det.Files[0]; strings.Contains(f.Content, strings.TrimSpace(content)) || !strings.Contains(f.ReadErr, "hard links") {
		t.Errorf("conflict = %+v, want the refusal of a hard-linked file, reading nothing", f)
	}
	if err := StageResolvedFile(dir, "f.txt", "WRITTEN-THROUGH-THE-LINK\n"); err == nil || !strings.Contains(err.Error(), "hard links") {
		t.Errorf("StageResolvedFile = %v, want the refusal of a hard-linked file", err)
	}
	if after, _ := os.ReadFile(canary); string(after) != content {
		t.Fatalf("the file under .git now holds %q", after)
	}
}

// multiConflictRepo leaves a content conflict on each regular file of
// names.
func multiConflictRepo(t *testing.T, names ...string) (dir string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}
	dir = t.TempDir()
	run := func(args ...string) {
		t.Helper()
		gittest.Run(t, dir, args...)
	}
	write := func(content string) {
		t.Helper()
		for _, n := range names {
			if err := os.WriteFile(filepath.Join(dir, n), []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	run("init", "-q", "-b", "main")
	write("base\n")
	run("add", ".")
	run("commit", "-qm", "base")
	run("checkout", "-qb", "feature")
	write("feature\n")
	run("commit", "-qam", "feature")
	run("checkout", "-q", "main")
	write("main\n")
	run("commit", "-qam", "main")
	_, _ = gittest.Try(dir, "merge", "--squash", "feature")
	return dir
}

// randomText is n bytes of base64 text drawn from crypto/rand: content no
// reader compresses or shares.
func randomText(t *testing.T, n int) []byte {
	t.Helper()
	raw := make([]byte, n)
	if _, err := rand.Read(raw); err != nil {
		t.Fatal(err)
	}
	out := make([]byte, base64.StdEncoding.EncodedLen(n))
	base64.StdEncoding.Encode(out, raw)
	return out[:n]
}

// The conflict listing reads at most the bound of one file of a conflicted
// file: a file of 40 MiB of random content under a 1 MiB bound is refused
// with the variable that raises it, and the listing allocates less than the
// file's size, which reading it whole would allocate at least; a file of
// exactly the bound is read whole.
func TestParseConflicts_ReadsAtMostTheBoundOfOneFile(t *testing.T) {
	t.Setenv(EnvConflictMaxFileMB, "1")
	t.Setenv(EnvConflictMaxTotalMB, "64")
	dir := multiConflictRepo(t, "big.txt", "fit.txt")
	const bigSize = 40 << 20
	if err := os.WriteFile(filepath.Join(dir, "big.txt"), randomText(t, bigSize), 0o644); err != nil {
		t.Fatal(err)
	}
	fit := randomText(t, 1<<20)
	if err := os.WriteFile(filepath.Join(dir, "fit.txt"), fit, 0o644); err != nil {
		t.Fatal(err)
	}
	var before, after goruntime.MemStats
	goruntime.GC()
	goruntime.ReadMemStats(&before)
	det, err := ParseConflicts(dir)
	goruntime.ReadMemStats(&after)
	if err != nil {
		t.Fatalf("ParseConflicts: %v", err)
	}
	if len(det.Files) != 2 || det.Files[0].Path != "big.txt" || det.Files[1].Path != "fit.txt" {
		t.Fatalf("Files = %d entries, want big.txt and fit.txt", len(det.Files))
	}
	big := det.Files[0]
	if big.Content != "" || !strings.Contains(big.ReadErr, EnvConflictMaxFileMB) {
		t.Errorf("big.txt: %d bytes of content, read_err %q; want a refusal naming %s", len(big.Content), big.ReadErr, EnvConflictMaxFileMB)
	}
	if got := det.Files[1]; got.ReadErr != "" || got.Content != string(fit) {
		t.Errorf("fit.txt: %d bytes, read_err %q; want its %d bytes", len(got.Content), got.ReadErr, len(fit))
	}
	if alloc := after.TotalAlloc - before.TotalAlloc; alloc >= bigSize {
		t.Errorf("the listing allocated %d MiB for a %d MiB file under a 1 MiB bound", alloc>>20, bigSize>>20)
	}
}

// The conflict listing reads at most the bound of the whole listing: once
// the files listed first have used it, the next is refused with the
// variable that raises it.
func TestParseConflicts_ReadsAtMostTheBoundOfTheListing(t *testing.T) {
	t.Setenv(EnvConflictMaxTotalMB, "1")
	dir := multiConflictRepo(t, "a.txt", "b.txt")
	for _, n := range []string{"a.txt", "b.txt"} {
		if err := os.WriteFile(filepath.Join(dir, n), randomText(t, 600<<10), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	det, err := ParseConflicts(dir)
	if err != nil {
		t.Fatalf("ParseConflicts: %v", err)
	}
	if len(det.Files) != 2 {
		t.Fatalf("Files = %d entries, want a.txt and b.txt", len(det.Files))
	}
	if a := det.Files[0]; a.Path != "a.txt" || a.ReadErr != "" || len(a.Content) != 600<<10 {
		t.Errorf("a.txt: path %q, %d bytes, read_err %q; want its content", a.Path, len(a.Content), a.ReadErr)
	}
	if b := det.Files[1]; b.Path != "b.txt" || b.Content != "" || !strings.Contains(b.ReadErr, EnvConflictMaxTotalMB) {
		t.Errorf("b.txt: path %q, %d bytes, read_err %q; want a refusal naming %s", b.Path, len(b.Content), b.ReadErr, EnvConflictMaxTotalMB)
	}
}

// A bound that is no positive whole number of MiB fails the listing with
// the variable's name, never a silent default.
func TestParseConflicts_RefusesAMalformedBound(t *testing.T) {
	dir := multiConflictRepo(t, "a.txt")
	for _, env := range []string{EnvConflictMaxFileMB, EnvConflictMaxTotalMB} {
		for _, raw := range []string{"0", "-1", "8MiB", "x"} {
			t.Run(env+"="+raw, func(t *testing.T) {
				t.Setenv(env, raw)
				if _, err := ParseConflicts(dir); err == nil || !strings.Contains(err.Error(), env) {
					t.Fatalf("ParseConflicts = %v, want an error naming %s", err, env)
				}
			})
		}
	}
}

// randomJSONText draws n runes from an alphabet weighted toward what
// encoding/json escapes: controls, quotes and backslashes, HTML characters,
// U+2028/U+2029, multi-byte runes and invalid UTF-8 bytes.
func randomJSONText(r *mrand.Rand, n int) string {
	pieces := []string{"a", "Z", "0", " ", "\x7f", "\"", "\\", "<", ">", "&", "\n", "\r", "\t", "\b", "\f", "\x00", "\x01", "\x1f",
		"é", "€", "😀", "\u2028", "\u2029", "\xff", "\xc3", "\xe2\x82", "=======", "<<<<<<< ", ">>>>>>> ", "|||||||"}
	var b strings.Builder
	for range n {
		b.WriteString(pieces[r.IntN(len(pieces))])
	}
	return b.String()
}

// conflictFileJSONLen is the length encoding/json gives a ConflictFile, for
// every byte alone, for random strings weighted toward what it escapes, and
// for files whose hunks are parsed from random conflicted content (labels,
// diff3 bases, context, empty sides, refusals).
func TestConflictFileJSONLen_IsTheEncodedLength(t *testing.T) {
	check := func(f ConflictFile) {
		t.Helper()
		enc, err := json.Marshal(f)
		if err != nil {
			t.Fatal(err)
		}
		if got := conflictFileJSONLen(f); got != int64(len(enc)) {
			t.Fatalf("conflictFileJSONLen = %d, encoding/json wrote %d bytes for %q", got, len(enc), enc)
		}
	}
	for b := range 256 {
		check(ConflictFile{Path: string([]byte{byte(b)}), Content: string([]byte{byte(b), 'x', byte(b)})})
	}
	seed := uint64(time.Now().UnixNano())
	t.Logf("seed %d", seed)
	r := mrand.New(mrand.NewPCG(seed, 1))
	for range 400 {
		var content strings.Builder
		for range r.IntN(6) {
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
		content.WriteString(randomJSONText(r, r.IntN(6)))
		f := ConflictFile{Path: randomJSONText(r, 1+r.IntN(6)), Content: content.String()}
		f.Hunks = parseConflictHunks(f.Content)
		check(f)
		check(ConflictFile{Path: f.Path, ReadErr: randomJSONText(r, 1+r.IntN(20))})
		if len(f.Hunks) > 0 {
			f.Hunks[0].OursLines, f.Hunks[0].TheirsLines = nil, []string{}
			check(f)
		}
	}
}

// amplifyingConflict is a conflicted file of about size bytes the listing
// would serve many times over: lines of '<' (six bytes each in the JSON)
// that every hunk repeats in its body and in its neighbours' context.
func amplifyingConflict(size int) []byte {
	long := "x" + strings.Repeat("<", 4095)
	block := "<<<<<<<\n=======\n" + long + "\n>>>>>>>\n"
	return []byte(strings.Repeat(block, size/len(block)))
}

// The conflict listing serves at most its JSON bound: two files that read
// under the bound but would serve many times it are listed with the
// refusal naming the variable, a small file listed before them keeps its
// content, and the encoded listing stays within the bound.
func TestParseConflicts_ServesAtMostTheBoundOfTheListing(t *testing.T) {
	t.Setenv(EnvConflictMaxTotalMB, "2")
	dir := multiConflictRepo(t, "a.txt", "b.txt", "c.txt")
	for _, n := range []string{"b.txt", "c.txt"} {
		if err := os.WriteFile(filepath.Join(dir, n), amplifyingConflict(1<<20), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	det, err := ParseConflicts(dir)
	if err != nil {
		t.Fatalf("ParseConflicts: %v", err)
	}
	enc, err := json.Marshal(det)
	if err != nil {
		t.Fatal(err)
	}
	if len(enc) > 2<<20+64 {
		t.Errorf("the listing encodes to %d bytes, over its 2 MiB bound", len(enc))
	}
	if len(det.Files) != 3 || det.Files[0].Path != "a.txt" || det.Files[0].ReadErr != "" || len(det.Files[0].Hunks) != 1 {
		t.Fatalf("Files = %d entries (first %+v), want a.txt shown, then b.txt and c.txt", len(det.Files), det.Files[0])
	}
	for _, f := range det.Files[1:] {
		if f.Content != "" || len(f.Hunks) != 0 || !strings.Contains(f.ReadErr, EnvConflictMaxTotalMB) {
			t.Errorf("%s: %d bytes, %d hunks, read_err %q; want a refusal naming %s", f.Path, len(f.Content), len(f.Hunks), f.ReadErr, EnvConflictMaxTotalMB)
		}
	}
}

// A listing whose entries, refusals included, exceed the JSON bound fails
// with the variable's name: the number of conflicted paths does not grow
// the response past it.
func TestParseConflicts_FailsWhenItsRefusalsExceedTheBound(t *testing.T) {
	t.Setenv(EnvConflictMaxTotalMB, "1")
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}
	// A '<' costs six bytes in the JSON: 300 paths of 800 of them serve
	// about 1.4 MiB in their path fields alone.
	seg := strings.Repeat("<", 200)
	var names []string
	for i := range 300 {
		names = append(names, fmt.Sprintf("%s/%s/%s/%s/f%04d", seg, seg, seg, seg, i))
	}
	dir := multiConflictRepoNested(t, names)
	_, err := ParseConflicts(dir)
	if err == nil || !strings.Contains(err.Error(), EnvConflictMaxTotalMB) {
		t.Fatalf("ParseConflicts = %v, want an error naming %s", err, EnvConflictMaxTotalMB)
	}
}

// multiConflictRepoNested is multiConflictRepo for paths under directories.
func multiConflictRepoNested(t *testing.T, names []string) (dir string) {
	t.Helper()
	dir = t.TempDir()
	write := func(content string) {
		t.Helper()
		for _, n := range names {
			p := filepath.Join(dir, filepath.FromSlash(n))
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	gittest.Run(t, dir, "init", "-q", "-b", "main")
	write("base\n")
	gittest.Run(t, dir, "add", ".")
	gittest.Run(t, dir, "commit", "-qm", "base")
	gittest.Run(t, dir, "checkout", "-qb", "feature")
	write("feature\n")
	gittest.Run(t, dir, "commit", "-qam", "feature")
	gittest.Run(t, dir, "checkout", "-q", "main")
	write("main\n")
	gittest.Run(t, dir, "commit", "-qam", "main")
	_, _ = gittest.Try(dir, "merge", "--squash", "feature")
	return dir
}
