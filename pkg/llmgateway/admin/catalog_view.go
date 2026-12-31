package admin

import (
	"context"
	"maps"
	"slices"
	"time"

	"github.com/iterion-cloud/iterion/pkg/llmgateway/catalog"
	"github.com/iterion-cloud/iterion/pkg/llmgateway/ledger"
	"github.com/iterion-cloud/iterion/pkg/llmgateway/proxy"
)

// GatewayProviderView is one account at a company that serves models, never its
// key.
type GatewayProviderView struct {
	ID      string `json:"id"`
	Rev     int64  `json:"rev"`
	Name    string `json:"name,omitempty"`
	BaseURL string `json:"base_url"`
	// KeyLast4 are the last characters of its key, absent when it has none.
	KeyLast4 string `json:"key_last4,omitempty"`
	Enabled  bool   `json:"enabled"`
	// AllOrgs is whether it serves every organization, or those of Orgs only.
	AllOrgs bool     `json:"all_orgs"`
	Orgs    []string `json:"orgs"`
	// FailuresUnbilled is the administrator's word that a call it fails costs
	// nothing.
	FailuresUnbilled bool `json:"failures_unbilled"`
}

func ProviderOf(p catalog.Provider) GatewayProviderView {
	return GatewayProviderView{
		ID: p.ID, Rev: p.Rev, Name: p.Name, BaseURL: p.BaseURL, KeyLast4: p.Last4, Enabled: p.Enabled,
		AllOrgs: len(p.Orgs) == 0, Orgs: append([]string{}, p.Orgs...), FailuresUnbilled: p.FailuresUnbilled,
	}
}

// GatewayModelView is one public name and what serves it. Prices are micro-euros
// per million tokens before tax, absent while nobody wrote them.
type GatewayModelView struct {
	Name     string `json:"name"`
	Rev      int64  `json:"rev"`
	Enabled  bool   `json:"enabled"`
	Provider string `json:"provider"`
	// Upstream is the model's id at the provider.
	Upstream  string `json:"upstream"`
	Window    int    `json:"window"`
	MaxOutput int    `json:"max_output"`
	// OutputField is where the provider reads the output cap: max_tokens or
	// max_completion_tokens.
	OutputField      catalog.OutputField `json:"output_field"`
	Efforts          []string            `json:"efforts"`
	Images           bool                `json:"images"`
	AllowanceBase    int                 `json:"allowance_base"`
	AllowancePerItem int                 `json:"allowance_per_item"`
	InputPrice       *ledger.Micros      `json:"input_price,omitempty"`
	CachedPrice      *ledger.Micros      `json:"cached_price,omitempty"`
	OutputPrice      *ledger.Micros      `json:"output_price,omitempty"`
	// Lacks says why it serves nothing, or cannot be turned on: provider_missing,
	// provider_off, price_missing, not_certified, suspended, rate_missing.
	Lacks []string `json:"lacks"`
	// CertifiedAt is when this very target passed its certification.
	CertifiedAt *time.Time `json:"certified_at,omitempty"`
	// SuspendedAt is when a call used more than was held for it.
	SuspendedAt *time.Time `json:"suspended_at,omitempty"`
	// SuspendedBy is that call, and SuspendedTimes how often one was recorded since,
	// itself included. A request to put the model back carries both.
	SuspendedBy    string `json:"suspended_by,omitempty"`
	SuspendedTimes int64  `json:"suspended_times,omitempty"`
	// CertificationCost is the most a certification of it can cost, absent when it
	// passed one, or cannot be certified as it is.
	CertificationCost *ledger.Micros `json:"certification_cost,omitempty"`
	// Uncertifiable is why it cannot be certified as it is.
	Uncertifiable string                    `json:"uncertifiable,omitempty"`
	Certification *GatewayCertificationView `json:"certification,omitempty"`
}

// GatewayCertificationView is the last certification of a model.
type GatewayCertificationView struct {
	// State is running, passed, failed or interrupted. Nothing starts an
	// interrupted one again.
	State string `json:"state"`
	// Current is whether it ran on the model as it is now.
	Current bool `json:"current"`
	// Done of Calls were made, and cost Spent of Most, in micro-euros.
	Done  int           `json:"done"`
	Calls int           `json:"calls"`
	Spent ledger.Micros `json:"spent"`
	Most  ledger.Micros `json:"most"`
	// Why it failed.
	Why       string     `json:"why,omitempty"`
	StartedAt time.Time  `json:"started_at"`
	EndedAt   *time.Time `json:"ended_at,omitempty"`
	By        string     `json:"by,omitempty"`
}

func certificationOf(c catalog.Certification, now time.Time) *GatewayCertificationView {
	v := &GatewayCertificationView{
		State: c.StateAt(now), Done: c.Done, Calls: c.Calls, Spent: c.Spent, Most: c.Most, Why: c.Why, StartedAt: c.Started, By: c.By,
	}
	if !c.Ended.IsZero() {
		v.EndedAt = &c.Ended
	}
	return v
}

// GatewayRateView is how many millionths of a dollar one euro buys. iterion counts
// in dollars, the gateway in euros.
type GatewayRateView struct {
	Rev int64         `json:"rev"`
	USD ledger.Micros `json:"usd"`
	At  *time.Time    `json:"at,omitempty"`
	By  string        `json:"by,omitempty"`
}

func RateOf(r catalog.Rate) GatewayRateView {
	v := GatewayRateView{Rev: r.Rev, USD: r.USD, By: r.By}
	if !r.At.IsZero() {
		v.At = &r.At
	}
	return v
}

