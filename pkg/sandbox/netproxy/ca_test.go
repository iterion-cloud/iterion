package netproxy

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"testing"
)

// TestEphemeralCAUsesP384 pins the curve of both keys the CA mints — its
// own and each leaf's — and checks the chain still verifies, for a DNS
// and an IP host.
func TestEphemeralCAUsesP384(t *testing.T) {
	ca, err := NewEphemeralCA()
	if err != nil {
		t.Fatalf("NewEphemeralCA: %v", err)
	}
	block, _ := pem.Decode(ca.CertPEM())
	if block == nil {
		t.Fatalf("CertPEM holds no PEM block")
	}
	caCert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatalf("parse CA cert: %v", err)
	}
	if got := curveName(caCert.PublicKey); got != "P-384" {
		t.Errorf("CA public key curve = %s, want P-384", got)
	}
	if caCert.SignatureAlgorithm != x509.ECDSAWithSHA384 {
		t.Errorf("CA signature algorithm = %v, want %v", caCert.SignatureAlgorithm, x509.ECDSAWithSHA384)
	}

	roots := x509.NewCertPool()
	roots.AddCert(caCert)
	for _, host := range []string{"api.example.com", "10.0.0.1"} {
		leaf, err := ca.GetCertificate(&tls.ClientHelloInfo{ServerName: host})
		if err != nil {
			t.Fatalf("GetCertificate(%s): %v", host, err)
		}
		leafCert, err := x509.ParseCertificate(leaf.Certificate[0])
		if err != nil {
			t.Fatalf("parse leaf for %s: %v", host, err)
		}
		if got := curveName(leafCert.PublicKey); got != "P-384" {
			t.Errorf("leaf %s public key curve = %s, want P-384", host, got)
		}
		priv, ok := leaf.PrivateKey.(*ecdsa.PrivateKey)
		if !ok {
			t.Fatalf("leaf %s private key is %T, want *ecdsa.PrivateKey", host, leaf.PrivateKey)
		}
		if priv.Curve != elliptic.P384() {
			t.Errorf("leaf %s private key curve = %s, want P-384", host, priv.Curve.Params().Name)
		}
		if leafCert.SignatureAlgorithm != x509.ECDSAWithSHA384 {
			t.Errorf("leaf %s signature algorithm = %v, want %v", host, leafCert.SignatureAlgorithm, x509.ECDSAWithSHA384)
		}
		if _, err := leafCert.Verify(x509.VerifyOptions{Roots: roots, DNSName: host}); err != nil {
			t.Errorf("leaf %s does not verify against the CA: %v", host, err)
		}
	}
}

func curveName(pub any) string {
	k, ok := pub.(*ecdsa.PublicKey)
	if !ok {
		return "not ECDSA"
	}
	return k.Curve.Params().Name
}
