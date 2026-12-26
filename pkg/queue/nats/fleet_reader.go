package nats

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	natsgo "github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/iterion-cloud/iterion/pkg/queue"
)

// FleetReader opens only the existing presence bucket. It creates no
// streams, consumers, KV buckets, presence records or rollout epochs.
type FleetReader struct {
	nc     *natsgo.Conn
	kv     presenceKV
	keys   presenceKeyLister
	stream fleetStream
}

type fleetStream interface {
	Info(context.Context, ...jetstream.StreamInfoOpt) (*jetstream.StreamInfo, error)
	GetMsg(context.Context, uint64, ...jetstream.GetMsgOpt) (*jetstream.RawStreamMsg, error)
}

// OpenFleetReader uses the same bucket selection as Connect. A broker
// disconnect during the clock-skew watch must interrupt the claim.
func OpenFleetReader(ctx context.Context, cfg Config) (*FleetReader, error) {
	if cfg.URL == "" {
		return nil, errors.New("queue/nats: a fleet read needs the queue URL")
	}
	cfg = applyDefaults(cfg)
	ctx, cancel := context.WithTimeout(ctx, fleetReadTimeout)
	defer cancel()
	nc, err := dialBroker(cfg.URL, natsgo.NoReconnect(), natsgo.Name("iterion-fleet-reader"))(ctx)
	if err != nil {
		return nil, errors.New("queue/nats: cannot connect to the fleet registry")
	}
	js, err := jetstream.New(nc)
	if err != nil {
		nc.Close()
		return nil, fmt.Errorf("queue/nats: open JetStream: %w", err)
	}
	bucket := cfg.PresenceKVBucket
	kv, err := js.KeyValue(ctx, bucket)
	if err != nil {
		nc.Close()
		return nil, fmt.Errorf("queue/nats: open existing fleet registry: %w", err)
	}
	stream, err := js.Stream(ctx, kvStreamName(bucket))
	if err != nil {
		nc.Close()
		return nil, fmt.Errorf("queue/nats: open existing fleet stream: %w", err)
	}
	return &FleetReader{nc: nc, kv: kv, keys: streamKeyLister(jsStreamSubjects(js), bucket), stream: stream}, nil
}

// Close releases the read-only connection.
func (r *FleetReader) Close() { r.nc.Close() }

// FleetMembers returns one bounded, complete read of the registry.
func (r *FleetReader) FleetMembers(ctx context.Context) ([]queue.FleetMember, error) {
	ctx, cancel := context.WithTimeout(ctx, fleetReadTimeout)
	defer cancel()
	return readFleet(ctx, r.kv, r.keys)
}

// WatchFleet observes every write, including a process that joined and
// left between reads. KV history is one per key, so a missing revision
// means the observation was incomplete and the watch must start over.
// A full read on each pass accounts for TTL expiry without any write.
func (r *FleetReader) WatchFleet(ctx context.Context, duration time.Duration, check func([]queue.FleetMember) error) error {
	var prev *jetstream.StreamInfo
	var until time.Time
	for {
		// The last watermark itself must be read after the deadline.
		last := prev != nil && !time.Now().Before(until)
		info, err := r.watchPass(ctx, prev, check)
		if err != nil {
			return fmt.Errorf("queue/nats: fleet watch: %w", err)
		}
		if prev == nil {
			until = time.Now().Add(duration)
		}
		prev = info
		left := time.Until(until)
		if last {
			return ctx.Err()
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(min(left, time.Second)):
		}
	}
}

func (r *FleetReader) watchPass(ctx context.Context, prev *jetstream.StreamInfo, check func([]queue.FleetMember) error) (*jetstream.StreamInfo, error) {
	ctx, cancel := context.WithTimeout(ctx, fleetReadTimeout)
	defer cancel()
	info, err := r.stream.Info(ctx)
	if err != nil {
		return nil, err
	}
	members, err := r.FleetMembers(ctx)
	if err != nil {
		return nil, err
	}
	if err := check(members); err != nil || prev == nil {
		return info, err
	}
	if !prev.Created.Equal(info.Created) || prev.State.LastSeq > info.State.LastSeq {
		return nil, errors.New("fleet registry was replaced")
	}
	for seq := prev.State.LastSeq; seq < info.State.LastSeq; seq++ {
		msg, err := r.stream.GetMsg(ctx, seq+1)
		if err != nil {
			return nil, fmt.Errorf("cannot verify registry revision %d: %w", seq+1, err)
		}
		if op := msg.Header.Get("KV-Operation"); op == "DEL" || op == "PURGE" {
			continue
		}
		var m queue.FleetMember
		if err := json.Unmarshal(msg.Data, &m); err != nil {
			return nil, fmt.Errorf("decode registry revision %d: %w", seq+1, err)
		}
		if err := check(append(members, m)); err != nil {
			return nil, err
		}
	}
	return info, nil
}
