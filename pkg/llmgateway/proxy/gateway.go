// Package proxy is the LLM gateway's data path: it reads a chat completion
// strictly, holds the most it can cost on every budget it counts against,
// sends it to the provider, carries the answer back and settles what it cost
// (ADR-196, "The path of a call"). It has no administration route.
package proxy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/http/httptrace"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/iterion-cloud/iterion/pkg/llmgateway/catalog"
	"github.com/iterion-cloud/iterion/pkg/llmgateway/ledger"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/secure/seal"
)

// Options are what the gateway runs on. A zero limit takes the default beside
// it.
type Options struct {
	Catalog catalog.Reader
	Ledger  *ledger.Ledger
	// Sealer opens the providers' keys.
	Sealer seal.Sealer
	// Transport reaches the providers. It must refuse a private address and
	// follow no proxy (httpdial.SafeTransport), and never compress: a
	// compressed stream arrives in blocks.
	Transport http.RoundTripper

	// CallFor is the longest a call lasts: 30 min. The ledger's own CallFor must
	// exceed it, or the sweep would settle a call that still runs.
	CallFor time.Duration
	// MaxCalls is how many calls one process carries: 1000. MaxBody bounds one
	// request: 32 MiB. MaxBuffered bounds what waits in memory, all calls
	// together: requests being read or sent, answers in one piece, which are
	// whole before the client sees them, and unfinished lines of streams: 512
	// MiB.
	MaxCalls    int
	MaxBody     int64
	MaxBuffered int64

	// Status is the ledger's. While it refuses every call, /healthz fails: another
	// replica may reach the database. Nil is a ledger that always counts.
	Status func() ledger.Status

	Metrics *Metrics
	// Log never receives a prompt, an answer, a key or a provider's words.
	Log *iterlog.Logger
}

const (
	// readWithin is how long a client may take to send its request, and
	// writeWithin how long it may leave one write unread. Past it the client is
	// gone for the gateway, which still reads the provider's answer.
	readWithin  = time.Minute
	writeWithin = 30 * time.Second
	// keyFresh is how old the judgement of a key may be when its call is
	// admitted: a request may take readWithin to arrive.
	keyFresh = time.Second
	// listWithin is how long the models are listed: it takes two reads for each,
	// and a place all the while.
	listWithin = 10 * time.Second
	// settleWithin is how long the end of an answer waits for its settlement.
	// Past it the client gets its answer and the settlement goes on.
	settleWithin = 5 * time.Second
	// maxRefusal bounds what is read of a provider's error, and maxWhole of an
	// answer in one piece.
	maxRefusal = 64 << 10
	maxWhole   = 64 << 20
	// retryBusy is what a refused client waits: long enough for a probe of the
	// database, short enough for a replica to have a place again.
	retryBusy = 2 * time.Second
)

// Gateway serves the public routes.
type Gateway struct {
	opt      Options
	calls    chan struct{}
	reading  chan struct{} // a place to read a request, one for each processor
	buffered atomic.Int64
	draining atomic.Bool
	// These are the constants, shorter in a test.
	readWithin, keyFresh, listWithin time.Duration
	// settling counts the settlements that outlived their answer.
	settling sync.WaitGroup
	// overran are the targets this replica stops using before the database
	// says so: digests, until their suspension is recorded.
	overran sync.Map
}

