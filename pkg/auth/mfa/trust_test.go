package mfa

import (
	"fmt"
	"math"
	"reflect"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/iterion-cloud/iterion/pkg/auth/idpbind"
)

var trustAt = time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)

const (
	issuerA      = "https://idp-a.example"
	issuerB      = "https://idp-b.example"
	googleIssuer = "https://accounts.google.com"
)

// configured is a binding as a provider's configuration names it.
func configured(issuer string) idpbind.Binding {
	return idpbind.Binding{Issuer: issuer, Discovery: issuer + "/.well-known/openid-configuration", ClientID: "client", Claims: "oidc-claims-v1"}
}

// discovered is configured with the JWKS a discovery observed.
func discovered(issuer, jwks string) idpbind.Binding {
	b := configured(issuer)
	b.JWKS, b.JWKSObserved = jwks, true
	return b
}

func configLive(b idpbind.Binding) Live {
	return Live{Binding: b.Config(), Row: RowPresent, Authoritative: true}
}

func fullLive(b idpbind.Binding) Live {
	return Live{Binding: b, Full: true, Row: RowPresent, Authoritative: true}
}

func knownWriter(time.Time, []string) bool { return true }

// stood is a record standing on b, written by a known writer.
func stood(key ProviderKey, b idpbind.Binding) ProviderTrust {
	return ProviderTrust{Key: key, Enabled: true, Binding: b, BindingDigest: b.Digest(), Revision: 1, CreatedAt: trustAt,
		Stamp: FactorStamp{Steps: WriterSteps(), WrittenAt: trustAt}}
}

func TestProviderKey(t *testing.T) {
	if DeploymentKey("sso") != "platform:sso" || OrgKey("o", "s") != "org:o/s" {
		t.Fatalf("keys: %q %q", DeploymentKey("sso"), OrgKey("o", "s"))
	}
	if string(OrgKey("o", "s")) != ProviderAnchor("o", "s") {
		t.Fatal("an org key is not the provider's anchor")
	}
	for key, want := range map[ProviderKey]struct {
		org, slug  string
		deployment bool
		ok         bool
	}{
		"platform:sso":   {"", "sso", true, true},
		"org:o/s":        {"o", "s", false, true},
		"platform:":      {"", "", true, false},
		"platform:a/b":   {"", "a/b", true, false},
		"org:o":          {"", "", false, false},
		"unknown:/s":     {"", "", false, false},
		"org:o/s/x":      {"", "", false, false},
		"something-else": {"", "", false, false},
	} {
		org, slug, deployment, ok := key.Parse()
		if org != want.org || slug != want.slug || deployment != want.deployment || ok != want.ok {
			t.Errorf("%q.Parse() = %q %q %v %v, want %+v", key, org, slug, deployment, ok, want)
		}
	}
}

func TestFlagRefused(t *testing.T) {
	org := OrgKey("o", "s")
	refused := func(t *testing.T, key ProviderKey, row RowState, issuer string, want bool) {
		t.Helper()
		if got := FlagRefused(key, row, configured(issuer)); got != want {
			t.Errorf("FlagRefused(%s, %d, %q) = %v, want %v", key, row, issuer, got, want)
		}
	}
	t.Run("Exact", func(t *testing.T) {
		refused(t, org, RowPresent, "https://accounts.google.com", true)
		refused(t, org, RowPresent, "accounts.google.com", true)
		refused(t, org, RowPresent, "https://github.com", true)
	})
	t.Run("TrailingSlash", func(t *testing.T) {
		refused(t, org, RowPresent, "https://accounts.google.com/", true)
		refused(t, org, RowPresent, "https://github.com//", true)
	})
	t.Run("UpperCaseHost", func(t *testing.T) {
		refused(t, org, RowPresent, "https://Accounts.Google.COM", true)
		refused(t, org, RowPresent, "HTTPS://GITHUB.COM", true)
	})
	t.Run("DefaultPort", func(t *testing.T) {
		refused(t, org, RowPresent, "https://accounts.google.com:443", true)
		refused(t, org, RowPresent, "https://github.com:443/", true)
	})
	t.Run("BareHost", func(t *testing.T) {
		refused(t, org, RowPresent, "Accounts.Google.com", true)
		refused(t, org, RowPresent, "accounts.google.com/", true)
	})
	t.Run("GitHubIssuer", func(t *testing.T) {
		refused(t, org, RowPresent, "https://github.com", true)
		refused(t, org, RowGitHub, issuerA, true)
		refused(t, DeploymentKey("github"), RowPresent, issuerA, true)
		refused(t, DeploymentKey("google"), RowPresent, issuerA, true)
	})
	t.Run("UnicodeLookalikeNotRefused", func(t *testing.T) {
		refused(t, org, RowPresent, "https://g\u0130thub.com", false)
		refused(t, org, RowPresent, "g\u0130thub.com", false)
		refused(t, org, RowPresent, "https://accounts.goo\u0261le.com", false)
	})
	t.Run("OtherPathNotRefused", func(t *testing.T) {
		refused(t, org, RowPresent, "https://accounts.google.com/tenant", false)
		refused(t, org, RowPresent, "https://github.com/enterprise", false)
		refused(t, org, RowPresent, "http://accounts.google.com", false)
		refused(t, org, RowPresent, "https://accounts.google.com:8443", false)
		refused(t, org, RowPresent, issuerA, false)
		refused(t, DeploymentKey("sso"), RowPresent, issuerA, false)
	})
}

