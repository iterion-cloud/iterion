package identity

import (
	"reflect"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestProvenance(t *testing.T) {
	now := time.Unix(1780000000, 0).UTC()
	t.Run("W199/Grants", func(t *testing.T) {
		for _, mail := range []bool{false, true} {
			p := &AccountProvenance{}
			c := mfa.Credential{ID: "password", Version: 4, Method: mfa.KindPassword, Level: mfa.AAL1, Designated: !mail, Anchors: mfa.Anchors{}}
			if mail {
				c.Anchors = mfa.Anchors{mfa.Mail}
				c.StandsFor = mfa.Anchors{}
			}
			p.SetPassword("original", c, now)
			p.PasswordStamp.Steps = append(p.PasswordStamp.Steps, "later")
			old := p.Clone()
			if !p.RebindPassword("original", "resealed") || !p.PasswordStamp.Matches("password", "resealed") || !reflect.DeepEqual(old.Password, p.Password) || !reflect.DeepEqual(old.PasswordStamp.Steps, p.PasswordStamp.Steps) || p.PasswordStamp.At != old.PasswordStamp.At {
				t.Fatal("reseal changed provenance")
			}
			if !old.PasswordStamp.Matches("password", "original") {
				t.Fatal("updated borrowed snapshot")
			}
		}
	})
	t.Run("W214/Grants", func(t *testing.T) {
		p := &AccountProvenance{}
		if p.RebindPassword("missing", "resealed") {
			t.Fatal("rebind filled missing annotation")
		}
		p.SetPassword("different", mfa.Credential{}, now)
		if p.RebindPassword("actual", "resealed") || !p.PasswordStamp.Matches("password", "different") {
			t.Fatal("rebind authorized mismatched annotation")
		}
	})
	t.Run("W213/Grants/Slice1", func(t *testing.T) {
		p := &AccountProvenance{StandIn: mfa.Anchors{}, ReplacedVerifiers: []string{"v1"}}
		p.SetPassword("", mfa.Credential{}, now)
		link := OIDCLink{Provider: "provider", ProviderUserID: "subject", UserID: "owner"}
		link.Provenance = link.BindLink(mfa.Credential{Version: 1, Anchors: mfa.Anchors{}}, now)
		p.RecordLink(link, now, 0)
		p.RemoveLink(link.Provider, link.ProviderUserID, false, now.Add(time.Hour))
		payload, err := bson.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		var loaded AccountProvenance
		if err = bson.Unmarshal(payload, &loaded); err != nil {
			t.Fatal(err)
		}
		if loaded.StandIn == nil || loaded.Password.Anchors == nil || !loaded.PasswordStamp.Matches("password", "") || loaded.Removed[0].CountedFor == nil || !loaded.Removed[0].RemovedAt.Matches("removal", "provider", "subject") || !loaded.Removed[0].RemovedAt.At.Equal(now.Add(time.Hour)) {
			t.Fatal("absent and explicitly empty were conflated")
		}
		clone := loaded.Clone()
		clone.ReplacedVerifiers[0] = "changed"
		clone.Removed[0].RemovedAt.Steps[0] = "different"
		if loaded.ReplacedVerifiers[0] != "v1" || loaded.Removed[0].RemovedAt.Steps[0] != RecordsStep {
			t.Fatal("clone aliases evidence")
		}
		link.UserID = "new-owner"
		if link.Bound() {
			t.Fatal("link binding survived account change")
		}
	})
	t.Run("W226/Grants/Slice1", func(t *testing.T) {
		p := &AccountProvenance{}
		link := OIDCLink{UserID: "a", Provider: "google", ProviderUserID: "sub"}
		c := mfa.Credential{Anchors: mfa.Anchors{"origin"}}
		link.Provenance = link.BindLink(c, now)
		p.RecordLink(link, now, 7)
		c.Anchors = mfa.Anchors{}
		link.Provenance = link.BindLink(c, now.Add(time.Second))
		if !p.NarrowLink(link) || len(p.Links) != 1 || p.Links[0].CountedFor == nil || len(p.Links[0].CountedFor) > 0 {
			t.Fatal("link manifest was not narrowed")
		}
	})
}

// A link's entry carries its birth: the time it was written and the trust
// cursor read in that transaction. Re-anchoring, undoing and a later removal
// keep both; writing the link again is another birth.
func TestLinkEntryKeepsBirth(t *testing.T) {
	born := time.Unix(1780000000, 0).UTC()
	bind := func(subject string, anchors ...string) OIDCLink {
		l := OIDCLink{UserID: "a", Provider: "p", ProviderUserID: subject}
		l.Provenance = l.BindLink(mfa.Credential{ProviderAnchor: "idp:p", AccountCap: mfa.Anchors{"idp:p", "idp:q"}, Anchors: anchors}, born)
		return l
	}
	manifest := func() *AccountProvenance {
		p := &AccountProvenance{}
		p.RecordLink(bind("other", "idp:p"), born, 3)
		p.RecordLink(bind("sub", "idp:p", "idp:q"), born, 7)
		return p
	}
	entry := func(t *testing.T, p *AccountProvenance) LinkEntry {
		t.Helper()
		e := p.LinkEntry("p", "sub")
		if e == nil {
			t.Fatal("the manifest lost the link")
		}
		return *e
	}
	birth := func(t *testing.T, e LinkEntry, at time.Time, from int64) {
		t.Helper()
		if !e.WrittenAt.Equal(at) || e.TrustFrom != from {
			t.Fatalf("birth = (%v, %d), want (%v, %d)", e.WrittenAt, e.TrustFrom, at, from)
		}
	}
	t.Run("Narrowed", func(t *testing.T) {
		p := manifest()
		if !p.NarrowLink(bind("sub", "idp:q")) {
			t.Fatal("a recorded link was not narrowed")
		}
		e := entry(t, p)
		birth(t, e, born, 7)
		if !reflect.DeepEqual(e.CountedFor, mfa.Anchors{"idp:q"}) {
			t.Fatalf("counted for %v after the narrowing", e.CountedFor)
		}
		if p.NarrowLink(bind("unlisted", "idp:q")) || len(p.Links) != 2 {
			t.Fatal("narrowing listed a link the manifest does not hold")
		}
	})
	t.Run("Restored", func(t *testing.T) {
		p := manifest()
		prior := entry(t, p)
		p.RecordLink(bind("sub", "idp:p"), born.Add(time.Hour), 9)
		birth(t, entry(t, p), born.Add(time.Hour), 9)
		p.RestoreLink(prior)
		if got := entry(t, p); !reflect.DeepEqual(got, prior) || len(p.Links) != 2 {
			t.Fatalf("restored %+v, want %+v", got, prior)
		}
		p.RemoveLink("p", "sub", true, born)
		p.RestoreLink(prior)
		if got := entry(t, p); !reflect.DeepEqual(got, prior) {
			t.Fatalf("restored %+v after a removal, want %+v", got, prior)
		}
	})
	t.Run("Removed", func(t *testing.T) {
		p := manifest()
		p.RemoveLink("p", "sub", false, born.Add(time.Hour))
		if len(p.Removed) != 1 || p.LinkEntry("p", "sub") != nil {
			t.Fatalf("removed %+v, links %+v", p.Removed, p.Links)
		}
		birth(t, p.Removed[0], born, 7)
	})
	t.Run("ACopy", func(t *testing.T) {
		p := manifest()
		e := p.LinkEntry("p", "sub")
		e.CountedFor[0], e.TrustFrom = "forged", 99
		if got := entry(t, p); got.TrustFrom != 7 || got.CountedFor[0] == "forged" {
			t.Fatal("the entry handed out aliases the manifest")
		}
		if (*AccountProvenance)(nil).LinkEntry("p", "sub") != nil {
			t.Fatal("an account without provenance lists a link")
		}
	})
}

// The loss state survives the stored form byte for byte: the provenance is
// the exact sub-document its own compare-and-set reads back.
func TestProtectionStateRoundTrip(t *testing.T) {
	now := time.Unix(1780000000, 0).UTC()
	stored := func(t *testing.T, p AccountProvenance) (bson.Raw, AccountProvenance) {
		t.Helper()
		raw, err := bson.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		var back AccountProvenance
		if err = bson.Unmarshal(raw, &back); err != nil {
			t.Fatal(err)
		}
		again, err := bson.Marshal(back)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(raw, again) {
			t.Fatalf("a decoded provenance encodes to other bytes:\n%v\n%v", bson.Raw(raw), bson.Raw(again))
		}
		return raw, back
	}
	full := AccountProvenance{ProtectionEndedSeq: 12,
		FlagKept: &mfa.KeptFlag{At: now, Cause: mfa.ProtectionVoid, VoidLinks: []string{"l1", "l2"}},
		TrustSeen: []mfa.TrustMark{{Key: mfa.OrgKey("o", "a"), Voids: 2},
			{Key: mfa.DeploymentKey("a"), Voids: 1}}}
	t.Run("Stored", func(t *testing.T) {
		_, back := stored(t, full)
		if back.ProtectionEndedSeq != 12 || !reflect.DeepEqual(back.FlagKept, full.FlagKept) || !reflect.DeepEqual(back.TrustSeen, full.TrustSeen) {
			t.Fatalf("read back %+v", back)
		}
	})
	t.Run("AbsentWhenEmpty", func(t *testing.T) {
		raw, back := stored(t, AccountProvenance{})
		for _, field := range []string{"protection_ended_seq", "flag_kept", "trust_seen"} {
			if raw.Lookup(field).Type != 0 {
				t.Fatalf("an account that lost nothing stores %s", field)
			}
		}
		if back.FlagKept != nil || back.TrustSeen != nil {
			t.Fatalf("read back %+v", back)
		}
	})
	t.Run("UnknownCause", func(t *testing.T) {
		p := full
		p.FlagKept = &mfa.KeptFlag{Cause: "a_later_act"}
		if _, back := stored(t, p); back.FlagKept == nil || back.FlagKept.Cause != "a_later_act" {
			t.Fatalf("a cause this binary does not know read back as %+v", back.FlagKept)
		}
	})
	t.Run("Clone", func(t *testing.T) {
		clone := full.Clone()
		clone.FlagKept.VoidLinks[0], clone.TrustSeen[0].Voids = "forged", 99
		if full.FlagKept.VoidLinks[0] != "l1" || full.TrustSeen[0].Voids != 2 {
			t.Fatal("a clone aliases the loss state")
		}
	})
	t.Run("Marked", func(t *testing.T) {
		p := full.Clone()
		p.Mark()
		if !p.Marked || p.FlagKept != nil || p.ProtectionEndedSeq != 12 {
			t.Fatalf("marked to %+v: its designated password proves the first enrolment, not the reset path", p)
		}
		p.FlagKept = full.FlagKept.Clone()
		p.Mark()
		if p.FlagKept == nil {
			t.Fatal("confirming a marking wrote to the account")
		}
	})
}
