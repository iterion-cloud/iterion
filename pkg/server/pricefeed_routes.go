package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"reflect"
	"sort"
	"strings"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/pricefeed"
	"github.com/iterion-cloud/iterion/pkg/textclip"
)

// The price feed's control surface (ADR-163 §5): the platform's, an
// org's and a team's own feed list — CRUD with CAS — and the manual sync
// that forces one feed or all of them, answering what changed per id;
// beside them, a team's effective view (pricefeed_effective.go).
// The routing-policy routes are the precedent: one document per scope,
// super-admin / org-admin / team-admin managed, every write through
// validation, a stale CAS loses as a loud 409.

func (s *Server) registerPriceFeedRoutes() {
	s.mux.Handle("GET /api/admin/price-feeds", s.requireSuperAdmin(http.HandlerFunc(s.handleGetPlatformPriceFeeds)))
	s.mux.Handle("PUT /api/admin/price-feeds", s.requireSuperAdmin(http.HandlerFunc(s.handlePutPlatformPriceFeeds)))
	s.mux.Handle("POST /api/admin/price-feeds/sync", s.requireSuperAdmin(http.HandlerFunc(s.handleSyncPlatformPriceFeeds)))
	s.mux.Handle("GET /api/orgs/{id}/price-feeds", s.requireAuth(http.HandlerFunc(s.handleGetOrgPriceFeeds)))
	s.mux.Handle("PUT /api/orgs/{id}/price-feeds", s.requireAuth(http.HandlerFunc(s.handlePutOrgPriceFeeds)))
	s.mux.Handle("POST /api/orgs/{id}/price-feeds/sync", s.requireAuth(http.HandlerFunc(s.handleSyncOrgPriceFeeds)))
	s.mux.Handle("GET /api/teams/{id}/price-feeds", s.requireAuth(http.HandlerFunc(s.handleGetTeamPriceFeeds)))
	s.mux.Handle("PUT /api/teams/{id}/price-feeds", s.requireAuth(http.HandlerFunc(s.handlePutTeamPriceFeeds)))
	s.mux.Handle("POST /api/teams/{id}/price-feeds/sync", s.requireAuth(http.HandlerFunc(s.handleSyncTeamPriceFeeds)))
	s.mux.Handle("GET /api/teams/{id}/price-feeds/effective", s.requireAuth(http.HandlerFunc(s.handleGetTeamPriceFeedsEffective)))
}

// priceFeedView is one feed's GET answer: the config as stored and the
// state as it reads NOW — status derived at read time, because
// staleness arrives with the clock, not with a write. A declaration's
// answer is its config: status declared, its entry count and the
// config's write stamp, no window.
type priceFeedView struct {
	Feed pricefeed.FeedConfig `json:"feed"`
	// RedactedParams names, sorted, the params Feed.Params does not render
	// as stored (redactFeedParams): a client that writes a read list back
	// restates their values, or the PUT stores the redaction in their place.
	RedactedParams []string           `json:"redacted_params,omitempty"`
	Status         string             `json:"status"` // ok | stale | failing | never | declared
	Entries        int                `json:"entries,omitempty"`
	RefreshedAt    *time.Time         `json:"refreshed_at,omitempty"`
	DeclaredAt     *time.Time         `json:"declared_at,omitempty"`
	FreshFor       pricefeed.Duration `json:"fresh_for,omitempty"`
	LastError      string             `json:"last_error,omitempty"`
}

// priceFeedsView is the scope's whole answer: the stored list with its
// CAS stamp, every feed's live state folded in.
type priceFeedsView struct {
	Scope     string          `json:"scope"` // "platform" | "org" | "team"
	Origin    string          `json:"origin"`
	Feeds     []priceFeedView `json:"feeds"`
	UpdatedAt *time.Time      `json:"updated_at,omitempty"`
	UpdatedBy string          `json:"updated_by,omitempty"`
	Sources   []string        `json:"source_types"` // the registered vocabulary
}

// priceFeedsPutReq is the PUT body: the whole feed list replaces the
// document (an empty list clears the feeds but keeps the document),
// `null` clears the record outright. Absent feeds is a 400 — a body
// naming nothing is a misfire, and a blind rewrite would bump the CAS
// stamp under a concurrent editor.
type priceFeedsPutReq struct {
	Feeds             json.RawMessage `json:"feeds"`
	ExpectedUpdatedAt *time.Time      `json:"expected_updated_at,omitempty"`
}

