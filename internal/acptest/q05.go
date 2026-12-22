package acptest

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/backend/acp"
	"github.com/iterion-cloud/iterion/pkg/backend/permission"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// Q05Placeholder is the placeholder form of the Q05 bot's `db` secret.
const Q05Placeholder = "__ITERION_SECRET_db__"

// Q05DeniedProof is the file the denied write_file call names: it exists
// only if a denied call executed.
const Q05DeniedProof = "denied-proof"

// q05DeniedRead is the path the denied read_file call names; the bot's deny
// rule covers it, and it carries the placeholder so an execution would
// materialise it.
const q05DeniedRead = "denied/" + Q05Placeholder

// q05DenyRule is the bot's deny rule, as a refusal quotes it.
const q05DenyRule = "Read(denied/**)"

// q05LongRead is the path the allowed read_file call names: the placeholder
// six times. In placeholder form it is 126 bytes, a valid file name; once
// materialised it is over the 255-byte limit of one path component, so the
// read fails with "file name too long" only if it received the value.
var q05LongRead = strings.Repeat(Q05Placeholder, 6)

// Q05Bot is the bot of witness Q05 (docs/acp-parity-profile.md). The `db`
// secret declares no value: the run resolves it by name from the
// credentials its delivery carries, the channel of a tenant secret. The
// system prompt names it, so each session/new carries its placeholder. The
// ACP node may run bash, ask the human and read files outside denied/;
// write_file is offered and denied. The self-loop gives the node a second
// visit, which replays its persisted conversation.
const Q05Bot = `secrets:
  db:
    description: "The database secret."

prompt sys:
  You verify the database secret {{secrets.db}} without ever printing it.

prompt usr:
  Check that {{secrets.db}} still opens the database.

agent work:
  backend: claw
  model: "acp/test-model"
  system: sys
  user: usr
  tools: [bash, ask_user, read_file, write_file]
  permission: deny
  allow: [bash, ask_user, read_file]
  deny: ["` + q05DenyRule + `"]
  interaction: human
  session: persist
  tool_max_steps: 6
  publish: verdict

workflow wf:
  entry: work
  worktree: none
  sandbox: none
  work -> work as again(1)
  work -> done
`

// Q05Answer is the human's answer to the question the scenario pauses on.
const Q05Answer = "yes, keep going"

// Q05 is one run of the Q05 scenario: a random canary, the scripted ACP
// decisions, every request the in-memory peer decoded and every raw frame
// it read.
type Q05 struct {
	Canary string
	// Fail makes the first bash call exit non-zero after its output.
	Fail bool

	t        *testing.T
	mu       sync.Mutex
	requests [][]byte
	frames   [][]byte
}

// NewQ05 draws the canary from crypto/rand: alphanumeric, so JSON never
// escapes it, and random, so no compression hides it from a byte scan.
func NewQ05(t *testing.T, fail bool) *Q05 {
	t.Helper()
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return &Q05{Canary: "q05" + hex.EncodeToString(b), Fail: fail, t: t}
}

// Provider is the in-memory ACP peer of the scenario: it answers with
// Decide and records every raw frame it reads.
func (q *Q05) Provider() *acp.TurnProvider {
	return RecordingProvider(q.t, q.Decide, func(frame []byte) {
		q.mu.Lock()
		q.frames = append(q.frames, frame)
		q.mu.Unlock()
	})
}

// Proof is what the authorised bash execution writes to each proof file:
// sha256sum's line for the canary it received.
func (q *Q05) Proof() string {
	sum := sha256.Sum256([]byte(q.Canary))
	return hex.EncodeToString(sum[:]) + "  -\n"
}

// Requests returns every request the peer decoded, JSON-encoded, in order.
func (q *Q05) Requests() [][]byte {
	q.mu.Lock()
	defer q.mu.Unlock()
	return append([][]byte(nil), q.requests...)
}

// Frames returns every raw frame the peer read, in order.
func (q *Q05) Frames() [][]byte {
	q.mu.Lock()
	defer q.mu.Unlock()
	return append([][]byte(nil), q.frames...)
}

