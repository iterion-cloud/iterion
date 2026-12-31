package admin

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
	"github.com/iterion-cloud/iterion/pkg/llmgateway/ledger"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/secure/seal"
)

// mark is an Installation.
type mark struct {
	mu    sync.Mutex
	there bool
	err   error
}

func (m *mark) Installed(context.Context) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.there, m.err
}

func (m *mark) fails(err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.err = err
}

func (m *mark) Install(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if m.err == nil {
		m.there = true
	}
	return m.err
}

func (m *mark) Remove(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if m.err == nil {
		m.there = false
	}
	return m.err
}

// link is a Link whose gateway is r once open answers no error.
func link(r *rig, m *mark, open func() error) *Link {
	l, err := NewLink(LinkOptions{Installation: m, Log: iterlog.Nop()})
	r.must(err)
	if open != nil {
		l.open = func(context.Context) (*Admin, func(context.Context), error) {
			if err := open(); err != nil {
				return nil, nil, err
			}
			return &r.Admin, func(ctx context.Context) { <-ctx.Done() }, nil
		}
	}
	return l
}

func (r *rig) through(l *Link) map[string]error {
	_, reconciled := l.Reconcile(r.Context())
	return map[string]error{
		"Ending":    l.Ending(r.Context(), "e1", one(ledger.Member("t1", "u1")), "root"),
		"Settle":    l.Settle(r.Context(), "e1", one(ledger.Member("t1", "u1"))),
		"PurgeOrg":  l.PurgeOrg(r.Context(), "o9", nil),
		"Reconcile": reconciled,
	}
}

// iterion lives without a gateway until one was connected, and no access ends
// without it from then on.
func TestAnEndNeedsTheGatewayOnceThereWasOne(t *testing.T) {
	down := errors.New("no server answers")
	unread := errors.New("iterion's database is down")
	for name, c := range map[string]struct {
		mark *mark
		open func() error
		want error
	}{
		"never one":                       {mark: &mark{}},
		"configured, never connected":     {mark: &mark{}, open: func() error { return down }},
		"connected once, configured":      {mark: &mark{there: true}, open: func() error { return down }, want: ErrUnreachable},
		"connected once, not configured":  {mark: &mark{there: true}, want: ErrNotConfigured},
		"nobody can say whether there is": {mark: &mark{err: unread}, want: unread},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := newRig(t)
				l := link(r, c.mark, c.open)
				ctx, stop := context.WithCancel(t.Context())
				go l.Run(ctx)
				synctest.Wait()
				for call, err := range r.through(l) {
					if !errors.Is(err, c.want) {
						t.Errorf("%s answered %v, want %v", call, err, c.want)
					}
					if c.want == ErrUnreachable && !errors.Is(err, down) {
						t.Errorf("%s does not say why: %v", call, err)
					}
				}
				r.has(ledger.Member("t1", "u1"))
				stop()
				synctest.Wait()
			})
		})
	}
}

// A gateway that comes late serves who waits for it, and is remembered before
// anybody can use it.
func TestALinkConnectsAsSoonAsItCan(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newRig(t)
		r.must(r.OpenMember(t.Context(), "t1", "u1"))
		m := &mark{there: true}
		tries := 0
		l := link(r, m, func() error {
			if tries++; tries < 3 {
				return errors.New("not yet")
			}
			return nil
		})
		ctx, stop := context.WithCancel(t.Context())
		defer synctest.Wait()
		defer stop()
		go l.Run(ctx)
		// Two attempts fail, one second then two apart.
		start := time.Now()
		r.must(l.Ending(t.Context(), "e1", one(ledger.Member("t1", "u1")), "root"))
		if waited := time.Since(start); waited != 3*time.Second {
			t.Errorf("it waited %s", waited)
		}
		r.has(ledger.Member("t1", "u1"), ledger.Ending("e1"))
		r.must(l.Settle(t.Context(), "e1", one(ledger.Member("t1", "u1"))))
		r.has(ledger.Member("t1", "u1"))
	})
	synctest.Test(t, func(t *testing.T) {
		r := newRig(t)
		m := &mark{err: errors.New("iterion's database is down")}
		l := link(r, m, func() error { return nil })
		ctx, stop := context.WithCancel(t.Context())
		defer synctest.Wait()
		defer stop()
		go l.Run(ctx)
		synctest.Wait()
		select {
		case <-l.ready:
			t.Error("the gateway is used although iterion does not remember it")
		default:
		}
		m.fails(nil)
		time.Sleep(2 * time.Second)
		<-l.ready
		if there, _ := m.Installed(t.Context()); !there {
			t.Error("iterion does not remember the gateway")
		}
	})
}