func TestAssess(t *testing.T) {
	org, dep := OrgKey("o", "s"), DeploymentKey("sso")
	a := discovered(issuerA, "https://idp-a.example/keys")
	state := func(t *testing.T, r ProviderTrust, live Live, known WriterCheck, armed bool, want AssessState) Assessment {
		t.Helper()
		got := r.Assess(live, known, armed)
		if got.State != want {
			t.Fatalf("Assess = %d, want %d", got.State, want)
		}
		return got
	}
	t.Run("Absent", func(t *testing.T) { state(t, ProviderTrust{}, configLive(a), knownWriter, true, TrustAbsent) })
	t.Run("On", func(t *testing.T) {
		state(t, stood(org, a), configLive(a), knownWriter, true, TrustOn)
		state(t, stood(org, a), fullLive(a), knownWriter, true, TrustOn)
	})
	t.Run("Unarmed", func(t *testing.T) { state(t, stood(org, a), configLive(a), knownWriter, false, TrustOff) })
	t.Run("NotEnabled", func(t *testing.T) {
		r := stood(org, a)
		r.Enabled = false
		state(t, r, configLive(a), knownWriter, true, TrustOff)
	})
	t.Run("VoidPending", func(t *testing.T) {
		t.Run("ConfigMoved", func(t *testing.T) {
			state(t, stood(org, a), configLive(configured(issuerB)), knownWriter, true, TrustVoidPending)
		})
		t.Run("JWKSMoved", func(t *testing.T) {
			state(t, stood(org, a), fullLive(discovered(issuerA, "https://idp-a.example/other")), knownWriter, true, TrustVoidPending)
		})
		t.Run("Unobserved", func(t *testing.T) {
			state(t, stood(org, configured(issuerA)), configLive(a), knownWriter, true, TrustVoidPending)
		})
		t.Run("UnknownWriter", func(t *testing.T) {
			state(t, stood(org, a), configLive(a), func(time.Time, []string) bool { return false }, true, TrustVoidPending)
			state(t, stood(org, a), configLive(a), nil, true, TrustVoidPending)
		})
		// Every row state but a present row leaves a flag that stood pending;
		// a missing row and a GitHub gate, read with authority, end it.
		for _, tc := range []struct {
			name string
			row  RowState
			ends bool
		}{{"RowUnknown", 0, false}, {"RowAbsent", RowAbsent, true}, {"RowDeleted", RowDeleted, false}, {"RowGitHub", RowGitHub, true}} {
			t.Run(tc.name, func(t *testing.T) {
				for _, authoritative := range []bool{true, false} {
					got := state(t, stood(org, a), Live{Row: tc.row, Authoritative: authoritative}, knownWriter, true, TrustVoidPending)
					if ends := got.Materialize != nil; ends != (tc.ends && authoritative) || ends && *got.Materialize != (BindingOutcome{OutcomeVoid, CauseRowAbsent}) {
						t.Fatalf("authoritative %v: materializes %+v", authoritative, got.Materialize)
					}
				}
			})
		}
	})
	t.Run("MovedOntoRefusedIssuerIsVoidPending", func(t *testing.T) {
		for name, key := range map[string]ProviderKey{"Org": org, "Deployment": dep} {
			t.Run(name, func(t *testing.T) {
				got := state(t, stood(key, a), configLive(configured(googleIssuer)), knownWriter, true, TrustVoidPending)
				if got.Materialize == nil || *got.Materialize != (BindingOutcome{OutcomeVoid, CauseConfigMoved}) {
					t.Fatalf("a move onto a refused issuer materializes %+v, want Void(config_moved)", got.Materialize)
				}
			})
		}
	})
	t.Run("VoidedOntoRefusedIssuerIsOff", func(t *testing.T) {
		live := configLive(configured(googleIssuer))
		voided, out := normalize(stood(org, a), live, trustAt)
		if out.Kind != OutcomeVoid || voided.Enabled || voided.Voids != 1 {
			t.Fatalf("void %+v -> %+v", out, voided)
		}
		state(t, voided, live, knownWriter, true, TrustOff)
	})
	// A binding is built in the bound form: two issuers that differ only
	// in userinfo or in a Unicode letter a case mapping would fold are two
	// bindings.
	t.Run("BoundFormKeepsDistinctIssuersApart", func(t *testing.T) {
		bound := func(raw string) idpbind.Binding {
			return idpbind.Binding{Issuer: idpbind.Issuer(raw), Discovery: idpbind.Canonical(raw + "/.well-known/openid-configuration"),
				JWKS: idpbind.Canonical(raw + "/keys"), ClientID: "client", Claims: "oidc-claims-v1", JWKSObserved: true}
		}
		for _, pair := range [][2]string{
			{"https://Alice@idp.example", "https://alice@idp.example"},
			{"https://login.corp-idp.com", "https://login.corp-\u0130dp.com"},
		} {
			state(t, stood(org, bound(pair[0])), fullLive(bound(pair[1])), knownWriter, true, TrustVoidPending)
		}
	})
	t.Run("UnboundLiveNeverConfirms", func(t *testing.T) {
		r := stood(org, idpbind.Binding{JWKSObserved: true})
		state(t, r, Live{Row: RowPresent, Authoritative: true}, knownWriter, true, TrustVoidPending)
	})
	t.Run("SetAnywayIsOff", func(t *testing.T) {
		g := discovered(googleIssuer, "https://www.googleapis.com/oauth2/v3/certs")
		gh := discovered("https://github.com", "https://github.com/keys")
		t.Run("GoogleIssuer", func(t *testing.T) { state(t, stood(org, g), configLive(g), knownWriter, true, TrustOff) })
		t.Run("GitHubIssuer", func(t *testing.T) { state(t, stood(org, gh), configLive(gh), knownWriter, true, TrustOff) })
		t.Run("DeploymentGoogle", func(t *testing.T) {
			state(t, stood(DeploymentKey("google"), a), configLive(a), knownWriter, true, TrustOff)
		})
		t.Run("KindGitHub", func(t *testing.T) {
			state(t, stood(org, idpbind.Binding{}), Live{Row: RowGitHub, Authoritative: true}, knownWriter, true, TrustOff)
		})
	})
	// The oracle is R3-F1's enumerated list for a Config-only live (normalize
	// row (a)'s Void and row_absent) plus the full live's JWKS move, never the
	// predicate itself.
	t.Run("Materialize", func(t *testing.T) {
		voidOf := func(c BindingCause) *BindingOutcome { return &BindingOutcome{OutcomeVoid, c} }
		unknown := func(time.Time, []string) bool { return false }
		for name, tc := range map[string]struct {
			rec   ProviderTrust
			live  Live
			known WriterCheck
			want  *BindingOutcome
		}{
			"ConfigOnlyIsR3F1Set/ConfigMoved":          {stood(org, a), configLive(configured(issuerB)), knownWriter, voidOf(CauseConfigMoved)},
			"ConfigOnlyIsR3F1Set/RowAbsent":            {stood(org, a), Live{Row: RowAbsent, Authoritative: true}, knownWriter, voidOf(CauseRowAbsent)},
			"ConfigOnlyIsR3F1Set/RowDeleted":           {stood(org, a), Live{Row: RowDeleted, Authoritative: true}, knownWriter, nil},
			"ConfigOnlyIsR3F1Set/NotAuthoritative":     {stood(org, a), Live{Binding: configured(issuerB), Row: RowPresent}, knownWriter, nil},
			"ConfigOnlyIsR3F1Set/UnknownWriterMoved":   {stood(org, a), configLive(configured(issuerB)), unknown, voidOf(CauseConfigMoved)},
			"FullJWKSMoved":                            {stood(org, a), fullLive(discovered(issuerA, "https://idp-a.example/other")), knownWriter, voidOf(CauseJWKSMoved)},
			"FullUnobserved":                           {stood(org, configured(issuerA)), fullLive(a), knownWriter, voidOf(CauseUnobserved)},
			"UnknownWriterNever/ConfigOnly":            {stood(org, a), configLive(a), unknown, nil},
			"UnknownWriterNever/Full":                  {stood(org, a), fullLive(a), unknown, nil},
			"UnobservedConfigOnlyNever":                {stood(org, configured(issuerA)), configLive(a), knownWriter, nil},
			"ConfigOnlyIsR3F1Set/MovedOntoGoogle/Void": {stood(dep, a), configLive(configured(googleIssuer)), knownWriter, voidOf(CauseConfigMoved)},
		} {
			t.Run(name, func(t *testing.T) {
				got := tc.rec.Assess(tc.live, tc.known, true)
				if got.State != TrustVoidPending {
					t.Fatalf("state %d, want VoidPending", got.State)
				}
				if (got.Materialize == nil) != (tc.want == nil) || got.Materialize != nil && *got.Materialize != *tc.want {
					t.Fatalf("Materialize = %+v, want %+v", got.Materialize, tc.want)
				}
			})
		}
	})
}