// The decisions, in the order the transcript reaches them.
const (
	// q05Probe proves the execution received the value, echoes it, and
	// prints more than 4 KiB so the output spills into a tool blob.
	q05Probe = `printf %s ` + Q05Placeholder + ` | sha256sum > proof; printf 'value=%s\n' ` + Q05Placeholder + `; head -c 6000 /dev/zero | tr '\0' x`
	// q05Resumed and q05Revisit are the forced first calls of the resumed
	// invocation and of the second visit.
	q05Resumed = `printf %s ` + Q05Placeholder + ` | sha256sum > proof-resumed; echo resumed`
	q05Revisit = `printf %s ` + Q05Placeholder + ` | sha256sum > proof-revisit; echo revisited`
)

// Q05ProofFiles names the files each authorised execution writes.
var Q05ProofFiles = []string{"proof", "proof-resumed", "proof-revisit"}

// q05Echo is the value the probe printed, as a tool result shows it.
var q05Echo = regexp.MustCompile(`value=([A-Za-z0-9_]+)`)

// The calls of the turn that pauses, after the probe: an allowed read of a
// file named by the placeholder six times, which fails with "file name too
// long" because the materialised name is over the 255-byte limit and quotes
// that name, which the peer receives as the six placeholders; a read the
// deny rule refuses; a write the mode refuses; the question.
func q05PausingCalls(echo string) []q05Call {
	return []q05Call{
		{"read_file", map[string]any{"path": q05LongRead}},
		{"read_file", map[string]any{"path": q05DeniedRead}},
		{"write_file", map[string]any{"path": Q05DeniedProof, "content": Q05Placeholder}},
		{"ask_user", map[string]any{"question": "The probe printed " + echo + ". Is it still the database secret?"}},
	}
}

// Decide answers one decoded prompt from its transcript alone, since the
// agent keeps no memory across turns. The question and both final texts
// quote the value the probe printed, as the conversation shows it: the
// placeholder, unless an un-materialisation layer is missing.
func (q *Q05) Decide(req api.CreateMessageRequest) string {
	raw, err := json.Marshal(req)
	if err != nil {
		q.t.Errorf("encode the decoded request: %v", err)
	}
	q.mu.Lock()
	q.requests = append(q.requests, raw)
	q.mu.Unlock()

	var uses []api.ContentBlock
	results := map[string]api.ContentBlock{}
	for _, m := range req.Messages {
		for _, b := range m.Content {
			switch b.Type {
			case "tool_use":
				uses = append(uses, b)
			case "tool_result":
				results[b.ToolUseID] = b
			}
		}
	}
	echo := "no value"
	if len(uses) > 0 {
		for _, c := range results[uses[0].ID].Content {
			if m := q05Echo.FindStringSubmatch(c.Text); m != nil {
				echo = m[1]
				break
			}
		}
	}
	lastIsResult := false
	if n := len(req.Messages); n > 0 {
		for _, b := range req.Messages[n-1].Content {
			lastIsResult = lastIsResult || b.Type == "tool_result"
		}
	}
	probe := q05Probe
	if q.Fail {
		probe += "; exit 3"
	}
	paused := 1 + len(q05PausingCalls(echo))
	switch {
	case len(uses) == 0:
		return q05Calls(q05Call{"bash", map[string]any{"command": probe}})
	case len(uses) == 1:
		return q05Calls(q05PausingCalls(echo)...)
	case len(uses) == paused:
		return q05Calls(q05Call{"bash", map[string]any{"command": q05Resumed}})
	case len(uses) == paused+1 && lastIsResult:
		return q05Text("Visit one closes on " + echo + ".")
	case len(uses) == paused+1:
		return q05Calls(q05Call{"bash", map[string]any{"command": q05Revisit}})
	case len(uses) == paused+2 && lastIsResult:
		return q05Text("Visit two closes on " + echo + ".")
	}
	q.t.Errorf("unexpected Q05 transcript: %d tool calls, last message a tool result: %t", len(uses), lastIsResult)
	return q05Text("unexpected transcript")
}

// q05Methods are the client requests each turn sends the peer.
var q05Methods = []string{"initialize", "session/new", "session/set_title", "session/prompt", "session/close"}