// New returns a gateway over opt.
func New(opt Options) (*Gateway, error) {
	if opt.Catalog == nil || opt.Ledger == nil || opt.Sealer == nil || opt.Transport == nil {
		return nil, errors.New("proxy: a catalog, a ledger, a sealer and a transport are required")
	}
	if opt.CallFor < 0 || opt.MaxCalls < 0 || opt.MaxBody < 0 || opt.MaxBuffered < 0 {
		return nil, errors.New("proxy: a limit is negative")
	}
	if opt.CallFor == 0 {
		opt.CallFor = 30 * time.Minute
	}
	if opt.MaxCalls == 0 {
		opt.MaxCalls = 1000
	}
	if opt.MaxBody == 0 {
		opt.MaxBody = 32 << 20
	}
	if opt.MaxBuffered == 0 {
		opt.MaxBuffered = 512 << 20
	}
	if opt.MaxBuffered < opt.MaxBody {
		return nil, fmt.Errorf("proxy: MaxBuffered %d is below MaxBody %d: the largest request would never pass", opt.MaxBuffered, opt.MaxBody)
	}
	if least := opt.CallFor + time.Minute; opt.Ledger.CallFor() < least {
		return nil, fmt.Errorf("proxy: the ledger settles a call after %s, while one may last %s: %s at least", opt.Ledger.CallFor(), opt.CallFor, least)
	}
	if opt.Metrics == nil {
		opt.Metrics = NewMetrics()
	}
	if opt.Log == nil {
		opt.Log = iterlog.Nop()
	}
	return &Gateway{opt: opt, calls: make(chan struct{}, opt.MaxCalls), reading: make(chan struct{}, runtime.GOMAXPROCS(0)), readWithin: readWithin, keyFresh: keyFresh, listWithin: listWithin}, nil
}

// Handler serves the public routes.
func (g *Gateway) Handler() http.Handler {
	mux := g.routes()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// It also bounds what the server still reads of a request refused before
		// its end: a client without a key would keep its connection that way.
		rc := http.NewResponseController(w)
		_ = rc.SetReadDeadline(time.Now().Add(g.readWithin))
		mux.ServeHTTP(&patientWriter{ResponseWriter: w, rc: rc}, r)
	})
}

func (g *Gateway) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/chat/completions", g.placed(g.complete))
	mux.HandleFunc("GET /v1/models", g.placed(g.models))
	mux.HandleFunc("GET /v1/usage", g.placed(g.usage))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		if g.Draining() {
			http.Error(w, "draining", http.StatusServiceUnavailable)
			return
		}
		if g.opt.Status != nil && g.opt.Status().Mode == ledger.ModeRefusing {
			http.Error(w, "refusing", http.StatusServiceUnavailable)
			return
		}
		_, _ = io.WriteString(w, "ok\n")
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		(&Problem{Status: http.StatusNotFound, Type: typeInvalidRequest, Code: "unknown_route",
			Message: "This gateway serves POST /v1/chat/completions, GET /v1/models and GET /v1/usage."}).write(w)
	})
	return mux
}

// Drain makes /healthz fail, so no new call is routed here. Calls that arrive
// all the same are still served.
func (g *Gateway) Drain() { g.draining.Store(true) }

// Draining reports whether Drain was called.
func (g *Gateway) Draining() bool { return g.draining.Load() }

// Wait returns once every settlement that outlived its answer is over, or ctx
// ends: the sweep of another replica then counts what was held.
func (g *Gateway) Wait(ctx context.Context) error {
	done := make(chan struct{})
	go func() { g.settling.Wait(); close(done) }()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// plan is a call ready to leave, before any budget was asked.
type plan struct {
	call  ledger.Call
	rates catalog.Rates
	bound Bound
	// stream and wantsUsage are what the client asked for.
	stream, wantsUsage bool
	http               *http.Request
	payload            *payload
}

// placed gives serve one of the process's MaxCalls places.
func (g *Gateway) placed(serve http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		select {
		case g.calls <- struct{}{}:
		default:
			g.refuse(w, busy("This replica carries all the calls it can."))
			return
		}
		g.opt.Metrics.running.Inc()
		defer func() { <-g.calls; g.opt.Metrics.running.Dec() }()
		serve(w, r)
	}
}

func (g *Gateway) complete(w http.ResponseWriter, r *http.Request) {
	judged := time.Now()
	p, prob := g.prepare(w, r)
	if prob != nil {
		g.refuse(w, prob)
		return
	}
	start := time.Now()
	a, err := g.opt.Ledger.Admit(r.Context(), p.call)
	g.opt.Metrics.admission.Observe(time.Since(start).Seconds())
	if err != nil {
		_ = p.payload.Close()
		g.refuse(w, g.notAdmitted(err))
		return
	}
	g.opt.Metrics.held.Add(euros(a.Held))
	w.Header().Set("X-Request-Id", a.ID)
	// The last thing before it leaves: the body may have come slowly, and the
	// database answered late.
	if time.Since(judged) > g.keyFresh {
		if _, prob := g.authenticate(r); prob != nil {
			_ = p.payload.Close()
			g.settle(p, a, ledger.Outcome{})
			g.refuse(w, prob)
			return
		}
	}
	g.send(w, p, a)
}

