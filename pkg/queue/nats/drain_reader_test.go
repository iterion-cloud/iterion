package nats

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	natsgo "github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/queue"
)

// The drain read takes the shared pair it is configured with and every
// pool's pair by name, and nothing else of the account.
func TestDrainReadClassifiesTheRunAndDeadLetterStreams(t *testing.T) {
	for _, tc := range []struct {
		name, pool string
		dlq, ok    bool
	}{
		{name: StreamRuns, ok: true},
		{name: StreamRunsDLQ, dlq: true, ok: true},
		{name: PoolStreamName("gpu"), pool: "gpu", ok: true},
		{name: PoolDLQStreamName("gpu"), pool: "gpu", dlq: true, ok: true},
		{name: PoolStreamName("a-b-1"), pool: "a-b-1", ok: true},
		{name: PoolDLQStreamName("a-b-1"), pool: "a-b-1", dlq: true, ok: true},
		{name: kvStreamName(KVFleetPresence)},
		{name: kvStreamName(KVRunLocks)},
		{name: StreamRunsPoolPrefix},
		{name: "ITERION_EVENTS"},
	} {
		pool, dlq, ok := classifyRunStream(tc.name, StreamRuns, StreamRunsDLQ)
		if pool != tc.pool || dlq != tc.dlq || ok != tc.ok {
			t.Errorf("classifyRunStream(%q) = (%q, %v, %v), want (%q, %v, %v)", tc.name, pool, dlq, ok, tc.pool, tc.dlq, tc.ok)
		}
	}
}

// fakeDrainStreams answers a listing and the lookups by name, recording
// each lookup.
type fakeDrainStreams struct {
	infos   []*jetstream.StreamInfo
	listErr error
	// byName answers Stream; a name it lacks is not found.
	byName    map[string]*jetstream.StreamInfo
	lookupErr error
	lookups   []string
}

type fakeStreamLister struct {
	ch  chan *jetstream.StreamInfo
	err error
}

func (l *fakeStreamLister) Info() <-chan *jetstream.StreamInfo { return l.ch }
func (l *fakeStreamLister) Err() error                         { return l.err }

func (f *fakeDrainStreams) ListStreams(context.Context, ...jetstream.StreamListOpt) jetstream.StreamInfoLister {
	ch := make(chan *jetstream.StreamInfo, len(f.infos))
	for _, info := range f.infos {
		ch <- info
	}
	close(ch)
	return &fakeStreamLister{ch: ch, err: f.listErr}
}

// fakeStream is a stream whose cached info is all a drain read asks of it.
type fakeStream struct {
	jetstream.Stream
	info *jetstream.StreamInfo
}

func (s fakeStream) CachedInfo() *jetstream.StreamInfo { return s.info }

func (f *fakeDrainStreams) Stream(_ context.Context, name string) (jetstream.Stream, error) {
	f.lookups = append(f.lookups, name)
	if f.lookupErr != nil {
		return nil, f.lookupErr
	}
	info, ok := f.byName[name]
	if !ok {
		return nil, jetstream.ErrStreamNotFound
	}
	return fakeStream{info: info}, nil
}

func streamInfo(name string, msgs, last uint64) *jetstream.StreamInfo {
	return &jetstream.StreamInfo{Config: jetstream.StreamConfig{Name: name}, State: jetstream.StreamState{Msgs: msgs, LastSeq: last}}
}

