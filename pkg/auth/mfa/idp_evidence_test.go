package mfa

import (
	"bytes"
	"encoding/json"
	"reflect"
	"slices"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

var evidenceAt = time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)

const (
	idpOrg      = "Y"
	idpSlug     = "p"
	idpIssuer   = "https://idp.example"
	idpBinding  = "binding-digest-1"
	idpEpoch    = 3
	idpJWKSURL  = "https://idp.example/jwks"
	idpProvider = idpSlug
)

func idpKey() ProviderKey { return OrgKey(idpOrg, idpSlug) }
func idpAnchor() string   { return ProviderAnchor(idpOrg, idpSlug) }
func testEvidence() IdPEvidence {
	return IdPEvidence{
		Provider: idpProvider, TrustKey: idpKey(), Issuer: idpIssuer, AMR: []string{"fido"},
		Alg: "PS384", KeyID: "k1", KeyUse: "sig", JWKSURL: idpJWKSURL, KeyClasses: []Class{ClassInterim},
		Binding: idpBinding, Epoch: idpEpoch, VerifiedAt: evidenceAt, ExchangeHTTPS: true,
	}
}

// testTrust is a flagged provider trust the test evidence describes.
func testTrust() IdPTrust {
	return IdPTrust{Key: idpKey(), Issuer: idpIssuer, Binding: idpBinding, Epoch: idpEpoch,
		Flagged: true, Assessable: true, Family: FamilyEntra, RequiredAMR: [][]string{{"fido"}}, TransportOK: true}
}

func TestIdPEvidenceStructural(t *testing.T) {
	if !testEvidence().valid() {
		t.Fatal("the minted fixture is not valid")
	}
	empty := testEvidence()
	empty.AMR = []string{}
	empty.AMRMalformed = true
	if !empty.valid() {
		t.Fatal("an empty amr (a malformed claim) is not valid")
	}
	for _, tc := range []struct {
		name string
		edit func(*IdPEvidence)
	}{
		{"NoProvider", func(e *IdPEvidence) { e.Provider = "" }},
		{"NoTrustKey", func(e *IdPEvidence) { e.TrustKey = "" }},
		{"NoIssuer", func(e *IdPEvidence) { e.Issuer = "" }},
		{"NoBinding", func(e *IdPEvidence) { e.Binding = "" }},
		{"NegativeEpoch", func(e *IdPEvidence) { e.Epoch = -1 }},
		{"NilAMR", func(e *IdPEvidence) { e.AMR = nil }},
		{"UnsortedAMR", func(e *IdPEvidence) { e.AMR = []string{"pwd", "fido"} }},
		{"DuplicateAMR", func(e *IdPEvidence) { e.AMR = []string{"fido", "fido"} }},
		{"NilKeyClasses", func(e *IdPEvidence) { e.KeyClasses = nil }},
		{"UnsortedKeyClasses", func(e *IdPEvidence) { e.KeyClasses = []Class{ClassPQ, ClassInterim} }},
		{"MalformedWithValues", func(e *IdPEvidence) { e.AMRMalformed = true }},
		{"NoVerifiedAt", func(e *IdPEvidence) { e.VerifiedAt = time.Time{} }},
		{"SubMillisecond", func(e *IdPEvidence) { e.VerifiedAt = e.VerifiedAt.Add(time.Microsecond) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ev := testEvidence()
			tc.edit(&ev)
			if ev.valid() {
				t.Fatalf("valid accepts %+v", ev)
			}
		})
	}
}

