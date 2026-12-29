package auth

import (
	"bytes"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
)

// TestMixedFleetProvenance: what a binary of this slice leaves in an
// account an older pod may read and write next.
func TestMixedFleetProvenance(t *testing.T)      { mixedFleetProvenance(t, memoryActPods) }
func TestMongoMixedFleetProvenance(t *testing.T) { mixedFleetProvenance(t, mongoActPods) }

// provenance is the member's provenance in its stored encoding.
func (w *flaggedWorld) provenance() bson.Raw {
	w.Helper()
	db := w.a.records.backfill.DB
	if db == nil {
		raw, err := bson.Marshal(w.stored())
		checkRecord(w.T, err)
		return raw
	}
	doc, err := db.Collection("users").FindOne(w.Context(), bson.M{"_id": w.u.ID}).Raw()
	checkRecord(w.T, err)
	raw, ok := doc.Lookup("provenance").DocumentOK()
	if !ok {
		w.Fatal("the stored account has no provenance")
	}
	return raw
}

func mixedFleetProvenance(t *testing.T, pods atomicPods) {
	// Step-ups armed, idp-trust not, and no provider flagged: whatever adds
	// or takes away a link or a factor leaves the fields an older pod knows,
	// and no others. The shared sequence has moved, so that a cursor written
	// by mistake shows.
	dormant := func(t *testing.T) (w *flaggedWorld, older func(after string)) {
		w = newFlaggedWorld(t, pods)
		armProofs(*w.now, w.a, w.b)
		w.revises(mfa.PlatformScope(), mfa.PolicySpec{})
		return w, func(after string) {
			w.Helper()
			raw := w.provenance()
			for _, field := range []string{"protection_ended_seq", "flag_kept", "trust_seen"} {
				if raw.Lookup(field).Type != 0 {
					t.Fatalf("%s: the account stores %s: %v", after, field, raw)
				}
			}
			for _, list := range []string{"links", "removed"} {
				entries, ok := raw.Lookup(list).ArrayOK()
				if !ok {
					continue
				}
				values, err := entries.Values()
				checkRecord(t, err)
				for _, v := range values {
					if v.Document().Lookup("trust_from").Type != 0 {
						t.Fatalf("%s: an entry of %s stores trust_from: %v", after, list, v)
					}
				}
			}
			if rec := w.record("sso"); rec.OnHistory() || rec.ChangeSeq != 0 || rec.Voids != 0 {
				t.Fatalf("%s: a provider no one flagged has a trust history: %+v", after, rec)
			}
			if ended, kept := w.reported("mfa.protection_ended"), w.reported("mfa.protection_kept"); ended != 0 || kept != 0 {
				t.Fatalf("%s: %d mfa.protection_ended rows and %d mfa.protection_kept", after, ended, kept)
			}
		}
	}
	t.Run("RolloutWritesNothingNew/RecordLost", func(t *testing.T) {
		// The record of the vanished link's provider is gone too: the
		// protection it may have given is kept in the field an older pod
		// honours, and in no other.
		w, older := dormant(t)
		w.link("sso")
		w.losesRecord("sso")
		w.oldBinaryRemoves("sso")
		w.folds(w.a)
		if p := w.stored(); len(p.Links) != 0 || !p.Sticky {
			t.Fatalf("the gone link left %d entries, sticky %v", len(p.Links), p.Sticky)
		}
		older("a gone link whose provider's record is lost")
	})
	t.Run("RolloutWritesNothingNew", func(t *testing.T) {
		w, older := dormant(t)
		_, link := w.link("sso")
		if len(w.stored().Links) != 1 {
			t.Fatal("premise: the manifest lists no link")
		}
		older("a link")
		checkRecord(t, w.b.UndoLinkWrite(t.Context(), link))
		older("the link flow's undo")

		id, _ := w.link("sso")
		*w.now = w.now.Add(time.Minute)
		owner, _, uri := enrollForRemoval(t, w.a, id)
		older("an enrolment")
		w.ownerRemovesFactors(owner, uri)
		w.protected(false, "after the owner's own removals")
		older("the end of the account's protection")

		id = w.signIn(w.a, challengeFixturePassword)
		ext := w.external("sso")
		checkRecord(t, w.a.UnlinkExternal(WithIdentity(t.Context(), id), w.u.ID, ext.Provider, ext.Subject))
		w.unlinked("sso", "after the unlink")
		older("an unlink")

		id, _ = w.link("sso")
		w.reuse(w.b, id)
		older("a refresh token's reuse")

		w.link("sso")
		for _, status := range []identity.UserStatus{identity.UserStatusDisabled, identity.UserStatusActive} {
			u, _ := w.facts(w.a)
			_, _, err := w.b.ChangeAccount(t.Context(), w.administrator(), u, identity.UserPatch{Status: &status})
			checkRecord(t, err)
		}
		older("an administrator's disable")

		w.link("sso")
		w.oldBinaryRemoves("sso")
		w.folds(w.a)
		if len(w.stored().Links) != 0 {
			t.Fatal("premise: the gone link is still listed")
		}
		older("a link an older binary removed")

		w.adminReset()
		older("an administrator's reset")
	})
	t.Run("TrustSeenStableEncoding", func(t *testing.T) {
		// Two pods absorb two providers' voids in either order: the marks
		// encode to the same bytes, for the provenance's compare-and-set
		// matches the exact stored sub-document, and a read or an act with
		// nothing to absorb writes them as they are.
		marks := func(first, second string) bson.RawValue {
			w := newFlaggedWorld(t, pods)
			w.arm()
			w.bind("sso2", "https://second.example")
			for _, slug := range []string{"sso", "sso2"} {
				w.link(slug)
			}
			for _, slug := range []string{"sso", "sso2"} {
				w.flag(slug)
			}
			for i, slug := range []string{first, second} {
				pod := []*Service{w.a, w.b}[i]
				w.voided(w.rotate(slug, "rotated", w.a))
				w.folds(pod)
				w.absorbed(slug, 1, 1)
			}
			settled := w.provenance()
			w.folds(w.a)
			w.folds(w.b)
			if got := w.provenance(); !bytes.Equal(got, settled) {
				t.Fatalf("a read with nothing to absorb wrote\n%v\nover\n%v", got, settled)
			}
			w.commits(w.b, challengeFixturePassword)
			if got := w.provenance().Lookup("trust_seen"); !got.Equal(settled.Lookup("trust_seen")) {
				t.Fatalf("an act with nothing to absorb wrote the marks %v over %v", got, settled.Lookup("trust_seen"))
			}
			return settled.Lookup("trust_seen")
		}
		one, other := marks("sso", "sso2"), marks("sso2", "sso")
		if values, err := one.Array().Values(); err != nil || len(values) != 2 || !one.Equal(other) {
			t.Fatalf("the marks depend on the order of the voids: %v and %v (%v)", one, other, err)
		}
		var decoded struct {
			Marks []mfa.TrustMark `bson:"m"`
		}
		raw, err := bson.Marshal(bson.M{"m": one})
		checkRecord(t, err)
		checkRecord(t, bson.Unmarshal(raw, &decoded))
		if decoded.Marks[0].Key >= decoded.Marks[1].Key {
			t.Fatalf("the marks are not sorted by key: %+v", decoded.Marks)
		}
	})
}
