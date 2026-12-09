package bots

import (
	"bytes"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/SocialGouv/iterion/pkg/backend/secretguard"
	"github.com/SocialGouv/iterion/pkg/store"
)

// The pull request every arm_automerge scenario is about, and the account
// the server's forge connection speaks as (the viewer: whoever the
// publish-review verdict armed as).
const (
	amRepo     = "acme/widgets"
	amNumber   = 7
	amBotLogin = "acme-vetty[bot]"
	amNodeID   = "PR_node_1"
)

// amSHA pads a hex prefix to a full 40-hex commit id: the forge serves full
// ids, and the run-grant gestures refuse anything else.
func amSHA(prefix string) string { return prefix + strings.Repeat("0", 40-len(prefix)) }

var (
	// amHead is the head this run audited and gated.
	amHead = amSHA("d34db33f")
	// amMoved is a head nobody audited: a push after the gate.
	amMoved = amSHA("b33fb33f")
)

// amArm is what post_feedback hands arm_automerge about the arming: the
// publish-review verdict asked the server to arm, and the server's answer.
type amArm struct {
	armed bool
	note  string
}

// serverArmed: the server armed on this run's publish, pinned to the
// audited head.
var serverArmed = amArm{true, "arming asked of the server, pinned to " + amHead[:12]}

// serverRefused: the server did not arm, for the reason it gave.
func serverRefused(why string) amArm { return amArm{false, "the server did not arm: " + why} }

// amMutation is one GraphQL mutation the stub GitHub received (from the
// server's provider client, through the gateway), with the head it pinned.
type amMutation struct {
	name string
	oid  string
}

// amForge is a stub GitHub (GraphQL at /graphql) holding one pull request,
// answering the queries and mutations the provider client
// (pkg/forge/github run_reads.go, run_merge.go) sends for the run-grant
// endpoints arm_automerge calls.
//
// `seq` is the pull request as the bot's successive merge_state reads see it:
// the k-th read through the gate-history endpoint switches the forge to
// seq[k-1] (the last one stays). The server's own reads — the merge state a
// gesture re-reads before acting — see the forge as it stands, so a state
// change scripted for the bot's next read never leaks into a gesture's
// check. `tip`, when set, is the head the forge holds outside the bot's
// reads: a push landing after the bot's last read and before its gesture.
// The mutations act on the forge (a disarm clears the arming, a dequeue the
// queue entry, an enqueue queues, a merge merges), and a pinned merge or
// enqueue on a head that is not the tip is refused, as the real API refuses
// a stale expectedHeadOid.
type amForge struct {
	t *testing.T
	g *grantGateway

	mu         sync.Mutex
	seq        []map[string]any
	cur        map[string]any
	botReads   int
	botReading bool
	tip        string
	// queue: the base branch merges through a merge queue.
	queue bool
	// verdict is the state of the gate verdict this grant posted on the
	// first state's head ("" = success, "none" = the grant posted none).
	verdict string
	// noBearer: the script runs without the grant bearer in its environment.
	noBearer bool
	// failMerge is the HTTP status the merge mutation answers in transport
	// (0: it does not fail).
	failMerge int

	// The check rollup on the head: its contexts (nil answers a null rollup),
	// the commit it is about ("" = the served head), whether the contexts run
	// past the page naming no next one, whether the read answers FORBIDDEN
	// beside the data, and what every read after the first answers.
	rollupNodes     []map[string]any
	rollupOID       string
	rollupHasNext   bool
	rollupForbidden bool
	rollupThen      []map[string]any
	rollupReads     int

	requests  int
	mutations []amMutation
}

func newAMForge(t *testing.T, seq ...map[string]any) *amForge {
	t.Helper()
	if len(seq) == 0 {
		t.Fatal("newAMForge needs the pull request's state")
	}
	return &amForge{t: t, seq: seq, cur: maps.Clone(seq[0])}
}

// withRollup sets the check rollup on the head.
func (f *amForge) withRollup(oid string, nodes ...map[string]any) *amForge {
	f.rollupOID, f.rollupNodes = oid, nodes
	return f
}

// head is the head the forge serves to the current reader.
func (f *amForge) head() string {
	if f.tip != "" && !f.botReading {
		return f.tip
	}
	h, _ := f.cur["headRefOid"].(string)
	return h
}

var (
	amPinned      = regexp.MustCompile(`expectedHeadOid:\s*\$oid`)
	amDequeueByID = regexp.MustCompile(`input:\s*\{\s*id:\s*\$id`)
	amNodeIDRead  = regexp.MustCompile(`pullRequest\(number:\s*\$number\)\s*\{\s*id\s*\}`)
)