func TestIdPEvidenceClone(t *testing.T) {
	t.Run("Nil", func(t *testing.T) {
		var ev *IdPEvidence
		if ev.Clone() != nil {
			t.Fatal("a nil evidence clones to non-nil")
		}
	})
	t.Run("Deep", func(t *testing.T) {
		ev := testEvidence()
		c := ev.Clone()
		c.AMR[0] = "x"
		c.KeyClasses[0] = ClassLegacy
		if ev.AMR[0] != "fido" || ev.KeyClasses[0] != ClassInterim {
			t.Fatalf("the clone shares its slices: %+v", ev)
		}
	})
	t.Run("ProofClone", func(t *testing.T) {
		ev := testEvidence()
		p := Proof{FactorID: "L", Method: KindLink, IdP: &ev}
		q := p.Clone()
		if q.IdP == p.IdP {
			t.Fatal("Proof.Clone shares the evidence pointer")
		}
		q.IdP.AMR[0] = "x"
		if p.IdP.AMR[0] != "fido" {
			t.Fatal("Proof.Clone shares the evidence's amr")
		}
	})
	t.Run("LinkEvidence", func(t *testing.T) {
		row := LinkEvidence{Version: 1, Evidence: testEvidence(), FirstSeen: evidenceAt}
		c := row.Clone()
		c.Evidence.AMR[0] = "x"
		if row.Evidence.AMR[0] != "fido" {
			t.Fatal("LinkEvidence.Clone shares the evidence's amr")
		}
	})
}

