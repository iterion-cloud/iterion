package migrate_test

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/migrate"
	"github.com/iterion-cloud/iterion/pkg/migrate/migratetest"
	"github.com/iterion-cloud/iterion/pkg/queue"
	"github.com/iterion-cloud/iterion/pkg/store"
)

const recordsCapability = "mfa-records-v1"

func compatibleFleet() []queue.FleetMember {
	return []queue.FleetMember{{Role: queue.FleetRoleServer, Instance: "server", Capabilities: []string{recordsCapability}}}
}

type fleetProbe struct {
	members        []queue.FleetMember
	err            error
	watches, reads int
	during, after  []queue.FleetMember
}

func (f *fleetProbe) FleetMembers(context.Context) ([]queue.FleetMember, error) {
	f.reads++
	return f.members, f.err
}

func (f *fleetProbe) WatchFleet(_ context.Context, d time.Duration, check func([]queue.FleetMember) error) error {
	f.watches++
	if d != 10*time.Minute {
		return errors.New("wrong skew watch")
	}
	if err := check(f.members); err != nil {
		return err
	}
	if f.during != nil {
		if err := check(f.during); err != nil {
			return err
		}
	}
	if f.after != nil {
		f.members = f.after
	}
	return nil
}

// The first claim takes a unique, immutable snapshot. The hook sees the
// entry it will claim, and the apply sees the acknowledged post-image.
type guardedStep struct {
	fixedCensus
	fail  bool
	saves int
	seen  migrate.Entry
}

func (*guardedStep) Requirements() migrate.Requirements {
	return migrate.Requirements{ExplicitOnly: true, FleetGuard: true, StableCohort: true, Capabilities: []string{recordsCapability}}
}
func (s *guardedStep) PreApply(ctx context.Context, dst migrate.Target) (string, error) {
	if dst.Claim.ClaimSnapshot != "" {
		return dst.Claim.ClaimSnapshot, nil
	}
	s.saves++
	return migrate.SaveRoles(ctx, dst, []string{"before"})
}
func (s *guardedStep) Apply(_ context.Context, dst migrate.Target, _ int64) (int64, error) {
	s.seen = dst.Claim
	if s.fail {
		return 0, errors.New("interrupted")
	}
	return 0, nil
}

func fleetRun(t *testing.T) (*migrate.Runner, *guardedStep, *fleetProbe) {
	t.Helper()
	env := migratetest.FSBackend{}.New(t)
	f := &fleetProbe{members: compatibleFleet()}
	s := &guardedStep{fixedCensus: fixedCensus{c: migrate.Census{Fingerprint: "first", Count: 1}}}
	reg, err := migrate.NewRegistry(s)
	if err != nil {
		t.Fatal(err)
	}
	return &migrate.Runner{Ledger: env.Ledger, Handles: env.Handles.WithFleet(f), Registry: reg,
		Actor: "test", Capabilities: migrate.NewCapabilities(recordsCapability), Now: func() time.Time { return time.Unix(1, 0) }}, s, f
}