// A drain read reports every run and dead-letter stream the listing holds,
// in name order, and leaves the rest of the account out; a configured shared
// stream the listing did not hold is asked for by name, reported absent
// only when the broker does not hold it, and read when it does.
func TestDrainReadReportsTheListedStreamsAndConfirmsAnAbsentSharedOne(t *testing.T) {
	ctx := context.Background()
	f := &fakeDrainStreams{
		infos: []*jetstream.StreamInfo{
			streamInfo(PoolDLQStreamName("gpu"), 2, 9),
			streamInfo(kvStreamName(KVFleetPresence), 4, 40),
			streamInfo(StreamRuns, 1, 7),
			streamInfo(PoolStreamName("gpu"), 0, 3),
		},
		byName: map[string]*jetstream.StreamInfo{},
	}
	r := &DrainReader{streams: f, run: StreamRuns, dlq: StreamRunsDLQ}
	got, err := r.RunStreams(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want := DrainState{
		Streams: []StreamState{
			{Name: StreamRuns, Msgs: 1, LastSeq: 7},
			{Name: PoolStreamName("gpu"), Pool: "gpu", LastSeq: 3},
			{Name: PoolDLQStreamName("gpu"), Pool: "gpu", DLQ: true, Msgs: 2, LastSeq: 9},
		},
		Absent: []string{StreamRunsDLQ},
	}
	if !slices.Equal(got.Streams, want.Streams) || !slices.Equal(got.Absent, want.Absent) {
		t.Fatalf("drain read = %+v, want %+v", got, want)
	}
	if !slices.Equal(f.lookups, []string{StreamRunsDLQ}) {
		t.Fatalf("lookups = %v, want the unlisted shared dead-letter stream alone", f.lookups)
	}

	// The listing missed a stream the broker holds: the lookup reads it.
	f.lookups = nil
	f.byName[StreamRunsDLQ] = streamInfo(StreamRunsDLQ, 5, 5)
	got, err = r.RunStreams(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Absent) != 0 || !slices.Contains(got.Streams, StreamState{Name: StreamRunsDLQ, DLQ: true, Msgs: 5, LastSeq: 5}) {
		t.Fatalf("drain read over a stream the listing missed = %+v, want it read, nothing absent", got)
	}
}

// A listing or a lookup that fails is an error, never a partial listing
// read as a drained queue.
func TestDrainReadRefusesAFailedListingOrLookup(t *testing.T) {
	ctx := context.Background()
	boom := errors.New("broker said no")
	r := &DrainReader{streams: &fakeDrainStreams{infos: []*jetstream.StreamInfo{streamInfo(StreamRuns, 0, 1)}, listErr: boom}, run: StreamRuns, dlq: StreamRunsDLQ}
	if got, err := r.RunStreams(ctx); !errors.Is(err, boom) || got.Streams != nil {
		t.Fatalf("drain read over a failed listing = %+v, %v; want the listing's error and no state", got, err)
	}
	r = &DrainReader{streams: &fakeDrainStreams{lookupErr: boom}, run: StreamRuns, dlq: StreamRunsDLQ}
	if got, err := r.RunStreams(ctx); !errors.Is(err, boom) || got.Absent != nil {
		t.Fatalf("drain read over a failed lookup = %+v, %v; want the lookup's error and no state", got, err)
	}
}

// drainNonce is a stream-name-safe suffix unique to one test run.
func drainNonce(t *testing.T) string {
	t.Helper()
	b := make([]byte, 4)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b)
}

// ownStreams lists the names of the broker's streams that hold one of the
// given marks: the streams a witness created, whatever else shares the
// broker.
func ownStreams(t *testing.T, ctx context.Context, js jetstream.JetStream, marks ...string) []string {
	t.Helper()
	l := js.StreamNames(ctx)
	var out []string
	for name := range l.Name() {
		for _, m := range marks {
			if strings.Contains(name, m) {
				out = append(out, name)
				break
			}
		}
	}
	if err := l.Err(); err != nil {
		t.Fatalf("list the broker's streams: %v", err)
	}
	slices.Sort(out)
	return out
}