// encodeWithoutIdP is p's encoding by a struct with every field of Proof
// but IdP: the encoding a proof had before the field existed.
func encodeWithoutIdP(t *testing.T, p Proof) []byte {
	t.Helper()
	pt := reflect.TypeOf(p)
	var fields []reflect.StructField
	for i := range pt.NumField() {
		if f := pt.Field(i); f.Name != "IdP" {
			fields = append(fields, f)
		}
	}
	st := reflect.StructOf(fields)
	v := reflect.New(st).Elem()
	pv := reflect.ValueOf(p)
	for i := range st.NumField() {
		v.Field(i).Set(pv.FieldByName(st.Field(i).Name))
	}
	b, err := bson.Marshal(v.Interface())
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestIdPEvidenceRoundTrip(t *testing.T) {
	base := Proof{FactorID: "L", FactorVersion: 2, Method: KindLink, Level: AAL1, At: evidenceAt, Anchors: Anchors{idpAnchor()}, Challenge: 1, Opening: true}
	t.Run("AbsentEncodesAsBefore", func(t *testing.T) {
		got, err := bson.Marshal(base)
		if err != nil {
			t.Fatal(err)
		}
		if want := encodeWithoutIdP(t, base); !bytes.Equal(got, want) {
			t.Fatalf("a proof without evidence encodes differently:\n got %x\nwant %x", got, want)
		}
		j, err := json.Marshal(base)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(j, []byte(`"idp"`)) {
			t.Fatalf("a proof without evidence names idp in JSON: %s", j)
		}
	})
	t.Run("BSON", func(t *testing.T) {
		p := base
		ev := testEvidence()
		ev.Projected = true
		p.IdP = &ev
		b, err := bson.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		var back Proof
		if err := bson.Unmarshal(b, &back); err != nil {
			t.Fatal(err)
		}
		want := testEvidence()
		if back.IdP == nil || back.IdP.Projected || !SameEvidenceContent(*back.IdP, want) || !back.IdP.VerifiedAt.Equal(want.VerifiedAt) || !back.IdP.valid() {
			t.Fatalf("round trip gave %+v, want %+v (never projected)", back.IdP, want)
		}
	})
	t.Run("JSON", func(t *testing.T) {
		p := base
		ev := testEvidence()
		ev.Projected = true
		p.IdP = &ev
		b, err := json.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		var back Proof
		if err := json.Unmarshal(b, &back); err != nil {
			t.Fatal(err)
		}
		if back.IdP == nil || back.IdP.Projected || !SameEvidenceContent(*back.IdP, testEvidence()) {
			t.Fatalf("JSON round trip gave %+v", back.IdP)
		}
	})
	t.Run("MissingExchangeHTTPSFailsClosed", func(t *testing.T) {
		ev := testEvidence()
		raw, err := bson.Marshal(ev)
		if err != nil {
			t.Fatal(err)
		}
		var doc bson.D
		if err := bson.Unmarshal(raw, &doc); err != nil {
			t.Fatal(err)
		}
		doc = slices.DeleteFunc(doc, func(e bson.E) bool { return e.Key == "exchange_https" })
		raw, err = bson.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		var back IdPEvidence
		if err := bson.Unmarshal(raw, &back); err != nil {
			t.Fatal(err)
		}
		if back.ExchangeHTTPS {
			t.Fatal("a document without exchange_https decodes true")
		}
	})
}

func TestEvidenceDescribes(t *testing.T) {
	if !EvidenceDescribes(testTrust(), testEvidence()) {
		t.Fatal("the fixture's evidence does not describe its trust")
	}
	for _, tc := range []struct {
		name string
		edit func(*IdPTrust)
	}{
		{"Key", func(lt *IdPTrust) { lt.Key = OrgKey(idpOrg, "q") }},
		{"Issuer", func(lt *IdPTrust) { lt.Issuer = "https://other.example" }},
		{"Binding", func(lt *IdPTrust) { lt.Binding = "binding-digest-2" }},
		{"Epoch", func(lt *IdPTrust) { lt.Epoch++ }},
		{"ZeroTrust", func(lt *IdPTrust) { *lt = IdPTrust{} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lt := testTrust()
			tc.edit(&lt)
			if EvidenceDescribes(lt, testEvidence()) {
				t.Fatalf("evidence describes %+v", lt)
			}
		})
	}
}

// evidenceVariant is the test evidence with another content.
func evidenceVariant(at time.Time, amr ...string) IdPEvidence {
	ev := testEvidence()
	ev.VerifiedAt = at
	if amr != nil {
		ev.AMR = amr
	}
	return ev
}

func TestStepFor(t *testing.T) {
	t1, t2, t3, t4 := evidenceAt, evidenceAt.Add(time.Minute), evidenceAt.Add(2*time.Minute), evidenceAt.Add(3*time.Minute)
	a := evidenceVariant(t1, "fido")
	// The stored row installed a at t1 and observed it again at t3.
	stored := Observed(LinkEvidence{Version: 1, Evidence: a, FirstSeen: t1}, t3)
	lt := testTrust()
	b := func(at time.Time) IdPEvidence { return evidenceVariant(at, "fido", "pwd") }
	equalGreater, equalLesser := b(t3), evidenceVariant(t3, "hwk")
	if !evidenceAfter(equalGreater, stored.Evidence) || evidenceAfter(equalLesser, stored.Evidence) {
		// The fixture orders the two equal-millisecond variants on either
		// side of the stored content; swap them if the encoding orders
		// them the other way.
		equalGreater, equalLesser = equalLesser, equalGreater
	}
	if !evidenceAfter(equalGreater, stored.Evidence) || evidenceAfter(equalLesser, stored.Evidence) {
		t.Fatal("fixture: no variant on each side of the stored content at t3")
	}
	other := lt
	other.Epoch++
	for _, tc := range []struct {
		name    string
		stored  *LinkEvidence
		trust   IdPTrust
		version int64
		ev      IdPEvidence
		want    EvidenceStep
	}{
		{"Absent", nil, lt, 1, b(t2), EvidenceReplace},
		{"LaterIdentical", &stored, lt, 1, evidenceVariant(t4, "fido"), EvidenceObserve},
		{"LaterDifferent", &stored, lt, 1, b(t4), EvidenceReplace},
		// Later than the content's first sight, earlier than its latest:
		// the row holds a newer observation.
		{"Earlier", &stored, lt, 1, b(t2), EvidenceSkip},
		{"EqualIdentical", &stored, lt, 1, evidenceVariant(t3, "fido"), EvidenceSkip},
		{"EqualDifferentGreater", &stored, lt, 1, equalGreater, EvidenceReplace},
		{"EqualDifferentLesser", &stored, lt, 1, equalLesser, EvidenceSkip},
		{"OtherVersion", &stored, lt, 2, b(t2), EvidenceReplace},
		{"NotDescribing", &stored, other, 1, b(t2), EvidenceReplace},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := StepFor(tc.stored, tc.trust, tc.version, tc.ev); got != tc.want {
				t.Fatalf("StepFor = %d, want %d", got, tc.want)
			}
		})
	}
	t.Run("ObservedCopiesOnly", func(t *testing.T) {
		if stored.FirstSeen != t1 || !stored.Evidence.VerifiedAt.Equal(t3) || !SameEvidenceContent(stored.Evidence, a) || stored.Version != 1 {
			t.Fatalf("Observed moved more than the watermark: %+v", stored)
		}
	})
}

