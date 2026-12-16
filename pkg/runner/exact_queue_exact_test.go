//go:build iterion_exact

package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/queue"
	natsq "github.com/iterion-cloud/iterion/pkg/queue/nats"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/storetest"
)

// exactQueueNATSURI is the lane's JetStream broker: under the tag a missing
// one fails the test (storetest.MissingInfrastructure).
func exactQueueNATSURI(t *testing.T) string {
	t.Helper()
	uri := os.Getenv("ITERION_TEST_NATS_URI")
	if uri == "" {
		storetest.MissingInfrastructure(t, "ITERION_TEST_NATS_URI")
	}
	return uri
}

// publishWire publishes msg on the runs subject as its version's wire bytes
// (queue.EncodeRunMessage), under msgID.
func publishWire(t *testing.T, conn *natsq.Conn, msg *queue.RunMessage, msgID string) {
	t.Helper()
	payload, err := queue.EncodeRunMessage(t.Context(), msg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.JetStream().Publish(t.Context(), natsq.SubjectRuns, payload, jetstream.WithMsgID(msgID)); err != nil {
		t.Fatalf("publish: %v", err)
	}
}

// TestATaggedRunnerDecodesAnExactDeliveryExactly drives both wire versions
// through a real JetStream delivery and decodeOrTerm. A
// queue.ExactSchemaVersion message reads exactly: its launch vars and resume
// answers keep the lexemes they were written with, and it names its run's
// birth. A v35 message reads as it always did: encoding/json's float64,
// 2^53+1 rounded, and no header.
func TestATaggedRunnerDecodesAnExactDeliveryExactly(t *testing.T) {
	conn, _ := schemaRolloutConn(t, exactQueueNATSURI(t))
	cons, err := conn.NewConsumer(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	r := &Runner{cfg: Config{NATS: conn, Logger: iterlog.Nop()}}
	vars := func() map[string]any {
		return map[string]any{"big": json.Number("9007199254740993"), "lexeme": json.Number("1.10")}
	}
	header := &queue.RunDataHeader{Format: store.ExactValueFormat, Protocol: store.IncarnationRunData, BirthID: "birth-a"}
	for _, tc := range []struct {
		name       string
		msg        *queue.RunMessage
		wantVars   map[string]any
		wantHeader *queue.RunDataHeader
	}{
		{"exact", &queue.RunMessage{V: queue.ExactSchemaVersion, RunData: header, Vars: vars(),
			Resume: &queue.ResumeSpec{Answers: map[string]any{"wide": json.Number("1e400")}}}, vars(), header},
		{"legacy", &queue.RunMessage{V: queue.SchemaVersion, Vars: vars()},
			map[string]any{"big": float64(9007199254740992), "lexeme": 1.1}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.msg.RunID = fmt.Sprintf("run-exact-decode-%s-%d", tc.name, time.Now().UnixNano())
			tc.msg.WorkflowName, tc.msg.IRCompiled, tc.msg.TenantID = "wf", json.RawMessage(`{}`), "team-1"
			publishWire(t, conn, tc.msg, tc.msg.RunID)
			d := fetchOrNil(t, cons, 5*time.Second)
			if d == nil {
				t.Fatal("no delivery")
			}
			defer func() { _ = d.Ack() }()
			got, ok := r.decodeOrTerm(d)
			if !ok {
				t.Fatalf("a tagged runner refuses a v%d delivery", tc.msg.V)
			}
			if !reflect.DeepEqual(got.Vars, tc.wantVars) || !reflect.DeepEqual(got.RunData, tc.wantHeader) {
				t.Fatalf("v%d decodes vars %#v and header %+v, want %#v and %+v", tc.msg.V, got.Vars, got.RunData, tc.wantVars, tc.wantHeader)
			}
			if tc.msg.Resume != nil && !reflect.DeepEqual(got.Resume.Answers, tc.msg.Resume.Answers) {
				t.Fatalf("v%d decodes resume answers %#v, want %#v", tc.msg.V, got.Resume.Answers, tc.msg.Resume.Answers)
			}
		})
	}
}

// TestAnExactRedeliveryKeepsItsBirthAndRefusesASuccessor is the queue half of
// ADR-181 D8: the queue.ExactSchemaVersion message of a resumed Exact run
// names the run's birth, and every delivery of it, its JetStream redelivery
// included, is bound to that birth before its pickup observes the run
// (deliveryRunContext over what decodeOrTerm decoded). Redelivered, it keeps
// the birth; the ID born again between the two deliveries is refused at the
// redelivery's pickup: dropped as incarnation_changed, acknowledged, never
// re-offered nor served as the run the message names. A v35 message names no
// birth: its redelivery observes the ID afresh and picks the successor up,
// the gap the header closes.
func TestAnExactRedeliveryKeepsItsBirthAndRefusesASuccessor(t *testing.T) {
	uri := exactQueueNATSURI(t)
	for _, tc := range []struct {
		name   string
		v      int
		reborn bool
	}{
		{"an exact message redelivered keeps its birth", queue.ExactSchemaVersion, false},
		{"an exact message refuses a successor born between two deliveries", queue.ExactSchemaVersion, true},
		{"a v35 message picks the successor up", queue.SchemaVersion, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn, _ := schemaRolloutConn(t, uri)
			cons, err := conn.NewConsumer(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			id := fmt.Sprintf("run-exact-redelivery-%d", time.Now().UnixNano())
			st := pickupRun(t, id, store.RunStatusQueued, store.IncarnationRunData)
			h, err := store.ObserveRunDataHeader(store.WithIdentity(t.Context(), "team-1", "u1"), st, id)
			if err != nil {
				t.Fatal(err)
			}
			birth := h.BirthID
			msg := &queue.RunMessage{V: tc.v, RunID: id, WorkflowName: "wf", IRCompiled: json.RawMessage(`{}`), TenantID: "team-1", OwnerID: "u1",
				PublishedAtRFC: time.Now().UTC().Add(time.Second).Format(time.RFC3339Nano),
				Resume:         &queue.ResumeSpec{Answers: map[string]any{"n": json.Number("9007199254740993")}}}
			if tc.v >= queue.ExactSchemaVersion {
				msg.RunData = &queue.RunDataHeader{Format: h.Format, Protocol: h.Protocol, BirthID: birth}
			}
			publishWire(t, conn, msg, natsq.MessageID(msg))
			r := &Runner{cfg: Config{NATS: conn, Store: st, Logger: iterlog.Nop()}}
			deliver := func(d *natsq.Delivery) (*queue.RunMessage, preconditionOutcome) {
				t.Helper()
				got, ok := r.decodeOrTerm(d)
				if !ok {
					t.Fatalf("delivery %d of the v%d message did not decode", d.NumDelivered(), tc.v)
				}
				ctx, err := deliveryRunContext(context.Background(), got)
				if err != nil {
					t.Fatal(err)
				}
				return got, r.resolveDeliveryPreconditions(ctx, got)
			}

			d1 := fetchOrNil(t, cons, 5*time.Second)
			if d1 == nil {
				t.Fatal("no delivery")
			}
			if _, pre := deliver(d1); !pre.proceed || pre.picked.Header().BirthID != birth {
				t.Fatalf("delivery 1 = %+v bound to birth %q, want it to proceed on birth %q", pre, pre.picked.Header().BirthID, birth)
			}
			if err := d1.Nak(); err != nil {
				t.Fatal(err)
			}
			successor := ""
			if tc.reborn {
				successor = bornAgain(t, st, id)
			}
			d2 := fetchOrNil(t, cons, 5*time.Second)
			if d2 == nil || d2.NumDelivered() != 2 {
				t.Fatalf("redelivery = %v, want delivery 2 of the same message", d2)
			}
			got, pre := deliver(d2)
			switch {
			case !tc.reborn:
				if !pre.proceed || pre.picked.Header().BirthID != birth {
					t.Fatalf("the redelivery = %+v bound to birth %q, want it to proceed on birth %q", pre, pre.picked.Header().BirthID, birth)
				}
				_ = d2.Ack()
			case tc.v >= queue.ExactSchemaVersion:
				if pre.proceed || pre.action != actionAck || pre.finalStatus != incarnationChangedStatus {
					t.Fatalf("the redelivery after a rebirth = %+v, want it dropped as %s", pre, incarnationChangedStatus)
				}
				r.dispatchPickup(got, d2, pre, iterlog.Nop())
				if again := fetchOrNil(t, cons, 2*time.Second); again != nil {
					t.Fatalf("the redelivery was re-offered (delivery %d): a successor drops it", again.NumDelivered())
				}
				h, err := store.ObserveRunDataHeader(store.WithIdentity(t.Context(), "team-1", "u1"), st, id)
				if err != nil || h.BirthID != successor {
					t.Fatalf("the ID holds birth %q (%v), want the successor %q untouched", h.BirthID, err, successor)
				}
			default:
				if !pre.proceed || pre.picked.Header().BirthID != successor {
					t.Fatalf("a v%d redelivery after a rebirth = %+v bound to birth %q, want it to observe the successor %q afresh", tc.v, pre, pre.picked.Header().BirthID, successor)
				}
				_ = d2.Ack()
			}
		})
	}
}

// TestAnExactMessagesEveryDeliveryIsBoundToItsBirth is the redelivery
// witness without a broker: each delivery decodes the same wire bytes
// (queue.DecodeRunMessage, what natsq.Delivery.Decode reads) and is bound to
// the birth they name (deliveryRunContext) before its pickup. The second
// delivery keeps the first's birth; when the ID is born again between the
// two, the second is dropped as incarnation_changed, acknowledged once, and
// the successor is left as it was born.
func TestAnExactMessagesEveryDeliveryIsBoundToItsBirth(t *testing.T) {
	for _, reborn := range []bool{false, true} {
		t.Run(fmt.Sprintf("reborn=%t", reborn), func(t *testing.T) {
			id := fmt.Sprintf("run-exact-binding-%t", reborn)
			st := pickupRun(t, id, store.RunStatusQueued, store.IncarnationRunData)
			h, err := store.ObserveRunDataHeader(store.WithIdentity(t.Context(), "team-1", "u1"), st, id)
			if err != nil {
				t.Fatal(err)
			}
			wire, err := queue.EncodeRunMessage(t.Context(), &queue.RunMessage{
				V: queue.ExactSchemaVersion, RunID: id, WorkflowName: "wf", IRCompiled: json.RawMessage(`{}`), TenantID: "team-1", OwnerID: "u1",
				PublishedAtRFC: time.Now().UTC().Add(time.Second).Format(time.RFC3339Nano),
				RunData:        &queue.RunDataHeader{Format: h.Format, Protocol: h.Protocol, BirthID: h.BirthID},
				Resume:         &queue.ResumeSpec{Answers: map[string]any{"n": json.Number("9007199254740993")}},
			})
			if err != nil {
				t.Fatal(err)
			}
			r := &Runner{cfg: Config{Store: st, Logger: iterlog.Nop()}, maxDeliverOverride: 8}
			deliver := func(n int) (*queue.RunMessage, preconditionOutcome) {
				t.Helper()
				msg, err := queue.DecodeRunMessage(t.Context(), wire)
				if err != nil {
					t.Fatalf("delivery %d: %v", n, err)
				}
				ctx, err := deliveryRunContext(context.Background(), msg)
				if err != nil {
					t.Fatal(err)
				}
				return msg, r.lastDeliveryDisposition(r.resolveDeliveryPreconditions(ctx, msg), n)
			}
			if _, pre := deliver(1); !pre.proceed || pre.picked.Header().BirthID != h.BirthID {
				t.Fatalf("delivery 1 = %+v bound to birth %q, want it to proceed on birth %q", pre, pre.picked.Header().BirthID, h.BirthID)
			}
			if !reborn {
				if _, pre := deliver(2); !pre.proceed || pre.picked.Header().BirthID != h.BirthID {
					t.Fatalf("the redelivery = %+v bound to birth %q, want it to keep birth %q", pre, pre.picked.Header().BirthID, h.BirthID)
				}
				return
			}
			successor := bornAgain(t, st, id)
			before := readRunJSON(t, st, id)
			msg, pre := deliver(2)
			if pre.proceed || pre.action != actionAck || pre.finalStatus != incarnationChangedStatus {
				t.Fatalf("the redelivery after a rebirth = %+v, want it dropped as %s, never served on successor %s", pre, incarnationChangedStatus, successor)
			}
			d := &fakeDelivery{delivered: 2}
			r.dispatchPickup(msg, d, pre, iterlog.Nop())
			if d.acks != 1 || d.naks != 0 || d.terms != 0 || len(d.nakDelays) != 0 {
				t.Fatalf("the dropped redelivery: acks=%d naks=%d terms=%d delayed=%v, want one Ack", d.acks, d.naks, d.terms, d.nakDelays)
			}
			if after := readRunJSON(t, st, id); string(after) != string(before) {
				t.Fatalf("the dropped redelivery wrote the successor:\nborn  %s\nafter %s", before, after)
			}
		})
	}
}
