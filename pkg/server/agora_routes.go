package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/iterion-cloud/iterion/pkg/agora"
	"github.com/iterion-cloud/iterion/pkg/agora/devicetoken"
	"github.com/iterion-cloud/iterion/pkg/audit"
	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/secrets"
)

// Agora (ADR-194) has a door of its own. A device token opens the relay's
// routes, which live under agoraPrefix, and no other route; the relay's
// routes accept a device token, and no other credential. The two halves are
// requireAgoraDevice and refuseDeviceToken. The routes a person uses to
// approve, list and revoke devices are ordinary account routes: a device
// token does not reach them.

// agoraPrefix is where a client's relay address points.
const agoraPrefix = "/api/agora/"

// The contract's codes that the account routes answer too.
const (
	agoraTokenRefused = string(agora.CodeTokenRefused)
	agoraNotEnabled   = string(agora.CodeNotEnabled)
	agoraMalformed    = string(agora.CodeMalformed)
)

// agoraOn reports whether this server runs Agora. Off, none of its routes and
// neither of its pages exist.
func (s *Server) agoraOn() bool {
	return s.cfg.AgoraEnabled && s.agoraRelay != nil
}

// wireAgora makes the relay, and ends what it and the devices keep of an
// account with that account's access. It asks nothing of AgoraEnabled: what
// was written while Agora was on ends all the same.
func (s *Server) wireAgora() {
	if s.authSvc == nil || s.agoraDevices == nil {
		return
	}
	s.authSvc.SetDeviceLister(func(ctx context.Context, userID string, now time.Time) ([]auth.DeviceSnapshot, error) {
		if !s.agoraOn() {
			return nil, nil
		}
		rows, err := s.agoraDevices.ListByUser(ctx, userID)
		if err != nil {
			return nil, err
		}
		out := make([]auth.DeviceSnapshot, 0, len(rows))
		for _, d := range rows {
			out = append(out, s.agoraDeviceSnapshot(d, now))
		}
		return out, nil
	})
	if s.cfg.AgoraStore == nil {
		s.authSvc.SetDeviceRevoker(s.agoraDevices)
		return
	}
	s.authSvc.SetDeviceRevoker(agora.Departures{Devices: s.agoraDevices, Store: s.cfg.AgoraStore})
	s.agoraRelay = agora.NewRelay(s.cfg.AgoraStore, s.agoraPeople(), s.cfg.AgoraLimits)
}

func (s *Server) registerAgoraRoutes() {
	s.registerAgoraTable()
	s.mux.Handle("GET /api/me/agora/devices", s.requireAuth(http.HandlerFunc(s.handleListAgoraDevices)))
	s.mux.Handle("POST /api/me/agora/devices", s.requireAuth(s.gateDerivation(auth.MintAgoraDevice, s.handleApproveAgoraDevice)))
	s.mux.Handle("DELETE /api/me/agora/devices/{device_id}", s.requireAuth(s.gateDerivation(auth.ChangeCredential, s.handleRevokeAgoraDevice)))
	// Public: the code and its verifier are the credential. Throttled like a
	// sign-in, on a bucket of its own: a client that retries its exchange must
	// not keep a person behind the same address from signing in.
	s.mux.HandleFunc("POST /api/auth/agora/exchange", s.limitRoute("agora", loginRouteBucket, nil)(s.handleExchangeAgoraCode))
}

func isAgoraPath(p string) bool {
	return strings.HasPrefix(p, agoraPrefix) || p == strings.TrimSuffix(agoraPrefix, "/")
}

// refuseDeviceToken answers a request that presents a device token anywhere
// but on Agora's routes, and reports whether it did. It names the kind, and
// reads nothing: the refusal is the same for a live token and a made-up one.
func (s *Server) refuseDeviceToken(w http.ResponseWriter, r *http.Request) bool {
	if !strings.HasPrefix(s.extractBearer(r), devicetoken.TokenPrefix) {
		return false
	}
	w.Header().Set("Cache-Control", "no-store")
	s.httpErrorCode(w, r, http.StatusUnauthorized, agoraTokenRefused, "a device token opens Agora's routes only")
	return true
}

