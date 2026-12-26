package server

import (
	"cmp"
	"crypto/tls"
	"net/http"
	"slices"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
)

// Measure only a completed handshake with the client. A configured
// proxy's TLS state describes the last hop. No forwarded header currently
// has a strip-and-rewrite contract for the client's negotiated group.
func (s *Server) factorTransport(r *http.Request) mfa.Transport {
	state := r.TLS
	if state == nil || !state.HandshakeComplete || s.peerIsTrusted(r) {
		return mfa.TransportUnknown
	}
	switch state.CurveID {
	case tls.SecP384r1MLKEM1024, tls.X25519MLKEM768, tls.SecP256r1MLKEM768:
		if state.Version == tls.VersionTLS13 {
			return mfa.TransportPQ
		}
	case tls.CurveP256, tls.CurveP384, tls.CurveP521, tls.X25519:
		return mfa.TransportClassical
	}
	return mfa.TransportUnknown
}

// Warn only for a successful, one-time display. No user or enrollment
// material belongs in the message.
func (s *Server) factorWarning(transport mfa.Transport) string {
	if transport != mfa.TransportClassical {
		return ""
	}
	const warning = "MFA enrollment material delivered over classical TLS key exchange. Reissue it over a post-quantum hybrid connection."
	s.warnf("%s", warning)
	return warning
}

type factorInventoryRow struct {
	mfa.InventoryItem
	Count int64 `json:"count"`
}
type factorInventoryResponse struct {
	Factors []factorInventoryRow `json:"factors"`
}

func (s *Server) handleFactorInventory(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	counts, err := s.authSvc.FactorInventory(r.Context())
	if err != nil {
		s.factorFailure(w, r, err)
		return
	}
	rows := make([]factorInventoryRow, 0, len(counts))
	for item, count := range counts {
		rows = append(rows, factorInventoryRow{InventoryItem: item, Count: count})
	}
	slices.SortFunc(rows, func(a, b factorInventoryRow) int {
		return cmp.Or(cmp.Compare(a.Method, b.Method), cmp.Compare(a.Algorithm, b.Algorithm), cmp.Compare(a.Class, b.Class))
	})
	if !s.platformAuthorityStands(w, r) {
		return
	}
	s.writeJSONFor(w, r, factorInventoryResponse{Factors: rows})
}
