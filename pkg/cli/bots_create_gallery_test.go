package cli

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/botscaffold"
)

// TestBotsCreate_EveryTemplateValidates walks the operator's first loop for
// EVERY gallery template — `iterion bots create <slug> --template <id>` then
// `iterion validate bots/<slug>` — and checks the exact verdict.
//
// Distinct from botscaffold's own TestGalleryShapes, which compiles the
// rendered workflow in-process: this is the CLI path, so it also covers the
// manifest cross-check (bundlelint: var maps, capabilities, per-bot-memory
// name stability) that only `validate` runs, and the bundle promotion the
// bare-file form goes through. A shape that compiles but whose manifest
// disagrees with it would ship a bundle whose very first validate is red.
func TestBotsCreate_EveryTemplateValidates(t *testing.T) {
	for _, tpl := range botscaffold.Templates() {
		t.Run(tpl.ID, func(t *testing.T) {
			inTempWorkspace(t)
			p, _ := testPrinter()
			// The model and backend are pinned: `validate` does not waive
			// C018 (no model and no credential the host can detect), a
			// bare CI has no credential, and the test measures the scaffold
			// and the bundle lint, not the host.
			if err := BotsCreate(context.Background(), BotsCreateOptions{Slug: tpl.ID, Template: tpl.ID, Model: "anthropic/claude-opus-4-8", Backend: "claude_code"}, p); err != nil {
				t.Fatalf("bots create --template %s: %v", tpl.ID, err)
			}
			// Both forms, because they are one verdict: the bundle
			// directory and the bare main.bot promoted to it.
			for _, target := range []string{filepath.Join("bots", tpl.ID), filepath.Join("bots", tpl.ID, "main.bot")} {
				jp, out := jsonPrinter()
				err := RunValidate(target, jp)
				var result struct {
					Valid       bool     `json:"valid"`
					Parse       []string `json:"parse_diagnostics"`
					Compile     []string `json:"compile_diagnostics"`
					BundleDiags []string `json:"bundle_diagnostics"`
				}
				if jerr := json.Unmarshal(out.Bytes(), &result); jerr != nil {
					t.Fatalf("validate %s: output is not JSON: %v\n%s", target, jerr, out.String())
				}
				if err != nil || !result.Valid {
					t.Errorf("validate %s: %v — parse=%v compile=%v bundle=%v",
						target, err, result.Parse, result.Compile, result.BundleDiags)
				}
				// Only the contract tutorial deliberately demonstrates
				// unchecked clauses. Pin each one so extra warnings still fail.
				var want []string
				if tpl.ID == "contract" {
					want = []string{
						`warning [C360]: contract "public": output "report": file.media_type is unchecked at execution`,
						`warning [C360]: contract "public": output "report": file.schema is unchecked at execution`,
						`warning [C360]: contract "public": criterion "goal_is_not_empty" (min_length) is unchecked at execution`,
						`warning [C360]: contract "public": criterion "summary_is_not_empty" (min_length) is unchecked at execution`,
					}
				}
				if !slices.Equal(result.Compile, want) || len(result.Parse) != 0 {
					t.Errorf("validate %s: got parse=%v compile=%v, want only %v", target, result.Parse, result.Compile, want)
				}
			}
		})
	}
}
