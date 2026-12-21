package server

import (
	"net"
	"net/http"
	"time"
	"unicode/utf8"

	"github.com/iterion-cloud/iterion/pkg/auth"
)

const deviceCookieName = "iterion_device"

// deviceCookie returns the presented remember-device token under the same
// prefix rules as the session cookies, empty when the request carries none.
func (s *Server) deviceCookie(r *http.Request) string {
	return s.sessionCookie(r, deviceCookieName)
}

func (s *Server) setDeviceCookie(w http.ResponseWriter, token string, expires time.Time) {
	http.SetCookie(w, &http.Cookie{
		Name:     s.authCookieWriteName(deviceCookieName),
		Value:    token,
		Path:     "/",
		Domain:   s.cfg.CookieDomain,
		HttpOnly: true,
		Secure:   s.cfg.CookieSecure,
		SameSite: http.SameSiteLaxMode,
		Expires:  expires,
	})
}

// clientSummary is the short client description a new-device notice names:
// the user agent, bounded on a rune boundary and never a token or session.
func clientSummary(ua string) string {
	const max = 120
	if len(ua) <= max {
		return ua
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(ua[cut]) {
		cut--
	}
	return ua[:cut]
}

// coarseNetwork narrows a client IP to its network prefix for display: /24
// for IPv4, /64 for IPv6; anything unparseable is omitted.
func coarseNetwork(ip string) string {
	parsed := net.ParseIP(ip)
	if parsed == nil {
		return ""
	}
	if v4 := parsed.To4(); v4 != nil {
		return v4.Mask(net.CIDRMask(24, 32)).String() + "/24"
	}
	return parsed.Mask(net.CIDRMask(64, 128)).String() + "/64"
}

// rememberDevice issues or refreshes the remember-device cookie after a full
// sign-in that proved a held factor, bounded by the effective remember
// duration.
func (s *Server) rememberDevice(w http.ResponseWriter, r *http.Request, userID string) {
	now := time.Now().UTC()
	ttl, err := s.authSvc.RememberDuration(r.Context(), userID)
	if err != nil {
		if s.logger != nil {
			s.logger.Warn("server: remember-device duration unavailable: %v", err)
		}
		return
	}
	if ttl <= 0 {
		return
	}
	token, _, err := s.authSvc.RememberDevice(r.Context(), userID, s.deviceCookie(r), s.clientIP(r), r.UserAgent(), now)
	if err != nil {
		if s.logger != nil {
			s.logger.Warn("server: remember-device cookie not set: %v", err)
		}
		return
	}
	if token == "" {
		return
	}
	s.setDeviceCookie(w, token, now.Add(ttl))
}

type deviceView struct {
	ID         string    `json:"id"`
	CreatedAt  time.Time `json:"created_at"`
	LastSeenAt time.Time `json:"last_seen_at"`
	ExpiresAt  time.Time `json:"expires_at"`
	Network    string    `json:"network,omitempty"`
	UserAgent  string    `json:"user_agent,omitempty"`
}

type deviceListResponse struct {
	Devices []deviceView `json:"devices"`
}

func (s *Server) registerDeviceRoutes() {
	s.mux.Handle("GET /api/me/devices", s.requireAuth(http.HandlerFunc(s.handleListDevices)))
	s.mux.Handle("DELETE /api/me/devices", s.requireAuth(http.HandlerFunc(s.handleRevokeDevices)))
	s.mux.Handle("DELETE /api/me/devices/{id}", s.requireAuth(http.HandlerFunc(s.handleRevokeDevice)))
}

func (s *Server) handleListDevices(w http.ResponseWriter, r *http.Request) {
	actor, ok := auth.FromContext(r.Context())
	if !ok {
		s.authError(w, r, auth.ErrNotDerivable)
		return
	}
	rows, err := s.authSvc.RememberedDevices(r.Context(), actor)
	if err != nil {
		s.authError(w, r, err)
		return
	}
	out := deviceListResponse{Devices: []deviceView{}}
	for _, d := range rows {
		out.Devices = append(out.Devices, deviceView{
			ID: d.ID, CreatedAt: d.CreatedAt, LastSeenAt: d.LastSeen, ExpiresAt: d.ExpiresAt,
			Network: coarseNetwork(d.Network), UserAgent: clientSummary(d.UserAgent),
		})
	}
	s.writeJSONFor(w, r, out)
}

func (s *Server) handleRevokeDevice(w http.ResponseWriter, r *http.Request) {
	actor, ok := auth.FromContext(r.Context())
	if !ok {
		s.authError(w, r, auth.ErrNotDerivable)
		return
	}
	id := r.PathValue("id")
	if id == "" {
		httpError(w, http.StatusBadRequest, "device id required")
		return
	}
	if err := s.authSvc.RevokeRememberedDevice(r.Context(), actor, id); err != nil {
		s.authError(w, r, err)
		return
	}
	s.auditTenant(r, actor.TeamID, "mfa.device.revoked", "user", actor.UserID, map[string]any{"device_id": id})
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleRevokeDevices(w http.ResponseWriter, r *http.Request) {
	actor, ok := auth.FromContext(r.Context())
	if !ok {
		s.authError(w, r, auth.ErrNotDerivable)
		return
	}
	if err := s.authSvc.RevokeRememberedDevices(r.Context(), actor); err != nil {
		s.authError(w, r, err)
		return
	}
	s.auditTenant(r, actor.TeamID, "mfa.devices.revoked", "user", actor.UserID, nil)
	w.WriteHeader(http.StatusNoContent)
}
