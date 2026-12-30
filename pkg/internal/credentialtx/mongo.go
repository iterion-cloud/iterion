package credentialtx

import (
	"context"
	"errors"
	"time"

	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/readconcern"
	"go.mongodb.org/mongo-driver/v2/mongo/readpref"
	"go.mongodb.org/mongo-driver/v2/mongo/writeconcern"
)

type Mongo struct{ client *mongo.Client }

func NewMongo(db *mongo.Database) *Mongo { return &Mongo{client: db.Client()} }

// Run never hands commit to WithTransaction, which would strip the deadline.
// Admission and any retry obtain a separate session. The driver receives the
// bounded context on every call, including an abort on a refused write.
func (m *Mongo) Run(ctx context.Context, fn func(context.Context) error) error {
	if InTransaction(ctx) || mongo.SessionFromContext(ctx) != nil {
		return ErrNested
	}
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, DefaultTimeout)
		defer cancel()
	}
	session, err := m.client.StartSession()
	if err != nil {
		return err
	}
	var reports, ends effects
	defer func() { ends.deliver() }()
	defer session.EndSession(ctx)
	if err = session.StartTransaction(options.Transaction().SetReadPreference(readpref.Primary()).SetReadConcern(readconcern.Local()).SetWriteConcern(writeconcern.Majority())); err != nil {
		return err
	}
	tx := mongo.NewSessionContext(context.WithValue(context.WithValue(ctx, effectsKey{}, &reports), endsKey{}, &ends), session)
	err = fn(tx)
	if err == nil {
		err = ctx.Err()
	}
	if err != nil {
		abort(tx, session.AbortTransaction)
		return err
	}
	if err := commit(tx, session.CommitTransaction); err != nil {
		return err
	}
	reports.deliver()
	return nil
}

// The driver sends even a read-only abort with the transaction's
// majority write concern. Waiting for all of the remaining budget there
// could starve the next admission or the act receipt lookup on a PSA
// primary. An abort cannot publish writes. Leave the majority and the full
// original deadline untouched on the commit path.
func abort(ctx context.Context, send func(context.Context) error) {
	if deadline, ok := ctx.Deadline(); ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Until(deadline)/10)
		defer cancel()
	}
	_ = send(ctx)
}

// An uncertain acknowledgement can only retry the same commit, never the
// callback. Even a subsequent connection failure cannot undo that ambiguity.
func commit(ctx context.Context, send func(context.Context) error) error {
	uncertain := false
	for {
		err := send(ctx)
		if err == nil {
			return nil
		}
		var e mongo.ServerError
		if (errors.As(err, &e) && e.HasErrorLabel("UnknownTransactionCommitResult")) || mongo.IsTimeout(err) || mongo.IsNetworkError(err) || ctx.Err() != nil {
			uncertain = true
			if pause(ctx) {
				continue
			}
		}
		if uncertain {
			return ErrNotDurable
		}
		return err
	}
}
