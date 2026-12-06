package server

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/SocialGouv/iterion/pkg/auth"
	"github.com/SocialGouv/iterion/pkg/authz"
	"github.com/SocialGouv/iterion/pkg/identity"
	"github.com/SocialGouv/iterion/pkg/platformcfg"
)

func (s *Server) authorizationPolicy(ctx context.Context, base authz.Policy) (authz.Policy, error) {
	return authz.Resolve(ctx, s.cfg.AuthorizationSettings, base)
}

// AuthorizationPrincipalResolver supplies the credential chooser with the same
// current membership and administrative authority as the interactive routes.
func AuthorizationPrincipalResolver(svc *auth.Service) func(context.Context, string, string) (authz.Principal, error) {
	s := &Server{authSvc: svc}
	return func(ctx context.Context, team, user string) (authz.Principal, error) {
		if s.authStore() == nil {
			return authz.Principal{}, fmt.Errorf("identity authority unavailable")
		}
		u, err := s.authStore().GetUser(ctx, user)
		if err != nil {
			return authz.Principal{}, err
		}
		if u.Status != identity.UserStatusActive {
			return authz.Principal{}, fmt.Errorf("inactive key borrower")
		}
		id := auth.Identity{UserID: user, TeamID: team, IsSuperAdmin: u.IsSuperAdmin}
		if original, ok := auth.FromContext(ctx); ok {
			if original.UserID != user || original.IsSynthetic() || original.PinRefusesTeam(team) {
				return authz.Principal{}, fmt.Errorf("key borrower credential boundary")
			}
			id.TeamPin = original.TeamPin
		}
		return s.botPrincipal(ctx, id, team), nil
	}
}

type authorizationSettingsView struct {
	Stored       *authz.Settings `json:"stored"`
	Effective    []authz.Policy  `json:"effective"`
	Defaults     []authz.Policy  `json:"defaults"`
	Roles        []string        `json:"roles"`
	Configurable []authz.Action  `json:"configurable"`
}
type authorizationSettingsPut struct {
	ExpectedUpdatedAt *time.Time                `json:"expected_updated_at"`
	Overrides         map[string][]authz.Action `json:"overrides"`
}

func (s *Server) handleAuthorizationSettings(w http.ResponseWriter, r *http.Request) {
	st := s.cfg.AuthorizationSettings
	if st == nil {
		httpError(w, 503, "authorization settings unavailable")
		return
	}
	if r.Method == http.MethodPut {
		if !s.requireSafeOrigin(w, r) {
			return
		}
		var req authorizationSettingsPut
		if err := readJSONStrict(r, &req); err != nil {
			httpError(w, 400, "invalid authorization settings request")
			return
		}
		if req.ExpectedUpdatedAt == nil || req.Overrides == nil {
			httpError(w, 400, "expected_updated_at and overrides are required; use an empty object to restore defaults")
			return
		}
		rec := authz.Settings{Overrides: req.Overrides, UpdatedBy: s.requestUserID(r)}
		if err := rec.Validate(); err != nil {
			httpError(w, 400, "%s", err)
			return
		}
		cas, ok := st.(platformcfg.CASStore[authz.Settings])
		if !ok {
			httpError(w, 503, "conditional settings writes unavailable")
			return
		}
		saved, err := cas.PutIfUnchanged(r.Context(), rec, *req.ExpectedUpdatedAt)
		if err != nil {
			httpError(w, 503, "authorization settings write failed")
			return
		}
		if !saved {
			httpError(w, 409, "authorization defaults changed; reload before saving")
			return
		}
		s.auditPlatform(r, "", "platform.settings.authorization.updated", "platform_settings", platformcfg.FamilyAuthorization, map[string]any{"roles": len(req.Overrides)})
	}
	rec, err := st.Get(r.Context())
	if err != nil {
		httpError(w, 503, "authorization settings unavailable")
		return
	}
	view := authorizationSettingsView{Stored: rec, Roles: authz.ConfigurableRoles(), Defaults: []authz.Policy{authz.BotPolicy(), authz.KeyPolicy()}}
	for _, base := range view.Defaults {
		effective := base
		if rec != nil {
			effective, err = rec.Apply(base)
			if err != nil {
				httpError(w, 503, "invalid stored authorization defaults")
				return
			}
		}
		view.Effective = append(view.Effective, effective)
		for _, d := range base.Definitions {
			if authz.Configurable(d.Action) {
				view.Configurable = append(view.Configurable, d.Action)
			}
		}
	}
	s.writeJSONFor(w, r, view)
}