// TestObserveVoidIffNormalizeVoid: observe voids exactly when normalize does,
// over every prior binding shape, every standing shape and every live, so a
// void ensureTrustCurrent predicts with normalize is always delivered by the
// observers' writer.
func TestObserveVoidIffNormalizeVoid(t *testing.T) {
	bindings := map[string]idpbind.Binding{
		"Unbound":         {},
		"BoundUnobserved": configured(issuerA),
		"BoundObserved":   discovered(issuerA, "https://idp-a.example/keys"),
	}
	standings := map[string]func(*ProviderTrust){
		"Stood":        func(r *ProviderTrust) { r.Enabled = true },
		"SettingsOnly": func(r *ProviderTrust) { r.RequiredAMR = [][]string{{"mfa"}}; r.Family = FamilyOkta },
		"Nothing":      func(*ProviderTrust) {},
		"SetAnyway":    func(r *ProviderTrust) { r.Enabled = true; r.Key = DeploymentKey("google") },
	}
	lives := map[string]Live{
		"ConfigOnlyA":      configLive(configured(issuerA)),
		"ConfigOnlyB":      configLive(configured(issuerB)),
		"ConfigOnlyGoogle": configLive(configured(googleIssuer)),
		"FullAKeys":        fullLive(discovered(issuerA, "https://idp-a.example/keys")),
		"FullAOther":       fullLive(discovered(issuerA, "https://idp-a.example/other")),
		"FullANoJWKS":      fullLive(discovered(issuerA, "")),
		"FullB":            fullLive(discovered(issuerB, "https://idp-b.example/keys")),
		"Unbound":          {Row: RowPresent, Authoritative: true},
	}
	cases := 0
	for bn, b := range bindings {
		for sn, stand := range standings {
			for ln, live := range lives {
				for _, reopened := range []bool{false, true} {
					prev := ProviderTrust{Key: OrgKey("o", "s"), Binding: b, CreatedAt: trustAt}
					stand(&prev)
					name := fmt.Sprintf("%s%s/%s/reopened=%v", bn, sn, ln, reopened)
					n, o := decideNormalize(prev, live), decideObserve(prev, live, reopened)
					cases++
					if (n.Kind == OutcomeVoid) != (o.Kind == OutcomeVoid) {
						t.Errorf("%s: normalize %+v, observe %+v", name, n, o)
					}
					if o.Kind == OutcomeAdopt {
						t.Errorf("%s: observe adopts (B2)", name)
					}
					if prev.Stood() == false && (n.Kind == OutcomeVoid || o.Kind == OutcomeVoid) {
						t.Errorf("%s: a record that never stood is voided (VS4)", name)
					}
				}
			}
		}
	}
	if cases != 3*4*8*2 {
		t.Fatalf("enumerated %d cases", cases)
	}
	// A live whose configured part is unbound names no binding, whatever
	// observed part it carries: nothing is adopted from it.
	t.Run("UnboundConfigLiveAdoptsNothing", func(t *testing.T) {
		prev := ProviderTrust{Key: OrgKey("o", "s"), CreatedAt: trustAt}
		live := Live{Binding: idpbind.Binding{JWKS: "https://idp-a.example/keys", JWKSObserved: true}, Full: true, Row: RowPresent}
		if n := decideNormalize(prev, live); n.Kind != OutcomeUnchanged {
			t.Fatalf("an unbound configured part normalizes %+v", n)
		}
	})
	t.Run("UnboundStood", func(t *testing.T) {
		prev := ProviderTrust{Key: OrgKey("o", "s"), Enabled: true, CreatedAt: trustAt}
		live := configLive(configured(issuerA))
		if o := decideObserve(prev, live, false); o != (BindingOutcome{OutcomeVoid, CauseConfigMoved}) {
			t.Fatalf("an unbound record that stood observes %+v, want Void(config_moved)", o)
		}
		if n := decideNormalize(prev, live); n.Kind != OutcomeVoid {
			t.Fatalf("an unbound record that stood normalizes %+v", n)
		}
	})
}

