package server

import "github.com/iterion-cloud/iterion/pkg/platformcfg"

// Warnings are a derived response field; the stored registry and its shape
// remain unchanged, including a nil record's null response.
func runnerPoolRegistryView(r *platformcfg.RunnerPools, actID string) any {
	if r == nil {
		return nil
	}
	return struct {
		*platformcfg.RunnerPools
		Warnings []platformcfg.PoolHostWarning `json:"warnings,omitempty"`
		ActID    string                        `json:"act_id,omitempty"`
	}{r, r.HostWarnings(), actID}
}
