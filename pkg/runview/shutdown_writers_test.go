package runview

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/iterion-cloud/iterion/pkg/alert"
	"github.com/iterion-cloud/iterion/pkg/store"
)

func TestServiceJoinsStallPollWrite(t *testing.T) {
	for _, tc := range []struct {
		name      string
		stop      func(*Service, context.Context)
		cancelRun bool
	}{
		{"Stop", (*Service).Stop, true},
		{"Drain", (*Service).Drain, true},
		{"StopBackground", (*Service).StopBackground, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				svc, _, _ := newLiveEventsService(t)
				runCtx, err := svc.manager.Register(t.Context(), "active")
				if err != nil {
					t.Fatal(err)
				}
				// Passive fixtures normally skip Start. Block the poll's
				// synchronous run_health path while the service shuts down.
				entered, release := make(chan struct{}), make(chan struct{})
				m := alert.NewManager(alert.WithStallTimeout(time.Second),
					alert.WithStoreSink(func(alert.Alert, store.RunObservation, bool) {
						close(entered)
						<-release
					}))
				svc.alertManager = m
				m.Observe(store.Event{RunID: "r", Type: store.EventNodeStarted, Timestamp: time.Now()})
				m.Start(t.Context())
				select {
				case <-entered:
				case <-time.After(time.Minute):
					close(release)
					svc.manager.Deregister("active")
					t.Fatal("poll never reached its store write")
				}
				ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
				defer cancel()
				done := make(chan struct{})
				go func() {
					defer close(done)
					tc.stop(svc, ctx)
				}()
				synctest.Wait()
				if (runCtx.Err() != nil) != tc.cancelRun {
					t.Errorf("run cancellation while the poll is blocked: %v", runCtx.Err())
				}
				svc.manager.Deregister("active")
				synctest.Wait()
				select {
				case <-done:
					t.Error("service returned before the stall write completed")
				default:
				}
				close(release)
				<-done
				if err := ctx.Err(); err != nil {
					t.Errorf("service exhausted its deadline: %v", err)
				}
			})
		})
	}
}

func TestDrainPreservesExistingBackgroundJoin(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		svc, _, _ := newLiveEventsService(t)
		svc.reconcileDone = make(chan struct{})
		go func() {
			time.Sleep(19500 * time.Millisecond)
			close(svc.reconcileDone)
		}()
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		svc.Drain(ctx)
		select {
		case <-svc.reconcileDone:
		default:
			t.Error("Drain abandoned an in-flight reconcile within its deadline")
		}
	})
}

func TestDrainReservesTimeForFinalWrites(t *testing.T) {
	const budget = 20 * time.Second
	for _, tc := range []struct {
		name      string
		drain     func(*Service, context.Context)
		runBudget time.Duration
	}{
		{"default", (*Service).Drain, 19 * time.Second},
		{"override", func(s *Service, ctx context.Context) { s.DrainWithCleanupReserve(ctx, 3*time.Second) }, 17 * time.Second},
		{"disabled", func(s *Service, ctx context.Context) { s.DrainWithCleanupReserve(ctx, 0) }, budget},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				svc, st, _ := newLiveEventsService(t)
				// The run stays registered past cancellation. Its tailer needs
				// half a virtual second for its last write after the stop signal.
				if _, err := st.CreateRun(t.Context(), "stuck", "wf", nil); err != nil {
					t.Fatal(err)
				}
				if _, err := svc.manager.Register(t.Context(), "stuck"); err != nil {
					t.Fatal(err)
				}
				defer svc.manager.Deregister("stuck")
				// The run's open stream ignores the voluntary end hint.
				// Its grace must leave the same reserve as the run wait.
				stream, end := context.WithCancelCause(t.Context())
				done := make(chan struct{})
				go func() { <-stream.Done(); close(done) }()
				svc.liveEvents.active[1] = &liveEventEntry{runID: "stuck", cancel: end, done: done}

				const writeTime = 500 * time.Millisecond
				written := make(chan struct{})
				if err := svc.eventTailers.start(make(chan struct{}), func(stop <-chan struct{}) {
					<-stop
					time.Sleep(writeTime)
					close(written)
				}); err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithTimeout(t.Context(), budget)
				defer cancel()
				start := time.Now()
				tc.drain(svc, ctx)
				if got, want := time.Since(start), min(budget, tc.runBudget+writeTime); got != want {
					t.Errorf("Drain took %v, want %v", got, want)
				}
				select {
				case <-written:
					if tc.runBudget == budget {
						t.Error("Drain extended its original deadline")
					}
				default:
					if tc.runBudget < budget {
						t.Error("Drain returned with its final write pending")
					}
					<-written
				}
			})
		})
	}
}
