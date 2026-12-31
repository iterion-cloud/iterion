package mfa

import (
	"slices"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// A step binding survives the store's BSON round trip: its first answer's
// time loses its sub-millisecond part and its anchors are stored as their
// union (sorted, each once), as the primary, the password and the other
// answers do, and the binding read back is equal to the one written.
func TestStepBindingFirstAnswerSurvivesABSONRoundTrip(t *testing.T) {
	now := time.Date(2026, 3, 1, 0, 0, 0, 123456789, time.UTC)
	primary := Proof{FactorID: "G", FactorVersion: 1, Method: KindLink, Level: AAL1, At: now.Add(-time.Minute), Anchors: Anchors{}, Challenge: 1}
	first := Proof{FactorID: "password", FactorVersion: 1, Method: KindPassword, Level: AAL1, At: now,
		Anchors: Anchors{"org:Y/github", "org:Q/github", "org:Y/github"}}
	action := Action{Operation: MeetBinding, Target: "A", Scope: ScopeForOrg("Y"), Destination: ScopeForOrg("Y"), Use: StepUp, Authority: "use"}
	b := Binding{UserID: "A", Root: "lineage", Use: StepUp, Scope: ScopeForOrg("Y"), Primary: primary,
		Step: &StepBinding{Action: action, AccessExpires: now.Add(time.Hour), First: &first}}
	if !b.valid() {
		t.Fatal("fixture: invalid step binding")
	}
	encoded, err := bson.Marshal(flow{ID: "f", Binding: b.clone()})
	if err != nil {
		t.Fatal(err)
	}
	var read flow
	if err := bson.Unmarshal(encoded, &read); err != nil {
		t.Fatal(err)
	}
	if !read.Binding.equal(b) || !b.equal(read.Binding) {
		t.Fatalf("the binding read back differs: first %+v, written %+v", *read.Binding.Step.First, first)
	}
	if got, want := read.Binding.Step.First.Anchors, (Anchors{"org:Q/github", "org:Y/github"}); !slices.Equal(got, want) {
		t.Fatalf("the first answer's anchors read back are %v, want their union %v", got, want)
	}
}
