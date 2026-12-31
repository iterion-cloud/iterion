package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	gatewayadmin "github.com/iterion-cloud/iterion/pkg/llmgateway/admin"
	"github.com/iterion-cloud/iterion/pkg/llmgateway/catalog"
)

// registerLLMGatewayCatalogRoutes mounts what the platform decides of the providers
// and of the public models (ADR-196). A model's name may hold a slash, so it is in
// the body. Every write answers with the whole catalog as it is then.
func (s *Server) registerLLMGatewayCatalogRoutes() {
	s.mux.Handle("GET /api/gateway/catalog", s.requireAuth(http.HandlerFunc(s.handleGetGatewayCatalog)))
	s.mux.Handle("PUT /api/gateway/rate", s.requireAuth(http.HandlerFunc(s.handlePutGatewayRate)))
	s.mux.Handle("PUT /api/gateway/providers", s.requireAuth(http.HandlerFunc(s.handlePutGatewayProvider)))
	s.mux.Handle("PUT /api/gateway/models", s.requireAuth(http.HandlerFunc(s.handlePutGatewayModel)))
	s.mux.Handle("PUT /api/gateway/models/enabled", s.requireAuth(http.HandlerFunc(s.handleSwitchGatewayModel)))
	s.mux.Handle("POST /api/gateway/models/certify", s.requireAuth(http.HandlerFunc(s.handleCertifyGatewayModel)))
	s.mux.Handle("POST /api/gateway/models/unsuspend", s.requireAuth(http.HandlerFunc(s.handleUnsuspendGatewayModel)))
}

func (s *Server) handleGetGatewayCatalog(w http.ResponseWriter, r *http.Request) {
	a := s.enterGateway(w, r, mfa.PlatformScope())
	if a == nil {
		return
	}
	v, err := a.Shelf(r.Context())
	if err != nil {
		s.gatewayError(w, r, err)
		return
	}
	writeJSON(w, v)
}

// auditedView is what an audit row says of a view or of a request.
func auditedView(v any) (map[string]any, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var out map[string]any
	return out, json.Unmarshal(raw, &out)
}

// gatewayEntry is what a gesture on the catalog is on.
type gatewayEntry struct {
	gesture, kind, id string
	// asked is what the audit says was asked.
	asked any
	// before reads what is there, a view; catalog.ErrNotFound for nothing yet.
	before func(ctx context.Context, a *gatewayadmin.Admin) (any, error)
	write  func(ctx context.Context, a *gatewayadmin.Admin, by string) error
}

// decideGatewayCatalog makes one gesture on the catalog and answers with what is
// there then.
func (s *Server) decideGatewayCatalog(w http.ResponseWriter, r *http.Request, e gatewayEntry) {
	a := s.enterGateway(w, r, mfa.PlatformScope())
	if a == nil {
		return
	}
	if e.id == "" {
		s.httpErrorCode(w, r, http.StatusBadRequest, "gateway_invalid", "say which provider, by its id, or which model, by its name")
		return
	}
	was, err := e.before(r.Context(), a)
	var before, asked map[string]any
	switch {
	case errors.Is(err, catalog.ErrNotFound):
		err = nil
	case err == nil:
		before, err = auditedView(was)
	}
	if err == nil {
		asked, err = auditedView(e.asked)
	}
	if err != nil {
		s.gatewayError(w, r, err)
		return
	}
	b := gatewayBudget{entry: e.id, kind: e.kind, by: mfa.PlatformScope(), grant: mfa.ManageGateway}
	if s.gatewayWrite(w, r, e.gesture, b, before, asked, func(ctx context.Context, by string) error { return e.write(ctx, a, by) }) {
		s.answerGateway(w, r, func(ctx context.Context) (any, error) { return a.Shelf(ctx) })
	}
}

func (s *Server) handlePutGatewayRate(w http.ResponseWriter, r *http.Request) {
	var req gatewayadmin.GatewayRateRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	s.decideGatewayCatalog(w, r, gatewayEntry{gesture: "rate", kind: "llm_gateway_rate", id: "rate", asked: req,
		before: func(ctx context.Context, a *gatewayadmin.Admin) (any, error) {
			rate, err := a.Catalog.Rate(ctx)
			return gatewayadmin.RateOf(rate), err
		},
		write: func(ctx context.Context, a *gatewayadmin.Admin, by string) error {
			return a.PutRate(ctx, req.Rev, req.USD, by)
		},
	})
}

func (s *Server) handlePutGatewayProvider(w http.ResponseWriter, r *http.Request) {
	var req gatewayadmin.GatewayProviderRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	said := struct {
		gatewayadmin.GatewayProviderRequest
		KeyReplaced bool `json:"key_replaced"`
	}{req, req.Key != ""}
	said.Key = ""
	s.decideGatewayCatalog(w, r, gatewayEntry{gesture: "provider", kind: "llm_gateway_provider", id: req.ID, asked: said,
		before: func(ctx context.Context, a *gatewayadmin.Admin) (any, error) {
			p, err := a.Catalog.Provider(ctx, req.ID)
			return gatewayadmin.ProviderOf(p), err
		},
		write: func(ctx context.Context, a *gatewayadmin.Admin, _ string) error { return a.PutProvider(ctx, req) },
	})
}

// decideGatewayModel makes one gesture on a model.
func (s *Server) decideGatewayModel(w http.ResponseWriter, r *http.Request, gesture, name string, asked any, write func(ctx context.Context, a *gatewayadmin.Admin, by string) error) {
	s.decideGatewayCatalog(w, r, gatewayEntry{gesture: gesture, kind: "llm_gateway_model", id: name, asked: asked, write: write,
		before: func(ctx context.Context, a *gatewayadmin.Admin) (any, error) {
			m, err := a.Catalog.Model(ctx, name)
			if err != nil {
				return nil, err
			}
			return gatewayadmin.ModelOf(m), nil
		},
	})
}

func (s *Server) handlePutGatewayModel(w http.ResponseWriter, r *http.Request) {
	var req gatewayadmin.GatewayModelRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	s.decideGatewayModel(w, r, "model", req.Name, req, func(ctx context.Context, a *gatewayadmin.Admin, _ string) error { return a.PutModel(ctx, req) })
}

func (s *Server) handleSwitchGatewayModel(w http.ResponseWriter, r *http.Request) {
	var req gatewayadmin.GatewayModelSwitchRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	gesture := "model-off"
	if req.Enabled {
		gesture = "model-on"
	}
	s.decideGatewayModel(w, r, gesture, req.Name, req, func(ctx context.Context, a *gatewayadmin.Admin, _ string) error {
		return a.SwitchModel(ctx, req.Name, req.Rev, req.Enabled)
	})
}

// handleCertifyGatewayModel starts a certification, which goes on after the answer.
func (s *Server) handleCertifyGatewayModel(w http.ResponseWriter, r *http.Request) {
	var req gatewayadmin.GatewayCertifyRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	s.decideGatewayModel(w, r, "certify", req.Name, req, func(ctx context.Context, a *gatewayadmin.Admin, by string) error {
		return a.Certify(ctx, req.Name, req.Rev, req.Most, by)
	})
}

func (s *Server) handleUnsuspendGatewayModel(w http.ResponseWriter, r *http.Request) {
	var req gatewayadmin.GatewayUnsuspendRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	s.decideGatewayModel(w, r, "unsuspend", req.Name, req, func(ctx context.Context, a *gatewayadmin.Admin, _ string) error {
		return a.Unsuspend(ctx, req)
	})
}
