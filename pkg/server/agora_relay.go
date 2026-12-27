package server

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/iterion-cloud/iterion/internal/httpx"
	"github.com/iterion-cloud/iterion/pkg/agora"
	"github.com/iterion-cloud/iterion/pkg/agora/devicetoken"
	"github.com/iterion-cloud/iterion/pkg/identity"
)

// The relay's routes: they read a request, ask pkg/agora, and write its
// answer. The rules are pkg/agora's.

// agoraPeople answers the relay from the accounts of this server.
type agoraPeople struct {
	users   identity.Store
	devices devicetoken.Store
}

func (p agoraPeople) Member(ctx context.Context, org, account string) (agora.Member, bool, error) {
	m, err := p.users.IdentifyOrgMembership(ctx, account, org)
	if errors.Is(err, identity.ErrNotFound) {
		return agora.Member{}, false, nil
	}
	if err != nil {
		return agora.Member{}, false, fmt.Errorf("read a membership: %w", err)
	}
	return agora.Member{ID: m.ID, Administrator: m.Role.AtLeast(identity.OrgRoleAdmin)}, true, nil
}

func (p agoraPeople) Memberships(ctx context.Context, org string) (map[string]string, error) {
	rows, err := p.users.ListOrgMembershipsByOrg(ctx, org)
	if err != nil {
		return nil, fmt.Errorf("list the members of an organisation: %w", err)
	}
	out := make(map[string]string, len(rows))
	for _, m := range rows {
		out[m.UserID] = m.ID
	}
	return out, nil
}

func (p agoraPeople) DeviceOwner(ctx context.Context, org, device string) (string, bool, error) {
	d, err := p.devices.Get(ctx, device)
	if errors.Is(err, devicetoken.ErrNotFound) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("read a device: %w", err)
	}
	return d.UserID, d.OrgID == org && d.RevokedAt == nil, nil
}

// registerAgoraTable mounts every route a device token opens, all of them
// under agoraPrefix and each behind requireAgoraDevice.
func (s *Server) registerAgoraTable() {
	s.mux.Handle("GET /api/agora/versions", s.requireAgoraDevice(http.HandlerFunc(s.handleAgoraVersions)))
	s.mux.Handle("GET /api/agora/v0/relay", s.requireAgoraDevice(s.agoraRoute(s.agoraHello)))
	s.mux.Handle("GET /api/agora/v0/logs", s.requireAgoraDevice(s.agoraRoute(s.agoraListLogs)))
	s.mux.Handle("POST /api/agora/v0/logs", s.requireAgoraDevice(s.agoraRoute(s.agoraCreateLog)))
	s.mux.Handle("DELETE /api/agora/v0/logs/{log}", s.requireAgoraDevice(s.agoraRoute(s.agoraCloseLog)))
	s.mux.Handle("GET /api/agora/v0/logs/{log}/entries", s.requireAgoraDevice(s.agoraRoute(s.agoraReadEntries)))
	s.mux.Handle("POST /api/agora/v0/logs/{log}/entries", s.requireAgoraDevice(s.agoraRoute(s.agoraAppendEntry)))
	s.mux.Handle("POST /api/agora/v0/wait", s.requireAgoraDevice(s.agoraRoute(s.agoraWait)))
	s.mux.Handle("GET /api/agora/v0/logs/{log}/access", s.requireAgoraDevice(s.agoraRoute(s.agoraListAccess)))
	s.mux.Handle("PUT /api/agora/v0/logs/{log}/access/{account}", s.requireAgoraDevice(s.agoraRoute(s.agoraGrantAccess)))
	s.mux.Handle("DELETE /api/agora/v0/logs/{log}/access/{account}", s.requireAgoraDevice(s.agoraRoute(s.agoraRemoveAccess)))
	s.mux.Handle("GET /api/agora/v0/key-packages", s.requireAgoraDevice(s.agoraRoute(s.agoraStock)))
	s.mux.Handle("POST /api/agora/v0/key-packages", s.requireAgoraDevice(s.agoraRoute(s.agoraPublish)))
	s.mux.Handle("POST /api/agora/v0/key-packages/take", s.requireAgoraDevice(s.agoraRoute(s.agoraTake)))
}

