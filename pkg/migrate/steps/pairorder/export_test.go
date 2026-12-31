package pairorder

import (
	"context"
	"time"

	"github.com/iterion-cloud/iterion/pkg/migrate"
)

// The fixtures the external tests share with the package's own: the v7
// default pair order, that order as the step rewrites it, a pair order
// naming no codex pair, and the instant the fixtures were written at.
var (
	V7Order     = v7Order
	V7Rewritten = v7Rewritten
	CleanOrder  = cleanOrder
	T0          = t0
)

// hooked is the Mongo target with a hook around each write.
type hooked struct {
	writeStore
	before func(collection, id string)
	after  func()
}

func (h hooked) swap(ctx context.Context, s seat, r row, next []string, at time.Time) (bool, error) {
	if h.before != nil {
		h.before(s.collection, r.label)
	}
	ok, err := h.writeStore.swap(ctx, s, r, next, at)
	if ok && h.after != nil {
		h.after()
	}
	return ok, err
}

// WithBeforeWrite is the step whose apply calls before ahead of each
// write, with the document's collection and id: a writer landing between
// the apply's read and its write.
func WithBeforeWrite(before func(collection, id string)) *Step {
	return &Step{openTarget: func(dst migrate.Target) target { return hooked{writeStore: writable(dst), before: before} }}
}

// PausingAfter is the step whose apply calls paused once it has written n
// documents, for the kill witness: paused does not return.
func PausingAfter(n int, paused func()) *Step {
	return &Step{openTarget: func(dst migrate.Target) target {
		written := 0
		return hooked{writeStore: writable(dst), after: func() {
			if written++; written == n {
				paused()
			}
		}}
	}}
}

// WriteTwiceFromOneRead plans dst once and writes that plan twice, as an
// apply and a --resume that both read the store before either wrote.
func WriteTwiceFromOneRead(ctx context.Context, dst migrate.Target) (first, second int64, secondErr error) {
	s := &Step{}
	t := s.target(dst)
	sv, err := surveyOf(ctx, t)
	if err != nil {
		return 0, 0, err
	}
	if first, err = s.write(ctx, t, sv); err != nil {
		return first, 0, err
	}
	second, secondErr = s.write(ctx, t, sv)
	return first, second, secondErr
}
