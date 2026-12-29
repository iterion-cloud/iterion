package auth

import (
	"bytes"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/idpbind"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
	"github.com/iterion-cloud/iterion/pkg/identity"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
)

func TestLinkEvidenceConstructor(t *testing.T) {
	var logs bytes.Buffer
	s := &Service{logger: iterlog.New(iterlog.LevelInfo, &logs)}
	now := time.Date(2026, 12, 20, 10, 0, 0, 123456789, time.UTC)
	c := mfa.Credential{ID: identity.LinkCredentialID("sso", "subject"), Provider: "sso", Method: mfa.KindLink, Version: 1}
	b := observedBinding(t, observeIssuer, observeIssuer+"/jwks")
	trust := mfa.IdPTrust{Key: mfa.DeploymentKey(c.Provider), Epoch: 9, Binding: b.Digest(), Issuer: b.Issuer}
	fresh := func() oidc.ExternalUser {
		at := now.Add(-time.Hour)
		return oidc.ExternalUser{Provider: c.Provider, Subject: "subject", AuthTime: at, Proof: &oidc.IDProof{
			Subject: "subject", Issuer: observeIssuer + "/", Binding: b, AuthTime: at, ExchangeHTTPS: true,
			Generation: oidc.TrustGeneration{Key: string(trust.Key), Epoch: 7}, AMR: []string{"pwd", "fido", "pwd"}, ACR: "strong",
			Key: oidc.VerifiedKey{Alg: "PS384", RSABits: 3072, KeyID: "k", Use: "sig", JWKSURL: b.JWKS},
		}}
	}
	for name, issuer := range map[string]string{
		"TrailingSlash": observeIssuer + "/",
		"UpperCaseHost": "https://IDP.EXAMPLE",
		"DefaultPort":   "https://idp.example:443",
	} {
		t.Run("IssuerBound/"+name, func(t *testing.T) {
			ext := fresh()
			ext.Proof.Issuer = issuer
			ext.Proof.Generation.Epoch = trust.Epoch
			logs.Reset()
			proof, err := s.linkProof(c, trust, ext, now)
			checkRecord(t, err)
			if logs.Len() != 0 {
				t.Errorf("a verification of the generation in force logged %q", logs.String())
			}
			if proof.IdP == nil || proof.IdP.Issuer != observeIssuer || !mfa.EvidenceDescribes(trust, *proof.IdP) {
				t.Fatalf("verified issuer %q did not match the live binding", issuer)
			}
		})
	}
	t.Run("GenerationIsVerifications", func(t *testing.T) {
		ext := fresh()
		logs.Reset()
		proof, err := s.linkProof(c, trust, ext, now)
		if err != nil || proof.IdP == nil {
			t.Fatalf("proof: %+v, %v", proof, err)
		}
		if want := "idp_evidence_generation_moved provider=sso verified_epoch=7 record_epoch=9"; strings.Count(logs.String(), want) != 1 {
			t.Fatalf("logged %q, want one %q", logs.String(), want)
		}
		ev := proof.IdP
		if ev.Epoch != 7 || mfa.EvidenceDescribes(trust, *ev) {
			t.Fatalf("verification crossed epochs: %+v", ev)
		}
		old := trust
		old.Epoch = 7
		if !mfa.EvidenceDescribes(old, *ev) || ev.Provider != c.Provider || !ev.ExchangeHTTPS || ev.VerifiedAt != now.Truncate(time.Millisecond) || !proof.AssertedTime || proof.At != ext.AuthTime.Truncate(time.Millisecond) {
			t.Fatalf("wrong binding or clocks: %+v, %+v", proof, ev)
		}
		if !slices.Equal(ext.Proof.AMR, []string{"pwd", "fido", "pwd"}) {
			t.Fatal("mutated connector's methods")
		}
		ext.Proof.AMR[0] = "changed"
		if !slices.Equal(ev.AMR, []string{"fido", "pwd"}) || ev.ACR != "strong" || ev.Alg != "PS384" || ev.KeyID != "k" || ev.KeyUse != "sig" || ev.JWKSURL != b.JWKS || !slices.Equal(ev.KeyClasses, []mfa.Class{mfa.ClassInterim}) {
			t.Fatalf("wrong methods or key: %+v", ev)
		}
	})
	for name, edit := range map[string]func(*oidc.ExternalUser){
		"NegativeEpoch":     func(e *oidc.ExternalUser) { e.Proof.Generation.Epoch = -1 },
		"SubjectMismatch":   func(e *oidc.ExternalUser) { e.Proof.Subject = "other" },
		"IssuerBound/Empty": func(e *oidc.ExternalUser) { e.Proof.Issuer = "" },
		"Future":            func(e *oidc.ExternalUser) { e.AuthTime = now.Add(time.Nanosecond) },
	} {
		t.Run(name, func(t *testing.T) {
			ext := fresh()
			edit(&ext)
			if _, err := s.linkProof(c, trust, ext, now); !errors.Is(err, mfa.ErrBadCode) {
				t.Fatalf("unexpected result: %v", err)
			}
		})
	}
	t.Run("CredentialOtherKey", func(t *testing.T) {
		other := c
		other.ProviderAnchor = "unknown:sso"
		if _, err := s.linkProof(other, trust, fresh(), now); !errors.Is(err, mfa.ErrBadCode) {
			t.Fatalf("unexpected result: %v", err)
		}
	})
	for name, anchor := range map[string]string{"FormerOrg": "org:former/sso", "UnknownAnchor": "unknown:sso"} {
		t.Run("GenerationOtherKey/"+name, func(t *testing.T) {
			former := c
			former.ProviderAnchor = anchor
			own := trust
			own.Key = mfa.LinkKey(former.Provider, former.ProviderAnchor)
			logs.Reset()
			proof, err := s.linkProof(former, own, fresh(), now)
			if err != nil || proof.IdP != nil || proof.FactorID != c.ID || !proof.AssertedTime {
				t.Fatalf("a verification fenced on another record: %+v, %v; want the plain link", proof, err)
			}
			if want := "idp_evidence_other_record provider=sso link_key=" + anchor + " verified_key=" + string(trust.Key); strings.Count(logs.String(), want) != 1 {
				t.Fatalf("logged %q, want one %q", logs.String(), want)
			}
			ext := fresh()
			ext.Proof.Subject = "other"
			if _, err := s.linkProof(former, own, ext, now); !errors.Is(err, mfa.ErrBadCode) {
				t.Fatalf("another subject's verification: %v", err)
			}
		})
	}
	t.Run("Malformed", func(t *testing.T) {
		ext := fresh()
		ext.Proof.AMRMalformed = true
		ext.Proof.Key = oidc.VerifiedKey{}
		logs.Reset()
		proof, err := s.linkProof(c, trust, ext, now)
		if !strings.Contains(logs.String(), "idp_evidence_malformed_amr provider=sso") {
			t.Errorf("malformed methods went unlogged: %q", logs.String())
		}
		if err != nil || proof.IdP == nil || !proof.IdP.AMRMalformed || proof.IdP.AMR == nil || len(proof.IdP.AMR) != 0 || proof.IdP.KeyClasses == nil || len(proof.IdP.KeyClasses) != 0 {
			t.Fatalf("malformed methods or unknown classes: %+v, %v", proof.IdP, err)
		}
	})
	t.Run("PlainExchange", func(t *testing.T) {
		ext := fresh()
		ext.Proof.ExchangeHTTPS = false
		proof, err := s.linkProof(c, trust, ext, now)
		if err != nil || proof.IdP == nil || proof.IdP.ExchangeHTTPS {
			t.Fatalf("a plain exchange was recorded as HTTPS: %+v, %v", proof.IdP, err)
		}
	})
	// The record of a provider never observed names no binding either: two
	// absences must not read as a match.
	t.Run("UnboundConnector", func(t *testing.T) {
		ext := fresh()
		ext.Proof.Binding = idpbind.Binding{}
		unobserved := trust
		unobserved.Binding = ""
		proof, err := s.linkProof(c, unobserved, ext, now)
		if err != nil || proof.IdP != nil || proof.FactorID != c.ID {
			t.Fatalf("an unbound connector supplied evidence: %+v, %v", proof, err)
		}
	})
	t.Run("NoAssertion", func(t *testing.T) {
		ext := fresh()
		ext.Proof = nil
		ext.AuthTime = time.Time{}
		proof, err := s.linkProof(c, trust, ext, now)
		if err != nil || proof.IdP != nil || proof.AssertedTime || proof.At != now.Truncate(time.Millisecond) {
			t.Fatalf("unexpected assertion: %+v, %v", proof, err)
		}
	})
}
