package server

import (
	"context"
	"net/http"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth"
)

const deviceCookieName = "iterion_device"

// deviceCookie returns the presented remember-device token, empty when the
// request carries none.
func (s *Server) deviceCookie(r *http.Request) string {
	c, err := r.Cookie(deviceCookieName)
	if err != nil || c == nil {
		return ""
	}
	return c.Value
}

func (s *Server) setDeviceCookie(w http.ResponseWriter, token string, expires time.Time) {
	http.SetCookie(w, &http.Cookie{
		Name:     deviceCookieName,
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		Secure:   s.cfg.CookieSecure,
		SameSite: http.SameSiteLaxMode,
		Expires:  expires,
	})
}

// clientSummary is the short client description a new-device notice names:
// the user agent, bounded and never a token or session.
func clientSummary(ua string) string {
	const max = 120
	if len(ua) > max {
		return ua[:max]
	}
	return ua
}

// rememberDevice issues or refreshes the remember-device cookie after a full
// sign-in that proved a held factor, bounded by the effective remember
// duration. An unrecognised device triggers the throttled new-device notice.
func (s *Server) rememberDevice(w http.ResponseWriter, r *http.Request, userID string) {
	now := time.Now().UTC()
	ttl, err := s.authSvc.RememberDuration(r.Context())
	if err != nil || ttl <= 0 {
		return
	}
	token, known, err := s.authSvc.RememberDevice(r.Context(), userID, s.deviceCookie(r), s.clientIP(r), r.UserAgent(), now)
	if err != nil || token == "" {
		return
	}
	s.setDeviceCookie(w, token, now.Add(ttl))
	if !known {
		ctx := context.WithoutCancel(r.Context())
		client, network := clientSummary(r.UserAgent()), s.clientIP(r)
		go s.authSvc.SendNewDeviceNotice(ctx, userID, client, network, now)
	}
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
	rows, err := s.authSvc.ListDevices(r.Context(), actor.UserID)
	if err != nil {
		s.identityFailure(w, r, err)
		return
	}
	now := time.Now().UTC()
	out := deviceListResponse{Devices: []deviceView{}}
	for _, d := range rows {
		if !now.Before(d.ExpiresAt) {
			continue
		}
		out.Devices = append(out.Devices, deviceView{ID: d.ID, CreatedAt: d.CreatedAt, LastSeenAt: d.LastSeen, ExpiresAt: d.ExpiresAt, Network: d.Network, UserAgent: d.UserAgent})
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
	if err := s.authSvc.RevokeDevice(r.Context(), actor.UserID, id); err != nil {
		s.identityFailure(w, r, err)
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
	if err := s.authSvc.RevokeDevices(r.Context(), actor.UserID); err != nil {
		s.identityFailure(w, r, err)
		return
	}
	s.auditTenant(r, actor.TeamID, "mfa.devices.revoked", "user", actor.UserID, nil)
	w.WriteHeader(http.StatusNoContent)
}
