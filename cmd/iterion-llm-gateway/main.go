// Command iterion-llm-gateway serves the LLM gateway: it issues no key and has
// no administration route, it only lets through the calls their budgets can pay
// (ADR-196). Configuration comes from ITERION_LLM_GATEWAY_* variables.
package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"
	_ "time/tzdata" // the image holds no time zone file

	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/iterion-cloud/iterion/pkg/llmgateway/catalog"
	"github.com/iterion-cloud/iterion/pkg/llmgateway/ledger"
	"github.com/iterion-cloud/iterion/pkg/llmgateway/proxy"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/secure/httpdial"
)

// notice is how long the gateway still takes calls after it said it is
// leaving: the time for the cluster to stop sending some.
const notice = 5 * time.Second

func main() {
	log := iterlog.NewFromEnv(os.Stderr)
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	// A second signal ends the process at once.
	context.AfterFunc(ctx, stop)
	if err := run(ctx, os.Getenv, log, notice, nil); err != nil {
		log.Error("gateway: %v", err)
		os.Exit(1)
	}
}

// providerTransport reaches the providers. Its bounds are on what it keeps of
// one answer before the gateway reads it: a provider can send faster than a
// client reads.
func providerTransport(c config) *http.Transport {
	t := httpdial.SafeTransport(!c.allowPrivate)
	// A model may think for minutes before its first byte; the call's own time
	// bounds it. A compressed stream would arrive in blocks.
	t.ResponseHeaderTimeout = 0
	t.DisableCompression = true
	t.MaxIdleConnsPerHost = 64
	t.MaxResponseHeaderBytes = 64 << 10
	t.HTTP2 = &http.HTTP2Config{MaxReceiveBufferPerStream: 256 << 10}
	return t
}

// run serves until ctx ends, then lets every call finish. ready, when not nil,
// receives the public and the internal address once both are served.
func run(ctx context.Context, getenv func(string) string, log *iterlog.Logger, notice time.Duration, ready func(public, internal string)) error {
	c, err := readConfig(getenv)
	if err != nil {
		return fmt.Errorf("configuration: %w", err)
	}

	// Two clients, two pools: the ledger bounds its own operations below its
	// pool, and the reads of the catalog must not take its connections.
	var dbs [2]*mongo.Database
	for i := range dbs {
		client, err := mongo.Connect(options.Client().ApplyURI(c.mongoURI).SetAppName("iterion-llm-gateway"))
		if err != nil { // the driver quotes the address, which holds a password
			return errors.New("configuration: ITERION_LLM_GATEWAY_MONGO_URI is not an address the MongoDB driver can read")
		}
		defer func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = client.Disconnect(ctx)
		}()
		dbs[i] = client.Database(c.db)
	}
	store, err := ledger.NewMongo(ctx, dbs[0], ledger.MongoOptions{Strict: c.strict, Log: log})
	if err != nil {
		return err
	}
	if err := store.KeepZone(ctx, c.location); err != nil {
		return err
	}
	led, err := ledger.New(store, ledger.Options{Location: c.location, CallFor: c.callFor + time.Minute, Log: log})
	if err != nil {
		return err
	}
	cat, err := catalog.NewMongo(ctx, dbs[1], catalog.MongoOptions{})
	if err != nil {
		return err
	}

	// A target that overruns must stop on every replica. A user who may write the
	// ledger but not this would show it only on that day. No target has this
	// digest, so the entry suspends nothing.
	if err := cat.Suspend(ctx, catalog.Suspension{ID: strings.Repeat("0", 96), Model: "startup", Attempt: "startup", At: time.Now().UTC().Truncate(time.Millisecond)}); err != nil && !errors.Is(err, catalog.ErrAlone) {
		return fmt.Errorf("record a suspension: %w", err)
	}

	metrics := proxy.NewMetrics()
	metrics.WatchLedger(store.Status)
	g, err := proxy.New(proxy.Options{
		Catalog: cat, Ledger: led, Sealer: c.sealer, Transport: providerTransport(c),
		CallFor: c.callFor, MaxCalls: c.maxCalls, Metrics: metrics, Log: log,
	})
	if err != nil {
		return err
	}

	// The sweeps and the probes go on until the last call is settled.
	work, done := context.WithCancel(context.Background())
	var loops sync.WaitGroup
	loops.Go(func() { store.Run(work) })
	loops.Go(func() { led.Run(work) })
	defer loops.Wait()
	defer done()

	inside := http.NewServeMux()
	inside.Handle("GET /metrics", metrics.Handler())
	inside.HandleFunc("GET /livez", func(http.ResponseWriter, *http.Request) {})
	public := &http.Server{Handler: g.Handler(), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute, MaxHeaderBytes: 64 << 10}
	internal := internalServer(inside, 10*time.Second)
	defer internal.Close()

	// Both ports are taken before either is served: a call is never accepted by
	// a process that is about to give up.
	inner, err := net.Listen("tcp", c.internal)
	if err != nil {
		return err
	}
	outer, err := net.Listen("tcp", c.listen)
	if err != nil {
		_ = inner.Close()
		return err
	}
	failed := make(chan error, 2)
	serve := func(s *http.Server, l net.Listener) {
		if err := s.Serve(l); !errors.Is(err, http.ErrServerClosed) {
			failed <- err
		}
	}
	go serve(internal, boundConnections(inner, 64))
	go serve(public, boundConnections(outer, 4*max(c.maxCalls, 1000)))
	log.Info("gateway: serving on %s, metrics on %s", outer.Addr(), inner.Addr())
	if ready != nil {
		ready(outer.Addr().String(), inner.Addr().String())
	}

	var why error
	select {
	case why = <-failed: // one port is gone, not the calls in progress
	case <-ctx.Done():
	}
	log.Info("gateway: leaving; calls in progress finish first")
	g.Drain()
	time.Sleep(notice)
	// The last call taken may still have to arrive, to be admitted, to last and
	// to be settled.
	last, cancel := context.WithTimeout(context.Background(), c.callFor+3*time.Minute)
	defer cancel()
	return errors.Join(why, public.Shutdown(last), g.Wait(last))
}