// TestSettingsStandCoversBumpEpoch: settingsStand reads exactly the fields
// bumpEpoch clears, so nothing stands across an epoch (B6) and what
// stands is exactly what an epoch takes.
func TestSettingsStandCoversBumpEpoch(t *testing.T) {
	typ := reflect.TypeOf(ProviderTrust{})
	for i := range typ.NumField() {
		f := typ.Field(i)
		if f.Name == "Epoch" || f.Name == "Key" {
			continue
		}
		var r ProviderTrust
		r.Key = OrgKey("o", "s")
		v := reflect.ValueOf(&r).Elem().Field(i)
		switch v.Kind() {
		case reflect.Bool:
			v.SetBool(true)
		case reflect.String:
			v.SetString("x")
		case reflect.Int64:
			v.SetInt(3)
		case reflect.Slice:
			v.Set(reflect.ValueOf([][]string{{"mfa"}}))
		case reflect.Struct:
			switch f.Type {
			case reflect.TypeOf(time.Time{}):
				v.Set(reflect.ValueOf(trustAt))
			case reflect.TypeOf(idpbind.Binding{}):
				v.Set(reflect.ValueOf(configured(issuerA)))
			case reflect.TypeOf(FactorStamp{}):
				v.Set(reflect.ValueOf(FactorStamp{Steps: WriterSteps(), WrittenAt: trustAt}))
			default:
				t.Fatalf("field %s: unhandled struct type %s", f.Name, f.Type)
			}
		default:
			t.Fatalf("field %s: unhandled kind %s", f.Name, v.Kind())
		}
		bumped := r.clone()
		bumpEpoch(&bumped)
		cleared := reflect.ValueOf(bumped).Field(i).IsZero()
		if cleared != r.settingsStand() {
			t.Errorf("field %s: bumpEpoch clears it = %v, settingsStand reads it = %v", f.Name, cleared, r.settingsStand())
		}
		if bumped.Epoch != r.Epoch+1 {
			t.Errorf("field %s: bumpEpoch did not move the epoch", f.Name)
		}
	}
}

