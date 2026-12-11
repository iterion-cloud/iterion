package gitgateway

import (
	"bytes"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/internal/gittest"
)

// recordHookRuns installs a pre-receive hook in the forge's repository that
// appends `count=<GIT_PUSH_OPTION_COUNT>` (or `count=unset`) for every push
// the forge's receive-pack runs, and returns the record's path.
func (f *fakeForge) recordHookRuns() string {
	f.t.Helper()
	record := filepath.Join(f.t.TempDir(), "pre-receive.log")
	hook := "#!/bin/sh\ncat >/dev/null\necho \"count=${GIT_PUSH_OPTION_COUNT:-unset}\" >>'" + record + "'\n"
	if err := os.WriteFile(filepath.Join(f.bare, "hooks", "pre-receive"), []byte(hook), 0o755); err != nil {
		f.t.Fatal(err)
	}
	return record
}

// hookRuns returns the lines the recordHookRuns hook wrote.
func hookRuns(t *testing.T, record string) []string {
	t.Helper()
	b, err := os.ReadFile(record)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Fields(string(b))
}

// pushWithOptions builds a receive-pack request whose first command carries
// caps verbatim, followed by a push-options section and the pack.
func pushWithOptions(t *testing.T, caps string, pack []byte, c Command, options ...string) []byte {
	t.Helper()
	var body bytes.Buffer
	p, err := encodePkt([]byte(c.Old + " " + c.New + " " + c.Ref + "\x00" + caps))
	if err != nil {
		t.Fatal(err)
	}
	body.Write(p)
	body.WriteString(pktFlush)
	for _, o := range options {
		p, err := encodePkt([]byte(o + "\n"))
		if err != nil {
			t.Fatal(err)
		}
		body.Write(p)
	}
	body.WriteString(pktFlush)
	body.Write(pack)
	return body.Bytes()
}

// TestSmuggledPushOptionsNeverReachTheForge drives a real receive-pack that
// advertises push-options, behind the gateway, with every spelling of the
// capability git reads as push-options: none reaches the forge's hooks, and
// the ref is not created. A plain push afterwards proves the hook records.
func TestSmuggledPushOptionsNeverReachTheForge(t *testing.T) {
	options := []string{"merge_request.create", "merge_request.target=main", "ci.variable=SMUGGLED=1"}
	for _, tc := range []struct {
		name string
		caps string
	}{
		{"push-options then a NUL", " report-status push-options\x00"},
		{"push-options then a NUL and more", " report-status push-options\x00 junk"},
		{"a NUL then push-options", " report-status\x00 push-options"},
		{"push-options with a value", " report-status push-options=x"},
		{"push-options after a tab", " report-status\tpush-options"},
		{"push-options after two spaces", " report-status  push-options"},
		{"plain push-options", " report-status push-options"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, Allowance{Mode: ModeBranches}, "main", nil)
			seeded := h.forge.seed()
			record := h.forge.recordHookRuns()
			dir := h.clone()
			created := commit(t, dir, "a.txt", "one\n")
			h.forge.resetLog()
			status, resp := h.postRaw(t, pushWithOptions(t, tc.caps, packOf(t, dir, created, "^"+seeded),
				Command{Old: zero, New: created, Ref: "refs/heads/feature"}, options...), nil)
			if runs := hookRuns(t, record); len(runs) != 0 {
				t.Fatalf("the forge's receive-pack ran its hook (%v) for a push carrying push options; gateway answered %d %q", runs, status, resp)
			}
			if n := h.forge.receivePackPOSTs(); n != 0 {
				t.Fatalf("the forge received %d receive-pack POSTs for a push carrying push options; gateway answered %d %q", n, status, resp)
			}
			if got := h.forge.ref("refs/heads/feature"); got != "" {
				t.Fatalf("forge feature = %q after a push carrying push options", got)
			}
			if status == http.StatusOK && !strings.Contains(resp, "ng refs/heads/feature iterion gateway: ") {
				t.Fatalf("the gateway answered 200 without refusing the command: %q", resp)
			}

			gittest.Run(t, dir, "checkout", "--quiet", "-b", "feature")
			if out, err := pushTry(dir, "origin", "feature"); err != nil {
				t.Fatalf("a plain push after the refused one failed: %v\n%s", err, out)
			}
			if runs := hookRuns(t, record); len(runs) != 1 || (runs[0] != "count=unset" && runs[0] != "count=0") {
				t.Fatalf("the forge's hook recorded %v for one plain push, want one run without options", runs)
			}
		})
	}
}

