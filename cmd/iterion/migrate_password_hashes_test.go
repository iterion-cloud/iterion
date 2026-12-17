package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/creack/pty"

	"github.com/iterion-cloud/iterion/pkg/auth/passwordseal"
	"github.com/iterion-cloud/iterion/pkg/cli"
	iterconfig "github.com/iterion-cloud/iterion/pkg/config"
	"github.com/iterion-cloud/iterion/pkg/secrets/keyagreement"
)

// The password hashes live in the cloud database: outside cloud mode the
// command refuses as the user's input, before it opens anything.
func TestMigratePasswordHashesRefusesOutsideCloudMode(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ITERION_MODE", "")
	migratePasswordHashesCmd.SetContext(context.Background())
	err := runMigratePasswordHashes(migratePasswordHashesCmd, nil)
	if !errors.Is(err, cli.ErrUserInput) || !strings.Contains(err.Error(), "ITERION_MODE=cloud") {
		t.Fatalf("outside cloud mode: %v, want a user-input refusal naming ITERION_MODE=cloud", err)
	}
}

// The report names every key with its count, marks the current one, and
// names the accounts whose hash no ring key opens.
func TestMigratePasswordHashesPrintsTheReport(t *testing.T) {
	rep := passwordseal.ResealReport{
		Current:    "k2",
		ByKey:      map[string]int64{"k1": 3, "k2": 5},
		Unsealed:   1,
		ToReseal:   3,
		ToSeal:     1,
		Resealed:   2,
		Sealed:     1,
		Moved:      1,
		Unopenable: []string{"u-lost"},
		After:      &passwordseal.ResealReport{Current: "k2", ByKey: map[string]int64{"k1": 1, "k2": 8}, ToReseal: 1},
		Servers:    []keyagreement.Record{{ID: "pod-a/1f2e", Host: "pod-a", Current: "k2"}, {ID: "pod-b/9c8d", Host: "pod-b", Current: "k1"}},
		Measured:   true,
	}
	out := captureStdout(t, func() error {
		printPasswordHashReport(newPrinter(), rep, true, nil)
		return nil
	})
	for _, want := range []string{"current", "k2", "k1", "unsealed", "to re-seal", "to seal", "re-sealed", "moved meanwhile", "u-lost", "after the re-seal"} {
		if !strings.Contains(out, want) {
			t.Fatalf("report %q does not show %q", out, want)
		}
	}
	if !regexp.MustCompile(`pod-b/9c8d\s+pod-b\s+k1`).MatchString(out) {
		t.Fatalf("report %q does not show each live server's current key", out)
	}
	if !regexp.MustCompile(`current:\s+k2`).MatchString(out) {
		t.Fatalf("report %q does not name the current key as current: k2", out)
	}
	// The counts after the apply are the second pass's: k2 opens 8 hashes.
	after := out[strings.Index(out, "after the re-seal"):]
	if !strings.Contains(after, "8") || !strings.Contains(after, "k2") {
		t.Fatalf("the counts after the re-seal %q do not show the second pass", after)
	}
}

