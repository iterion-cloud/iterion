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