// priceFeedsSyncReq is the sync body: a feed name refreshes that feed
// alone, absent refreshes every ENABLED feed of the scope.
type priceFeedsSyncReq struct {
	Name string `json:"name,omitempty"`
}

// priceFeedsSyncResponse is the sync answer: one outcome per refreshed
// feed, per-id changes included.
type priceFeedsSyncResponse struct {
	Results []pricefeed.SyncOutcome `json:"results"`
}

func (s *Server) handleGetOrgPriceFeeds(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	orgID := r.PathValue("id")
	if !s.canViewOrg(r.Context(), id, orgID) {
		s.httpErrorFor(w, r, http.StatusForbidden, "not a member of this org")
		return
	}
	s.writePriceFeedsView(w, r, "org", pricefeed.OrgConfigDocID(orgID))
}

func (s *Server) handlePutOrgPriceFeeds(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	orgID := r.PathValue("id")
	if !s.canManageOrg(r.Context(), id, orgID) {
		s.httpErrorFor(w, r, http.StatusForbidden, "org admin or owner required")
		return
	}
	docID := pricefeed.OrgConfigDocID(orgID)
	s.putPriceFeeds(w, r, "org", docID, func(meta map[string]any) {
		s.auditOrg(r, orgID, "org.price_feeds.updated", "price_feeds", docID, meta)
	})
}

func (s *Server) handleSyncOrgPriceFeeds(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	orgID := r.PathValue("id")
	if !s.canManageOrg(r.Context(), id, orgID) {
		s.httpErrorFor(w, r, http.StatusForbidden, "org admin or owner required")
		return
	}
	s.syncPriceFeeds(w, r, pricefeed.OrgConfigDocID(orgID))
}

func (s *Server) handleGetTeamPriceFeeds(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	teamID := r.PathValue("id")
	if !s.canViewTeam(r.Context(), id, teamID) {
		s.httpErrorFor(w, r, http.StatusForbidden, "not a member of this team")
		return
	}
	s.writePriceFeedsView(w, r, "team", pricefeed.TeamConfigDocID(teamID))
}

func (s *Server) handlePutTeamPriceFeeds(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	teamID := r.PathValue("id")
	if !s.canManageTeam(r.Context(), id, teamID) {
		s.httpErrorFor(w, r, http.StatusForbidden, "team admin (or org admin) required")
		return
	}
	docID := pricefeed.TeamConfigDocID(teamID)
	s.putPriceFeeds(w, r, "team", docID, func(meta map[string]any) {
		s.auditTenant(r, teamID, "team.price_feeds.updated", "price_feeds", docID, meta)
	})
}

func (s *Server) handleSyncTeamPriceFeeds(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	teamID := r.PathValue("id")
	if !s.canManageTeam(r.Context(), id, teamID) {
		s.httpErrorFor(w, r, http.StatusForbidden, "team admin (or org admin) required")
		return
	}
	s.syncPriceFeeds(w, r, pricefeed.TeamConfigDocID(teamID))
}

// The platform level: the deployment's own feed list, folded below every
// org and team. Super-admin on every verb — the route wrap
// (requireSuperAdmin) is the gate — and the write is audited in the
// platform log.

func (s *Server) handleGetPlatformPriceFeeds(w http.ResponseWriter, r *http.Request) {
	s.writePriceFeedsView(w, r, "platform", pricefeed.PlatformConfigDocID)
}

func (s *Server) handlePutPlatformPriceFeeds(w http.ResponseWriter, r *http.Request) {
	s.putPriceFeeds(w, r, "platform", pricefeed.PlatformConfigDocID, func(meta map[string]any) {
		s.auditPlatform(r, "", "platform.price_feeds.updated", "price_feeds", pricefeed.PlatformConfigDocID, meta)
	})
}

func (s *Server) handleSyncPlatformPriceFeeds(w http.ResponseWriter, r *http.Request) {
	s.syncPriceFeeds(w, r, pricefeed.PlatformConfigDocID)
}