func TestExplicitOnlyStepsStayVisibleToTheFloor(t *testing.T) {
	r, s, f := fleetRun(t)
	ctx := t.Context()
	census, err := r.Census(ctx, nil)
	if err != nil || len(census) != 0 {
		t.Fatalf("unnamed census = %v, %v", census, err)
	}
	for _, resume := range []bool{false, true} {
		reports, err := r.Apply(ctx, nil, migrate.ApplyOptions{Resume: resume})
		if err != nil || len(reports) != 0 {
			t.Fatalf("unnamed apply = %v, %v", reports, err)
		}
	}
	verify, err := r.Verify(ctx, nil)
	if err != nil || len(verify) != 0 {
		t.Fatalf("unnamed verify = %v, %v", verify, err)
	}
	if entries, err := r.Ledger.Entries(ctx); err != nil || len(entries) != 0 || f.reads != 0 || f.watches != 0 || len(r.Registry.Steps()) != 1 {
		t.Fatal("default run touched the registry or hid the step from the boot floor")
	}
	ids := []string{s.ID()}
	if _, err := r.Census(ctx, ids); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Apply(ctx, ids, migrate.ApplyOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := migrate.EnforceFloor(ctx, r.Ledger, r.Registry, nil, false, nil); !errors.Is(err, migrate.ErrFloor) {
		t.Fatalf("incompatible binary passed boot floor: %v", err)
	}
}

func TestFleetCensusAndClaimRefuseBeforeWriting(t *testing.T) {
	for _, tc := range []struct {
		name    string
		members []queue.FleetMember
		err     error
	}{
		{"unreachable", compatibleFleet(), errors.New("unavailable")},
		{"empty", []queue.FleetMember{}, nil},
		{"runner only", []queue.FleetMember{{Role: queue.FleetRoleRunner, Capabilities: []string{recordsCapability}}}, nil},
		{"W172/older server", append(compatibleFleet(), queue.FleetMember{Role: queue.FleetRoleServer}), nil},
		{"draining runner", append(compatibleFleet(), queue.FleetMember{Role: queue.FleetRoleRunner, Draining: true, Capabilities: []string{"other"}}), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, s, f := fleetRun(t)
			ctx := t.Context()
			ids := []string{s.ID()}
			f.members, f.err = tc.members, tc.err
			if _, err := r.Census(ctx, ids); err == nil {
				t.Fatal("census accepted incomplete fleet")
			}
			if _, ok, err := r.Ledger.Entry(ctx, s.ID()); ok || err != nil {
				t.Fatal("refusal recorded a census")
			}
			f.members, f.err = compatibleFleet(), nil
			if _, err := r.Census(ctx, ids); err != nil {
				t.Fatal(err)
			}
			if f.watches != 0 {
				t.Fatal("census ran a skew watch")
			}
			f.during = tc.members
			if tc.err != nil {
				r.Handles.WithFleet(nil)
			}
			if _, err := r.Apply(ctx, ids, migrate.ApplyOptions{}); !errors.Is(err, migrate.ErrPreApplyRefused) {
				t.Fatalf("claim = %v, want refusal before the swap", err)
			}
			e, ok, err := r.Ledger.Entry(ctx, s.ID())
			if err != nil || !ok || e.Apply != nil || e.Revision != 1 || s.saves != 0 {
				t.Fatal("failed watch left a claim or snapshot")
			}
		})
	}
}

func TestW196FleetLateArrivalsAreReportedTogether(t *testing.T) {
	r, s, f := fleetRun(t)
	ctx := t.Context()
	ids := []string{s.ID()}
	if _, err := r.Census(ctx, ids); err != nil {
		t.Fatal(err)
	}
	f.after = append(compatibleFleet(), queue.FleetMember{Role: queue.FleetRoleServer, Instance: "late-server"},
		queue.FleetMember{Role: queue.FleetRoleRunner, Instance: "late-runner"})
	reports, err := r.Apply(ctx, ids, migrate.ApplyOptions{})
	if err != nil || len(reports) != 1 || reports[0].Outcome != migrate.OutcomeApplied || f.watches != 1 {
		t.Fatalf("apply = %v %v", reports, err)
	}
	notes := strings.Join(reports[0].Notes, " ")
	if !strings.Contains(notes, "late-server") || !strings.Contains(notes, "late-runner") {
		t.Fatalf("late members absent from notes %q", notes)
	}
}

