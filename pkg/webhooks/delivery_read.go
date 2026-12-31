package webhooks

import "github.com/iterion-cloud/iterion/pkg/store"

// DeliveryForRead is d as a read surface hands it out: LastRunError, a copy
// of the launched run's Error, read through store.WithoutCredentialIdentities.
// A copy stamped by a runner that named a capped key, or restored from a
// backup, still carries the key's fingerprint, and a delivery's row outlives
// its run (nothing stamps it again once that run settled); the row carries no
// credential stamp to judge a reader by, so no reader is shown it (the run's snapshot is where an administrator of the run's credentials
// reads it). d is a value: the caller's row is untouched.
func DeliveryForRead(d Delivery) Delivery {
	d.LastRunError = store.WithoutCredentialIdentities(d.LastRunError)
	return d
}

// DeliveriesForRead is DeliveryForRead over a list. It returns a fresh slice
// and never edits the caller's.
func DeliveriesForRead(rows []Delivery) []Delivery {
	if rows == nil {
		return nil
	}
	out := make([]Delivery, len(rows))
	for i, d := range rows {
		out[i] = DeliveryForRead(d)
	}
	return out
}
