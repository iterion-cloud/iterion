package admin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/iterion-cloud/iterion/pkg/backend/modelspecs"
	"github.com/iterion-cloud/iterion/pkg/llmgateway/catalog"
	"github.com/iterion-cloud/iterion/pkg/llmgateway/ledger"
)

var (
	// ErrModelOn refuses a change that would leave a model that is on without its
	// certification.
	ErrModelOn = errors.New("gateway administration: a model that is on was certified with this: turn it off first")
	// ErrNarrower refuses to take from a public name what runs under way count on.
	ErrNarrower = errors.New("gateway administration: this name would offer less than it did, and runs under way count on it: give the smaller model another name, or force the change")
	// ErrNotReady refuses to turn on a model that would serve nothing.
	ErrNotReady = errors.New("gateway administration: the model would serve nothing yet")
)

// The reasons a model serves nothing, for ErrNotReady and for the views.
const (
	LacksProvider      = "provider_missing"
	LacksProviderOn    = "provider_off"
	LacksPrice         = "price_missing"
	LacksCertification = "not_certified"
	LacksRate          = "rate_missing"
	Suspended          = "suspended"
)

func (a *Admin) provider(ctx context.Context, id string, rev int64) (catalog.Provider, error) {
	p, err := a.Catalog.Provider(ctx, id)
	switch {
	case rev == 0 && errors.Is(err, catalog.ErrNotFound):
		return catalog.Provider{ID: id}, nil
	case err == nil && p.Rev != rev:
		err = fmt.Errorf("%w: provider %s", catalog.ErrConflict, id)
	}
	return p, err
}

// PutProvider writes a provider at the revision its administrator saw; zero
// creates it.
func (a *Admin) PutProvider(ctx context.Context, r GatewayProviderRequest) error {
	if r.AllOrgs == (len(r.Orgs) > 0) {
		return invalid("say whom the provider serves: all_orgs, or those of orgs")
	}
	p, err := a.provider(ctx, r.ID, r.Rev)
	if err != nil {
		return err
	}
	for _, org := range r.Orgs {
		if slices.Contains(p.Orgs, org) {
			continue
		}
		if s, err := a.Directory.Org(ctx, org); err != nil {
			return err
		} else if s == Gone {
			return invalid("iterion has no organization %q", org)
		}
	}
	was := p.Endpoint()
	p.Name, p.BaseURL, p.Orgs, p.Enabled, p.FailuresUnbilled = r.Name, r.BaseURL, r.Orgs, r.Enabled, r.FailuresUnbilled
	moved := p.Endpoint() != was
	if moved && r.Rev > 0 {
		models, err := a.Catalog.Models(ctx)
		if err != nil {
			return err
		}
		for _, m := range models {
			if m.Enabled && m.Targets[0].Provider == p.ID {
				return fmt.Errorf("%w: %s", ErrModelOn, m.Name)
			}
		}
	}
	switch {
	case r.Key != "":
		if err := p.Seal(a.Sealer, r.Key); err != nil {
			return invalid("%w", err)
		}
	case moved && r.Rev > 0:
		return invalid("the key was given for another address: give it again with this one")
	}
	return a.Catalog.PutProvider(ctx, p)
}

func (a *Admin) model(ctx context.Context, name string, rev int64) (catalog.Model, error) {
	m, err := a.Catalog.Model(ctx, name)
	if err == nil && m.Rev != rev {
		err = fmt.Errorf("%w: model %s", catalog.ErrConflict, name)
	}
	return m, err
}