// prepare reads and judges everything that needs no budget, so a call that
// cannot be sent holds nothing.
func (g *Gateway) prepare(w http.ResponseWriter, r *http.Request) (ready *plan, prob *Problem) {
	key, prob := g.authenticate(r)
	if prob != nil {
		return nil, prob
	}
	body, done, prob := g.read(w, r)
	defer func() {
		if ready == nil {
			done()
		}
	}()
	if prob != nil {
		return nil, prob
	}
	// What a large request takes to be read is not counted: few are at once.
	g.reading <- struct{}{}
	req, prob := ParseRequest(body)
	<-g.reading
	if prob != nil {
		return nil, prob
	}
	target, provider, prob := g.resolve(r.Context(), req.Model, key)
	if prob != nil {
		return nil, g.aboutModels(r.Context(), key, req.Model, prob)
	}
	bound, prob := req.Bound(target)
	if prob != nil {
		return nil, g.aboutModels(r.Context(), key, req.Model, prob)
	}
	rates, _ := target.Prices.Rates() // resolve refuses a target with an unknown price
	hr, load, err := outgoing(r.Context(), g.opt.Sealer, provider, target, req, bound)
	if err != nil {
		return nil, g.broken("prepare a call to provider "+provider.ID, err)
	}
	load.release = done
	return &plan{
		rates: rates, bound: bound, stream: req.Stream, wantsUsage: req.WantsUsage, http: hr, payload: load,
		call: ledger.Call{
			Holders: key.Holders(), Model: req.Model, Held: bound.Cost(rates),
			Terms: ledger.Terms{
				Provider: provider.ID, Upstream: target.Upstream, Target: target.Certified,
				Input: rates.Input, Cached: rates.Cached, Output: rates.Output,
				FailuresUnbilled: provider.FailuresUnbilled,
			},
		},
	}, nil
}

// outgoing is the request a provider receives. It outlives the client's: the
// cost of a call is known only at its end.
func outgoing(ctx context.Context, sealer seal.Sealer, p catalog.Provider, t catalog.Target, req *Request, b Bound) (*http.Request, *payload, error) {
	body, err := req.Body(t, b)
	if err != nil {
		return nil, nil, err
	}
	secret, err := p.Open(sealer)
	if err != nil {
		return nil, nil, fmt.Errorf("open its key: %w", err)
	}
	hr, err := http.NewRequestWithContext(context.WithoutCancel(ctx), http.MethodPost, p.Endpoint(), nil)
	if err != nil {
		return nil, nil, err
	}
	load := &payload{r: bytes.NewReader(body)}
	hr.ContentLength = int64(len(body))
	hr.Body = load
	// Without a GetBody the call leaves once. With one, the transport sends again
	// on its own a call that an HTTP/2 server reset, even after it read it whole:
	// two bills for one hold.
	// Nothing of the client's own headers goes out.
	hr.Header = http.Header{
		"Authorization": {"Bearer " + secret},
		"Content-Type":  {"application/json"},
		"Accept":        {"application/json"},
		"User-Agent":    {"iterion-llm-gateway"},
		// A compressed stream would arrive in blocks.
		"Accept-Encoding": {"identity"},
	}
	if req.Stream {
		hr.Header.Set("Accept", "text/event-stream")
	}
	return hr, load, nil
}

// counted counts what waits of an answer among the bytes in memory, and cuts
// the answer when there is no room: a client can ask for answers of many
// megabytes, each of them with the odds of every token. An answer in one piece
// waits whole; a stream waits for the end of its line.
type counted struct {
	r      io.Reader
	total  *atomic.Int64
	most   int64
	stream bool
	n      int64
	// whole is whether what was read ends a line. Its reader asks for more once
	// the client has it. What follows that line in the same read, 32 KiB at most
	// for a stream, is not counted.
	whole bool
}

