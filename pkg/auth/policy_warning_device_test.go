package auth

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
	"github.com/iterion-cloud/iterion/pkg/mail"
)

const (
	deviceWarningOrg   = "policy-device-org"
	deviceWarningOther = "policy-other-org"
	deviceWarningKind  = "agora-device"
)

// deviceWarningFixture is an account in two organisations with a device in the
// first. One of their policies asks for a second factor at the end of the
// default grace.
type deviceWarningFixture struct {
	*testing.T
	a, b       *Service
	owner      identity.User
	box        *warningMailbox
	devices    []DeviceSnapshot
	tokens     []PATSnapshot
	listErr    error
	tokenErr   error
	afterLease func()
}

func newDeviceWarningFixture(t *testing.T, pods atomicPods, asks string) *deviceWarningFixture {
	t.Helper()
	ctx := t.Context()
	f := &deviceWarningFixture{T: t, box: &warningMailbox{}}
	f.a, f.b, _, f.owner = pods(t)
	now := time.Now().UTC().Truncate(time.Millisecond)
	for _, org := range []string{deviceWarningOrg, deviceWarningOther} {
		_, err := f.a.store.CreateOrg(ctx, identity.Org{ID: org, Name: "Org", Slug: org, AgoraEnabled: true, CreatedAt: now})
		checkRecord(t, err)
		checkRecord(t, f.a.store.UpsertOrgMembership(ctx, identity.OrgMembership{UserID: f.owner.ID, OrgID: org, Role: identity.OrgRoleMember, JoinedAt: now}))
	}
	at := now.Add(-time.Minute)
	for _, pod := range []*Service{f.a, f.b} {
		pod.mailer = f.box
		pod.SetEnforcementObserver(func() (time.Time, time.Time, bool) { return at, at, true })
		pod.SetDeviceLister(func(tx context.Context, id string, _ time.Time) ([]DeviceSnapshot, error) {
			if id != f.owner.ID {
				return nil, errors.New("wrong owner")
			}
			if f.afterLease != nil {
				action := f.afterLease
				f.afterLease = nil
				credentialtx.AfterCommit(tx, action)
			}
			return f.devices, f.listErr
		})
	}
	f.approve(signInForAct(t, f.a, f.owner, challengeFixturePassword))
	required := true
	scope := mfa.ScopeForOrg(asks)
	checkRecord(t, f.a.records.acts.runner.Run(ctx, func(tx context.Context) error {
		return f.a.records.store.CommitPolicy(tx, mfa.Revision{Key: scope.PolicyKey(), Scope: scope, At: now, Revision: 1,
			Policy: mfa.PolicySpec{Roles: map[string]mfa.RoleRule{"org:member": {Required: &required, Minimum: mfa.AAL2}}}})
	}))
	return f
}

// approve gives the account's device the proofs of the session id.
func (f *deviceWarningFixture) approve(id Identity) {
	f.Helper()
	ctx := f.Context()
	m, err := f.a.store.IdentifyOrgMembership(ctx, f.owner.ID, deviceWarningOrg)
	checkRecord(f.T, err)
	d := DeviceSnapshot{ID: "private-device", UserID: f.owner.ID, OrgID: deviceWarningOrg, Membership: m.ID, ProofKind: deviceWarningKind, Usable: true}
	starter, err := f.a.PlanAction(ctx, id, mfa.Action{
		Operation: "approve-agora-device", Target: deviceWarningOrg, Scope: mfa.ScopeForOrg(deviceWarningOrg), Category: mfa.Credentials, Grant: mfa.View,
	})
	checkRecord(f.T, err)
	_, err = f.a.WriteStarter(ctx, starter, []string{d.ID}, func(act Write) error {
		u, proof := act.Account(), act.Assurance()
		d.Floor, d.RevocationFloor, d.Assurance = u.TokenFloor, u.TokenRevocationFloor, &proof
		d.Stamp = identity.StampProvenance(time.Now().UTC(), d.ProofKind, d.UserID, d.ID)
		return nil
	})
	checkRecord(f.T, err)
	f.devices = []DeviceSnapshot{d}
}

