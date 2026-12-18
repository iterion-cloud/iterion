package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/audit"
	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/cli"
	iterconfig "github.com/iterion-cloud/iterion/pkg/config"
	"github.com/iterion-cloud/iterion/pkg/identity"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/migrate"
	"github.com/iterion-cloud/iterion/pkg/migrate/epoch"
	"github.com/iterion-cloud/iterion/pkg/pat"
	"github.com/iterion-cloud/iterion/pkg/queue"
)

// Supply a pre-existing platform setting only until the first real
// credential transaction commits a revision in the shared memory store.
type platformFixture struct {
	*mfa.MemoryStore
	initial mfa.PolicySpec
}

func (s platformFixture) PolicySnapshot(ctx context.Context, keys []string, after int64) (mfa.Snapshot, error) {
	snap, err := s.MemoryStore.PolicySnapshot(ctx, keys, after)
	if err == nil && snap.Current["platform"].Revision == 0 && (keys == nil || slices.Contains(keys, "platform")) {
		snap.Current["platform"] = mfa.Revision{Key: "platform", Scope: mfa.PlatformScope(), Policy: s.initial.Clone()}
	}
	return snap, err
}

func offlineEditor(t *testing.T, policy resetPolicy, initial mfa.PolicySpec) (*auth.Service, platformFixture) {
	t.Helper()
	var cfg iterconfig.Config
	var key [32]byte
	rand.Read(key[:])
	cfg.Auth.SecretsKey = base64.StdEncoding.EncodeToString(key[:])
	ring, err := offlineRing(cfg)
	if err != nil {
		t.Fatal(err)
	}
	sessions := auth.NewMemorySessionStore()
	store := platformFixture{mfa.NewMemoryStore(), initial}
	records, err := auth.NewRecords(store, ring, auth.NewMemoryCredentialActs(nil, ring, 0, 0), auth.Backfill{Sessions: sessions}, mfa.Options{})
	if err != nil {
		t.Fatal(err)
	}
	svc, err := auth.NewOfflineRecovery(identity.NewMemoryStore(), sessions, auth.NewMemoryEmailChangeStore(), records, auth.PasswordHashConfig{MemoryKiB: 256, Time: 1, Threads: 1}, ring, pat.NewMemoryStore())
	if err != nil {
		t.Fatal(err)
	}
	if policy.assumed {
		if err := svc.AssumeRecords(); err != nil {
			t.Fatal(err)
		}
	} else {
		svc.SetEnforcementObserver(func() (time.Time, time.Time, bool) { return policy.claim, policy.activation, true })
	}
	return svc, store
}

type auditUnavailable struct{ audit.Store }

func (auditUnavailable) Insert(context.Context, audit.Event) error { return errors.New("unavailable") }

