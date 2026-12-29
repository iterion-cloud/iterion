package mfa

import (
	"context"
	"slices"
	"time"
)

// PolicyStore shares the credential transaction and its commit outcome.
// Revision is local to a scope. Sequence orders changes across the hierarchy.
type PolicyStore interface {
	PolicySnapshot(ctx context.Context, keys []string, after int64) (Snapshot, error)
	CommitPolicy(context.Context, Revision) error
	FencePolicy(context.Context, []string) error
	ReadTimeline(context.Context, string) (Timeline, error)
	SaveTimeline(context.Context, Timeline) error
	EraseTimeline(context.Context, string) error
	PurgePolicies(context.Context, []string) error
	DueWarnings(context.Context, time.Time, int) ([]string, error)
	// Sequence reads, in the caller's transaction, the highest sequence
	// allocated to a policy revision or a trust change. Allocators serialize
	// on the counter, so Sequence(tx) ≥ s exactly when the entry with
	// sequence s is visible to the transaction (PE3).
	Sequence(context.Context) (int64, error)
	TrustLog
}
type Revision struct {
	Key        string     `bson:"_id"`
	Scope      Scope      `bson:"scope"`
	Revision   int64      `bson:"revision"`
	Sequence   int64      `bson:"sequence"`
	At         time.Time  `bson:"at"`
	HoldUntil  time.Time  `bson:"hold_until,omitempty"`
	Fields     []string   `bson:"fields,omitempty"`
	Before     PolicySpec `bson:"before"`
	Policy     PolicySpec `bson:"policy"`
	Actor      string     `bson:"actor"`
	Act        string     `bson:"act"`
	Relaxation bool       `bson:"relaxation"`
}
type Snapshot struct {
	Current map[string]Revision
	Changes []Revision
	// Trust lists the unseen trust changes of the account's linked
	// providers, by sequence (TrustChanges after Timeline.Through): Replay
	// merges them with Changes.
	Trust []TrustChange
}

func (s Snapshot) Path(scope Scope) []Layer {
	var layers []Layer
	for _, level := range scope.PolicyPath() {
		entry := s.Current[level.PolicyKey()]
		layers = append(layers, Layer{level, entry.Revision, entry.Policy})
	}
	return layers
}
func (s Snapshot) Effective(scope Scope) PolicySpec { return Resolve(s.Path(scope)).Effective }

type Timeline struct {
	UserID       string        `bson:"_id"`
	Version      int64         `bson:"version"`
	Through      int64         `bson:"through"`
	Levels       []Deadline    `bson:"levels,omitempty"`
	Awards       []Award       `bson:"awards,omitempty"`
	Exemption    ExemptionView `bson:"exemption"`
	ExemptedBy   string        `bson:"exempted_by,omitempty"`
	ExemptionAct string        `bson:"exemption_act,omitempty"`
	Warnings     []Notice      `bson:"warnings,omitempty"`
	NextNotice   time.Time     `bson:"next_notice,omitempty"`
	// Ended keeps, for each level that made a rise, the holds of its latest
	// hold date passed since requirements were armed: a requirement entering
	// force later that they kept met until then has its deadline at that
	// date (ADR-191 §4).
	Ended []Award `bson:"ended,omitempty"`
}
type Notice struct {
	Warning    `bson:",inline"`
	Sent       bool      `bson:"sent"`
	LeaseUntil time.Time `bson:"lease_until,omitempty"`
}

// Deadline belongs to the setting level, never the role or landing.
// A remembered lower debt can bind during a stronger grace.
type Deadline struct {
	// Scope preserves the parent chain after a departure. Failures belong
	// to this deadline only, so a clear discards the remembered roles.
	Scope        Scope     `bson:"scope,omitempty"`
	FailedRoles  []string  `bson:"failed_roles,omitempty"`
	Key          string    `bson:"key"`
	Due          time.Time `bson:"due,omitempty"`
	Failed       Level     `bson:"failed,omitempty"`
	Since        time.Time `bson:"since,omitempty"`
	Lost         Level     `bson:"lost,omitempty"`
	Cleared      time.Time `bson:"cleared,omitempty"`
	PriorDate    time.Time `bson:"prior_date,omitempty"`
	PriorMinimum Level     `bson:"prior_minimum,omitempty"`
	Taken        time.Time `bson:"taken,omitempty"`
	TakenMinimum Level     `bson:"taken_minimum,omitempty"`
}
type Award struct {
	Field   string `bson:"field"`
	Setter  string `bson:"setter"`
	At      string `bson:"at"`
	ID      string `bson:"id"`
	Version int64  `bson:"version"`
	Minimum Level  `bson:"minimum"`
	// Met lists the minimum levels of At's requirements in force at the
	// rise that the credential met in full, never a floor it met below a
	// stronger one: once the hold date passed, the hold counts for these
	// only (ADR-191 §4; the model's rise met set).
	Met   []Level   `bson:"met,omitempty"`
	Until time.Time `bson:"until"`
}

func (t Timeline) Clone() Timeline {
	t.Levels = slices.Clone(t.Levels)
	for i := range t.Levels {
		t.Levels[i].FailedRoles = slices.Clone(t.Levels[i].FailedRoles)
	}
	t.Awards = cloneAwards(t.Awards)
	t.Ended = cloneAwards(t.Ended)
	t.Warnings = slices.Clone(t.Warnings)
	return t
}

func cloneAwards(awards []Award) []Award {
	awards = slices.Clone(awards)
	for i := range awards {
		awards[i].Met = slices.Clone(awards[i].Met)
	}
	return awards
}
func (r Revision) clone() Revision {
	r.Policy = r.Policy.deepCopy()
	r.Before = r.Before.deepCopy()
	r.Fields = slices.Clone(r.Fields)
	return r
}
func copyPtr[T any](p *T) *T {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func (p PolicySpec) deepCopy() PolicySpec {
	p = p.Clone()
	for k, r := range p.Roles {
		r.Required = copyPtr(r.Required)
		p.Roles[k] = r
	}
	for k, c := range p.Categories {
		c.MaxAgeSeconds = copyPtr(c.MaxAgeSeconds)
		p.Categories[k] = c
	}
	p.Primaries = slices.Clone(p.Primaries)
	p.Methods = slices.Clone(p.Methods)
	p.Classes = slices.Clone(p.Classes)
	p.Algorithms = slices.Clone(p.Algorithms)
	p.PasswordlessClasses = slices.Clone(p.PasswordlessClasses)
	p.PasswordlessAlgorithms = slices.Clone(p.PasswordlessAlgorithms)
	p.TOTPAlgorithms = slices.Clone(p.TOTPAlgorithms)
	p.Broken = slices.Clone(p.Broken)
	p.ProviderClasses = cloneReopens(p.ProviderClasses)
	p.FloorSeconds = copyPtr(p.FloorSeconds)
	p.GraceSeconds = copyPtr(p.GraceSeconds)
	p.RememberSeconds = copyPtr(p.RememberSeconds)
	p.RequirePQTransport = copyPtr(p.RequirePQTransport)
	return p
}