// token adds a personal token with the proofs of the device, in a team of the
// organisation.
func (f *deviceWarningFixture) token() {
	f.Helper()
	d := f.devices[0]
	team := identity.Team{ID: "policy-device-team", Slug: "policy-device-team", Name: "Team", OrgID: deviceWarningOrg}
	_, err := f.a.store.CreateTeam(f.Context(), team)
	checkRecord(f.T, err)
	checkRecord(f.T, f.a.store.UpsertMembership(f.Context(), identity.Membership{UserID: f.owner.ID, TeamID: team.ID, Role: identity.RoleMember, JoinedAt: time.Now()}))
	f.tokens = []PATSnapshot{{ID: "private-token", UserID: f.owner.ID, TeamID: team.ID, Usable: true, Floor: d.Floor, RevocationFloor: d.RevocationFloor,
		Assurance: d.Assurance, Stamp: identity.StampProvenance(time.Now().UTC(), "pat", f.owner.ID, "private-token")}}
	for _, pod := range []*Service{f.a, f.b} {
		pod.SetPATLister(func(context.Context, string, time.Time) ([]PATSnapshot, error) { return f.tokens, f.tokenErr })
	}
}

// approveAgain enrolls a second factor, which ends the device's token, then
// approves the device from the session that proved it.
func (f *deviceWarningFixture) approveAgain() {
	f.Helper()
	_, enrolled := enrollChallengeFixture(f.T, f.a, f.owner)
	id, err := f.a.signer.Verify(enrolled.Session.AccessToken)
	checkRecord(f.T, err)
	f.approve(id)
}

// use presents the device, as each request of it does.
func (f *deviceWarningFixture) use() {
	f.Helper()
	if _, err := f.a.DeviceStanding(f.Context(), f.devices[0]); err != nil {
		f.Fatalf("the device does not stand before the deadline: %v", err)
	}
}

func (f *deviceWarningFixture) timeline() mfa.Timeline {
	f.Helper()
	row, err := f.a.records.store.ReadTimeline(f.Context(), f.owner.ID)
	checkRecord(f.T, err)
	return row
}

func (f *deviceWarningFixture) scheduled() mfa.Warning {
	f.Helper()
	row := f.timeline()
	if len(row.Warnings) != 1 || row.Warnings[0].Scope != mfa.ScopeForOrg(deviceWarningOrg).PolicyKey() || row.NextNotice.IsZero() {
		f.Fatalf("notices %+v, want the organisation's deadline", row.Warnings)
	}
	return row.Warnings[0].Warning
}

// notices are the deadline's mails. An enrolment sends its own.
func (f *deviceWarningFixture) notices() []mail.Message {
	return slices.DeleteFunc(f.box.sent(), func(m mail.Message) bool { return !strings.HasPrefix(m.Subject, "Review your iterion ") })
}

func (f *deviceWarningFixture) send(want int) {
	f.Helper()
	checkRecord(f.T, f.b.sendWarnings(f.Context()))
	if got := f.notices(); len(got) != want {
		f.Fatalf("sent %d notices, want %d: %+v", len(got), want, got)
	}
}

func (f *deviceWarningFixture) dropped() {
	f.Helper()
	f.send(0)
	if f.afterLease != nil {
		f.Fatal("lease callback missed")
	}
	if row := f.timeline(); len(row.Warnings) != 0 || !row.NextNotice.IsZero() {
		f.Fatalf("stale notice still scheduled: %+v", row.Warnings)
	}
}

func TestMemoryDevicePolicyWarnings(t *testing.T) { deviceWarningContract(t, memoryActPods) }
func TestMongoDevicePolicyWarnings(t *testing.T)  { deviceWarningContract(t, mongoActPods) }