// writePriceFeedsView answers the GET view. A deployment without the
// feed stores (local mode) answers the empty view with the registered
// source vocabulary — the level is genuinely unset there and the CLI
// stays usable.
func (s *Server) writePriceFeedsView(w http.ResponseWriter, r *http.Request, scope, docID string) {
	view := priceFeedsView{Scope: scope, Origin: "default", Sources: pricefeed.SourceTypes()}
	if s.priceFeedConfigs != nil {
		rec, err := s.priceFeedConfigs.Get(r.Context(), docID)
		if err != nil {
			s.httpErrorFor(w, r, http.StatusInternalServerError, "%v", err)
			return
		}
		if rec != nil {
			view.Origin = "db"
			stamp := rec.UpdatedAt
			view.UpdatedAt = &stamp
			view.UpdatedBy = rec.UpdatedBy
			for _, feed := range rec.Feeds {
				view.Feeds = append(view.Feeds, s.priceFeedViewOf(r.Context(), docID, rec, feed))
			}
		}
	}
	s.writeJSONFor(w, r, view)
}

// priceFeedViewOf folds one feed's config with its derived state. The
// view is MEMBER-readable, the source params carry credentials (a
// litellm token): token-shaped params render redacted, named in
// RedactedParams, and the stored error truncates. The write path replaces
// the whole list with what it receives, so a client that writes a read
// list back restates every param RedactedParams names — `iterion remote
// price-feeds declare` refuses to write a list holding one.
//
// A static feed (a declaration) is judged by its config alone, the way
// the fold reads it: declared, stamped with the config's write, whatever
// state document an earlier fetched feed of that name left; a stored
// declaration the write rules refuse reads failing, the refusal named —
// the fold steps it down. A fetched feed reads only a state written for
// its own source (StateRecord.For). A repointed feed reads never until
// its first refresh.
func (s *Server) priceFeedViewOf(ctx context.Context, docID string, rec *pricefeed.ConfigRecord, feed pricefeed.FeedConfig) priceFeedView {
	v := priceFeedView{Feed: feed, Status: pricefeed.StateNever, FreshFor: feed.FreshFor()}
	v.Feed.Params, v.RedactedParams = redactFeedParams(feed.Params)
	if src, ok := pricefeed.SourceFor(feed.Type); ok {
		if static, ok := src.(pricefeed.StaticSource); ok {
			v.FreshFor = 0
			entries, err := static.Entries(feed.Params)
			if err != nil {
				v.Status = pricefeed.StateFailing
				v.LastError = truncateFeedError(err.Error())
				return v
			}
			v.Status = pricefeed.StateDeclared
			v.Entries = len(entries)
			stamp := rec.UpdatedAt
			v.DeclaredAt = &stamp
			return v
		}
	}
	if s.priceFeedStates == nil {
		return v
	}
	state, err := s.priceFeedStates.Get(ctx, pricefeed.StateDocID(docID, feed.Name))
	if err != nil {
		return v
	}
	if state = state.For(feed); state == nil {
		return v
	}
	v.Status = priceFeedDerivedStatus(state, time.Now())
	v.Entries = len(state.Entries)
	v.FreshFor = state.FreshFor
	if !state.RefreshedAt.IsZero() {
		v.RefreshedAt = &state.RefreshedAt
	}
	v.LastError = truncateFeedError(state.LastError)
	return v
}

// redactFeedParams replaces token-shaped values with a marker and
// sanitises URL-shaped ones, and names, sorted, the params whose rendering
// differs from the stored value. Keyed on the key's and value's SHAPE, not
// a list: token, api-token, bearer-key all read — and a URL carries its
// own credentials (userinfo, a ?token= query) whatever its param name
// (the gate's finding: `https://tariffs.example/feed?token=SECRET`
// reached org members verbatim).
func redactFeedParams(params map[string]string) (map[string]string, []string) {
	if params == nil {
		return nil, nil
	}
	out := make(map[string]string, len(params))
	var redacted []string
	for k, v := range params {
		lower := strings.ToLower(k)
		if strings.Contains(lower, "token") || strings.Contains(lower, "key") || strings.Contains(lower, "secret") {
			out[k] = pricefeed.RedactedParamValue
		} else {
			out[k] = sanitizeFeedURL(v)
		}
		if out[k] != v {
			redacted = append(redacted, k)
		}
	}
	sort.Strings(redacted)
	return out, redacted
}

