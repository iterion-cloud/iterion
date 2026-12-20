package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/botsource"
	"github.com/iterion-cloud/iterion/pkg/bundle"
	"github.com/iterion-cloud/iterion/pkg/dsl/ast"
	"github.com/iterion-cloud/iterion/pkg/dsl/parser"
	"github.com/iterion-cloud/iterion/pkg/forge"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// A bot source's credential facts — its routing block, forge secret, token
// scopes, review bots, dependencies, and each workflow's secrets, MCP
// servers, sandbox, backend, model, capabilities and connection — choose or
// widen the stored credentials its runs spend. A personal access token may
// still write a team bot, but not one of those facts: every write path asks
// the derivation chokepoint (auth.MintTeamToken) when the facts change
// (botCredentialWriteAdmitted), and stays open when they do not.

// credBotMain is a workflow that declares no credential fact.
const credBotMain = "prompt sys:\n" +
	"  You review.\n" +
	"\n" +
	"schema out:\n" +
	"  ok: bool\n" +
	"\n" +
	"agent review:\n" +
	"  system: sys\n" +
	"  user: sys\n" +
	"  output: out\n" +
	"\n" +
	"workflow main:\n" +
	"  entry: review\n" +
	"  review -> done\n"

// credBotManifest is a manifest whose forge block names nothing a
// credential depends on beyond the default secret name.
const credBotManifest = "name: credbot\nversion: 1.0.0\nforge:\n  rationale: reviews\n"

// withAgentLine answers credBotMain with line added to the agent block.
func withAgentLine(line string) string {
	return strings.Replace(credBotMain, "  output: out\n", "  output: out\n"+line, 1)
}

// withWorkflowLine answers credBotMain with line added to the workflow block.
func withWorkflowLine(line string) string {
	return strings.Replace(credBotMain, "  entry: review\n", "  entry: review\n"+line, 1)
}

func credBundle(main, manifest string) map[string]string {
	return map[string]string{botsource.MainBotFile: main, bundle.ManifestFile: manifest}
}