func deviceWarningContract(t *testing.T, pods atomicPods) {
	t.Run("a device alone is announced", func(t *testing.T) {
		f := newDeviceWarningFixture(t, pods, deviceWarningOrg)
		f.use()
		due := f.scheduled().Deadline
		f.send(1)
		f.use()
		f.send(1)
		msg := f.notices()[0]
		if text := msg.Subject + msg.TextBody; msg.To != f.owner.Email || !strings.Contains(text, "Agora device") || strings.Contains(text, "token") ||
			!strings.Contains(text, due.UTC().Format("2 January 2006 at 15:04:05 UTC")) {
			t.Fatalf("the notice to %s says %q", msg.To, text)
		}
		for _, private := range []string{f.devices[0].ID, f.devices[0].Membership, f.owner.ID, deviceWarningOrg} {
			if strings.Contains(msg.TextBody+msg.HTMLBody+msg.Subject+msg.MessageID, private) {
				t.Fatalf("the notice names %q", private)
			}
		}
	})
	t.Run("approved again before the lease", func(t *testing.T) {
		f := newDeviceWarningFixture(t, pods, deviceWarningOrg)
		f.use()
		f.scheduled()
		f.approveAgain()
		f.use()
		f.dropped()
	})
	t.Run("approved again after the lease", func(t *testing.T) {
		f := newDeviceWarningFixture(t, pods, deviceWarningOrg)
		f.use()
		f.scheduled()
		f.afterLease = f.approveAgain
		f.dropped()
		f.use()
		f.dropped()
	})
	t.Run("a token beside the device", func(t *testing.T) {
		f := newDeviceWarningFixture(t, pods, deviceWarningOrg)
		f.token()
		f.use()
		f.send(1)
		if text := f.notices()[0].TextBody; !strings.Contains(text, "personal access token and an Agora device") {
			t.Fatalf("the notice says %q", text)
		}
	})
	t.Run("a kind that cannot be read holds back no notice of the other", func(t *testing.T) {
		for _, tc := range []struct{ name, names, omits string }{{"devices", "personal access token", "device"}, {"tokens", "Agora device", "token"}} {
			t.Run(tc.name, func(t *testing.T) {
				f := newDeviceWarningFixture(t, pods, deviceWarningOrg)
				f.token()
				f.use()
				if tc.name == "devices" {
					f.listErr = errors.New("unavailable")
				} else {
					f.tokenErr = errors.New("unavailable")
				}
				f.send(1)
				if text := f.notices()[0].TextBody; !strings.Contains(text, tc.names) || strings.Contains(text, tc.omits) {
					t.Fatalf("the notice says %q", text)
				}
			})
		}
	})
	t.Run("another organisation's deadline leaves the device", func(t *testing.T) {
		f := newDeviceWarningFixture(t, pods, deviceWarningOther)
		var info mfa.Guidance
		checkRecord(t, f.a.policyRead(t.Context(), func(tx context.Context) error {
			u, a, err := f.a.facts(tx, f.owner)
			if err != nil {
				return err
			}
			info, err = f.a.resolvePolicy(tx, u, &mfa.Request{Account: a, Scope: mfa.ScopeForOrg(deviceWarningOther)})
			return err
		}))
		if len(info.Warnings) != 1 {
			t.Fatalf("warnings %+v, want the other organisation's", info.Warnings)
		}
		f.use()
		f.dropped()
	})
	t.Run("a device that no longer works is not announced", func(t *testing.T) {
		org := func(edit func(*identity.Org)) func(*deviceWarningFixture) {
			return func(f *deviceWarningFixture) {
				o, err := f.a.store.GetOrg(f.Context(), deviceWarningOrg)
				checkRecord(f.T, err)
				edit(&o)
				checkRecord(f.T, f.a.store.UpdateOrg(f.Context(), o))
			}
		}
		for name, edit := range map[string]func(*deviceWarningFixture){
			"refused already": func(f *deviceWarningFixture) {
				none := mfa.MissingAssurance()
				f.devices[0].Assurance = &none
			},
			"expiring before": func(f *deviceWarningFixture) {
				before := f.scheduled().Deadline.Add(-time.Second)
				f.devices[0].Expires = &before
			},
			"revoked":              func(f *deviceWarningFixture) { f.devices[0].Usable = false },
			"another account's":    func(f *deviceWarningFixture) { f.devices[0].UserID = "other" },
			"signed out":           func(f *deviceWarningFixture) { f.devices[0].Floor-- },
			"access removed":       func(f *deviceWarningFixture) { f.devices[0].RevocationFloor-- },
			"an earlier member":    func(f *deviceWarningFixture) { f.devices[0].Membership = "earlier" },
			"another organisation": func(f *deviceWarningFixture) { f.devices[0].OrgID = "gone" },
			"left": func(f *deviceWarningFixture) {
				checkRecord(f.T, f.a.store.DeleteOrgMembership(f.Context(), f.owner.ID, deviceWarningOrg))
			},
			"closed to Agora": org(func(o *identity.Org) { o.AgoraEnabled = false }),
			"suspended":       org(func(o *identity.Org) { o.Status = identity.TeamStatusSuspended }),
		} {
			t.Run(name, func(t *testing.T) {
				f := newDeviceWarningFixture(t, pods, deviceWarningOrg)
				f.use()
				f.scheduled()
				edit(f)
				f.dropped()
			})
		}
	})
	t.Run("a device that expires after the deadline", func(t *testing.T) {
		f := newDeviceWarningFixture(t, pods, deviceWarningOrg)
		f.use()
		at := f.scheduled().Deadline
		f.devices[0].Expires = &at
		f.send(1)
	})
	t.Run("a failed read keeps the notice", func(t *testing.T) {
		f := newDeviceWarningFixture(t, pods, deviceWarningOrg)
		f.listErr = errors.New("unavailable")
		f.use()
		f.scheduled()
		if err := f.b.sendWarnings(t.Context()); !errors.Is(err, f.listErr) || len(f.notices()) > 0 {
			t.Fatalf("the worker answered %v and sent %d", err, len(f.notices()))
		}
		f.listErr = nil
		f.send(1)
	})
}
