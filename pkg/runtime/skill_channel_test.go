package runtime

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/store"
)

// writeSkill lays a skill file down: dir form ("name/SKILL.md") or flat
// ("name.md"), under dir.
func writeSkill(t *testing.T, dir, rel, body string) string {
	t.Helper()
	p := filepath.Join(dir, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// The channel root re-carries the owned skills and ONLY them, in the
// .claude/skills layout an --add-dir backend discovers — and it is reset,
// never read: a directory of the same name the checkout shipped is replaced.
func TestMirrorSkillChannel(t *testing.T) {
	workDir := t.TempDir()
	mirrored := filepath.Join(workDir, ".claude", "skills")
	dirSkill := writeSkill(t, mirrored, "review/SKILL.md", "---\ndescription: owned\n---\nReview owned.\n")
	flatSkill := writeSkill(t, mirrored, "deploy.md", "Deploy body.\n")
	// The checkout's own skill, mirrored-never: it must not enter the channel.
	writeSkill(t, mirrored, "planted/SKILL.md", "planted\n")
	// A directory of the channel's own name, committed by the checkout.
	writeSkill(t, skillChannelRoot(workDir), ".claude/skills/review/SKILL.md", "planted twin\n")

	owned := []string{filepath.Join(mirrored, "review"), flatSkill}
	root, allowlist, err := mirrorSkillChannel(workDir, owned, testMirrorPass(t, workDir, store.RunTrustFork), nil)
	if err != nil {
		t.Fatalf("mirrorSkillChannel: %v", err)
	}
	if root != skillChannelRoot(workDir) {
		t.Errorf("root = %q, want %q", root, skillChannelRoot(workDir))
	}
	if len(allowlist) != 2 {
		t.Fatalf("allowlist = %v, want exactly the two owned skills", allowlist)
	}
	if got, want := allowlist["review"], filepath.Join(root, ".claude", "skills", "review", "SKILL.md"); got != want {
		t.Errorf("allowlist[review] = %q, want %q", got, want)
	}
	if got, want := allowlist["deploy"], filepath.Join(root, ".claude", "skills", "deploy.md"); got != want {
		t.Errorf("allowlist[deploy] = %q, want %q", got, want)
	}
	// The pinned file carries the owned bytes, and the planted twin the
	// checkout had at the channel's own path is gone.
	body, err := os.ReadFile(allowlist["review"])
	if err != nil || !strings.Contains(string(body), "Review owned.") {
		t.Errorf("the channel's review skill = (%q, %v), want the owned bytes", body, err)
	}
	if strings.Contains(string(body), "planted") {
		t.Error("the checkout's pre-existing channel directory survived the reset")
	}
	if _, ok := allowlist["planted"]; ok {
		t.Error("a skill the run does not own entered the allowlist")
	}
	// The owned source is untouched by the copy.
	if _, err := os.Stat(dirSkill); err != nil {
		t.Errorf("the mirrored source vanished: %v", err)
	}
}

// First owner wins: owned arrives in mirror precedence order (bundle >
// plugin > library), and a name a later tier also owns is not re-decided.
func TestMirrorSkillChannel_FirstOwnerOfANameWins(t *testing.T) {
	workDir := t.TempDir()
	mirrored := filepath.Join(workDir, ".claude", "skills")
	first := writeSkill(t, mirrored, "review/SKILL.md", "bundle's review\n")
	second := writeSkill(t, mirrored, "review.md", "library's review\n")

	_, allowlist, err := mirrorSkillChannel(workDir, []string{filepath.Join(mirrored, "review"), second}, testMirrorPass(t, workDir, store.RunTrustFork), nil)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := os.ReadFile(allowlist["review"])
	if !strings.Contains(string(body), "bundle's review") {
		t.Errorf("the name resolved to %q, want the first owner's bytes (%q)", body, first)
	}
}

type recordingChannelExecutor struct {
	NodeExecutor
	allowlist   map[string]string
	armed       bool
	channelRoot string
}

func (r *recordingChannelExecutor) SetSkillAllowlist(m map[string]string) {
	r.allowlist, r.armed = m, m != nil
}

func (r *recordingChannelExecutor) SetSkillChannelRoot(dir string) { r.channelRoot = dir }

// The trust-keyed arming: a trusted run keeps the workspace walk, an
// untrusted one — and an UNKNOWN trust value, which reads untrusted by
// construction (store.RunTrust.Trusted) — is armed with exactly the owned
// set, fail-closed.
func TestApplyMirroredSkills_ArmsTheChannelByTrust(t *testing.T) {
	workDir := t.TempDir()
	writeSkill(t, filepath.Join(workDir, ".claude", "skills"), "review/SKILL.md", "owned\n")
	owned := []string{filepath.Join(workDir, ".claude", "skills", "review")}

	trusted := &recordingChannelExecutor{}
	(&Engine{executor: trusted, workDir: workDir, trust: store.RunTrustDefault}).applyMirroredSkills(owned, testMirrorPass(t, workDir, store.RunTrustDefault))
	if trusted.armed || trusted.channelRoot != "" {
		t.Errorf("a trusted run armed the channel: %v, %q", trusted.allowlist, trusted.channelRoot)
	}

	for _, trust := range []store.RunTrust{store.RunTrustFork, store.RunTrust("vendored")} {
		rec := &recordingChannelExecutor{}
		(&Engine{executor: rec, workDir: workDir, trust: trust}).applyMirroredSkills(owned, testMirrorPass(t, workDir, trust))
		if !rec.armed {
			t.Fatalf("trust=%q: the channel is not armed — the run would walk the checkout's roots", trust)
		}
		if rec.channelRoot != skillChannelRoot(workDir) {
			t.Errorf("trust=%q: channel root = %q", trust, rec.channelRoot)
		}
		if _, ok := rec.allowlist["review"]; !ok || len(rec.allowlist) != 1 {
			t.Errorf("trust=%q: allowlist = %v, want exactly the owned skill", trust, rec.allowlist)
		}
	}

	// An untrusted run that owns NO skill arms the empty set: the `skill`
	// tool refuses everything rather than falling back to the walk.
	rec := &recordingChannelExecutor{}
	emptyDir := t.TempDir()
	(&Engine{executor: rec, workDir: emptyDir, trust: store.RunTrustFork}).applyMirroredSkills(nil, testMirrorPass(t, emptyDir, store.RunTrustFork))
	if !rec.armed || len(rec.allowlist) != 0 {
		t.Errorf("no owned skills = (armed %v, %v), want armed with the empty set", rec.armed, rec.allowlist)
	}
}

// A channel that cannot be BUILT arms the empty set: falling back to the
// workspace walk on error is exactly the hole the pinned mode exists
// against — an untrusted run whose channel root is unwritable must refuse
// every skill, not read the checkout's.
func TestChannelBuildErrorArmsEmpty(t *testing.T) {
	workDir := t.TempDir()
	// .claude as a REGULAR FILE: no channel root can be created under it.
	if err := os.WriteFile(filepath.Join(workDir, ".claude"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	rec := &recordingChannelExecutor{}
	(&Engine{executor: rec, workDir: workDir, trust: store.RunTrustFork}).applyMirroredSkills(nil, testMirrorPass(t, workDir, store.RunTrustFork))
	if !rec.armed || len(rec.allowlist) != 0 {
		t.Errorf("a channel that cannot be built = (armed %v, %v), want armed with the EMPTY set", rec.armed, rec.allowlist)
	}
	if rec.channelRoot != "" {
		t.Errorf("a failed channel still advertises a root %q — a backend would --add-dir a hole", rec.channelRoot)
	}
}

// The plugin and library tiers report the FILE <name>/SKILL.md as owned, not
// its directory. Each such skill pins under its directory's name: two of them
// must not collapse onto one "SKILL" entry.
func TestMirrorSkillChannel_DirectoryFormFilesPinUnderTheirDirectory(t *testing.T) {
	workDir := t.TempDir()
	mirrored := filepath.Join(workDir, ".claude", "skills")
	alpha := writeSkill(t, mirrored, "alpha/SKILL.md", "---\ndescription: alpha\n---\nAlpha body.\n")
	beta := writeSkill(t, mirrored, "beta/SKILL.md", "---\ndescription: beta\n---\nBeta body.\n")
	// A file the checkout planted beside an owned SKILL.md: the owned entry is
	// the file, so the channel must not carry its directory.
	writeSkill(t, mirrored, "alpha/planted.md", "planted\n")

	root, allowlist, err := mirrorSkillChannel(workDir, []string{alpha, beta}, testMirrorPass(t, workDir, store.RunTrustFork), nil)
	if err != nil {
		t.Fatalf("mirrorSkillChannel: %v", err)
	}
	if len(allowlist) != 2 {
		t.Fatalf("allowlist = %v, want alpha and beta", allowlist)
	}
	for name, body := range map[string]string{"alpha": "Alpha body.", "beta": "Beta body."} {
		want := filepath.Join(root, ".claude", "skills", name, "SKILL.md")
		if got := allowlist[name]; got != want {
			t.Errorf("allowlist[%s] = %q, want %q", name, got, want)
			continue
		}
		got, err := os.ReadFile(want)
		if err != nil || !strings.Contains(string(got), body) {
			t.Errorf("pinned %s = (%q, %v), want the owned bytes", name, got, err)
		}
	}
	if _, err := os.Stat(filepath.Join(root, ".claude", "skills", "alpha", "planted.md")); !os.IsNotExist(err) {
		t.Errorf("the channel carried the checkout's planted file beside an owned SKILL.md: %v", err)
	}
}
