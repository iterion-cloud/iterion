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
		p.RecordLink(link, now)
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
		p.RecordLink(link, now)
		c.Anchors = mfa.Anchors{}
		link.Provenance = link.BindLink(c, now.Add(time.Second))
		p.RecordLink(link, now.Add(time.Second))
		if len(p.Links) != 1 || p.Links[0].CountedFor == nil || len(p.Links[0].CountedFor) > 0 {
			t.Fatal("link manifest was not narrowed")
		}
	})
}
