package mfa

import (
	"slices"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestActionExcludeProvider(t *testing.T) {
	org := OrgKey("X", "q")
	for name, tc := range map[string]struct {
		keys    []ProviderKey
		slugs   []string
		anchors Anchors
		named   bool
	}{
		"Deployment": {[]ProviderKey{DeploymentKey("sso")}, []string{"sso"}, nil, true},
		"Org":        {[]ProviderKey{org}, []string{"q"}, Anchors{string(org)}, true},
		"SortedOnce": {[]ProviderKey{org, DeploymentKey("a"), org}, []string{"a", "q"}, Anchors{string(org)}, true},
		"Unknown":    {[]ProviderKey{ProviderKey(ProviderAnchor("", "q"))}, nil, nil, false},
	} {
		t.Run(name, func(t *testing.T) {
			var a Action
			for _, k := range tc.keys {
				if a.ExcludeProvider(k) != tc.named {
					t.Fatalf("%s names a provider: %t", k, !tc.named)
				}
			}
			if !slices.Equal(a.ExcludeProviders, tc.slugs) || !slices.Equal(a.ExcludeAnchors, tc.anchors) {
				t.Fatalf("excludes %v and %v", a.ExcludeProviders, a.ExcludeAnchors)
			}
		})
	}
	t.Run("SharesNoStorage", func(t *testing.T) {
		backing := []string{"b", "z"}
		a := Action{ExcludeProviders: backing[:1]}
		a.ExcludeProvider(DeploymentKey("a"))
		if !slices.Equal(backing, []string{"b", "z"}) {
			t.Fatalf("wrote through the caller's slice: %v", backing)
		}
	})
}

// providerAct is a step-up on org X's sign-in configuration by an account
// holding creds, with every proof of its opening aged out.
func providerAct(t *testing.T, f fixture, edit func(*Action), creds ...Credential) Request {
	t.Helper()
	r := f.next(t, f.open(creds...), StepUp)
	r.Now = r.Now.Add(2 * time.Hour)
	r.Scope, r.Category, r.StepUpArmed = f.x, SignInConfig, true
	r.Action = Action{Operation: "provider_trust", Target: "q", Scope: f.x, Destination: f.x, Use: StepUp, Category: SignInConfig, Authority: "org"}
	edit(&r.Action)
	r.ExcludeProviders, r.ExcludeAnchors = r.Action.ExcludeProviders, r.Action.ExcludeAnchors
	r.Untainted, r.TakesOthers = r.Action.Untainted, r.Action.TakesOthers
	return r
}

// A widening counts no proof that sits on an anchor, the org's other
// provider's included, and asks for none (ADR-191 §3).
func TestUntaintedAction(t *testing.T) {
	f := gateFixture()
	untainted := func(a *Action) { a.Untainted = true }
	t.Run("OtherProviderOfTheOrg", func(t *testing.T) {
		other := Credential{ID: "O", Version: 1, Method: KindLink, Level: AAL1, Provider: "p", ProviderAnchor: f.p, Anchors: Anchors{f.p}}
		for _, tc := range []struct {
			edit   func(*Action)
			offers []string
			want   Outcome
		}{
			{func(*Action) {}, []string{other.ID}, Full},
			{untainted, nil, StepUpRequired},
		} {
			r := providerAct(t, f, tc.edit, other)
			if got := offerEvaluate(r).Candidates; !slices.Equal(got, tc.offers) {
				t.Fatalf("untainted=%t: offered %v, want %v", r.Untainted, got, tc.offers)
			}
			fresh := other.Proof(r.Now)
			fresh.AssertedTime = true
			r.Verified = []Proof{fresh}
			expectGate(t, r, tc.want)
		}
	})
	t.Run("CleanProofMeets", func(t *testing.T) {
		r := providerAct(t, f, untainted, f.password)
		if got := offerEvaluate(r).Candidates; !slices.Equal(got, []string{f.password.ID}) {
			t.Fatalf("offered %v", got)
		}
		r.Verified = []Proof{f.password.Proof(r.Now)}
		if d := expectGate(t, r, Full); !d.Verdict.Authority().Untainted() {
			t.Fatal("a widening's authority carries an anchor")
		}
	})
}

// An act that takes a source of protection from another account owes a held
// or a multi-factor proof, whatever its actor holds (ADR-191 §3).
// A flow is spent by an exact match of its stored binding: an action that
// sets neither term is stored as a binary without them stores it.
func TestActionTermsStoredWhenSet(t *testing.T) {
	keys := func(a Action) (untainted, takes bool) {
		t.Helper()
		b, err := bson.Marshal(a)
		if err != nil {
			t.Fatal(err)
		}
		var back Action
		if err := bson.Unmarshal(b, &back); err != nil || !back.Equal(a) {
			t.Fatalf("stored as %+v, %v", back, err)
		}
		_, uerr := bson.Raw(b).LookupErr("untainted")
		_, terr := bson.Raw(b).LookupErr("takesothers")
		return uerr == nil, terr == nil
	}
	for _, a := range []Action{{Target: "x"}, {Target: "x", Untainted: true}, {Target: "x", TakesOthers: true}} {
		if untainted, takes := keys(a); untainted != a.Untainted || takes != a.TakesOthers {
			t.Fatalf("%+v is stored with untainted %t, takesothers %t", a, untainted, takes)
		}
	}
}

func TestOwedTakesOthers(t *testing.T) {
	f := gateFixture()
	takes := func(a *Action) { a.TakesOthers = true }
	t.Run("UnenrolledActorPrimaryOnlyRefused", func(t *testing.T) {
		r := providerAct(t, f, takes, f.password)
		if got := offerEvaluate(r).Candidates; len(got) != 0 {
			t.Fatalf("offered %v", got)
		}
		r.Verified = []Proof{f.password.Proof(r.Now)}
		expectGate(t, r, StepUpRequired)
	})
	t.Run("UnsetUnchanged", func(t *testing.T) {
		r := providerAct(t, f, func(*Action) {}, f.password)
		r.Verified = []Proof{f.password.Proof(r.Now)}
		expectGate(t, r, Full)
	})
	t.Run("EnrolledActorHeldMeets", func(t *testing.T) {
		r := providerAct(t, f, takes, f.password, f.totp)
		if got := offerEvaluate(r).Candidates; !slices.Equal(got, []string{f.totp.ID}) {
			t.Fatalf("offered %v", got)
		}
		r.Verified = []Proof{f.totp.Proof(r.Now)}
		expectGate(t, r, Full)
	})
	t.Run("UnenrolledActorMultiFactorMeets", func(t *testing.T) {
		w := newDeploymentWorld(t, true)
		r := w.open(w.proof(true))
		d := expectGate(t, r, Full)
		r.Carried, r.Verified, r.Use = d.Verdict.Assurance(), nil, StepUp
		r.Scope, r.Category = w.y, SignInConfig
		r.Action = Action{Operation: "provider_trust", Target: "q", Scope: w.y, Destination: w.y, Use: StepUp, Category: SignInConfig, Authority: "org", TakesOthers: true}
		r.TakesOthers = true
		expectGate(t, r, Full)
		weak := r
		weak.Carried.Proofs = cloneProofs(r.Carried.Proofs)
		weak.Carried.Proofs[0].IdP = nil
		expectGate(t, weak, StepUpRequired)
	})
}

// The evaluator refuses a request that lost what its action asks.
func TestActionTermsReachTheRequest(t *testing.T) {
	f := gateFixture()
	for name, lose := range map[string]func(*Request){
		"Untainted":   func(r *Request) { r.Untainted = false },
		"TakesOthers": func(r *Request) { r.TakesOthers = false },
	} {
		t.Run(name, func(t *testing.T) {
			r := providerAct(t, f, func(a *Action) { a.Untainted, a.TakesOthers = true, true }, f.password, f.totp)
			r.Verified = []Proof{f.totp.Proof(r.Now)}
			expectGate(t, r, Full)
			lose(&r)
			expectGate(t, r, Refused)
		})
	}
}
