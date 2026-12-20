package delegate

// RelayUsage is a single model call's charge, recorded on the launcher even
// if the sandbox runner disconnects before receiving the decision. Cache
// classes are disjoint from Input. Thinking is already included in Output.
type RelayUsage struct {
	Input, Output, CacheRead, CacheWrite, Thinking int
	UnreportedCalls                                int
}