// perturb returns v's field i changed.
func perturb(t *testing.T, v reflect.Value) {
	t.Helper()
	switch v.Kind() {
	case reflect.String:
		v.SetString(v.String() + "x")
	case reflect.Bool:
		v.SetBool(!v.Bool())
	case reflect.Int64:
		v.SetInt(v.Int() + 1)
	case reflect.Slice:
		v.Set(reflect.Append(v, reflect.New(v.Type().Elem()).Elem()))
	case reflect.Struct:
		v.Set(reflect.ValueOf(v.Interface().(time.Time).Add(time.Millisecond)))
	default:
		t.Fatalf("no perturbation for %s", v.Kind())
	}
}

func TestEvidenceSameContentCoversEveryField(t *testing.T) {
	et := reflect.TypeOf(IdPEvidence{})
	for i := range et.NumField() {
		f := et.Field(i)
		t.Run(f.Name, func(t *testing.T) {
			x, y := testEvidence(), testEvidence()
			perturb(t, reflect.ValueOf(&y).Elem().Field(i))
			ignored := f.Name == "VerifiedAt" || f.Name == "Projected"
			if SameEvidenceContent(x, y) != ignored {
				t.Fatalf("SameEvidenceContent after a change of %s = %t, want %t", f.Name, !ignored, ignored)
			}
			if bytes.Equal(contentKey(x), contentKey(y)) != ignored {
				t.Fatalf("contentKey after a change of %s: equal = %t, want %t", f.Name, !ignored, ignored)
			}
		})
	}
	t.Run("Version", func(t *testing.T) {
		row := LinkEvidence{Version: 1, Evidence: testEvidence(), FirstSeen: evidenceAt}
		if got := StepFor(&row, testTrust(), 2, evidenceVariant(evidenceAt.Add(time.Minute))); got != EvidenceReplace {
			t.Fatalf("a later identical observation at another version steps %d, want a replace", got)
		}
	})
}

func TestProjectedNewest(t *testing.T) {
	link := Credential{ID: "L", Version: 2, Method: KindLink, Level: AAL1, Provider: idpProvider, ProviderAnchor: idpAnchor(), Anchors: Anchors{idpAnchor()}}
	hint := LinkEvidence{Version: 2, Evidence: evidenceVariant(evidenceAt.Add(2*time.Minute), "fido"), FirstSeen: evidenceAt}
	world := func(request IdPEvidence) evaluation {
		ev := request
		return evaluation{Request: Request{
			Now:     evidenceAt.Add(time.Hour),
			Account: Account{Credentials: []Credential{link}, IdPEvidence: map[string]LinkEvidence{"L": hint}},
			Carried: Assurance{Version: AssuranceVersion, Proofs: []Proof{{FactorID: "L", FactorVersion: 2, Method: KindLink, IdP: &ev}}},
		}}
	}
	check := func(t *testing.T, e evaluation, want IdPEvidence) {
		t.Helper()
		p := e.projected(link)
		if p.IdP == nil || !p.IdP.Projected || !p.AssertedTime || !SameEvidenceContent(*p.IdP, want) || !p.IdP.VerifiedAt.Equal(want.VerifiedAt) {
			t.Fatalf("projected %+v, want %+v projected", p.IdP, want)
		}
		if e.Carried.Proofs[0].IdP.Projected || e.Account.IdPEvidence["L"].Evidence.Projected {
			t.Fatal("projected marked its sources")
		}
	}
	t.Run("InRequestNewer", func(t *testing.T) {
		newer := evidenceVariant(evidenceAt.Add(3*time.Minute), "fido", "pwd")
		check(t, world(newer), newer)
	})
	t.Run("InRequestOlderThanWatermark", func(t *testing.T) {
		older := evidenceVariant(evidenceAt.Add(time.Minute), "fido", "pwd")
		check(t, world(older), hint.Evidence)
	})
	t.Run("EqualMillisecond", func(t *testing.T) {
		same := evidenceVariant(hint.Evidence.VerifiedAt, "fido", "pwd")
		want := hint.Evidence
		if evidenceAfter(same, want) {
			want = same
		}
		check(t, world(same), want)
	})
	t.Run("OtherVersionIgnored", func(t *testing.T) {
		e := world(testEvidence())
		e.Carried.Proofs[0].FactorVersion = 1
		e.Account.IdPEvidence = map[string]LinkEvidence{"L": {Version: 1, Evidence: testEvidence(), FirstSeen: evidenceAt}}
		if p := e.projected(link); p.IdP != nil {
			t.Fatalf("a projection takes evidence of another version: %+v", p.IdP)
		}
	})
	t.Run("NotALink", func(t *testing.T) {
		totp := Credential{ID: "T", Version: 1, Method: KindTOTP, Level: AAL2, Anchors: Anchors{}}
		if p := world(testEvidence()).projected(totp); p.IdP != nil || p.AssertedTime {
			t.Fatalf("a factor's projection carries link terms: %+v", p)
		}
	})
}