// sanitizeFeedURL strips a URL-shaped value's userinfo and query — the
// two credential channels a URL carries. Non-URL values pass through.
func sanitizeFeedURL(v string) string {
	u, err := url.Parse(v)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return v
	}
	if u.User == nil && u.RawQuery == "" && u.Fragment == "" {
		return v
	}
	credentialed := *u
	credentialed.User = nil
	credentialed.RawQuery = ""
	credentialed.ForceQuery = false
	credentialed.Fragment = ""
	credentialed.RawFragment = ""
	return credentialed.String()
}

// truncateFeedError bounds the stored error a view renders: refresh
// errors embed fetched URLs, and a member's screen is not the place for
// internal topology.
func truncateFeedError(err string) string {
	if len(err) <= 160 {
		return err
	}
	return textclip.Clip(err, 157, "…")
}

// execFeedsAllowedForCaller reports whether the PUT body's feed list is
// free of exec-type feeds, or the caller is a super-admin (who may write
// them).
func execFeedsAllowedForCaller(platform bool, feeds json.RawMessage) bool {
	if platform {
		return true
	}
	var list []pricefeed.FeedConfig
	if err := json.Unmarshal(feeds, &list); err != nil {
		return true // the shape error surfaces at the decode below
	}
	for _, feed := range list {
		if feed.Type == pricefeed.TypeExec {
			return false
		}
	}
	return true
}

func priceFeedAction(r *http.Request, docID, operation string, exec bool) mfa.Action {
	a := mfa.Action{Operation: operation, Target: docID, Use: mfa.Check}
	id := r.PathValue("id")
	switch docID {
	case pricefeed.OrgConfigDocID(id):
		a.Scope, a.Grant = mfa.ScopeForOrg(id), mfa.ManageOrg
	case pricefeed.TeamConfigDocID(id):
		a.Scope, a.Grant = mfa.ScopeForTeam("", id), mfa.Manage
	default:
		a.Scope = mfa.PlatformScope()
	}
	if exec || a.Scope == mfa.PlatformScope() {
		a.Use, a.Category, a.Grant = mfa.StepUp, mfa.Platform, mfa.RequirePlatform
	}
	return a
}

