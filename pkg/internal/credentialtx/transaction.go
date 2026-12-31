package credentialtx

import (
	"context"
	"errors"
	"time"

	"go.mongodb.org/mongo-driver/v2/mongo"
)

// Runner executes one attempt. On a conflict, admission and expensive work
// must be repeated outside the transaction under the original deadline.
type Runner interface {
	Run(context.Context, func(context.Context) error) error
}

type (
	effectsKey struct{}
	endsKey    struct{}
	effects    []func()
)

// Finally schedules a report for the end of this attempt, committed, aborted or
// ambiguous: it is told nothing of how it ended, and reads that for itself. The
// callback runs synchronously outside the transaction and must not capture its
// context.
func Finally(tx context.Context, report func()) {
	if e, ok := tx.Value(endsKey{}).(*effects); ok {
		*e = append(*e, report)
	}
}

// AfterCommit schedules a best-effort report for this attempt only.
// The callback runs synchronously outside the transaction and must not
// capture its context. Aborts and ambiguous commits discard the report.
func AfterCommit(tx context.Context, report func()) {
	if e, ok := tx.Value(effectsKey{}).(*effects); ok {
		*e = append(*e, report)
	}
}

func (e effects) deliver() {
	for _, report := range e {
		report()
	}
}

var (
	ErrConflict   = errors.New("credential version or admission facts changed")
	ErrNotDurable = errors.New("unknown credential commit outcome")
)

const DefaultTimeout = 10 * time.Second

func conflict(err error) bool {
	var e mongo.ServerError
	return errors.Is(err, ErrConflict) || errors.As(err, &e) && (e.HasErrorLabel("TransientTransactionError") || e.HasErrorCode(112))
}

// Retry owns the single deadline covering admission, the transaction,
// aborts and repeated attempts. Unknown results must go back to the caller.
func Retry(ctx context.Context, timeout time.Duration, attempt func(context.Context) error) error {
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	bounded, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	retrying := false
	for {
		err := bounded.Err()
		if err == nil {
			err = attempt(bounded)
		}
		if err == nil || errors.Is(err, ErrNotDurable) {
			return err
		}
		// Expiration can race the pause, or interrupt the next admission.
		// Only the helper's own exhausted retry budget denotes contention.
		if retrying && errors.Is(err, context.DeadlineExceeded) && bounded.Err() != nil && ctx.Err() == nil {
			return ErrConflict
		}
		if !conflict(err) {
			return err
		}
		retrying = true
		if !pause(bounded) {
			return ErrConflict
		}
	}
}

func pause(ctx context.Context) bool {
	timer := time.NewTimer(time.Millisecond)
	defer timer.Stop()
	select {
	case <-timer.C:
		return ctx.Err() == nil
	case <-ctx.Done():
		return false
	}
}
