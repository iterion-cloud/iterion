//go:build clilive

package mongo

import (
	"context"
	"io"
	"net/http"
	"os"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/backend/acp/isolated"
	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/backend/model"
	"github.com/iterion-cloud/iterion/pkg/backend/tool"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/internal/mongotest"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/queue"
	natsqueue "github.com/iterion-cloud/iterion/pkg/queue/nats"
	"github.com/iterion-cloud/iterion/pkg/runtime"
	"github.com/iterion-cloud/iterion/pkg/runview"
	"github.com/iterion-cloud/iterion/pkg/sandbox/kubernetes"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/blob"
)

// TestACPKubernetesHandoff runs once per phase of the scratch kind harness,
// each in its own launcher pod: no shared Go heap, tool pod, guest, disk or
// live model. Pause and resume hand a paused question across through the
// Mongo checkpoint alone. Kill holds both decisions in flight until the
// harness force-deletes its pod; successor then meets the orphaned
// reservations the kill left behind.
func TestACPKubernetesHandoff(t *testing.T) {
	var phase acpHandoffPhase
	switch os.Getenv("ITERION_ACP_TEST_KIND_PHASE") {
	case "":
		t.Skip("requires the isolated kind handoff fixture")
	case "pause":
		phase = acpPause
	case "resume":
		phase = acpResume
	case "kill":
		phase = acpKill
	case "successor":
		phase = acpSuccessor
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
	// The forced-stop phases use their own database, lease buckets and
	// object bucket, and per-model run IDs (acpRunID).
	scope := "acp"
	if place.phase == acpKill || place.phase == acpSuccessor {
		scope = "acp_kill"
	}
	cfg := natsqueue.Config{URL: "nats://" + state + ":4222", Pool: "acp-" + strings.ReplaceAll(key, "_", "-"), KVBucket: scope + "_lock_" + key, RolloutKVBucket: scope + "_rollout_" + key, LockTTL: 3 * time.Second, Logger: iterlog.Nop()}
	ctx := store.WithOwner(store.WithLeaseIdentity(store.WithTenant(base, "acp-tenant"), "acp-tenant", cfg.Pool), "operator")
	// In pause and resume, each model repeats the same run ID in its own
	// database and bucket.
	const endpoint = "http://" + state + ":8333"
	bucket := strings.ReplaceAll(scope+"-"+key, "_", "-")
	if place.phase == acpPause || place.phase == acpKill {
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
		s, err := New(ctx, Config{URI: "mongodb://" + state + ":27017/?replicaSet=rs0&directConnection=true", Database: "kind_" + scope + "_" + key, Blob: objects,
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
	if place.phase == acpSuccessor {
		next, _ := open("successor")
		refuseKindOrphan(t, ctx, next, cfg.LockTTL, place)
		return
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

// refuseKindOrphan runs in a fresh launcher pod after the harness
// force-stopped the previous one while its decision was in flight. The
// successor takes the expired lease, finds the model reservation still
// armed, parks the run as an ambiguous effect and refuses to replay it,
// forced or not, keeping the reservation: the lost decision may have spent
// and acted, and only the guest knew.
func refuseKindOrphan(t *testing.T, ctx context.Context, s *Store, ttl time.Duration, place *acpPlacement) {
	id := acpRunID(place)
	active, release := acpRunnerLease(t, ctx, id, s, nil, &acpOwnerLoss{ttl: ttl}, true)
	defer release()
	doc, err := s.LoadRun(active, id)
	if err != nil {
		t.Fatal(err)
	}
	if doc.Status != store.RunStatusRunning || len(doc.PendingModelEffects) != 1 ||
		(doc.Checkpoint != nil && doc.Checkpoint.Outputs["judge"] != nil) {
		t.Fatalf("expected the killed decision still reserved, status=%s pending=%d", doc.Status, len(doc.PendingModelEffects))
	}
	changed, err := runview.RecordOrphan(active, s, doc, store.RunStatusFailedResumable, "launcher lost",
		store.RunOutcomeMeta{Code: store.FailureProcessOrphaned, Continuation: store.ContinuationRedeliveryPending})
	if err != nil || !changed {
		t.Fatalf("promote orphan: changed=%t err=%v", changed, err)
	}
	parked, err := s.LoadRun(active, id)
	if err != nil || parked.Status != store.RunStatusFailedResumable || parked.FailureCode != store.FailureAmbiguousEffect ||
		parked.ContinuationState != store.ContinuationFinal {
		t.Fatalf("the orphan was not parked as an ambiguous effect: %v", err)
	}
	// The reservation itself keeps the run off redelivery.
	if !reflect.DeepEqual(parked.PendingModelEffects, doc.PendingModelEffects) ||
		queue.Admit(&queue.RunMessage{RunID: id}, parked).Drop != queue.DropPendingModelEffect {
		t.Fatal("the park lost the reservation that keeps the run off redelivery")
	}
	// The same workflow, funded host and guest placement as the killed
	// launcher. The empty tool registry stops a replay at task build,
	// before any backend call, so the vendor callback is plumbing: what
	// this proves is the refusal's class and the kept reservation.
	wf := acpResumeWorkflow(t, place.receipt.Model)
	wf.Sandbox = place.owned
	runCtx, _ := place.funded(active, id, func(api.CreateMessageRequest) string {
		t.Error("the successor reached the vendor")
		return `{"text":"done"}`
	})
	rp := model.RetryPolicy{MaxAttempts: 1, MaxAttemptsTransient: 1, BackoffBase: time.Millisecond}
	reg := model.NewRegistry()
	br := delegate.NewRegistry()
	br.Register(delegate.BackendClaw, model.NewClawBackend(reg, model.EventHooks{}, rp))
	work := t.TempDir()
	exec := model.NewClawExecutor(reg, wf, model.WithBackendRegistry(br), model.WithToolRegistry(tool.NewRegistry()),
		model.WithWorkDir(work), model.WithLogger(iterlog.Nop()), model.WithRetryPolicy(rp))
	defer func() { _ = exec.Close() }()
	identity, _ := store.LeaseIdentityFromContext(ctx)
	for _, force := range []bool{false, true} {
		err := runtime.New(wf, s, exec, runtime.WithWorkDir(work), runtime.WithLogger(iterlog.Nop()), runtime.WithRunnerPool(identity.Pool),
			runtime.WithForceResume(force), runtime.WithResumeCause(store.AttemptRecovered)).Resume(runCtx, id, nil)
		after, loadErr := s.LoadRun(active, id)
		if !runtime.IsAmbiguousEffect(err) || loadErr != nil || len(after.PendingModelEffects) != 1 {
			t.Fatalf("resume force=%t must refuse replay and keep the reservation, got %v", force, err)
		}
	}
}