type agoraDeviceKey struct{}

// agoraDevice is the device a request on the relay's routes comes from.
func agoraDevice(ctx context.Context) (devicetoken.Device, bool) {
	d, ok := ctx.Value(agoraDeviceKey{}).(devicetoken.Device)
	return d, ok
}

// requireAgoraDevice admits a live device token, read from the Authorization
// header alone, and nothing else. It puts the device in the context and no
// auth.Identity: a handler of the relay acts for a device, never with the
// rights of its owner.
//
// authMiddleware runs it over the whole prefix, and each route of the table
// carries it: the second pass finds the device of the first.
func (s *Server) requireAgoraDevice(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, done := agoraDevice(r.Context()); done {
			next.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		if !s.agoraOn() {
			httpError(w, http.StatusNotFound, "not found")
			return
		}
		d, err := s.verifyAgoraToken(r)
		if err != nil {
			s.agoraRefusal(w, r, err)
			return
		}
		if ok, retry, _ := s.rateLimit("agora-relay", "agora-relay:"+d.ID, agoraPace(s.cfg.AgoraLimits.RequestsPerMinute)); !ok {
			s.agoraRefusal(w, r, agoraTooFast(agora.SettingRequestsPerMinute, retry))
			return
		}
		r, done, ok := s.prepareRequest(w, r)
		if !ok {
			return
		}
		defer done()
		if r.Body != nil && r.Body != http.NoBody {
			// The device may have been revoked while it sent its body.
			d, err = s.verifyAgoraToken(r)
		}
		if err == nil {
			err = s.agoraDeviceAdmitted(r.Context(), d)
		}
		if err == nil && !s.agoraRouteExists(r) {
			err = &agora.Refusal{Code: agora.CodeMalformed, Text: "there is no such route"}
		}
		if err != nil {
			s.agoraRefusal(w, r, err)
			return
		}
		s.markAgoraDeviceUsed(d.ID)
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), agoraDeviceKey{}, d)))
	})
}

var (
	errAgoraToken      = errors.New("this route takes a live device token")
	errAgoraNotEnabled = errors.New("this organisation has not enabled Agora")
)

// verifyAgoraToken authenticates the bearer: its row exists, is not revoked,
// and its token has not expired.
func (s *Server) verifyAgoraToken(r *http.Request) (devicetoken.Device, error) {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	token = strings.TrimSpace(token)
	if !ok || !strings.HasPrefix(token, devicetoken.TokenPrefix) {
		return devicetoken.Device{}, errAgoraToken
	}
	d, err := s.agoraDevices.GetByTokenHash(r.Context(), devicetoken.Hash(token))
	if errors.Is(err, devicetoken.ErrNotFound) {
		return devicetoken.Device{}, errAgoraToken
	}
	if err != nil {
		return devicetoken.Device{}, fmt.Errorf("read the row of a device token: %w", err)
	}
	if !devicetoken.VerifyToken(token, d.TokenHash) || !d.Usable(time.Now().UTC(), s.cfg.AgoraTokenMaxTTL) {
		return devicetoken.Device{}, errAgoraToken
	}
	return d, nil
}

// agoraDeviceStanding asks what the row cannot say: the account, its
// membership, its sign-outs and the organisation, as they are now.
func (s *Server) agoraDeviceStanding(ctx context.Context, d devicetoken.Device) (identity.Org, error) {
	return s.authSvc.DeviceStanding(ctx, s.agoraDeviceSnapshot(d, time.Now().UTC()))
}

func (s *Server) agoraDeviceSnapshot(d devicetoken.Device, now time.Time) auth.DeviceSnapshot {
	return auth.DeviceSnapshot{
		ID: d.ID, UserID: d.UserID, OrgID: d.OrgID, Membership: d.Membership, ProofKind: devicetoken.ProofKind,
		Usable: d.Usable(now, s.cfg.AgoraTokenMaxTTL), Expires: d.ExpiresAt(s.cfg.AgoraTokenMaxTTL),
		Floor: d.TokenFloor, RevocationFloor: d.TokenRevocationFloor,
		Assurance: d.Assurance, Stamp: d.ProofStamp,
	}
}