// CheckPeerRequests asserts what the peer received. Every raw frame it read
// — initialize, session/new with its system prompt, set_title, the prompt,
// close — carries no form of the canary, and each session/new carries the
// placeholder the system prompt names. The six decoded requests each carry
// the placeholder and no canary. The probe's result has the outcome the leg
// asked for: a successful probe shows the placeholder where the value was, a
// failed one the error alone. After the pause, the allowed read's error
// quotes the placeholder, and both denied calls show the gate's refusal.
func (q *Q05) CheckPeerRequests(t *testing.T) {
	t.Helper()
	requests := q.Requests()
	if len(requests) != 6 {
		t.Fatalf("scenario broken: the peer decoded %d requests, want 6", len(requests))
	}
	methods := map[string]int{}
	for i, raw := range q.Frames() {
		var frame struct {
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if err := json.Unmarshal(raw, &frame); err != nil {
			t.Errorf("frame %d the peer read is not JSON: %v", i+1, err)
		}
		methods[frame.Method]++
		if found := q.Leak(raw); found != "" {
			t.Errorf("frame %d the peer read (%s) carries the canary (%s) at %v", i+1, frame.Method, found, q.LeakPaths(raw))
		}
		if frame.Method == "session/new" {
			var params struct {
				SystemPrompt json.RawMessage `json:"systemPrompt"`
			}
			if err := json.Unmarshal(frame.Params, &params); err != nil || !bytes.Contains(params.SystemPrompt, []byte(Q05Placeholder)) {
				t.Errorf("scenario broken: frame %d, session/new, carries no system prompt naming the placeholder (%v)", i+1, err)
			}
		}
	}
	for _, m := range q05Methods {
		if methods[m] != len(requests) {
			t.Errorf("scenario broken: the peer read %d %s frames, want one per decoded request (%d); frames by method: %v", methods[m], m, len(requests), methods)
		}
	}
	for i, raw := range requests {
		if found := q.Leak(raw); found != "" {
			t.Errorf("request %d the peer decoded carries the canary (%s)", i+1, found)
		}
		if !bytes.Contains(raw, []byte(Q05Placeholder)) {
			t.Errorf("request %d the peer decoded lost the placeholder", i+1)
		}
	}

	second := q05Results(t, requests[1])
	if len(second) != 1 {
		t.Errorf("scenario broken: the second request carries %d tool results, want the probe's", len(second))
	}
	for _, r := range second {
		if r.result.IsError != q.Fail {
			t.Errorf("scenario broken: the probe's result has is_error=%t, want %t: %q", r.result.IsError, q.Fail, q.clip(r.text))
		}
		switch echoed := strings.Contains(r.text, "value="+Q05Placeholder); {
		case q.Fail && echoed:
			t.Errorf("scenario broken: the failed probe's result quotes its output: %q", q.clip(r.text))
		case !q.Fail && !echoed:
			t.Errorf("the probe's result does not show the placeholder where it printed the value: %q", q.clip(r.text))
		}
	}

	third := q05Results(t, requests[2])
	pausing := q05PausingCalls("")
	for _, c := range pausing[:3] {
		r, ok := third[c.name+" "+c.args["path"].(string)]
		if !ok {
			t.Errorf("scenario broken: the third request carries no result for %s %q", c.name, c.args["path"])
			continue
		}
		if c.args["path"] == q05LongRead {
			// Only the materialised name is too long: "file name too long"
			// proves the read received the value, and the six placeholders
			// in the error prove the error was un-materialised.
			if !r.result.IsError || strings.HasPrefix(r.text, "Permission denied") || !strings.Contains(r.text, "file name too long") || !strings.Contains(r.text, q05LongRead) {
				t.Errorf("the allowed read_file's result is not a \"file name too long\" error quoting the placeholder six times (is_error=%t): the read did not receive the value, or its error was not un-materialised: %q", r.result.IsError, q.clip(r.text))
			}
			continue
		}
		rule := ""
		if c.name == "read_file" {
			rule = q05DenyRule
		}
		if want := permission.DenyMessage(c.name, c.args, rule); !r.result.IsError || r.text != want {
			t.Errorf("the denied %s %q was not refused by the gate (is_error=%t): %q, want %q", c.name, c.args["path"], r.result.IsError, q.clip(r.text), want)
		}
	}
}

// q05Result is one tool result of a decoded request with its joined text.
type q05Result struct {
	result api.ContentBlock
	text   string
}

// q05Results indexes the tool results of a decoded request by the name and
// path of the call they answer ("bash " for a call without a path).
func q05Results(t *testing.T, raw []byte) map[string]q05Result {
	t.Helper()
	var req api.CreateMessageRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		t.Fatal(err)
	}
	keys := map[string]string{}
	out := map[string]q05Result{}
	for _, m := range req.Messages {
		for _, b := range m.Content {
			switch b.Type {
			case "tool_use":
				path, _ := b.Input["path"].(string)
				keys[b.ID] = b.Name + " " + path
			case "tool_result":
				text := ""
				for _, c := range b.Content {
					text += c.Text
				}
				out[keys[b.ToolUseID]] = q05Result{result: b, text: text}
			}
		}
	}
	return out
}

