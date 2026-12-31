package mfa

import "slices"

// ProviderReopen reopens refused signature classes for one provider's ID
// tokens (ADR-191 §5), bound to the observed binding it was judged on: the
// provider's key, its bound issuer and its epoch. A re-point, a void or a
// rebind moves the epoch, so the reopen stops counting without a write.
// It is a field of the platform policy; until the reopen write path ships,
// a policy edit that names one is refused (provider_classes_unsupported).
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