// A run refused before the hashes were counted (the key agreement) prints
// the servers and the current key, and no count: a zero it never measured
// would read as "nothing under the old key".
func TestMigratePasswordHashesPrintsNoUnmeasuredCount(t *testing.T) {
	rep := passwordseal.ResealReport{Current: "k2", Servers: []keyagreement.Record{{ID: "pod-a/1f2e", Host: "pod-a", Current: "k1"}}}
	refusal := fmt.Errorf("passwordseal: reseal: %w: key \"k2\": 1 of 1 live servers differ: pod-a/1f2e on pod-a (current key k1)", keyagreement.ErrDisagree)
	out := captureStdout(t, func() error {
		printPasswordHashReport(newPrinter(), rep, true, refusal)
		return nil
	})
	if !strings.Contains(out, "refused:") || !strings.Contains(out, "pod-a/1f2e on pod-a (current key k1)") {
		t.Fatalf("a refused run printed %q, want the reason: the key and the servers that differ", out)
	}
	doc, err := json.Marshal(passwordHashReportJSON(rep, refusal))
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(doc, &got); err != nil {
		t.Fatal(err)
	}
	if msg, _ := got["error"].(string); !strings.Contains(msg, `key "k2"`) || !strings.Contains(msg, "pod-a/1f2e") || got["measured"] != false {
		t.Fatalf("--json of a refused run = %s, want the error naming the key and the server, measured false", doc)
	}
	for _, unwanted := range []string{"unsealed", "to_reseal", "by_key", "resealed"} {
		if _, ok := got[unwanted]; ok {
			t.Fatalf("--json of a refused run carries %q: %s", unwanted, doc)
		}
	}
	measured := rep
	measured.Measured = true
	if doc, _ := json.Marshal(passwordHashReportJSON(measured, nil)); !strings.Contains(string(doc), `"unsealed":0`) || strings.Contains(string(doc), `"error"`) {
		t.Fatalf("--json of a measured run = %s, want the counts and no error", doc)
	}
	for _, unwanted := range []string{"unsealed:", "to re-seal:", "re-sealed:", "SEALED HASHES"} {
		if strings.Contains(out, unwanted) {
			t.Fatalf("a refused run printed %q: %q", unwanted, out)
		}
	}
	if !strings.Contains(out, "pod-a/1f2e") || !strings.Contains(out, "not counted") {
		t.Fatalf("a refused run printed %q, want the servers and that nothing was counted", out)
	}
}

// The tools take the key forms as the server does: given both the bare key
// and the ring, the ring wins, the bare key is ignored and a warning says
// so; the report names the ring it used.
func TestTheMigrateToolsUseTheRingOverTheBareKey(t *testing.T) {
	var cfg iterconfig.Config
	cfg.Auth.SecretsKey = "Y2FuZGlkYXRlLWtleS1jYW5kaWRhdGUta2V5LTMyYg=="
	cfg.Auth.SecretsKeys = "k1=cG9kLXJpbmcta2V5LXBvZC1yaW5nLWtleS0zMmJ5dGU="
	cfg.Auth.SecretsKeyID = "k1"
	var warned strings.Builder
	sealer, err := migrateEpochSealer(cfg, &warned)
	if err != nil {
		t.Fatalf("both key forms: %v, want the ring used", err)
	}
	if sealer.CurrentKeyID() != "k1" {
		t.Fatalf("the ring used has current %q, want k1 (the bare key ignored)", sealer.CurrentKeyID())
	}
	if !strings.Contains(warned.String(), "ITERION_SECRETS_KEY is set but ITERION_SECRETS_KEYS wins; the bare key is ignored") {
		t.Fatalf("stderr %q, want the server's warning", warned.String())
	}
	out := captureStdout(t, func() error {
		printPasswordHashReport(newPrinter(), passwordseal.ResealReport{Current: "k1", Ring: []string{"k1"}, ByKey: map[string]int64{}, Measured: true}, false, nil)
		return nil
	})
	if !strings.Contains(out, "key ring used: k1 (current k1)") {
		t.Fatalf("report %q, want the ring it used named", out)
	}
}

// A key id no pin holds is reported as such: a check of a key against its
// pin under an id never pinned is no match.
func TestMigratePasswordHashesSaysWhatIsNotPinned(t *testing.T) {
	rep := passwordseal.ResealReport{Current: "cand", ByKey: map[string]int64{}, Measured: true, Unpinned: []string{"cand"}}
	out := captureStdout(t, func() error {
		printPasswordHashReport(newPrinter(), rep, false, nil)
		return nil
	})
	if !strings.Contains(out, "key id cand: not pinned — nothing compared") {
		t.Fatalf("report %q, want the unpinned id said", out)
	}
}

