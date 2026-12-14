// Package epoch is the persistence epoch this binary carries: the ordered
// steps `iterion migrate epoch` runs and the boot floor checks, the census
// items its --census reports, and the capabilities the binary compiles in.
//
// It lives apart from pkg/migrate so a step implemented in its own
// package (pkg/migrate/steps/<name>) can import the migrate seam while
// this list imports the step. In v7.x no step is Boot and none asks for a
// capability: the floor is a no-op on every deployment whose ledger is
// empty or missing, and a step runs only when an operator runs `iterion
// migrate epoch`. The census items are the v8 cut's preflight
// (pkg/migrate/preflight): they read and record nothing, so they leave the
// floor dormant.
package epoch

import (
	"fmt"

	"github.com/iterion-cloud/iterion/pkg/migrate"
	"github.com/iterion-cloud/iterion/pkg/migrate/preflight"
	"github.com/iterion-cloud/iterion/pkg/migrate/steps/dslv8"
)

// steps returns the epoch's steps in apply order. A step joins by being
// appended here; its id never changes once shipped.
func steps() []migrate.Step {
	return []migrate.Step{
		// v8 reads syntax profile 2 only: the stored bot sources are
		// rewritten with iterion fix --to v8 while 7.x reads both (#4216).
		&dslv8.Step{},
	}
}

// censusItems returns the census items --census reports, in report order.
func censusItems() []migrate.CensusItem {
	return preflight.Items()
}

// capabilities returns the capabilities this binary compiles in.
func capabilities() []string {
	return nil
}

// Registry returns the epoch's validated registry: its steps and its
// census items.
func Registry() (*migrate.Registry, error) {
	reg, err := migrate.NewRegistry(steps()...)
	if err != nil {
		return nil, fmt.Errorf("epoch: %w", err)
	}
	reg, err = reg.WithCensusItems(censusItems()...)
	if err != nil {
		return nil, fmt.Errorf("epoch: %w", err)
	}
	return reg, nil
}

// Capabilities returns the capabilities this binary compiles in.
func Capabilities() migrate.Capabilities {
	return migrate.NewCapabilities(capabilities()...)
}
