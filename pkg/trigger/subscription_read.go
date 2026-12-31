package trigger

import "github.com/iterion-cloud/iterion/pkg/store"

// SubscriptionForRead is sub as a read surface hands it out: LastRunError, a
// copy of the launched run's Error, read through
// store.WithoutCredentialIdentities. A copy stamped by a runner that named a
// capped key, or restored from a backup, still carries the key's fingerprint;
// the row carries no credential stamp to judge a reader by, so no reader is
// shown it (the run's snapshot is where an administrator of the run's
// credentials reads it). sub is a value: the caller's row is untouched.
//
// The mask is a function the views call, not a MarshalJSON: Subscription is
// embedded in the subscription journal's rows (filestore.go), whose encoding
// must keep the stored text, and in answer types that would inherit the
// method and lose their own fields.
func SubscriptionForRead(sub Subscription) Subscription {
	sub.LastRunError = store.WithoutCredentialIdentities(sub.LastRunError)
	return sub
}

// SubscriptionsForRead is SubscriptionForRead over a list. It returns a fresh
// slice and never edits the caller's.
func SubscriptionsForRead(subs []Subscription) []Subscription {
	if subs == nil {
		return nil
	}
	out := make([]Subscription, len(subs))
	for i, sub := range subs {
		out[i] = SubscriptionForRead(sub)
	}
	return out
}
