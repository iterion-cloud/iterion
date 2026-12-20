package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/bundle"
	"github.com/iterion-cloud/iterion/pkg/dsl/ast"
	"github.com/iterion-cloud/iterion/pkg/dsl/parser"
	"github.com/iterion-cloud/iterion/pkg/dsl/workflowfile"
)

// botCredentialFactKeys are the workflow properties, spelled as the AST's
// JSON form spells them (ast.MarshalFile), that decide which stored
// credential a bot's runs spend or where one may go. A property is captured
// wherever it appears — on the workflow, on any node kind, inside a group —
// so a node kind added later that carries one is judged without a change
// here.
var botCredentialFactKeys = map[string]bool{
	// The stored secrets a run is handed by name, with the hosts and sinks
	// each may reach.
	"secrets": true,
	// The MCP servers a run connects to (URL, headers, OAuth endpoints) and
	// which of them a workflow or node activates.
	"mcp_servers": true,
	"mcp":         true,
	// The container a run's credentials live in: image, build, mounts,
	// env, host state (the host's ~/.claude) and network egress.
	"sandbox": true,
	// The harness and provider a node runs on, and so which stored key or
	// forfait it spends.
	"backend":           true,
	"default_backend":   true,
	"model":             true,
	"interaction_model": true,
	"provider":          true,
	"fallbacks":         true,
	// Host capabilities act with a server-held credential (board, the
	// tenant's connectors, run operations).
	"capabilities": true,
	// A connector can retain a stored connection but change the
	// operation that is authorized to use it.
	"action":     true,
	"connection": true,
}

// botCredentialFactSet is what a bot bundle decides about the stored
// credentials its runs spend: the manifest's routing block (the (harness,
// credential) pairs), the forge secret name its forge token is bound under,
// the forge token scopes and review bots that mint publish capabilities,
// the dependencies that pull foreign workflow text into it, and the
// credential-deciding properties of each workflow file (botCredentialFactKeys).
// Two bundles with equal fact sets spend the same credentials the same way.
type botCredentialFactSet struct {
	Routing *bundle.RoutingSpec `json:"routing,omitempty"`
	// Invocation rules, legacy forge grants and label visibility all
	// decide which live routes can use a bot. An omitted enabled flag
	// has the same effect as explicit true.
	Disabled         bool                       `json:"disabled,omitempty"`
	Invocations      []bundle.Invocation        `json:"invocations,omitempty"`
	ForgeEvents      []string                   `json:"forge.events,omitempty"`
	ForgeLabels      []string                   `json:"forge.labels,omitempty"`
	ForgeWebhook     *bundle.ForgeWebhookHints  `json:"forge.webhook,omitempty"`
	ForgePush        string                     `json:"forge.push,omitempty"`
	ForgeSecret      string                     `json:"forge.secret,omitempty"`
	ForgeTokenScopes map[string]string          `json:"forge.token_scopes,omitempty"`
	ForgeReviewBots  []string                   `json:"forge.review_bots,omitempty"`
	Dependencies     *bundle.BundleDependencies `json:"dependencies,omitempty"`
	// Unreadable names a manifest or workflow file the projection could not
	// read, by the digest of its text: the same unreadable text on both
	// sides of a write is no change, another text is one.
	Unreadable map[string]string `json:"unreadable,omitempty"`
	// Workflow holds each captured property by "<file> <path>", its value
	// as canonical JSON with the comments removed.
	Workflow map[string]string `json:"workflow,omitempty"`
}

