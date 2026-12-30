package agora

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestFileCompatibility exercises the journal written by Iterion before the
// relay moved. The old writer supplies the bytes up to the handoff. After the
// new writer replies, the journal must match what the old reader reopens.
func TestFileCompatibility(t *testing.T) {
	const (
		fixture = "testdata/journal-v0.jsonl"
		logID   = "11111111111111111111111111111111"
		create  = "22222222222222222222222222222222"
		start   = 1_798_300_000
	)
	b := &bench{T: t, people: newPeople(), org: "fixture", at: time.Unix(start, 0)}
	member := func(account, device string) Caller {
		c := Caller{Org: b.org, Account: account, Device: device, Membership: account + "-membership"}
		b.members[c.Org+"/"+c.Account] = Member{ID: c.Membership}
		b.devices[device] = c
		return c
	}
	owner := member("owner", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	peer := member("peer", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")
	change := Append{
		Request: "33333333333333333333333333333333", Kind: KindChange,
		Cites: Position{Digest: zeroDigest}, Payload: []byte("synthetic change"),
	}
	note := Append{
		Request: "44444444444444444444444444444444", Kind: KindNote,
		Cites: Position{Number: 1, Digest: zeroDigest}, Payload: []byte("synthetic note"),
	}
	reply := Append{
		Request: "55555555555555555555555555555555", Kind: KindNote,
		Cites: Position{Number: 2, Digest: zeroDigest}, Payload: []byte("synthetic reply"),
	}

	// Supply the log ID at the store boundary because Relay.Create draws it.
	path := filepath.Join(t.TempDir(), "journal")
	s := open(t, path)
	b.relay = b.over(s)
	fits, err := s.Reserve(t.Context(), b.org, "", rowBytes, testLimits.OrganisationBytes)
	if !must(t, fits, err) {
		t.Fatal("cannot reserve space for the fixture log")
	}
	done(t, s.CreateLog(t.Context(), Log{
		ID: logID, Org: b.org, Audience: AudienceMembers, Created: start,
		Request: requestDigest(owner.Device, create),
		Places:  []Place{{Account: owner.Account, Membership: owner.Membership, Role: RoleAdministrator}},
	}))
	done(t, b.grant(owner, logID, peer, RoleMember))
	b.added(owner, logID, change)
	b.added(owner, logID, note)
	done(t, s.Close())

	// Reopen a copy of the old writer's prefix. An access grant, a retry
	// and a change mark must all survive a restart at the upgrade boundary.
	prefix, err := os.ReadFile(path)
	done(t, err)
	golden, err := os.ReadFile(fixture)
	done(t, err)
	if !bytes.HasPrefix(golden, prefix) {
		t.Fatal("journal before the upgrade differs from the Iterion fixture")
	}
	done(t, os.WriteFile(path, golden[:len(prefix)], 0o600))
	b.later(time.Hour)
	s = open(t, path)
	b.relay = b.over(s)
	view, err := b.relay.Create(t.Context(), owner, CreateLog{Request: create, Audience: AudienceMembers})
	same(t, "retry of create", must(t, view, err), LogView{Log: logID, Audience: AudienceMembers, Last: 2})
	same(t, "access after upgrade", b.places(owner, logID), map[string]Role{"owner": RoleAdministrator, "peer": RoleMember})
	checkPosition := func(c Caller, a Append, number, at uint64) {
		t.Helper()
		got := b.added(c, logID, a)
		if got.Number != number || got.Time == nil || *got.Time != at {
			t.Fatalf("entry %d lost its number or timestamp", number)
		}
	}
	checkPosition(owner, note, 2, start)
	stale := reply
	stale.Cites.Number = 0
	_, err = b.add(peer, logID, stale)
	same(t, "last change", refused(t, err, CodeStaleNote).LastChange, uint64(1))
	checkPosition(peer, reply, 3, start+3600)
	done(t, s.Close())

	full, err := os.ReadFile(path)
	done(t, err)
	if !bytes.Equal(full, golden) {
		t.Fatal("journal after the reply differs from what the Iterion reader expects")
	}
	b.later(time.Hour)
	b.relay = b.over(open(t, path))
	checkPosition(peer, reply, 3, start+3600)
	p := b.page(owner, logID, 2)
	if p.Last != 3 || len(p.Entries) != 1 || p.Entries[0].Number != 3 || !bytes.Equal(p.Entries[0].Payload, reply.Payload) {
		t.Fatal("rollback lost or duplicated the reply")
	}
}