type GatewayCatalogView struct {
	Providers []GatewayProviderView `json:"providers"`
	Models    []GatewayModelView    `json:"models"`
	Rate      GatewayRateView       `json:"rate"`
}

// ModelOf is what an administrator wrote of a model.
func ModelOf(m catalog.Model) GatewayModelView {
	t := m.Targets[0]
	return GatewayModelView{
		Name: m.Name, Rev: m.Rev, Enabled: m.Enabled, Provider: t.Provider, Upstream: t.Upstream, Window: t.Window, MaxOutput: t.MaxOutput,
		OutputField: t.Output, Efforts: append([]string{}, t.Efforts...), Images: t.Images == catalog.ImagesInWindow,
		AllowanceBase: t.Allowance.Base, AllowancePerItem: t.Allowance.PerItem,
		InputPrice: t.Prices.Input, CachedPrice: t.Prices.Cached, OutputPrice: t.Prices.Output, Lacks: []string{},
	}
}

func (s shelf) modelOf(m catalog.Model) GatewayModelView {
	v, t := ModelOf(m), m.Targets[0]
	v.Lacks = append(v.Lacks, s.lacks(m)...)
	digest := t.Digest(s.providers[t.Provider].BaseURL)
	if off, there := s.suspended[digest]; there {
		v.SuspendedAt, v.SuspendedBy, v.SuspendedTimes = &off.At, off.Attempt, off.Writes
	}
	if digest != "" && t.Certified == digest {
		v.CertifiedAt = &t.CertifiedAt
	} else if _, most, err := proxy.CertifyCost(t); err == nil {
		v.CertificationCost = &most
	} else {
		v.Uncertifiable = err.Error()
	}
	return v
}

// Shelf is what an administrator sees of the providers and the models.
func (a *Admin) Shelf(ctx context.Context) (GatewayCatalogView, error) {
	s, err := a.shelf(ctx)
	if err != nil {
		return GatewayCatalogView{}, err
	}
	certifications, err := a.Catalog.Certifications(ctx)
	if err != nil {
		return GatewayCatalogView{}, err
	}
	now, err := a.Ledger.Clock()
	if err != nil {
		return GatewayCatalogView{}, err
	}
	last := map[string]catalog.Certification{}
	for _, c := range certifications {
		last[c.Model] = c
	}
	v := GatewayCatalogView{Providers: []GatewayProviderView{}, Models: []GatewayModelView{}, Rate: RateOf(s.rate)}
	for _, id := range slices.Sorted(maps.Keys(s.providers)) {
		v.Providers = append(v.Providers, ProviderOf(s.providers[id]))
	}
	for _, m := range s.models {
		one := s.modelOf(m)
		if c, there := last[m.Name]; there {
			one.Certification = certificationOf(c, now)
			one.Certification.Current = c.Digest == m.Targets[0].Digest(s.providers[m.Targets[0].Provider].BaseURL)
		}
		v.Models = append(v.Models, one)
	}
	return v, nil
}

// The bodies of the requests.

type GatewayProviderRequest struct {
	ID string `json:"id"`
	// Rev is the revision the administrator saw, zero to create it.
	Rev     int64  `json:"rev"`
	Name    string `json:"name,omitempty"`
	BaseURL string `json:"base_url"`
	Enabled bool   `json:"enabled"`
	// AllOrgs or Orgs, one of them: whom it serves is never left unsaid.
	AllOrgs          bool     `json:"all_orgs"`
	Orgs             []string `json:"orgs,omitempty"`
	FailuresUnbilled bool     `json:"failures_unbilled"`
	// Key replaces the provider's key, which no answer shows. Absent, it is kept,
	// unless the address changes: it is bound to it.
	Key string `json:"key,omitempty"`
}

type GatewayModelRequest struct {
	Name string `json:"name"`
	// Rev is the revision the administrator saw, zero to create it.
	Rev              int64               `json:"rev"`
	Provider         string              `json:"provider"`
	Upstream         string              `json:"upstream"`
	Window           int                 `json:"window"`
	MaxOutput        int                 `json:"max_output"`
	OutputField      catalog.OutputField `json:"output_field"`
	Efforts          []string            `json:"efforts,omitempty"`
	Images           bool                `json:"images"`
	AllowanceBase    int                 `json:"allowance_base"`
	AllowancePerItem int                 `json:"allowance_per_item"`
	InputPrice       *ledger.Micros      `json:"input_price,omitempty"`
	CachedPrice      *ledger.Micros      `json:"cached_price,omitempty"`
	OutputPrice      *ledger.Micros      `json:"output_price,omitempty"`
	// Force takes from a name that served what runs under way may count on.
	Force bool `json:"force,omitempty"`
}

type GatewayModelSwitchRequest struct {
	Name    string `json:"name"`
	Rev     int64  `json:"rev"`
	Enabled bool   `json:"enabled"`
}

type GatewayCertifyRequest struct {
	Name string `json:"name"`
	Rev  int64  `json:"rev"`
	// Most is what the certification may cost, in micro-euros. Below what it can
	// cost, nothing is sent.
	Most ledger.Micros `json:"most"`
}

type GatewayUnsuspendRequest struct {
	Name string `json:"name"`
	Rev  int64  `json:"rev"`
	// SuspendedBy and SuspendedTimes are what the administrator saw: a call that
	// used too much since is not forgiven with it.
	SuspendedBy    string `json:"suspended_by"`
	SuspendedTimes int64  `json:"suspended_times"`
}

type GatewayRateRequest struct {
	Rev int64 `json:"rev"`
	// USD is in millionths of a dollar for one euro.
	USD ledger.Micros `json:"usd"`
}