func (c *counted) Read(b []byte) (int, error) {
	if c.whole {
		c.release()
	}
	n, err := c.r.Read(b)
	c.n += int64(n)
	c.whole = c.stream && bytes.IndexByte(b[:n], '\n') >= 0
	if c.total.Add(int64(n)) > c.most {
		return n, errors.New("proxy: too much is in memory")
	}
	return n, err
}

func (c *counted) release() {
	c.total.Add(-c.n)
	c.n = 0
}

// carry copies a 200 of a provider to w.
func carry(w http.ResponseWriter, resp *http.Response, stream, wantsUsage bool, window int, settle func(Outcome)) Outcome {
	if kind, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type")); stream && kind == "text/event-stream" {
		return CopyStream(w, resp.Body, wantsUsage, window, settle)
	}
	return CopyWhole(w, resp.Body, maxWhole, window, settle)
}

// inOnePiece is whether carry reads the whole of resp before it writes.
func inOnePiece(resp *http.Response, stream bool) bool {
	kind, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	return !stream || kind != "text/event-stream"
}

// authenticate reads the key from the database on every call: one that was
// disabled a moment ago is refused.
func (g *Gateway) authenticate(r *http.Request) (catalog.Key, *Problem) {
	unknown := &Problem{Status: http.StatusUnauthorized, Type: typeAuthentication, Code: "invalid_api_key",
		Message: "The gateway key is missing, unknown or no longer valid."}
	secret, ok := bearer(r.Header)
	if !ok {
		return catalog.Key{}, unknown
	}
	sum, ok := catalog.SecretDigest(secret)
	if !ok {
		return catalog.Key{}, unknown
	}
	// The database's clock, like the budgets: a replica whose own is late would
	// take a key that expired.
	now, err := g.opt.Ledger.Now()
	if err != nil {
		return catalog.Key{}, g.unavailable("read the clock", err)
	}
	key, err := g.opt.Catalog.KeyByDigest(r.Context(), sum)
	switch {
	case errors.Is(err, catalog.ErrNotFound):
		return catalog.Key{}, unknown
	case err != nil:
		return catalog.Key{}, g.unavailable("read a key", err)
	case key.Refuses(sum, now) != "":
		return catalog.Key{}, unknown
	}
	return key, nil
}

func bearer(h http.Header) (string, bool) {
	const scheme = "Bearer "
	v := h.Values("Authorization")
	if len(v) != 1 || len(v[0]) <= len(scheme) || !strings.EqualFold(v[0][:len(scheme)], scheme) {
		return "", false
	}
	return v[0][len(scheme):], true
}

// read returns the request's body, bounded alone and together with the others.
// done gives its place back.
func (g *Gateway) read(w http.ResponseWriter, r *http.Request) (body []byte, done func(), prob *Problem) {
	tooLarge := &Problem{Status: http.StatusRequestEntityTooLarge, Type: typeInvalidRequest, Code: "request_too_large",
		Message: fmt.Sprintf("A request holds at most %d bytes.", g.opt.MaxBody)}
	size := r.ContentLength
	if size > g.opt.MaxBody {
		return nil, func() {}, tooLarge
	}
	if size < 0 {
		size = g.opt.MaxBody
	}
	if g.buffered.Add(size) > g.opt.MaxBuffered {
		g.buffered.Add(-size)
		return nil, func() {}, busy("This replica is reading all the requests it can.")
	}
	done = func() { g.buffered.Add(-size) }

	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, g.opt.MaxBody))
	var over *http.MaxBytesError
	switch {
	case errors.As(err, &over):
		return nil, done, tooLarge
	case err != nil:
		return nil, done, &Problem{Status: http.StatusBadRequest, Type: typeInvalidRequest, Code: "request_not_read",
			Message: "The request ended before its body did."}
	}
	// It counts for what it is from now on, not for the most it could be.
	g.buffered.Add(int64(len(body)) - size)
	size = int64(len(body))
	// Read whole, it has no deadline left: one that passed during the answer
	// would look like a client that left.
	_ = http.NewResponseController(w).SetReadDeadline(time.Time{})
	return body, done, nil
}

