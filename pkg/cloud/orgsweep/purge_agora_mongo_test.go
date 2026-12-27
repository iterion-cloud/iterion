package orgsweep

import (
	"context"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/iterion-cloud/iterion/pkg/agora"
)

// agoraMembers has one account in every organisation, and all the devices.
type agoraMembers struct{}

func (agoraMembers) Member(_ context.Context, org, account string) (agora.Member, bool, error) {
	return agora.Member{ID: org + "-" + account}, true, nil
}

func (agoraMembers) Memberships(context.Context, string) (map[string]string, error) { return nil, nil }

func (agoraMembers) DeviceOwner(context.Context, string, string) (string, bool, error) {
	return "ada", true, nil
}

// TestPurgeOrg_Mongo_TakesTheAgoraRowsOfOneOrgOutOfTwo: the relay writes in
// each of its collections for two organisations, and a purge of one leaves
// nothing of it and every row of the other.
func TestPurgeOrg_Mongo_TakesTheAgoraRowsOfOneOrgOutOfTwo(t *testing.T) {
	o := newOddRecordOrg(t)
	db := o.runs.DB()
	st := agora.NewMongoStore(db)
	if err := st.EnsureSchema(o.ctx); err != nil {
		t.Fatal(err)
	}
	relay := agora.NewRelay(st, agoraMembers{}, agora.Limits{
		EntryBytes: 1 << 20, Wait: time.Second, RetentionDays: 45, WaitsPerDevice: 1, OrganisationBytes: 1 << 30, DirectoryBytes: 1 << 20,
	})
	rows := func(org string) map[string]int64 {
		t.Helper()
		out := map[string]int64{}
		for _, name := range agora.Collections() {
			n, err := db.Collection(name).CountDocuments(o.ctx, bson.M{"org_id": org})
			if err != nil {
				t.Fatal(err)
			}
			out[name] = n
		}
		return out
	}
	const kept = "org-kept"
	for _, org := range []string{"org-odd", kept} {
		c := agora.Caller{Org: org, Account: "ada", Device: "device-" + org, Membership: org + "-ada"}
		entry := func() (agora.Append, error) {
			return agora.Append{Request: "r", Kind: agora.KindNote, Cites: agora.Position{Digest: strings.Repeat("0", 96)}, Payload: []byte("x")}, nil
		}
		hello, err := relay.Hello(o.ctx, c)
		if err != nil {
			t.Fatal(err)
		}
		log, err := relay.Create(o.ctx, c, agora.CreateLog{Request: "r", Audience: agora.AudienceMembers})
		if err != nil {
			t.Fatal(err)
		}
		for _, id := range []string{hello.Directory, log.Log} {
			if _, err := relay.Append(o.ctx, c, id, entry); err != nil {
				t.Fatal(err)
			}
		}
		if err := relay.Close(o.ctx, c, log.Log); err != nil {
			t.Fatal(err)
		}
		soon := uint64(time.Now().Add(time.Hour).Unix())
		if _, err := relay.Publish(o.ctx, c, agora.Publish{Packages: []agora.NewPackage{{Package: []byte("p"), Expires: soon}}}); err != nil {
			t.Fatal(err)
		}
		if _, err := relay.Take(o.ctx, c, agora.Take{Request: "r", Device: c.Device}); err != nil {
			t.Fatal(err)
		}
		for name, n := range rows(org) {
			if n == 0 {
				t.Fatalf("%s has no row in %s: the purge would prove nothing", org, name)
			}
		}
	}
	before := rows(kept)

	if _, err := o.purger.PurgeOrg(o.ctx, "org-odd"); err != nil {
		t.Fatal(err)
	}
	for name, n := range rows("org-odd") {
		if n != 0 {
			t.Errorf("the purge left %d rows in %s", n, name)
		}
	}
	for name, n := range rows(kept) {
		if n != before[name] {
			t.Errorf("the other organisation has %d rows in %s, had %d", n, name, before[name])
		}
	}
}
