package server

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/forge"
)

type fakePermClient struct {
	perm  string
	err   error
	calls int
}

func (f *fakePermClient) CollaboratorPermission(_ context.Context, _, _ string) (string, error) {
	f.calls++
	return f.perm, f.err
}

func TestAuthorTrust(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name      string
		pc        *fakePermClient
		login     string
		assoc     string
		minRole   string
		allowlist []string
		want      bool
	}{
		{name: "empty login", pc: &fakePermClient{perm: "admin"}, login: "", want: false},
		{name: "allowlist wins without API", pc: nil, login: "viczei", allowlist: []string{"@viczei"}, want: true},
		{name: "assoc member fast path", pc: nil, login: "alice", assoc: "MEMBER", want: true},
		{name: "assoc owner fast path", pc: nil, login: "alice", assoc: "owner", want: true},
		{name: "assoc contributor not enough", pc: nil, login: "alice", assoc: "CONTRIBUTOR", want: false},
		{name: "assoc none no client fails closed", pc: nil, login: "drive-by", assoc: "NONE", want: false},
		{name: "api write >= default developer", pc: &fakePermClient{perm: "write"}, login: "bob", want: true},
		{name: "api read < default developer", pc: &fakePermClient{perm: "read"}, login: "bob", want: false},
		{name: "api triage >= reporter threshold", pc: &fakePermClient{perm: "triage"}, login: "bob", minRole: "reporter", want: true},
		{name: "api error fails closed", pc: &fakePermClient{err: errors.New("boom")}, login: "bob", want: false},
		{name: "dependency bot never trusted", pc: &fakePermClient{perm: "admin"}, login: "renovate[bot]", assoc: "MEMBER", want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			at := newAuthorTrust()
			var pcArg = (*fakePermClient)(nil)
			if tc.pc != nil {
				pcArg = tc.pc
			}
			got := at.trusted(ctx, permClientOrNil(pcArg), testAuthorTrustScope, "acme/w", tc.login, tc.assoc, tc.minRole, tc.allowlist)
			if got != tc.want {
				t.Fatalf("trusted = %v, want %v", got, tc.want)
			}
		})
	}
}

// permClientOrNil converts a typed-nil fake into a true nil interface (the
// shape callers pass when the admin client lacks the capability).
func permClientOrNil(f *fakePermClient) forge.PermissionClient {
	if f == nil {
		return nil
	}
	return f
}

func TestAuthorTrustCacheTTL(t *testing.T) {
	ctx := context.Background()
	at := newAuthorTrust()
	pc := &fakePermClient{perm: "write"}

	for i := 0; i < 3; i++ {
		if !at.trusted(ctx, pc, testAuthorTrustScope, "acme/w", "bob", "", "", nil) {
			t.Fatalf("call %d: want trusted", i)
		}
	}
	if pc.calls != 1 {
		t.Fatalf("API called %d times, want 1 (cached)", pc.calls)
	}

	// Expire the entry — the next call re-probes.
	at.mu.Lock()
	for k, e := range at.cache {
		e.expires = time.Now().Add(-time.Second)
		at.cache[k] = e
	}
	at.mu.Unlock()
	if !at.trusted(ctx, pc, testAuthorTrustScope, "acme/w", "bob", "", "", nil) {
		t.Fatalf("post-expiry: want trusted")
	}
	if pc.calls != 2 {
		t.Fatalf("API called %d times after expiry, want 2", pc.calls)
	}
}

// testAuthorTrustScope is the cache scope of the unit tests' one forge.
var testAuthorTrustScope = authorTrustScope{tenant: "t1", origin: "https://github.com", provider: "github"}

// TestAuthorTrustRankIsNotSharedAcrossTeams: a rank one team's forge client
// answered is never served to another team's lane for the same repo and
// login — the second team's own forge is asked.
func TestAuthorTrustRankIsNotSharedAcrossTeams(t *testing.T) {
	ctx := context.Background()
	gate := newAuthorTrust()
	attackerForge := &fakePermClient{perm: "admin"}
	victimForge := &fakePermClient{perm: "read"}
	attacker := authorTrustScope{tenant: "t-mallory", origin: "https://github.com", provider: "github"}
	victim := authorTrustScope{tenant: "t-victim", origin: "https://github.com", provider: "github"}
	if !gate.trusted(ctx, attackerForge, attacker, "victimorg/victimrepo", "mallory", "NONE", "", nil) {
		t.Fatal("precondition: the attacker's forge answers admin")
	}
	if gate.trusted(ctx, victimForge, victim, "victimorg/victimrepo", "mallory", "NONE", "", nil) {
		t.Fatalf("the victim team trusted mallory from a rank another team's forge answered (victim forge calls=%d)", victimForge.calls)
	}
}

// TestAuthorTrustRankIsNotSharedAcrossForgeOrigins: within one team, a rank
// answered by a forge at one origin is never served for the same repo slug
// and login on another forge instance.
func TestAuthorTrustRankIsNotSharedAcrossForgeOrigins(t *testing.T) {
	ctx := context.Background()
	gate := newAuthorTrust()
	fakeForge := &fakePermClient{perm: "admin"}
	realForge := &fakePermClient{perm: "read"}
	fake, err := newAuthorTrustScope("t1", "github", "https://ghe.attacker.example")
	if err != nil {
		t.Fatal(err)
	}
	githubCom, err := newAuthorTrustScope("t1", "github", "https://github.com/")
	if err != nil {
		t.Fatal(err)
	}
	if !gate.trusted(ctx, fakeForge, fake, "acme/w", "mallory", "", "", nil) {
		t.Fatal("precondition: the fake forge answers admin")
	}
	if gate.trusted(ctx, realForge, githubCom, "acme/w", "mallory", "", "", nil) {
		t.Fatalf("github.com trusted mallory from a rank another forge origin answered (github.com calls=%d)", realForge.calls)
	}
}