// aboutModels is the answer to a call refused for its model. Such a refusal says
// what the gateway serves: a key whose access is closed or was never opened, or
// that may not use this model, gets the answer the ledger would give, whether
// the model exists or not.
func (g *Gateway) aboutModels(ctx context.Context, key catalog.Key, model string, refusal *Problem) *Problem {
	accounts, prob := g.accounts(ctx, key.Holders())
	if prob != nil {
		return prob
	}
	if allowed(model, key.Holders(), accounts) {
		return refusal
	}
	r := &ledger.Refusal{}
	for _, h := range key.Holders() {
		why := accounts[h].Refuses(model)
		if accounts[h].Rev == 0 { // it does not exist
			why = ledger.ReasonMissing
		}
		if why != "" {
			r.Blocks = append(r.Blocks, ledger.Block{Holder: h, Reason: why})
		}
	}
	return refusedBy(r)
}

// resolve finds what serves name for key.
func (g *Gateway) resolve(ctx context.Context, name string, key catalog.Key) (catalog.Target, catalog.Provider, *Problem) {
	m, err := g.opt.Catalog.Model(ctx, name)
	if err != nil && !errors.Is(err, catalog.ErrNotFound) {
		return catalog.Target{}, catalog.Provider{}, g.unavailable("read a model", err)
	}
	return g.serves(ctx, m, key)
}

// serves finds what serves m for key. A model the organization may not reach
// does not exist for it, nor does one that is not found.
func (g *Gateway) serves(ctx context.Context, m catalog.Model, key catalog.Key) (catalog.Target, catalog.Provider, *Problem) {
	unknown := &Problem{Status: http.StatusNotFound, Type: typeInvalidRequest, Code: "model_not_found", Param: "model",
		Message: "This model does not exist here, or this key may not use it. GET /v1/models lists those it may."}
	fail := func(p *Problem) (catalog.Target, catalog.Provider, *Problem) {
		return catalog.Target{}, catalog.Provider{}, p
	}
	if !m.Enabled || len(m.Targets) == 0 {
		return fail(unknown)
	}
	t := m.Targets[0]
	p, err := g.opt.Catalog.Provider(ctx, t.Provider)
	switch {
	case errors.Is(err, catalog.ErrNotFound):
		return fail(outOfService(m.Name, "its provider is gone"))
	case err != nil:
		return fail(g.unavailable("read a provider", err))
	case len(p.Orgs) > 0 && !slices.Contains(p.Orgs, key.Org):
		return fail(unknown)
	case !p.Enabled:
		return fail(outOfService(m.Name, "its provider is disabled"))
	case !t.Serves(p.BaseURL):
		return fail(outOfService(m.Name, "its target is not certified as it stands, or a price is unknown"))
	}
	off, err := g.opt.Catalog.Suspended(ctx, t.Certified)
	if _, here := g.overran.Load(t.Certified); here {
		off, err = true, nil
	}
	switch {
	case err != nil:
		return fail(g.unavailable("read the suspensions", err))
	case off:
		return fail(outOfService(m.Name, "it used more than was held for a call"))
	}
	return t, p, nil
}

