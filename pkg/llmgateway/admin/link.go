package admin

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"time"

	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/iterion-cloud/iterion/pkg/llmgateway/catalog"
	"github.com/iterion-cloud/iterion/pkg/llmgateway/ledger"
	"github.com/iterion-cloud/iterion/pkg/llmgateway/proxy"
	"github.com/iterion-cloud/iterion/pkg/llmgateway/usage"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/pricefeed"
	"github.com/iterion-cloud/iterion/pkg/secure/seal"
)

var (
	// ErrNotConfigured means a gateway was connected to this iterion once, and
	// that this process does not know where it is.
	ErrNotConfigured = errors.New("this iterion has an LLM gateway, and ITERION_LLM_GATEWAY_ADMIN_MONGO_URI is not set here")
	// ErrUnreachable means the gateway's database could not be opened yet.
	ErrUnreachable = errors.New("the LLM gateway's database could not be opened")
)

const (
	// openWithin bounds one attempt to open the gateway's database, and
	// reachWithin what a caller waits for one that succeeds.
	openWithin  = 20 * time.Second
	reachWithin = 5 * time.Second
	// retryMost is the longest wait between two attempts.
	retryMost = 30 * time.Second
)

// Installation remembers in iterion's database that an LLM gateway was connected
// to it. From then on nothing that has an access ends in iterion without the
// gateway, whatever becomes of the configuration.
type Installation interface {
	Installed(ctx context.Context) (bool, error)
	// Install returns once the mark can no more be lost, and Remove once it is
	// gone.
	Install(ctx context.Context) error
	Remove(ctx context.Context) error
}

// LinkOptions say where the gateway is.
type LinkOptions struct {
	// URI is the gateway's database under iterion's own user, empty when this
	// process has none.
	URI, DB string
	// Zone is the time zone the gateway counts its budgets in.
	Zone string
	// Sealer has the gateway's own sealing keys: it opens the providers' keys that
	// are sealed here.
	Sealer seal.Sealer
	// AllowPrivateProviders is the gateway's own setting: a provider at a private
	// address.
	AllowPrivateProviders bool
	// PublicURL is where the clients reach the gateway, without /v1. It is told with
	// the keys, and empty when nobody set it.
	PublicURL    string
	Directory    Directory
	Installation Installation
	Feeds        pricefeed.ConfigStore
	Log          *iterlog.Logger
}

// Link is what iterion's process holds of the gateway. iterion runs without it
// until one is connected for the first time.
type Link struct {
	installation Installation
	log          *iterlog.Logger
	baseURL      string
	// open connects once; keep then runs until its context ends. It is nil when
	// no gateway is configured.
	open func(ctx context.Context) (a *Admin, keep func(context.Context), err error)

	ready chan struct{} // closed once admin is set
	admin *Admin

	mu  sync.Mutex
	why error // the last attempt's failure

	seen Orphans // one reconciliation at a time
}

// NewLink reads the options, and connects nothing: Run does.
func NewLink(o LinkOptions) (*Link, error) {
	l := &Link{installation: o.Installation, log: o.Log, ready: make(chan struct{}), seen: Orphans{}, why: errors.New("no attempt ended yet")}
	if o.URI == "" {
		return l, nil
	}
	if o.Zone == "" {
		return nil, errors.New("ITERION_LLM_GATEWAY_ADMIN_TIMEZONE is required, the one of the gateway, for example Europe/Paris")
	}
	if o.Sealer == nil {
		return nil, errors.New("ITERION_LLM_GATEWAY_ADMIN_SECRETS_KEY is required, the gateway's own sealing key")
	}
	base, err := clientBaseURL(o.PublicURL)
	if err != nil {
		return nil, fmt.Errorf("ITERION_LLM_GATEWAY_ADMIN_PUBLIC_URL %w", err)
	}
	l.baseURL = base
	zone, err := time.LoadLocation(o.Zone)
	if err != nil {
		return nil, fmt.Errorf("ITERION_LLM_GATEWAY_ADMIN_TIMEZONE: %w", err)
	}
	client, err := mongo.Connect(options.Client().ApplyURI(o.URI).SetAppName("iterion-llm-gateway-admin"))
	if err != nil { // the driver quotes the address, which holds a password
		return nil, errors.New("ITERION_LLM_GATEWAY_ADMIN_MONGO_URI is not an address the MongoDB driver can read")
	}
	l.open = func(ctx context.Context) (*Admin, func(context.Context), error) {
		a, store, err := open(ctx, client.Database(o.DB), zone, o.AllowPrivateProviders, o.Log)
		if err != nil {
			return nil, nil, err
		}
		a.Directory, a.Installation, a.Feeds, a.Log = o.Directory, o.Installation, o.Feeds, o.Log
		a.Sealer, a.Transport = o.Sealer, proxy.Transport(o.AllowPrivateProviders)
		return a, func(ctx context.Context) {
			store.Run(ctx)
			a.trials.Wait() // each writes how it ended
			ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			_ = client.Disconnect(ctx)
		}, nil
	}
	return l, nil
}

// clientBaseURL is what a client of the gateway takes as its base URL, for the
// address the gateway is published at. The clients send their keys there, so it is
// in clear on this machine only.
func clientBaseURL(public string) (string, error) {
	if public == "" {
		return "", nil
	}
	u, err := url.Parse(public)
	if err != nil || u.Scheme != "https" && u.Scheme != "http" || u.Hostname() == "" || u.User != nil || strings.ContainsAny(public, "?#") {
		return "", errors.New("is not the address of the gateway, for example https://llm.example.org")
	}
	if ip, _ := netip.ParseAddr(u.Hostname()); u.Scheme == "http" && u.Hostname() != "localhost" && !ip.IsLoopback() {
		return "", errors.New("must be https: the clients send their keys there")
	}
	return strings.TrimRight(strings.TrimSuffix(strings.TrimRight(public, "/"), "/v1"), "/") + "/v1", nil
}