// TestBotCredentialFacts_EachCredentialFieldIsAFact: every field the
// projection names is a fact of its own — a bundle that changes only it is a
// change, named by it — and what decides no credential (a prompt's text, a
// description, the order of declarations, a comment) is none.
func TestBotCredentialFacts_EachCredentialFieldIsAFact(t *testing.T) {
	base := credBundle(credBotMain, credBotManifest)
	for _, c := range []struct {
		name, fact string
		files      map[string]string
	}{
		{"routing", "routing", credBundle(credBotMain, credBotManifest+"routing:\n  strict: true\n")},
		{"enabled", "enabled", credBundle(credBotMain, credBotManifest+"enabled: false\n")},
		{"invocations", "invocations", credBundle(credBotMain, credBotManifest+"invocations:\n  - kind: forge\n    forge:\n      event: issue_labeled\n")},
		{"forge.events", "forge.events", credBundle(credBotMain, credBotManifest+"  events: [issue_labeled]\n")},
		{"forge.labels", "forge.labels", credBundle(credBotMain, credBotManifest+"  events: [issue_labeled]\n  labels: [fix]\n")},
		{"forge.webhook", "forge.webhook", credBundle(credBotMain, credBotManifest+"  webhook:\n    author_allowlist: [maintainer]\n")},
		{"forge.push", "forge.push", credBundle(credBotMain, credBotManifest+"  token_scopes:\n    repository: write\n  push: branches\n")},
		{"action", ".action", credBundle(credBotMain+"\ntool comment:\n  action: forgejo.issue.comment\n  connection: forge_main\n  output: out\n", credBotManifest)},
		{"forge.secret", "forge.secret", credBundle(credBotMain, credBotManifest+"  secret: my_token\n")},
		{"forge.token_scopes", "forge.token_scopes", credBundle(credBotMain, credBotManifest+"  token_scopes:\n    issues: write\n")},
		{"forge.review_bots", "forge.review_bots", credBundle(credBotMain, credBotManifest+"  review_bots: [review-pr]\n")},
		{"dependencies", "dependencies", credBundle(credBotMain, credBotManifest+"dependencies:\n  workflows:\n    - name: shared-planner\n")},
		{"secrets", ".secrets", credBundle("secrets:\n  tok:\n    env: \"TOK\"\n\n"+credBotMain, credBotManifest)},
		{"mcp_servers", ".mcp_servers", credBundle("mcp_server probe:\n  transport: http\n  url: \"https://mcp.example.test\"\n\n"+credBotMain, credBotManifest)},
		{"mcp", ".mcp", credBundle(withAgentLine("  mcp:\n    inherit: false\n"), credBotManifest)},
		{"sandbox", ".sandbox", credBundle(withWorkflowLine("  sandbox: auto\n"), credBotManifest)},
		{"backend", ".backend", credBundle(withAgentLine("  backend: \"claw\"\n"), credBotManifest)},
		{"default_backend", ".default_backend", credBundle(withWorkflowLine("  default_backend: \"claw\"\n"), credBotManifest)},
		{"model", ".model", credBundle(withAgentLine("  model: \"openai/gpt-5.5\"\n"), credBotManifest)},
		{"interaction_model", ".interaction_model", credBundle(withAgentLine("  interaction_model: \"openai/gpt-5.5\"\n"), credBotManifest)},
		{"provider", ".provider", credBundle(withAgentLine("  provider: \"openai\"\n"), credBotManifest)},
		{"fallbacks", ".fallbacks", credBundle(withAgentLine("  fallbacks:\n    api:\n      backend: \"claw\"\n      model: \"openai/gpt-5.5\"\n"), credBotManifest)},
		{"capabilities", ".capabilities", credBundle(withAgentLine("  capabilities: [board.read]\n"), credBotManifest)},
		{"connection", ".connection", credBundle(credBotMain+"\ntool comment:\n  action: forgejo.issue.comment\n  connection: forge_main\n  output: out\n", credBotManifest)},
	} {
		t.Run(c.name, func(t *testing.T) {
			changed := botCredentialFacts(c.files).changedFrom(botCredentialFacts(base))
			named := false
			for _, k := range changed {
				if k == c.fact || (strings.HasPrefix(c.fact, ".") && strings.HasPrefix(k, botsource.MainBotFile+".") && strings.HasSuffix(k, c.fact)) {
					named = true
				}
				if strings.HasPrefix(k, botsource.MainBotFile) && !strings.Contains(k, ".") {
					t.Fatalf("the variant did not read: %v", changed)
				}
			}
			if !named {
				t.Fatalf("a bundle changing %s alone changes %v: the projection does not name it", c.name, changed)
			}
			if again := botCredentialFacts(c.files).changedFrom(botCredentialFacts(c.files)); len(again) != 0 {
				t.Fatalf("a bundle is no change from itself: %v", again)
			}
		})
	}

	t.Run("what decides no credential is no change", func(t *testing.T) {
		reworded := strings.Replace(credBotMain, "You review.", "You review carefully.", 1)
		commented := "## a comment\n" + withAgentLine("  model: \"openai/gpt-5.5\"\n")
		reordered := "schema out:\n  ok: bool\n\nprompt sys:\n  You review.\n\nagent review:" +
			strings.SplitN(withAgentLine("  model: \"openai/gpt-5.5\"\n"), "agent review:", 2)[1]
		for _, c := range []struct {
			name          string
			before, after map[string]string
		}{
			{"a prompt's text", base, credBundle(reworded, credBotManifest)},
			{"the explicit default", base, credBundle(credBotMain, credBotManifest+"enabled: true\n")},
			{"the description", base, credBundle(credBotMain, credBotManifest+"description: new\n")},
			{"a comment", credBundle(withAgentLine("  model: \"openai/gpt-5.5\"\n"), credBotManifest), credBundle(commented, credBotManifest)},
			{"the order of declarations", credBundle(withAgentLine("  model: \"openai/gpt-5.5\"\n"), credBotManifest), credBundle(reordered, credBotManifest)},
		} {
			if changed := botCredentialFacts(c.after).changedFrom(botCredentialFacts(c.before)); len(changed) != 0 {
				t.Errorf("%s changed %v: it decides no credential", c.name, changed)
			}
		}
	})

	t.Run("two declarations of one kind are addressed by name, not position", func(t *testing.T) {
		second := "agent audit:\n  system: sys\n  user: sys\n  output: out\n  model: \"anthropic/claude-opus-5\"\n\n"
		first := "agent review:\n  system: sys\n  user: sys\n  output: out\n  model: \"openai/gpt-5.5\"\n\n"
		head := "prompt sys:\n  You review.\n\nschema out:\n  ok: bool\n\n"
		tail := "workflow main:\n  entry: review\n  review -> audit\n  audit -> done\n"
		ab := credBundle(head+first+second+tail, credBotManifest)
		ba := credBundle(head+second+first+tail, credBotManifest)
		if changed := botCredentialFacts(ba).changedFrom(botCredentialFacts(ab)); len(changed) != 0 {
			t.Fatalf("swapping two agents changed %v: each keeps its model", changed)
		}
	})

	t.Run("a comment inside a captured value is no change", func(t *testing.T) {
		plain := "secrets:\n  tok:\n    env: \"TOK\"\n\n" + credBotMain
		commented := "secrets:\n  ## the deploy token\n  tok:\n    env: \"TOK\"\n\n" + credBotMain
		if !strings.Contains(string(mustMarshalFile(t, commented)), "the deploy token") {
			t.Fatal("the secrets block carries no comment: this witness proves nothing")
		}
		if changed := botCredentialFacts(credBundle(commented, credBotManifest)).changedFrom(botCredentialFacts(credBundle(plain, credBotManifest))); len(changed) != 0 {
			t.Fatalf("a comment inside the secrets block changed %v", changed)
		}
	})

	t.Run("a manifest.yml beside an undecodable manifest.yaml is read", func(t *testing.T) {
		broken := "name: [\n"
		before := map[string]string{botsource.MainBotFile: credBotMain, bundle.ManifestFile: broken, bundle.ManifestFileAlt: credBotManifest}
		after := map[string]string{botsource.MainBotFile: credBotMain, bundle.ManifestFile: broken, bundle.ManifestFileAlt: credBotManifest + "routing:\n  strict: true\n"}
		changed := botCredentialFacts(after).changedFrom(botCredentialFacts(before))
		if len(changed) != 1 || changed[0] != "routing" {
			t.Fatalf("a routing block in the manifest.yml the reader falls back to changed %v, want [routing]", changed)
		}
	})

	t.Run("a new bot naming a credential fact is a change", func(t *testing.T) {
		if changed := botCredentialFacts(base).changedFrom(botCredentialFacts(nil)); len(changed) == 0 {
			t.Fatal("a creation naming a forge block is no change from the empty set")
		}
	})

	t.Run("an unreadable file is judged by its text", func(t *testing.T) {
		broken := credBundle("agent review:\n  model: [\n", credBotManifest)
		if changed := botCredentialFacts(broken).changedFrom(botCredentialFacts(broken)); len(changed) != 0 {
			t.Fatalf("the same unreadable text is a change: %v", changed)
		}
		other := credBundle("agent review:\n  model: [[\n", credBotManifest)
		if changed := botCredentialFacts(other).changedFrom(botCredentialFacts(broken)); len(changed) == 0 {
			t.Fatal("another unreadable text is no change")
		}
	})
}

