package proxy

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/iterion-cloud/iterion/pkg/llmgateway/catalog"
	"github.com/iterion-cloud/iterion/pkg/llmgateway/ledger"
)

// scope is the kind of a holder. Its id stays inside: a client learns which
// budget blocks, not how the platform names it.
func scope(h ledger.HolderID) string {
	kind, _, _ := strings.Cut(string(h), ":")
	return kind
}

var scopeNames = map[string]string{
	"global": "platform's budget", "org": "organization's budget", "team": "team's budget",
	"member": "member's budget", "key": "key's budget",
}

func scopeName(h ledger.HolderID) string {
	if name, ok := scopeNames[scope(h)]; ok {
		return name
	}
	return "budget"
}

// euroString writes an amount in euros, exactly.
func euroString(m ledger.Micros) string {
	sign := ""
	if m < 0 {
		sign, m = "-", -m
	}
	s := strings.TrimRight(fmt.Sprintf("%d.%06d", m/1e6, m%1e6), "0")
	if i := strings.IndexByte(s, '.'); len(s)-i < 3 {
		s += strings.Repeat("0", 3-(len(s)-i))
	}
	return sign + s
}

func euros(m ledger.Micros) float64 { return float64(m) / 1e6 }

func answer(w http.ResponseWriter, v any) {
	b, err := json.Marshal(v)
	if err != nil { // strings, numbers and times always marshal
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(b)
}

type modelEntry struct {
	ID              string   `json:"id"`
	Object          string   `json:"object"`
	Created         int64    `json:"created"`
	OwnedBy         string   `json:"owned_by"`
	ContextWindow   int      `json:"context_window"`
	MaxOutputTokens int      `json:"max_output_tokens"`
	Efforts         []string `json:"reasoning_efforts,omitempty"`
	Images          bool     `json:"image_input"`
}

// models lists what the key may call, as things stand.
func (g *Gateway) models(w http.ResponseWriter, r *http.Request) {
	key, prob := g.authenticate(r)
	if prob != nil {
		g.refuse(w, prob)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), g.listWithin)
	defer cancel()
	holders := key.Holders()
	accounts, prob := g.accounts(ctx, holders)
	if prob != nil {
		g.refuse(w, prob)
		return
	}
	// A read goes to its end whatever becomes of its caller: a client that comes
	// and goes must not cost the database its connections.
	var all []catalog.Model
	err := ctx.Err()
	if err == nil {
		all, err = g.opt.Catalog.Models(ctx)
	}
	if err != nil {
		g.refuse(w, g.unavailable("list the models", err))
		return
	}
	list := []modelEntry{}
	for _, m := range all {
		if ctx.Err() != nil {
			g.refuse(w, g.unavailable("list the models", ctx.Err()))
			return
		}
		if !allowed(m.Name, holders, accounts) {
			continue
		}
		t, _, prob := g.serves(ctx, m, key)
		if prob != nil {
			if prob.Code == "gateway_unavailable" {
				g.refuse(w, prob)
				return
			}
			continue
		}
		list = append(list, modelEntry{
			ID: m.Name, Object: "model", OwnedBy: "iterion", ContextWindow: t.Window, MaxOutputTokens: t.MaxOutput,
			Efforts: t.Efforts, Images: t.Images == catalog.ImagesInWindow,
		})
	}
	answer(w, map[string]any{"object": "list", "data": list})
}

// accounts reads the holders of a key, and refuses one whose access is closed:
// it reads nothing more of the gateway than it could call.
func (g *Gateway) accounts(ctx context.Context, holders []ledger.HolderID) (map[ledger.HolderID]ledger.Account, *Problem) {
	accounts, err := g.opt.Ledger.Accounts(ctx, holders...)
	if err != nil {
		return nil, g.unavailable("read the budgets of a key", err)
	}
	for _, h := range holders {
		if accounts[h].Closed() {
			return nil, accessClosed()
		}
	}
	return accounts, nil
}

// allowed is whether somebody opened every holder, and each admits the model.
func allowed(model string, holders []ledger.HolderID, accounts map[ledger.HolderID]ledger.Account) bool {
	for _, h := range holders {
		if a := accounts[h]; !a.Opened() || !a.Admits(model) {
			return false
		}
	}
	return true
}

type windowEntry struct {
	Period string `json:"period"`
	// Limit and Available are null when the period has no limit.
	Limit     *string    `json:"limit"`
	Spent     string     `json:"spent"`
	Held      string     `json:"held"`
	Available *string    `json:"available"`
	ResetsAt  *time.Time `json:"resets_at"`
}

type quotaEntry struct {
	Quota    string    `json:"quota"`
	Limit    int64     `json:"limit"`
	Used     int64     `json:"used"`
	ResetsAt time.Time `json:"resets_at"`
}

type holderEntry struct {
	Scope   string        `json:"scope"`
	Paused  bool          `json:"paused"`
	Windows []windowEntry `json:"windows"`
	Quotas  []quotaEntry  `json:"quotas"`
}

// usage tells a key what it spent and may still spend, and its member the same.
// What the team, the organization and the platform spend is not a key's to read.
func (g *Gateway) usage(w http.ResponseWriter, r *http.Request) {
	key, prob := g.authenticate(r)
	if prob != nil {
		g.refuse(w, prob)
		return
	}
	accounts, prob := g.accounts(r.Context(), key.Holders())
	if prob != nil {
		g.refuse(w, prob)
		return
	}
	own := slices.DeleteFunc(key.Holders(), func(h ledger.HolderID) bool { return scope(h) != "key" && scope(h) != "member" })
	out := []holderEntry{}
	for _, h := range own {
		_, paused := accounts[h].Stops[ledger.StopPaused]
		e := holderEntry{Scope: scope(h), Paused: paused, Windows: []windowEntry{}, Quotas: []quotaEntry{}}
		for _, s := range accounts[h].Windows {
			we := windowEntry{Period: string(s.Period), Spent: euroString(s.Spent), Held: euroString(s.Held)}
			if s.Limited {
				limit, available := euroString(s.Limit), euroString(s.Available())
				we.Limit, we.Available = &limit, &available
			}
			if !s.ResetsAt.IsZero() {
				at := s.ResetsAt.UTC()
				we.ResetsAt = &at
			}
			e.Windows = append(e.Windows, we)
		}
		for _, p := range accounts[h].Paces {
			e.Quotas = append(e.Quotas, quotaEntry{Quota: string(p.Quota), Limit: p.Most, Used: p.Made, ResetsAt: p.ResetsAt.UTC()})
		}
		out = append(out, e)
	}
	answer(w, map[string]any{"object": "usage", "currency": "EUR", "budgets": out})
}
