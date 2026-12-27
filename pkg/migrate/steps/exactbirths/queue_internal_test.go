package exactbirths

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/migrate"
)

// stubQueue answers one fixed read of the queue's streams.
type stubQueue struct {
	streams []migrate.QueueStream
	absent  []string
	err     error
}

func (q stubQueue) QueueStreams(context.Context) ([]migrate.QueueStream, []string, error) {
	return q.streams, q.absent, q.err
}

func queueFingerprint(t *testing.T, q migrate.QueueReader) string {
	t.Helper()
	fp := migrate.NewFingerprint(StepID)
	if _, _, err := queueStreams(context.Background(), q, fp); err != nil {
		t.Fatal(err)
	}
	return fp.Sum()
}

// An unread queue is never an empty one: no reader bound, or a read that
// fails, refuses the census.
func TestTheQueueReadRefusesNoReaderAndAnUnreadableQueue(t *testing.T) {
	ctx := context.Background()
	fp := migrate.NewFingerprint(StepID)
	if _, _, err := queueStreams(ctx, nil, fp); err == nil || !strings.Contains(err.Error(), "no queue reader") {
		t.Fatalf("no reader: %v, want it refused", err)
	}
	boom := errors.New("broker unreachable")
	if _, _, err := queueStreams(ctx, stubQueue{err: boom}, fp); !errors.Is(err, boom) {
		t.Fatalf("an unreadable queue: %v, want its error", err)
	}
}

// Every stream holding a message is named, run and dead-letter alike; an
// empty one is not; the absent shared streams are said in a note.
func TestTheQueueReadNamesEveryStreamHoldingAMessage(t *testing.T) {
	got, notes, err := queueStreams(context.Background(), stubQueue{
		streams: []migrate.QueueStream{
			{Name: "ITERION_RUNS_POOL_gpu_DLQ", DeadLetter: true, Messages: 2, LastSeq: 9},
			{Name: "ITERION_RUNS", Messages: 1, LastSeq: 4},
			{Name: "ITERION_RUNS_POOL_gpu", LastSeq: 3},
		},
		absent: []string{"ITERION_RUNS_DLQ"},
	}, migrate.NewFingerprint(StepID))
	if err != nil {
		t.Fatal(err)
	}
	want := []Offender{
		{Kind: OffenderStream, Name: "ITERION_RUNS", Detail: "run stream, 1 message(s)"},
		{Kind: OffenderStream, Name: "ITERION_RUNS_POOL_gpu_DLQ", Detail: "dead-letter stream, 2 message(s)"},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("offenders = %+v, want %+v", got, want)
	}
	if len(notes) != 1 || !strings.Contains(notes[0], "ITERION_RUNS_DLQ") {
		t.Fatalf("notes = %v, want the absent stream named", notes)
	}
}

// The fingerprint folds each stream's last sequence, kind and the absent
// streams, whatever order the reader lists them in.
func TestTheQueueFingerprintFollowsEachStreamsLastSequenceInEitherOrder(t *testing.T) {
	a := migrate.QueueStream{Name: "ITERION_RUNS", LastSeq: 4}
	d := migrate.QueueStream{Name: "ITERION_RUNS_DLQ", DeadLetter: true, LastSeq: 2}
	base := queueFingerprint(t, stubQueue{streams: []migrate.QueueStream{a, d}})
	if got := queueFingerprint(t, stubQueue{streams: []migrate.QueueStream{d, a}}); got != base {
		t.Fatal("the fingerprint depends on the order the reader lists the streams in")
	}
	moved := a
	moved.LastSeq++
	for name, q := range map[string]stubQueue{
		"a last sequence moved":   {streams: []migrate.QueueStream{moved, d}},
		"a stream absent":         {streams: []migrate.QueueStream{a}, absent: []string{d.Name}},
		"a stream added":          {streams: []migrate.QueueStream{a, d, {Name: "ITERION_RUNS_POOL_gpu"}}},
		"a stream's kind flipped": {streams: []migrate.QueueStream{a, {Name: d.Name, LastSeq: d.LastSeq}}},
	} {
		if got := queueFingerprint(t, q); got == base {
			t.Errorf("%s: the fingerprint did not move", name)
		}
	}
}