// agoraAct handles one request of a device. A nil answer is a 204.
type agoraAct func(r *http.Request, c agora.Caller) (any, error)

func (s *Server) agoraRoute(act agoraAct) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := s.agoraCaller(r.Context())
		var answer any
		if err == nil {
			answer, err = act(r, c)
		}
		switch {
		case err != nil:
			s.agoraRefusal(w, r, err)
		case answer == nil:
			w.WriteHeader(http.StatusNoContent)
		default:
			writeJSON(w, answer)
		}
	})
}

// agoraCaller names who the device of a request speaks for.
func (s *Server) agoraCaller(ctx context.Context) (agora.Caller, error) {
	d, ok := agoraDevice(ctx)
	if !ok {
		return agora.Caller{}, errAgoraToken
	}
	m, member, err := s.agoraPeople().Member(ctx, d.OrgID, d.UserID)
	if err != nil {
		return agora.Caller{}, err
	}
	if !member {
		return agora.Caller{}, errAgoraToken
	}
	return agora.Caller{Org: d.OrgID, Account: d.UserID, Device: d.ID, Membership: m.ID, Administrator: m.Administrator}, nil
}

func (s *Server) agoraPeople() agoraPeople {
	return agoraPeople{users: s.authStore(), devices: s.agoraDevices}
}

func (s *Server) handleAgoraVersions(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, agora.Versions{Relay: []string{agora.Version}})
}

func (s *Server) agoraHello(r *http.Request, c agora.Caller) (any, error) {
	return s.agoraRelay.Hello(r.Context(), c)
}

func (s *Server) agoraListLogs(r *http.Request, c agora.Caller) (any, error) {
	return s.agoraRelay.List(r.Context(), c, r.URL.RawQuery)
}

func (s *Server) agoraCreateLog(r *http.Request, c agora.Caller) (any, error) {
	n, err := agoraBody(r, agora.ParseCreateLog)()
	if err != nil {
		return nil, err
	}
	return s.agoraRelay.Create(r.Context(), c, n)
}

func (s *Server) agoraCloseLog(r *http.Request, c agora.Caller) (any, error) {
	return nil, s.agoraRelay.Close(r.Context(), c, r.PathValue("log"))
}

func (s *Server) agoraReadEntries(r *http.Request, c agora.Caller) (any, error) {
	return s.agoraRelay.Read(r.Context(), c, r.PathValue("log"), r.URL.RawQuery)
}

func (s *Server) agoraAppendEntry(r *http.Request, c agora.Caller) (any, error) {
	return s.agoraRelay.Append(r.Context(), c, r.PathValue("log"), agoraBody(r, agora.ParseAppend))
}

// agoraWait answers what changed only to a device that still stands: it may
// have been revoked, or its organisation closed to Agora, during the wait.
func (s *Server) agoraWait(r *http.Request, c agora.Caller) (any, error) {
	w, err := agoraBody(r, agora.ParseWait)()
	if err != nil {
		return nil, err
	}
	ready, err := s.agoraRelay.Wait(r.Context(), c, w, s.drainBegan)
	if err != nil {
		return nil, err
	}
	d, err := s.agoraDevices.Get(r.Context(), c.Device)
	if errors.Is(err, devicetoken.ErrNotFound) {
		err = errAgoraToken
	}
	if err == nil {
		err = s.agoraDeviceAdmitted(r.Context(), d)
	}
	return ready, err
}

func (s *Server) agoraListAccess(r *http.Request, c agora.Caller) (any, error) {
	return s.agoraRelay.Access(r.Context(), c, r.PathValue("log"))
}

func (s *Server) agoraGrantAccess(r *http.Request, c agora.Caller) (any, error) {
	return nil, s.agoraRelay.Grant(r.Context(), c, r.PathValue("log"), r.PathValue("account"), agoraBody(r, agora.ParseGrant))
}

func (s *Server) agoraRemoveAccess(r *http.Request, c agora.Caller) (any, error) {
	return nil, s.agoraRelay.Remove(r.Context(), c, r.PathValue("log"), r.PathValue("account"))
}