func TestALinkReadsItsOptions(t *testing.T) {
	const uri = "mongodb://iterion:hunter2@db.example.org/?replicaSet=rs0"
	for _, c := range []struct {
		uri, zone string
		sealer    seal.Sealer
		want      string
	}{
		{uri, "", aSealer(t), "TIMEZONE is required"},
		{uri, "Mars/Olympus", aSealer(t), "TIMEZONE"},
		{uri, "Europe/Paris", nil, "SECRETS_KEY is required"},
		{"mongodb://iterion:hunter2@db example/%", "Europe/Paris", aSealer(t), "MONGO_URI"},
		{uri, "Europe/Paris", aSealer(t), ""},
		{"", "", nil, ""},
	} {
		_, err := NewLink(LinkOptions{URI: c.uri, DB: "gateway", Zone: c.zone, Sealer: c.sealer, Installation: &mark{}, Log: iterlog.Nop()})
		if (err == nil) != (c.want == "") || err != nil && !strings.Contains(err.Error(), c.want) {
			t.Errorf("%q in %q: %v, want %q", c.uri, c.zone, err, c.want)
		}
		if err != nil && strings.Contains(err.Error(), "hunter2") {
			t.Errorf("the error holds the password: %v", err)
		}
	}
}

// The address a client takes is the one the gateway answers at, however it was
// written, and a server that would tell another does not start.
func TestALinkTellsWhereTheGatewayIs(t *testing.T) {
	for public, want := range map[string]string{
		"":                                 "",
		"https://llm.example.org":          "https://llm.example.org/v1",
		"https://llm.example.org/":         "https://llm.example.org/v1",
		"https://llm.example.org/v1/":      "https://llm.example.org/v1",
		"http://localhost:4000/gateway":    "http://localhost:4000/gateway/v1",
		"http://127.0.0.1:4000":            "http://127.0.0.1:4000/v1",
		"http://[::1]:4000":                "http://[::1]:4000/v1",
		"http://llm.example.org":           "refused",
		"http://10.0.0.7":                  "refused",
		"http://localhost.example.org":     "refused",
		"llm.example.org":                  "refused",
		"ftp://llm.example.org":            "refused",
		"https://":                         "refused",
		"https://:443":                     "refused",
		"https://jo:hunter2@example.org":   "refused",
		"https://llm.example.org?key=1":    "refused",
		"https://llm.example.org/#section": "refused",
	} {
		l, err := NewLink(LinkOptions{URI: "mongodb://db.example.org", DB: "gateway", Zone: "UTC", Sealer: aSealer(t), Installation: &mark{}, PublicURL: public, Log: iterlog.Nop()})
		if want == "refused" {
			if err == nil || !strings.Contains(err.Error(), "ITERION_LLM_GATEWAY_ADMIN_PUBLIC_URL") || strings.Contains(err.Error(), "hunter2") {
				t.Errorf("%q: %v", public, err)
			}
			continue
		}
		if err != nil || l.BaseURL() != want || !l.Configured() {
			t.Errorf("%q: %q, %v, want %q", public, l.BaseURL(), err, want)
		}
	}
	none, err := NewLink(LinkOptions{PublicURL: "https://llm.example.org", Installation: &mark{}, Log: iterlog.Nop()})
	if err != nil || none.Configured() || none.BaseURL() != "" {
		t.Errorf("without a gateway: %v, %q", err, none.BaseURL())
	}
}

// outsider is a ledger that iterion's transaction must not reach.
type outsider struct {
	ledger.Store
	t *testing.T
}

func (o outsider) Stop(ctx context.Context, id ledger.HolderID, s ledger.Stop, m ledger.Mark) error {
	if credentialtx.InTransaction(ctx) {
		o.t.Error("the gateway is written in iterion's transaction")
	}
	return o.Store.Stop(ctx, id, s, m)
}

func TestAnEndInATransactionWritesTheGatewayOutsideIt(t *testing.T) {
	r := newRig(t)
	r.must(r.OpenMember(t.Context(), "t1", "u1"))
	r.Ledger = outsider{r.Ledger, t}
	r.must(credentialtx.NewMemory().Run(t.Context(), func(tx context.Context) error {
		return r.Ending(tx, "e1", one(ledger.Member("t1", "u1")), "root")
	}))
	r.has(ledger.Member("t1", "u1"), ledger.Ending("e1"))

	over, cancel := context.WithCancel(t.Context())
	cancel()
	if err := r.Ending(over, "e1", one(ledger.Team("t1")), "root"); !errors.Is(err, context.Canceled) {
		t.Errorf("an end whose time is over answered %v", err)
	}
	r.has(ledger.Team("t1"))
}