func (f *amForge) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	t := f.t
	raw, _ := io.ReadAll(r.Body)
	var body struct {
		Query     string         `json:"query"`
		Variables map[string]any `json:"variables"`
	}
	if err := json.Unmarshal(raw, &body); err != nil || r.URL.Path != "/graphql" {
		t.Errorf("the forge received %s %s (%q): arm_automerge's forge traffic is the provider's GraphQL", r.Method, r.URL.Path, raw)
		w.WriteHeader(http.StatusNotFound)
		return
	}
	// The run holds no forge credential: only the gateway, with the
	// server-side one, reaches the forge.
	if got := r.Header.Get("Authorization"); got != "Bearer ghs_server_side" {
		t.Errorf("the forge was reached with Authorization %q, want the server's credential only", got)
	}
	// A query corrupted into invalid GraphQL would pass a stub answering
	// anything while the real API rejects it. A query without variables
	// (the viewer read) has no separator to check.
	if msg := assertValidGraphQL(body.Query); strings.Contains(body.Query, "$") && msg != "" {
		t.Errorf("invalid GraphQL sent: %s\nquery: %s", msg, body.Query)
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	// mergeStateStatus is preview-gated: the real API rejects the query
	// without the media type.
	if strings.Contains(body.Query, "mergeStateStatus") && !strings.Contains(r.Header.Get("Accept"), "merge-info-preview") {
		t.Errorf("mergeStateStatus queried without the merge-info-preview Accept header")
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests++
	w.Header().Set("Content-Type", "application/json")
	data := func(d any) { _ = json.NewEncoder(w).Encode(map[string]any{"data": d}) }
	switch {
	case strings.HasPrefix(strings.TrimSpace(body.Query), "mutation"):
		f.mutate(w, body.Query, body.Variables, data)
	case strings.Contains(body.Query, "statusCheckRollup"):
		oid := f.rollupOID
		if oid == "" {
			oid = f.head()
		}
		nodes := f.rollupNodes
		if f.rollupReads > 0 && f.rollupThen != nil {
			nodes = f.rollupThen
		}
		f.rollupReads++
		var sc any
		if nodes != nil {
			total := len(nodes)
			if f.rollupHasNext {
				total++
			}
			sc = map[string]any{"contexts": map[string]any{"totalCount": total,
				"pageInfo": map[string]any{"hasNextPage": f.rollupHasNext}, "nodes": nodes}}
		}
		answer := map[string]any{"data": map[string]any{"repository": map[string]any{
			"pullRequest": map[string]any{"commits": map[string]any{"nodes": []any{
				map[string]any{"commit": map[string]any{"oid": oid, "statusCheckRollup": sc}}}}}}}}
		if f.rollupForbidden {
			answer["errors"] = []map[string]any{{"type": "FORBIDDEN", "message": "Resource not accessible by integration",
				"path": []any{"repository", "pullRequest", "commits", "nodes", 0, "commit", "statusCheckRollup"}}}
		}
		_ = json.NewEncoder(w).Encode(answer)
	case strings.Contains(body.Query, "mergeQueue("):
		var mq any
		if f.queue {
			mq = map[string]any{"id": "MQ_1"}
		}
		data(map[string]any{"repository": map[string]any{"mergeQueue": mq}})
	case strings.Contains(body.Query, "mergeStateStatus"):
		// Ownership is read from the forge, never assumed: the merge state
		// must ask who armed.
		if !regexp.MustCompile(`autoMergeRequest\s*\{[^}]*enabledBy\s*\{\s*login\s*\}`).MatchString(body.Query) {
			t.Errorf("the merge state read does not request the arming's owner: %s", body.Query)
		}
		pr := map[string]any{"state": "OPEN", "isDraft": false}
		for k, v := range f.cur {
			if !strings.HasPrefix(k, "__") {
				pr[k] = v
			}
		}
		pr["headRefOid"] = f.head()
		repo := map[string]any{"mergeCommitAllowed": true, "squashMergeAllowed": true, "rebaseMergeAllowed": true, "pullRequest": pr}
		// __autoMergeAllowed is the repository's switch (on unless a state
		// says otherwise; nil: the forge does not say).
		if v, ok := f.cur["__autoMergeAllowed"]; !ok {
			repo["autoMergeAllowed"] = true
		} else if v != nil {
			repo["autoMergeAllowed"] = v
		}
		data(map[string]any{"repository": repo})
	case strings.Contains(body.Query, "viewer"):
		if !regexp.MustCompile(`viewer\s*\{\s*login`).MatchString(body.Query) {
			t.Errorf("the viewer read does not request its login: %s", body.Query)
		}
		data(map[string]any{"viewer": map[string]any{"login": amBotLogin, "databaseId": 4242}})
	case amNodeIDRead.MatchString(body.Query):
		data(map[string]any{"repository": map[string]any{"pullRequest": map[string]any{"id": f.cur["id"]}}})
	default:
		t.Errorf("unhandled query reached the forge: %s", body.Query)
		w.WriteHeader(http.StatusBadRequest)
	}
}

// mutate answers one mutation: it records it, refuses a stale pin and acts
// on the forge.
func (f *amForge) mutate(w http.ResponseWriter, q string, vars map[string]any, data func(any)) {
	t := f.t
	name := ""
	for _, n := range []string{"disablePullRequestAutoMerge", "enablePullRequestAutoMerge", "dequeuePullRequest", "enqueuePullRequest", "mergePullRequest"} {
		if strings.Contains(q, n) {
			name = n
			break
		}
	}
	oid, _ := vars["oid"].(string)
	f.mutations = append(f.mutations, amMutation{name, oid})
	if vars["id"] != f.cur["id"] {
		t.Errorf("%s names pull request %v, want %v", name, vars["id"], f.cur["id"])
	}
	switch name {
	case "mergePullRequest", "enqueuePullRequest":
		// The gesture itself carries the pin, bound to the oid variable.
		if !amPinned.MatchString(q) {
			t.Errorf("%s is not pinned to the oid variable: %s", name, q)
		}
		if name == "mergePullRequest" && f.failMerge != 0 {
			w.WriteHeader(f.failMerge)
			_, _ = w.Write([]byte(`{"message":"upstream failure"}`))
			return
		}
		if oid != f.head() {
			_ = json.NewEncoder(w).Encode(map[string]any{"errors": []map[string]any{{"type": "UNPROCESSABLE",
				"message": "Expected head oid " + oid + " does not match the head of the pull request"}}})
			return
		}
		if name == "mergePullRequest" {
			f.cur["state"] = "MERGED"
		} else {
			f.cur["mergeQueueEntry"] = map[string]any{"position": 1, "state": "QUEUED"}
		}
	case "dequeuePullRequest":
		// The dequeue door names the pull request by `id`, not
		// pullRequestId: the API rejects the latter.
		if !amDequeueByID.MatchString(q) {
			t.Errorf("dequeue mutation does not pass the pull request as id: %s", q)
		}
		f.cur["mergeQueueEntry"] = nil
	case "disablePullRequestAutoMerge":
		f.cur["autoMergeRequest"] = nil
	default:
		// arm_automerge never arms: the arming is the publish-review
		// verdict's, placed by the server.
		t.Errorf("arm_automerge reached the forge with %q: %s", name, q)
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	data(map[string]any{name: map[string]any{"clientMutationId": nil}})
}

// front stands before the gateway's gate-history endpoint: it advances the
// scripted state on each of the bot's merge_state reads, and marks the
// bot's reads (they see the audited head; the server's own see the tip).
func (f *amForge) front(t *testing.T, g *grantGateway) string {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body struct {
			Kind string `json:"kind"`
		}
		_ = json.Unmarshal(raw, &body)
		f.mu.Lock()
		if body.Kind == "merge_state" {
			f.botReads++
			if f.botReads >= 2 && f.botReads <= len(f.seq) {
				f.cur = maps.Clone(f.seq[f.botReads-1])
			}
		}
		f.botReading = true
		f.mu.Unlock()
		defer func() {
			f.mu.Lock()
			f.botReading = false
			f.mu.Unlock()
		}()
		req, err := http.NewRequest(http.MethodPost, g.URL("gate-history"), bytes.NewReader(raw))
		if err != nil {
			t.Errorf("forward to the gateway: %v", err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		req.Header = r.Header.Clone()
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Errorf("forward to the gateway: %v", err)
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		w.Header().Set("Content-Type", resp.Header.Get("Content-Type"))
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	}))
	t.Cleanup(srv.Close)
	return srv.URL + "/api/v1/forge/gate-history"
}

// run drives arm_automerge's script against this forge, through the
// run-grant gateway, and returns its automerge_output.
func (f *amForge) run(t *testing.T, script string, subs map[string]string, arm amArm) map[string]any {
	t.Helper()
	g := newGrantGateway(t, f, amRepo, amNumber)
	f.g = g
	switch head0, _ := f.seq[0]["headRefOid"].(string); f.verdict {
	case "":
		g.SetVerdict(head0, "success")
	case "none":
	default:
		g.SetVerdict(head0, f.verdict)
	}
	base := map[string]string{
		"{{vars.arm_automerge}}": "True",
		// Legacy node input: missing refs render as null (the Python shim
		// maps it to None). The ownership scenarios set the new-launch
		// default.
		"{{vars.respect_human_arming}}": "null",
		"{{vars.automerge_method}}":     `"squash"`,
		"{{input.pr_url}}":              `"https://github.com/acme/widgets/pull/7"`,
		"{{input.verdict}}":             `"committed"`,
		"{{input.gate_posted}}":         "True",
		"{{input.gate_state}}":          `"success"`,
		"{{input.gate_sha}}":            quoted(amHead),
		"{{input.audited_sha}}":         quoted(amHead),
		"{{input.committed_sha}}":       `""`,
		"{{input.merge_armed}}":         "False",
		"{{input.arm_note}}":            quoted(arm.note),
		// Producers that do not map it (post_feedback's edge) render null.
		"{{input.standby}}":              "null",
		"{{vars.gate_enabled}}":          "True",
		"{{vars.automerge_on_unstable}}": `"merge"`,
		"{{vars.automerge_settle_s}}":    "600",
		"{{vars.gate_context}}":          `"vetty/deps"`,
	}
	if arm.armed {
		base["{{input.merge_armed}}"] = "True"
	}
	maps.Copy(base, g.Subs())
	base["{{vars.forge_gate_history_url}}"] = quoted(f.front(t, g))
	maps.Copy(base, subs)
	body := script
	for ref, val := range base {
		body = strings.ReplaceAll(body, ref, val)
	}
	if strings.Contains(body, "{{") {
		t.Fatalf("unsubstituted ref: %s", firstRef(body))
	}
	// The bearer reaches the script by environment, never inlined.
	if strings.Contains(body, grantBearer) {
		t.Fatal("the grant bearer is inlined in the script body")
	}
	file, err := os.CreateTemp(t.TempDir(), "arm-*.py")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString(body); err != nil {
		t.Fatal(err)
	}
	file.Close()
	cmd := exec.Command("python3", file.Name())
	placeholder := secretguard.PlaceholderForName(store.ForgePublishTokenVar) + "="
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, placeholder) {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	if !f.noBearer {
		cmd.Env = append(cmd.Env, g.Env())
	}
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("arm_automerge failed: %v (out %q)", err, out)
	}
	var res map[string]any
	if err := json.Unmarshal(out, &res); err != nil {
		t.Fatalf("output is not automerge_output JSON: %v (%q)", err, out)
	}
	// Every call presents the grant: its bearer, this run, the grant's pull
	// request.
	for _, c := range g.Calls() {
		switch c.Code {
		case "forge_grant_unknown", "forge_run_not_grant_holder", "forge_repo_outside_grant", "forge_pull_outside_grant", "bad_request", "method":
			t.Errorf("a run-grant call was refused as outside the grant: %s %v (%s)", c.Endpoint, c.Body, c.Code)
		}
	}
	return res
}

// names is the forge's mutations, in order.
func (f *amForge) names() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, m := range f.mutations {
		out = append(out, m.name)
	}
	return strings.Join(out, ",")
}

// sent reports whether the forge received the mutation.
func (f *amForge) sent(name string) bool {
	return slices.Contains(strings.Split(f.names(), ","), name)
}

// landed returns the heads the mutation was sent pinned to.
func (f *amForge) landed(name string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, m := range f.mutations {
		if m.name == name {
			out = append(out, m.oid)
		}
	}
	return out
}

// touched reports whether anything reached the gateway or the forge.
func (f *amForge) touched() bool {
	f.mu.Lock()
	n := f.requests
	f.mu.Unlock()
	return n != 0 || (f.g != nil && len(f.g.Calls()) != 0)
}

// gestured reports whether the bot asked the gateway for the merge gesture,
// answered or refused.
func (f *amForge) gestured(endpoint string) bool {
	for _, c := range f.g.Calls() {
		if c.Endpoint == endpoint {
			return true
		}
	}
	return false
}