// agoraDeviceAdmitted refuses a device that does not stand now, or whose
// organisation is closed to Agora.
func (s *Server) agoraDeviceAdmitted(ctx context.Context, d devicetoken.Device) error {
	org, err := s.agoraDeviceStanding(ctx, d)
	if err == nil && !org.AgoraOpen() {
		err = errAgoraNotEnabled
	}
	return err
}

// agoraRefusal answers a request on the relay's routes with the contract's
// code. A read that failed is the server's fault: a client drops its token on
// a 401, so a store outage never answers one.
func (s *Server) agoraRefusal(w http.ResponseWriter, r *http.Request, err error) {
	var refusal *agora.Refusal
	switch {
	case errors.As(err, &refusal):
		s.reflectAllowedOrigin(w, r)
		writeAgoraRefusal(w, refusal)
	case errors.Is(err, errAgoraToken), errors.Is(err, auth.ErrTokenRevoked):
		s.httpErrorCode(w, r, http.StatusUnauthorized, agoraTokenRefused, "%s", errAgoraToken.Error())
	case errors.Is(err, errAgoraNotEnabled):
		s.httpErrorCode(w, r, http.StatusForbidden, agoraNotEnabled, "%s", errAgoraNotEnabled.Error())
	case errors.Is(err, auth.ErrMFAUnknown):
		s.authError(w, r, err)
	default:
		s.identityFailure(w, r, fmt.Errorf("answer an Agora device: %w", err))
	}
}

const agoraCredential secrets.CredentialKind = "agora_device"

func agoraUseMarker(ds devicetoken.Store) secrets.UseMarker {
	if ds == nil {
		return nil
	}
	return func(ctx context.Context, use secrets.CredentialUse, at time.Time) error {
		err := ds.MarkUsed(ctx, use.ID, at)
		if errors.Is(err, devicetoken.ErrNotFound) {
			return nil
		}
		return err
	}
}

func (s *Server) markAgoraDeviceUsed(id string) {
	uses := s.credentialUses()
	ctx := detachedUseContext(agoraCredential, agoraUseMarker(s.agoraDevices))
	s.goSafe("agora-device-markused", func() { uses.RecordUse(ctx, secrets.CredentialUse{Kind: agoraCredential, ID: id}) })
}

// agoraDeviceView is a device as its owner sees it.
type agoraDeviceView struct {
	ID         string     `json:"id"`
	OrgID      string     `json:"org_id"`
	Label      string     `json:"label"`
	CreatedAt  time.Time  `json:"created_at"`
	IssuedAt   time.Time  `json:"issued_at"`
	ExpiresAt  *time.Time `json:"expires_at,omitempty"`
	LastUsedAt *time.Time `json:"last_used_at,omitempty"`
	// Active says whether the token works now. A device that is not active
	// takes a new approval, or is revoked.
	Active bool `json:"active"`
}

type agoraOrgView struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type agoraDevicesView struct {
	Devices []agoraDeviceView `json:"devices"`
	// Organizations are the ones a device can be approved for: the account
	// is a member, and Agora is enabled there.
	Organizations []agoraOrgView `json:"organizations"`
}