// botCredentialFacts projects a bundle's files onto the facts that decide
// its credentials. It is the one projection every write path of a bot
// source compares the stored bundle with the written one through
// (botCredentialWriteAdmitted): a field that comes to decide a credential
// is added here, once. A nil or empty bundle projects to the empty set.
func botCredentialFacts(files map[string]string) botCredentialFactSet {
	var f botCredentialFactSet
	unreadable := func(path, text string) {
		if f.Unreadable == nil {
			f.Unreadable = map[string]string{}
		}
		sum := sha256.Sum256([]byte(text))
		f.Unreadable[path] = hex.EncodeToString(sum[:])
	}
	// The first manifest that decodes is the bundle's, as
	// botsource.BotSource.Manifest reads it: an undecodable manifest.yaml is
	// passed over for a manifest.yml beside it, and is a fact by its text.
	for _, name := range []string{bundle.ManifestFile, bundle.ManifestFileAlt} {
		body, ok := files[name]
		if !ok {
			continue
		}
		m, err := bundle.DecodeManifest([]byte(body), name)
		if err != nil {
			unreadable(name, body)
			continue
		}
		if m.Routing != nil {
			f.Routing = m.Routing
		}
		f.Disabled = !m.IsEnabled()
		if len(m.Invocations) != 0 {
			f.Invocations = m.Invocations
		}
		if m.Forge != nil {
			if len(m.Forge.Events) != 0 {
				f.ForgeEvents = m.Forge.Events
			}
			if len(m.Forge.Labels) != 0 {
				f.ForgeLabels = m.Forge.Labels
			}
			f.ForgeWebhook = m.Forge.Webhook
			if mode := m.Forge.PushMode(); mode != bundle.ForgePushNone {
				f.ForgePush = mode
			}
			f.ForgeSecret = m.Forge.SecretName()
			if len(m.Forge.TokenScopes) > 0 {
				f.ForgeTokenScopes = m.Forge.TokenScopes
			}
			if len(m.Forge.ReviewBots) > 0 {
				f.ForgeReviewBots = m.Forge.ReviewBots
			}
		}
		if d := m.Dependencies; len(d.Workflows) > 0 || len(d.Fragments) > 0 || len(d.Skills) > 0 {
			f.Dependencies = &d
		}
		break
	}
	for path, text := range files {
		if !workflowfile.IsWorkflowFile(path) {
			continue
		}
		pr, err := parser.Parse(path, text)
		if err != nil || pr == nil || pr.File == nil || pr.ErrorCount > 0 {
			unreadable(path, text)
			continue
		}
		raw, err := ast.MarshalFile(pr.File)
		if err != nil {
			unreadable(path, text)
			continue
		}
		var doc any
		if err := json.Unmarshal(raw, &doc); err != nil {
			unreadable(path, text)
			continue
		}
		collectCredentialFacts(doc, path, func(at string, v any) {
			if f.Workflow == nil {
				f.Workflow = map[string]string{}
			}
			b, _ := json.Marshal(withoutComments(v))
			f.Workflow[at] = string(b)
		})
	}
	return f
}

// collectCredentialFacts walks a workflow file's JSON form and hands every
// value found under a credential-deciding key to emit, addressed by its
// path. An element of a list is addressed by its name when it has one, so
// reordering declarations is no change.
func collectCredentialFacts(v any, at string, emit func(string, any)) {
	switch n := v.(type) {
	case map[string]any:
		for k, child := range n {
			p := at + "." + k
			if k != "comments" && botCredentialFactKeys[k] {
				emit(p, child)
				continue
			}
			collectCredentialFacts(child, p, emit)
		}
	case []any:
		for i, el := range n {
			seg := strconv.Itoa(i)
			if m, ok := el.(map[string]any); ok {
				if name, ok := m["name"].(string); ok && name != "" {
					seg = name
				}
			}
			collectCredentialFacts(el, at+"["+seg+"]", emit)
		}
	}
}

// withoutComments drops the `##` comments a captured value carries: a
// comment decides nothing.
func withoutComments(v any) any {
	switch n := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(n))
		for k, child := range n {
			if k == "comments" {
				continue
			}
			out[k] = withoutComments(child)
		}
		return out
	case []any:
		out := make([]any, len(n))
		for i, el := range n {
			out[i] = withoutComments(el)
		}
		return out
	}
	return v
}