// putPriceFeeds validates and stores (or clears) one scope's feed list —
// the document docID — then records the write through audit, the
// scope's own log.
func (s *Server) putPriceFeeds(w http.ResponseWriter, r *http.Request, scope, docID string, audit func(meta map[string]any)) {
	if !s.requireSafeOrigin(w, r) {
		return
	}
	if s.priceFeedConfigs == nil {
		s.httpErrorFor(w, r, http.StatusInternalServerError, "price-feed store unavailable on this deployment")
		return
	}
	var req priceFeedsPutReq
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		s.httpErrorFor(w, r, http.StatusBadRequest, "invalid body: %v", err)
		return
	}
	if req.Feeds == nil {
		s.httpErrorFor(w, r, http.StatusBadRequest, "feeds is required (a list to replace, null to clear the record)")
		return
	}
	cleared := string(bytes.TrimSpace(req.Feeds)) == "null"
	auditMeta := map[string]any{"cleared": cleared}
	rec := &pricefeed.ConfigRecord{UpdatedBy: s.requestUserID(r)}
	exec := !execFeedsAllowedForCaller(false, req.Feeds)
	if exec && !s.cfg.DisableAuth {
		actor, _ := auth.FromContext(r.Context())
		if !actor.IsSuperAdmin {
			s.httpErrorFor(w, r, http.StatusForbidden, "exec price feeds are the platform operator's — super-admin only, and the deployment must export %s=1", priceFeedExecEnv)
			return
		}
		if !s.platformAuthority(w, r) {
			return
		}
	}
	if !cleared {
		if err := json.Unmarshal(req.Feeds, &rec.Feeds); err != nil {
			s.httpErrorFor(w, r, http.StatusBadRequest, "feeds must be a list (or null to clear): %v", err)
			return
		}
		if err := pricefeed.ValidateConfig(rec); err != nil {
			s.httpErrorFor(w, r, http.StatusBadRequest, "%v", err)
			return
		}
		auditMeta["feeds"] = len(rec.Feeds)
	}
	// Params may contain credentials. Bind only the public declaration,
	// never the source command, URL or the raw PUT body.
	inputs := []string{docID, rosterInput(req.ExpectedUpdatedAt), rosterInput(cleared)}
	for _, feed := range rec.Feeds {
		feed.Params = nil
		inputs = append(inputs, rosterInput(feed))
	}
	a := priceFeedAction(r, docID, "price-feeds.put", exec)
	start, ok := s.prepareDoor(w, r, a, inputs)
	if !ok {
		return
	}
	old, err := s.priceFeedConfigs.Get(r.Context(), docID)
	if err != nil {
		s.httpErrorFor(w, r, http.StatusInternalServerError, "price feeds unavailable")
		return
	}
	var revision time.Time
	if old != nil {
		revision = old.UpdatedAt
	}
	if req.ExpectedUpdatedAt != nil && !req.ExpectedUpdatedAt.Equal(revision) {
		s.httpErrorFor(w, r, http.StatusConflict, "price feeds changed concurrently — re-read and retry")
		return
	}
	err, answered := s.commitDoor(w, r, start, inputs, func(tx context.Context) error {
		var wrote bool
		var err error
		if cleared {
			wrote, err = s.priceFeedConfigs.DeleteIfUnchanged(tx, docID, revision)
		} else {
			wrote, err = s.priceFeedConfigs.PutIfUnchanged(tx, docID, rec, revision)
		}
		if err != nil {
			return err
		}
		if !wrote {
			return errPlatformCAS
		}
		return nil
	})
	if answered {
		return
	}
	if errors.Is(err, errPlatformCAS) {
		s.httpErrorFor(w, r, http.StatusConflict, "price feeds changed concurrently — re-read and retry")
		return
	}
	if err != nil {
		s.httpErrorFor(w, r, http.StatusInternalServerError, "price feed write failed")
		return
	}
	audit(auditMeta)
	s.writePriceFeedsView(w, r, scope, docID)
}

