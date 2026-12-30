package mfa

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/idpbind"
)

// TrustCause names the act behind a TrustChange.
type TrustCause string

const (
	TrustCauseFlagOn      TrustCause = "flag_on"
	TrustCauseFlagOff     TrustCause = "flag_off"
	TrustCauseRequiredAMR TrustCause = "required_amr"
	TrustCauseFamily      TrustCause = "family"
	TrustCauseRepoint     TrustCause = "repoint"
	TrustCauseRebind      TrustCause = "rebind"
	TrustCauseVoid        TrustCause = "void"
	TrustCauseDelete      TrustCause = "delete"
	TrustCausePurge       TrustCause = "purge"
)

// TrustState is a trust record's eligibility projection: what an account's
// timeline replays. An absent record projects to the zero state. The
// stored binding itself is kept, not its digest, so a replayed state's
// transport is its own.
type TrustState struct {
	Standing    bool            `bson:"standing"`
	Binding     idpbind.Binding `bson:"binding,omitempty"`
	Epoch       int64           `bson:"epoch,omitempty"`
	Family      Family          `bson:"family,omitempty"`
	RequiredAMR [][]string      `bson:"required_amr,omitempty"`
}

// State is r's eligibility projection: Standing is Stood, the amr sets are
// canonical, so a nil and an empty required_amr project alike.
func (r ProviderTrust) State() TrustState {
	if !r.Exists() {
		return TrustState{}
	}
	return TrustState{Standing: r.Stood(), Binding: r.Binding, Epoch: r.Epoch, Family: r.Family, RequiredAMR: CanonicalRequiredAMR(r.RequiredAMR)}
}

// Equal compares two projections, the amr sets as sets of sets.
func (s TrustState) Equal(o TrustState) bool {
	return s.Standing == o.Standing && s.Binding == o.Binding && s.Epoch == o.Epoch && s.Family == o.Family &&
		SameRequiredAMR(s.RequiredAMR, o.RequiredAMR)
}

// SameRequiredAMR compares two required_amr as sets of sets.
func SameRequiredAMR(a, b [][]string) bool {
	return slices.EqualFunc(CanonicalRequiredAMR(a), CanonicalRequiredAMR(b), slices.Equal[[]string])
}

// CanonicalRequiredAMR sorts and deduplicates each alternative set, then the sets.
// No sets reads nil.
func CanonicalRequiredAMR(amr [][]string) [][]string {
	if len(amr) == 0 {
		return nil
	}
	out := make([][]string, len(amr))
	for i, set := range amr {
		set = slices.Clone(set)
		slices.Sort(set)
		out[i] = slices.Compact(set)
	}
	slices.SortFunc(out, func(a, b []string) int { return slices.CompareFunc(a, b, strings.Compare) })
	return slices.CompactFunc(out, slices.Equal[[]string])
}

// TrustChange is one dated change of a trust record's eligibility
// projection. It shares its sequence with policy revisions, so the two
// replay in one total order. It carries no account data.
//
// Invariants: I-T1 an entry exists exactly when its record write
// committed; I-T2 per key, an entry's Before is the previous entry's After
// and the last After is the record's State.
type TrustChange struct {
	Sequence int64       `bson:"_id"`
	Key      ProviderKey `bson:"key"`
	At       time.Time   `bson:"at"`
	Before   TrustState  `bson:"before"`
	After    TrustState  `bson:"after"`
	Cause    TrustCause  `bson:"cause"`
}

func (c TrustChange) clone() TrustChange {
	c.Before.RequiredAMR = cloneAMR(c.Before.RequiredAMR)
	c.After.RequiredAMR = cloneAMR(c.After.RequiredAMR)
	return c
}

// TrustLog appends and reads the trust-change log. The policy store is
// the log: its sequence counter orders both.
type TrustLog interface {
	// CommitTrustChange allocates the change's sequence and appends it in
	// the caller's transaction, fencing TrustFenceKey(key).
	CommitTrustChange(context.Context, TrustChange) (int64, error)
	// TrustChanges reads the changes of keys with a sequence above after,
	// in sequence order.
	TrustChanges(ctx context.Context, keys []ProviderKey, after int64) ([]TrustChange, error)
}

// TrustFenceKey is the policy fence a trust change touches, so a timeline
// drain serializes with a trust change as it does with a policy revision.
func TrustFenceKey(key ProviderKey) string { return "trust:" + string(key) }
