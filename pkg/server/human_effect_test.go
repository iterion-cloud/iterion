package server

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/trigger"
)

type dispatchBus struct {
	captureEventBus
	publish func() error
}

func (b *dispatchBus) Publish(ctx context.Context, ev trigger.Event) error {
	if err := b.captureEventBus.Publish(ctx, ev); err != nil {
		return err
	}
	return b.publish()
}

func TestHumanDispatchHTTP(t *testing.T) {
	for _, test := range []string{"once", "uncertain", "revoke", "denied"} {
		policyWitness(t, test, func(f *policyFixture) {
			bus := &dispatchBus{}
			for _, s := range []*Server{f.a, f.b} {
				s.cfg.EventsBus = bus
				s.registerTriggerRoutes()
			}
			f.admin = f.enrollAccount(f.admin, false)
			armStoredRoutes(f)
			actor := f.admin.AccessToken
			path := "/api/v1/triggers/emit"
			key := strings.Repeat("3", 32)
			send := func(s *Server, value string, code int) string {
				f.Helper()
				return f.do(s, actor, "POST", path, `{"kind":"probe","vars":{"value":"`+value+`"}}`, code, "Idempotency-Key", key).Body.String()
			}
			bus.publish = func() error {
				switch test {
				case "revoke":
					if err := f.b.authSvc.Logout(f.Context(), f.admin.RefreshToken); err != nil {
						f.Fatal("cannot end actor")
					}
				case "uncertain":
					return errors.New("publication outcome unknown")
				}
				return nil
			}
			switch test {
			case "denied":
				time.Sleep(11 * time.Minute)
				send(f.a, "first", 403)
				if len(bus.events) != 0 {
					f.Fatal("stale platform proof sent an event")
				}
				return
			case "uncertain":
				send(f.a, "first", 500)
				if !strings.Contains(send(f.b, "first", 409), "uncertain") {
					f.Fatal("ambiguous response lost its dispatch phase")
				}
			case "revoke":
				if strings.Contains(send(f.a, "first", 401), "event_id") {
					f.Fatal("returned protected event identity")
				}
			default:
				send(f.a, "first", 202)
				if body := send(f.b, "first", 200); !strings.Contains(body, "dispatch") || strings.Contains(body, "event_id") {
					f.Fatal("invalid replay")
				}
				send(f.a, "other", 422)
			}
			if len(bus.events) != 1 || bus.events[0].ID != "custom:probe:"+key {
				f.Fatal("wrong number or identity of events")
			}
		})
	}
}

func TestLaunchIntent(t *testing.T) {
	a := launchRunRequest{Source: "first"}
	b := a
	b.Source = "second"
	x := dispatchIntent(a)
	if x == "" || x == dispatchIntent(b) || x != dispatchIntent(a) || strings.Contains(x, "first") {
		t.Fatal("launch source mismatch")
	}
	if dispatchIntent(resumeRunRequest{Answers: map[string]any{"q": "yes"}}) == dispatchIntent(resumeRunRequest{Answers: map[string]any{"q": "no"}}) {
		t.Fatal("resume answer mismatch")
	}
}