// send makes the call and answers the client. The attempt is settled before
// the client sees the end of the answer: its next call, sent at once, must find
// the budget charged with the cost, not with what was held.
func (g *Gateway) send(w http.ResponseWriter, p *plan, a ledger.Attempt) {
	ctx, cancel := context.WithTimeout(p.http.Context(), g.opt.CallFor)
	defer cancel()
	// Until a connection is there, nothing can have been sent.
	var connected atomic.Bool
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) { connected.Store(true) }})

	start := time.Now()
	resp, err := g.opt.Transport.RoundTrip(p.http.WithContext(ctx))
	if err != nil {
		g.opt.Log.Warn("gateway: call %s: provider %s did not answer: %s", a.ID, a.Terms.Provider, netFailure(err))
		o := ledger.Outcome{}
		if connected.Load() {
			o = held(a)
		}
		g.settle(p, a, o)
		g.refuse(w, upstreamDown(ctx))
		return
	}
	body := resp.Body
	defer func() {
		// What follows the end of a stream is a few bytes. Read, they leave the
		// connection to the next call; a provider that never ends has a second.
		stop := time.AfterFunc(time.Second, cancel)
		defer stop.Stop()
		_, _ = io.CopyN(io.Discard, body, 4096)
		_ = body.Close()
	}()
	g.opt.Metrics.firstByte.Observe(time.Since(start).Seconds())

	if resp.StatusCode != http.StatusOK {
		r := readRefusal(resp, p.bound.Window)
		g.opt.Log.Warn("gateway: call %s: provider %s answered %d (%s)", a.ID, a.Terms.Provider, r.status, r.prob.Code)
		g.settle(p, a, g.outcome(p, a, r.status, r.usage, r.free(a.Terms.FailuresUnbilled)))
		g.refuse(w, r.prob)
		return
	}
	c := &counted{r: body, total: &g.buffered, most: g.opt.MaxBuffered, stream: !inOnePiece(resp, p.stream)}
	defer c.release()
	resp.Body = io.NopCloser(c)
	o := carry(w, resp, p.stream, p.wantsUsage, p.bound.Window, func(o Outcome) {
		g.settle(p, a, g.outcome(p, a, resp.StatusCode, o.Usage, false))
	})
	code := "ok"
	if o.Problem != nil {
		code = o.Problem.Code
		g.opt.Log.Warn("gateway: call %s: provider %s failed in its answer (%s)", a.ID, a.Terms.Provider, code)
	}
	g.opt.Metrics.answers.WithLabelValues(code).Inc()
}

// outcome is what a call counts, by what the provider answered (ADR-196, the
// table of outcomes). In doubt it counts what was held.
func (g *Gateway) outcome(p *plan, a ledger.Attempt, status int, usage *catalog.Usage, free bool) ledger.Outcome {
	o := held(a)
	switch {
	case usage != nil && usage.Valid():
		u := ledger.Usage(*usage)
		o = ledger.Outcome{Amount: p.rates.Cost(*usage), Usage: &u}
	case free:
		o = ledger.Outcome{}
	}
	o.Status = status
	return o
}

// held counts what was held: nobody knows better.
func held(a ledger.Attempt) ledger.Outcome { return ledger.Outcome{Amount: a.Held, Estimated: true} }

// settle closes a, and waits for it settleWithin at most.
func (g *Gateway) settle(p *plan, a ledger.Attempt, o ledger.Outcome) {
	g.opt.Metrics.settled.Add(euros(o.Amount))
	if o.Estimated {
		g.opt.Metrics.estimated.Inc()
	}
	done := make(chan struct{})
	g.settling.Go(func() {
		defer close(done)
		if o.Amount > a.Held || p.bound.passed(o.Usage) {
			g.suspend(a, o)
		}
		g.persist(a, "settle it at "+euroString(o.Amount)+" €", func(ctx context.Context) (bool, error) {
			err := g.opt.Ledger.Settle(ctx, a, o)
			return !errors.Is(err, ledger.ErrUnavailable), err
		})
	})
	t := time.NewTimer(settleWithin)
	defer t.Stop()
	select {
	case <-done:
	case <-t.C:
		g.opt.Log.Warn("gateway: call %s: its settlement takes more than %s", a.ID, settleWithin)
	}
}