// handleListAgoraDevices lists the account's devices, revoked ones left out,
// and the organisations it can approve one for.
func (s *Server) handleListAgoraDevices(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	rows, err := s.agoraDevices.ListByUser(r.Context(), id.UserID)
	if err != nil {
		s.identityFailure(w, r, fmt.Errorf("list the devices of an account: %w", err))
		return
	}
	out := agoraDevicesView{Devices: []agoraDeviceView{}, Organizations: []agoraOrgView{}}
	for _, d := range rows {
		if d.RevokedAt != nil || id.PinRefusesOrg(d.OrgID) {
			continue
		}
		org, err := s.agoraDeviceStanding(r.Context(), d)
		if err != nil && !errors.Is(err, auth.ErrTokenRevoked) {
			s.identityFailure(w, r, fmt.Errorf("read the standing of a device: %w", err))
			return
		}
		out.Devices = append(out.Devices, agoraDeviceView{
			ID: d.ID, OrgID: d.OrgID, Label: d.Label, CreatedAt: d.CreatedAt, IssuedAt: d.IssuedAt,
			ExpiresAt: d.ExpiresAt(s.cfg.AgoraTokenMaxTTL), LastUsedAt: d.LastUsedAt,
			Active: err == nil && org.AgoraOpen(),
		})
	}
	memberships, err := s.authStore().ListOrgMembershipsByUser(r.Context(), id.UserID)
	if err != nil {
		s.identityFailure(w, r, fmt.Errorf("list the organisations of an account: %w", err))
		return
	}
	for _, m := range memberships {
		if id.PinRefusesOrg(m.OrgID) {
			continue
		}
		org, err := s.authStore().GetOrg(r.Context(), m.OrgID)
		if errors.Is(err, identity.ErrNotFound) {
			continue
		}
		if err != nil {
			s.identityFailure(w, r, fmt.Errorf("read an organisation of an account: %w", err))
			return
		}
		if org.AgoraOpen() {
			out.Organizations = append(out.Organizations, agoraOrgView{ID: org.ID, Name: org.Name})
		}
	}
	slices.SortFunc(out.Organizations, func(a, b agoraOrgView) int {
		return strings.Compare(a.Name+"\x00"+a.ID, b.Name+"\x00"+b.ID)
	})
	writeJSON(w, out)
}

type agoraApprovalReq struct {
	OrgID string `json:"org_id"`
	// Label names a new device to its owner. A renewal keeps the label the
	// device has.
	Label string `json:"label,omitempty"`
	// CodeChallenge is the client's PKCE S256 challenge.
	CodeChallenge string `json:"code_challenge"`
	// DeviceID asks for a new token for a device the account already has.
	DeviceID string `json:"device_id,omitempty"`
}

type agoraApprovalView struct {
	ActID     string    `json:"act_id,omitempty"`
	Code      string    `json:"code"`
	ExpiresAt time.Time `json:"expires_at"`
}

// maxAgoraLabel bounds a device's label, in characters.
const maxAgoraLabel = 80

func validAgoraLabel(label string) bool {
	return label != "" && utf8.ValidString(label) && utf8.RuneCountInString(label) <= maxAgoraLabel &&
		!strings.ContainsFunc(label, func(c rune) bool { return !unicode.IsPrint(c) })
}

// agoraOrgFor reads the organisation a device is approved for: the account is
// a member of it, whatever its platform role, and Agora is enabled there. It
// answers the identifier of that membership.
func (s *Server) agoraOrgFor(ctx context.Context, userID, orgID string) (string, error) {
	m, err := s.authStore().IdentifyOrgMembership(ctx, userID, orgID)
	if err == nil {
		var org identity.Org
		if org, err = s.authStore().GetOrg(ctx, orgID); err == nil && !org.AgoraOpen() {
			err = errAgoraNotEnabled
		}
	}
	if errors.Is(err, identity.ErrNotFound) {
		err = errAgoraNotMember
	}
	return m.ID, err
}

var errAgoraNotMember = errors.New("not a member of this organisation")

// agoraApprovalError answers the refusals of an approval.
func (s *Server) agoraApprovalError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, errAgoraNotMember):
		s.credentialError(w, r, http.StatusForbidden, "not_a_member", errAgoraNotMember.Error())
	case errors.Is(err, errAgoraNotEnabled):
		s.credentialError(w, r, http.StatusForbidden, agoraNotEnabled, errAgoraNotEnabled.Error())
	case errors.Is(err, devicetoken.ErrNotFound):
		s.credentialError(w, r, http.StatusNotFound, "agora_device_unknown", "no such device in this organisation")
	case errors.Is(err, devicetoken.ErrRevoked):
		s.credentialError(w, r, http.StatusConflict, "agora_device_revoked", "this device is revoked: it comes back as a new one")
	default:
		s.authError(w, r, err)
	}
}

