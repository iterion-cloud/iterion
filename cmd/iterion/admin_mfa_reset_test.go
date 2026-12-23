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
	"github.com/iterion-cloud/iterion/pkg/auth/passwordseal"
	"github.com/iterion-cloud/iterion/pkg/cli"
	iterconfig "github.com/iterion-cloud/iterion/pkg/config"
	"github.com/iterion-cloud/iterion/pkg/identity"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/migrate"
	"github.com/iterion-cloud/iterion/pkg/pat"
	"github.com/iterion-cloud/iterion/pkg/queue"
	"github.com/iterion-cloud/iterion/pkg/store"
)

type resetFixture struct {
	entries            []migrate.Entry
	down, registryDown bool
	servers            []queue.FleetMember
}

func (f resetFixture) Entries(context.Context) ([]migrate.Entry, error) {
	if f.down {
		return nil, errors.New("offline")
	}
	return f.entries, nil
}
func (f resetFixture) Entry(_ context.Context, id string) (migrate.Entry, bool, error) {
	for _, e := range f.entries {
		if e.StepID == id {
			return e, true, nil
		}
	}
	return migrate.Entry{}, false, nil
}
func (f resetFixture) CommittedEntry(ctx context.Context, id string) (migrate.Entry, bool, error) {
	return f.Entry(ctx, id)
}
func (f resetFixture) FleetMembers(context.Context) ([]queue.FleetMember, error) {
	if f.registryDown {
		return nil, errors.New("unavailable")
	}
	return f.servers, nil
}
func TestW262_W276_OfflineResetChecks(t *testing.T) {
	server := queue.FleetMember{Role: queue.FleetRoleServer, Capabilities: compiledEpoch().Capabilities}
	fleet := []queue.FleetMember{server}
	for _, tc := range []struct {
		name   string
		f      resetFixture
		assume bool
		steps  []string
		wantOK bool
	}{
		{"healthy", resetFixture{servers: fleet}, false, nil, true},
		{"newer apply", resetFixture{entries: []migrate.Entry{{StepID: "mfa-passkey-armed", Apply: &migrate.ApplyRecord{}}}, servers: fleet}, false, nil, false},
		{"unreadable", resetFixture{down: true, servers: fleet}, false, nil, false},
		{"readable override", resetFixture{servers: fleet}, true, nil, false},
		{"registry down", resetFixture{down: true, registryDown: true}, true, nil, false},
		{"registry down without override", resetFixture{registryDown: true}, false, nil, false},
		{"no live server", resetFixture{down: true, servers: []queue.FleetMember{{Role: queue.FleetRoleRunner}}}, true, nil, false},
		{"newer runner", resetFixture{down: true, servers: []queue.FleetMember{server, {Role: queue.FleetRoleRunner, Draining: true, Capabilities: []string{"mfa-passkey-v1"}}}}, true, nil, false},
		{"newer server", resetFixture{down: true, servers: []queue.FleetMember{{Role: queue.FleetRoleServer, Capabilities: []string{"mfa-passkey-v1"}}}}, true, nil, false},
		{"unknown step", resetFixture{down: true, servers: fleet}, true, []string{"mfa-passkey-armed"}, false},
		{"all implied", resetFixture{down: true, servers: fleet}, true, nil, true},
		{"subset names all", resetFixture{down: true, servers: fleet}, true, []string{passwordseal.StepID}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			policy, err := checkResetPolicy(t.Context(), tc.f, tc.f, tc.assume, tc.steps)
			if (err == nil) != tc.wantOK {
				t.Fatal("incorrect offline reset gate")
			}
			if tc.wantOK && (policy.assumed != tc.assume || policy.seal != tc.assume) {
				t.Fatal("override did not assume every known step")
			}
		})
	}
	at := time.Now().UTC()
	f := resetFixture{servers: fleet, entries: []migrate.Entry{{StepID: passwordseal.StepID, Apply: &migrate.ApplyRecord{}}, {StepID: identity.RecordsStep, Apply: &migrate.ApplyRecord{}, ClaimSnapshot: "snapshot", History: []migrate.Event{{Kind: migrate.EventApplyStart, At: at}}}}}
	got, err := checkResetPolicy(t.Context(), f, f, false, nil)
	if err != nil || !got.seal || got.records.FirstApplyAt() != at || got.records.ClaimSnapshot != "snapshot" || got.assumed {
		t.Fatal("lost ledger state")
	}
}

