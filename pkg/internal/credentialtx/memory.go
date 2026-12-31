// Package credentialtx coordinates the stores participating in an account change.
package credentialtx

import (
	"context"
	"errors"

	"go.mongodb.org/mongo-driver/v2/mongo"
)

// Memory is shared by every participating store and every service using them.
type Memory struct{ locked chan struct{} }

func NewMemory() *Memory { return &Memory{locked: make(chan struct{}, 1)} }

type transactionKey struct{}

type staging struct {
	owner   *Memory
	views   map[any]any
	publish []func()
	file    func() error
}

var ErrNested = errors.New("credential transaction already active")

// InTransaction checks that a prepared write has a live transactional context.
func InTransaction(ctx context.Context) bool {
	if s, ok := ctx.Value(transactionKey{}).(*staging); ok {
		return s.owner != nil
	}
	session := mongo.SessionFromContext(ctx)
	return session != nil && session.TransactionRunning()
}

// Run publishes only when the entire synchronous callback succeeds. A callback
// must not share its transaction context with a goroutine or keep it on return.
func (m *Memory) Run(ctx context.Context, fn func(context.Context) error) error {
	if InTransaction(ctx) {
		return ErrNested
	}
	if err := m.lock(ctx); err != nil {
		return err
	}
	var reports, committed, ends effects
	defer func() { ends.deliver() }()
	defer func() { committed.deliver() }()
	defer m.unlock()
	ctx = context.WithValue(context.WithValue(ctx, effectsKey{}, &reports), endsKey{}, &ends)
	s := &staging{owner: m, views: make(map[any]any)}
	defer func() { s.owner = nil }()
	if err := fn(context.WithValue(ctx, transactionKey{}, s)); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// One atomic rename may precede the infallible in-memory publication.
	// Once the rename succeeds there is no further cancel point.
	if s.file != nil {
		if err := s.file(); err != nil {
			return err
		}
	}
	for _, commit := range s.publish {
		commit()
	}
	committed = reports
	return nil
}

// StageFile reserves the sole fallible publish operation of a memory
// transaction. write must atomically replace a single local file and leave
// it unchanged on error. Committing two files would require a journal.
func StageFile(ctx context.Context, write func() error) error {
	s, _ := ctx.Value(transactionKey{}).(*staging)
	if s == nil || s.owner == nil || s.file != nil || write == nil {
		return errors.New("credentialtx: cannot stage file")
	}
	s.file = write
	return nil
}

// View waits unconditionally for callers without a cancellation path.
// Admission reads and other fallible operations should use ViewContext.
func View[T any](ctx context.Context, m *Memory, store *T, clone func() *T, publish func(*T)) (*T, func()) {
	v, release, _ := ViewContext(context.WithoutCancel(ctx), m, store, clone, publish)
	return v, release
}

// ViewContext locks the live store for a standalone operation until the
// caller releases it. A canceled wait returns no view. Inside Run the store
// gets one private copy, including all writes made so far by this transaction.
// On success the caller defers release and never exposes a mutable view.
func ViewContext[T any](ctx context.Context, m *Memory, store *T, clone func() *T, publish func(*T)) (*T, func(), error) {
	s, _ := ctx.Value(transactionKey{}).(*staging)
	if s == nil {
		if mongo.SessionFromContext(ctx) != nil {
			panic("credentialtx: memory store in Mongo session")
		}
		if err := m.lock(ctx); err != nil {
			return nil, nil, err
		}
		return store, m.unlock, nil
	}
	if s.owner == nil || s.owner != m {
		panic("credentialtx: store outside transaction coordinator")
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	v, ok := s.views[store]
	if !ok {
		staged := clone()
		s.views[store] = staged
		s.publish = append(s.publish, func() { publish(staged) })
		v = staged
	}
	return v.(*T), func() {}, nil
}

func (m *Memory) lock(ctx context.Context) error {
	select {
	case m.locked <- struct{}{}:
		// If both cases were ready, give cancellation priority.
		if err := ctx.Err(); err != nil {
			m.unlock()
			return err
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (m *Memory) unlock() { <-m.locked }

// SharedMemory is the lock domain of the in-process identity database.
// It holds no user data. Independent databases can supply their own Memory.
func SharedMemory() *Memory { return sharedMemory }

var sharedMemory = NewMemory()
