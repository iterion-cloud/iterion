package mfa

// withIdPTrust returns a with a fresh IdPTrust map in which every entry
// next answers true for is replaced by next's value; every other entry is
// copied by value. It never writes through its receiver: Facts holds the
// account by value but this map by reference, so an in-place overlay would
// give a replay's before and after states one map, and the caller's facts
// the last overlaid state instead of the live assessment. RequiredAMR is
// deep-copied, so no slice is shared between the receiver, next's input
// and the result. Credentials, Retained and IdPEvidence stay shared and
// read-only.
func (a Account) withIdPTrust(next func(id string, t IdPTrust) (IdPTrust, bool)) Account {
	if a.IdPTrust == nil {
		return a
	}
	trust := make(map[string]IdPTrust, len(a.IdPTrust))
	for id, t := range a.IdPTrust {
		if replaced, ok := next(id, t.clone()); ok {
			t = replaced
		}
		trust[id] = t.clone()
	}
	a.IdPTrust = trust
	return a
}