// claimAfterListing is a ledger whose listing (Entries) predates a step's
// claim, which the committed read of that step then observes.
type claimAfterListing struct{ resetFixture }

func (claimAfterListing) Entries(context.Context) ([]migrate.Entry, error) { return nil, nil }

// W7: the offline override holds the capabilities it meets against what this
// binary advertises, at each of its three sites: every fleet member under
// --assume-applied, every apply the ledger lists, and the entry of each
// sealing and MFA step, read again after the listing. With the exact-births
// token among its tokens, a fleet (a draining runner included) and applies
// that carry the epoch's capabilities and the token are understood; without
// it, each site refuses them. Each arm sets the token seam itself, so the
// test holds whatever store.CapabilityTokens answers.
func TestOfflineResetUnderstandsTheCapabilityTokensItAdvertises(t *testing.T) {
	caps := slices.Concat(compiledEpoch().Capabilities, []string{store.ExactBirthsToken})
	fleet := []queue.FleetMember{
		{Role: queue.FleetRoleServer, Instance: "server", Capabilities: caps},
		{Role: queue.FleetRoleRunner, Instance: "runner", Draining: true, Capabilities: caps},
	}
	sealed := resetFixture{servers: fleet, entries: []migrate.Entry{{StepID: passwordseal.StepID, Apply: &migrate.ApplyRecord{Capabilities: caps}}}}
	for _, tc := range []struct {
		name   string
		ledger interface {
			resetLedger
			migrate.FleetReader
		}
		assume  bool
		refusal string
	}{
		{"fleet under the override", resetFixture{down: true, servers: fleet}, true, "understands the entire fleet"},
		{"apply in the ledger listing", sealed, false, "unknown or incomplete apply"},
		{"claim after the listing", claimAfterListing{sealed}, false, "unrecognized applied capability"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Run("advertised", func(t *testing.T) {
				withCapabilityTokens(t, store.ExactBirthsToken)
				policy, err := checkResetPolicy(t.Context(), tc.ledger, tc.ledger, tc.assume, nil)
				if err != nil {
					t.Fatalf("a binary advertising %s refused what advertises it: %v", store.ExactBirthsToken, err)
				}
				if policy.assumed != tc.assume || !policy.seal {
					t.Fatalf("policy = %+v, want sealing on and assumed=%v", policy, tc.assume)
				}
			})
			t.Run("not advertised", func(t *testing.T) {
				withCapabilityTokens(t)
				_, err := checkResetPolicy(t.Context(), tc.ledger, tc.ledger, tc.assume, nil)
				if err == nil || !strings.Contains(err.Error(), tc.refusal) {
					t.Fatalf("a binary without %s answered %v, want the refusal %q", store.ExactBirthsToken, err, tc.refusal)
				}
			})
		})
	}
}