func TestStableCohortResumeKeepsFirstClaim(t *testing.T) {
	r, s, f := fleetRun(t)
	ctx := t.Context()
	ids := []string{s.ID()}
	s.fail = true
	if _, err := r.Census(ctx, ids); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Apply(ctx, ids, migrate.ApplyOptions{}); err == nil {
		t.Fatal("expected interruption")
	}
	e, _, err := r.Ledger.Entry(ctx, s.ID())
	if err != nil || e.Apply == nil || s.seen.Apply == nil || s.seen.Apply.ClaimAcknowledgedAt.IsZero() ||
		!s.seen.FirstApplyAt().Equal(e.FirstApplyAt()) || e.FirstApplyAt().Equal(time.Unix(1, 0)) || e.ClaimSnapshot == "" {
		t.Fatal("apply did not receive the stored and acknowledged claim")
	}
	resume := migrate.ApplyOptions{Resume: true}
	s.c.Count++
	s.c.Fingerprint = "moved"
	if _, err := r.Apply(ctx, ids, resume); !errors.Is(err, migrate.ErrSnapshotMoved) {
		t.Fatalf("changed fingerprint = %v", err)
	}
	s.c.Fingerprint = "first"
	if _, err := r.Apply(ctx, ids, resume); !errors.Is(err, migrate.ErrCountMismatch) {
		t.Fatalf("changed count = %v", err)
	}
	s.c.Count--
	f.members = nil
	if _, err := r.Apply(ctx, ids, resume); !errors.Is(err, migrate.ErrPreApplyRefused) {
		t.Fatalf("acknowledged resume skipped the fleet check: %v", err)
	}
	if curr, _, err := r.Ledger.Entry(ctx, s.ID()); err != nil || curr.Revision != e.Revision {
		t.Fatal("a refused resume moved the ledger")
	}
	f.members = compatibleFleet()
	for range migrate.HistoryFailuresKept {
		if _, err := r.Apply(ctx, ids, resume); err == nil {
			t.Fatal("expected interruption")
		}
	}
	s.fail = false
	if _, err := r.Apply(ctx, ids, resume); err != nil {
		t.Fatal(err)
	}
	if f.watches != 1 {
		t.Fatalf("acknowledged resume repeated the watch %d times", f.watches)
	}
	if _, err := r.Census(ctx, ids); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Apply(ctx, ids, migrate.ApplyOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Verify(ctx, ids); err != nil {
		t.Fatal(err)
	}
	curr, _, err := r.Ledger.Entry(ctx, s.ID())
	if err != nil || curr.FailuresDropped != 1 || curr.ClaimSnapshot != e.ClaimSnapshot || !curr.FirstApplyAt().Equal(e.FirstApplyAt()) || s.saves != 1 || f.watches != 2 {
		t.Fatal("failure cap, re-census or re-apply replaced the claim or its snapshot")
	}
	roles, err := migrate.LoadFileRoles(r.Handles.Source(), curr.ClaimSnapshot)
	if err != nil || !roles["before"] || len(roles) != 1 {
		t.Fatalf("winning snapshot unavailable: %v", err)
	}
}

func TestUnacknowledgedClaimRepeatsTheWatchBeforeResume(t *testing.T) {
	r, s, f := fleetRun(t)
	ctx := t.Context()
	ids := []string{s.ID()}
	l := &swapCounter{FSLedger: r.Ledger.(*migrate.FSLedger)}
	r.Ledger = l
	if _, err := r.Census(ctx, ids); err != nil {
		t.Fatal(err)
	}
	l.failAt.Store(3)
	if _, err := r.Apply(ctx, ids, migrate.ApplyOptions{}); !errors.Is(err, migrate.ErrLedgerUnacknowledged) {
		t.Fatalf("acknowledgement = %v", err)
	}
	f.during = []queue.FleetMember{}
	if _, err := r.Apply(ctx, ids, migrate.ApplyOptions{Resume: true}); !errors.Is(err, migrate.ErrPreApplyRefused) || f.watches != 2 {
		t.Fatalf("resume = %v after %d watches", err, f.watches)
	}
	if l.n.Load() != 3 || s.saves != 1 {
		t.Fatal("a failed watch took the claim or replaced the snapshot")
	}
}

func TestW400ReclaimInterruptedBeforeAcknowledgement(t *testing.T) {
	r, s, _ := fleetRun(t)
	l := &swapCounter{FSLedger: r.Ledger.(*migrate.FSLedger)}
	r.Ledger = l
	ids := []string{s.ID()}
	ctx := t.Context()
	if _, err := r.Census(ctx, ids); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Apply(ctx, ids, migrate.ApplyOptions{}); err != nil {
		t.Fatal(err)
	}
	first, _, err := l.Entry(ctx, s.ID())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Census(ctx, ids); err != nil {
		t.Fatal(err)
	}
	l.failAt.Store(l.n.Load() + 2)
	if _, err = r.Apply(ctx, ids, migrate.ApplyOptions{}); !errors.Is(err, migrate.ErrLedgerUnacknowledged) {
		t.Fatalf("unexpected reclaim: %v", err)
	}
	after, _, err := l.Entry(ctx, s.ID())
	if err != nil || after.State != migrate.StateApplying || after.Apply == nil || !after.Apply.ClaimAcknowledgedAt.IsZero() || after.ClaimSnapshot != first.ClaimSnapshot || !after.FirstApplyAt().Equal(first.FirstApplyAt()) {
		t.Fatal("unacknowledged reclaim did not preserve the prior epoch")
	}
}

// exactMember is a live process advertising the epoch's capabilities and,
// with token, the exact-births token after them, as presence publishes it.
func exactMember(role, instance string, token bool) queue.FleetMember {
	caps := []string{recordsCapability}
	if token {
		caps = append(caps, store.ExactBirthsToken)
	}
	return queue.FleetMember{Role: role, Instance: instance, Capabilities: caps}
}

// refusalNames requires a refusal that names the member and the token, and
// no member that carries it.
func refusalNames(t *testing.T, err error, member string, carriers ...string) {
	t.Helper()
	if err == nil {
		t.Fatalf("the exact-births barrier accepted a fleet where %s does not advertise %s", member, store.ExactBirthsToken)
	}
	msg := err.Error()
	if !strings.Contains(msg, strconv.Quote(member)) || !strings.Contains(msg, store.ExactBirthsToken) {
		t.Fatalf("refusal %q does not name %s and %s", msg, member, store.ExactBirthsToken)
	}
	for _, c := range carriers {
		if strings.Contains(msg, strconv.Quote(c)) {
			t.Fatalf("refusal %q names %s, which advertises %s", msg, c, store.ExactBirthsToken)
		}
	}
}

// W1: a member with the epoch's capabilities but without the token is
// refused, and named, whatever its role.
func TestExactBirthsBarrierRefusesAndNamesAMemberWithoutTheToken(t *testing.T) {
	for _, tc := range []struct {
		name, missing string
		members       []queue.FleetMember
	}{
		{"runner", "runner-old", []queue.FleetMember{
			exactMember(queue.FleetRoleServer, "server-new", true),
			exactMember(queue.FleetRoleRunner, "runner-old", false),
		}},
		{"server", "server-old", []queue.FleetMember{
			exactMember(queue.FleetRoleServer, "server-new", true),
			exactMember(queue.FleetRoleServer, "server-old", false),
			exactMember(queue.FleetRoleRunner, "runner-new", true),
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fleetProbe{members: tc.members}
			refusalNames(t, migrate.CheckExactBirthsFleet(t.Context(), f), tc.missing, "server-new", "runner-new")
			if f.reads != 1 {
				t.Fatalf("the barrier read the registry %d times, want once", f.reads)
			}
		})
	}
}

// W2: an unreadable registry is a refusal that carries the read's error,
// never a pass, however complete the fleet it would have listed.
func TestExactBirthsBarrierRefusesAnUnreadableRegistry(t *testing.T) {
	cause := errors.New("fleet registry unreachable")
	f := &fleetProbe{err: cause, members: []queue.FleetMember{
		exactMember(queue.FleetRoleServer, "server-new", true),
		exactMember(queue.FleetRoleRunner, "runner-new", true),
	}}
	err := migrate.CheckExactBirthsFleet(t.Context(), f)
	if !errors.Is(err, cause) {
		t.Fatalf("barrier over an unreadable registry = %v, want a refusal wrapping %q", err, cause)
	}
	if err := migrate.CheckExactBirthsFleet(t.Context(), nil); err == nil {
		t.Fatal("the barrier passed without a registry reader")
	}
}

// W3: the barrier counts every member the engine floor leaves out: a
// draining runner and a runner below the publishers' epoch still hold runs.
func TestExactBirthsBarrierCountsDrainingAndOldEpochMembers(t *testing.T) {
	server := exactMember(queue.FleetRoleServer, "server-new", true)
	server.Epoch = 5
	draining := exactMember(queue.FleetRoleRunner, "runner-draining", false)
	draining.Epoch, draining.Draining = 5, true
	fenced := exactMember(queue.FleetRoleRunner, "runner-fenced", false)
	fenced.Epoch = 4
	for _, tc := range []struct {
		name   string
		member queue.FleetMember
	}{
		{"draining runner", draining},
		{"old-epoch runner", fenced},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fleetProbe{members: []queue.FleetMember{server, tc.member}}
			refusalNames(t, migrate.CheckExactBirthsFleet(t.Context(), f), tc.member.Instance, server.Instance)
		})
	}
}