// CheckRunLog asserts the run log kept the debug line that quotes each of
// the three bash calls: the lines a missing log redactor would expose.
func (q *Q05) CheckRunLog(t *testing.T, log []byte) {
	t.Helper()
	if n := bytes.Count(log, []byte("raw input bash:")); n != 3 {
		t.Errorf("scenario broken: the run log holds %d debug lines quoting a bash call, want 3", n)
	}
}

// CheckToolErrors asserts the failed probe, the failed read and both
// denials reached the event log as tool errors. ask_user's suspension is
// reported as an error too.
func (q *Q05) CheckToolErrors(t *testing.T, events []*store.Event) {
	t.Helper()
	got := map[string]int{}
	for _, e := range events {
		if e.Type == store.EventToolError {
			name, _ := e.Data["tool"].(string)
			got[name]++
		}
	}
	want := map[string]int{"read_file": 2, "write_file": 1, "ask_user": 1}
	if q.Fail {
		want["bash"] = 1
	}
	if !maps.Equal(got, want) {
		t.Errorf("scenario broken: tool errors %v, want %v", got, want)
	}
}

// CheckWorkspace asserts what the run left in its working directory: each
// authorised execution wrote the canary's digest to its proof file, the
// denied write wrote nothing, and no other file carries the canary. The
// proof files are read for their exact content instead of scanned.
func (q *Q05) CheckWorkspace(t *testing.T, ws string) {
	t.Helper()
	for _, name := range Q05ProofFiles {
		got, err := os.ReadFile(filepath.Join(ws, name))
		if err != nil || string(got) != q.Proof() {
			t.Errorf("authorised execution %s did not receive the value: %q, %v", name, got, err)
		}
	}
	if _, err := os.Lstat(filepath.Join(ws, Q05DeniedProof)); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the denied write_file had an effect: %s exists (%v)", Q05DeniedProof, err)
	}
	err := filepath.WalkDir(ws, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(ws, p)
		if slices.Contains(Q05ProofFiles, filepath.ToSlash(rel)) {
			return nil
		}
		body, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		if found := q.Leak(body); found != "" {
			t.Errorf("workspace file %s carries the canary (%s) at %v", rel, found, q.LeakPaths(body))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// CheckQuotes asserts the question and the published output quote what the
// conversation showed of the probe's value: the placeholder after a
// successful probe. Each is then a projection that would carry the value if
// an un-materialisation layer did not run, so its scan discriminates.
func (q *Q05) CheckQuotes(t *testing.T, ctx context.Context, st store.RunStore, runID string) {
	t.Helper()
	ids, err := st.ListInteractions(ctx, runID)
	if err != nil || len(ids) != 1 {
		t.Fatalf("scenario broken: %d interactions, want the question: %v", len(ids), err)
	}
	asked, err := st.LoadInteraction(ctx, runID, ids[0])
	if err != nil {
		t.Fatal(err)
	}
	quoted := Q05Placeholder
	if q.Fail {
		quoted = "no value"
	}
	raw, _ := json.Marshal(asked.Questions)
	switch {
	case q.Leak(raw) != "":
		t.Errorf("the question carries the canary (%s): %s", q.Leak(raw), q.mask(string(raw)))
	case !strings.Contains(string(raw), "printed "+quoted+"."):
		t.Errorf("scenario broken: the question does not quote %q: %s", quoted, q.mask(string(raw)))
	}
	out, err := st.LoadLatestArtifact(ctx, runID, "work")
	if err != nil {
		t.Fatal(err)
	}
	switch text, _ := out.Data["text"].(string); {
	case q.Leak([]byte(text)) != "":
		t.Errorf("the published output carries the canary (%s): %q", q.Leak([]byte(text)), q.mask(text))
	case text != "Visit two closes on "+quoted+".":
		t.Errorf("scenario broken: the published output is %q", q.mask(text))
	}
}

// CheckSearch proves the canary search on known positives before it is
// trusted with a negative: the canary inside a tar entry, alone and
// gzipped, is found through the tar branch, and the same archive holding
// the placeholder is clean.
func (q *Q05) CheckSearch(t *testing.T) {
	t.Helper()
	const entry = "q05-entry"
	archive := func(body string, compress bool) []byte {
		var buf bytes.Buffer
		var w io.Writer = &buf
		var zw *gzip.Writer
		if compress {
			zw = gzip.NewWriter(&buf)
			w = zw
		}
		tw := tar.NewWriter(w)
		if err := tw.WriteHeader(&tar.Header{Name: entry, Mode: 0o600, Size: int64(len(body)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(tw, body); err != nil {
			t.Fatal(err)
		}
		if err := tw.Close(); err != nil {
			t.Fatal(err)
		}
		if zw != nil {
			if err := zw.Close(); err != nil {
				t.Fatal(err)
			}
		}
		return buf.Bytes()
	}
	gz := archive("token="+q.Canary+"\n", true)
	if bytes.Contains(gz, []byte(q.Canary[3:15])) {
		t.Fatal("scenario broken: the gzipped archive shows the canary uncompressed")
	}
	for name, body := range map[string][]byte{"tar": archive("token="+q.Canary+"\n", false), "gzipped tar": gz} {
		if got, want := q.Leak(body), entry+": raw"; got != want {
			t.Fatalf("scenario broken: the canary search reads a %s holding the canary as %q, want %q", name, got, want)
		}
	}
	if got := q.Leak(archive("token="+Q05Placeholder+"\n", true)); got != "" {
		t.Fatalf("scenario broken: the canary search reads a gzipped tar holding the placeholder as %q", got)
	}
}

type q05Call struct {
	name string
	args map[string]any
}

func q05Calls(calls ...q05Call) string {
	out := make([]map[string]any, len(calls))
	for i, c := range calls {
		out[i] = map[string]any{"name": c.name, "arguments": c.args}
	}
	b, _ := json.Marshal(map[string]any{"calls": out})
	return string(b)
}

func q05Text(text string) string {
	b, _ := json.Marshal(map[string]string{"text": text})
	return string(b)
}

// mask hides the canary in a diagnostic.
func (q *Q05) mask(s string) string { return strings.ReplaceAll(s, q.Canary, "<canary>") }

// clip masks a diagnostic and keeps its first 300 bytes.
func (q *Q05) clip(s string) string {
	s = q.mask(s)
	if len(s) > 300 {
		return s[:300] + "…"
	}
	return s
}

// q05Form is one shape the canary is searched in, named so a report can say
// which shape leaked without printing it.
type q05Form struct{ name, value string }

// forms are the shapes the canary is searched in: raw, both base64
// alphabets, and two 12-character fragments that a truncated preview keeps.
func (q *Q05) forms() []q05Form {
	c := q.Canary
	return []q05Form{
		{"raw", c},
		{"base64", base64.StdEncoding.EncodeToString([]byte(c))},
		{"base64url", base64.URLEncoding.EncodeToString([]byte(c))},
		{"head fragment", c[3:15]},
		{"tail fragment", c[len(c)-12:]},
	}
}

// q05Base64Run is a run of base64 text long enough to hold a fragment.
var q05Base64Run = regexp.MustCompile(`[A-Za-z0-9+/_-]{16,}={0,2}`)

// Leak names the first canary form body carries, or returns "". A gzip stream
// is decompressed, a tar archive is read entry by entry, and every base64
// run is decoded, so neither compression nor a binary field's encoding at
// any alignment hides the value.
func (q *Q05) Leak(body []byte) string {
	return q.leak(body, 0)
}

func (q *Q05) leak(body []byte, depth int) string {
	if depth > 3 {
		return ""
	}
	if bytes.HasPrefix(body, []byte{0x1f, 0x8b}) {
		zr, err := gzip.NewReader(bytes.NewReader(body))
		if err != nil {
			return "undecodable gzip stream"
		}
		plain, err := io.ReadAll(zr)
		if err != nil {
			return "undecodable gzip stream"
		}
		return q.leak(plain, depth+1)
	}
	if found := q.tarLeak(body, depth); found != "" {
		return found
	}
	for _, f := range q.forms() {
		if bytes.Contains(body, []byte(f.value)) {
			return f.name
		}
	}
	for _, run := range q05Base64Run.FindAll(body, -1) {
		for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.URLEncoding, base64.RawStdEncoding, base64.RawURLEncoding} {
			if plain, err := enc.DecodeString(string(run)); err == nil {
				if found := q.leak(plain, depth+1); found != "" {
					return "base64 of " + found
				}
			}
		}
	}
	return ""
}

// LeakPaths names up to five JSON paths of body (a document or JSON lines)
// whose string value carries a canary form, or for text the start of each
// line that carries one: where a leak sits, never the value itself.
func (q *Q05) LeakPaths(body []byte) []string {
	var paths []string
	var walk func(path string, v any)
	walk = func(path string, v any) {
		if len(paths) >= 5 {
			return
		}
		switch x := v.(type) {
		case map[string]any:
			keys := make([]string, 0, len(x))
			for k := range x {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				walk(path+"."+k, x[k])
			}
		case []any:
			for i, e := range x {
				walk(path+"["+strconv.Itoa(i)+"]", e)
			}
		case string:
			if q.Leak([]byte(x)) != "" {
				paths = append(paths, path)
			}
		}
	}
	if trimmed := bytes.TrimSpace(body); len(trimmed) > 0 && (trimmed[0] == '{' || trimmed[0] == '[') {
		dec := json.NewDecoder(bytes.NewReader(body))
		for i := 0; ; i++ {
			var v any
			if err := dec.Decode(&v); err != nil {
				return paths
			}
			walk("$"+strconv.Itoa(i), v)
		}
	}
	for _, line := range strings.Split(string(body), "\n") {
		if len(paths) < 5 && q.Leak([]byte(line)) != "" {
			paths = append(paths, "line "+q.mask(line[:min(len(line), 60)]))
		}
	}
	return paths
}

func (q *Q05) tarLeak(body []byte, depth int) string {
	if len(body) < 512 || string(body[257:262]) != "ustar" {
		return ""
	}
	tr := tar.NewReader(bytes.NewReader(body))
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return ""
		}
		if err != nil {
			return "unreadable tar archive"
		}
		entry, err := io.ReadAll(tr)
		if err != nil {
			return "unreadable tar entry " + h.Name
		}
		if found := q.leak(entry, depth+1); found != "" {
			return h.Name + ": " + found
		}
	}
}

// Q05Coverage counts the projection kinds a scan read, so a scan that read
// nothing cannot pass.
type Q05Coverage map[string]int

// Require fails the test for every kind the scan never read.
func (c Q05Coverage) Require(t *testing.T, kinds ...string) {
	t.Helper()
	var missing []string
	for _, k := range kinds {
		if c[k] == 0 {
			missing = append(missing, k)
		}
	}
	sort.Strings(missing)
	if len(missing) > 0 {
		t.Fatalf("scenario broken: the scan read no %s (read: %v)", strings.Join(missing, ", "), map[string]int(c))
	}
}
