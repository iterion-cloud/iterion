package oidc

import (
	"context"
	"net/url"

	"github.com/iterion-cloud/iterion/pkg/auth/idpbind"
)

// Fence is the generation of a provider's trust record a connector reads
// before a discovery or an exchange: its revision guards an observation's
// write, its epoch labels the exchange's evidence.
type Fence struct {
	Key      string
	Revision int64
	Epoch    int64
}

// TrustGeneration is the trust record's generation an ID token was
// verified under, read before the verification.
type TrustGeneration struct {
	Key   string
	Epoch int64
}

// Observation is what one discovery observed: the provider's binding with
// the JWKS location the document names, and whether the document
// advertises https authorization, token and userinfo endpoints.
type Observation struct {
	Binding        Binding
	EndpointsHTTPS bool
}

// DiscoveryObserver is told of every discovery a sign-in or the boot
// makes, with the fence read before it, so the provider's trust record is
// compared with what the provider currently publishes.
type DiscoveryObserver interface {
	Fence(ctx context.Context, slug string) (Fence, error)
	Observe(ctx context.Context, f Fence, o Observation) error
}

type noDiscoveryObserver struct{}

func (noDiscoveryObserver) Fence(context.Context, string) (Fence, error)      { return Fence{}, nil }
func (noDiscoveryObserver) Observe(context.Context, Fence, Observation) error { return nil }

// NoDiscoveryObserver observes nothing: the explicit choice of a process
// without provider trust records.
var NoDiscoveryObserver DiscoveryObserver = noDiscoveryObserver{}

// advertisedHTTPS reports whether the document names https authorization,
// token and userinfo endpoints. The authorization endpoint is judged as
// advertised: the connector formats it and never requests it.
func advertisedHTTPS(doc discoveryDoc) bool {
	for _, raw := range []string{doc.AuthorizeURL, doc.TokenURL, doc.UserInfoURL} {
		u, err := url.Parse(raw)
		if err != nil || u.Scheme != "https" {
			return false
		}
	}
	return true
}

// observed is the binding a discovery of doc observes.
func (c *GenericConnector) observed(doc discoveryDoc) Observation {
	b := c.binding
	b.JWKS, b.JWKSObserved = idpbind.Canonical(doc.JWKSURL), true
	return Observation{Binding: b, EndpointsHTTPS: advertisedHTTPS(doc)}
}
