package mfa

import (
	"reflect"
	"slices"
	"testing"
	"time"
)

// The profile tells apart two credentials that differ in any field but the
// ID, or in any relation of the ID with the request: a field added to
// Credential and left out of the profile fails here, and a search would
// otherwise explore one of two credentials the evaluator tells apart.
func TestProfileHoldsEveryFieldAndRelation(t *testing.T) {
	now := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	base := Credential{ID: "T0", Version: 1, Method: KindTOTP, Class: Symmetric, Algorithm: SHA512, Transport: TransportPQ, Level: AAL2, Anchors: Anchors{}}
	r := Request{Now: now, Account: Account{Credentials: []Credential{base}}}
	key := func(r Request, c Credential, primary string) string {
		r.Account.Credentials = []Credential{c}
		return newProfiles(r, primary).byID[c.ID]
	}
	want := key(r, base, "")

	typ := reflect.TypeFor[Credential]()
	for i := range typ.NumField() {
		f := typ.Field(i)
		if f.Name == "ID" {
			continue
		}
		c := base.Clone()
		v := reflect.ValueOf(&c).Elem().Field(i)
		switch v.Kind() {
		case reflect.String:
			v.SetString(v.String() + "x")
		case reflect.Int64:
			v.SetInt(v.Int() + 1)
		case reflect.Bool:
			v.SetBool(!v.Bool())
		case reflect.Slice:
			if v.IsNil() {
				v.Set(reflect.MakeSlice(v.Type(), 0, 0))
			} else {
				v.Set(reflect.Zero(v.Type()))
			}
		default:
			t.Fatalf("field %s of kind %s: extend this test and the profile", f.Name, v.Kind())
		}
		if key(r, c, "") == want {
			t.Errorf("the profile ignores the field %s", f.Name)
		}
	}

	for _, id := range []string{"password", MailboxID, "P"} {
		c := base
		c.ID = id
		if key(r, c, "P") == key(r, base, "P") {
			t.Errorf("the profile ignores the ID %q compared by an offer", id)
		}
	}
	held := r
	held.Policy.awards = []Award{{Field: "totp_algorithms", Setter: "org:Y", At: "org:Y", ID: "T0", Version: 1, Minimum: AAL2, Until: now.Add(time.Hour)}}
	if key(held, base, "") == want {
		t.Error("the profile ignores the award (hold) that names the credential")
	}
	carried := r
	carried.Carried.Proofs = []Proof{base.Proof(now)}
	if key(carried, base, "") == want {
		t.Error("the profile ignores the carried proof that names the credential")
	}

	// A proof's profile holds what prepare takes from the proof itself.
	twin := base
	twin.ID = "T1"
	r.Account.Credentials = []Credential{base, twin}
	ps := newProfiles(r, "")
	p := base.Proof(now)
	for name, change := range map[string]func(*Proof){
		"time":     func(q *Proof) { q.At = q.At.Add(-time.Second) },
		"asserted": func(q *Proof) { q.AssertedTime = true },
		"replaced": func(q *Proof) { q.Replaced = true },
		"version":  func(q *Proof) { q.FactorVersion++ },
		"method":   func(q *Proof) { q.Method = KindRecovery },
		"anchors":  func(q *Proof) { q.Anchors = Anchors{"org:Y/github"} },
	} {
		q := p.Clone()
		change(&q)
		if ps.proof(q) == ps.proof(p) {
			t.Errorf("the proof's profile ignores its %s", name)
		}
	}
	// Twins share a profile; a set that names one credential twice, which
	// prepare refuses, never shares the key of a set naming both twins.
	if ps.byID["T0"] != ps.byID["T1"] {
		t.Fatal("fixture: twins with different profiles")
	}
	if ps.set([]Proof{p, p}, "") == ps.set([]Proof{p, twin.Proof(now)}, "") {
		t.Error("a set naming T0 twice shares the key of the set naming T0 and T1")
	}
}

// eachPair judges one pair per profile only where no primary shares an ID
// with a second credential: narrow reads two proofs of one ID as one
// credential, so a link "x" beside a TOTP "x" is not the pair its profile
// twin Lp makes with that TOTP. Here the TOTP counts at org Y only once a
// primary narrows its untrusted anchor away; Lp does, the links "x" (whose
// profile is Lp's) cannot, and only Lp and the TOTP are listed.
func TestEachPairJudgesAPrimarySharingASecondsIDOnItsOwn(t *testing.T) {
	now := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	y := ScopeForOrg("Y")
	snap := Snapshot{Current: map[string]Revision{
		y.PolicyKey(): {Key: y.PolicyKey(), Scope: y, Policy: PolicySpec{Roles: memberRule("org:member")}},
	}}
	lp := Credential{ID: "Lp", Version: 1, Method: KindLink, Level: AAL1, Provider: "github", ProviderAnchor: "org:Y/github", Anchors: Anchors{"org:Y/github"}}
	x := lp.Clone()
	x.ID = "x"
	totp := Credential{ID: "x", Version: 1, Method: KindTOTP, Level: AAL2, Class: Symmetric, Algorithm: SHA512, Transport: TransportPQ, Anchors: Anchors{"org:Q/github", "org:Y/github"}}
	f := Facts{Account: Account{Credentials: []Credential{lp, x, totp, x.Clone()}, Providers: Anchors{"org:Y/github", "org:Y/gitlab"}}, Memberships: []Membership{{y, "org:member"}}}
	r := Request{AccountID: "A", Root: "lineage", Use: Open, Scope: y, Account: f.Account, Policy: resolved(snap, f, y, "", now), RecordsArmed: true, Now: now}
	req := Requirement{Scope: y, Minimum: AAL2}
	e := evaluation{Request: r, gate: compiled, memo: &memo{}}
	for _, p := range []Credential{lp, x} {
		pair, _ := e.narrow([]Proof{p.Proof(now), totp.Proof(now)})
		if met := e.meets(req, pair); met != (p.ID == "Lp") {
			t.Fatalf("fixture: the pair (%s, the TOTP) meets the requirement: %t", p.ID, met)
		}
	}
	if ids, _, any := e.eachPair(req, e.held, true); !any || !slices.Equal(ids, []string{"Lp", "x"}) {
		t.Fatalf("eachPair lists %v (any %t), want Lp and the TOTP alone", ids, any)
	}
}
