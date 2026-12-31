package auth

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
	"github.com/iterion-cloud/iterion/pkg/mail"
)

// Never use a real transport in this suite. A blocked send also proves
// that another pod can acquire a store transaction while SMTP is busy.
type warningMailbox struct {
	mu       sync.Mutex
	messages []mail.Message
	disabled bool
	send     func(context.Context) error
}

func (m *warningMailbox) Enabled() bool { return !m.disabled }
func (m *warningMailbox) Send(ctx context.Context, msg mail.Message) error {
	if credentialtx.InTransaction(ctx) {
		return errors.New("SMTP inside credential transaction")
	}
	m.mu.Lock()
	m.messages = append(m.messages, msg)
	m.mu.Unlock()
	if m.send != nil {
		return m.send(ctx)
	}
	return nil
}
func (m *warningMailbox) sent() []mail.Message {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.messages)
}

type warningFixture struct {
	*testing.T
	a, b       *Service
	owner      identity.User
	scope      mfa.Scope
	row        PATSnapshot
	box        *warningMailbox
	now        time.Time
	known      bool
	listErr    error
	afterLease func()
}

func newWarningFixture(t *testing.T) *warningFixture {
	t.Helper()
	a := bootService(t, "", false)
	b := newTestServiceOn(t, a.store, a.sessions)
	var err error
	b.records, err = NewRecords(a.records.store, a.records.acts.ring.(mfa.KeyRing), a.records.acts, a.records.backfill, mfa.Options{})
	if err != nil {
		t.Fatal(err)
	}
	return warningFixtureOn(t, a, b)
}

func warningFixtureOn(t *testing.T, s, b *Service) *warningFixture {
	t.Helper()
	ctx := t.Context()
	now, err := s.sessions.Now(ctx)
	if err != nil {
		t.Fatal("reading test clock")
	}
	f := &warningFixture{T: t, a: s, b: b, scope: mfa.ScopeForTeam("", "policy-destination"), box: &warningMailbox{}, known: true, now: now}
	if mem, ok := s.sessions.(*MemorySessionStore); ok {
		mem.SetClock(func() time.Time { return f.now })
	}
	p := &identity.AccountProvenance{StandIn: mfa.Anchors{}}
	p.SetPassword("unused", mfa.Credential{ID: "password", Version: 1, Level: mfa.AAL1, Method: mfa.KindPassword, Anchors: mfa.Anchors{}}, f.now)
	f.owner, err = s.store.CreateUser(ctx, identity.User{ID: "policy-owner", Name: "fixture-owner", Email: "owner@example.test", Status: identity.UserStatusActive, PasswordHash: "unused", Provenance: p, DefaultTeamID: f.scope.TeamID})
	if err != nil {
		t.Fatal(err)
	}
	for i, id := range []string{f.scope.TeamID, "other-team"} {
		if _, err = s.store.CreateTeam(ctx, identity.Team{ID: id, Slug: id, Name: id}); err != nil {
			t.Fatal(err)
		}
		if err = s.store.UpsertMembership(ctx, identity.Membership{UserID: f.owner.ID, TeamID: id, Role: identity.RoleMember, JoinedAt: f.now.Add(time.Duration(i) * time.Minute)}); err != nil {
			t.Fatal(err)
		}
	}
	assurance := mfa.LegacyAssurance(mfa.Anchors{})
	f.row = PATSnapshot{ID: "private-entry", UserID: f.owner.ID, TeamID: f.scope.TeamID, Usable: true, Assurance: &assurance, Stamp: identity.StampProvenance(f.now, "pat", f.owner.ID, "private-entry")}
	at := f.now.Add(-time.Hour)
	for _, pod := range []*Service{f.a, f.b} {
		pod.mailer = f.box
		pod.now = func() time.Time { return f.now }
		if err := pod.ArmRecords(ctx, at, map[string]bool{}); err != nil {
			t.Fatal(err)
		}
		pod.SetEnforcementObserver(func() (time.Time, time.Time, bool) { return at, at, f.known })
		pod.SetPATLister(func(tx context.Context, id string, _ time.Time) ([]PATSnapshot, error) {
			if id != f.owner.ID {
				return nil, errors.New("wrong owner")
			}
			if f.afterLease != nil {
				action := f.afterLease
				f.afterLease = nil
				credentialtx.AfterCommit(tx, action)
			}
			return []PATSnapshot{f.row}, f.listErr
		})
	}
	f.rule(true)
	return f
}

