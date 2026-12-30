package credentialtx

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"go.mongodb.org/mongo-driver/v2/mongo"
)

type counter struct {
	m *Memory
	n int
}

func (c *counter) add(ctx context.Context, n int) int {
	v, release := View(ctx, c.m, c, func() *counter { return &counter{m: c.m, n: c.n} }, func(tmp *counter) { c.n = tmp.n })
	defer release()
	v.n += n
	return v.n
}

func TestReportAfterAtomicPublish(t *testing.T) {
	m := NewMemory()
	c := &counter{m: m}
	var reports int
	err := Retry(t.Context(), DefaultTimeout, func(ctx context.Context) error {
		return m.Run(ctx, func(tx context.Context) error {
			c.add(tx, 1)
			AfterCommit(tx, func() {
				reports++
				if InTransaction(ctx) || c.add(ctx, 0) != 1 {
					t.Error("observer ran before publication")
				}
			})
			if reports != 0 {
				t.Fatal("report ran inside transaction")
			}
			return nil
		})
	})
	if err != nil || reports != 1 {
		t.Fatal("committed attempt not reported")
	}
	err = m.Run(t.Context(), func(tx context.Context) error {
		AfterCommit(tx, func() { reports++ })
		return ErrConflict
	})
	if err != ErrConflict || reports != 1 {
		t.Fatal("aborted attempt reported")
	}
}

func TestAtomicPublish(t *testing.T) {
	m := NewMemory()
	left, right := &counter{m: m}, &counter{m: m}
	for _, cancel := range []bool{false, true} {
		ctx, stop := context.WithCancel(t.Context())
		err := m.Run(ctx, func(ctx context.Context) error {
			if !InTransaction(ctx) || !errors.Is(m.Run(ctx, nil), ErrNested) {
				t.Fatal("missing transaction boundary")
			}
			left.add(ctx, 1)
			right.add(ctx, 2)
			if left.add(ctx, 1) != 2 {
				t.Fatal("lost preceding write")
			}
			if cancel {
				stop()
				return nil
			}
			return ErrConflict
		})
		stop()
		if err == nil || left.n != 0 || right.n != 0 {
			t.Fatal("partial transaction visible")
		}
	}
	var workers sync.WaitGroup
	for range 2 {
		workers.Go(func() {
			for range 100 {
				if err := m.Run(t.Context(), func(ctx context.Context) error {
					if left.add(ctx, 1) != right.add(ctx, 1) {
						return errors.New("partially published write")
					}
					return nil
				}); err != nil {
					t.Error(err)
				}
			}
		})
	}
	workers.Wait()
	if left.n != 200 || right.n != 200 {
		t.Fatal("lost successful writes")
	}
}

func TestCommitRetriesOnlyAcknowledgement(t *testing.T) {
	unknown := mongo.CommandError{Labels: []string{"UnknownTransactionCommitResult", "TransientTransactionError"}}
	conflict := mongo.CommandError{Labels: []string{"TransientTransactionError"}}
	attempts, sends := 0, 0
	err := Retry(t.Context(), time.Second, func(ctx context.Context) error {
		attempts++
		if attempts == 1 {
			return ErrConflict
		}
		if attempts == 2 {
			return conflict
		}
		return commit(ctx, func(c context.Context) error {
			if c != ctx {
				t.Fatal("commit escaped deadline")
			}
			sends++
			if sends == 1 {
				return unknown
			}
			return nil
		})
	})
	if err != nil || attempts != 3 || sends != 2 {
		t.Fatalf("attempts=%d sends=%d err=%v", attempts, sends, err)
	}
	attempts = 0
	err = Retry(t.Context(), time.Second, func(ctx context.Context) error {
		attempts++
		tx, cancel := context.WithCancel(ctx)
		defer cancel()
		return commit(tx, func(context.Context) error { cancel(); return unknown })
	})
	if !errors.Is(err, ErrNotDurable) || attempts != 1 {
		t.Fatalf("ambiguous commit replayed or accepted: %d attempts %v", attempts, err)
	}
}

func TestConflictBudget(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	if err := Retry(ctx, time.Second, func(context.Context) error { cancel(); return ErrConflict }); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
}

// The second admission crosses the retry budget. Its own deadline
// result must not hide the conflict that sent us back to admission.
func TestRetryBudgetRetainsConflict(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		attempts := 0
		err := Retry(t.Context(), time.Second, func(ctx context.Context) error {
			attempts++
			if attempts == 1 {
				return ErrConflict
			}
			<-ctx.Done()
			return ctx.Err()
		})
		if attempts != 2 || !errors.Is(err, ErrConflict) {
			t.Fatalf("budget expired after %d attempts: %v", attempts, err)
		}
		err = Retry(t.Context(), time.Second, func(ctx context.Context) error {
			<-ctx.Done()
			return ctx.Err()
		})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("unrelated deadline became a conflict: %v", err)
		}
	})
}

func TestReadOnlyAbortRetainsReceiptBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		calls := 0
		abort(ctx, func(attempt context.Context) error {
			calls++
			<-attempt.Done()
			return attempt.Err()
		})
		if calls != 1 || ctx.Err() != nil {
			t.Fatal("aborting a read snapshot starved the receipt lookup")
		}
	})
}

func TestFinallyRunsOnceTheAttemptIsOver(t *testing.T) {
	m := NewMemory()
	c := &counter{m: m}
	var order []string
	run := func(end error) error {
		return m.Run(t.Context(), func(tx context.Context) error {
			c.add(tx, 1)
			Finally(tx, func() {
				// It takes the lock that the transaction held.
				order = append(order, "end")
				c.add(t.Context(), 0)
			})
			AfterCommit(tx, func() { order = append(order, "committed") })
			return end
		})
	}
	if err := run(nil); err != nil || !slices.Equal(order, []string{"committed", "end"}) {
		t.Fatalf("a commit told %v, %v", order, err)
	}
	order = nil
	if err := run(ErrConflict); !errors.Is(err, ErrConflict) || !slices.Equal(order, []string{"end"}) {
		t.Fatalf("an abort told %v, %v", order, err)
	}
}