// handleApproveAgoraDevice turns the approval of a signed-in person into a
// one-time code bound to the client's challenge. No token exists yet, and the
// browser never sees one: the client trades the code for it
// (handleExchangeAgoraCode).
//
// It asks the proof of identity a personal access token asks, judged in the
// organisation the device is approved for.
func (s *Server) handleApproveAgoraDevice(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	var req agoraApprovalReq
	if !decodeJSON(w, r, &req) {
		return
	}
	req.Label = strings.TrimSpace(req.Label)
	switch {
	case req.OrgID == "":
		httpError(w, http.StatusBadRequest, "org_id required")
		return
	case !devicetoken.ValidChallenge(req.CodeChallenge):
		httpError(w, http.StatusBadRequest, "code_challenge must be a PKCE S256 challenge")
		return
	case req.DeviceID == "" && !validAgoraLabel(req.Label):
		httpError(w, http.StatusBadRequest, "label must be 1 to %d printable characters", maxAgoraLabel)
		return
	}
	membership, err := s.agoraOrgFor(r.Context(), id.UserID, req.OrgID)
	if err != nil {
		s.agoraApprovalError(w, r, err)
		return
	}
	now := time.Now().UTC().Truncate(time.Millisecond)
	g := devicetoken.Grant{
		Proof:    devicetoken.Proof{Membership: membership},
		DeviceID: req.DeviceID, UserID: id.UserID, OrgID: req.OrgID, Label: req.Label,
		Challenge: req.CodeChallenge, SessionLineage: id.SessionLineage, SessionGeneration: id.SessionGeneration,
		CreatedAt: now, ExpiresAt: now.Add(devicetoken.GrantTTL),
	}
	if req.DeviceID != "" {
		g.Label, g.Replaces, err = s.renewableAgoraDevice(r.Context(), g)
	} else {
		g.DeviceID, err = devicetoken.NewID()
	}
	if err != nil {
		s.agoraApprovalError(w, r, err)
		return
	}
	code, hash, err := devicetoken.MintCode()
	if err != nil {
		s.identityFailure(w, r, fmt.Errorf("mint an approval code: %w", err))
		return
	}
	g.CodeHash = hash
	if !s.authSvc.RecordsEnabled() {
		err = s.agoraDevices.PutGrant(r.Context(), g)
	} else {
		var starter auth.Starter
		starter, err = s.authSvc.PlanAction(r.Context(), id, mfa.Action{
			Operation: "approve-agora-device", Target: req.OrgID, Scope: mfa.ScopeForOrg(req.OrgID),
			Category: mfa.Credentials, Grant: mfa.View,
		})
		if err == nil {
			var replayed bool
			replayed, err = s.authSvc.WriteStarter(r.Context(), starter, []string{req.DeviceID, req.Label, req.CodeChallenge}, func(act auth.Write) error {
				if _, err := s.agoraOrgFor(act.Context(), id.UserID, req.OrgID); err != nil {
					return err
				}
				u, proof := act.Account(), act.Assurance()
				g.TokenFloor, g.TokenRevocationFloor = u.TokenFloor, u.TokenRevocationFloor
				g.Assurance = &proof
				g.ProofStamp = identity.StampProvenance(now, devicetoken.ProofKind, u.ID, g.DeviceID)
				return s.agoraDevices.PutGrant(act.Context(), g)
			})
			if err == nil && replayed {
				actDone(w, r)
				return
			}
		}
	}
	if err != nil {
		s.agoraApprovalError(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusCreated)
	writeJSON(w, agoraApprovalView{ActID: auth.ActID(r.Context()), Code: code, ExpiresAt: g.ExpiresAt})
}

// renewableAgoraDevice answers the label of the device a renewal names, and the
// hash of its current token, once it is the account's, in that organisation,
// and not revoked.
func (s *Server) renewableAgoraDevice(ctx context.Context, g devicetoken.Grant) (label, tokenHash string, err error) {
	d, err := s.agoraDevices.Get(ctx, g.DeviceID)
	if err != nil {
		return "", "", err
	}
	if d.UserID != g.UserID || d.OrgID != g.OrgID {
		return "", "", devicetoken.ErrNotFound
	}
	if d.RevokedAt != nil {
		return "", "", devicetoken.ErrRevoked
	}
	return d.Label, d.TokenHash, nil
}

type agoraExchangeReq struct {
	Code         string `json:"code"`
	CodeVerifier string `json:"code_verifier"`
}

type agoraExchangeView struct {
	// Token is shown here once and stored nowhere.
	Token     string     `json:"token"`
	Device    string     `json:"device"`
	Account   string     `json:"account"`
	OrgID     string     `json:"org_id"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
}

// errAgoraCode is the one answer to every reason a code gives no token, so
// that an answer says nothing of a code to whoever does not hold it.
var errAgoraCode = errors.New("this code is unknown, expired or already used: start again")

// handleExchangeAgoraCode trades a code and its verifier for a device token.
//
// The code is taken before anything is judged: a wrong verifier has used it
// up. The approval is then judged as it stands now — the session it was given
// from, the account, its membership, the organisation — and once more after
// the row is written, on the row as it is then: a "sign out everywhere", a
// disable or a removal from the organisation that ran in between may have
// revoked the account's devices without seeing this one, and the owner may
// have revoked it. After a refusal, a write whose answer is an error, or a
// check that did not complete, nobody is shown the token, and a new device
// goes. Whatever ends the device after that second look ends it as on any
// other day: its token is refused at its next use. Of two approvals of one
// renewal, the first exchanged gives a token.
func (s *Server) handleExchangeAgoraCode(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	var req agoraExchangeReq
	if err := readJSON(r, &req); err != nil || req.Code == "" || req.CodeVerifier == "" {
		s.httpErrorCode(w, r, http.StatusBadRequest, agoraMalformed, "a JSON body with code and code_verifier is required")
		return
	}
	now := time.Now().UTC().Truncate(time.Millisecond)
	g, err := s.agoraDevices.TakeGrant(r.Context(), devicetoken.Hash(req.Code), now)
	if errors.Is(err, devicetoken.ErrNotFound) || err == nil && !devicetoken.VerifyChallenge(req.CodeVerifier, g.Challenge) {
		err = errAgoraCode
	}
	if err != nil {
		s.agoraExchangeError(w, r, err)
		return
	}
	token, hash, err := devicetoken.MintToken()
	if err != nil {
		s.agoraExchangeError(w, r, err)
		return
	}
	d := devicetoken.Device{
		Proof: g.Proof, ID: g.DeviceID, UserID: g.UserID, OrgID: g.OrgID, Label: g.Label,
		TokenHash: hash, CreatedAt: now, IssuedAt: now,
	}
	if err := s.agoraApprovalStands(r.Context(), g, d); err != nil {
		s.agoraExchangeError(w, r, err)
		return
	}
	action := "agora.device_granted"
	if g.Renews() {
		action = "agora.device_renewed"
		err = s.agoraDevices.Renew(r.Context(), devicetoken.Renewal{
			Proof: g.Proof, ID: g.DeviceID, UserID: g.UserID, OrgID: g.OrgID, Replaces: g.Replaces, TokenHash: hash, IssuedAt: now,
		})
		if errors.Is(err, devicetoken.ErrNotFound) {
			err = errAgoraCode
		}
	} else {
		err = s.agoraDevices.Create(r.Context(), d)
	}
	if err == nil {
		d, err = s.agoraDevices.GetByTokenHash(r.Context(), hash)
		if errors.Is(err, devicetoken.ErrNotFound) {
			err = errAgoraCode
		} else if err == nil {
			err = s.agoraApprovalStands(r.Context(), g, d)
		}
	}
	if err != nil {
		if rerr := s.discardAgoraDevice(r.Context(), g, hash); rerr != nil {
			err = fmt.Errorf("discard the device %s whose token nobody was shown: %w (refusal: %v)", g.DeviceID, rerr, err)
		}
		s.agoraExchangeError(w, r, err)
		return
	}
	expires := d.ExpiresAt(s.cfg.AgoraTokenMaxTTL)
	s.auditWriteActor(r, audit.ScopeTenant, d.OrgID, d.UserID, "user", action, "agora_device", d.ID, map[string]any{"expires_at": expires})
	w.WriteHeader(http.StatusCreated)
	writeJSON(w, agoraExchangeView{Token: token, Device: d.ID, Account: d.UserID, OrgID: d.OrgID, ExpiresAt: expires})
}

// discardAgoraDevice takes back a new device whose token nobody was shown: it
// must not outlive an erasure that ran meanwhile. A renewed one stays as it
// is. Its row was there all along for whatever ends the account's access, and
// what refused this approval may leave the device alone: its owner renews it
// again. If the store fails here too, the new device stays on its owner's
// page, with a token nobody holds.
func (s *Server) discardAgoraDevice(ctx context.Context, g devicetoken.Grant, tokenHash string) error {
	if g.Renews() {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), grantCompensationTimeout)
	defer cancel()
	return s.agoraDevices.Discard(ctx, tokenHash)
}

// revokeAgoraDevice ends one device and the key packages that wait for it. It
// reports whether the device was live until now.
func (s *Server) revokeAgoraDevice(ctx context.Context, id, userID string) (bool, error) {
	revoked, err := s.agoraDevices.Revoke(ctx, id, userID, time.Now().UTC())
	if err != nil || s.cfg.AgoraStore == nil {
		return revoked, err
	}
	return revoked, s.cfg.AgoraStore.RemovePackages(ctx, userID, id)
}

// agoraApprovalStands asks whether the approval g still gives device d: the
// session that approved is not signed out, and the device itself would stand.
func (s *Server) agoraApprovalStands(ctx context.Context, g devicetoken.Grant, d devicetoken.Device) error {
	approver := auth.Identity{
		UserID: g.UserID, Credential: auth.CredentialAccessToken,
		SessionLineage: g.SessionLineage, SessionGeneration: g.SessionGeneration,
	}
	if _, err := s.authSvc.CheckStanding(auth.WithLanding(ctx, mfa.ScopeForOrg(g.OrgID)), approver); err != nil {
		if mapAuthErrorStatus(err) < http.StatusInternalServerError {
			return errAgoraCode
		}
		return err
	}
	org, err := s.agoraDeviceStanding(ctx, d)
	if errors.Is(err, auth.ErrTokenRevoked) {
		return errAgoraCode
	}
	if err == nil && !org.AgoraOpen() {
		return errAgoraNotEnabled
	}
	return err
}

func (s *Server) agoraExchangeError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, errAgoraCode):
		s.httpErrorCode(w, r, http.StatusUnauthorized, "agora_code_refused", "%s", errAgoraCode.Error())
	case errors.Is(err, errAgoraNotEnabled):
		s.httpErrorCode(w, r, http.StatusForbidden, agoraNotEnabled, "%s", errAgoraNotEnabled.Error())
	case errors.Is(err, auth.ErrMFAUnknown):
		s.authError(w, r, err)
	default:
		s.identityFailure(w, r, fmt.Errorf("exchange an approval code: %w", err))
	}
}

// handleRevokeAgoraDevice ends a device of the caller's account for good.
// Revoking a device twice answers 204 twice, and audits once.
func (s *Server) handleRevokeAgoraDevice(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	deviceID := r.PathValue("device_id")
	d, err := s.agoraDevices.Get(r.Context(), deviceID)
	if err == nil && id.PinRefusesOrg(d.OrgID) {
		err = devicetoken.ErrNotFound
	}
	var revoked bool
	if err == nil {
		revoked, err = s.revokeAgoraDevice(r.Context(), deviceID, id.UserID)
	}
	if errors.Is(err, devicetoken.ErrNotFound) {
		s.credentialError(w, r, http.StatusNotFound, "agora_device_unknown", "no such device on this account")
		return
	}
	if revoked {
		s.auditOrg(r, d.OrgID, "agora.device_revoked", "agora_device", d.ID, nil)
	}
	if err != nil {
		s.identityFailure(w, r, fmt.Errorf("revoke a device: %w", err))
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