// suspend takes a's target out of service: it used more than it can, so the
// bound of every other call to it is wrong too.
func (g *Gateway) suspend(a ledger.Attempt, o ledger.Outcome) {
	g.opt.Metrics.overruns.Inc()
	g.opt.Log.Error("gateway: call %s to %s at provider %s used more than its bound: %d tokens in and %d out, %s € for %s € held; the target is out of service until an administrator puts it back",
		a.ID, a.Model, a.Terms.Provider, o.Usage.Input, o.Usage.Output, euroString(o.Amount), euroString(a.Held))
	s := catalog.Suspension{ID: a.Terms.Target, Model: a.Model, Attempt: a.ID, At: time.Now().UTC().Truncate(time.Millisecond)}
	g.overran.Store(s.ID, true)
	record := func(ctx context.Context) (bool, error) {
		err := g.opt.Catalog.Suspend(ctx, s)
		if err == nil {
			g.overran.Delete(s.ID)
		}
		return err == nil, err
	}
	// Before the settlement, hence before the client's next call.
	if over, _ := record(context.Background()); !over {
		g.settling.Go(func() { g.persist(a, "suspend its target", record) })
	}
}

// persist repeats do until it is over, for as long as the process lives: what it
// writes is known here alone, and no other replica would write it. The database
// may be away for the time of an election.
func (g *Gateway) persist(a ledger.Attempt, doing string, do func(context.Context) (over bool, err error)) {
	var err error
	for wait := 250 * time.Millisecond; ; wait = min(2*wait, 10*time.Second) {
		var over bool
		if over, err = do(context.Background()); err == nil {
			return
		}
		if errors.Is(err, ledger.ErrClosed) {
			// The amount, too: a sweep may remove the record that keeps it.
			g.opt.Log.Warn("gateway: call %s: too late to %s: a sweep closed it at what was held, which stands; this amount is kept beside", a.ID, doing)
			return
		}
		if over {
			break
		}
		time.Sleep(wait)
	}
	g.opt.Metrics.unsettled.Inc()
	g.opt.Log.Error("gateway: call %s: could not %s: %v", a.ID, doing, err)
}

// notAdmitted is the answer to a call the ledger did not let leave.
func (g *Gateway) notAdmitted(err error) *Problem {
	var r *ledger.Refusal
	switch {
	case errors.As(err, &r):
		return refusedBy(r)
	case errors.Is(err, ledger.ErrBusy):
		return busy("This replica is admitting all the calls it can.")
	case errors.Is(err, context.Canceled):
		return busy("The client left.")
	case errors.Is(err, ledger.ErrUnavailable):
		return g.unavailable("admit a call", err)
	default:
		return g.broken("admit a call", err)
	}
}

// refusedBy names what refuses a call. An access that is closed comes before a
// budget, which waiting may reopen.
func refusedBy(r *ledger.Refusal) *Problem {
	has := func(reasons ...ledger.Reason) bool {
		return slices.ContainsFunc(r.Blocks, func(b ledger.Block) bool { return slices.Contains(reasons, b.Reason) })
	}
	switch {
	case has(ledger.ReasonClosed):
		return accessClosed()
	case has(ledger.ReasonMissing):
		return &Problem{Status: http.StatusForbidden, Type: typePermission, Code: "no_access",
			Message: "The gateway is not open to the owner of this key. An administrator opens it by giving a budget."}
	case has(ledger.ReasonModel):
		return &Problem{Status: http.StatusForbidden, Type: typePermission, Code: "model_not_allowed", Param: "model",
			Message: "This key may not use this model. GET /v1/models lists those it may."}
	case has(ledger.ReasonLimit, ledger.ReasonPaused):
	case has(ledger.ReasonQuota):
		return outpaced(r)
	default:
		return busy("The budgets are changing.")
	}
	p := &Problem{Status: http.StatusPaymentRequired, Type: typeBudget, Code: "budget_exceeded"}
	for _, b := range r.Blocks {
		by := BlockedBy{Scope: scope(b.Holder), Reason: string(b.Reason)}
		sentence := fmt.Sprintf("The %s is paused.", scopeName(b.Holder))
		if b.Reason == ledger.ReasonLimit {
			by.Period, by.Required, by.Available = string(b.Period), euroString(b.Required), euroString(b.Available())
			sentence = fmt.Sprintf("The %s has %s € left (%s) and this call may cost %s €.", scopeName(b.Holder), by.Available, b.Period, by.Required)
			if !b.ResetsAt.IsZero() {
				at := b.ResetsAt.UTC()
				by.ResetsAt = &at
				sentence += " It resets at " + at.Format(time.RFC3339) + "."
			}
		} else if b.Reason != ledger.ReasonPaused {
			continue
		}
		if p.Message == "" {
			p.Message = sentence
		}
		p.Blocks = append(p.Blocks, by)
	}
	return p
}

