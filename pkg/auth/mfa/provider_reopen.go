package mfa

import (
	"cmp"
	"errors"
	"fmt"
	"net/url"
	"slices"
)

// ErrReopenRefusedProvider refuses to reopen a class for Google, GitHub or
// a GitHub team gate, whose proofs never count as multi-factor (ADR-191 §6).
var ErrReopenRefusedProvider = errors.New("mfa: no signature class reopens for this identity provider")

// ProviderReopen reopens refused signature classes for one provider's ID
// tokens (ADR-191 §5), bound to the observed binding it was judged on: the
// provider's key, its bound issuer and its epoch. A re-point, a void or a
// rebind moves the epoch, so the reopen stops counting without a write.
// It is a field of the platform policy alone. Its keys name the providers
// of every org, so the resolved policy a tenant reads never carries it.
type ProviderReopen struct {
	Key     ProviderKey `json:"key" bson:"key"`
	Issuer  string      `json:"issuer" bson:"issuer"`
	Epoch   int64       `json:"epoch" bson:"epoch"`
	Classes []Class     `json:"classes" bson:"classes"`
}

// Binds reports whether the reopen names the provider key at this bound
// issuer and epoch: the one reopen term the evaluation (signatureAccepted)
// and the trust observers share.
func (r ProviderReopen) Binds(key ProviderKey, issuer string, epoch int64) bool {
	return r.Key == key && r.Issuer == issuer && r.Epoch == epoch
}

func (r ProviderReopen) clone() ProviderReopen {
	r.Classes = slices.Clone(r.Classes)
	return r
}

func cloneReopens(in []ProviderReopen) []ProviderReopen {
	if in == nil {
		return nil
	}
	out := make([]ProviderReopen, len(in))
	for i, r := range in {
		out[i] = r.clone()
	}
	return out
}

// reopenNarrowed reports whether after withdraws a class before reopened
// for a binding: a reopen gone, or one of its classes dropped. A withdrawal
// acts at once (EligibilityLoss); a reopen added or widened narrows
// nothing.
func reopenNarrowed(before, after PolicySpec) bool {
	for _, r := range before.ProviderClasses {
		for _, c := range r.Classes {
			if !slices.ContainsFunc(after.ProviderClasses, func(a ProviderReopen) bool {
				return a.Binds(r.Key, r.Issuer, r.Epoch) && slices.Contains(a.Classes, c)
			}) {
				return true
			}
		}
	}
	return false
}

// ReopenWidens lists the providers next reopens a class for that before did
// not at the same binding: the ones whose own proofs never authorize it.
func ReopenWidens(before, next []ProviderReopen) []ProviderReopen {
	var out []ProviderReopen
	for _, r := range next {
		if slices.ContainsFunc(r.Classes, func(c Class) bool {
			return !slices.ContainsFunc(before, func(b ProviderReopen) bool {
				return b.Binds(r.Key, r.Issuer, r.Epoch) && slices.Contains(b.Classes, c)
			})
		}) {
			out = append(out, r.clone())
		}
	}
	return out
}

// reopenable are the classes a reopen may name: the ones the default
// refuses. The others count without one.
var reopenable = []Class{ClassClassical256, ClassEdDSA, ClassLegacy}

// validateReopens judges the shape of a platform document's reopens. What
// they bind to is the trust record's to say, in the write's transaction. A
// class this binary does not know stays where held reopens it, for the same
// provider under the same binding.
func validateReopens(list, held []ProviderReopen) error {
	for i, r := range list {
		if _, _, _, ok := r.Key.Parse(); !ok {
			return fmt.Errorf("provider_classes: %q names no provider", r.Key)
		}
		if i > 0 && cmp.Compare(list[i-1].Key, r.Key) >= 0 {
			return fmt.Errorf("provider_classes: keys sorted, each once")
		}
		if u, err := url.Parse(r.Issuer); err != nil || u.Scheme == "" || u.Host == "" {
			return fmt.Errorf("provider_classes: %s names no issuer URL", r.Key)
		}
		var kept []Class
		if j := slices.IndexFunc(held, func(h ProviderReopen) bool { return h.Binds(r.Key, r.Issuer, r.Epoch) }); j >= 0 {
			kept = held[j].Classes
		}
		if len(r.Classes) == 0 || !slices.IsSorted(r.Classes) || len(slices.Compact(slices.Clone(r.Classes))) != len(r.Classes) ||
			slices.ContainsFunc(r.Classes, func(c Class) bool { return !slices.Contains(reopenable, c) && !slices.Contains(kept, c) }) {
			return fmt.Errorf("provider_classes: %s reopens classes among %v, sorted, each once", r.Key, reopenable)
		}
		if decisionTwo(IdPTrust{Key: r.Key, Issuer: r.Issuer}) {
			return fmt.Errorf("%w: %s", ErrReopenRefusedProvider, r.Key)
		}
	}
	return nil
}