// Witness on a real broker: a published message on a run stream, a message
// held back by a delayed negative acknowledgement on a pool's run stream,
// and a message parked on each dead-letter stream (the shared one and a
// pool's) all read non-empty, with their last sequence; the streams of the
// broker are the same before and after the read; and a configured shared
// stream the broker does not hold is reported absent and is still not there
// after the read.
func TestDrainReadOnARealBrokerReadsEveryRunAndDeadLetterStreamAndCreatesNone(t *testing.T) {
	uri := os.Getenv("ITERION_TEST_NATS_URI")
	if uri == "" {
		t.Skip("ITERION_TEST_NATS_URI unset — skipping the drain read witness (CI: nats-conformance job)")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	nonce := drainNonce(t)
	mark := "DRAINT_" + strings.ToUpper(nonce)
	run, dlq := mark+"_RUNS", mark+"_RUNS_DLQ"
	runSubject, dlqSubject := "iterion.test.drain."+nonce, "iterion.test.drain."+nonce+".dlq"
	pool := "drain-" + nonce
	if !queue.ValidPoolName(pool) {
		t.Fatalf("test pool name %q must pass ValidPoolName", pool)
	}

	nc, err := natsgo.Connect(uri)
	if err != nil {
		t.Fatalf("nats connect: %v", err)
	}
	js, err := jetstream.New(nc)
	if err != nil {
		nc.Close()
		t.Fatalf("jetstream: %v", err)
	}
	// The deletes run on the open connection, the close last: a delete over a
	// closed connection never reaches the broker, which keeps the stream.
	created := []string{run, dlq, PoolStreamName(pool), PoolDLQStreamName(pool)}
	t.Cleanup(func() {
		cctx, ccancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer ccancel()
		for _, name := range created {
			if err := js.DeleteStream(cctx, name); err != nil && !errors.Is(err, jetstream.ErrStreamNotFound) {
				t.Logf("cleanup: delete stream %s: %v", name, err)
			}
		}
		nc.Close()
	})

	if _, err := js.CreateStream(ctx, jetstream.StreamConfig{Name: run, Subjects: []string{runSubject}, Retention: jetstream.WorkQueuePolicy, Storage: jetstream.MemoryStorage}); err != nil {
		t.Fatalf("create the run stream: %v", err)
	}
	if _, err := js.CreateStream(ctx, jetstream.StreamConfig{Name: dlq, Subjects: []string{dlqSubject}, Retention: jetstream.LimitsPolicy, Storage: jetstream.MemoryStorage}); err != nil {
		t.Fatalf("create the dead-letter stream: %v", err)
	}
	if err := ensurePoolSchema(ctx, js, Config{MaxAge: time.Hour, DLQMaxAge: time.Hour, StreamReplicas: 1, Logger: iterlog.Nop()}, pool); err != nil {
		t.Fatalf("pool schema: %v", err)
	}
	for _, subject := range []string{runSubject, dlqSubject, PoolSubject(pool), PoolDLQSubject(pool)} {
		if _, err := js.Publish(ctx, subject, []byte(`{"run_id":"r1"}`)); err != nil {
			t.Fatalf("publish on %s: %v", subject, err)
		}
	}
	// The pool's message is delivered and held back for an hour: a work
	// queue keeps it until a runner acknowledges it.
	cons, err := js.CreateOrUpdateConsumer(ctx, PoolStreamName(pool), jetstream.ConsumerConfig{Durable: "drain-" + nonce, AckPolicy: jetstream.AckExplicitPolicy, FilterSubject: PoolSubject(pool)})
	if err != nil {
		t.Fatalf("pool consumer: %v", err)
	}
	batch, err := cons.Fetch(1, jetstream.FetchMaxWait(10*time.Second))
	if err != nil {
		t.Fatalf("fetch the pool's message: %v", err)
	}
	fetched := 0
	for msg := range batch.Messages() {
		fetched++
		if err := msg.NakWithDelay(time.Hour); err != nil {
			t.Fatalf("nak with a delay: %v", err)
		}
	}
	if err := batch.Error(); err != nil || fetched != 1 {
		t.Fatalf("fetched %d message(s) of the pool (%v), want 1", fetched, err)
	}

	before := ownStreams(t, ctx, js, mark, pool)
	if len(before) != len(created) {
		t.Fatalf("the witness's streams before the read = %v, want %v", before, created)
	}
	r, err := OpenDrainReader(ctx, Config{URL: uri, StreamName: run, DLQStream: dlq})
	if err != nil {
		t.Fatalf("open the drain reader: %v", err)
	}
	got, err := r.RunStreams(ctx)
	r.Close()
	if err != nil {
		t.Fatalf("drain read: %v", err)
	}
	for _, want := range []StreamState{
		{Name: run, Msgs: 1, LastSeq: 1},
		{Name: dlq, DLQ: true, Msgs: 1, LastSeq: 1},
		{Name: PoolStreamName(pool), Pool: pool, Msgs: 1, LastSeq: 1},
		{Name: PoolDLQStreamName(pool), Pool: pool, DLQ: true, Msgs: 1, LastSeq: 1},
	} {
		if !slices.Contains(got.Streams, want) {
			t.Errorf("drain read lacks %+v: %+v", want, got.Streams)
		}
	}
	if len(got.Absent) != 0 {
		t.Errorf("drain read reports %v absent, want none", got.Absent)
	}
	if after := ownStreams(t, ctx, js, mark, pool); !slices.Equal(after, before) {
		t.Fatalf("the witness's streams after the read = %v, want %v as before", after, before)
	}

	// A configured shared pair the broker does not hold.
	gone, goneDLQ := mark+"_GONE", mark+"_GONE_DLQ"
	created = append(created, gone, goneDLQ)
	r, err = OpenDrainReader(ctx, Config{URL: uri, StreamName: gone, DLQStream: goneDLQ})
	if err != nil {
		t.Fatalf("open the drain reader: %v", err)
	}
	got, err = r.RunStreams(ctx)
	r.Close()
	if err != nil {
		t.Fatalf("drain read: %v", err)
	}
	for _, name := range []string{gone, goneDLQ} {
		if _, err := js.Stream(ctx, name); !errors.Is(err, jetstream.ErrStreamNotFound) {
			t.Fatalf("stream %s after the read: %v, want not found", name, err)
		}
	}
	if !slices.Equal(got.Absent, []string{gone, goneDLQ}) {
		t.Fatalf("drain read reports %v absent, want %v", got.Absent, []string{gone, goneDLQ})
	}
	if after := ownStreams(t, ctx, js, mark, pool); !slices.Equal(after, before) {
		t.Fatalf("the witness's streams after the read of an absent pair = %v, want %v as before", after, before)
	}
}
