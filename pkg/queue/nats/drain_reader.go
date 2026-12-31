package nats

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	natsgo "github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

// drainReadTimeout bounds one whole drain read: the dial, then the listing
// of every stream with its state.
const drainReadTimeout = 30 * time.Second

// DrainReader reads the depth of the queue's run and dead-letter streams for
// a census of the drain (the exact-births step, ADR-181 D6): the shared run
// stream and its dead-letter stream (Config.StreamName and Config.DLQStream,
// defaults applied) and every pool's pair (StreamRunsPoolPrefix). It lists
// the streams the broker holds and reads the state of each one it finds, in
// one listing, then asks the broker for each configured shared stream the
// listing did not hold: it creates no stream, consumer or KV bucket, joins
// no presence, claims no epoch and binds no consumer.
type DrainReader struct {
	nc      *natsgo.Conn
	streams drainStreams
	run     string
	dlq     string
}

// drainStreams is the JetStream surface a drain read uses: the stream
// listing, and the lookup of one stream by name, a read that answers
// jetstream.ErrStreamNotFound for a stream the broker does not hold.
type drainStreams interface {
	ListStreams(context.Context, ...jetstream.StreamListOpt) jetstream.StreamInfoLister
	Stream(context.Context, string) (jetstream.Stream, error)
}

// StreamState is one run or dead-letter stream as a drain read found it.
type StreamState struct {
	Name string
	// Pool is the pool whose pair the stream is; empty for the shared pair.
	Pool string
	// DLQ marks a dead-letter stream.
	DLQ bool
	// Msgs is the number of messages the stream holds. A run stream is a
	// work queue: a message stays until a runner acknowledges it, so Msgs
	// counts every message pending, delivered and not acknowledged, or held
	// back by a delayed negative acknowledgement. A dead-letter stream keeps
	// every message parked on it until its MaxAge.
	Msgs uint64
	// LastSeq is the sequence of the last message the stream took.
	LastSeq uint64
}

// DrainState is one drain read.
type DrainState struct {
	// Streams are the run and dead-letter streams the broker holds, in name
	// order.
	Streams []StreamState
	// Absent names the configured shared streams the broker does not hold,
	// in the order run stream, dead-letter stream.
	Absent []string
}

// OpenDrainReader dials the queue with no reconnect. It reads the stream
// names Connect would use (applyDefaults) and creates nothing.
func OpenDrainReader(ctx context.Context, cfg Config) (*DrainReader, error) {
	if cfg.URL == "" {
		return nil, errors.New("queue/nats: a drain read needs the queue URL")
	}
	cfg = applyDefaults(cfg)
	ctx, cancel := context.WithTimeout(ctx, drainReadTimeout)
	defer cancel()
	nc, err := dialBroker(cfg.URL, natsgo.NoReconnect(), natsgo.Name("iterion-drain-reader"))(ctx)
	if err != nil {
		return nil, errors.New("queue/nats: cannot connect to the queue for a drain read")
	}
	js, err := jetstream.New(nc)
	if err != nil {
		nc.Close()
		return nil, fmt.Errorf("queue/nats: open JetStream: %w", err)
	}
	return &DrainReader{nc: nc, streams: js, run: cfg.StreamName, dlq: cfg.DLQStream}, nil
}

// Close releases the read-only connection.
func (r *DrainReader) Close() { r.nc.Close() }

// RunStreams lists the broker's streams once and returns the state of every
// run and dead-letter stream among them, and the configured shared streams
// the broker does not hold. A listing or a lookup that fails, the broker's
// error or the bound running out, is an error: a census never reads a
// partial listing as a drained queue.
func (r *DrainReader) RunStreams(ctx context.Context) (DrainState, error) {
	ctx, cancel := context.WithTimeout(ctx, drainReadTimeout)
	defer cancel()
	lister := r.streams.ListStreams(ctx)
	seen := map[string]bool{}
	var out DrainState
	add := func(info *jetstream.StreamInfo) {
		name := info.Config.Name
		pool, dlq, ok := classifyRunStream(name, r.run, r.dlq)
		if !ok || seen[name] {
			return
		}
		seen[name] = true
		out.Streams = append(out.Streams, StreamState{Name: name, Pool: pool, DLQ: dlq, Msgs: info.State.Msgs, LastSeq: info.State.LastSeq})
	}
	for info := range lister.Info() {
		if info != nil {
			add(info)
		}
	}
	if err := lister.Err(); err != nil {
		return DrainState{}, fmt.Errorf("queue/nats: list the streams for a drain read: %w", err)
	}
	// The listing pages by offset: a configured stream it did not hold is
	// asked for by name before it is reported absent.
	for _, name := range []string{r.run, r.dlq} {
		if seen[name] {
			continue
		}
		s, err := r.streams.Stream(ctx, name)
		switch {
		case errors.Is(err, jetstream.ErrStreamNotFound):
			out.Absent = append(out.Absent, name)
		case err != nil:
			return DrainState{}, fmt.Errorf("queue/nats: read stream %s for a drain read: %w", name, err)
		default:
			add(s.CachedInfo())
		}
	}
	slices.SortFunc(out.Streams, func(a, b StreamState) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}

// classifyRunStream reports whether the stream name is one a drain read
// reads, and which: the shared run stream run, the shared dead-letter stream
// dlq, or a pool's run (PoolStreamName) or dead-letter (PoolDLQStreamName)
// stream. Every other stream of the account (the KV buckets, the event bus)
// is not.
func classifyRunStream(name, run, dlq string) (pool string, isDLQ, ok bool) {
	switch name {
	case run:
		return "", false, true
	case dlq:
		return "", true, true
	}
	rest, found := strings.CutPrefix(name, StreamRunsPoolPrefix)
	if !found || rest == "" {
		return "", false, false
	}
	if p, dead := strings.CutSuffix(rest, "_DLQ"); dead && p != "" {
		return p, true, true
	}
	return rest, false, true
}