func TestW189_W284_OfflineReset(t *testing.T) {
	for _, tc := range []struct {
		name                      string
		armed, override, disabled bool
	}{
		{"dormant", false, false, false}, {"armed", true, false, false}, {"override", true, true, false}, {"disabled", true, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var cfg iterconfig.Config
			if _, err := offlineRing(cfg); err == nil {
				t.Fatal("reset accepted no ring")
			}
			var data [32]byte
			rand.Read(data[:])
			cfg.Auth.SecretsKey = base64.StdEncoding.EncodeToString(data[:])
			ring, err := offlineRing(cfg)
			if err != nil {
				t.Fatal(err)
			}
			ctx, err := auth.WithActID(t.Context(), "")
			if err != nil {
				t.Fatal(err)
			}
			users, sessions := identity.NewMemoryStore(), auth.NewMemorySessionStore()
			records, err := auth.NewRecords(mfa.NewMemoryStore(), ring, auth.NewMemoryCredentialActs(nil, ring, 0, 0), auth.Backfill{Sessions: sessions}, mfa.Options{})
			if err != nil {
				t.Fatal(err)
			}
			changes := auth.NewMemoryEmailChangeStore()
			svc, err := auth.NewOfflineRecovery(users, sessions, changes, records, auth.PasswordHashConfig{MemoryKiB: 256, Time: 1, Threads: 1}, ring, pat.NewMemoryStore())
			if err != nil {
				t.Fatal(err)
			}
			status := identity.UserStatusActive
			if tc.disabled {
				status = identity.UserStatusDisabled
			}
			u, err := users.CreateUser(ctx, identity.User{ID: "test", Email: "fixture@example.test", Status: status})
			if err != nil {
				t.Fatal(err)
			}
			if tc.armed {
				if err := svc.ArmPasswordSealing(); err != nil {
					t.Fatal(err)
				}
				if tc.override {
					err = svc.AssumeRecords()
				} else {
					err = svc.ArmRecords(ctx, time.Now(), map[string]bool{})
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			change := auth.EmailChange{
				ID: u.ID, UserID: u.ID, FromEmail: u.Email, ToEmail: "pending@example.test",
				TokenHash: "fixture", ExpiresAt: time.Now().Add(time.Hour),
			}
			if err := changes.Put(ctx, change); err != nil {
				t.Fatal("address change fixture")
			}
			var out, diagnostics bytes.Buffer
			p := &cli.Printer{W: &out}
			events := audit.NewMemoryStore()
			logger := iterlog.New(iterlog.LevelWarn, &diagnostics)
			policy := resetPolicy{assumed: tc.override}
			if err := executeReset(ctx, u.Email, policy, svc, events, logger, p); err != nil {
				t.Fatal("offline reset failed")
			}
			if _, err = changes.GetByTokenHash(ctx, change.TokenHash); !errors.Is(err, auth.ErrEmailChangeNotFound) {
				t.Fatal("offline reset left a pending address change")
			}
			after, err := users.GetUser(ctx, u.ID)
			if err != nil {
				t.Fatal(err)
			}
			if after.Provenance == nil || after.Provenance.Marked != tc.armed || after.Provenance.Password.Designated != tc.armed || after.PasswordHash == "" || auth.IsUnsealedPasswordHash(after.PasswordHash) == tc.armed {
				t.Fatal("wrong protection, designation or password sealing")
			}
			if tc.disabled && after.Status != identity.UserStatusDisabled || !tc.disabled && after.Status != identity.UserStatusPendingPasswordChange {
				t.Fatal("status not preserved")
			}
			lines := strings.Split(strings.TrimSpace(out.String()), "\n")
			if len(lines) != 3 || len(lines[2]) < 16 {
				t.Fatal("temporary password missing")
			}
			temporary := lines[2]
			out.Reset()
			if err := executeReset(ctx, u.Email, policy, svc, events, logger, p); err != nil {
				t.Fatal("replay failed")
			}
			if strings.Contains(out.String(), temporary) || !strings.Contains(out.String(), "already committed") {
				t.Fatal("replay returned password")
			}
			rows, err := events.ListPlatform(ctx, audit.Page{})
			if err != nil {
				t.Fatal("audit")
			}
			resets, overrides := 0, 0
			for _, row := range rows {
				switch row.Action {
				case "user.password_reset":
					resets++
				case "mfa.assume_applied":
					overrides++
				}
			}
			if resets != 1 || (overrides == 2) != tc.override || (diagnostics.Len() > 0) != tc.override {
				t.Fatal("incorrect reset or override audit")
			}
			encoded, err := json.Marshal(rows)
			if err != nil || bytes.Contains(encoded, []byte(temporary)) || strings.Contains(diagnostics.String(), temporary) || bytes.Contains(encoded, []byte(after.PasswordHash)) {
				t.Fatal("protected value in diagnostics")
			}
		})
	}
}

type uncertainReset struct{}

func (uncertainReset) OfflineReset(context.Context, string) (auth.ResetResult, error) {
	return auth.ResetResult{Temporary: "never-display"}, auth.ErrCredentialNotDurable
}
func TestOfflineResetOutputRequiresDurableInteractiveCommit(t *testing.T) {
	if err := runAdminMFAReset(adminMFAResetCmd, nil); !errors.Is(err, cli.ErrUserInput) {
		t.Error("noninteractive reset permitted")
	}
	ctx, err := auth.WithActID(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	err = executeReset(ctx, "irrelevant", resetPolicy{}, uncertainReset{}, audit.NewMemoryStore(), iterlog.Nop(), &cli.Printer{W: &out})
	if err == nil || !strings.Contains(err.Error(), auth.ActID(ctx)) || strings.Contains(out.String(), "never-display") {
		t.Error("wrong output on uncertain commit")
	}
}
