package nats

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/iterion-cloud/iterion/pkg/queue"
)

func TestFleetRecordPublishesItsOwnCapabilities(t *testing.T) {
	kv := newMemoryPresenceKV()
	conn := &Conn{presenceKV: kv, cfg: applyDefaults(Config{})}
	caps := []string{"mfa-records-v1", "next"}
	p, err := conn.NewPresence(queue.FleetRoleRunner, "runner", "", caps...)
	if err != nil {
		t.Fatal(err)
	}
	caps[0] = "changed"
	m := p.Member()
	if !slices.Equal(m.Capabilities, []string{"mfa-records-v1", "next"}) {
		t.Fatal("presence did not copy the compiled set")
	}
	m.Capabilities[1] = "changed"
	if err := p.Register(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := kv.stored(t, p.key).Capabilities; !slices.Equal(got, []string{"mfa-records-v1", "next"}) {
		t.Fatalf("published capabilities %v, want the original set", got)
	}
}

type registryLog struct {
	passes  int
	current *jetstream.RawStreamMsg
}

func (l *registryLog) Info(context.Context, ...jetstream.StreamInfoOpt) (*jetstream.StreamInfo, error) {
	l.passes++
	var info jetstream.StreamInfo
	if l.passes > 1 {
		info.State.LastSeq = 1
	}
	return &info, nil
}
func (l *registryLog) GetMsg(_ context.Context, seq uint64, _ ...jetstream.GetMsgOpt) (*jetstream.RawStreamMsg, error) {
	if l.current == nil || seq != 1 {
		return nil, jetstream.ErrMsgNotFound
	}
	return l.current, nil
}

func TestFleetWatchAccountsForEveryRevision(t *testing.T) {
	old := errors.New("old runner present")
	for _, tc := range []struct {
		name   string
		record *jetstream.RawStreamMsg
		want   error
	}{
		{"complete", &jetstream.RawStreamMsg{Data: []byte(`{"role":"runner","capabilities":["c"]}`)}, nil},
		{"brief registration", &jetstream.RawStreamMsg{Data: []byte(`{"role":"runner"}`)}, old},
		{"lost revision", nil, jetstream.ErrMsgNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				kv := newMemoryPresenceKV()
				data, err := json.Marshal(queue.FleetMember{Role: queue.FleetRoleServer, Capabilities: []string{"c"}})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := kv.Put(t.Context(), "server.a", data); err != nil {
					t.Fatal(err)
				}
				stream := &registryLog{current: tc.record}
				reader := &FleetReader{kv: kv, keys: kv.keys, stream: stream}
				start := time.Now()
				err = reader.WatchFleet(t.Context(), 10*time.Minute, func(members []queue.FleetMember) error {
					for _, m := range members {
						if !slices.Contains(m.Capabilities, "c") {
							return old
						}
					}
					return nil
				})
				if !errors.Is(err, tc.want) {
					t.Fatalf("watch = %v, want %v", err, tc.want)
				}
				if err == nil && (time.Since(start) != 10*time.Minute || stream.passes < 2) {
					t.Fatalf("watch ran %s in %d passes", time.Since(start), stream.passes)
				}
			})
		})
	}
}
