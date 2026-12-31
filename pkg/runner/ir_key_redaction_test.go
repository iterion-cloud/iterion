package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"testing"

	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/queue"
	"github.com/iterion-cloud/iterion/pkg/store"
)

var irContentNonceOf = regexp.MustCompile(`-bundle-ir-[0-9a-f]{64}-([0-9a-f]{32})`)

// A run whose out-of-band IR fails to load shows the failure — its error,
// its pre-engine refusal, its events, and the error the delivery parks on —
// without the nonce of the IR's content id: a reader of the run who learnt
// it could name a run after the id, and a server of an earlier release,
// mid-rollout or after a rollback, would then write that run's program
// where this message's redelivery loads it (#3867). The run id and the
// digest stay, and the operator log keeps the full key. Red when any of
// these texts carries the nonce, including through a store error that
// names the key, or when the digest refusal stops being ErrIRDigestMismatch.
func TestExecuteRun_AnOutOfBandIRFailureNeverShowsItsNonce(t *testing.T) {
	for _, tc := range []struct {
		name     string
		breakIt  func(t *testing.T, blobs *fakeIRBlobs, ref *queue.IRRef)
		mismatch bool
	}{
		{"the IR cannot be fetched, the store's error naming its key", func(t *testing.T, blobs *fakeIRBlobs, ref *queue.IRRef) {
			blobs.err = fmt.Errorf("store/mongo: get IR blob %s: %w", ref.StorageKey, errors.New("server selection error: context deadline exceeded"))
		}, false},
		{"the IR is not the program the message published", func(t *testing.T, blobs *fakeIRBlobs, ref *queue.IRRef) {
			blobs.blobs[ref.StorageKey] = irProgram(t, "later")
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fs, err := store.New(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			if _, err := fs.CreateRun(ctx, "run-big", "first", nil); err != nil {
				t.Fatal(err)
			}
			blobs := &fakeIRBlobs{}
			ref := offloadIR(t, blobs, "run-big", irProgram(t, "first"))
			m := irContentNonceOf.FindStringSubmatch(ref.StorageKey)
			if m == nil {
				t.Fatalf("storage key %q names no IR content id", ref.StorageKey)
			}
			nonce := m[1]
			tc.breakIt(t, blobs, ref)
			var operator bytes.Buffer
			r := &Runner{cfg: Config{Store: &irBlobFSStore{FilesystemRunStore: fs, fakeIRBlobs: blobs}, Logger: iterlog.New(iterlog.LevelDebug, &operator)}}
			msg := &queue.RunMessage{RunID: "run-big", WorkflowName: "first", WorkflowHash: "e7e2f6e6", IRRef: ref}
			execErr := r.executeRun(ctx, msg, nil, nil)
			if execErr == nil {
				t.Fatal("the run executed although its IR did not load")
			}
			if tc.mismatch && !errors.Is(execErr, ErrIRDigestMismatch) {
				t.Fatalf("executeRun err = %v, want ErrIRDigestMismatch still reachable", execErr)
			}
			if strings.Contains(execErr.Error(), nonce) {
				t.Errorf("the error the delivery parks on names the nonce: %v", execErr)
			}
			if !strings.Contains(execErr.Error(), "run-big-bundle-ir-") || !strings.Contains(execErr.Error(), store.RedactedIRContentNonce) {
				t.Errorf("the error %q no longer names the content id with its nonce redacted: an operator cannot locate the object", execErr)
			}
			run, err := fs.LoadRun(ctx, "run-big")
			if err != nil {
				t.Fatal(err)
			}
			doc, err := json.Marshal(run)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(doc), nonce) {
				t.Errorf("the run's document names the nonce: %s", doc)
			}
			if run.PreEngineRefusal == nil && run.Error == "" {
				t.Fatalf("the run shows no failure at all (%s): the refusal this test reads was not written", doc)
			}
			events, err := fs.LoadEvents(ctx, "run-big")
			if err != nil {
				t.Fatal(err)
			}
			for _, ev := range events {
				b, err := json.Marshal(ev)
				if err != nil {
					t.Fatal(err)
				}
				if strings.Contains(string(b), nonce) {
					t.Errorf("event %s names the nonce: %s", ev.Type, b)
				}
			}
			if !strings.Contains(operator.String(), nonce) {
				t.Errorf("the operator log lost the full key:\n%s", operator.String())
			}
		})
	}
}

// A runner whose store cannot fetch IR blobs refuses the message naming the
// content id without its nonce. Red when that refusal names the nonce.
func TestLoadWorkflow_NoIRSeamNeverShowsTheNonce(t *testing.T) {
	ref := offloadIR(t, &fakeIRBlobs{}, "run-big", irProgram(t, "first"))
	nonce := irContentNonceOf.FindStringSubmatch(ref.StorageKey)[1]
	msg := &queue.RunMessage{RunID: "run-big", WorkflowName: "first", IRRef: ref}
	_, err := loadWorkflow(context.Background(), msg, nil, nil)
	if err == nil {
		t.Fatal("a runner without the IR seam loaded an out-of-band IR")
	}
	if strings.Contains(err.Error(), nonce) || !strings.Contains(err.Error(), store.RedactedIRContentNonce) {
		t.Fatalf("refusal %q, want the content id with its nonce redacted", err)
	}
}
