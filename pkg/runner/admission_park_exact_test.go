//go:build iterion_exact

package runner

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/iterion-cloud/iterion/pkg/eventbus"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/notify"
	"github.com/iterion-cloud/iterion/pkg/queue"
	natsq "github.com/iterion-cloud/iterion/pkg/queue/nats"
	"github.com/iterion-cloud/iterion/pkg/runview"
	"github.com/iterion-cloud/iterion/pkg/server/cloudpublisher"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/storetest"
	"github.com/iterion-cloud/iterion/pkg/trigger"
)

// TestTheAdmissionParkOfACloudBornExactRunIsBound is the admission park of a
// run the real publisher births Exact × Incarnation: its final delivery,
// fenced by a runner epoch this runner does not serve (a mixed-fleet
// rollout), is parked on the DLQ through the real JetStream path
// (decodeOrTerm). The delivery never reaches a pickup, and the park observes
// the run itself (observeParkedRun): its status flip reaches the birth, so
// the run reads failed_resumable DLQ_PARKED (a replay of the parked copy is
// then refused on admission), and the outcome's trigger event and webhook
// announce it. Each case runs on the filesystem store and on Mongo.
func TestTheAdmissionParkOfACloudBornExactRunIsBound(t *testing.T) {
	uri := os.Getenv("ITERION_TEST_NATS_URI")
	if uri == "" {
		storetest.MissingInfrastructure(t, "ITERION_TEST_NATS_URI")
	}
	for backend, open := range exactStampStores(t) {
		t.Run(backend, func(t *testing.T) {
			storetest.RequireIncarnation(t)
			t.Setenv("ITERION_SANDBOX_DEFAULT", "none")
			admissionParkOfAnExactRun(t, uri, open(t))
		})
	}
}