// Configured reports whether this process knows where the gateway is.
func (l *Link) Configured() bool { return l.open != nil }

// BaseURL is what a client of the gateway takes as its base URL, empty when
// nobody told this process.
func (l *Link) BaseURL() string { return l.baseURL }

// open opens the gateway's database for the administration. It lets no call
// through and never sweeps: the gateway does both.
func open(ctx context.Context, db *mongo.Database, zone *time.Location, private bool, log *iterlog.Logger) (*Admin, *ledger.Mongo, error) {
	// Strict: what an administrator decides needs a majority anyway.
	store, err := ledger.NewMongo(ctx, db, ledger.MongoOptions{Strict: true, Log: log})
	if err != nil {
		return nil, nil, err
	}
	if err := store.KeepZone(ctx, zone); err != nil {
		return nil, nil, err
	}
	books, err := ledger.New(store, ledger.Options{Location: zone, Log: log})
	if err != nil {
		return nil, nil, err
	}
	cat, err := catalog.NewMongo(ctx, db, catalog.MongoOptions{AllowPrivateHTTP: private})
	if err != nil {
		return nil, nil, err
	}
	if err := cat.Prepare(ctx); err != nil {
		return nil, nil, err
	}
	spent, err := usage.NewMongo(ctx, db, usage.MongoOptions{Kept: books.Kept(), Zone: zone})
	if err != nil {
		return nil, nil, err
	}
	return &Admin{Catalog: cat, Ledger: store, Books: books, Usage: spent}, store, nil
}

// Run connects to the gateway, as many times as it takes, and keeps what the
// administration needs of it until ctx ends.
func (l *Link) Run(ctx context.Context) {
	if l.open == nil {
		return
	}
	for wait := time.Second; ; wait = min(2*wait, retryMost) {
		keep, err := l.connect(ctx)
		if err == nil {
			l.log.Info("LLM gateway: iterion administers it")
			keep(ctx)
			return
		}
		if ctx.Err() != nil {
			return
		}
		l.mu.Lock()
		l.why = err
		l.mu.Unlock()
		l.log.Error("LLM gateway: %v: %v; once a gateway was connected, no access ends in iterion until it is again", ErrUnreachable, err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

func (l *Link) connect(life context.Context) (func(context.Context), error) {
	ctx, cancel := context.WithTimeout(life, openWithin)
	defer cancel()
	a, keep, err := l.open(ctx)
	if err != nil {
		return nil, err
	}
	// Before anybody can open an access from here.
	if err := l.installation.Install(ctx); err != nil {
		return nil, fmt.Errorf("record it in iterion: %w", err)
	}
	a.life = life
	l.admin = a
	close(l.ready)
	return keep, nil
}

// reach returns the administration, nil when no gateway was ever connected.
func (l *Link) reach(ctx context.Context) (*Admin, error) {
	select {
	case <-l.ready:
		return l.admin, nil
	default:
	}
	ctx, cancel := context.WithTimeout(outside{ctx}, reachWithin)
	defer cancel()
	installed, err := l.installation.Installed(ctx)
	switch {
	case err != nil:
		return nil, fmt.Errorf("read whether this iterion has an LLM gateway: %w", err)
	case !installed:
		return nil, nil
	case l.open == nil:
		return nil, ErrNotConfigured
	}
	select {
	case <-l.ready:
		return l.admin, nil
	case <-ctx.Done():
		l.mu.Lock()
		defer l.mu.Unlock()
		return nil, fmt.Errorf("%w: %w", ErrUnreachable, l.why)
	}
}

// Ending is Admin.Ending. It does nothing while no gateway was ever connected.
func (l *Link) Ending(ctx context.Context, end string, holders []ledger.HolderID, by string) error {
	a, err := l.reach(ctx)
	if a == nil {
		return err
	}
	return a.Ending(ctx, end, holders, by)
}

// Settle is Admin.Settle. It does nothing while no gateway was ever connected.
func (l *Link) Settle(ctx context.Context, end string, holders []ledger.HolderID) error {
	a, err := l.reach(ctx)
	if a == nil {
		return err
	}
	return a.Settle(ctx, end, holders)
}

// PurgeOrg is Admin.PurgeOrg. It does nothing while no gateway was ever
// connected.
func (l *Link) PurgeOrg(ctx context.Context, org string, teams []string) error {
	a, err := l.reach(ctx)
	if a == nil {
		return err
	}
	return a.PurgeOrg(ctx, org, teams)
}

// Reconcile is Admin.Reconcile, one at a time, beside Admin.Count: a slow one does not
// keep the other waiting, nor does its failure.
func (l *Link) Reconcile(ctx context.Context) (Reconciled, error) {
	a, err := l.reach(ctx)
	if a == nil {
		return Reconciled{}, err
	}
	var counting sync.WaitGroup
	var uncounted error
	counting.Go(func() { uncounted = a.Count(ctx) })
	done, err := a.Reconcile(ctx, l.seen)
	counting.Wait()
	return done, errors.Join(err, uncounted)
}

// LinkForTest is a Link to the gateway a, connected, at https://llm.example.org.
func LinkForTest(a *Admin, i Installation) *Link {
	l := &Link{installation: i, log: iterlog.Nop(), baseURL: "https://llm.example.org/v1", ready: make(chan struct{}), seen: Orphans{}, admin: a}
	l.open = func(context.Context) (*Admin, func(context.Context), error) { return a, func(context.Context) {}, nil }
	a.Installation = i
	close(l.ready)
	return l
}
