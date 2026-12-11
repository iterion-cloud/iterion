package cloudsched

import "github.com/iterion-cloud/iterion/pkg/store"

// ScheduleForRead is sb as a read surface hands it out: LastRunError, a copy
// of the last run's Error, read through store.WithoutCredentialIdentities. A
// copy stamped by a runner that named a capped key, or restored from a
// backup, still carries the key's fingerprint; the row carries no credential
// stamp to judge a reader by, so no reader is shown it (the run's snapshot is
// where an administrator of the run's credentials reads it). sb is a value:
// the caller's row is untouched.
func ScheduleForRead(sb ScheduledBot) ScheduledBot {
	sb.LastRunError = store.WithoutCredentialIdentities(sb.LastRunError)
	return sb
}

// SchedulesForRead is ScheduleForRead over a list. It returns a fresh slice
// and never edits the caller's.
func SchedulesForRead(rows []ScheduledBot) []ScheduledBot {
	if rows == nil {
		return nil
	}
	out := make([]ScheduledBot, len(rows))
	for i, sb := range rows {
		out[i] = ScheduleForRead(sb)
	}
	return out
}