func admissionParkOfAnExactRun(t *testing.T, uri string, st store.RunStore) {
	t.Helper()
	var hooks struct {
		sync.Mutex
		statuses []string
	}
	callback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		defer req.Body.Close()
		var payload notify.CompletionPayload
		if err := json.NewDecoder(req.Body).Decode(&payload); err != nil {
			t.Errorf("decode completion callback: %v", err)
			http.Error(w, "bad payload", http.StatusBadRequest)
			return
		}
		hooks.Lock()
		hooks.statuses = append(hooks.statuses, payload.Status)
		hooks.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	defer callback.Close()

	ctx := store.WithIdentity(context.Background(), "team-1", "u1")
	var delivery queue.RunMessage
	publisher := cloudpublisher.NewForTesting(cloudpublisher.Config{Store: st, Logger: iterlog.Nop()}, func(_ context.Context, msg *queue.RunMessage) error {
		if err := msg.Validate(); err != nil {
			return err
		}
		body, err := json.Marshal(msg)
		if err != nil {
			return err
		}
		return json.Unmarshal(body, &delivery)
	})
	const source = "workflow main:\n  entry: done\n"
	wf, _ := transportWorkflow(t, source)
	runID := "cloud-exact-park-" + time.Now().UTC().Format("150405.000000000")
	spec := runview.LaunchSpec{FilePath: "main.bot", Source: source, CallbackURL: callback.URL}
	if _, err := publisher.SubmitLaunch(ctx, runID, spec, wf, &runview.CompiledSource{Hash: "hash"}); err != nil {
		t.Fatalf("launch: %v", err)
	}
	_, born, err := store.ObserveRun(ctx, st, runID)
	if err != nil {
		t.Fatal(err)
	}
	format, protocol := store.ExactBirths.Binding()
	if store.ValueFormat(born.FormatVersion) != format || born.DataProtocol != protocol || born.Status != store.RunStatusQueued {
		t.Fatalf("fixture: run born %s, format %d × protocol %d, want queued Exact × Incarnation", born.Status, born.FormatVersion, born.DataProtocol)
	}

	// The delivery a runner of the next epoch takes: this runner, epoch 0,
	// refuses it on each delivery and parks it on the last (MaxDeliver 2).
	conn, _ := schemaRolloutConn(t, uri)
	delivery.RunnerEpoch = 1
	payload, err := json.Marshal(&delivery)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.JetStream().Publish(context.Background(), natsq.SubjectRuns, payload, jetstream.WithMsgID(runID)); err != nil {
		t.Fatalf("publish: %v", err)
	}
	cons, err := conn.NewConsumer(context.Background())
	if err != nil {
		t.Fatalf("consumer: %v", err)
	}
	events := eventbus.NewInProcBus(iterlog.Nop())
	eventCh := make(chan trigger.Event, 4)
	cancelEvents, err := events.Subscribe("exact-admission-park", trigger.Matcher{}, func(_ context.Context, ev trigger.Event) error {
		eventCh <- ev
		return nil
	})
	if err != nil {
		t.Fatalf("subscribe outcome event: %v", err)
	}
	defer cancelEvents(context.Background())
	r := &Runner{cfg: Config{
		NATS:               conn,
		Events:             events,
		Store:              st,
		Logger:             iterlog.Nop(),
		EpochMismatchDelay: schemaRolloutTestNakDelay,
	}, completionNotifier: notify.New(iterlog.Nop(), time.Second, notify.WithAllowPrivate(true))}
	for want := 1; want <= 2; want++ {
		d, err := cons.Fetch(context.Background(), 5*time.Second)
		if err != nil {
			t.Fatalf("fetch delivery %d: %v", want, err)
		}
		if got := d.NumDelivered(); got != want {
			t.Fatalf("NumDelivered = %d, want %d", got, want)
		}
		if msg, ok := r.decodeOrTerm(d); ok || msg != nil {
			t.Fatalf("an epoch-0 runner admitted delivery %d of an epoch-1 message", want)
		}
	}
	if _, err := cons.Fetch(context.Background(), 300*time.Millisecond); !errors.Is(err, natsq.ErrNoMessage) {
		t.Fatalf("the parked delivery is still queued: %v", err)
	}

	_, after, err := store.ObserveRun(ctx, st, runID)
	if err != nil {
		t.Fatal(err)
	}
	if after.Status != store.RunStatusFailedResumable || after.FailureCode != store.FailureDLQParked || after.BirthID != born.BirthID {
		t.Fatalf("the parked run reads %s (%s, %q) on birth %q, want %s %s on its birth %q: the park's flip never reached it", after.Status, after.FailureCode, after.Error, after.BirthID, store.RunStatusFailedResumable, store.FailureDLQParked, born.BirthID)
	}
	select {
	case ev := <-eventCh:
		if ev.Kind != trigger.KindRunFailed || ev.Subject.ID != runID || ev.Payload["status"] != string(store.RunStatusFailedResumable) {
			t.Fatalf("outcome event (kind=%q run=%q status=%v), want (kind=%q run=%q status=%q)", ev.Kind, ev.Subject.ID, ev.Payload["status"], trigger.KindRunFailed, runID, store.RunStatusFailedResumable)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the park published no outcome event")
	}
	select {
	case ev := <-eventCh:
		t.Fatalf("the park published a second outcome event: %+v", ev)
	case <-time.After(200 * time.Millisecond):
	}
	hooks.Lock()
	defer hooks.Unlock()
	if len(hooks.statuses) != 1 || hooks.statuses[0] != string(store.RunStatusFailedResumable) {
		t.Fatalf("completion webhooks %v, want one, %s", hooks.statuses, store.RunStatusFailedResumable)
	}
}

// errReadFault is the read failure of a store whose reads are faulted
// (faultedReads).
var errReadFault = errors.New("faultedReads: the run store cannot be read")

// faultedReads fails every LoadRun of the store it is embedded in while on.
type faultedReads struct{ on atomic.Bool }

func (f *faultedReads) fault() error {
	if f.on.Load() {
		return errReadFault
	}
	return nil
}

// fsFaultedStore and mongoFaultedStore are the stamp stores of
// exactStampStores whose reads can be faulted. They embed the stamp store, so
// the publisher and the runner see each capability the store has.
type fsFaultedStore struct {
	*fsStampStore
	faultedReads
}

func (s *fsFaultedStore) LoadRun(ctx context.Context, id string) (*store.Run, error) {
	if err := s.fault(); err != nil {
		return nil, err
	}
	return s.fsStampStore.LoadRun(ctx, id)
}

type mongoFaultedStore struct {
	*mongoStampStore
	faultedReads
}

func (s *mongoFaultedStore) LoadRun(ctx context.Context, id string) (*store.Run, error) {
	if err := s.fault(); err != nil {
		return nil, err
	}
	return s.mongoStampStore.LoadRun(ctx, id)
}

// faultableStore wraps st, a store of exactStampStores, as a store whose
// reads can be faulted, with the exact-births ledger st holds.
func faultableStore(t *testing.T, st stampWritesStore) (store.RunStore, *faultedReads) {
	t.Helper()
	var wrapped store.RunStore
	var reads *faultedReads
	switch s := st.(type) {
	case *fsStampStore:
		w := &fsFaultedStore{fsStampStore: s}
		wrapped, reads = w, &w.faultedReads
	case *mongoStampStore:
		w := &mongoFaultedStore{mongoStampStore: s}
		wrapped, reads = w, &w.faultedReads
	default:
		t.Fatalf("fixture: no faultable wrapper for %T", st)
	}
	storetest.SetExactBirthsLedger(t, wrapped, store.ExactBirthsApplied)
	return wrapped, reads
}

// TestThePoolParkOfACloudBornExactRunIsBoundByItsPickup is the pool admission
// of a run the real publisher births Exact × Incarnation: its delivery,
// stamped for a pool this runner does not serve, is picked up by the real
// pickup (resolveDeliveryPreconditions), refused by the pool admission
// (verifyPoolOrTerm) and parked on the DLQ through the real JetStream path.
// The store cannot be read past the pickup: the park makes its flip under
// the binding the pickup observed, never a second read of the run, so the run
// reads failed_resumable DLQ_PARKED on its birth. Each case runs on the
// filesystem store and on Mongo.
func TestThePoolParkOfACloudBornExactRunIsBoundByItsPickup(t *testing.T) {
	uri := os.Getenv("ITERION_TEST_NATS_URI")
	if uri == "" {
		storetest.MissingInfrastructure(t, "ITERION_TEST_NATS_URI")
	}
	for backend, open := range exactStampStores(t) {
		t.Run(backend, func(t *testing.T) {
			storetest.RequireIncarnation(t)
			t.Setenv("ITERION_SANDBOX_DEFAULT", "none")
			st, reads := faultableStore(t, open(t))
			poolParkOfAnExactRun(t, uri, st, reads)
		})
	}
}

func poolParkOfAnExactRun(t *testing.T, uri string, st store.RunStore, reads *faultedReads) {
	t.Helper()
	ctx := store.WithIdentity(context.Background(), "team-1", "u1")
	msg, born := launchOnTheSharedPool(t, st)
	runID := msg.RunID

	conn, _ := schemaRolloutConn(t, uri)
	payload, err := json.Marshal(&msg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.JetStream().Publish(context.Background(), natsq.SubjectRuns, payload, jetstream.WithMsgID(runID)); err != nil {
		t.Fatalf("publish: %v", err)
	}
	cons, err := conn.NewConsumer(context.Background())
	if err != nil {
		t.Fatalf("consumer: %v", err)
	}
	d, err := cons.Fetch(context.Background(), 5*time.Second)
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	// This pod serves a pool the message is not stamped for.
	r := &Runner{cfg: Config{NATS: conn, Store: st, Logger: iterlog.Nop(), RunnerPool: "pool-elsewhere"}}
	pre := r.resolveDeliveryPreconditions(context.Background(), &msg)
	if !pre.proceed || pre.picked.Header().Protocol != store.IncarnationRunData {
		t.Fatalf("fixture: the pickup did not observe a protocol-1 run: %+v", pre)
	}

	reads.on.Store(true)
	admitted := r.verifyPoolOrTerm(pre, &msg, d, iterlog.Nop())
	reads.on.Store(false)
	if admitted {
		t.Fatal("a pod of another pool admitted the delivery")
	}
	if _, err := cons.Fetch(context.Background(), 300*time.Millisecond); !errors.Is(err, natsq.ErrNoMessage) {
		t.Fatalf("the parked delivery is still queued: %v", err)
	}
	_, after, err := store.ObserveRun(ctx, st, runID)
	if err != nil {
		t.Fatal(err)
	}
	if after.Status != store.RunStatusFailedResumable || after.FailureCode != store.FailureDLQParked || after.BirthID != born.BirthID {
		t.Fatalf("the parked run reads %s (%s, %q) on birth %q, want %s %s on its birth %q: the park's flip never reached it", after.Status, after.FailureCode, after.Error, after.BirthID, store.RunStatusFailedResumable, store.FailureDLQParked, born.BirthID)
	}
}

// launchOnTheSharedPool births a run Exact × Incarnation on st through the
// real publisher, stamped for the shared pool, and returns the queue message
// it published and the run as born.
func launchOnTheSharedPool(t *testing.T, st store.RunStore) (queue.RunMessage, *store.Run) {
	t.Helper()
	ctx := store.WithIdentity(context.Background(), "team-1", "u1")
	var msg queue.RunMessage
	publisher := cloudpublisher.NewForTesting(cloudpublisher.Config{Store: st, Logger: iterlog.Nop()}, func(_ context.Context, m *queue.RunMessage) error {
		if err := m.Validate(); err != nil {
			return err
		}
		body, err := json.Marshal(m)
		if err != nil {
			return err
		}
		return json.Unmarshal(body, &msg)
	})
	const source = "workflow main:\n  entry: done\n"
	wf, _ := transportWorkflow(t, source)
	runID := "cloud-exact-pool-park-" + time.Now().UTC().Format("150405.000000000")
	if _, err := publisher.SubmitLaunch(ctx, runID, runview.LaunchSpec{FilePath: "main.bot", Source: source}, wf, &runview.CompiledSource{Hash: "hash"}); err != nil {
		t.Fatalf("launch: %v", err)
	}
	_, born, err := store.ObserveRun(ctx, st, runID)
	if err != nil {
		t.Fatal(err)
	}
	format, protocol := store.ExactBirths.Binding()
	if store.ValueFormat(born.FormatVersion) != format || born.DataProtocol != protocol || born.Status != store.RunStatusQueued || born.RunnerPool != "" || msg.RunnerPool != "" {
		t.Fatalf("fixture: run born %s, format %d × protocol %d, pool %q (message %q), want queued Exact × Incarnation on the shared pool", born.Status, born.FormatVersion, born.DataProtocol, born.RunnerPool, msg.RunnerPool)
	}
	return msg, born
}

// TestAPoolParkIsHandedItsPickupsBinding is the seam of the pool park
// (parkedRunContext): handed the binding its pickup observed, the park
// carries that binding with no read of the run, so a store that cannot be
// read past the pickup still binds the park's flip to the birth.
func TestAPoolParkIsHandedItsPickupsBinding(t *testing.T) {
	storetest.RequireIncarnation(t)
	t.Setenv("ITERION_SANDBOX_DEFAULT", "none")
	st, reads := faultableStore(t, exactStampStores(t)["filesystem"](t))
	msg, _ := launchOnTheSharedPool(t, st)
	r := &Runner{cfg: Config{Store: st, Logger: iterlog.Nop()}}
	pre := r.resolveDeliveryPreconditions(context.Background(), &msg)
	if !pre.proceed || pre.picked.Header().Protocol != store.IncarnationRunData {
		t.Fatalf("fixture: the pickup did not observe a protocol-1 run: %+v", pre)
	}

	reads.on.Store(true)
	parked := r.parkedRunContext(withPickedRun(context.Background(), pre.picked), queue.Envelope{RunID: msg.RunID, TenantID: msg.TenantID, OwnerID: msg.OwnerID}, iterlog.Nop())
	reads.on.Store(false)
	got, ok := pickedRunFrom(parked)
	if !ok || got.Header() != pre.picked.Header() {
		t.Fatalf("the park carries binding %+v (%t), want the pickup's %+v", got.Header(), ok, pre.picked.Header())
	}
	flipBase, err := detachedRunContext(parked, msg.RunID)
	if err != nil {
		t.Fatalf("the park's flip context: %v", err)
	}
	if bound, ok := store.RunDataBindingFrom(flipBase); !ok || bound.Header() != pre.picked.Header() {
		t.Fatalf("the park's flip is bound to %+v (%t), want the pickup's %+v", bound.Header(), ok, pre.picked.Header())
	}
}
