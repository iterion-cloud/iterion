//go:build clilive

package mongo

import (
	"context"
	"io"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/backend/acp/isolated"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/internal/mongotest"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	natsqueue "github.com/iterion-cloud/iterion/pkg/queue/nats"
	"github.com/iterion-cloud/iterion/pkg/sandbox/kubernetes"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/blob"
)

// TestACPKubernetesHandoff is run twice by the scratch kind harness. There
// is no shared Go heap, tool pod, guest, disk or live model.
// The first launcher is deleted before the second starts. The only state
// that can carry the paused question across is the Mongo checkpoint.
func TestACPKubernetesHandoff(t *testing.T) {
	var phase acpHandoffPhase
	switch os.Getenv("ITERION_ACP_TEST_KIND_PHASE") {
	case "":
		t.Skip("requires the isolated kind handoff fixture")
	case "pause":
		phase = acpPause
	case "resume":
		phase = acpResume
	default:
		t.Fatal("unknown handoff phase")
	}
	_, namespace, err := kubernetes.Detect()
	guest := os.Getenv("ITERION_ACP_TEST_KUBE_IMAGE")
	tool := os.Getenv("ITERION_ACP_TEST_TOOL_IMAGE")
	if err != nil || namespace != "acp-witness" || !strings.HasPrefix(guest, "localhost/acp-local-") ||
		!strings.HasPrefix(tool, "localhost/acp-local-") || !strings.Contains(tool, "@sha256:") {
		t.Fatal("requires test images inside the acp-witness namespace")
	}
	k := isolated.Kubernetes{Image: guest, Namespace: "acp-qualification", ControlTimeout: 30 * time.Second, Lifetime: 2 * time.Minute}
	testFundedACPHandoff(t, phase, nil, k.Provisioner, func(t *testing.T, place *acpPlacement) {
		const post = "if test -f resuming; then printf %s confirmed > decision; else printf %s observed > brief; fi"
		place.owned = &ir.SandboxSpec{Mode: "inline", Image: tool, User: "1000:1000", HostState: "none", PostCreate: post}
		runKindPhase(t, place)
	})
}

func runKindPhase(t *testing.T, place *acpPlacement) {
	base, cancel := mongotest.Ctx(t)
	defer cancel()
	const state = "acp-state.acp-state.svc.cluster.local"
	// One ephemeral, namespaced state pod. Never accept the developer's
	// test service URLs or a production database from the environment.
	key := strings.ReplaceAll(place.receipt.Model, ".", "_")
	key = strings.ReplaceAll(key, "-", "_")
	cfg := natsqueue.Config{URL: "nats://" + state + ":4222", Pool: "acp-" + strings.ReplaceAll(key, "_", "-"), KVBucket: "acp_lock_" + key, RolloutKVBucket: "acp_rollout_" + key, LockTTL: 3 * time.Second, Logger: iterlog.Nop()}
	ctx := store.WithOwner(store.WithLeaseIdentity(store.WithTenant(base, "acp-tenant"), "acp-tenant", cfg.Pool), "operator")
	// Each model repeats the same run ID in its own database and bucket.
	const endpoint = "http://" + state + ":8333"
	bucket := "acp-" + strings.ReplaceAll(key, "_", "-")
	if place.phase == acpPause {
		// The disposable service accepts fixture requests inside the test
		// namespace. Create exactly one bucket before the first write.
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, endpoint+"/"+bucket, nil)
		if err != nil {
			t.Fatal(err)
		}
		res, err := (&http.Transport{DisableKeepAlives: true}).RoundTrip(req)
		if err != nil {
			t.Fatalf("create test bucket: %T", err)
		}
		_ = res.Body.Close()
		if res.StatusCode != http.StatusOK {
			t.Fatalf("bucket status %d", res.StatusCode)
		}
	}
	var restored atomic.Int64
	open := func(owner string) (*Store, *natsqueue.Conn) {
		conn, err := natsqueue.Connect(ctx, cfg)
		if err != nil {
			t.Fatalf("connect to JetStream: %T", err)
		}
		t.Cleanup(conn.Close)
		// Explicit inert fixture values keep the SDK off ambient profiles.
		client, err := blob.NewS3(ctx, blob.Config{Endpoint: endpoint, Region: "us-east-1", Bucket: bucket, UsePathStyle: true, AccessKeyID: "fixture", SecretAccessKey: "fixture"})
		if err != nil {
			t.Fatalf("S3 client: %T", err)
		}
		t.Cleanup(func() { _ = client.Close() })
		if err := client.Ping(ctx); err != nil {
			t.Fatalf("bucket unavailable: %T", err)
		}
		objects := &kindObjects{S3Client: client, restored: &restored}
		s, err := New(ctx, Config{URI: "mongodb://" + state + ":27017/?replicaSet=rs0&directConnection=true", Database: "kind_acp_" + key, Blob: objects,
			LockProvider: natsqueue.NewLockProvider(conn, owner), Logger: iterlog.Nop()})
		if err != nil {
			t.Fatalf("open Mongo: %T", err)
		}
		t.Cleanup(func() {
			cleanup, stop := mongotest.TeardownCtx()
			defer stop()
			if err := s.Close(cleanup); err != nil {
				t.Errorf("close Mongo: %T", err)
			}
		})
		return s, conn
	}
	first, owner := open("first")
	next, _ := open("successor")
	testACPResume(t, ctx, first, next, &acpOwnerLoss{disconnect: owner.Close, ttl: cfg.LockTTL}, place)
	if place.phase == acpResume && restored.Load() == 0 {
		t.Fatal("resume did not read the previous pod's scratch bank")
	}
}

// Observe bytes read through the real format-bound S3 client. Both
// namespaces delegate all key selection and archive I/O to the client.
type kindObjects struct {
	*blob.S3Client
	restored *atomic.Int64
}

func (s *kindObjects) RunObjectsForFormat(format int) (blob.RunObjects, error) {
	return s.observe(s.S3Client.RunObjectsForFormat(format))
}
func (s *kindObjects) RunObjectsForScope(scope store.IncarnationDataScope) (blob.RunObjects, error) {
	return s.observe(s.S3Client.RunObjectsForScope(scope))
}
func (s *kindObjects) observe(v blob.RunObjects, err error) (blob.RunObjects, error) {
	if b, ok := v.(blob.ScratchBanker); ok && err == nil {
		return &kindScratch{v, b, s.restored}, nil
	}
	return v, err
}

type kindScratch struct {
	blob.RunObjects
	blob.ScratchBanker
	restored *atomic.Int64
}

func (b *kindScratch) OpenScratchBank(ctx context.Context, id string) (io.ReadCloser, error) {
	r, err := b.ScratchBanker.OpenScratchBank(ctx, id)
	if err != nil {
		return nil, err
	}
	return &kindReader{r, b.restored}, nil
}

type kindReader struct {
	io.ReadCloser
	restored *atomic.Int64
}

func (r *kindReader) Read(buf []byte) (int, error) {
	n, err := r.ReadCloser.Read(buf)
	r.restored.Add(int64(n))
	return n, err
}