// --export-key reads the ring as a server does, whatever spelling the
// deployment used — plain, ", " folded, one entry per line — and writes the
// id's key; it refuses a terminal with no override (not /dev/null),
// and an id the ring lacks, naming a bare key the ring leaves ignored.
func TestExportSecretsKeyReadsTheRingAsTheServerDoes(t *testing.T) {
	k1 := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{1}, 32))
	k2 := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{2}, 32))
	for name, spec := range map[string]string{
		"plain":    "default=" + k1 + ",k2=" + k2,
		"folded":   "default=" + k1 + ", k2=" + k2,
		"by lines": "default=" + k1 + ",\n  k2=" + k2 + "\n",
	} {
		t.Run(name, func(t *testing.T) {
			out, err := os.Create(filepath.Join(t.TempDir(), "candidate-key.txt"))
			if err != nil {
				t.Fatal(err)
			}
			defer out.Close()
			if err := exportSecretsKey(out, "", spec, "k2"); err != nil {
				t.Fatal(err)
			}
			got, err := os.ReadFile(out.Name())
			if err != nil {
				t.Fatal(err)
			}
			if strings.TrimSpace(string(got)) != k2 {
				t.Fatalf("exported %q, want the k2 key", got)
			}
		})
	}
	bare, err := os.Create(filepath.Join(t.TempDir(), "bare.txt"))
	if err != nil {
		t.Fatal(err)
	}
	defer bare.Close()
	if err := exportSecretsKey(bare, k1, "", "default"); err != nil {
		t.Fatalf("a bare key under default: %v", err)
	}
	if err := exportSecretsKey(bare, "", "default="+k1, "k9"); !errors.Is(err, cli.ErrUserInput) || !strings.Contains(err.Error(), "default") || strings.Contains(err.Error(), "ignored") {
		t.Fatalf("an id the ring lacks: %v, want a refusal naming the ring's ids", err)
	}
	// A bare key alongside the ring is ignored, by the server as here: the
	// refusal says so rather than "no pod holds it", and prints no key.
	err = exportSecretsKey(bare, k1, "k2="+k2, "default")
	if !errors.Is(err, cli.ErrUserInput) || !strings.Contains(err.Error(), "a bare ITERION_SECRETS_KEY is set and ignored because ITERION_SECRETS_KEYS wins") {
		t.Fatalf("default with a bare key the ring leaves ignored: %v, want the ignored bare key named", err)
	}
	if strings.Contains(err.Error(), k1) || strings.Contains(err.Error(), k2) {
		t.Fatal("the refusal prints a key")
	}
	// A terminal is refused, with no override; a character device that is
	// no terminal (/dev/null: `--export-key … > /dev/null`) takes the key.
	ptmx, tty, err := pty.Open()
	if err != nil {
		t.Skipf("no pseudo-terminal here: %v", err)
	}
	defer ptmx.Close()
	defer tty.Close()
	if err := exportSecretsKey(tty, k1, "", "default"); !errors.Is(err, cli.ErrUserInput) || !strings.Contains(err.Error(), "stdout is a terminal") || strings.Contains(err.Error(), k1) {
		t.Fatalf("a terminal: %v, want it refused, no key in the refusal", err)
	}
	dev, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer dev.Close()
	if err := exportSecretsKey(dev, k1, "", "default"); err != nil {
		t.Fatalf("/dev/null, a character device that is no terminal: %v, want the key written", err)
	}
}

// --export-key reads the ring as the server loads it: a key set only in the
// --config YAML (auth.secrets_key) is exported, as the server would use it.
func TestExportKeyReadsTheServersYAML(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ITERION_MODE", "")
	t.Setenv("ITERION_SECRETS_KEY", "")
	t.Setenv("ITERION_SECRETS_KEYS", "")
	key := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32))
	cfgPath := filepath.Join(t.TempDir(), "iterion.yaml")
	if err := os.WriteFile(cfgPath, []byte("auth:\n  secrets_key: \""+key+"\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	saved := migratePasswordHashesOpts
	t.Cleanup(func() { migratePasswordHashesOpts = saved })
	migratePasswordHashesOpts.exportKey = "default"
	migratePasswordHashesOpts.configPath = cfgPath
	migratePasswordHashesCmd.SetContext(context.Background())
	out := captureStdout(t, func() error { return runMigratePasswordHashes(migratePasswordHashesCmd, nil) })
	if strings.TrimSpace(out) != key {
		t.Fatalf("--export-key default with the key in --config's YAML exported %d bytes, want the YAML's key", len(strings.TrimSpace(out)))
	}
}