// PutModel writes a model at the revision its administrator saw; zero creates it,
// off. A model that is on keeps what its certification covers, and only its prices
// change.
func (a *Admin) PutModel(ctx context.Context, r GatewayModelRequest) error {
	m, err := a.model(ctx, r.Name, r.Rev)
	if r.Rev == 0 && errors.Is(err, catalog.ErrNotFound) {
		m, err = catalog.Model{Name: r.Name, Targets: make([]catalog.Target, 1)}, nil
	}
	if err != nil {
		return err
	}
	efforts, err := effortsOf(r.Efforts)
	if err != nil {
		return err
	}
	p, err := a.Catalog.Provider(ctx, r.Provider)
	if errors.Is(err, catalog.ErrNotFound) {
		return invalid("the gateway has no provider %q", r.Provider)
	} else if err != nil {
		return err
	}
	was := m.Targets[0]
	now := catalog.Target{
		Provider: r.Provider, Upstream: r.Upstream, Window: r.Window, MaxOutput: r.MaxOutput, Output: r.OutputField, Efforts: efforts,
		Allowance: catalog.Allowance{Base: r.AllowanceBase, PerItem: r.AllowancePerItem},
		Prices:    catalog.Prices{Input: r.InputPrice, Cached: r.CachedPrice, Output: r.OutputPrice},
		// What was proved of the former target is worth nothing for another one, and
		// when it was says that this name served.
		Certified: was.Certified, CertifiedAt: was.CertifiedAt,
	}
	if r.Images {
		now.Images = catalog.ImagesInWindow
	}
	if m.Enabled {
		if _, priced := now.Prices.Rates(); !priced {
			return invalid("a model that is on has its three prices")
		}
		if now.Provider != was.Provider || now.Digest(p.BaseURL) != was.Digest(p.BaseURL) {
			return fmt.Errorf("%w: %s", ErrModelOn, m.Name)
		}
	}
	if !was.CertifiedAt.IsZero() && !r.Force && narrower(was, now) {
		return ErrNarrower
	}
	m.Targets = []catalog.Target{now}
	if err := a.Catalog.PutModel(ctx, m); err != nil || !m.Enabled {
		return err
	}
	return a.Declare(ctx)
}

// effortsOf reads efforts in iterion's own vocabulary.
func effortsOf(asked []string) ([]string, error) {
	if len(asked) == 0 {
		return nil, nil
	}
	raw, err := json.Marshal(asked)
	if err != nil {
		return nil, invalid("efforts: %w", err)
	}
	known, err := modelspecs.ParseEffortLevels(raw)
	if err != nil {
		return nil, invalid("efforts: %w", err)
	}
	return known, nil
}

// narrower reports whether now offers less than was.
func narrower(was, now catalog.Target) bool {
	return now.Window < was.Window || now.MaxOutput < was.MaxOutput || now.Images == catalog.ImagesRefused && was.Images != catalog.ImagesRefused ||
		slices.ContainsFunc(was.Efforts, func(e string) bool { return !slices.Contains(now.Efforts, e) })
}

// SwitchModel turns a model on or off at the revision its administrator saw. A
// model that is on is one iterion knows the prices of: they are written first.
func (a *Admin) SwitchModel(ctx context.Context, name string, rev int64, on bool) error {
	m, err := a.model(ctx, name, rev)
	if err != nil {
		return err
	}
	if on {
		s, err := a.shelf(ctx)
		if err != nil {
			return err
		}
		if lacks := s.lacks(m); len(lacks) > 0 {
			return fmt.Errorf("%w: %s", ErrNotReady, strings.Join(lacks, ", "))
		}
		if err := a.declare(ctx, name); err != nil {
			return err
		}
	}
	m.Enabled = on
	// What is declared follows what was written, whatever that is.
	return errors.Join(a.Catalog.PutModel(ctx, m), a.Declare(ctx))
}

// Unsuspend puts back in service the target of a model that used more than was
// held for a call, if its administrator saw all that suspended it.
func (a *Admin) Unsuspend(ctx context.Context, r GatewayUnsuspendRequest) error {
	m, err := a.model(ctx, r.Name, r.Rev)
	if err != nil {
		return err
	}
	p, err := a.Catalog.Provider(ctx, m.Targets[0].Provider)
	if err != nil {
		return err
	}
	return a.Catalog.Unsuspend(ctx, catalog.Suspension{ID: m.Targets[0].Digest(p.BaseURL), Attempt: r.SuspendedBy, Writes: r.SuspendedTimes})
}

