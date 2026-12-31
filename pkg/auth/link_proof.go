package auth

import (
	"slices"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/idpbind"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
	"github.com/iterion-cloud/iterion/pkg/auth/sigclass"
	"github.com/iterion-cloud/iterion/pkg/identity"
)

// linkProof keeps the authentication time separate from the observation
// clock. Only the generation read before verification labels the evidence.
func (s *Service) linkProof(c mfa.Credential, trust mfa.IdPTrust, ext oidc.ExternalUser, now time.Time) (mfa.Proof, error) {
	if ext.Subject == "" || c.Method != mfa.KindLink || c.Provider != ext.Provider || c.ID != identity.LinkCredentialID(ext.Provider, ext.Subject) || ext.AuthTime.After(now) {
		return mfa.Proof{}, mfa.ErrBadCode
	}
	verified := now.UTC().Truncate(time.Millisecond)
	proof := c.Proof(verified)
	if !ext.AuthTime.IsZero() {
		proof.At, proof.AssertedTime = ext.AuthTime.UTC().Truncate(time.Millisecond), true
	}
	p := ext.Proof
	if p == nil {
		return proof, nil
	}
	issuer := idpbind.Issuer(p.Issuer)
	if p.Subject != ext.Subject || issuer == "" || trust.Key != mfa.LinkKey(c.Provider, c.ProviderAnchor) || p.Generation.Epoch < 0 {
		return mfa.Proof{}, mfa.ErrBadCode
	}
	// The connector fences the record of the org its team has now. A link keeps
	// the anchor it was bound with: under a former org, or in none. It signs in,
	// and a generation of another record never labels its evidence.
	if p.Generation.Key != string(trust.Key) {
		if s.logger != nil {
			s.logger.Warn("idp_evidence_other_record provider=%s link_key=%s verified_key=%s", c.Provider, trust.Key, p.Generation.Key)
		}
		return proof, nil
	}
	// An unbound connector can identify a user but supplies no trust evidence.
	if !p.Binding.Bound() {
		return proof, nil
	}
	amr := []string{}
	if !p.AMRMalformed {
		amr = append(amr, p.AMR...)
		slices.Sort(amr)
		amr = slices.Compact(amr)
	} else if s.logger != nil {
		s.logger.Warn("idp_evidence_malformed_amr provider=%s", c.Provider)
	}
	key := p.Key
	classes, _ := sigclass.Classes(key.Alg, key.Curve, key.RSABits)
	keys := make([]mfa.Class, len(classes))
	for i, class := range classes {
		keys[i] = mfa.Class(class)
	}
	slices.Sort(keys)
	proof.IdP = &mfa.IdPEvidence{
		Provider: c.Provider, TrustKey: trust.Key, Issuer: issuer,
		AMR: amr, AMRMalformed: p.AMRMalformed, ACR: p.ACR,
		Alg: key.Alg, KeyID: key.KeyID, KeyUse: key.Use, JWKSURL: key.JWKSURL, KeyClasses: keys,
		Binding: p.Binding.Digest(), ExchangeHTTPS: p.ExchangeHTTPS,
		Epoch: ext.Proof.Generation.Epoch, VerifiedAt: verified,
	}
	if proof.IdP.Epoch != trust.Epoch && s.logger != nil {
		s.logger.Info("idp_evidence_generation_moved provider=%s verified_epoch=%d record_epoch=%d", c.Provider, proof.IdP.Epoch, trust.Epoch)
	}
	return proof, nil
}