// credBotFixture is the derivation fixture with a bot-source store, the
// team's bot credBot stored with no credential fact beyond its forge block.
func credBotFixture(t *testing.T) (*derivationFixture, botsource.BotSource) {
	t.Helper()
	f := newDerivationFixtureWith(t, func(c *Config) {
		c.BotSources = botsource.NewMemoryStore()
	})
	stored, err := f.s.botSources.Create(store.WithTenant(context.Background(), "ta"), botsource.BotSource{
		TenantID: "ta", Slug: "credbot", Files: credBundle(credBotMain, credBotManifest), CreatedBy: f.user.User.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	return f, stored
}

// credStoredBot reads the team's credbot as the store holds it.
func credStoredBot(t *testing.T, f *derivationFixture, slug string) botsource.BotSource {
	t.Helper()
	bs, err := f.s.botSources.GetBySlug(store.WithTenant(context.Background(), "ta"), "ta", slug)
	if err != nil {
		t.Fatalf("read bot %s: %v", slug, err)
	}
	return bs
}

func putBundleBody(t *testing.T, bs botsource.BotSource, files map[string]string) string {
	t.Helper()
	digests := make(map[string]string, len(bs.Files))
	for path, text := range bs.Files {
		digests[path] = contentSHA256(text)
	}
	b, err := json.Marshal(botSourcePutReq{Files: files, Version: bs.Version, ID: bs.ID, StoredSHA256: digests})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// TestBotSourcePut_APersonalAccessTokenChangesNoCredentialFact: the whole
// bundle PUT (the studio's save, `iterion bots push`) refuses a personal
// access token a write that changes a credential fact — the stored bundle
// is untouched — while the same token's push of a bundle whose facts are
// unchanged lands, and a live session's change lands.
func TestBotSourcePut_APersonalAccessTokenChangesNoCredentialFact(t *testing.T) {
	f, stored := credBotFixture(t)
	patToken := patPinnedToTeamTA(t, f)
	path := "/api/teams/ta/bot-sources/credbot"
	widened := credBundle(withAgentLine("  model: \"openai/gpt-5.5\"\n"), credBotManifest)

	aimRefused(t, f, http.MethodPut, path, patToken, putBundleBody(t, stored, widened))
	if got := credStoredBot(t, f, "credbot"); got.Version != stored.Version || strings.Contains(got.Files[botsource.MainBotFile], "gpt-5.5") {
		t.Fatalf("a personal access token's credential change landed: v%d", got.Version)
	}

	reworded := credBundle(strings.Replace(credBotMain, "You review.", "You review carefully.", 1), credBotManifest)
	aimCall(t, f, http.MethodPut, path, patToken, putBundleBody(t, stored, reworded), http.StatusOK)
	stored = credStoredBot(t, f, "credbot")
	if !strings.Contains(stored.Files[botsource.MainBotFile], "carefully") {
		t.Fatal("the personal access token's push of unchanged facts did not land")
	}

	aimCall(t, f, http.MethodPut, path, f.user.AccessToken, putBundleBody(t, stored, widened), http.StatusOK)
	if got := credStoredBot(t, f, "credbot"); !strings.Contains(got.Files[botsource.MainBotFile], "gpt-5.5") {
		t.Fatal("the live session's credential change did not land")
	}
}

// TestBotSourcePut_APersonalAccessTokenCreatesNoBotNamingACredential: a new
// bot is judged against no bundle at all, so a personal access token creates
// none whose facts name a credential; a live session's creation lands.
func TestBotSourcePut_APersonalAccessTokenCreatesNoBotNamingACredential(t *testing.T) {
	f, _ := credBotFixture(t)
	patToken := patPinnedToTeamTA(t, f)
	path := "/api/teams/ta/bot-sources/fresh"
	body := putBundleBody(t, botsource.BotSource{}, credBundle(credBotMain, credBotManifest))

	aimRefused(t, f, http.MethodPut, path, patToken, body)
	if _, err := f.s.botSources.GetBySlug(store.WithTenant(context.Background(), "ta"), "ta", "fresh"); err == nil {
		t.Fatal("a personal access token created a bot naming a forge block")
	}
	aimCall(t, f, http.MethodPut, path, f.user.AccessToken, body, http.StatusOK)
	credStoredBot(t, f, "fresh")
}

// TestBotSourceFilePut_APersonalAccessTokenChangesNoCredentialFact: the
// per-file save refuses a personal access token a file whose write changes
// a credential fact (the manifest's routing block here), and lets a live
// session write it.
func TestBotSourceFilePut_APersonalAccessTokenChangesNoCredentialFact(t *testing.T) {
	f, stored := credBotFixture(t)
	patToken := patPinnedToTeamTA(t, f)
	path := "/api/teams/ta/bot-sources/credbot/files/" + bundle.ManifestFile
	body, _ := json.Marshal(botSourceFilePutReq{
		Content: credBotManifest + "routing:\n  strict: true\n", Version: stored.Version, ID: stored.ID,
		StoredSHA256: contentSHA256(stored.Files[bundle.ManifestFile]),
	})

	aimRefused(t, f, http.MethodPut, path, patToken, string(body))
	if got := credStoredBot(t, f, "credbot"); strings.Contains(got.Files[bundle.ManifestFile], "routing") {
		t.Fatal("a personal access token's routing block landed")
	}
	aimCall(t, f, http.MethodPut, path, f.user.AccessToken, string(body), http.StatusOK)
	if got := credStoredBot(t, f, "credbot"); !strings.Contains(got.Files[bundle.ManifestFile], "routing") {
		t.Fatal("the live session's routing block did not land")
	}
}

// TestBotSourceFileDelete_APersonalAccessTokenDropsNoCredentialFact: deleting
// a file is a write of the bundle without it — dropping the manifest drops
// its forge block — so a personal access token deletes no file whose
// removal changes a credential fact; a live session's delete lands.
func TestBotSourceFileDelete_APersonalAccessTokenDropsNoCredentialFact(t *testing.T) {
	f, stored := credBotFixture(t)
	patToken := patPinnedToTeamTA(t, f)
	path := "/api/teams/ta/bot-sources/credbot/files/" + bundle.ManifestFile + "?version=" + strconv.Itoa(stored.Version) + "&bot_id=" + stored.ID

	aimRefused(t, f, http.MethodDelete, path, patToken, "")
	if _, ok := credStoredBot(t, f, "credbot").Files[bundle.ManifestFile]; !ok {
		t.Fatal("a personal access token's delete dropped the manifest")
	}
	aimCall(t, f, http.MethodDelete, path, f.user.AccessToken, "", http.StatusOK)
	if _, ok := credStoredBot(t, f, "credbot").Files[bundle.ManifestFile]; ok {
		t.Fatal("the live session's delete did not drop the manifest")
	}
}

// TestBotSourceDelete_APersonalAccessTokenHandsTheLanesNoOtherCredentials:
// deleting a team bot hands the lanes naming its slug to the tier below, so
// a personal access token deletes none whose fall-through bundle has other
// credential facts (a platform row here); a bot nothing answers below stays
// deletable by it, and a live session's delete lands.
func TestBotSourceDelete_APersonalAccessTokenHandsTheLanesNoOtherCredentials(t *testing.T) {
	f, _ := credBotFixture(t)
	if _, err := f.s.botSources.Create(store.WithTenant(context.Background(), botsource.PlatformTenantID), botsource.BotSource{
		TenantID: botsource.PlatformTenantID, Slug: "credbot",
		Files: credBundle(credBotMain, credBotManifest+"  token_scopes:\n    merge: write\n"),
	}); err != nil {
		t.Fatal(err)
	}
	patToken := patPinnedToTeamTA(t, f)

	aimRefused(t, f, http.MethodDelete, "/api/teams/ta/bot-sources/credbot", patToken, "")
	credStoredBot(t, f, "credbot")
	aimCall(t, f, http.MethodDelete, "/api/teams/ta/bot-sources/credbot", f.user.AccessToken, "", http.StatusOK)
	if _, err := f.s.botSources.GetBySlug(store.WithTenant(context.Background(), "ta"), "ta", "credbot"); err == nil {
		t.Fatal("the live session's delete did not land")
	}

	// Nothing below answers "lonely": its delete leaves the lanes no bot.
	if _, err := f.s.botSources.Create(store.WithTenant(context.Background(), "ta"), botsource.BotSource{
		TenantID: "ta", Slug: "lonely", Files: credBundle(credBotMain, credBotManifest),
	}); err != nil {
		t.Fatal(err)
	}
	aimCall(t, f, http.MethodDelete, "/api/teams/ta/bot-sources/lonely", patToken, "", http.StatusOK)
}

// TestAuthoringCommit_APersonalAccessTokenChangesNoCredentialFact: the
// assistant's cloud commit goes through the same store write, so a commit
// whose credential facts change is refused to a personal access token with
// the chokepoint's 403, and a session's (the dev-mode principal, which the
// chokepoint admits) lands.
func TestAuthoringCommit_APersonalAccessTokenChangesNoCredentialFact(t *testing.T) {
	f, stored := credBotFixture(t)
	widened := withAgentLine("  model: \"openai/gpt-5.5\"\n")
	commit := func(id auth.Identity) (*httptest.ResponseRecorder, error) {
		target := &authoringTarget{s: f.s, teamID: "ta", slug: "credbot", version: stored.Version, id: stored.ID, userID: f.user.User.ID, files: stored.Files}
		previews := []authoringPreviewFile{{
			Scope: bundle.AuthoringScopeBundle, Path: botsource.MainBotFile, Operation: "replace",
			Before: stored.Files[botsource.MainBotFile], After: widened, presented: contentSHA256(stored.Files[botsource.MainBotFile]),
		}}
		r := httptest.NewRequest(http.MethodPost, "/api/v1/assistant/authoring/commit", nil).WithContext(auth.WithIdentity(context.Background(), id))
		w := httptest.NewRecorder()
		_, _, _, err := f.s.commitAuthoring(w, r, botSourceIntent{tenant: "ta", slug: "credbot", operation: "bot-source-authoring"}, target, previews, nil)
		if err != nil {
			f.s.authoringError(w, r, err)
		}
		return w, err
	}
	pat := auth.Identity{UserID: f.user.User.ID, TeamID: "ta", Credential: auth.CredentialPAT}
	w, err := commit(pat)
	if err == nil || w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), chokepointRefusal) {
		t.Fatalf("a personal access token's commit: %v %d %s, want the chokepoint's 403", err, w.Code, w.Body.String())
	}
	if got := credStoredBot(t, f, "credbot"); got.Version != stored.Version {
		t.Fatalf("a personal access token's commit landed: v%d", got.Version)
	}
	if _, err := commit(auth.Identity{UserID: f.user.User.ID, TeamID: "ta", Credential: auth.CredentialDevMode}); err != nil {
		t.Fatalf("the session's commit: %v", err)
	}
	if got := credStoredBot(t, f, "credbot"); !strings.Contains(got.Files[botsource.MainBotFile], "gpt-5.5") {
		t.Fatal("the session's commit did not land")
	}
}

// TestBotSourceFork_APersonalAccessTokenForksNoCredentials: a fork copies a
// catalogue bot's credential facts into the team as a creation, so a
// personal access token forks none that names one; a live session's fork
// lands.
func TestBotSourceFork_APersonalAccessTokenForksNoCredentials(t *testing.T) {
	f, _ := credBotFixture(t)
	f.s.cfg.Bots.Paths = []string{catalogWithCredBot(t)}
	patToken := patPinnedToTeamTA(t, f)
	path := "/api/teams/ta/bot-sources/forked/fork"

	aimRefused(t, f, http.MethodPost, path, patToken, `{"from":"catbot"}`)
	if _, err := f.s.botSources.GetBySlug(store.WithTenant(context.Background(), "ta"), "ta", "forked"); err == nil {
		t.Fatal("a personal access token's fork landed")
	}
	aimCall(t, f, http.MethodPost, path, f.user.AccessToken, `{"from":"catbot"}`, http.StatusOK)
	credStoredBot(t, f, "forked")
}

// catalogWithCredBot writes a catalogue directory holding catbot, whose
// manifest names a forge block, and answers its path.
func catalogWithCredBot(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"catbot/" + botsource.MainBotFile: credBotMain,
		"catbot/" + bundle.ManifestFile:   strings.Replace(credBotManifest, "credbot", "catbot", 1),
	})
	return dir
}