// TestAnUnknownCapabilityIsRefusedInProtocol: a capability outside the
// gateway's list never reaches the forge, and the client reads why.
func TestAnUnknownCapabilityIsRefusedInProtocol(t *testing.T) {
	h := newHarness(t, Allowance{Mode: ModeBranches}, "main", nil)
	seeded := h.forge.seed()
	dir := h.clone()
	created := commit(t, dir, "a.txt", "one\n")
	h.forge.resetLog()
	status, resp := h.postRaw(t, rawPush(t, "report-status frobnicate", packOf(t, dir, created, "^"+seeded),
		Command{Old: zero, New: created, Ref: "refs/heads/feature"}), nil)
	if status != http.StatusOK || !strings.Contains(resp, `ng refs/heads/feature iterion gateway: capability "frobnicate" is not forwarded`) {
		t.Fatalf("a push with an unknown capability answered %d %q, want the in-protocol refusal naming it", status, resp)
	}
	if n := h.forge.receivePackPOSTs(); n != 0 {
		t.Fatalf("the forge received %d receive-pack POSTs for a push with an unknown capability", n)
	}
}

// TestAPushAskingNoStatusReportIsNotForwarded: without report-status the
// gateway could not read the forge's verdict, so even an allowed push stops.
func TestAPushAskingNoStatusReportIsNotForwarded(t *testing.T) {
	h := newHarness(t, Allowance{Mode: ModeBranches}, "main", nil)
	seeded := h.forge.seed()
	dir := h.clone()
	created := commit(t, dir, "a.txt", "one\n")
	h.forge.resetLog()
	status, resp := h.postRaw(t, rawPush(t, "side-band-64k", packOf(t, dir, created, "^"+seeded),
		Command{Old: zero, New: created, Ref: "refs/heads/feature"}), nil)
	if status != http.StatusForbidden || !strings.Contains(resp, "asks no status report") {
		t.Fatalf("an allowed push without report-status answered %d %q, want 403 naming the missing report", status, resp)
	}
	if n := h.forge.receivePackPOSTs(); n != 0 {
		t.Fatalf("the forge received %d receive-pack POSTs for a push asking no status report", n)
	}
}

// TestAForgeRefusalIsRecordedAsNotPushed: the forge's own hook declines a
// push the gateway forwarded; the event says not pushed, with the forge's
// reason, on side-band-64k (git's default) and without side-band.
func TestAForgeRefusalIsRecordedAsNotPushed(t *testing.T) {
	for _, sideBand := range []bool{true, false} {
		name := "side-band-64k"
		if !sideBand {
			name = "no side-band"
		}
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, Allowance{Mode: ModeBranches}, "main", nil)
			seeded := h.forge.seed()
			hook := "#!/bin/sh\ncat >/dev/null\necho 'declined by policy' >&2\nexit 1\n"
			if err := os.WriteFile(filepath.Join(h.forge.bare, "hooks", "pre-receive"), []byte(hook), 0o755); err != nil {
				t.Fatal(err)
			}
			dir := h.clone()
			created := commit(t, dir, "a.txt", "one\n")
			if sideBand {
				gittest.Run(t, dir, "checkout", "--quiet", "-b", "feature")
				out, err := pushTry(dir, "origin", "feature")
				if err == nil || !strings.Contains(out, "pre-receive hook declined") {
					t.Fatalf("the forge's hook did not decline the push (err=%v):\n%s", err, out)
				}
			} else {
				_, resp := h.postRaw(t, rawPush(t, "report-status", packOf(t, dir, created, "^"+seeded),
					Command{Old: zero, New: created, Ref: "refs/heads/feature"}), nil)
				if !strings.Contains(resp, "ng refs/heads/feature pre-receive hook declined") {
					t.Fatalf("the forge's refusal was not relayed: %q", resp)
				}
			}
			var notPushed []Event
			for _, e := range h.recorded() {
				switch e.Kind {
				case EventPushed:
					t.Fatalf("recorded %s for a push the forge refused: %+v", EventPushed, e)
				case EventNotPushed:
					notPushed = append(notPushed, e)
				}
			}
			if len(notPushed) != 1 || notPushed[0].Ref != "refs/heads/feature" || notPushed[0].New != created ||
				notPushed[0].Reason != "the forge refused it: pre-receive hook declined" {
				t.Fatalf("events %+v, want one %s for refs/heads/feature with the forge's reason", h.recorded(), EventNotPushed)
			}
		})
	}
}