// PutRate writes how many millionths of a dollar one euro buys, and tells iterion
// the prices again.
func (a *Admin) PutRate(ctx context.Context, rev int64, usd ledger.Micros, by string) error {
	was, err := a.Catalog.Rate(ctx)
	if err != nil {
		return err
	}
	if was.Rev != rev {
		return fmt.Errorf("%w: the rate", catalog.ErrConflict)
	}
	m := a.mark(by)
	if err := a.Catalog.PutRate(ctx, catalog.Rate{Rev: rev, USD: usd, At: m.At, By: m.By}); err != nil {
		return err
	}
	return a.Declare(ctx)
}

// shelf is the whole catalog, its keys aside, read at once.
type shelf struct {
	providers map[string]catalog.Provider
	models    []catalog.Model
	suspended map[string]catalog.Suspension
	rate      catalog.Rate
}

func (a *Admin) shelf(ctx context.Context) (shelf, error) {
	s := shelf{providers: map[string]catalog.Provider{}, suspended: map[string]catalog.Suspension{}}
	providers, err := a.Catalog.Providers(ctx)
	if err != nil {
		return s, err
	}
	for _, p := range providers {
		s.providers[p.ID] = p
	}
	if s.models, err = a.Catalog.Models(ctx); err != nil {
		return s, err
	}
	suspended, err := a.Catalog.Suspensions(ctx)
	if err != nil {
		return s, err
	}
	for _, one := range suspended {
		s.suspended[one.ID] = one
	}
	s.rate, err = a.Catalog.Rate(ctx)
	return s, err
}

// lacks says why m would serve nothing if it were on, or cannot be turned on.
func (s shelf) lacks(m catalog.Model) []string {
	t := m.Targets[0]
	var out []string
	p, there := s.providers[t.Provider]
	switch {
	case !there:
		out = append(out, LacksProvider)
	case !p.Enabled:
		out = append(out, LacksProviderOn)
	}
	if _, priced := t.Prices.Rates(); !priced {
		out = append(out, LacksPrice)
	}
	if digest := t.Digest(p.BaseURL); digest == "" || t.Certified != digest {
		out = append(out, LacksCertification)
	} else if _, off := s.suspended[digest]; off {
		out = append(out, Suspended)
	}
	if s.rate.USD == 0 {
		out = append(out, LacksRate)
	}
	return out
}

// Offer is what the gateway serves, as it was read.
type Offer struct{ shelf }

func (a *Admin) Offer(ctx context.Context) (Offer, error) {
	s, err := a.shelf(ctx)
	return Offer{s}, err
}

// To returns the names an organization's keys may call, their own limits aside.
func (o Offer) To(org string) []string {
	names := []string{}
	for _, m := range o.Through(org) {
		names = append(names, m.Name)
	}
	return names
}

// Through returns the models an organization's keys may call that every one of
// budgets admits. One that nobody opened leaves none out: it will open without a
// list of its own.
func (o Offer) Through(org string, budgets ...ledger.Holder) []GatewayCallable {
	out := []GatewayCallable{}
	for _, m := range o.models {
		t := m.Targets[0]
		p := o.providers[t.Provider]
		if !m.Enabled || len(o.lacks(m)) > 0 || len(p.Orgs) > 0 && !slices.Contains(p.Orgs, org) {
			continue
		}
		if slices.ContainsFunc(budgets, func(h ledger.Holder) bool { return !h.Admits(m.Name) }) {
			continue
		}
		out = append(out, GatewayCallable{Name: m.Name, Window: t.Window, MaxOutput: t.MaxOutput, Images: t.Images != catalog.ImagesRefused})
	}
	return out
}