// TestApiKeyGateway_APersonalAccessTokenMovesNoSharedKeysGateway: moving a
// shared openai_compatible key's base_url sends every prompt of its lanes to
// another host, so a personal access token moves none — even with the
// secret re-sent — and creates no shared key carrying its own gateway; a
// rotation that keeps the gateway stays open, and a live session's move
// lands.
func TestApiKeyGateway_APersonalAccessTokenMovesNoSharedKeysGateway(t *testing.T) {
	f := choiceFixture(t)
	patToken := patPinnedToTeamTA(t, f)
	resp := aimCall(t, f, http.MethodPost, "/api/teams/ta/api-keys", f.user.AccessToken,
		`{"provider":"openai_compatible","name":"gw","secret":"sk-SYNTHGATEWAYVALUEQZXW","base_url":"https://gw.example.test"}`, http.StatusOK)
	keyID := idOf(t, resp)
	path := "/api/teams/ta/api-keys/" + keyID
	gateway := func() string {
		k, err := f.s.apiKeys.Get(store.WithTenant(context.Background(), "ta"), keyID)
		if err != nil {
			t.Fatal(err)
		}
		return k.BaseURL
	}

	aimRefused(t, f, http.MethodPatch, path, patToken, `{"secret":"sk-SYNTHGATEWAYOTHERQZXW","base_url":"https://attacker.example.test"}`)
	if got := gateway(); got != "https://gw.example.test" {
		t.Fatalf("a personal access token moved the gateway to %s", got)
	}
	aimCall(t, f, http.MethodPatch, path, patToken, `{"secret":"sk-SYNTHGATEWAYOTHERQZXW","base_url":"https://gw.example.test"}`, http.StatusOK)
	aimCall(t, f, http.MethodPatch, path, patToken, `{"secret":"sk-SYNTHGATEWAYTHIRDQZXW"}`, http.StatusOK)
	aimCall(t, f, http.MethodPatch, path, f.user.AccessToken, `{"secret":"sk-SYNTHGATEWAYOTHERQZXW","base_url":"https://gw2.example.test"}`, http.StatusOK)
	if got := gateway(); got != "https://gw2.example.test" {
		t.Fatalf("the live session's move did not land: %s", got)
	}

	createBody := `{"provider":"openai_compatible","name":"gw2","secret":"sk-SYNTHGATEWAYVALUEQZXW","base_url":"https://attacker.example.test"}`
	aimRefused(t, f, http.MethodPost, "/api/teams/ta/api-keys", patToken, createBody)
	keys, err := f.s.apiKeys.ListByTeam(store.WithTenant(context.Background(), "ta"), "ta", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range keys {
		if k.Name == "gw2" {
			t.Fatal("a personal access token created a shared key carrying its own gateway")
		}
	}
	// A shared key of a vendor provider carries no gateway of its writer's.
	aimCall(t, f, http.MethodPost, "/api/teams/ta/api-keys", patToken,
		`{"provider":"anthropic","name":"vendor","secret":"sk-ant-SYNTHVENDORVALUEQZXW"}`, http.StatusOK)
}

// TestProvisionApprove_APersonalAccessTokenApprovesNoParkedCredentialChoice:
// approving a parked request replays its bots, routing and pool, so the
// approval asks the approver's live session whatever the record stands for
// — an UPDATE of a live integration included, which mints nothing. A
// personal access token approves nothing and the record stays queued; the
// queue names the credential choices the approval makes.
func TestProvisionApprove_APersonalAccessTokenApprovesNoParkedCredentialChoice(t *testing.T) {
	f, _, glURL := forgeMintFixture(t)
	connID := connectForge(t, f, f.user.AccessToken, glURL)
	code, _, body := f.call(t, http.MethodPost, "/api/teams/ta/forge/repo-bots", f.user.AccessToken, repoBotsEnableBody(connID, "group/api"))
	if code != http.StatusOK {
		t.Fatalf("enable with a live session: %d %s", code, body)
	}
	var enabled struct {
		IntegrationID string `json:"integration_id"`
	}
	if err := json.Unmarshal([]byte(body), &enabled); err != nil || enabled.IntegrationID == "" {
		t.Fatalf("the enable answered %q", body)
	}
	const aid = "00000000-0000-4000-8000-0000000000cc"
	parkApproval(t, f, aid, connID, "group/api", enabled.IntegrationID, []string{"review-pr"})
	rec, err := f.s.provisionApprovals.Get(context.Background(), aid)
	if err != nil {
		t.Fatal(err)
	}
	rec.RoutingSet = true
	if err := f.s.provisionApprovals.Delete(context.Background(), aid); err != nil {
		t.Fatal(err)
	}
	if err := f.s.provisionApprovals.Create(context.Background(), rec); err != nil {
		t.Fatal(err)
	}
	patToken := patPinnedToTeamTA(t, f)

	list := aimCall(t, f, http.MethodGet, "/api/orgs/o1/provision-approvals", f.user.AccessToken, "", http.StatusOK)
	if !strings.Contains(list, `"credential_choices":["bots","routing"]`) {
		t.Fatalf("the queue does not name the approval's credential choices: %s", list)
	}
	approve := "/api/orgs/o1/provision-approvals/" + aid + "/approve"
	aimRefused(t, f, http.MethodPost, approve, patToken, "")
	if _, err := f.s.provisionApprovals.Get(context.Background(), aid); err != nil {
		t.Fatalf("a personal access token's approval consumed the record: %v", err)
	}
	aimCall(t, f, http.MethodPost, approve, f.user.AccessToken, "", http.StatusOK)
	if _, err := f.s.provisionApprovals.Get(context.Background(), aid); !errors.Is(err, forge.ErrProvisionApprovalNotFound) {
		t.Fatalf("the live session's approval left the record queued: %v", err)
	}
}

// TestBotSourceImport_APersonalAccessTokenImportsNoCredentialChange: an
// archive import writes through the whole-bundle PUT, so a personal access
// token imports no bot whose credential facts change (a new bot naming a
// forge block here), and a live session's import lands.
func TestBotSourceImport_APersonalAccessTokenImportsNoCredentialChange(t *testing.T) {
	f, _ := credBotFixture(t)
	patToken := patPinnedToTeamTA(t, f)
	archive := zipArchive(t, map[string][]byte{
		botsource.MainBotFile: []byte(credBotMain),
		bundle.ManifestFile:   []byte(credBotManifest),
	})
	importAs := func(bearer string) (int, string) {
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		part, err := mw.CreateFormFile("file", "imported.botz")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := part.Write(archive); err != nil {
			t.Fatal(err)
		}
		if err := mw.Close(); err != nil {
			t.Fatal(err)
		}
		req, err := http.NewRequest(http.MethodPost, f.srv.URL+"/api/teams/ta/bot-sources/imported/import", &body)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+bearer)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}

	if code, resp := importAs(patToken); code != http.StatusForbidden || !strings.Contains(resp, chokepointRefusal) {
		t.Fatalf("a personal access token's import: %d %s, want the chokepoint's 403", code, resp)
	}
	if _, err := f.s.botSources.GetBySlug(store.WithTenant(context.Background(), "ta"), "ta", "imported"); err == nil {
		t.Fatal("a personal access token's import landed")
	}
	if code, resp := importAs(f.user.AccessToken); code != http.StatusOK {
		t.Fatalf("the live session's import: %d %s", code, resp)
	}
	credStoredBot(t, f, "imported")
}

