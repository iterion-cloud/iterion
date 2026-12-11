package server

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/usernotify/webpush"
)

type pushHangUpKey struct{}

// settleStore wraps the memory twin the way the Mongo driver behaves: every
// call made on a done context fails. Its first two counts wait for each
// other, so two registrations both pass the count before either writes.
// hangUp makes the client hang up right after its write lands; failAfter
// makes the write land and then answer an error (a lost reply) with an
// untrustworthy "already the account's".
type settleStore struct {
	webpush.SubscriptionStore
	counted   sync.WaitGroup
	counts    atomic.Int32
	hangUp    bool
	failAfter bool
	// stall makes the write land and answer only at its context's deadline.
	stall bool
	// failBefore makes the write fail without writing anything.
	failBefore bool
}

func (s *settleStore) ListForUsers(ctx context.Context, users []string) ([]*webpush.Subscription, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	subs, err := s.SubscriptionStore.ListForUsers(ctx, users)
	if s.counts.Add(1) <= 2 {
		s.counted.Done()
		s.counted.Wait()
	}
	return subs, err
}

func (s *settleStore) Upsert(ctx context.Context, sub *webpush.Subscription) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if s.failBefore {
		return false, errors.New("server selection timeout")
	}
	mine, err := s.SubscriptionStore.Upsert(ctx, sub)
	if s.stall {
		<-ctx.Done()
		return false, ctx.Err()
	}
	if s.hangUp {
		ctx.Value(pushHangUpKey{}).(context.CancelFunc)()
	}
	if s.failAfter && err == nil {
		// A failed write's answer is not to be trusted: this one even
		// claims the row was already the account's.
		return true, errors.New("write concern error: the reply was lost")
	}
	return mine, err
}

func (s *settleStore) DeleteByEndpoint(ctx context.Context, userID, endpoint string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.SubscriptionStore.DeleteByEndpoint(ctx, userID, endpoint)
}

// raceTwoRegistrations has u1, holding one subscription under a bound of 2,
// register two new endpoints at once through st, and returns the codes and
// the account's subscriptions afterwards.
func raceTwoRegistrations(t *testing.T, st *settleStore) ([]int, int) {
	t.Helper()
	s := newNotifTestServer(t)
	inner := s.cfg.PushSubscriptions
	const prefix = "https://fcm.googleapis.com/fcm/send/"
	base := notifCtx("u1", "t1")
	if _, err := inner.Upsert(base, &webpush.Subscription{UserID: "u1", Endpoint: prefix + "held", P256dh: "p", Auth: "a"}); err != nil {
		t.Fatal(err)
	}
	st.SubscriptionStore = inner
	st.counted.Add(2)
	s.cfg.PushSubscriptions = st
	s.cfg.WebPushMaxSubscriptions = 2
	var wg sync.WaitGroup
	codes := make([]int, 2)
	for i, e := range []string{"c", "d"} {
		wg.Add(1)
		go func(i int, e string) {
			defer wg.Done()
			ctx, cancel := context.WithCancel(base)
			defer cancel()
			ctx = context.WithValue(ctx, pushHangUpKey{}, context.CancelFunc(cancel))
			w := httptest.NewRecorder()
			s.handlePushSubscribe(w, notifReq(ctx, "POST", "/api/v1/notifications/push/subscriptions", `{"endpoint":"`+prefix+e+`",`+pushKeys+`}`))
			codes[i] = w.Code
		}(i, e)
	}
	wg.Wait()
	subs, err := inner.ListForUsers(base, []string{"u1"})
	if err != nil {
		t.Fatal(err)
	}
	return codes, len(subs)
}

// A client that hangs up once its registration is written does not skip the
// re-count and the take-back: they run on a context the client cannot
// cancel. Red when they run on the request's context — the account ends
// past the bound, each client answered 500.
func TestPushSubscribeTakesBackAWriteWhoseClientHungUp(t *testing.T) {
	codes, held := raceTwoRegistrations(t, &settleStore{hangUp: true})
	if held > 2 {
		t.Fatalf("the account holds %d subscriptions past the bound of 2 after its clients hung up (codes %v)", held, codes)
	}
}

// A write that lands and then answers an error is counted again and taken
// back like any write that did not refresh the account's own row: an error
// does not prove nothing was written. Red when the failed write skips the
// re-count — the account ends past the bound.
func TestPushSubscribeCountsAgainAWriteThatFailedAfterLanding(t *testing.T) {
	codes, held := raceTwoRegistrations(t, &settleStore{failAfter: true})
	if held > 2 {
		t.Fatalf("the account holds %d subscriptions past the bound of 2 after two writes that landed and failed (codes %v)", held, codes)
	}
	for _, code := range codes {
		if code != http.StatusInternalServerError {
			t.Fatalf("codes %v, want every failed write answered 500", codes)
		}
	}
}

