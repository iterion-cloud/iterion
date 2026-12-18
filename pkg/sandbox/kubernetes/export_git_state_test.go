package kubernetes

import (
	"archive/tar"
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/internal/gittest"
	gitlib "github.com/iterion-cloud/iterion/pkg/git"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/sandbox"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// exportTreeArchive archives root the way the in-pod `tar -C <ws> -cf - .`
// does: members named "./<rel>", directories before their children. The
// in-pod excludes are not applied: what the host must not receive, the host
// drops.
func exportTreeArchive(t *testing.T, root string) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil || rel == "." {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		hdr, err := tar.FileInfoHeader(info, "")
		if err != nil {
			return err
		}
		hdr.Name = "./" + filepath.ToSlash(rel)
		if d.IsDir() {
			hdr.Name += "/"
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		if hdr.Typeflag == tar.TypeReg {
			f, err := os.Open(path) // #nosec G304 -- the test's own fixture
			if err != nil {
				return err
			}
			defer f.Close()
			_, err = io.Copy(tw, f)
			return err
		}
		return nil
	})
	if err != nil {
		t.Fatalf("archive %s: %v", root, err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// exportCopyTree copies the host clone into the pod's workspace, the way
// populateWorkspace does (plain files and directories).
func exportCopyTree(t *testing.T, src, dst string) {
	t.Helper()
	err := filepath.WalkDir(src, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		body, err := os.ReadFile(path) // #nosec G304 -- the test's own fixture
		if err != nil {
			return err
		}
		return os.WriteFile(target, body, 0o644)
	})
	if err != nil {
		t.Fatalf("copy %s to %s: %v", src, dst, err)
	}
}

// exportLoggedRun is a Run wired to extract into host, its warnings kept.
func exportLoggedRun(host string) (*Run, *strings.Builder) {
	var sink strings.Builder
	return &Run{driver: &Driver{logger: iterlog.New(iterlog.LevelWarn, &sink)}, info: sandbox.RunInfo{WorkspacePath: host}}, &sink
}

// exportStateHost is a host clone with one commit of notes.txt, and a pod
// workspace copied from it.
func exportStateHost(t *testing.T) (host, pod, base string) {
	t.Helper()
	root := t.TempDir()
	host, pod = filepath.Join(root, "clone"), filepath.Join(root, "pod")
	if err := os.MkdirAll(host, 0o755); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, host, "init", "-q")
	writeFile(t, filepath.Join(host, "notes.txt"), "base\n")
	gittest.Run(t, host, "add", "notes.txt")
	gittest.Run(t, host, "commit", "-q", "-m", "base")
	base = strings.TrimSpace(gittest.Run(t, host, "rev-parse", "HEAD"))
	exportCopyTree(t, host, pod)
	return host, pod, base
}

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// A replace ref the pod's archive carries — loose under refs/replace, or
// packed into packed-refs — does not change what the host records for the
// banked commit: the Commits and Files panels (store.BuildRunGitMeta and the
// diffs PopulateRunDiffs keeps) show the commit's own content, the content a
// push of it delivers.
func TestExportGitState_AReplaceRefDoesNotChangeWhatTheHostRecords(t *testing.T) {
	for _, packed := range []bool{false, true} {
		t.Run(map[bool]string{false: "loose", true: "packed"}[packed], func(t *testing.T) {
			host, pod, base := exportStateHost(t)
			writeFile(t, filepath.Join(pod, "notes.txt"), "the run's change\n")
			gittest.Run(t, pod, "add", "notes.txt")
			gittest.Run(t, pod, "commit", "-q", "-m", "change")
			real := strings.TrimSpace(gittest.Run(t, pod, "rev-parse", "HEAD"))
			writeFile(t, filepath.Join(pod, "notes.txt"), "a different change\n")
			gittest.Run(t, pod, "add", "notes.txt")
			other := strings.TrimSpace(gittest.Run(t, pod, "commit-tree", "-p", base, "-m", "change",
				strings.TrimSpace(gittest.Run(t, pod, "write-tree"))))
			gittest.Run(t, pod, "replace", "-f", real, other)
			gittest.Run(t, pod, "reset", "-q", "--hard", real)
			if packed {
				gittest.Run(t, pod, "pack-refs", "--all")
			}

			// As ExportWorkspace does: the pod's refs arrive authoritative.
			if err := clearHostLooseRefs(filepath.Join(host, ".git")); err != nil {
				t.Fatal(err)
			}
			run, _ := exportLoggedRun(host)
			if _, err := run.extractExport(bytes.NewReader(exportTreeArchive(t, pod)), host); err != nil {
				t.Fatalf("extract: %v", err)
			}
			if got := strings.TrimSpace(gittest.Run(t, host, "show", real+":notes.txt")); got != "a different change" {
				t.Fatalf("control: plain git on the host reads %q — the replace ref did not arrive, the test proves nothing", got)
			}
			meta, err := store.BuildRunGitMeta(host, base)
			if err != nil {
				t.Fatalf("BuildRunGitMeta: %v", err)
			}
			if len(meta.Commits) != 1 || meta.Commits[0].SHA != real {
				t.Fatalf("recorded commits = %+v, want %s", meta.Commits, real)
			}
			store.PopulateRunDiffs(t.Context(), "run-replace", host, meta, nil)
			d, ok := meta.FileDiffs["notes.txt"]
			if !ok || d.After == nil || *d.After != "the run's change\n" {
				t.Fatalf("recorded diff of notes.txt shows %q, want the commit's own content", side(d.After))
			}
			commitDiff, err := gitlib.DiffOfCommit(host, real, "notes.txt")
			if err != nil || commitDiff.After == nil || *commitDiff.After != "the run's change\n" {
				t.Fatalf("DiffOfCommit(%s) shows %q (%v), want the commit's own content", real, side(commitDiff.After), err)
			}
		})
	}
}

// A run whose git splits the index (core.splitIndex) comes back readable:
// the index names its shared part, `sharedindex.<id>`, and the export
// carries that part with it.
func TestExportGitState_TakesBackASplitIndex(t *testing.T) {
	host, pod, _ := exportStateHost(t)
	gittest.Run(t, pod, "config", "core.splitIndex", "true")
	writeFile(t, filepath.Join(pod, "notes.txt"), "the run's change\n")
	gittest.Run(t, pod, "add", "notes.txt")
	gittest.Run(t, pod, "commit", "-q", "-m", "change")
	writeFile(t, filepath.Join(pod, "staged.txt"), "staged\n")
	gittest.Run(t, pod, "add", "staged.txt")
	if shared, _ := filepath.Glob(filepath.Join(pod, ".git", "sharedindex.*")); len(shared) == 0 {
		t.Fatal("control: the pod's git wrote no split index, the test proves nothing")
	}

	run, _ := exportLoggedRun(host)
	if _, err := run.extractExport(bytes.NewReader(exportTreeArchive(t, pod)), host); err != nil {
		t.Fatalf("extract: %v", err)
	}
	out, err := gittest.Try(host, "status", "--porcelain")
	if err != nil {
		t.Fatalf("git status on the exported clone: %v\n%s", err, out)
	}
	if !strings.Contains(out, "A  staged.txt") {
		t.Fatalf("git status on the exported clone = %q, want the staged file", out)
	}
	if _, err := gitlib.Status(host); err != nil {
		t.Fatalf("gitlib.Status on the exported clone: %v", err)
	}
}

// Only the shared part of a split index is taken by name: `sharedindex.`
// and an object id, 40 or 64 lowercase hex digits.
func TestSharedIndexFile_IsTheSharedIndexNameOnly(t *testing.T) {
	id40, id64 := strings.Repeat("ab", 20), strings.Repeat("0f", 32)
	for _, name := range []string{"sharedindex." + id40, "sharedindex." + id64} {
		if !sharedIndexFile(name) {
			t.Errorf("sharedIndexFile(%q) = false", name)
		}
	}
	for _, name := range []string{"sharedindex.", "sharedindex." + id40[:39], "sharedindex." + strings.ToUpper(id40),
		"sharedindex." + id40[:38] + "zz", "sharedindex." + id40 + "/x", "xsharedindex." + id40, "index"} {
		if sharedIndexFile(name) {
			t.Errorf("sharedIndexFile(%q) = true", name)
		}
	}
}

// What the run left of an operation in progress and a commit graph stay in
// the pod: a later commit on the host clone takes no parent the run chose,
// and git reads parents and trees from the commits themselves.
func TestExportGitState_LeavesOperationStateAndDerivedFilesInThePod(t *testing.T) {
	host, pod, base := exportStateHost(t)
	gittest.Run(t, pod, "commit", "-q", "--allow-empty", "-m", "side")
	side := strings.TrimSpace(gittest.Run(t, pod, "rev-parse", "HEAD"))
	gittest.Run(t, pod, "reset", "-q", "--hard", base)
	members := map[string]string{
		"ORIG_HEAD": side + "\n", "FETCH_HEAD": side + "\n", "MERGE_HEAD": side + "\n",
		"CHERRY_PICK_HEAD": side + "\n", "REVERT_HEAD": side + "\n", "AUTO_MERGE": side + "\n",
		"MERGE_MSG": "merge\n", "MERGE_MODE": "no-ff\n", "SQUASH_MSG": "squash\n", "COMMIT_EDITMSG": "change\n",
		"objects/info/commit-graph": "graph", "objects/info/commit-graphs/commit-graph-chain": "chain\n",
	}
	for rel, body := range members {
		path := filepath.Join(pod, ".git", filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		writeFile(t, path, body)
	}

	run, _ := exportLoggedRun(host)
	if _, err := run.extractExport(bytes.NewReader(exportTreeArchive(t, pod)), host); err != nil {
		t.Fatalf("extract: %v", err)
	}
	for rel, body := range members {
		// The host clone's own commit wrote its own COMMIT_EDITMSG: what
		// matters is that none holds the pod's bytes.
		if got, err := os.ReadFile(filepath.Join(host, ".git", filepath.FromSlash(rel))); err == nil && string(got) == body {
			t.Errorf(".git/%s from the pod's archive reached the host clone", rel)
		}
	}
	gittest.Run(t, host, "commit", "-q", "--allow-empty", "-m", "host commit")
	if parents := strings.Fields(gittest.Run(t, host, "rev-list", "--parents", "-n", "1", "HEAD")); len(parents) != 2 {
		t.Errorf("a host commit after the export has parents %v, want one", parents[1:])
	}
}

// A run that fetched with a depth comes back with its shallow list: the
// host clone walks the history the run left, down to the boundary its
// fetch drew, instead of failing on a parent it never received.
func TestExportGitState_TakesBackTheShallowListOfADepthFetch(t *testing.T) {
	host, pod, _ := exportStateHost(t)
	upstream := filepath.Join(filepath.Dir(host), "upstream")
	if err := os.MkdirAll(upstream, 0o755); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, upstream, "init", "-q")
	for _, msg := range []string{"one", "two", "three"} {
		writeFile(t, filepath.Join(upstream, "upstream.txt"), msg+"\n")
		gittest.Run(t, upstream, "add", "upstream.txt")
		gittest.Run(t, upstream, "commit", "-q", "-m", msg)
	}
	gittest.Run(t, pod, "fetch", "-q", "--depth=1", "file://"+filepath.ToSlash(upstream), "HEAD:refs/heads/shallow-work")
	gittest.Run(t, pod, "checkout", "-q", "shallow-work")
	writeFile(t, filepath.Join(pod, "upstream.txt"), "run\n")
	gittest.Run(t, pod, "commit", "-q", "-am", "run")
	want := gittest.Run(t, pod, "log", "--format=%H %s")

	run, _ := exportLoggedRun(host)
	if _, err := run.extractExport(bytes.NewReader(exportTreeArchive(t, pod)), host); err != nil {
		t.Fatalf("extract: %v", err)
	}
	if got := strings.TrimSpace(gittest.Run(t, host, "rev-parse", "--is-shallow-repository")); got != "true" {
		t.Errorf("the host clone has no shallow list after the export: %s", got)
	}
	out, err := gittest.Try(host, "log", "--format=%H %s")
	if err != nil {
		t.Fatalf("the host clone cannot walk the run's history: %v\n%s", err, out)
	}
	if out != want {
		t.Errorf("the host clone walks\n%s\nwant the pod's\n%s", out, want)
	}
}

// Under .git a member whose type clashes with what the host clone holds —
// a file where the clone has a directory, a directory where it has a file —
// is skipped with a warning: the export, which runs after the host's loose
// refs were cleared, still lands the run's refs instead of failing whole.
func TestExportGitState_ATypeClashCostsOneMember(t *testing.T) {
	host, _, base := exportStateHost(t)
	if err := clearHostLooseRefs(filepath.Join(host, ".git")); err != nil {
		t.Fatal(err)
	}
	members := []tar.Header{
		{Name: "./.git/refs", Typeflag: tar.TypeReg},
		{Name: "./.git/HEAD/", Typeflag: tar.TypeDir, Mode: 0o755},
		{Name: "./.git/HEAD", Typeflag: tar.TypeReg},
		{Name: "./.git/refs/heads/main", Typeflag: tar.TypeReg},
		{Name: "./.git/refs/heads/master", Typeflag: tar.TypeReg},
	}
	bodies := map[string]string{
		"./.git/refs":              "not a directory\n",
		"./.git/HEAD":              "ref: refs/heads/" + strings.TrimPrefix(strings.TrimSpace(gittest.Run(t, host, "symbolic-ref", "HEAD")), "refs/heads/") + "\n",
		"./.git/refs/heads/main":   base + "\n",
		"./.git/refs/heads/master": base + "\n",
	}
	run, warnings := exportLoggedRun(host)
	if _, err := run.extractExport(bytes.NewReader(hostileArchive(t, members, bodies)), host); err != nil {
		t.Fatalf("extract: %v", err)
	}
	if got := strings.TrimSpace(gittest.Run(t, host, "rev-parse", "HEAD")); got != base {
		t.Fatalf("the host clone's HEAD = %q after the export, want %s", got, base)
	}
	for _, member := range []string{".git/refs", ".git/HEAD"} {
		if !strings.Contains(warnings.String(), "export skipped "+member+":") {
			t.Errorf("no warning names the skipped %s: %s", member, warnings)
		}
	}
}

// The .git members one export leaves in the pod are named in one warning,
// bounded: a host clone that then misbehaves is diagnosed from that line.
func TestExportGitState_NamesWhatItLeftInThePodInOneLine(t *testing.T) {
	host, _, _ := exportStateHost(t)
	members := []tar.Header{}
	bodies := map[string]string{}
	add := func(rel string) {
		name := "./.git/" + rel
		members = append(members, tar.Header{Name: name, Typeflag: tar.TypeReg})
		bodies[name] = "x\n"
	}
	add("config")
	add("hooks/applypatch-msg.sample")
	add("hooks/pre-commit.sample")
	add("ORIG_HEAD")
	add("objects/info/commit-graph")
	for i := range maxKeptGitNames + 4 {
		add(fmt.Sprintf("info/kept-%02d", i))
	}
	run, warnings := exportLoggedRun(host)
	if _, err := run.extractExport(bytes.NewReader(hostileArchive(t, members, bodies)), host); err != nil {
		t.Fatalf("extract: %v", err)
	}
	lines := []string{}
	for _, line := range strings.Split(warnings.String(), "\n") {
		if strings.Contains(line, "under .git in the pod") {
			lines = append(lines, line)
		}
	}
	if len(lines) != 1 {
		t.Fatalf("want one line naming what the export left in the pod, got %d:\n%s", len(lines), warnings)
	}
	want := fmt.Sprintf("kept %d member(s) under .git in the pod", len(members))
	for _, part := range []string{want, "ORIG_HEAD", "objects/info/commit-graph", "and 9 more"} {
		if !strings.Contains(lines[0], part) {
			t.Errorf("the line lacks %q: %s", part, lines[0])
		}
	}
	// The clone's own config and hook samples are counted but not named:
	// the names point at what an operator would not expect to stay in the pod.
	for _, routine := range []string{"applypatch-msg.sample", "pre-commit.sample", ", config"} {
		if strings.Contains(lines[0], routine) {
			t.Errorf("the line names the routine member %q: %s", routine, lines[0])
		}
	}
}

// side renders an optional side of a diff for a failure message.
func side(p *string) string {
	if p == nil {
		return "<none>"
	}
	return *p
}