func (s *Server) agoraStock(r *http.Request, c agora.Caller) (any, error) {
	return s.agoraRelay.Stock(r.Context(), c)
}

func (s *Server) agoraPublish(r *http.Request, c agora.Caller) (any, error) {
	n, err := agoraBody(r, agora.ParsePublish)()
	if err != nil {
		return nil, err
	}
	return s.agoraRelay.Publish(r.Context(), c, n)
}

// agoraTake is limited per device that asks and per device asked for: one
// client could otherwise empty the stock of another.
func (s *Server) agoraTake(r *http.Request, c agora.Caller) (any, error) {
	t, err := agoraBody(r, agora.ParseTake)()
	if err != nil {
		return nil, err
	}
	perMinute := s.cfg.AgoraLimits.TakesPerMinute
	for _, key := range []string{"agora-take:by:" + c.Device, "agora-take:of:" + c.Org + ":" + t.Device} {
		if ok, retry, _ := s.rateLimit("agora-take", key, agoraPace(perMinute)); !ok {
			return nil, agoraTooFast(agora.SettingTakesPerMinute, retry)
		}
	}
	return s.agoraRelay.Take(r.Context(), c, t)
}

// agoraBody reads the body of r, bounded already by prepareRequest, when it
// is called.
func agoraBody[T any](r *http.Request, parse func([]byte) (T, error)) func() (T, error) {
	return func() (T, error) {
		data, err := io.ReadAll(r.Body)
		if err != nil {
			var none T
			return none, fmt.Errorf("read the body of a request: %w", err)
		}
		return parse(data)
	}
}

// agoraPace is a rate a client may also spend at once.
func agoraPace(perMinute int64) authBucketCfg {
	return authBucketCfg{rate: float64(perMinute) / 60, burst: float64(perMinute)}
}

func agoraTooFast(setting string, retry time.Duration) error {
	return &agora.Refusal{Code: agora.CodeRateExceeded, Text: "too many requests: ask again later", Setting: setting, RetryAfter: retry}
}

// writeAgoraRefusal writes a refusal whole, whatever its status: a client acts
// on the code and the setting of a 503 or a 507, and nothing in them comes
// from a failure.
func writeAgoraRefusal(w http.ResponseWriter, refusal *agora.Refusal) {
	if refusal.Code == agora.CodeRateExceeded {
		w.Header().Set("Retry-After", strconv.Itoa(max(1, int(math.Ceil(refusal.RetryAfter.Seconds())))))
	}
	httpx.WriteJSON(w, refusal.Status(), refusal)
}

// agoraSmallBody bounds the bodies that carry no payload. The largest one is
// a wait on 256 logs.
const agoraSmallBody = 64 << 10

// agoraPayloadBody bounds the bodies that carry one. A payload takes a third
// more in base64, and the other fields well under the slack.
func (s *Server) agoraPayloadBody() int64 {
	return int64(base64.StdEncoding.EncodedLen(int(s.cfg.AgoraLimits.EntryBytes))) + agoraSmallBody
}

// agoraBodyRefused answers a body prepareRequest gave up on, in the
// contract's codes, and reports whether the request is Agora's.
func (s *Server) agoraBodyRefused(w http.ResponseWriter, r *http.Request, p requestPolicy, status int) bool {
	if !isAgoraPath(r.URL.Path) {
		return false
	}
	refusal := &agora.Refusal{Code: agora.CodeMalformed, Text: "the body could not be read"}
	if status == http.StatusRequestEntityTooLarge {
		refusal.Text = "the body is larger than this route takes"
		if p.limit > agoraSmallBody {
			errors.As(agora.EntryTooLarge(), &refusal)
		}
	}
	writeAgoraRefusal(w, refusal)
	return true
}

// agoraRouteExists reports whether a request under agoraPrefix has a route of
// its own there. The mux would send any other one to the studio's page, and
// takes a HEAD for a GET, which the contract does not.
func (s *Server) agoraRouteExists(r *http.Request) bool {
	method, path, _ := strings.Cut(s.routePattern(r), " ")
	return method == r.Method && strings.HasPrefix(path, agoraPrefix)
}
