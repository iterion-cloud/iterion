package server

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/credpool"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
)

func TestPlatformRegistrationFollowsTheWrapper(t *testing.T) {
	f := newAuthRouteFixture(t)
	s := f.s
	mux := newRecordingMux()
	noop := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})
	mux.Handle("POST /api/unrelated", s.requireSuperAdmin(noop))
	mux.ServeMux.Handle("GET /api/unrelated", s.requireSuperAdmin(noop))
	mux.Handle("POST /api/admin/unrelated", s.requireAuth(noop))
	if p := mux.policies["POST /api/admin/unrelated"]; p.landing == mfa.ScopePlatform || p.category == mfa.Platform {
		t.Fatal("the path conferred platform authority")
	}
	if p := mux.policies["GET /api/unrelated"]; p.public || p.write || p.landing != mfa.ScopePlatform || p.category != "" {
		t.Fatal("platform read not scoped as a read")
	}
	for _, item := range []struct {
		mux     *recordingMux
		pattern string
	}{
		{mux, "POST /api/unrelated"},
		{s.mux, "POST /api/v1/plugins/{name}/enable"},
		{s.mux, "POST /api/v1/plugins/{name}/disable"},
		{s.mux, "POST /api/v1/plugins/install"},
		{s.mux, "DELETE /api/v1/plugins/{name}"},
		{s.mux, "PUT /api/v1/plugins/{name}/config"},
		{s.mux, "POST /api/v1/plugins/{name}/lifecycle/{phase}"},
	} {
		if p, ok := item.mux.policies[item.pattern]; !ok || p.public || !p.write || p.landing != mfa.ScopePlatform || p.category != mfa.Platform {
			t.Errorf("%s lost its platform contract", item.pattern)
		}
	}
}

// Admission is not a write permit. Two independent servers share the
// account, the standing transaction and the act history.
func TestPlatformMutationStanding(t *testing.T) {
	for _, kind := range []string{"platformMutation", "platformWrite", "platformCAS", "poolWrite"} {
		t.Run(kind, func(t *testing.T) {
			a, b, admin, demote := platformReplicas(t)
			if kind == "poolWrite" {
				a.credPoolPools = credpool.NewMemoryPoolStore()
				b.credPoolPools = a.credPoolPools
				if err := a.credPoolPools.Upsert(t.Context(), credpool.Pool{ID: "pool", OwnerType: credpool.PoolOwnerPlatform}); err != nil {
					t.Fatal(err)
				}
			}
			ctx, err := auth.WithActID(auth.WithIdentity(t.Context(), admin), "")
			if err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/admin/example", nil)
			if !a.platformAuthority(httptest.NewRecorder(), req) {
				t.Fatal("missing initial authority")
			}
			calls := 0
			write := func(tx context.Context) error {
				calls++
				if !credentialtx.InTransaction(tx) {
					t.Fatal("storage received the pre-admission context")
				}
				return nil
			}
			submit := func(s *Server) bool {
				w := httptest.NewRecorder()
				switch kind {
				case "platformWrite":
					return s.platformWrite(w, req, kind, nil, write)
				case "platformCAS":
					ok, err, answered := s.platformCAS(w, req, true, kind, nil, func(tx context.Context) (bool, error) { return true, write(tx) })
					return ok && !answered && err == nil
				case "poolWrite":
					pool, err := s.credPoolPools.Get(ctx, "pool")
					if err != nil {
						t.Fatal(err)
					}
					return s.poolWrite(w, req, pool, kind, nil, write)
				default:
					replay, err := s.platformMutation(ctx, kind, nil, write)
					return err == nil && !replay
				}
			}
			if !submit(a) || calls != 1 {
				t.Fatal("first write not committed once")
			}
			if submit(b) || calls != 1 {
				t.Fatal("other replica repeated a completed write")
			}
			ctx, err = auth.WithActID(auth.WithIdentity(t.Context(), admin), "")
			if err != nil {
				t.Fatal(err)
			}
			req = req.WithContext(ctx)
			demote()
			if submit(a) || calls != 1 {
				t.Fatal("write after demotion")
			}
		})
	}
}

func TestPlatformWriteDiscardsAnAbortedChange(t *testing.T) {
	a, b, id, _ := platformReplicas(t)
	ctx, err := auth.WithActID(auth.WithIdentity(t.Context(), id), "")
	if err != nil {
		t.Fatal(err)
	}
	before, err := a.authStore().GetUser(ctx, id.UserID)
	if err != nil {
		t.Fatal(err)
	}
	name := "tentative"
	abort := errors.New("abort after staging")
	_, err = a.platformMutation(ctx, "test.stage", nil, func(tx context.Context) error {
		if _, err := a.authStore().PatchUser(tx, id.UserID, identity.UserPatch{Name: &name}); err != nil {
			return err
		}
		return abort
	})
	if !errors.Is(err, abort) {
		t.Fatal("injected abort did not reach transaction")
	}
	after, err := b.authStore().GetUser(ctx, id.UserID)
	if err != nil || before.Name != after.Name || before.Touch != after.Touch {
		t.Fatal("staged change escaped rollback")
	}
	replay, err := b.platformMutation(ctx, "test.stage", nil, func(tx context.Context) error {
		_, err := b.authStore().PatchUser(tx, id.UserID, identity.UserPatch{Name: &name})
		return err
	})
	if err != nil || replay {
		t.Fatal("aborted id retired prematurely")
	}
	after, err = a.authStore().GetUser(ctx, id.UserID)
	if err != nil || after.Name != name || after.Touch <= before.Touch || after.CredentialVersion != before.CredentialVersion {
		t.Fatal("wrong commit or standing stamp")
	}
}
func TestPlatformReadsLoseAuthorityAtTheLandingScope(t *testing.T) {
	a, _, admin, demote := platformReplicas(t)
	a.cfg.Mode = "cloud"
	ctx := auth.WithIdentity(t.Context(), admin)
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/v1/marketplace/bots", nil)
	if !a.marketplaceViewer(req).IsSuperAdmin || !a.credentialDescriptorsFor(ctx, admin, "").scopeAdmin {
		t.Fatal("missing initial read authority")
	}
	demote()
	if a.marketplaceViewer(req).IsSuperAdmin || a.credentialDescriptorsFor(ctx, admin, "").scopeAdmin {
		t.Fatal("stale bearer granted platform visibility")
	}
}