// syncPriceFeeds is the manual trigger (ADR-163 §5): one feed by name,
// or every enabled feed of the scope. The answer reports what changed —
// per id old → new, the feed's source and freshness — so an operator
// sees what a forced sync actually moved.
func (s *Server) syncPriceFeeds(w http.ResponseWriter, r *http.Request, docID string) {
	if !s.requireSafeOrigin(w, r) {
		return
	}
	if s.priceFeedConfigs == nil || s.priceFeedStates == nil {
		s.httpErrorFor(w, r, http.StatusInternalServerError, "price-feed store unavailable on this deployment")
		return
	}
	var req priceFeedsSyncReq
	if r.Body != nil {
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
			s.httpErrorFor(w, r, http.StatusBadRequest, "invalid body: %v", err)
			return
		}
	}
	rec, err := s.priceFeedConfigs.Get(r.Context(), docID)
	if err != nil {
		s.httpErrorFor(w, r, http.StatusInternalServerError, "%v", err)
		return
	}
	if rec == nil || len(rec.Feeds) == 0 {
		s.httpErrorFor(w, r, http.StatusNotFound, "no price feed is configured at this level")
		return
	}
	// Fetch outside the transaction, then commit all of the observed
	// states through the platform write together. The elected reconciler
	// still writes directly. A retry in the transaction makes no network call.
	actor, _ := auth.FromContext(r.Context())
	protected := s.authSvc.RecordsEnabled()
	var pending []feedObservation
	save := s.saveFeedObservation
	if protected {
		save = func(_ context.Context, _ string, o feedObservation) error {
			pending = append(pending, o)
			return nil
		}
	}
	var selected []pricefeed.FeedConfig
	exec := false
	for _, feed := range rec.Feeds {
		if req.Name != "" && feed.Name != req.Name || req.Name == "" && !feed.Enabled {
			continue
		}
		selected = append(selected, feed)
		exec = exec || feed.Type == pricefeed.TypeExec && priceFeedExecAllowed()
	}
	if req.Name != "" && len(selected) == 0 {
		s.httpErrorFor(w, r, http.StatusNotFound, "no feed named %q at this level", req.Name)
		return
	}
	// A tenant request cannot use the platform's irreversible dispatch
	// exception. Its existing tenant authority remains sufficient.
	if protected && exec && docID != pricefeed.PlatformConfigDocID {
		local := actor
		local.IsSuperAdmin = false
		scopeID := r.PathValue("id")
		org := docID == pricefeed.OrgConfigDocID(scopeID) && s.canManageOrg(r.Context(), local, scopeID)
		team := docID == pricefeed.TeamConfigDocID(scopeID) && s.canManageTeam(r.Context(), local, scopeID)
		if !org && !team {
			s.httpErrorFor(w, r, http.StatusForbidden, "tenant management required for a tenant exec sync")
			return
		}
	}
	check := func(tx context.Context) error {
		current, err := s.priceFeedConfigs.Get(tx, docID)
		if err != nil {
			return err
		}
		if !reflect.DeepEqual(current, rec) {
			return errPlatformCAS
		}
		return nil
	}
	platformExec := protected && exec && docID == pricefeed.PlatformConfigDocID
	// After an irreversible send, a concurrent config or state change
	// supersedes the observation, not the command. Finish the receipt
	// so a normal race cannot leave the platform dispatch fence held.
	var superseded bool
	book := func(tx context.Context) error {
		superseded = false
		if err := check(tx); err != nil {
			if platformExec && errors.Is(err, errPlatformCAS) {
				superseded = true
				return nil
			}
			return err
		}
		for _, o := range pending {
			ok, err := s.priceFeedStates.PutIfUnchanged(tx, o.id, &o.state, o.prev)
			if err != nil {
				return err
			}
			if !ok {
				if !platformExec {
					return errPlatformCAS
				}
				superseded = true
			}
		}
		return nil
	}
	var outcomes []pricefeed.SyncOutcome
	if platformExec {
		op := auth.PriceFeedDispatch(req.Name, rec.UpdatedAt)
		work := auth.DispatchWork{Check: check, Book: book, Send: func(ctx context.Context) auth.DispatchPhase {
			attempted := false
			for _, feed := range selected {
				if feed.Type == pricefeed.TypeExec {
					if !priceFeedExecAllowed() || check(ctx) != nil || s.authSvc.CheckPlatformDispatch(ctx, actor) != nil {
						if attempted {
							return auth.DispatchUncertain
						}
						return auth.DispatchCancelled
					}
					attempted = true
				}
				outcome, err := s.prepareFeed(ctx, docID, feed, save)
				if err != nil || feed.Type == pricefeed.TypeExec && outcome.Error != "" {
					return auth.DispatchUncertain
				}
				outcomes = append(outcomes, outcome)
			}
			return auth.DispatchComplete
		}}
		if !s.dispatchPlatform(w, r, op, work) {
			return
		}
		if superseded {
			s.httpErrorFor(w, r, http.StatusConflict, "command completed but price feeds changed during sync, check current state")
			return
		}
	} else {
		action := priceFeedAction(r, docID, "price-feeds.sync", false)
		inputs := []string{docID, req.Name, rosterInput(rec.UpdatedAt)}
		start, ok := s.prepareDoor(w, r, action, inputs)
		if !ok {
			return
		}
		if exec && start.Action.Authority == "platform" {
			s.authError(w, r, auth.ErrNotDerivable)
			return
		}
		for _, feed := range selected {
			outcome, e := s.prepareFeed(r.Context(), docID, feed, save)
			if errors.Is(e, errPlatformCAS) {
				s.httpErrorFor(w, r, http.StatusConflict, "feed %s changed during sync", feed.Name)
				return
			}
			if e != nil {
				s.httpErrorFor(w, r, http.StatusInternalServerError, "feed %s: %v", feed.Name, e)
				return
			}
			outcomes = append(outcomes, outcome)
		}
		if protected {
			if err, answered := s.commitDoor(w, r, start, inputs, book); answered {
				return
			} else if errors.Is(err, errPlatformCAS) {
				s.httpErrorFor(w, r, http.StatusConflict, "price feeds changed during sync")
				return
			} else if err != nil {
				s.httpErrorFor(w, r, http.StatusInternalServerError, "price feed sync not confirmed")
				return
			}
		}
	}
	s.writeJSONFor(w, r, priceFeedsSyncResponse{Results: outcomes})
}