// TestDepUpdateGuardArmAutomerge pins the one node in the fleet that can end
// with code merged into a default branch. It never ARMS: the arming is the
// publish-review verdict's (post_feedback asks it, the server places it
// pinned to the audited head) and this node reads what became of it
// (merge_armed / arm_note). What it still decides, through the run's grant:
//
//   - it never merges past a REQUIRED check: an arming the server placed is
//     left to the forge; where none was placed, a merge-queue base gets an
//     enqueue pinned to the reviewed head, and a direct merge pinned to the
//     reviewed head happens only when there is no queue and the forge
//     itself reports CLEAN (or UNSTABLE under the policy), on a repository
//     that allows auto-merge;
//   - it is fail-closed everywhere: off by default, green verdict required,
//     the gate must actually have landed green, GitHub only, a grant
//     required, and every refusal carries a reason so an un-merged PR is
//     never a mystery;
//   - it takes down what this run's revision committed to when it refuses,
//     and only that: another actor's arming survives under
//     respect_human_arming, and a newer revision's commitment is not its to
//     touch.
func TestDepUpdateGuardArmAutomerge(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not on PATH")
	}
	script := toolScript(t, "dep-update-guard/main.bot", "arm_automerge")
	// Mutation: change/remove the declaration's true default. Old node inputs
	// may omit the var, but every NEW launch must respect the other actor.
	t.Run("new launches respect human arming by default", func(t *testing.T) {
		v := compilePlanPhaseBot(t, "dep-update-guard").Vars["respect_human_arming"]
		if v == nil || !v.HasDefault || v.Default != true {
			t.Fatalf("respect_human_arming must default to true, got %+v", v)
		}
	})

	// The REST merge endpoint merges whatever the state; it must not appear at
	// all. And the node holds no forge credential: nothing reaches GitHub but
	// the server.
	for _, forbidden := range []string{`/merge"`, "/merge'", "/merge%s", "/merge?", "api.github.com", "forge_token", "Authorization"} {
		if strings.Contains(script, forbidden) {
			t.Fatalf("arm_automerge must not reference %q: its forge traffic is the run grant's", forbidden)
		}
	}

	// blocked is the state where checks are still running: auto-merge is
	// exactly what it is for.
	blocked := map[string]any{
		"id": amNodeID, "headRefOid": amHead, "baseRefName": "main",
		"autoMergeRequest": nil, "mergeQueueEntry": nil,
		"mergeable": "MERGEABLE", "mergeStateStatus": "BLOCKED",
	}
	withState := func(over map[string]any) map[string]any {
		pr := maps.Clone(blocked)
		maps.Copy(pr, over)
		return pr
	}
	clean := withState(map[string]any{"mergeStateStatus": "CLEAN"})
	const cleanRefusal = "Pull request Pull request is in clean status"
	sub := func(kv ...string) map[string]string {
		m := map[string]string{}
		for i := 0; i+1 < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		return m
	}

	t.Run("checks still pending, the server armed on the publish: armed, no gesture", func(t *testing.T) {
		f := newAMForge(t, blocked)
		res := f.run(t, script, nil, serverArmed)
		if res["armed"] != true {
			t.Fatalf("want armed, got %v", res)
		}
		// The whole guarantee: with a check still pending, nothing merges,
		// and nothing but reads reaches the forge.
		if got := f.names(); got != "" {
			t.Fatalf("the node sent %s on a pull request the server armed", got)
		}
		if g := f.g.Gestures(); len(g) != 0 {
			t.Fatalf("the node took gestures %v on a pull request the server armed", g)
		}
		if reason, _ := res["reason"].(string); !strings.Contains(reason, "armed by the server") || !strings.Contains(reason, amHead[:12]) {
			t.Errorf("reason = %q, want it to say the server armed, pinned to the audited head", reason)
		}
	})

	// The ordinary no-queue case: the audit outlives CI, so the forge has
	// nothing left to wait for and the server's arming was refused ("clean
	// status"). That refusal routes to the pinned direct merge, under the
	// gate verdict this grant posted.
	t.Run("forge reports CLEAN: arm refused, merges pinned to the reviewed head", func(t *testing.T) {
		f := newAMForge(t, clean)
		res := f.run(t, script, nil, serverRefused(cleanRefusal))
		if res["armed"] != true {
			t.Fatalf("want merged, got %v", res)
		}
		if got := f.landed("mergePullRequest"); len(got) != 1 || got[0] != amHead {
			t.Fatalf("want one merge pinned to the reviewed head %s, got %v", amHead, got)
		}
		if g := f.g.Gestures(); !slices.Equal(g, []string{"merge-now@" + amHead}) {
			t.Errorf("gestures = %v, want one merge-now on the full reviewed head", g)
		}
		for _, c := range f.g.Calls() {
			if c.Endpoint == "merge-now" && c.Body["method"] != "squash" {
				t.Errorf("merge-now method = %v, want automerge_method squash", c.Body["method"])
			}
		}
	})

	// The server merges only on the head its grant's gate verdict landed
	// green on. Without it the merge is refused, and the node says why.
	// Mutation (server side, the gateway double): drop the verdict check in
	// merge -> this row merges.
	for _, verdict := range []string{"none", "failure"} {
		t.Run("CLEAN, no green gate verdict of this grant ("+verdict+"): not merged, says so", func(t *testing.T) {
			f := newAMForge(t, clean)
			f.verdict = verdict
			res := f.run(t, script, nil, serverRefused(cleanRefusal))
			if f.sent("mergePullRequest") || res["armed"] != false {
				t.Fatalf("merged without this grant's green gate verdict: %v (%s)", res, f.names())
			}
			if !f.gestured("merge-now") {
				t.Fatal("the merge-now gesture was never asked — this row proves nothing about the server's refusal")
			}
			if reason, _ := res["reason"].(string); !strings.Contains(reason, "forge_merge_no_green_gate_verdict") {
				t.Errorf("reason = %q, want it to carry the server's refusal", reason)
			}
		})
	}

	t.Run("arming refused, the state flips to CLEAN by the re-read: merges", func(t *testing.T) {
		// The state can flip between the publish and the classification;
		// the refusal is classified by re-reading, never by its message.
		f := newAMForge(t, blocked, clean)
		res := f.run(t, script, nil, serverRefused("Pull request is in blocked status"))
		if res["armed"] != true || !f.sent("mergePullRequest") {
			t.Fatalf("want merged after the re-read, got %v (%s)", res, f.names())
		}
	})

	t.Run("CLEAN but conflicting: merges nothing", func(t *testing.T) {
		f := newAMForge(t, withState(map[string]any{"mergeStateStatus": "CLEAN", "mergeable": "CONFLICTING"}))
		res := f.run(t, script, nil, serverRefused(cleanRefusal))
		if f.gestured("merge-now") || f.sent("mergePullRequest") {
			t.Fatal("merged a conflicting PR")
		}
		if res["armed"] != false {
			t.Errorf("want a refusal with a reason, got %v", res)
		}
	})

	// The audit takes minutes. A rebase or force-push in that window produces a
	// head no auditor has seen, and the forge does NOT hold it back. The
	// grant's verdict here sits on the moved head, so only the node's own
	// vouching refuses.
	t.Run("branch moved after the gate: merges nothing", func(t *testing.T) {
		f := newAMForge(t, withState(map[string]any{"mergeStateStatus": "CLEAN", "headRefOid": amMoved}))
		res := f.run(t, script, nil, serverRefused(cleanRefusal))
		if f.gestured("merge-now") || res["armed"] != false {
			t.Fatalf("merged a head that was never audited: %v", res)
		}
		if reason, _ := res["reason"].(string); !strings.Contains(reason, "moved after the audit") {
			t.Errorf("reason = %q, want it to name the moved branch", reason)
		}
	})

	// gate_sha is the head the FORGE reported when the server posted the
	// status, not something this run vouched for.
	t.Run("gate landed on a foreign commit: merges nothing", func(t *testing.T) {
		foreign := amSHA("f0e1a005")
		f := newAMForge(t, withState(map[string]any{"mergeStateStatus": "CLEAN", "headRefOid": foreign}))
		res := f.run(t, script, sub("{{input.gate_sha}}", quoted(foreign)), serverRefused(cleanRefusal))
		if f.gestured("merge-now") || res["armed"] != false {
			t.Fatalf("merged a commit the gate covered but this run never audited: %v", res)
		}
		if reason, _ := res["reason"].(string); !strings.Contains(reason, "this run audited") {
			t.Errorf("reason = %q, want it to name the disagreement", reason)
		}
	})

	// The commit agent reports the ABBREVIATED sha `git commit` printed. The
	// shas compare on their common prefix, and the gesture is pinned to the
	// forge's FULL head (the server refuses anything shorter). Mutation:
	// vouched_sha `return head` -> `return mine` -> the gesture carries the
	// abbreviated sha and the server refuses it.
	t.Run("aligned bump: an abbreviated committed sha still merges, pinned to the full head", func(t *testing.T) {
		full := amSHA("a11ced00c0ffee")
		f := newAMForge(t, withState(map[string]any{"mergeStateStatus": "CLEAN", "headRefOid": full}))
		res := f.run(t, script, sub("{{input.gate_sha}}", quoted(full), "{{input.audited_sha}}", `"a11ced00"`,
			"{{input.committed_sha}}", `"a11ced00"`), serverRefused(cleanRefusal))
		if res["armed"] != true {
			t.Fatalf("refused the merge on an abbreviated sha: %v", res)
		}
		if g := f.g.Gestures(); !slices.Equal(g, []string{"merge-now@" + full}) {
			t.Fatalf("gestures = %v, want one merge-now pinned to the full head %s", g, full)
		}
	})

	// A prefix shorter than git's own floor must NOT be treated as a match.
	t.Run("a too-short sha is refused, not guessed", func(t *testing.T) {
		full := amSHA("a11ce0")
		f := newAMForge(t, withState(map[string]any{"mergeStateStatus": "CLEAN", "headRefOid": full}))
		res := f.run(t, script, sub("{{input.gate_sha}}", quoted(full), "{{input.audited_sha}}", `"a11ce0"`,
			"{{input.committed_sha}}", `"a11ce0"`), serverRefused(cleanRefusal))
		if f.gestured("merge-now") || res["armed"] != false {
			t.Fatalf("merged on a 6-hex prefix: %v", res)
		}
	})

	// When the bot pushed an alignment, THAT is the commit it vouches for.
	t.Run("aligned bump: merges the commit it pushed", func(t *testing.T) {
		aligned := amSHA("a11ced00")
		f := newAMForge(t, withState(map[string]any{"mergeStateStatus": "CLEAN", "headRefOid": aligned}))
		res := f.run(t, script, sub("{{input.gate_sha}}", quoted(aligned), "{{input.audited_sha}}", quoted(aligned),
			"{{input.committed_sha}}", quoted(aligned)), serverRefused(cleanRefusal))
		if got := f.landed("mergePullRequest"); res["armed"] != true || len(got) != 1 || got[0] != aligned {
			t.Fatalf("the commit Vetty pushed and gated must be mergeable: %v (%v)", res, got)
		}
	})

	// A repin carried the verdict onto the head a pure rebase produced, after
	// this run had pushed its alignment: post_feedback's pin (audited_sha)
	// says so. Mutation: let committed_sha outrank audited_sha again
	// (`mine = s(audited_sha) or s(committed_sha)` -> `mine =
	// s(committed_sha) or s(audited_sha)`) -> the run refuses the head it
	// just gated.
	t.Run("a repinned verdict merges the head it was carried onto", func(t *testing.T) {
		f := newAMForge(t, clean).withRollup("", liveCheckRun(map[string]any{"__typename": "CheckRun", "name": "ci/test",
			"status": "COMPLETED", "conclusion": "SUCCESS", "isRequired": true}))
		res := f.run(t, script, sub("{{input.verdict}}", `"carried"`, "{{input.committed_sha}}", quoted(amSHA("a11ced00"))),
			serverRefused(cleanRefusal))
		if got := f.landed("mergePullRequest"); res["armed"] != true || len(got) != 1 || got[0] != amHead {
			t.Fatalf("the head the verdict was repinned onto was not merged: %v (%v)", res, got)
		}
	})

	t.Run("no gated sha: merges nothing", func(t *testing.T) {
		f := newAMForge(t, clean)
		res := f.run(t, script, sub("{{input.gate_sha}}", `""`), serverRefused(cleanRefusal))
		if f.gestured("merge-now") || res["armed"] != false {
			t.Fatalf("merged with no audited sha to pin to: %v", res)
		}
	})

	t.Run("blocked and arming refused for another reason: reports it", func(t *testing.T) {
		// Only a state with nothing left to wait for merges; any other
		// refusal surfaces, never retried into a merge.
		const why = "Base branch was modified. Review and try the merge again."
		f := newAMForge(t, blocked)
		res := f.run(t, script, nil, serverRefused(why))
		if f.gestured("merge-now") || res["armed"] != false {
			t.Fatalf("merged a BLOCKED PR after a refused arming: %v", res)
		}
		if reason, _ := res["reason"].(string); !strings.Contains(reason, why) {
			t.Errorf("reason = %q, want the server's refusal", reason)
		}
	})

	// A merge queue rejects direct merges outright: where the server did not
	// arm, the queue's own door, pinned to the audited head.
	t.Run("queue repo, arming refused: enqueues pinned, never merges directly", func(t *testing.T) {
		f := newAMForge(t, clean)
		f.queue = true
		res := f.run(t, script, nil, serverRefused("Pull request is already in clean status"))
		if res["armed"] != true {
			t.Fatalf("want enqueued, got %v", res)
		}
		if got := f.landed("enqueuePullRequest"); len(got) != 1 || got[0] != amHead {
			t.Fatalf("want one enqueue pinned to %s, got %v", amHead, got)
		}
		if f.gestured("merge-now") || f.sent("mergePullRequest") {
			t.Fatal("direct-merged on a queue-protected base")
		}
		if reason, _ := res["reason"].(string); !strings.Contains(reason, "merge queue") {
			t.Errorf("reason = %q, want it to say the queue decides from here", reason)
		}
	})

	t.Run("queue repo, branch moved after the gate: enqueues nothing", func(t *testing.T) {
		f := newAMForge(t, withState(map[string]any{"mergeStateStatus": "CLEAN", "headRefOid": amMoved}))
		f.queue = true
		res := f.run(t, script, nil, serverRefused(cleanRefusal))
		if f.gestured("merge-enqueue") || res["armed"] != false {
			t.Fatalf("enqueued a head that was never audited: %v", res)
		}
	})

	t.Run("already in the merge queue: touches nothing", func(t *testing.T) {
		f := newAMForge(t, withState(map[string]any{"mergeQueueEntry": map[string]any{"position": 1, "state": "QUEUED"}}))
		f.queue = true
		res := f.run(t, script, nil, serverRefused("Pull request is in the merge queue"))
		if res["armed"] != true {
			t.Fatalf("want acknowledged as armed, got %v", res)
		}
		if got := f.names(); got != "" {
			t.Errorf("sent %s on a PR already queued", got)
		}
	})

	armedBy := func(login string) map[string]any {
		return withState(map[string]any{"autoMergeRequest": map[string]any{
			"enabledAt": "2026-09-22T09:00:00Z", "enabledBy": map[string]any{"login": login},
		}})
	}
	// D1/log mutation: replace state_note["disarmed"] = login with an unknown
	// owner (or omit the owner from the preservation/superseding reason).
	assertNamed := func(t *testing.T, res map[string]any, login, action string) {
		t.Helper()
		reason, _ := res["reason"].(string)
		if !strings.Contains(reason, login) || !strings.Contains(reason, action) {
			t.Errorf("reason must name %q and %q, got %q", login, action, reason)
		}
	}
	// The note post_feedback hands over when it did not ask the server
	// because another actor's arming stands.
	preservedNote := amArm{false, "arming not asked: auto-merge arming by maintainer-alice preserved"}

	// W1 mutation: remove `and not preserve_arming(pr)` from stand_down. The
	// PR starts armed by a human; any mutation would destroy that decision.
	// Exercise both verdict refusals and the vouched_sha refusals.
	for _, tc := range []struct {
		name string
		subs map[string]string
		head string
	}{
		{"hold", sub("{{input.verdict}}", `"hold_security"`), ""},
		{"red gate", sub("{{input.gate_state}}", `"failure"`), ""},
		{"missing gate", sub("{{input.gate_posted}}", "False"), ""},
		{"foreign gate sha", sub("{{input.gate_sha}}", quoted(amSHA("b33fb33f"))), ""},
		{"moved head", nil, amMoved},
	} {
		t.Run("W1 human arming survives stand_down/"+tc.name, func(t *testing.T) {
			subs := sub("{{vars.respect_human_arming}}", "True")
			maps.Copy(subs, tc.subs)
			pr := armedBy("maintainer-alice")
			if tc.head != "" {
				pr["headRefOid"] = tc.head
			}
			f := newAMForge(t, pr)
			res := f.run(t, script, subs, preservedNote)
			if res["armed"] != false || f.names() != "" {
				t.Fatalf("a refusal must preserve the human arming without claiming its own: %v, mutations=%s", res, f.names())
			}
			assertNamed(t, res, "maintainer-alice", "preserved")
			if strings.Contains(res["reason"].(string), "re-arm by hand") {
				t.Error("an arming left standing must not ask its owner to re-arm it")
			}
		})
	}

	// W2 mutation: delete the login == viewer return in preserve_arming.
	// Protecting everyone would pass W1 but leave the bot's own arming alive.
	t.Run("W2 bot arming still stands down", func(t *testing.T) {
		f := newAMForge(t, armedBy(amBotLogin))
		res := f.run(t, script, sub("{{vars.respect_human_arming}}", "True", "{{input.verdict}}", `"hold_security"`), amArm{})
		if got := f.names(); got != "disablePullRequestAutoMerge" || res["armed"] != false {
			t.Fatalf("want exactly the usual disarm, got %s (%v)", got, res)
		}
		if g := f.g.Gestures(); !slices.Equal(g, []string{"merge-disarm@" + amHead}) {
			t.Errorf("gestures = %v, want one merge-disarm on this run's revision", g)
		}
		assertNamed(t, res, amBotLogin, "disarmed and NOT replaced")
	})

	// W3 mutation: remove the preserve_arming early exit in the arm path
	// (`if preserve_arming(pr): out(True)` before `disarm(pr)`). The
	// maintainer's choice must not be taken down.
	t.Run("W3 human arming survives the arm path", func(t *testing.T) {
		f := newAMForge(t, armedBy("maintainer-alice"))
		res := f.run(t, script, sub("{{vars.respect_human_arming}}", "True"), preservedNote)
		if res["armed"] != true || f.names() != "" {
			t.Fatalf("want the existing arming standing, no mutation: %v, mutations=%s", res, f.names())
		}
		assertNamed(t, res, "maintainer-alice", "preserved")
	})

	// W3/re-read mutation: remove the preserve_arming check in merge_now. The
	// no-queue path re-reads the pull request before classifying it: an
	// arming placed between the publish and that read is OBSERVED there, and
	// its owner must survive the fallback merge too. The legacy policy and
	// the bot's own arming keep the merge, naming what it superseded.
	for _, policy := range []string{"True", "False", "null"} {
		for _, login := range []string{"maintainer-alice", amBotLogin} {
			t.Run("W3 re-read/mergePullRequest/"+policy+"/"+login, func(t *testing.T) {
				after := armedBy(login)
				after["mergeStateStatus"] = "CLEAN"
				f := newAMForge(t, blocked, after)
				res := f.run(t, script, sub("{{vars.respect_human_arming}}", policy), serverRefused(cleanRefusal))
				want := ""
				if policy != "True" || login == amBotLogin {
					want = "mergePullRequest"
					assertNamed(t, res, login, "superseded")
				} else {
					assertNamed(t, res, login, "preserved")
				}
				if got := f.names(); got != want || res["armed"] != true {
					t.Fatalf("want %q, got %q (%v)", want, got, res)
				}
			})
		}
	}
	// An arming standing at the first read is decided by the arm path (W3)
	// on a queue base too: the human's arming survives, the bot's own and
	// the legacy policy's are taken down and replaced by the pinned enqueue.
	for _, policy := range []string{"True", "False", "null"} {
		for _, login := range []string{"maintainer-alice", amBotLogin} {
			t.Run("W3 queue door/"+policy+"/"+login, func(t *testing.T) {
				f := newAMForge(t, armedBy(login))
				f.queue = true
				res := f.run(t, script, sub("{{vars.respect_human_arming}}", policy), serverRefused("Pull request already enabled for auto merge"))
				want := ""
				if policy != "True" || login == amBotLogin {
					want = "disablePullRequestAutoMerge,enqueuePullRequest"
					assertNamed(t, res, login, "was disarmed")
				} else {
					assertNamed(t, res, login, "preserved")
				}
				if got := f.names(); got != want || res["armed"] != true {
					t.Fatalf("want %q, got %q (%v)", want, got, res)
				}
			})
		}
	}
	// W3/re-read mutation on the queue door: remove the preserve_arming
	// check in enqueue_now. The queue door re-reads the pull request before
	// enqueuing: an arming placed between the arm path's read and that
	// re-read is OBSERVED only there, so only enqueue_now's check sees it.
	for _, policy := range []string{"True", "False", "null"} {
		for _, login := range []string{"maintainer-alice", amBotLogin} {
			t.Run("W3 re-read/enqueuePullRequest/"+policy+"/"+login, func(t *testing.T) {
				f := newAMForge(t, blocked, armedBy(login))
				f.queue = true
				res := f.run(t, script, sub("{{vars.respect_human_arming}}", policy), serverRefused("Pull request already enabled for auto merge"))
				want := ""
				if policy != "True" || login == amBotLogin {
					want = "enqueuePullRequest"
					assertNamed(t, res, login, "superseded")
				} else {
					assertNamed(t, res, login, "preserved")
				}
				if got := f.names(); got != want || res["armed"] != true {
					t.Fatalf("want %q, got %q (%v)", want, got, res)
				}
			})
		}
	}
	t.Run("W3 re-read after own disarm/mergePullRequest", func(t *testing.T) {
		after := armedBy("maintainer-alice")
		after["mergeStateStatus"] = "CLEAN"
		f := newAMForge(t, armedBy(amBotLogin), after)
		res := f.run(t, script, sub("{{vars.respect_human_arming}}", "True"), serverRefused(cleanRefusal))
		if res["armed"] != true || f.names() != "disablePullRequestAutoMerge" {
			t.Fatalf("want own disarm followed by preserving the new human arming: %v, %s", res, f.names())
		}
		assertNamed(t, res, amBotLogin, "was disarmed")
		assertNamed(t, res, "maintainer-alice", "preserved")
	})
	// The ownership guard must not move BEFORE vouching: a head that changed
	// is still refused, with the human arming preserved and named.
	for _, queue := range []bool{false, true} {
		name := "mergePullRequest"
		if queue {
			name = "enqueuePullRequest"
		}
		t.Run("W3 re-read moved head/"+name, func(t *testing.T) {
			moved := armedBy("maintainer-alice")
			moved["headRefOid"], moved["mergeStateStatus"] = amMoved, "CLEAN"
			seq := []map[string]any{blocked, moved}
			if queue {
				seq = seq[1:]
			}
			f := newAMForge(t, seq...)
			f.queue = queue
			res := f.run(t, script, sub("{{vars.respect_human_arming}}", "True"), serverRefused(cleanRefusal))
			if res["armed"] != false || f.names() != "" {
				t.Fatalf("a moved head must be refused without taking over the human arming: %v, %s", res, f.names())
			}
			assertNamed(t, res, "maintainer-alice", "preserved")
			if !strings.Contains(res["reason"].(string), "branch moved") {
				t.Fatalf("missing moved-head refusal: %v", res)
			}
		})
	}

	// The same ownership comparison on the arm path, case-insensitive: the
	// bot's own arming the server did not renew is taken down.
	t.Run("bot arming is taken down with respect enabled, case-insensitively", func(t *testing.T) {
		login := strings.ToUpper(amBotLogin)
		f := newAMForge(t, armedBy(login))
		res := f.run(t, script, sub("{{vars.respect_human_arming}}", "True"), serverRefused("the publish failed"))
		if got := f.names(); got != "disablePullRequestAutoMerge" || res["armed"] != false {
			t.Fatalf("want own arming taken down, got %s (%v)", got, res)
		}
		assertNamed(t, res, login, "was disarmed")
	})

	// W4 mutations: remove the respect_human_arming opt-out (false fails), or
	// treat null as true (the absent-input row fails). Assert the exact
	// ordered mutations and name WHO was displaced.
	for _, policy := range []string{"False", "null"} {
		for _, path := range []string{"stand_down", "arm", "no replacement"} {
			t.Run("W4 legacy policy/"+policy+"/"+path, func(t *testing.T) {
				subs := sub("{{vars.respect_human_arming}}", policy)
				pr, want, armed := armedBy("maintainer-alice"), "disablePullRequestAutoMerge", false
				switch path {
				case "stand_down":
					subs["{{input.verdict}}"] = `"hold_security"`
				case "arm":
					// CLEAN: the arming is taken down and the pinned merge
					// takes its place.
					pr["mergeStateStatus"] = "CLEAN"
					want, armed = "disablePullRequestAutoMerge,mergePullRequest", true
				}
				f := newAMForge(t, pr)
				res := f.run(t, script, subs, serverRefused(cleanRefusal))
				if got := f.names(); got != want || res["armed"] != armed {
					t.Fatalf("want %s and armed=%v, got %s (%v)", want, armed, got, res)
				}
				assertNamed(t, res, "maintainer-alice", "was disarmed")
			})
		}
	}

	// Ownership is the forge identity, not a hard-coded App or a [bot] suffix.
	// Mutation: classify every [bot] as ours, or compare empty owners as ours.
	for _, login := range []string{"another-app[bot]", ""} {
		for _, verdict := range []string{"clean", "hold_security"} {
			t.Run("external or unknown arming survives/"+login+"/"+verdict, func(t *testing.T) {
				f := newAMForge(t, armedBy(login))
				res := f.run(t, script, sub("{{vars.respect_human_arming}}", "True", "{{input.verdict}}", `"`+verdict+`"`), preservedNote)
				if got := f.names(); got != "" {
					t.Fatalf("unknown/external ownership permits no takeover, got %s", got)
				}
				ownerLabel := login
				if ownerLabel == "" {
					ownerLabel = "(unknown owner)"
				}
				assertNamed(t, res, ownerLabel, "preserved")
			})
		}
	}

	// Under the legacy policy an arming this run did not place cannot be
	// trusted: AutoMergeRequest exposes no expectedHeadOid, so "already
	// armed" says nothing about which commit the forge will merge. It is
	// taken down; on a queue base the pinned enqueue replaces it.
	opaque := withState(map[string]any{"autoMergeRequest": map[string]any{"enabledAt": "2026-09-22T09:00:00Z"}})
	t.Run("an existing arming is replaced by a pinned enqueue, never trusted", func(t *testing.T) {
		f := newAMForge(t, opaque)
		f.queue = true
		res := f.run(t, script, nil, serverRefused("the publish failed"))
		if got := f.names(); got != "disablePullRequestAutoMerge,enqueuePullRequest" || res["armed"] != true {
			t.Fatalf("an opaque arming must be DISARMED, then the audited head enqueued pinned: %s (%v)", got, res)
		}
		if got := f.landed("enqueuePullRequest"); got[0] != amHead {
			t.Errorf("enqueued on %s, want the audited head", got[0])
		}
	})

	// Taking an arming down is only defensible for the refusals that say the
	// head is NOT what was audited. Two structural exits of vouched_sha say
	// "the gate never ran / this run cannot name what it read": the head may
	// well still be the audited one, and nothing is taken down.
	for _, tc := range []struct {
		name string
		subs map[string]string
	}{
		{"the gate is off, so nothing can ever be vouched", sub("{{vars.gate_enabled}}", "False", "{{input.gate_sha}}", `""`)},
		{"this run cannot name the commit it audited", sub("{{input.audited_sha}}", `""`, "{{input.committed_sha}}", `""`)},
	} {
		t.Run("a STRUCTURAL refusal touches nothing: "+tc.name, func(t *testing.T) {
			f := newAMForge(t, opaque)
			res := f.run(t, script, tc.subs, serverRefused("the publish failed"))
			if res["armed"] != false {
				t.Fatalf("want a refusal, got %v", res)
			}
			if got := f.names(); got != "" {
				t.Errorf("%s: %s was sent by a pass that then refused — the PR is left bare (reason=%q)", tc.name, got, res["reason"])
			}
		})
	}

	// A failed gate on this run's own revision still stands down. A different
	// head belongs to its newer run, even when this older run cannot vouch for it.
	for _, tc := range []struct {
		name  string
		subs  map[string]string
		state map[string]any
		want  string
	}{
		{"the branch moved after the gate", nil,
			map[string]any{"headRefOid": amMoved, "autoMergeRequest": map[string]any{"enabledAt": "x"}}, ""},
		{"the gate landed on a commit this run never audited", sub("{{input.gate_sha}}", quoted(amSHA("0b5e55ed"))),
			map[string]any{"autoMergeRequest": map[string]any{"enabledAt": "x"}}, "disablePullRequestAutoMerge"},
		// Once the forge moves an armed PR into the queue, the arming is null
		// and a disarm is a no-op while the queue still merges the bump.
		{"the branch moved and the PR is already queued", nil,
			map[string]any{"headRefOid": amMoved, "mergeQueueEntry": map[string]any{"position": 1, "state": "QUEUED"}}, ""},
	} {
		t.Run("a gate refusal stays within its revision: "+tc.name, func(t *testing.T) {
			f := newAMForge(t, withState(tc.state))
			res := f.run(t, script, tc.subs, serverRefused(cleanRefusal))
			if res["armed"] != false {
				t.Fatalf("want a refusal, got %v", res)
			}
			if got := f.names(); got != tc.want {
				t.Fatalf("mutations = %q, want %q (reason=%q)", got, tc.want, res["reason"])
			}
			if tc.want != "" && !strings.Contains(res["reason"].(string), "re-arm by hand") {
				t.Errorf("%s: a PR left bare must say so, got %q", tc.name, res["reason"])
			}
		})
	}

	// An arming the node takes down without anything in its place is
	// reported, and the node claims nothing.
	t.Run("an arming taken down with nothing in its place reports it, and claims nothing", func(t *testing.T) {
		f := newAMForge(t, opaque)
		res := f.run(t, script, nil, serverRefused("Auto merge is not allowed for this repository"))
		if !f.sent("disablePullRequestAutoMerge") {
			t.Fatal("the disarm should have been sent")
		}
		if res["armed"] != false {
			t.Fatalf("a PR left bare must not report armed: %v", res)
		}
		if reason := res["reason"].(string); !strings.Contains(reason, "disarmed and NOT replaced") {
			t.Errorf("the reason must say the prior arming was removed and not replaced, got %q", reason)
		}
	})

	// A hold is a statement that this revision must NOT merge. An arming a
	// previous pass left behind outlives that statement unless something takes
	// it down.
	for _, tc := range []struct {
		name string
		subs map[string]string
	}{
		{"held bump", sub("{{input.verdict}}", `"hold_security"`)},
		{"unstable build", sub("{{input.verdict}}", `"hold_unstable"`)},
		{"alignment the credential may not push", sub("{{input.verdict}}", `"hold_delivery_permission"`)},
		// preflight_standdown's input: no verdict was published, so this is
		// the only thing standing between an earlier arming and a merge.
		{"preflight that did not answer", sub("{{input.verdict}}", `"preflight_unavailable"`, "{{input.gate_posted}}", "False",
			"{{input.gate_state}}", `""`, "{{input.gate_sha}}", `""`)},
		{"red gate", sub("{{input.gate_state}}", `"failure"`)},
		{"gate never landed", sub("{{input.gate_posted}}", "False")},
	} {
		t.Run("a refusal disarms what a previous pass armed: "+tc.name, func(t *testing.T) {
			f := newAMForge(t, opaque)
			res := f.run(t, script, tc.subs, amArm{})
			if res["armed"] != false {
				t.Fatalf("want a refusal, got %v", res)
			}
			if got := f.names(); got != "disablePullRequestAutoMerge" {
				t.Errorf("%s: mutations %q, want the disarm alone", tc.name, got)
			}
		})
	}

	// The queue half of the same scenario (#1633): once queued, the arming
	// is null, so the disarm alone is a no-op: the refusal dequeues.
	t.Run("a refusal dequeues what an earlier pass queued", func(t *testing.T) {
		f := newAMForge(t, withState(map[string]any{"mergeQueueEntry": map[string]any{"position": 1, "state": "QUEUED"}}))
		res := f.run(t, script, sub("{{input.verdict}}", `"hold_security"`), amArm{})
		if res["armed"] != false {
			t.Fatalf("want a refusal, got %v", res)
		}
		if got := f.names(); got != "dequeuePullRequest" {
			t.Errorf("mutations %q, want the dequeue alone", got)
		}
		if g := f.g.Gestures(); !slices.Equal(g, []string{"merge-dequeue@" + amHead}) {
			t.Errorf("gestures = %v, want one merge-dequeue on this run's revision", g)
		}
		if reason, _ := res["reason"].(string); !strings.Contains(reason, "removed from the merge queue") {
			t.Errorf("a PR taken out of the queue must say so, got %q", reason)
		}
	})

	// A run resumed after its push may hold against the old audited sha.
	// It must not disarm or dequeue a newer run on the now-current head.
	for _, verdict := range []string{"hold_lost_alignment", "hold_security", "committed"} {
		for _, current := range []string{amHead, amMoved, ""} {
			t.Run("stand-down belongs to its revision/"+verdict+"/"+current, func(t *testing.T) {
				f := newAMForge(t, withState(map[string]any{"headRefOid": current,
					"autoMergeRequest": map[string]any{"enabledBy": map[string]any{"login": amBotLogin}},
					"mergeQueueEntry":  map[string]any{"position": 1, "state": "QUEUED"}}))
				res := f.run(t, script, sub("{{input.verdict}}", `"`+verdict+`"`, "{{input.gate_state}}", `"failure"`), amArm{})
				want := ""
				if current == amHead {
					want = "disablePullRequestAutoMerge,dequeuePullRequest"
				}
				if got := f.names(); got != want {
					t.Fatalf("mutations %q, want %q: an old run changed the newer revision's commitment, or failed to stand down its own: %v", got, want, res)
				}
				if res["armed"] != false {
					t.Fatalf("a refusal must not arm: %v", res)
				}
			})
		}
	}

	// Off means no mandate, not "undo what someone else decided".
	t.Run("switched off: the forge is not touched, even to disarm", func(t *testing.T) {
		f := newAMForge(t, opaque)
		f.run(t, script, sub("{{vars.arm_automerge}}", "False"), amArm{})
		if f.touched() {
			t.Errorf("arm_automerge off must make no call, got %v", f.g.Calls())
		}
	})

	// `silent` marks the refusals that cannot reach the forge at all — no
	// mandate, wrong forge, no grant. The others DO read the pull request,
	// because a refusal has to take down an arming an earlier pass left.
	// `still` is the clause a refusal owes when it could not reach the forge
	// (#1635): a live arming may still stand with nobody able to take it down.
	for _, tc := range []struct {
		name     string
		subs     map[string]string
		noBearer bool
		want     string
		silent   bool
		still    string
	}{
		{"off by default", sub("{{vars.arm_automerge}}", "False"), false, "off", true, ""},
		{"held bump", sub("{{input.verdict}}", `"hold_security"`), false, "not green", false, ""},
		{"unstable build", sub("{{input.verdict}}", `"hold_unstable"`), false, "not green", false, ""},
		{"pending human decision", sub("{{input.verdict}}", `"needs_decision"`), false, "not green", false, ""},
		{"alignment missing from the branch", sub("{{input.verdict}}", `"hold_lost_alignment"`), false, "not green", false, ""},
		{"alignment the credential may not push", sub("{{input.verdict}}", `"hold_delivery_permission"`), false, "not green", false, ""},
		{"preflight that did not answer", sub("{{input.verdict}}", `"preflight_unavailable"`), false, "not green", false, ""},
		{"unknown verdict", sub("{{input.verdict}}", `"probably_fine"`), false, "not green", false, ""},
		{"gate never landed", sub("{{input.gate_posted}}", "False"), false, "did not land", false, ""},
		{"gate red", sub("{{input.gate_state}}", `"failure"`), false, "merge gate is failure", false, ""},
		{"non-github forge", sub("{{input.pr_url}}", `"https://gitlab.com/a/b/-/merge_requests/3"`), false, "GitHub-only", true, ""},
		{"no grant bearer", nil, true, "no publish grant", true, ""},
		{"no gate-history endpoint", sub("{{vars.forge_gate_history_url}}", `""`), false, "no publish grant", true, ""},
		{"held bump, non-github forge", sub("{{input.verdict}}", `"hold_security"`,
			"{{input.pr_url}}", `"https://gitlab.com/a/b/-/merge_requests/3"`), false, "not green", true, "may still stand"},
		{"held bump, GHES host the bot cannot speak to", sub("{{input.verdict}}", `"hold_security"`,
			"{{input.pr_url}}", `"https://github.acme.example/acme/widgets/pull/7"`), false, "not green", true, "may still stand"},
		{"held bump, no grant bearer", sub("{{input.verdict}}", `"hold_security"`), true, "not green", true, "may still stand"},
		{"held bump, unparseable pr_url", sub("{{input.verdict}}", `"hold_security"`,
			"{{input.pr_url}}", `"not a url"`), false, "not green", true, "may still stand"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAMForge(t, blocked)
			f.noBearer = tc.noBearer
			res := f.run(t, script, tc.subs, serverArmed)
			if res["armed"] != false {
				t.Fatalf("must not arm: %v", res)
			}
			reason, _ := res["reason"].(string)
			if !strings.Contains(reason, tc.want) {
				t.Errorf("reason = %q, want it to mention %q", reason, tc.want)
			}
			if tc.still != "" && !strings.Contains(reason, tc.still) {
				t.Errorf("reason = %q, want it to warn that a commitment %s — the refusal could not reach the forge", reason, tc.still)
			}
			// The property worth pinning on every refusal: nothing that could
			// land the bump was asked.
			for _, door := range []string{"merge-now", "merge-enqueue"} {
				if f.gestured(door) {
					t.Errorf("a refusal asked %s", door)
				}
			}
			if tc.silent && f.touched() {
				t.Errorf("must not touch the forge at all, made %v", f.g.Calls())
			}
		})
	}

	// The standby input: the head is already gated for its change, so this
	// run publishes no verdict, the server armed nothing for it and holds no
	// gate verdict of this run to merge behind. A commitment already on the
	// head stands as placed, never taken down; nothing new is armed, merged
	// or enqueued, and no merge gesture is even asked. Mutation: drop the
	// standby door (`if bool(standby):` -> `if False:`) -> every row red.
	standby := amArm{false, "standby: this run publishes no verdict, so it arms nothing"}
	for _, tc := range []struct {
		name     string
		pr       map[string]any
		queue    bool
		standing bool
		owner    string
	}{
		{"checks pending, nothing standing", blocked, false, false, ""},
		{"CLEAN, nothing standing", clean, false, false, ""},
		{"queue base, CLEAN, nothing standing", clean, true, false, ""},
		{"the earlier pass's arming stands", armedBy(amBotLogin), false, true, amBotLogin},
		{"the earlier pass's arming stands, legacy policy", armedBy(amBotLogin), false, true, amBotLogin},
		{"a human's arming stands", armedBy("maintainer-alice"), false, true, "maintainer-alice"},
	} {
		t.Run("standby: nothing armed or merged, a commitment stands as placed: "+tc.name, func(t *testing.T) {
			f := newAMForge(t, tc.pr)
			f.queue = tc.queue
			// The grant of a standby run posted no gate verdict.
			f.verdict = "none"
			policy := "True"
			if strings.HasSuffix(tc.name, "legacy policy") {
				policy = "null"
			}
			res := f.run(t, script, sub("{{vars.respect_human_arming}}", policy, "{{input.verdict}}", `"clean"`,
				"{{input.standby}}", "True"), standby)
			if got := f.names(); got != "" {
				t.Fatalf("a standby pass sent %s: %v", got, res)
			}
			for _, c := range f.g.Calls() {
				if strings.HasPrefix(c.Endpoint, "merge-") {
					t.Errorf("a standby pass asked %s: %v", c.Endpoint, res)
				}
			}
			if res["armed"] != tc.standing {
				t.Errorf("armed = %v, want %v (an arming standing on the head is reported, nothing else): %v", res["armed"], tc.standing, res)
			}
			reason, _ := res["reason"].(string)
			if !strings.Contains(reason, "standby") || strings.Contains(reason, "re-arm by hand") {
				t.Errorf("reason = %q, want the standby named and the pull request not left bare", reason)
			}
			if tc.standing {
				assertNamed(t, res, tc.owner, "stands as placed")
			}
		})
	}

	// An entry the forge serves with no detail ({}) is still an entry: the
	// provider's merge state carries it as an empty object. Mutation: test
	// it by truthiness (`is not None` -> a bare `pr.get(...)`) -> these rows
	// read the pull request as bare.
	t.Run("an empty queue entry is still queued: touches nothing", func(t *testing.T) {
		f := newAMForge(t, withState(map[string]any{"mergeQueueEntry": map[string]any{}}))
		f.queue = true
		res := f.run(t, script, nil, serverRefused("Pull request is in the merge queue"))
		if res["armed"] != true || f.names() != "" {
			t.Fatalf("want acknowledged as queued with nothing sent, got %v (%s)", res, f.names())
		}
	})
	// The two queue-entry checks, one scenario each. The first read's: a
	// standby pass on a pull request an earlier pass queued reports it
	// queued, before the standby door. The queue door's re-read: an entry
	// landing between the two reads is acknowledged, never enqueued again.
	t.Run("an empty queue entry at the first read: standby reports it queued", func(t *testing.T) {
		f := newAMForge(t, withState(map[string]any{"mergeQueueEntry": map[string]any{}}))
		f.queue, f.verdict = true, "none"
		res := f.run(t, script, sub("{{input.verdict}}", `"clean"`, "{{input.standby}}", "True"),
			amArm{false, "standby: this run publishes no verdict, so it arms nothing"})
		if reason, _ := res["reason"].(string); res["armed"] != true || !strings.Contains(reason, "already in the merge queue") {
			t.Fatalf("want acknowledged as queued, got %v", res)
		}
		if f.gestured("merge-enqueue") || f.names() != "" {
			t.Fatalf("a queued pull request was sent %s", f.names())
		}
	})
	t.Run("an empty queue entry at the queue door's re-read: acknowledged, not enqueued", func(t *testing.T) {
		f := newAMForge(t, blocked, withState(map[string]any{"mergeQueueEntry": map[string]any{}}))
		f.queue = true
		res := f.run(t, script, nil, serverRefused("the publish failed"))
		if reason, _ := res["reason"].(string); res["armed"] != true || !strings.Contains(reason, "already in the merge queue") {
			t.Fatalf("want acknowledged as queued, got %v", res)
		}
		if f.gestured("merge-enqueue") {
			t.Fatal("merge-enqueue was asked for a pull request already in the queue")
		}
	})
	t.Run("a refusal dequeues an empty queue entry", func(t *testing.T) {
		f := newAMForge(t, withState(map[string]any{"mergeQueueEntry": map[string]any{}}))
		res := f.run(t, script, sub("{{input.verdict}}", `"hold_security"`), amArm{})
		if got := f.names(); got != "dequeuePullRequest" || res["armed"] != false {
			t.Fatalf("want the dequeue alone and a refusal, got %q (%v)", got, res)
		}
	})
	t.Run("a refusal disarms an empty arming", func(t *testing.T) {
		f := newAMForge(t, withState(map[string]any{"autoMergeRequest": map[string]any{}}))
		res := f.run(t, script, sub("{{input.verdict}}", `"hold_security"`), amArm{})
		if got := f.names(); got != "disablePullRequestAutoMerge" || res["armed"] != false {
			t.Fatalf("want the disarm alone and a refusal, got %q (%v)", got, res)
		}
		assertNamed(t, res, "(unknown owner)", "disarmed and NOT replaced")
	})

	// UNSTABLE: mergeable, every REQUIRED check passing, a non-required one
	// failing or still running. GitHub refuses to arm it as it refuses CLEAN.
	const unstableRefusal = "Pull request Pull request is in unstable status"
	unstablePR := withState(map[string]any{"mergeStateStatus": "UNSTABLE"})
	optionalRed := liveCheckRun(map[string]any{"__typename": "CheckRun", "name": "cloud-e2e", "status": "COMPLETED", "conclusion": "FAILURE", "isRequired": false})
	requiredGreen := map[string]any{"__typename": "StatusContext", "context": "test", "state": "SUCCESS", "isRequired": true}

	// Mutation: a CLEAN-only ready() with no UNSTABLE branch -> no merge.
	t.Run("UNSTABLE, failing context not required: arm refused, merges pinned to the reviewed head", func(t *testing.T) {
		f := newAMForge(t, unstablePR).withRollup("", optionalRed, requiredGreen)
		res := f.run(t, script, nil, serverRefused(unstableRefusal))
		if got := f.landed("mergePullRequest"); len(got) != 1 || got[0] != amHead {
			t.Fatalf("want exactly one merge pinned to the reviewed head, got %v (%v)", got, res)
		}
		if res["armed"] != true || !strings.Contains(res["reason"].(string), "cloud-e2e") {
			t.Errorf("want armed, the non-passing context named, got %v", res)
		}
	})

	// Mutation: drop the is_required filter -> it merges past a required check.
	t.Run("UNSTABLE with a REQUIRED context not passing: merges nothing", func(t *testing.T) {
		f := newAMForge(t, unstablePR).withRollup("", optionalRed,
			map[string]any{"__typename": "StatusContext", "context": "test", "state": "PENDING", "isRequired": true})
		res := f.run(t, script, nil, serverRefused(unstableRefusal))
		if f.gestured("merge-now") || res["armed"] != false {
			t.Fatalf("merged past a required check: %v", res)
		}
		if reason := res["reason"].(string); !strings.Contains(reason, "REQUIRED") || !strings.Contains(reason, "test") {
			t.Errorf("the refusal must name the required context, got %q", reason)
		}
	})

	for _, tc := range []struct {
		name  string
		oid   string
		nodes []map[string]any
	}{
		{"a null rollup", "", nil},
		{"a context whose requiredness is not stated", "", []map[string]any{liveCheckRun(map[string]any{"__typename": "CheckRun", "name": "cloud-e2e", "status": "COMPLETED", "conclusion": "FAILURE"})}},
		// Mutation: drop the rollup's commit-oid check -> it judges the
		// checks of a head this run never audited.
		{"a rollup about another commit", amMoved, []map[string]any{optionalRed, requiredGreen}},
		// Mutation: skip a context of an unknown kind instead of refusing
		// -> it merges past a check it cannot read.
		{"a context of a kind it does not know", "", []map[string]any{optionalRed, requiredGreen,
			{"__typename": "FutureCheck", "name": "license", "isRequired": true}}},
	} {
		t.Run("UNSTABLE, "+tc.name+": merges nothing", func(t *testing.T) {
			f := newAMForge(t, unstablePR).withRollup(tc.oid, tc.nodes...)
			res := f.run(t, script, nil, serverRefused(unstableRefusal))
			if f.gestured("merge-now") || res["armed"] != false {
				t.Fatalf("merged on a rollup it could not read whole: %v", res)
			}
		})
	}

	waitFor1s := sub("{{vars.automerge_on_unstable}}", `"wait"`, "{{vars.automerge_settle_s}}", "1")
	// Mutation: remove the settle loop -> the flip case is refused. The
	// third read is the settle loop's.
	t.Run("wait mode: UNSTABLE, then CLEAN on the next read, merges", func(t *testing.T) {
		f := newAMForge(t, unstablePR, unstablePR, clean).withRollup("", optionalRed, requiredGreen)
		res := f.run(t, script, waitFor1s, serverRefused(unstableRefusal))
		if got := f.landed("mergePullRequest"); len(got) != 1 || got[0] != amHead || res["armed"] != true {
			t.Fatalf("want the settled pull request merged pinned, got merges %v (%v)", got, res)
		}
	})

	t.Run("wait mode: still UNSTABLE past automerge_settle_s refuses, naming the contexts", func(t *testing.T) {
		f := newAMForge(t, unstablePR).withRollup("", optionalRed, requiredGreen)
		res := f.run(t, script, waitFor1s, serverRefused(unstableRefusal))
		if f.gestured("merge-now") || res["armed"] != false {
			t.Fatalf("merged a pull request that never settled: %v", res)
		}
		if reason := res["reason"].(string); !strings.Contains(reason, "cloud-e2e") || !strings.Contains(reason, "automerge_settle_s") {
			t.Errorf("the refusal must name the contexts and the bound, got %q", reason)
		}
	})

	// A node input from before the var renders null: the historical refusal.
	t.Run("an unset UNSTABLE policy merges nothing", func(t *testing.T) {
		f := newAMForge(t, unstablePR).withRollup("", optionalRed, requiredGreen)
		res := f.run(t, script, sub("{{vars.automerge_on_unstable}}", "null"), serverRefused(unstableRefusal))
		if f.gestured("merge-now") || res["armed"] != false {
			t.Fatalf("an unset policy merged: %v", res)
		}
	})

	// The server refuses a rollup past one page that names no next one
	// (forge_read_incomplete): it merges nothing.
	t.Run("UNSTABLE, a rollup past one page naming no next one: merges nothing", func(t *testing.T) {
		f := newAMForge(t, unstablePR).withRollup("", optionalRed, requiredGreen)
		f.rollupHasNext = true
		res := f.run(t, script, nil, serverRefused(unstableRefusal))
		if f.gestured("merge-now") || res["armed"] != false {
			t.Fatalf("merged on a rollup it read one page of: %v", res)
		}
	})
	// A rollup read the server's credential may not make is a failed read:
	// it merges nothing and says why.
	t.Run("UNSTABLE, a rollup read answering FORBIDDEN: merges nothing, says so", func(t *testing.T) {
		f := newAMForge(t, unstablePR).withRollup("", optionalRed, requiredGreen)
		f.rollupForbidden = true
		res := f.run(t, script, nil, serverRefused(unstableRefusal))
		if f.gestured("merge-now") || res["armed"] != false {
			t.Fatalf("merged on a rollup read answering FORBIDDEN: %v", res)
		}
		if reason, _ := res["reason"].(string); !strings.Contains(reason, "Resource not accessible by integration") {
			t.Errorf("the refusal must name the failed read, got %q", reason)
		}
	})

	// Mutation: drop the re-vouch inside the settle loop -> the refusal no
	// longer says the branch moved. The rollup stays about the audited head,
	// so only the re-vouch sees the move.
	t.Run("wait mode: the head moves while settling: merges nothing, says the branch moved", func(t *testing.T) {
		movedUnstable := withState(map[string]any{"mergeStateStatus": "UNSTABLE", "headRefOid": amMoved})
		f := newAMForge(t, unstablePR, unstablePR, movedUnstable).withRollup(amHead, optionalRed, requiredGreen)
		res := f.run(t, script, waitFor1s, serverRefused(unstableRefusal))
		if f.gestured("merge-now") || res["armed"] != false {
			t.Fatalf("merged while the head moved: %v", res)
		}
		if reason := res["reason"].(string); !strings.Contains(reason, "branch moved") {
			t.Errorf("the refusal must say the branch moved, got %q", reason)
		}
	})
	// Mutation: drop the loop's 'left UNSTABLE' exit -> it waits out the
	// bound and says it is still UNSTABLE.
	t.Run("wait mode: the pull request leaves UNSTABLE while settling: merges nothing, says so", func(t *testing.T) {
		f := newAMForge(t, unstablePR, unstablePR, blocked).withRollup("", optionalRed, requiredGreen)
		res := f.run(t, script, waitFor1s, serverRefused(unstableRefusal))
		if f.gestured("merge-now") || res["armed"] != false {
			t.Fatalf("merged a pull request that left UNSTABLE: %v", res)
		}
		if reason := res["reason"].(string); !strings.Contains(reason, "left UNSTABLE for BLOCKED") {
			t.Errorf("the refusal must say the pull request left UNSTABLE, got %q", reason)
		}
	})
	// Mutation: drop the loop's required re-check -> it waits out the bound
	// and says it is still UNSTABLE, never that a required check broke.
	t.Run("wait mode: a required check stops passing while settling: merges nothing, says so", func(t *testing.T) {
		f := newAMForge(t, unstablePR).withRollup("", optionalRed, requiredGreen)
		f.rollupThen = []map[string]any{optionalRed,
			{"__typename": "StatusContext", "context": "test", "state": "FAILURE", "isRequired": true}}
		res := f.run(t, script, waitFor1s, serverRefused(unstableRefusal))
		if f.gestured("merge-now") || res["armed"] != false {
			t.Fatalf("merged past a required check that broke while settling: %v", res)
		}
		if reason := res["reason"].(string); !strings.Contains(reason, "REQUIRED check stopped passing") {
			t.Errorf("the refusal must name the broken required check, got %q", reason)
		}
	})

	// A gesture that fails in transport is reported as failed, never claimed.
	// Mutation: swallow the merge-now refusal in merge_now (`try: gesture(...)
	// except GrantRefusal: pass`) -> it reports merged.
	t.Run("the merge fails in transport on a CLEAN pull request: reported, claims nothing", func(t *testing.T) {
		f := newAMForge(t, clean)
		f.failMerge = http.StatusBadGateway
		res := f.run(t, script, nil, serverRefused(cleanRefusal))
		if res["armed"] != false {
			t.Fatalf("a failed merge was claimed: %v", res)
		}
		if reason := res["reason"].(string); !strings.Contains(reason, "forge gesture refused") || !strings.Contains(reason, "HTTP 502") {
			t.Errorf("the failure must be reported as the gateway's refusal, got %q", reason)
		}
	})

	// The repository's own switch. Mutation: drop the auto_merge_allowed check
	// -> a repository whose owner switched auto-merge off (or that does not
	// say) gets the merge Vetty makes in its place.
	for _, tc := range []struct {
		state, want string
		allowed     any
	}{
		{"CLEAN", "does not allow auto-merge", false},
		{"UNSTABLE", "does not allow auto-merge", false},
		{"CLEAN", "did not say whether it allows auto-merge", nil},
	} {
		t.Run("a repository that "+tc.want+", "+tc.state+": merges nothing", func(t *testing.T) {
			f := newAMForge(t, withState(map[string]any{"mergeStateStatus": tc.state, "__autoMergeAllowed": tc.allowed})).
				withRollup("", optionalRed, requiredGreen)
			res := f.run(t, script, nil, serverRefused("Pull request Auto merge is not allowed for this repository"))
			if f.gestured("merge-now") || res["armed"] != false {
				t.Fatalf("merged on a repository that does not allow auto-merge: %v", res)
			}
			if reason := res["reason"].(string); !strings.Contains(reason, tc.want) {
				t.Errorf("the refusal must name the repository's switch, got %q", reason)
			}
		})
	}

	// The policy is one rule for every green verdict. Mutation: give
	// `carried` its own policy in settle_unstable -> the carried row refuses.
	for _, verdict := range depUpdateGuardGreenVerdicts {
		t.Run("verdict "+verdict+" on an UNSTABLE pull request follows automerge_on_unstable", func(t *testing.T) {
			f := newAMForge(t, unstablePR).withRollup("", optionalRed, requiredGreen)
			res := f.run(t, script, sub("{{input.verdict}}", `"`+verdict+`"`, "{{vars.automerge_settle_s}}", "1"), serverRefused(unstableRefusal))
			if got := f.landed("mergePullRequest"); len(got) != 1 || got[0] != amHead || res["armed"] != true {
				t.Fatalf("a %s verdict did not follow the default merge policy: merges %v (%v)", verdict, got, res)
			}
		})
	}

	// A base that requires no check: UNSTABLE says nothing about the build.
	// Mutation: drop the required-and-passing condition -> it merges past a
	// red or running check on a repository that gates nothing.
	for _, tc := range []struct {
		name  string
		nodes []map[string]any
	}{
		{"a red check, nothing required", []map[string]any{optionalRed}},
		{"a red check beside a passing one, nothing required", []map[string]any{optionalRed,
			{"__typename": "StatusContext", "context": "lint", "state": "SUCCESS", "isRequired": false}}},
	} {
		t.Run("UNSTABLE, "+tc.name+": merges nothing", func(t *testing.T) {
			f := newAMForge(t, unstablePR).withRollup("", tc.nodes...)
			res := f.run(t, script, nil, serverRefused(unstableRefusal))
			if f.gestured("merge-now") || res["armed"] != false {
				t.Fatalf("merged an UNSTABLE pull request whose base requires no check: %v", res)
			}
			if reason := res["reason"].(string); !strings.Contains(reason, "requires no check") {
				t.Errorf("the refusal must say the base requires no check, got %q", reason)
			}
		})
	}

	t.Run("the default UNSTABLE policy is merge", func(t *testing.T) {
		v := compilePlanPhaseBot(t, "dep-update-guard").Vars["automerge_on_unstable"]
		if v == nil || !v.HasDefault || v.Default != "merge" || !slices.Equal(v.EnumValues, []string{"merge", "wait"}) {
			t.Fatalf("automerge_on_unstable must be the enum merge|wait defaulting to merge, got %+v", v)
		}
	})

	// Every green verdict the server armed on is left armed, pinned.
	// Mutation: remove 'carried' from the green set -> the carried row
	// refuses.
	for _, verdict := range depUpdateGuardGreenVerdicts {
		t.Run("verdict "+verdict+" is green: the server's arming stands, pinned", func(t *testing.T) {
			// CI the base requires is still running: what a carried verdict
			// leans on, and what the forge holds the arming to.
			f := newAMForge(t, armedBy(amBotLogin)).withRollup("", liveCheckRun(map[string]any{"__typename": "CheckRun",
				"name": "ci/test", "status": "IN_PROGRESS", "conclusion": nil, "isRequired": true}))
			res := f.run(t, script, sub("{{input.verdict}}", `"`+verdict+`"`, "{{vars.respect_human_arming}}", "True"), serverArmed)
			if res["armed"] != true {
				t.Fatalf("a %s verdict the server armed on must stand armed: %v", verdict, res)
			}
			if got := f.names(); got != "" {
				t.Errorf("the server's arming was touched (%s) for %s", got, verdict)
			}
			if reason, _ := res["reason"].(string); !strings.Contains(reason, amHead[:12]) {
				t.Errorf("reason = %q, want the pinned head named", reason)
			}
		})
	}

	// A carried verdict attests no build: on a base that requires no check
	// but the gate, nothing would build it before the forge merged it — so it
	// is neither armed nor merged, at any door, and the arming the server
	// placed on this run's publish is taken down. Mutation: drop the carried
	// door (`if s(verdict) == "carried":` block) -> every row below stands
	// armed or merges.
	gateGreen := map[string]any{"__typename": "StatusContext", "context": "vetty/deps", "state": "SUCCESS", "isRequired": true}
	for _, tc := range []struct {
		name  string
		pr    map[string]any
		arm   amArm
		nodes []map[string]any
	}{
		{"BLOCKED on a human review, armed by the server", withState(map[string]any{"mergeStateStatus": "BLOCKED"}), serverArmed, []map[string]any{gateGreen}},
		{"CLEAN with no CI at all", withState(map[string]any{"mergeStateStatus": "CLEAN"}), serverRefused(cleanRefusal), []map[string]any{gateGreen}},
		{"UNSTABLE, CI red and not required", unstablePR, serverRefused(unstableRefusal), []map[string]any{gateGreen, optionalRed}},
		{"UNSTABLE, CI still running and not required", unstablePR, serverRefused(unstableRefusal), []map[string]any{gateGreen,
			liveCheckRun(map[string]any{"__typename": "CheckRun", "name": "ci/test", "status": "IN_PROGRESS", "conclusion": nil, "isRequired": false})}},
		{"a rollup that cannot be read", withState(map[string]any{"mergeStateStatus": "CLEAN"}), serverRefused(cleanRefusal), nil},
	} {
		t.Run("a carried verdict on a base that requires only the gate, "+tc.name+": neither armed nor merged", func(t *testing.T) {
			pr := withState(tc.pr)
			pr["autoMergeRequest"] = map[string]any{"enabledAt": "2026-11-10T08:00:00Z", "enabledBy": map[string]any{"login": amBotLogin}}
			f := newAMForge(t, pr).withRollup("", tc.nodes...)
			res := f.run(t, script, sub("{{input.verdict}}", `"carried"`, "{{vars.respect_human_arming}}", "True"), tc.arm)
			if got := f.names(); got != "disablePullRequestAutoMerge" {
				t.Errorf("mutations %q, want the run's own arming taken down and nothing else: %v", got, res)
			}
			if res["armed"] != false {
				t.Fatalf("want a refusal, got %v", res)
			}
			if reason, _ := res["reason"].(string); !strings.Contains(reason, "vetty/deps") || !strings.Contains(reason, "carried") {
				t.Errorf("the refusal must say a carried verdict attests no build and name the gate, got %q", reason)
			}
		})
	}
	// The control: a required CI context that passes is the build the
	// carried verdict leans on, and the pull request merges pinned.
	t.Run("a carried verdict on a base that requires CI, CLEAN: merges pinned to the reviewed head", func(t *testing.T) {
		f := newAMForge(t, clean).withRollup("", gateGreen, requiredGreen)
		res := f.run(t, script, sub("{{input.verdict}}", `"carried"`), serverRefused(cleanRefusal))
		if got := f.landed("mergePullRequest"); len(got) != 1 || got[0] != amHead || res["armed"] != true {
			t.Fatalf("want one merge pinned to the reviewed head, got %v (%v)", got, res)
		}
	})

	t.Run("a clean bump merges too", func(t *testing.T) {
		// "clean" (safe bump, nothing to align) is as green as "committed".
		f := newAMForge(t, clean)
		res := f.run(t, script, sub("{{input.verdict}}", `"clean"`), serverRefused(cleanRefusal))
		if res["armed"] != true || !f.sent("mergePullRequest") {
			t.Fatalf("a clean bump with a green gate merges too: %v", res)
		}
	})
}

