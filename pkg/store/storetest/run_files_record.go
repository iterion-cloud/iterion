package storetest

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// mintedRecordKeys are the JSON keys of a run's files whose values a birth
// mints, a clock stamps or an ID a store or an engine generates names: two
// births of one launch differ on them by construction.
var mintedRecordKeys = map[string]bool{
	"birth_id": true, "execution_epoch": true, "execution_grant_epoch": true, "created_at": true, "updated_at": true,
	"finished_at": true, "started_at": true, "checked_at": true, "timestamp": true,
	"queued_at": true, "budget_elapsed_ns": true, "workspace_id": true,
	"id": true, "name": true,
}

// droppedRecordKeys are the JSON keys of a run's files present or not as the
// launching process or a clock says: the launching process's environment
// (store.CaptureLaunchEnv) and an event's active time, omitted at zero. They
// are dropped.
var droppedRecordKeys = map[string]bool{"launch_env": true, "active_ms": true}

// NormalizedRunFiles is what run id left in the filesystem store rooted at
// root, as the text a golden file holds: the names its run directory holds,
// then its run.json and every line of its events.jsonl, each JSON value
// re-encoded with its keys sorted, the values of mintedRecordKeys masked and
// the keys of droppedRecordKeys dropped,
// and every occurrence of each replace pair's first string replaced by its
// second (a run ID a store minted, a temporary directory). Two births of one
// launch give the same text when they wrote the same record, the same
// events, in the same number of record writes (cas_version), and the same
// files.
func NormalizedRunFiles(t testing.TB, root, id string, replace ...string) string {
	t.Helper()
	if len(replace)%2 != 0 {
		t.Fatalf("NormalizedRunFiles: replace takes pairs, got %d strings", len(replace))
	}
	dir := filepath.Join(root, "runs", id)
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read run directory %s: %v", dir, err)
	}
	var out strings.Builder
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	slices.Sort(names)
	out.WriteString("files: " + strings.Join(names, " ") + "\n")
	run, err := os.ReadFile(filepath.Join(dir, "run.json"))
	if err != nil {
		t.Fatalf("read run.json of %s: %v", id, err)
	}
	out.WriteString("run.json:\n" + normalizedJSON(t, run, true) + "\n")
	events, err := os.ReadFile(filepath.Join(dir, "events.jsonl"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatalf("read events.jsonl of %s: %v", id, err)
	}
	out.WriteString("events.jsonl:\n")
	for _, line := range bytes.Split(bytes.TrimSpace(events), []byte("\n")) {
		if len(line) > 0 {
			out.WriteString(normalizedJSON(t, line, false) + "\n")
		}
	}
	text := out.String()
	for i := 0; i < len(replace); i += 2 {
		text = strings.ReplaceAll(text, replace[i], replace[i+1])
	}
	return text
}

// normalizedJSON re-encodes the JSON value raw with its keys sorted and the
// values of mintedRecordKeys masked, indented when indent is set.
func normalizedJSON(t testing.TB, raw []byte, indent bool) string {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		t.Fatalf("decode %q: %v", raw, err)
	}
	var enc []byte
	var err error
	if indent {
		enc, err = json.MarshalIndent(maskMintedKeys(v), "", "  ")
	} else {
		enc, err = json.Marshal(maskMintedKeys(v))
	}
	if err != nil {
		t.Fatalf("encode %q: %v", raw, err)
	}
	return string(enc)
}

// maskMintedKeys replaces, at every depth of v, the value of each key of
// mintedRecordKeys with a marker that keeps whether it was set, and drops
// each key of droppedRecordKeys.
func maskMintedKeys(v any) any {
	switch x := v.(type) {
	case map[string]any:
		for k, val := range x {
			if droppedRecordKeys[k] {
				delete(x, k)
				continue
			}
			if mintedRecordKeys[k] {
				x[k] = "<minted>"
				if val == nil {
					x[k] = nil
				}
				continue
			}
			x[k] = maskMintedKeys(val)
		}
	case []any:
		for i := range x {
			x[i] = maskMintedKeys(x[i])
		}
	}
	return v
}