func TestFamilyRoundTrip(t *testing.T) {
	for name, family := range map[string]Family{"Known": FamilyEntra, "UnknownPreserved": "acme-sso", "Empty": ""} {
		t.Run(name, func(t *testing.T) {
			in := stood(OrgKey("o", "s"), discovered(issuerA, "https://idp-a.example/keys"))
			in.Family = family
			raw, err := bson.Marshal(in)
			if err != nil {
				t.Fatal(err)
			}
			var out ProviderTrust
			if err = bson.Unmarshal(raw, &out); err != nil {
				t.Fatal(err)
			}
			if out.Family != family || out.Binding != in.Binding || !out.CreatedAt.Equal(in.CreatedAt) {
				t.Fatalf("round trip: %+v", out)
			}
		})
	}
	t.Run("SliceOneDocumentIsOffAndUnbound", func(t *testing.T) {
		raw, err := bson.Marshal(bson.M{"_id": "org:o/s", "enabled": false, "created_at": trustAt})
		if err != nil {
			t.Fatal(err)
		}
		var out ProviderTrust
		if err = bson.Unmarshal(raw, &out); err != nil {
			t.Fatal(err)
		}
		if out.Stood() || out.Binding.Bound() || out.LinkSeq != 0 || out.ChangeSeq != 0 || out.Revision != 0 || !out.State().Equal(TrustState{}) {
			t.Fatalf("a slice-1 document decodes as %+v", out)
		}
	})
}

// TestTrustWriteShapeCountersNeverWrap: the shape check refuses a void
// count or an epoch that would wrap past the largest int64.
func TestTrustWriteShapeCountersNeverWrap(t *testing.T) {
	prev := stood(OrgKey("o", "s"), discovered(issuerA, "https://idp-a.example/keys"))
	prev.Voids, prev.Epoch = math.MaxInt64, math.MaxInt64-1
	next, out := normalize(prev, configLive(configured(issuerB)), trustAt)
	if out.Kind != OutcomeVoid {
		t.Fatalf("fixture: %+v", out)
	}
	if err := checkTrustWriteShape(prev, next, TrustCauseVoid); err == nil {
		t.Fatal("a void count wrapping past the largest int64 was accepted")
	}
	prev.Voids, prev.Epoch = 0, math.MaxInt64
	next, _ = normalize(prev, configLive(configured(issuerB)), trustAt)
	if err := checkTrustWriteShape(prev, next, TrustCauseVoid); err == nil {
		t.Fatal("an epoch wrapping past the largest int64 was accepted")
	}
}