func (f *warningFixture) rule(required bool) {
	f.Helper()
	key := f.scope.PolicyKey()
	err := f.a.records.acts.runner.Run(f.Context(), func(tx context.Context) error {
		snap, err := f.a.records.store.PolicySnapshot(tx, []string{key}, -1)
		if err != nil {
			return err
		}
		old := snap.Current[key]
		next := mfa.PolicySpec{Roles: map[string]mfa.RoleRule{"team:member": {Required: &required, Minimum: mfa.AAL2}}}
		return f.a.records.store.CommitPolicy(tx, mfa.Revision{Key: key, Scope: f.scope, At: f.now, Before: old.Policy, Policy: next, Revision: old.Revision + 1})
	})
	if err != nil {
		f.Fatal("setting policy fixture")
	}
}

func (f *warningFixture) read() mfa.Timeline {
	f.Helper()
	timeline, err := f.a.records.store.ReadTimeline(f.Context(), f.owner.ID)
	if err != nil {
		f.Fatal("timeline read failed")
	}
	return timeline
}

func (f *warningFixture) update(edit func(*mfa.Timeline)) {
	f.Helper()
	if err := f.b.records.acts.runner.Run(f.Context(), func(tx context.Context) error {
		row, err := f.b.records.store.ReadTimeline(tx, f.owner.ID)
		if err != nil {
			return err
		}
		edit(&row)
		return f.b.records.store.SaveTimeline(tx, row)
	}); err != nil {
		f.Fatal("timeline update failed")
	}
}

func (f *warningFixture) discover(pod *Service) time.Time {
	f.Helper()
	var info mfa.Guidance
	if err := pod.policyRead(f.Context(), func(tx context.Context) error {
		u, a, err := pod.facts(tx, f.owner)
		if err != nil {
			return err
		}
		info, err = pod.resolvePolicy(tx, u, &mfa.Request{Account: a, Scope: f.scope})
		return err
	}); err != nil {
		f.Fatal("interactive policy read failed")
	}
	if len(info.Warnings) != 1 || info.Warnings[0].Scope != f.scope.PolicyKey() {
		f.Fatal("expected one warning for the current setter")
	}
	return info.Warnings[0].Deadline
}

func (f *warningFixture) send(pod *Service, want int) {
	f.Helper()
	if err := pod.sendWarnings(f.Context()); err != nil {
		f.Fatal("delivery failed")
	}
	if got := len(f.box.sent()); got != want {
		f.Fatalf("sent %d notices, want %d", got, want)
	}
}

func TestMongoPolicyWarnings(t *testing.T) {
	a, b, _, _ := mongoActPods(t)
	f := warningFixtureOn(t, a, b)
	due := f.discover(f.a)
	if !f.discover(f.b).Equal(due) {
		t.Fatal("second pod observed a different deadline")
	}
	failed := errors.New("ambiguous response")
	f.box.send = func(context.Context) error {
		f.box.send = nil
		f.send(f.b, 1)
		return failed
	}
	if err := f.a.sendWarnings(t.Context()); !errors.Is(err, failed) {
		t.Fatal("ambiguous send not reported")
	}
	f.box.send = nil
	f.send(f.b, 1)
	row := f.read()
	if len(row.Warnings) != 1 || row.Warnings[0].Sent || !row.NextNotice.After(f.now) {
		t.Fatal("missing durable work lease")
	}
	// Expire the lease in the store without changing either pod's clock.
	f.update(func(row *mfa.Timeline) {
		row.Warnings[0].LeaseUntil = f.now
		row.Reschedule(f.now)
	})
	f.send(f.b, 2)
	f.discover(f.a)
	f.send(f.a, 2)
	sent := f.box.sent()
	if sent[0].MessageID != sent[1].MessageID || !f.read().NextNotice.IsZero() {
		t.Fatal("lease recovery lost the original delivery id or receipt")
	}
}