func TestOfflineMFAPolicy(t *testing.T) {
	server := queue.FleetMember{Role: queue.FleetRoleServer, Capabilities: epoch.CapabilityNames()}
	fleet := []queue.FleetMember{server}
	ctx := t.Context()
	action := func(t *testing.T, args string) mfa.OfflineChange {
		t.Helper()
		cmd := newAdminMFAPolicyCmd()
		if err := cmd.ParseFlags(strings.Fields(args)); err != nil {
			t.Fatal(err)
		}
		change, err := parseOfflineMFAPolicy(cmd)
		if err != nil {
			t.Fatal(err)
		}
		return change
	}
	act := func(t *testing.T) context.Context {
		t.Helper()
		c, err := auth.WithActID(ctx, "")
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	t.Run("W262/UnknownAppliedStep", func(t *testing.T) {
		for _, fixture := range []resetFixture{
			{entries: []migrate.Entry{{StepID: "later-step", State: migrate.StateApplied, Apply: &migrate.ApplyRecord{}}}},
			{entries: []migrate.Entry{{StepID: epoch.RecordsStepID, State: migrate.StateApplying, Apply: &migrate.ApplyRecord{Capabilities: []string{"later-capability"}}}}},
			{down: true}, {registryDown: true},
		} {
			if _, err := checkResetPolicy(ctx, fixture, fixture, false, nil); err == nil {
				t.Fatal("unreadable or incompatible guard passed")
			}
		}
		good := resetFixture{}
		p, err := checkResetPolicy(ctx, good, good, false, nil)
		if err != nil {
			t.Fatal("readable fleet without live servers must pass in ordinary mode")
		}
		if err := p.recheck(ctx, good, resetFixture{registryDown: true}, nil); err == nil {
			t.Fatal("lost registry during preparation")
		}
		at := time.Unix(1, 0)
		applied := resetFixture{entries: []migrate.Entry{
			{StepID: epoch.RecordsStepID, Apply: &migrate.ApplyRecord{}, ClaimSnapshot: "first", History: []migrate.Event{{Kind: migrate.EventApplyStart, At: at}}},
			{StepID: epoch.EnforcementStepID, Apply: &migrate.ApplyRecord{}, History: []migrate.Event{{Kind: migrate.EventApplyStart, At: at.Add(time.Hour)}}, Activation: &migrate.Activation{At: at.Add(2 * time.Hour)}},
		}}
		if err := p.recheck(ctx, applied, applied, nil); err == nil {
			t.Fatal("missed intervening migration")
		}
		p, err = checkResetPolicy(ctx, applied, applied, false, nil)
		if err != nil || !p.claim.Equal(at.Add(time.Hour)) || !p.activation.Equal(at.Add(2*time.Hour)) {
			t.Fatal("lost offline claim or activation")
		}
	})
	t.Run("W276/AssumedPolicy", func(t *testing.T) {
		outage := resetFixture{down: true, servers: fleet}
		for _, tc := range []struct {
			name string
			f    resetFixture
			ids  string
			want bool
		}{
			{"unknown", outage, "later-step", false},
			{"newer-runner", resetFixture{down: true, servers: []queue.FleetMember{server, {Role: queue.FleetRoleRunner, Draining: true, Capabilities: []string{"later-capability"}}}}, "", false},
			{"incomplete", resetFixture{down: true, servers: []queue.FleetMember{{Role: queue.FleetRoleServer}}}, "", false},
			{"readable", resetFixture{servers: fleet}, "", false},
			{"registry", resetFixture{down: true, registryDown: true}, "", false},
			{"no-server", resetFixture{down: true, servers: []queue.FleetMember{{Role: queue.FleetRoleRunner, Capabilities: epoch.CapabilityNames()}}}, "", false},
			{"known", outage, epoch.RecordsStepID + ", " + epoch.EnforcementStepID, true},
			{"empty", outage, "", true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				cmd := newAdminMFAPolicyCmd()
				if err := cmd.ParseFlags([]string{"--assume-applied=" + tc.ids}); err != nil {
					t.Fatal(err)
				}
				assume, names := offlineAssumptions(cmd)
				p, err := checkResetPolicy(ctx, tc.f, tc.f, assume, names)
				if !assume || (err == nil) != tc.want || p.assumed != tc.want {
					t.Fatal("wrong override decision")
				}
			})
		}
		p, err := checkResetPolicy(ctx, outage, outage, true, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := p.recheck(ctx, resetFixture{servers: fleet}, outage, nil); err == nil {
			t.Fatal("override survived restored ledger")
		}
		svc, store := offlineEditor(t, p, mfa.PolicySpec{Primaries: []mfa.Kind{mfa.KindLink}, Broken: []mfa.Class{mfa.SymmetricLegacy}})
		events := audit.NewMemoryStore()
		var log, out bytes.Buffer
		run := func(c context.Context, args string, auditSink audit.Store) error {
			return executeOfflineMFAPolicy(c, action(t, args), p, svc, auditSink, iterlog.New(iterlog.LevelWarn, &log), &cli.Printer{W: &out})
		}
		const relax = "--role super_admin --required=false"
		for _, args := range []string{"--role team:owner --required=true", "--role super_admin --required=true --minimum aal2", "--widen-primary password", "--reopen-class symmetric_legacy"} {
			if err := run(act(t), args, events); err == nil {
				t.Fatal("non-relaxation allowed during outage")
			}
		}
		t.Run("service-guard", func(t *testing.T) {
			service, _ := offlineEditor(t, p, mfa.PolicySpec{Primaries: []mfa.Kind{mfa.KindLink}, Broken: []mfa.Class{mfa.SymmetricLegacy}})
			for _, args := range []string{"--widen-primary password", "--reopen-class symmetric_legacy", "--role super_admin --required=true --minimum phishing_resistant"} {
				change := action(t, args)
				change.Assumed = true
				if _, err := service.OfflineMFAPolicy(act(t), change); !errors.Is(err, auth.ErrPolicyInvalid) {
					t.Fatal("service admitted an override outside role recovery")
				}
			}
		})
		if err := run(act(t), relax, auditUnavailable{}); err == nil {
			t.Fatal("unaudited override")
		}
		c := act(t)
		if err := run(c, relax, events); err != nil {
			t.Fatal(err)
		}
		if err := run(c, relax, events); err != nil || !strings.Contains(out.String(), "already committed") {
			t.Fatal("successful override replay refused")
		}
		if err := run(act(t), relax, events); err == nil {
			t.Fatal("a no-op is not a relaxation")
		}
		if err := run(c, "--role team:owner --required=false", events); err == nil || !strings.Contains(err.Error(), "idempotency_key_mismatch") {
			t.Fatal("different act reused receipt")
		}
		snap, err := store.PolicySnapshot(ctx, nil, 0)
		if err != nil || len(snap.Changes) != 1 || snap.Changes[0].Actor != "offline" || snap.Changes[0].Act != auth.ActID(c) || *snap.Effective(mfa.PlatformScope()).Roles["super_admin"].Required {
			t.Fatal("wrong policy history")
		}
		rows, err := events.ListPlatform(ctx, audit.Page{})
		if err != nil || len(rows) != 8 || strings.Count(log.String(), "act_id=") != 9 {
			t.Fatal("missing override log or audit event")
		}
		for _, row := range rows {
			if row.Action != "mfa.assume_applied" || row.Target != "policy" || row.Meta["assume_applied"] != true {
				t.Fatal("bad override audit")
			}
		}
	})
	t.Run("W248/GuardPlatform", func(t *testing.T) {
		p := resetPolicy{}
		svc, store := offlineEditor(t, p, mfa.PolicySpec{Primaries: []mfa.Kind{mfa.KindLink}})
		var out bytes.Buffer
		run := func(args string) error {
			return executeOfflineMFAPolicy(act(t), action(t, args), p, svc, audit.NewMemoryStore(), iterlog.Nop(), &cli.Printer{W: &out})
		}
		if err := run("--role super_admin --required=true --minimum phishing_resistant"); err == nil || !strings.Contains(err.Error(), "super-admin") {
			t.Fatal("unattainable super-admin policy accepted")
		}
		if err := run("--role super_admin --required=true --minimum aal2"); err != nil {
			t.Fatal(err)
		}
		if err := run("--widen-primary password"); err != nil {
			t.Fatal(err)
		}
		if err := run("--widen-primary link"); err == nil {
			t.Fatal("accepted a supported strict subset as a widening")
		}
		snap, err := store.PolicySnapshot(ctx, nil, 0)
		if err != nil || len(snap.Changes) != 2 || !slices.Equal(snap.Effective(mfa.PlatformScope()).Primaries, []mfa.Kind{mfa.KindLink, mfa.KindPassword}) {
			t.Fatal("widening lost a previously allowed primary")
		}
		for _, args := range []string{"", "--required=false", "--role super_admin", "--widen-primary link --reopen-class symmetric", "--role super_admin --required=false --minimum aal2", "--role super_admin --required=true --widen-primary link", "--widen-primary totp", "--role tenant --required=true", "--reopen-class unknown"} {
			cmd := newAdminMFAPolicyCmd()
			if err := cmd.ParseFlags(strings.Fields(args)); err != nil {
				t.Fatal(err)
			}
			if _, err := parseOfflineMFAPolicy(cmd); !errors.Is(err, cli.ErrUserInput) {
				t.Fatal("unsafe combination accepted")
			}
		}
	})
	t.Run("W290/StalePolicyEditor", func(t *testing.T) {
		p := resetPolicy{}
		svc, store := offlineEditor(t, p, mfa.PolicySpec{Broken: []mfa.Class{mfa.Symmetric, mfa.SymmetricLegacy}})
		var out bytes.Buffer
		c := act(t)
		op := action(t, "--reopen-class symmetric")
		for _, replayed := range []bool{false, true} {
			out.Reset()
			if err := executeOfflineMFAPolicy(c, op, p, svc, audit.NewMemoryStore(), iterlog.Nop(), &cli.Printer{W: &out, Format: cli.OutputJSON}); err != nil {
				t.Fatal(err)
			}
			var result map[string]any
			if err := json.Unmarshal(out.Bytes(), &result); err != nil || len(result) != 4 || result["replayed"] != replayed || result["revision"] != float64(1) || result["act_id"] != auth.ActID(c) || result["scope"] != "platform" {
				t.Fatal("unexpected recovery receipt")
			}
		}
		snap, err := store.PolicySnapshot(ctx, nil, 0)
		if err != nil || len(snap.Changes) != 1 || !slices.Equal(snap.Effective(mfa.PlatformScope()).Broken, []mfa.Class{mfa.SymmetricLegacy}) || !snap.Effective(mfa.PlatformScope()).AdminFeasible() {
			t.Fatal("failed to restore a usable method")
		}
	})
}