// quotaNames say a quota to a client.
var quotaNames = map[ledger.Quota]struct{ of, in string }{
	ledger.CallsPerMinute: {"calls", "a minute"},
	ledger.SearchesPerDay: {"web searches", "a day"},
}

// outpaced is the answer to a call that came too soon after others. It names the
// quota that starts again last: no call passes before. None passes ever under a
// quota of zero, and a client must not try again.
func outpaced(r *ledger.Refusal) *Problem {
	var last ledger.Block
	for _, b := range r.Blocks {
		switch {
		case b.Reason != ledger.ReasonQuota:
		case b.Most == 0:
			return &Problem{Status: http.StatusForbidden, Type: typePermission, Code: "calls_not_allowed",
				Message: fmt.Sprintf("The %s admits no %s.", scopeName(b.Holder), quotaNames[b.Quota].of)}
		case b.ResetsAt.After(last.ResetsAt):
			last = b
		}
	}
	return &Problem{Status: http.StatusTooManyRequests, Type: typeRateLimit, Code: "rate_limit_exceeded",
		Message:    fmt.Sprintf("The %s admits %d %s %s, and they are used. It starts again at %s.", scopeName(last.Holder), last.Most, quotaNames[last.Quota].of, quotaNames[last.Quota].in, last.ResetsAt.UTC().Format(time.RFC3339)),
		RetryAfter: max(time.Second, last.ResetsAt.Sub(r.At))}
}

// accessClosed does not say what closed it: the client may be somebody who
// left.
func accessClosed() *Problem {
	return &Problem{Status: http.StatusForbidden, Type: typePermission, Code: "access_closed",
		Message: "The access of this key's owner is closed. An administrator can open it again."}
}

func (g *Gateway) refuse(w http.ResponseWriter, p *Problem) {
	g.opt.Metrics.answers.WithLabelValues(p.Code).Inc()
	if p.why != "" {
		g.opt.Log.Error("gateway: %s", p.why)
	}
	if p.Status == http.StatusUnauthorized {
		w.Header().Set("WWW-Authenticate", "Bearer")
	}
	p.write(w)
}

func busy(message string) *Problem {
	return &Problem{Status: http.StatusServiceUnavailable, Type: typeServer, Code: "busy", Message: message + " Try again.", RetryAfter: retryBusy}
}

// unavailable refuses a call because a store did not answer: closed when in
// doubt.
func (g *Gateway) unavailable(doing string, err error) *Problem {
	g.opt.Log.Error("gateway: could not %s: %v", doing, err)
	return &Problem{Status: http.StatusServiceUnavailable, Type: typeServer, Code: "gateway_unavailable",
		Message: "The gateway cannot reach its budgets. No call was made. Try again.", RetryAfter: retryBusy}
}

// broken is a fault of the gateway or of its configuration.
func (g *Gateway) broken(doing string, err error) *Problem {
	g.opt.Log.Error("gateway: could not %s: %v", doing, err)
	return &Problem{Status: http.StatusInternalServerError, Type: typeServer, Code: "gateway_error",
		Message: "The gateway failed. No call was made."}
}

func outOfService(model, why string) *Problem {
	return &Problem{why: fmt.Sprintf("model %s is out of service: %s", model, why),
		Status: http.StatusServiceUnavailable, Type: typeServer, Code: "model_unavailable", Param: "model",
		Message: "This model is out of service. An administrator must put it back.", RetryAfter: time.Minute}
}

func upstreamDown(ctx context.Context) *Problem {
	if ctx.Err() != nil {
		return &Problem{Status: http.StatusGatewayTimeout, Type: typeServer, Code: "provider_timeout",
			Message: "The provider did not answer in time."}
	}
	return &Problem{Status: http.StatusBadGateway, Type: typeServer, Code: "provider_unreachable",
		Message: "The provider cannot be reached."}
}
