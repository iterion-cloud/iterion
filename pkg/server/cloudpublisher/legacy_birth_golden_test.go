package cloudpublisher

import (
	"bytes"
	"flag"
	"os"
	"path/filepath"
	"regexp"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/runview"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// updateLegacyBirthGolden regenerates testdata/legacy_birth_*.golden.json.
// Only ever run on a tree whose publisher is the reference: the golden states
// the bytes a legacy cloud launch persists, so any move of them is reviewed
// as a diff.
var updateLegacyBirthGolden = flag.Bool("update-legacy-birth-golden", false, "rewrite the legacy cloud-launch birth goldens")

// legacyVolatile matches the values of a run document that differ on every
// launch: the instants, the birth identity, the execution epoch and this
// build's version. They are masked by key, so their presence stays compared.
var legacyVolatile = regexp.MustCompile(`"(created_at|updated_at|queued_at|submission_attempt_at|birth_id|execution_epoch|iterion_version|launch_env|namespace|workflow_root)": ("[^"]*"|\{[^{}]*\})`)

// legacyStoreID matches the run store's identity, a digest of the test's
// temporary root.
var legacyStoreID = regexp.MustCompile(`"id": "store-v1:[0-9a-f]+"`)

// legacyBirthRecord is run id's run.json on the filesystem store rooted at
// root, its volatile values masked: keyID is the capped key's generated id.
func legacyBirthRecord(t *testing.T, root, id, keyID string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(root, "runs", id, "run.json"))
	if err != nil {
		t.Fatalf("read the run document of %s: %v", id, err)
	}
	raw = legacyVolatile.ReplaceAll(raw, []byte(`"$1": "<volatile>"`))
	raw = legacyStoreID.ReplaceAll(raw, []byte(`"id": "<volatile>"`))
	raw = bytes.ReplaceAll(raw, []byte(keyID), []byte("<key-id>"))
	return append(raw, '\n')
}

// compareLegacyBirthGolden compares got with testdata/<name>, or rewrites it.
func compareLegacyBirthGolden(t *testing.T, name string, got []byte) {
	t.Helper()
	golden := filepath.Join("testdata", name)
	if *updateLegacyBirthGolden {
		if err := os.WriteFile(golden, got, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatalf("read golden: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("the legacy cloud launch persisted another document than %s (-update-legacy-birth-golden only on a reference tree):\n got: %s\nwant: %s", golden, got, want)
	}
}

// goldenLaunchSpec states every launch fact the publisher copies onto the
// run document, so a field the legacy birth stops writing, or writes
// otherwise, moves the golden.
func goldenLaunchSpec() runview.LaunchSpec {
	spec := launchSpec(nil)
	spec.Vars = map[string]string{"target": "main", "count": "3"}
	spec.AllowUnknownInputs = true
	spec.SubmissionKey = "golden-key"
	spec.RepoURL = "https://forge.example/acme/app.git"
	spec.RepoRef = "main"
	spec.ProjectPath = "acme/app"
	spec.Permission = "auto"
	spec.ParentNodeID = "node"
	spec.ShardLabel = "shard"
	spec.CallbackURL = "https://callback.example/run"
	spec.RetryPolicy = &store.RunRetryPolicy{MaxAttempts: 4}
	return spec
}

// TestLegacyCloudLaunchPersistsTheGoldenDocument pins the bytes a legacy
// cloud launch persists (ADR-181 D3, Exact P8a): the queued launch and the
// launch its admission parks, on the filesystem store, which births legacy in
// every release build. An Exact birth goes through the birth port; the
// legacy one keeps its whole-document save, byte for byte.
func TestLegacyCloudLaunchPersistsTheGoldenDocument(t *testing.T) {
	f := newCappedFixture(t, 1)
	root := f.spy.RunStore.(*store.FilesystemRunStore).Root()
	p := f.publisher()
	queuedID := runview.SubmissionRunID(cappedTeam, "golden-key")
	queued := goldenLaunchSpec()
	queued.KeyOverrides = map[string]string{"anthropic": f.keyID}
	if _, err := p.SubmitLaunch(f.ctx, queuedID, queued, cappedWorkflow(), &runview.CompiledSource{Hash: "hash"}); err != nil {
		t.Fatalf("launch %s: %v", queuedID, err)
	}
	f.assertQueued(t, queuedID)
	compareLegacyBirthGolden(t, "legacy_birth_queued.golden.json", legacyBirthRecord(t, root, queuedID, f.keyID))

	parkedID := runview.SubmissionRunID(cappedTeam, "golden-key-parked")
	parked := goldenLaunchSpec()
	parked.SubmissionKey = "golden-key-parked"
	parked.KeyOverrides = map[string]string{"anthropic": f.keyID}
	if _, err := p.SubmitLaunch(f.ctx, parkedID, parked, cappedWorkflow(), &runview.CompiledSource{Hash: "hash"}); err != nil {
		t.Fatalf("launch %s: %v", parkedID, err)
	}
	f.assertParked(t, parkedID)
	compareLegacyBirthGolden(t, "legacy_birth_parked.golden.json", legacyBirthRecord(t, root, parkedID, f.keyID))
}
