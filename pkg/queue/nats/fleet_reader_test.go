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
	"github.com/iterion-cloud/iterion/pkg/store"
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

// W8: a record that advertises a capability token keeps it through the
// write, the registry read and the watch's decode of a revision, draining
// included: the exact-births barrier (migrate.CheckExactBirthsFleet) reads
// what presence advertised.
func TestFleetRecordCarriesTheCapabilityTokens(t *testing.T) {
	caps := []string{"mfa-records-v1", store.ExactBirthsToken}
	kv := newMemoryPresenceKV()
	conn := &Conn{presenceKV: kv, presenceKeys: kv.keys, cfg: applyDefaults(Config{})}
	p, err := conn.NewPresence(queue.FleetRoleRunner, "runner", "", caps...)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Register(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := p.MarkDraining(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := kv.stored(t, p.key); !slices.Equal(got.Capabilities, caps) || !got.Draining {
		t.Fatalf("written record = %+v, want draining with %v", got, caps)
	}
	members, err := conn.FleetMembers(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(members) != 1 || !slices.Equal(members[0].Capabilities, caps) || !members[0].Draining {
		t.Fatalf("registry read = %+v, want one draining record with %v", members, caps)
	}

	entry, err := kv.Get(t.Context(), p.key)
	if err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		registry := newMemoryPresenceKV()
		server, err := json.Marshal(queue.FleetMember{Role: queue.FleetRoleServer, Instance: "server", Capabilities: caps})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := registry.Put(t.Context(), "server.a", server); err != nil {
			t.Fatal(err)
		}
		stream := &registryLog{current: &jetstream.RawStreamMsg{Data: entry.Value()}}
		reader := &FleetReader{kv: registry, keys: registry.keys, stream: stream}
		var revisions []queue.FleetMember
		err = reader.WatchFleet(t.Context(), time.Minute, func(members []queue.FleetMember) error {
			for _, m := range members {
				if m.Role == queue.FleetRoleRunner {
					revisions = append(revisions, m)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(revisions) == 0 {
			t.Fatal("the watch decoded no revision of the runner's record")
		}
		for _, m := range revisions {
			if !slices.Equal(m.Capabilities, caps) || !m.Draining {
				t.Fatalf("decoded revision = %+v, want draining with %v", m, caps)
			}
		}
	})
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