// changedFrom names the facts that differ between before and f, sorted: the
// manifest fields by their manifest key, a workflow property by its path.
func (f botCredentialFactSet) changedFrom(before botCredentialFactSet) []string {
	var changed []string
	same := func(a, b any) bool {
		ja, _ := json.Marshal(a)
		jb, _ := json.Marshal(b)
		return string(ja) == string(jb)
	}
	if !same(f.Routing, before.Routing) {
		changed = append(changed, "routing")
	}
	if f.Disabled != before.Disabled {
		changed = append(changed, "enabled")
	}
	if !same(f.Invocations, before.Invocations) {
		changed = append(changed, "invocations")
	}
	if !same(f.ForgeEvents, before.ForgeEvents) {
		changed = append(changed, "forge.events")
	}
	if !same(f.ForgeLabels, before.ForgeLabels) {
		changed = append(changed, "forge.labels")
	}
	if !same(f.ForgeWebhook, before.ForgeWebhook) {
		changed = append(changed, "forge.webhook")
	}
	if f.ForgePush != before.ForgePush {
		changed = append(changed, "forge.push")
	}
	if f.ForgeSecret != before.ForgeSecret {
		changed = append(changed, "forge.secret")
	}
	if !same(f.ForgeTokenScopes, before.ForgeTokenScopes) {
		changed = append(changed, "forge.token_scopes")
	}
	if !same(f.ForgeReviewBots, before.ForgeReviewBots) {
		changed = append(changed, "forge.review_bots")
	}
	if !same(f.Dependencies, before.Dependencies) {
		changed = append(changed, "dependencies")
	}
	for _, pair := range [][2]map[string]string{{f.Unreadable, before.Unreadable}, {f.Workflow, before.Workflow}} {
		for k, v := range pair[0] {
			if w, ok := pair[1][k]; !ok || w != v {
				changed = append(changed, k)
			}
		}
		for k := range pair[1] {
			if _, ok := pair[0][k]; !ok {
				changed = append(changed, k)
			}
		}
	}
	sort.Strings(changed)
	return changed
}

// botCredentialWriteRefusal is a bot-source write the derivation chokepoint
// refused: err is the chokepoint's answer, wrapped with the facts the write
// changes, and carries its status (derivationError).
type botCredentialWriteRefusal struct{ err error }

func (e botCredentialWriteRefusal) Error() string { return e.err.Error() }
func (e botCredentialWriteRefusal) Unwrap() error { return e.err }

// botCredentialWriteAdmitted asks the derivation chokepoint whether the
// credential of ctx may write a bot source whose credential facts differ
// from the stored ones (botCredentialFacts): its routing block, forge secret
// name, forge token scopes or review bots, its dependencies, or a workflow's
// secrets, MCP servers, sandbox, backend, model, capabilities or
// connection. Those choose, or widen, the stored credentials every lane of
// the bot spends, and outlive the credential writing them, so they ask what
// a webhook's update asks (auth.MintTeamToken): a personal access token
// changes none (403), the access token of a revoked session neither (401).
// An unchanged projection needs only its ordinary grant. A creation
// considers both the facts it introduces and those it may shadow.
// A refusal is a botCredentialWriteRefusal.
func (s *Server) botCredentialWriteAdmitted(ctx context.Context, slug string, changed []string) error {
	if len(changed) == 0 {
		return nil
	}
	id, _ := auth.FromContext(ctx)
	if _, err := s.checkDerivation(ctx, id, auth.MintTeamToken); err != nil {
		return botCredentialWriteRefusal{fmt.Errorf("bot %q: this write changes %s, which decide the stored credentials the bot's runs spend or where they go: %w", slug, strings.Join(changed, ", "), err)}
	}
	return nil
}

// writeBotCredentialRefusal answers a botCredentialWriteRefusal as the
// chokepoint's refusal it carries, and reports whether err was one.
func (s *Server) writeBotCredentialRefusal(w http.ResponseWriter, r *http.Request, err error) bool {
	if errors.Is(err, errBotAnswered) {
		return true
	}
	var refused botCredentialWriteRefusal
	if !errors.As(err, &refused) {
		return false
	}
	s.derivationError(w, r, refused.err)
	return true
}