func TestPolicyWarnings(t *testing.T) {
	t.Run("first-future-date", func(t *testing.T) {
		f := newWarningFixture(t)
		due := f.discover(f.a)
		first := f.read()
		if !due.Equal(f.now.Add(7*24*time.Hour)) || len(first.Warnings) != 1 || !first.NextNotice.Equal(f.now) || len(f.box.sent()) != 0 {
			t.Fatal("future warning was lost or sent before commit")
		}
		if !f.discover(f.b).Equal(due) || f.read().Version != first.Version {
			t.Fatal("duplicate interactive observation rewrote pending warning")
		}
		f.send(f.b, 1)
		f.discover(f.a)
		f.send(f.a, 1)
		msg := f.box.sent()[0]
		if msg.To != f.owner.Email || !strings.Contains(msg.TextBody, due.UTC().Format("2 January 2006 at 15:04:05 UTC")) || msg.MessageID == "" {
			t.Fatal("missing recipient, due date or retry id")
		}
		for _, private := range []string{f.row.ID, f.owner.ID, f.owner.Email, f.owner.Name, f.scope.TeamID, f.owner.PasswordHash} {
			if strings.Contains(msg.TextBody+msg.HTMLBody+msg.Subject+msg.MessageID, private) {
				t.Fatal("private account or credential data in warning")
			}
		}
		if n := f.read(); !n.NextNotice.IsZero() || len(n.Warnings) != 1 || !n.Warnings[0].Sent {
			t.Fatal("missing durable receipt")
		}
	})
	t.Run("earlier-date-taken-back", func(t *testing.T) {
		f := newWarningFixture(t)
		due := f.discover(f.a)
		f.send(f.a, 1)
		earlier := due.Add(-time.Hour)
		f.update(func(row *mfa.Timeline) {
			for i, d := range row.Levels {
				if d.Key == f.scope.PolicyKey() {
					row.Levels[i].PriorDate = earlier
					row.Levels[i].PriorMinimum = mfa.AAL2
					row.Levels[i].Cleared = f.now.Add(-time.Hour)
				}
			}
		})
		if !f.discover(f.b).Equal(earlier) {
			t.Fatal("earlier binding date missed")
		}
		f.send(f.b, 2)
		f.send(f.a, 2)
		sent := f.box.sent()
		if sent[0].MessageID == sent[1].MessageID || !strings.Contains(sent[1].TextBody, earlier.Format("2 January 2006 at 15:04:05 UTC")) {
			t.Fatal("earlier warning did not supersede the old one")
		}
	})
	t.Run("before-and-after-lease", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			edit func(*warningFixture)
		}{
			{"revoked", func(f *warningFixture) { f.row.Usable = false }},
			{"standing", func(f *warningFixture) { f.row.Floor++ }},
			{"expiring-before", func(f *warningFixture) {
				before := f.read().Warnings[0].Deadline.Add(-time.Second)
				f.row.Expires = &before
			}},
			{"different-owner", func(f *warningFixture) { f.row.UserID = "other" }},
			{"different-pin", func(f *warningFixture) { f.row.TeamID = "other-team" }},
			{"default-moved", func(f *warningFixture) {
				v := "other-team"
				if _, err := f.a.store.PatchUser(f.Context(), f.owner.ID, identity.UserPatch{DefaultTeamID: &v}); err != nil {
					f.Fatal(err)
				}
			}},
			{"disabled", func(f *warningFixture) {
				v := identity.UserStatusDisabled
				if _, err := f.a.store.PatchUser(f.Context(), f.owner.ID, identity.UserPatch{Status: &v}); err != nil {
					f.Fatal(err)
				}
			}},
			{"expired", func(f *warningFixture) { f.now = f.now.Add(7 * 24 * time.Hour) }},
			{"cured", func(f *warningFixture) { f.rule(false) }},
			{"exempt", func(f *warningFixture) {
				f.update(func(row *mfa.Timeline) { row.Exemption.ExpiresAt = f.now.Add(time.Hour) })
			}},
			{"erased", func(f *warningFixture) {
				if err := f.b.records.acts.runner.Run(f.Context(), func(tx context.Context) error { return f.b.records.store.EraseTimeline(tx, f.owner.ID) }); err != nil {
					f.Fatal(err)
				}
			}},
		} {
			for _, phase := range []string{"before", "after"} {
				t.Run(tc.name+"/"+phase, func(t *testing.T) {
					f := newWarningFixture(t)
					if tc.name == "default-moved" {
						f.row.TeamID = ""
					}
					f.discover(f.a)
					if len(f.read().Warnings) != 1 {
						t.Fatal("fixture did not establish the at-risk notice")
					}
					if phase == "before" {
						tc.edit(f)
					} else {
						f.afterLease = func() { tc.edit(f) }
					}
					f.send(f.b, 0)
					if f.afterLease != nil {
						t.Fatal("lease callback missed")
					}
					if !f.read().NextNotice.IsZero() {
						t.Fatal("stale notice still scheduled")
					}
				})
			}
		}
	})
	t.Run("recipient-changed-after-lease", func(t *testing.T) {
		f := newWarningFixture(t)
		f.discover(f.a)
		email := "updated@example.test"
		f.afterLease = func() {
			if _, err := f.a.store.PatchUser(t.Context(), f.owner.ID, identity.UserPatch{IfEmail: &f.owner.Email, Email: &email}); err != nil {
				t.Fatal("address update failed")
			}
		}
		f.send(f.b, 0)
		f.send(f.a, 1)
		if f.box.sent()[0].To != email {
			t.Fatal("warning used an outdated recipient")
		}
	})
	t.Run("aborted-scheduling", func(t *testing.T) {
		f := newWarningFixture(t)
		abort := errors.New("abort after scheduling")
		err := f.a.records.acts.runner.Run(t.Context(), func(tx context.Context) error {
			u, a, err := f.a.facts(tx, f.owner)
			if err != nil {
				return err
			}
			if _, err = f.a.resolvePolicy(tx, u, &mfa.Request{Account: a, Scope: f.scope}); err != nil {
				return err
			}
			row, err := f.a.records.store.ReadTimeline(tx, u.ID)
			if err != nil || len(row.Warnings) != 1 {
				return errors.New("no provisional warning")
			}
			return abort
		})
		if !errors.Is(err, abort) || len(f.read().Warnings) != 0 {
			t.Fatal("warning escaped a failed act")
		}
		f.send(f.b, 0)
	})
	t.Run("receipt-cannot-consume-replacement", func(t *testing.T) {
		f := newWarningFixture(t)
		due := f.discover(f.a)
		earlier := due.Add(-time.Hour)
		f.box.send = func(context.Context) error {
			f.update(func(row *mfa.Timeline) {
				for i, d := range row.Levels {
					if d.Key == f.scope.PolicyKey() {
						row.Levels[i].PriorDate = earlier
						row.Levels[i].PriorMinimum = mfa.AAL2
						row.Levels[i].Cleared = f.now.Add(-time.Hour)
					}
				}
			})
			f.discover(f.b)
			return nil
		}
		f.send(f.a, 1)
		row := f.read()
		if len(row.Warnings) != 1 || row.Warnings[0].Sent || !row.Warnings[0].Deadline.Equal(earlier) {
			t.Fatal("stale receipt settled a different date")
		}
		f.box.send = nil
		f.send(f.b, 2)
	})
	t.Run("mail-disabled-and-observer-unknown", func(t *testing.T) {
		f := newWarningFixture(t)
		f.box.disabled = true
		f.discover(f.a)
		f.send(f.a, 0)
		f.known = false
		f.box.disabled = false
		f.send(f.b, 0)
		f.known = true
		f.send(f.a, 1)
	})
	t.Run("lookups-do-not-block-admission", func(t *testing.T) {
		f := newWarningFixture(t)
		f.listErr = errors.New("unavailable")
		f.discover(f.a)
		if err := f.b.sendWarnings(t.Context()); err == nil || len(f.box.sent()) > 0 {
			t.Fatal("lookup failure not surfaced by worker")
		}
		f.listErr = nil
		f.send(f.b, 1)
	})
	t.Run("two-pods-and-retry", func(t *testing.T) {
		f := newWarningFixture(t)
		f.discover(f.a)
		started := make(chan struct{})
		finish := make(chan struct{})
		failed := errors.New("ambiguous response")
		f.box.send = func(ctx context.Context) error {
			close(started)
			select {
			case <-finish:
				return failed
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		done := make(chan error, 1)
		go func() { done <- f.a.sendWarnings(t.Context()) }()
		select {
		case <-started:
		case <-done:
			t.Fatal("first dispatcher never reached SMTP")
		case <-t.Context().Done():
			t.Fatal("timeout")
		}
		f.send(f.b, 1)
		close(finish)
		if err := <-done; !errors.Is(err, failed) {
			t.Fatal("ambiguous send not reported")
		}
		f.box.send = nil
		f.send(f.b, 1)
		f.now = f.read().Warnings[0].LeaseUntil
		f.send(f.b, 2)
		f.send(f.a, 2)
		sent := f.box.sent()
		if sent[0].MessageID != sent[1].MessageID {
			t.Fatal("retry changed delivery id")
		}
	})
	t.Run("same-setter-distinct-dates", func(t *testing.T) {
		var row mfa.Timeline
		now := time.Unix(1, 0)
		early := mfa.Warning{Scope: "platform", Deadline: now.Add(time.Hour), Minimum: mfa.AAL2}
		later := mfa.Warning{Scope: "platform", Deadline: now.Add(2 * time.Hour), Minimum: mfa.PhishingResistant}
		row.Schedule([]mfa.Warning{later, early, later, early}, now)
		if len(row.Warnings) != 2 || !row.NextNotice.Equal(now) {
			t.Fatal("distinct dates for one setter lost or duplicated")
		}
		for i := range row.Warnings {
			row.Warnings[i].Sent = true
		}
		changed := early
		changed.Deadline = now.Add(30 * time.Minute)
		row.Schedule([]mfa.Warning{changed, later, early}, now)
		if len(row.Warnings) != 3 || !row.NextNotice.Equal(now) {
			t.Fatal("a new date dropped a receipt or reused it")
		}
		row.Schedule([]mfa.Warning{early, later}, early.Deadline)
		if len(row.Warnings) != 1 || !row.Warnings[0].Sent || !row.NextNotice.IsZero() {
			t.Fatal("replayed or retained an expired notice")
		}
	})
	t.Run("immediate-and-past", func(t *testing.T) {
		for _, offset := range []time.Duration{0, -time.Millisecond} {
			var row mfa.Timeline
			now := time.Unix(1, 0)
			row.Schedule([]mfa.Warning{{Scope: "platform", Deadline: now.Add(offset)}}, now)
			if len(row.Warnings) > 0 || !row.NextNotice.IsZero() {
				t.Fatal("immediate or past notice scheduled")
			}
		}
	})
	t.Run("pin-wins-and-at-risk-only", func(t *testing.T) {
		f := newWarningFixture(t)
		f.row.TeamID = "other-team"
		f.discover(f.a)
		if len(f.read().Warnings) != 0 {
			t.Fatal("different pin incorrectly considered at risk")
		}
		f.row.TeamID = f.scope.TeamID
		f.discover(f.b)
		if !slices.ContainsFunc(f.read().Warnings, func(n mfa.Notice) bool { return n.Scope == f.scope.PolicyKey() }) {
			t.Fatal("later exposure was missed")
		}
		f.send(f.a, 1)
	})
}