// A write that lands and answers only at its deadline leaves the re-count
// and the take-back a budget of their own. Red when they share the write's
// deadline: both fail at once and the account ends past the bound.
func TestPushSubscribeTakesBackAWriteThatAnsweredAtItsDeadline(t *testing.T) {
	saved := pushSubscribeSettleTimeout
	pushSubscribeSettleTimeout = 100 * time.Millisecond
	t.Cleanup(func() { pushSubscribeSettleTimeout = saved })
	codes, held := raceTwoRegistrations(t, &settleStore{stall: true})
	if held > 2 {
		t.Fatalf("the account holds %d subscriptions past the bound of 2 after two writes that answered at their deadline (codes %v)", held, codes)
	}
}

// A refresh whose write fails without writing, on an account already over
// the bound (a bound lowered since), keeps the account's own row: it added
// none, as a successful refresh would not. Red when the failed refresh is
// taken back like a write that may have added a row.
func TestPushSubscribeKeepsTheOwnRowOfAFailedRefreshOverTheBound(t *testing.T) {
	s := newNotifTestServer(t)
	inner := s.cfg.PushSubscriptions
	const prefix = "https://fcm.googleapis.com/fcm/send/"
	base := notifCtx("u1", "t1")
	for _, e := range []string{"a", "b", "c"} {
		if _, err := inner.Upsert(base, &webpush.Subscription{UserID: "u1", Endpoint: prefix + e, P256dh: "p", Auth: "a"}); err != nil {
			t.Fatal(err)
		}
	}
	st := &settleStore{SubscriptionStore: inner, failBefore: true}
	st.counts.Store(2) // no rendezvous: one request
	s.cfg.PushSubscriptions = st
	s.cfg.WebPushMaxSubscriptions = 2
	w := httptest.NewRecorder()
	s.handlePushSubscribe(w, notifReq(base, "POST", "/api/v1/notifications/push/subscriptions", `{"endpoint":"`+prefix+`c",`+pushKeys+`}`))
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("a failed refresh answered %d, want 500", w.Code)
	}
	subs, err := inner.ListForUsers(base, []string{"u1"})
	if err != nil {
		t.Fatal(err)
	}
	if len(subs) != 3 {
		t.Fatalf("the account holds %d subscriptions after a failed refresh, want its 3 rows kept", len(subs))
	}
}

// takeoverStore lands a refresh of failEndpoint and answers an error, having
// run during() first: another user takes the endpoint over and the account
// registers a new one, all within the refresh's round trip.
type takeoverStore struct {
	webpush.SubscriptionStore
	failEndpoint string
	once         sync.Once
	during       func()
}

func (s *takeoverStore) Upsert(ctx context.Context, sub *webpush.Subscription) (bool, error) {
	if sub.UserID == "u1" && sub.Endpoint == s.failEndpoint {
		s.once.Do(s.during)
		if _, err := s.SubscriptionStore.Upsert(ctx, sub); err != nil {
			return false, err
		}
		return false, errors.New("write concern error: the reply was lost")
	}
	return s.SubscriptionStore.Upsert(ctx, sub)
}

// A failed refresh whose write took the endpoint back from another user grew
// the account, although its row keeps the created_at the count saw (a
// takeover keeps it): it is taken back. Red when a failed refresh is exempted
// on its created_at alone — the account ends past the bound.
func TestPushSubscribeTakesBackAFailedRefreshThatTookItsEndpointBack(t *testing.T) {
	s := newNotifTestServer(t)
	inner := s.cfg.PushSubscriptions
	const prefix = "https://fcm.googleapis.com/fcm/send/"
	u1, u2 := notifCtx("u1", "t1"), notifCtx("u2", "t1")
	for _, e := range []string{"e", "x"} {
		if _, err := inner.Upsert(u1, &webpush.Subscription{UserID: "u1", Endpoint: prefix + e, P256dh: "p", Auth: "a"}); err != nil {
			t.Fatal(err)
		}
	}
	st := &takeoverStore{SubscriptionStore: inner, failEndpoint: prefix + "e"}
	st.during = func() {
		if _, err := inner.Upsert(u2, &webpush.Subscription{UserID: "u2", Endpoint: prefix + "e", P256dh: "p", Auth: "a"}); err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		s.handlePushSubscribe(w, notifReq(u1, "POST", "/api/v1/notifications/push/subscriptions", `{"endpoint":"`+prefix+`f",`+pushKeys+`}`))
	}
	s.cfg.PushSubscriptions = st
	s.cfg.WebPushMaxSubscriptions = 2
	w := httptest.NewRecorder()
	s.handlePushSubscribe(w, notifReq(u1, "POST", "/api/v1/notifications/push/subscriptions", `{"endpoint":"`+prefix+`e",`+pushKeys+`}`))
	subs, err := inner.ListForUsers(u1, []string{"u1"})
	if err != nil {
		t.Fatal(err)
	}
	if len(subs) > 2 {
		t.Fatalf("the account holds %d subscriptions past the bound of 2 after a failed refresh took its endpoint back (answered %d)", len(subs), w.Code)
	}
}
