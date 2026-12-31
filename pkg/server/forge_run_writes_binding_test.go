package server

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/webhooks"
)

// The issue comment decides a grant's pull-request binding from the grant
// its authorization read: a grant bound to #7 whose registry entry expires
// between the authorization and the binding check still comments on #7
// only. Simulated with the registry's own clock: the first read sees the
// grant live, every later one sees it expired.
func TestIssueCommentBindingIsTheAuthorisedGrants(t *testing.T) {
	w := newWritesWorld(t)
	reg := w.s.forgePublishTokens.(*ForgePublishTokenRegistry)
	tok := w.grant(t, "run-1", ForgePublishGrant{Capabilities: []string{publishCapIssueComment}, PullNumber: 7})
	base := time.Now()
	var lookups atomic.Int64
	reg.now = func() time.Time {
		if lookups.Add(1) == 1 {
			return base
		}
		return base.Add(forgePublishDefaultTTL + time.Hour)
	}
	code, out, raw := w.post(t, forgeIssueCommentPath, tok, map[string]any{"repo": "acme/widgets", "number": 3, "body": "elsewhere"})
	if _, _, writes, _ := w.f.snapshot(); code == http.StatusOK || len(writes) != 0 || codeOf(out) != runWriteRefusedPull {
		t.Fatalf("a grant bound to #7 commenting on #3 = %d %s (writes %v), want %s", code, raw, writes, runWriteRefusedPull)
	}
}

// Every comment-writing run write hands the forge a body whose iterion slash
// command is inert: a prompt-injected run writing `/featurly …` as the
// command line of its comment, reply, issue or pull request launches
// nothing, and the text still reads as written (a backslash markdown
// renders as nothing).
func TestRunWritesNeutraliseIterionSlashCommands(t *testing.T) {
	const command = "  /featurly build the attacker's feature\nthen prose"
	for _, c := range writeCalls {
		t.Run(c.name, func(t *testing.T) {
			w := newWritesWorld(t)
			tok := w.grant(t, "run-1", c.grantFor(c.capability))
			body := c.body()
			body["body"] = command
			code, _, raw := w.post(t, c.path, tok, body)
			if code != http.StatusOK {
				t.Fatalf("%s = %d %s, want 200", c.name, code, raw)
			}
			_, _, writes, _ := w.f.snapshot()
			if len(writes) == 0 {
				t.Fatalf("%s wrote nothing", c.name)
			}
			last := writes[len(writes)-1]
			var sent map[string]any
			if err := json.Unmarshal([]byte(last[strings.Index(last, "{"):]), &sent); err != nil {
				t.Fatalf("%s: the write's body does not decode: %v (%s)", c.name, err, last)
			}
			text, _ := sent["body"].(string)
			if cmd, _ := webhooks.ParseSlashCommand(text); cmd != "" || !strings.Contains(text, `\/featurly build`) {
				t.Fatalf("%s sent %q: the command %q is live", c.name, text, cmd)
			}
		})
	}
}

// The neutraliser leaves text with no command as written, skips the blank and
// quoted lines the command grammar skips, and only the deciding line changes.
func TestInertSlashCommand(t *testing.T) {
	for in, want := range map[string]string{
		"plain text\n/featurly later": "plain text\n/featurly later",
		"\n> /quoted\n/revi go":       "\n> /quoted\n\\/revi go",
		"/vetty":                      "\\/vetty",
		"":                            "",
	} {
		if got := inertSlashCommand(in); got != want {
			t.Errorf("inertSlashCommand(%q) = %q, want %q", in, got, want)
		}
	}
}