func TestWithIdPTrust(t *testing.T) {
	mk := func() Account {
		return Account{IdPTrust: map[string]IdPTrust{"L1": testTrust(), "L2": testTrust()}}
	}
	replaceL1 := func(id string, lt IdPTrust) (IdPTrust, bool) {
		if id != "L1" {
			return lt, false
		}
		lt.Flagged = false
		lt.RequiredAMR = [][]string{{"hwk"}}
		return lt, true
	}
	t.Run("ReceiverUnchanged", func(t *testing.T) {
		a := mk()
		got := a.withIdPTrust(replaceL1)
		if !reflect.DeepEqual(a, mk()) {
			t.Fatalf("withIdPTrust wrote through its receiver: %+v", a.IdPTrust)
		}
		if got.IdPTrust["L1"].Flagged || !reflect.DeepEqual(got.IdPTrust["L1"].RequiredAMR, [][]string{{"hwk"}}) {
			t.Fatalf("the replacement is missing: %+v", got.IdPTrust["L1"])
		}
	})
	t.Run("OtherLinksByValue", func(t *testing.T) {
		a := mk()
		got := a.withIdPTrust(replaceL1)
		if !reflect.DeepEqual(got.IdPTrust["L2"], a.IdPTrust["L2"]) {
			t.Fatalf("an untouched link changed: %+v", got.IdPTrust["L2"])
		}
		got.IdPTrust["L2"].RequiredAMR[0][0] = "x"
		if a.IdPTrust["L2"].RequiredAMR[0][0] != "fido" {
			t.Fatal("an untouched link shares its required_amr")
		}
	})
	t.Run("RequiredAMRNotShared", func(t *testing.T) {
		a := mk()
		shared := [][]string{{"hwk"}}
		got := a.withIdPTrust(func(id string, lt IdPTrust) (IdPTrust, bool) {
			lt.RequiredAMR = shared
			return lt, id == "L1"
		})
		got.IdPTrust["L1"].RequiredAMR[0][0] = "x"
		if shared[0][0] != "hwk" {
			t.Fatal("the result shares the replacement's required_amr")
		}
		var seen [][]string
		a.withIdPTrust(func(id string, lt IdPTrust) (IdPTrust, bool) {
			if id == "L1" {
				seen = lt.RequiredAMR
			}
			return lt, false
		})
		seen[0][0] = "x"
		if a.IdPTrust["L1"].RequiredAMR[0][0] != "fido" {
			t.Fatal("next's input shares the receiver's required_amr")
		}
	})
	t.Run("NilMap", func(t *testing.T) {
		if got := (Account{}).withIdPTrust(replaceL1); got.IdPTrust != nil {
			t.Fatal("a nil map gains entries")
		}
	})
}