// TestABranchesRunUpdatesOnlyTheBranchesItCreated drives real pushes: a
// branch that existed before the run (another pull request's head, a deploy
// branch) is refused an update; a branch the run created through this
// gateway, or through an earlier claim's (CreatedRefs), fast-forwards.
func TestABranchesRunUpdatesOnlyTheBranchesItCreated(t *testing.T) {
	for _, foreign := range []string{"gh-pages", "dependabot/npm_and_yarn/lodash-4.17.21", "alice/feature-login"} {
		t.Run("foreign "+foreign, func(t *testing.T) {
			h := newHarness(t, Allowance{Mode: ModeBranches}, "main", nil)
			seeded := h.forge.seed(foreign)
			dir := h.clone()
			gittest.Run(t, dir, "checkout", "--quiet", "-b", "work", "origin/"+foreign)
			commit(t, dir, "a.txt", "one\n")
			h.forge.resetLog()
			out, err := pushTry(dir, "origin", "HEAD:refs/heads/"+foreign)
			if err == nil || !strings.Contains(out, "iterion gateway: this run may update only a branch it created") {
				t.Fatalf("a fast-forward of %s, which the run did not create, was not refused (err=%v):\n%s", foreign, err, out)
			}
			if got := h.forge.ref("refs/heads/" + foreign); got != seeded {
				t.Fatalf("forge %s = %q, want %s", foreign, got, seeded)
			}
			if n := h.forge.receivePackPOSTs(); n != 0 {
				t.Fatalf("the forge received %d receive-pack POSTs for a refused update", n)
			}
		})
	}
	t.Run("created on an earlier claim", func(t *testing.T) {
		h := newHarness(t, Allowance{Mode: ModeBranches}, "main", ranFeature)
		h.forge.seed("feature")
		dir := h.clone()
		gittest.Run(t, dir, "checkout", "--quiet", "feature")
		next := commit(t, dir, "a.txt", "one\n")
		if out, err := pushTry(dir, "origin", "feature"); err != nil {
			t.Fatalf("a fast-forward of the branch the run created on an earlier claim was refused: %v\n%s", err, out)
		}
		if got := h.forge.ref("refs/heads/feature"); got != next {
			t.Fatalf("forge feature = %q, want %s", got, next)
		}
	})
	t.Run("a creation the forge refused grants no update", func(t *testing.T) {
		h := newHarness(t, Allowance{Mode: ModeBranches}, "main", nil)
		h.forge.seed()
		hook := filepath.Join(h.forge.bare, "hooks", "pre-receive")
		if err := os.WriteFile(hook, []byte("#!/bin/sh\ncat >/dev/null\nexit 1\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		dir := h.clone()
		gittest.Run(t, dir, "checkout", "--quiet", "-b", "feature")
		commit(t, dir, "a.txt", "one\n")
		if out, err := pushTry(dir, "origin", "feature"); err == nil {
			t.Fatalf("the forge's hook did not decline the creation:\n%s", out)
		}
		if err := os.Remove(hook); err != nil {
			t.Fatal(err)
		}
		// Someone else creates feature; the run then tries to update it.
		h.forge.pushOrphan("feature")
		gittest.Run(t, dir, "fetch", "--quiet", "origin")
		gittest.Run(t, dir, "reset", "--quiet", "--hard", "origin/feature")
		commit(t, dir, "b.txt", "two\n")
		out, err := pushTry(dir, "origin", "feature")
		if err == nil || !strings.Contains(out, "it did not create refs/heads/feature") {
			t.Fatalf("an update of a branch whose creation the forge refused was not refused (err=%v):\n%s", err, out)
		}
	})
}