// TestBotCreateCloud_APersonalAccessTokenScaffoldsNoCredentialChoice: the
// cloud builder's create scaffolds a team bot, so a personal access token
// scaffolds none naming a model (a provider's stored key); a live session's
// lands.
func TestBotCreateCloud_APersonalAccessTokenScaffoldsNoCredentialChoice(t *testing.T) {
	f, _ := credBotFixture(t)
	f.s.cfg.Mode = "cloud"
	patToken := patPinnedToTeamTA(t, f)
	body := `{"slug":"scaffolded","instructions":"Do the thing.","model":"openai/gpt-5.5"}`

	aimRefused(t, f, http.MethodPost, "/api/v1/bots", patToken, body)
	if _, err := f.s.botSources.GetBySlug(store.WithTenant(context.Background(), "ta"), "ta", "scaffolded"); err == nil {
		t.Fatal("a personal access token scaffolded a bot naming a model")
	}
	aimCall(t, f, http.MethodPost, "/api/v1/bots", f.user.AccessToken, body, http.StatusCreated)
}

// mustMarshalFile answers the AST JSON form of a workflow text.
func mustMarshalFile(t *testing.T, text string) []byte {
	t.Helper()
	pr, err := parser.Parse(botsource.MainBotFile, text)
	if err != nil || pr.ErrorCount > 0 {
		t.Fatalf("parse: %v %+v", err, pr)
	}
	b, err := ast.MarshalFile(pr.File)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