// assertValidGraphQL catches the corruption class that got past the original
// stub: a sigil swap that also rewrote GraphQL's own separators, producing a
// query the real API rejects while the test answered success to anything. It
// is not a parser — it checks the invariants a careless string substitution
// breaks. Returns "" when the query looks well-formed.
func assertValidGraphQL(q string) string {
	if strings.TrimSpace(q) == "" {
		return "empty query"
	}
	// Every declared variable is `$name: Type` and every use `$name` — never
	// `$name$`, which is exactly what swapping colons produces.
	for _, frag := range strings.Split(q, "$")[1:] {
		name := frag
		for i, r := range frag {
			isNameRune := r == '_' || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
			if !isNameRune {
				name = frag[:i]
				break
			}
		}
		if name == "" {
			return "empty variable name after $"
		}
		if strings.HasPrefix(strings.TrimPrefix(frag, name), "$") {
			return "variable $" + name + " is followed by another $ (a separator was rewritten)"
		}
	}
	// Fields and arguments are separated by a colon; if the swap ate them,
	// none are left where the query needs them.
	if !strings.Contains(q, ": ") {
		return "no `: ` separator left in the query"
	}
	if strings.Count(q, "{") != strings.Count(q, "}") {
		return "unbalanced braces"
	}
	// The API rejects a bare isRequired: it needs the pull request it is
	// asked about.
	for _, at := range regexp.MustCompile(`isRequired\b`).FindAllStringIndex(q, -1) {
		if !regexp.MustCompile(`^isRequired\(\s*pullRequest(Number|Id):\s*\$[A-Za-z_]`).MatchString(q[at[0]:]) {
			return "isRequired without its pullRequestNumber/pullRequestId argument"
		}
	}
	return ""
}