// W4: a fleet whose every member advertises the token passes, draining and
// old-epoch runners included, from one read of a registry that could also be
// watched and is not; a fleet with no live server does not.
func TestExactBirthsBarrierAcceptsAFleetThatAdvertisesTheToken(t *testing.T) {
	server := exactMember(queue.FleetRoleServer, "server-new", true)
	server.Epoch = 5
	runner := exactMember(queue.FleetRoleRunner, "runner-new", true)
	runner.Epoch = 5
	draining := exactMember(queue.FleetRoleRunner, "runner-draining", true)
	draining.Epoch, draining.Draining = 5, true
	fenced := exactMember(queue.FleetRoleRunner, "runner-fenced", true)
	fenced.Epoch = 4
	f := &fleetProbe{members: []queue.FleetMember{server, runner, draining, fenced}}
	if err := migrate.CheckExactBirthsFleet(t.Context(), f); err != nil {
		t.Fatalf("the barrier refused a fleet that advertises %s everywhere: %v", store.ExactBirthsToken, err)
	}
	if f.reads != 1 || f.watches != 0 {
		t.Fatalf("the barrier read the registry %d times and watched it %d times, want one read and no watch", f.reads, f.watches)
	}
	for _, members := range [][]queue.FleetMember{{}, {runner, draining}} {
		err := migrate.CheckExactBirthsFleet(t.Context(), &fleetProbe{members: members})
		if err == nil || !strings.Contains(err.Error(), "no live server") {
			t.Fatalf("barrier over %d members and no server = %v, want the no-live-server refusal", len(members), err)
		}
	}
}
