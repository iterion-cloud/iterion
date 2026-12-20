package main

// cloud_roundtrip.go carries NO build tag, like cloud_client.go: the
// authenticating tunnel's retry is plain net/http over the token jar, so it
// is unit-tested without the Wails/webkit toolchain. asset_proxy.go
// (//go:build desktop) installs it on a cloud connection's reverse proxy.

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/iterion-cloud/iterion/internal/mfaclient"
	iserver "github.com/iterion-cloud/iterion/pkg/server"
)

// sessionRenewalUnavailable is the body of the answer the tunnel gives a
// request whose access token expired and whose renewal the cloud could not
// serve right now: the session is still the desktop's, nothing signed it out.
const sessionRenewalUnavailable = `{"error":"session renewal unavailable"}`

// keychainLocked is the body of the answer the tunnel gives a request it
// cannot authenticate because the SYSTEM KEYCHAIN could not be read — a
// locked login keyring, a Secret Service not up. Nothing about the cloud
// failed, and the operator has the remedy, so the answer says which one: the
// error_code lets the pane render its own state and offer a retry
// (cloudKeychainRetryHeader) instead of blaming the server.
const keychainLocked = `{"error":"keychain locked: unlock your system keychain to use this connection","error_code":"keychain_locked"}`

// cloudKeychainRetryHeader on a pane request is a USER ACTION: the operator
// asked this connection to read the keychain again (the pane's retry control),
// so the jar reads it now whatever its back-off, and the header is not
// forwarded to the cloud.
const cloudKeychainRetryHeader = "X-Iterion-Keychain-Retry"

// signOutUnavailable is the body of the answer the tunnel gives a pane's
// sign-out when the keychain could not be read: nothing was sent to the
// cloud, and the sign-out is held — this connection presents the session no
// more, and the sign-out is presented once the keychain answers.
const signOutUnavailable = `{"error":"sign-out unavailable: the stored session could not be read; this connection uses it no more and the sign-out is sent once the keychain answers"}`

// cloudRoundTripper wraps the base transport for a CLOUD connection with a
// single refresh-and-retry on 401. The background refresh loop is the
// primary defense (it refreshes before expiry); this is the safety net for
// the race where a token lapses between refreshes. Only a refresh the cloud
// REFUSES ends the session — a 401/403, and a jar with nothing left to
// present, which is the same dead end: onExpired is called and the original
// 401 passes through, so the pane signs out and the shell asks for a new
// sign-in. A refresh it could not serve (a 5xx, a rate limit, no answer) is
// answered 503 instead — the pane keeps its session, and the jar its token,
// for the next attempt, which this tunnel asks the loop to make at once
// rather than at its own next tick. A renewal the KEYCHAIN kept from being
// attempted is a 503 of its own (keychainLocked): the remedy is the
// operator's. The pane's sign-out is the jar's (logout).
type cloudRoundTripper struct {
	base      http.RoundTripper
	jar       *cloudTokenJar
	onExpired func(connID string)
}

func (t *cloudRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Header.Get(cloudKeychainRetryHeader) != "" {
		t.jar.allowKeychainRead()
		req = req.Clone(req.Context())
		req.Header.Del(cloudKeychainRetryHeader)
	}
	req = req.Clone(req.Context())
	req.Header.Del("Cookie")
	req.Header.Del("Authorization")
	req.Header.Del("X-Iterion-Refresh")
	// Some webviews send neither Origin nor Fetch Metadata. Always ask
	// for the browser projection, even for an originless request.
	req.Header.Set("Sec-Fetch-Mode", "cors")
	if strings.Contains(req.URL.Path, "/api/me/mfa/") || paneReplacesRoot(req) {
		// The small proof envelope is inspected here, not by the webview.
		req.Header.Set("Accept-Encoding", "identity")
	}
	if isCloudLogout(req) {
		resp, err := t.logout(req)
		if resp != nil {
			stripPaneCookies(resp)
		}
		return resp, err
	}
	// Stamp before sending. Both retry paths clone this id and body.
	mfaclient.Stamp(req)
	// Buffer the body so the request can be replayed after a refresh.
	var body []byte
	if req.Body != nil {
		b, err := io.ReadAll(req.Body)
		req.Body.Close()
		if err != nil {
			return nil, err
		}
		body = b
		req.Body = io.NopCloser(bytes.NewReader(body))
	}
	epoch, access, _ := t.jar.paneSession()
	resp, err := t.sendPane(req, epoch, access)
	if err != nil || resp.StatusCode != http.StatusUnauthorized || proofRefused(req, resp) {
		return resp, err
	}
	replay := func() (*http.Response, error) {
		resp.Body.Close()
		current, bearer, restricted := t.jar.paneSession()
		// The identity read can reconcile a new session. Never move a
		// mutation or a workspace request across this boundary.
		profile := req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/api/auth/me")
		if !profile && (current != epoch || restricted) {
			return paneChanged(req), nil
		}
		req2 := req.Clone(req.Context())
		if body != nil {
			req2.Body = io.NopCloser(bytes.NewReader(body))
		}
		return t.sendPane(req2, current, bearer)
	}
	// 401 → refresh once, then replay the request with the new token.
	if rerr := t.jar.refreshNow(req.Context()); rerr != nil {
		if cloudRefreshRefused(rerr) {
			if t.jar.waitingForDelivery() {
				resp.Body.Close()
				return renewalUnavailable(req), nil
			}
			if tok := t.jar.AccessToken(); tok != "" {
				// The refusal named the token the renewal presented — a
				// session a rotation or a sign-in replaced while it was in
				// flight (clearIfStillHolds kept the jar). The jar holds a
				// live one: answer the request with it instead of asking the
				// shell for a sign-in (F13).
				return replay()
			}
			if t.onExpired != nil {
				t.onExpired(t.jar.connID)
			}
			return resp, nil // pass the original 401 through
		}
		// The renewal was not served, and the token the jar still holds may
		// have been rotated by it. Only the background loop schedules
		// anything, and its timer is set from the access expiry it saw last:
		// wake it, so the retries that can still be served the rotation's
		// successor follow this failure instead of that tick.
		t.jar.kickRefresh()
		resp.Body.Close()
		if errors.Is(rerr, errCloudSessionUnread) {
			// The cloud was never asked: the credential is in a keychain this
			// computer could not read, and the pane is told so — a retry of
			// its own is the remedy, not waiting for a server.
			return jsonResponse(req, http.StatusServiceUnavailable, keychainLocked), nil
		}
		return renewalUnavailable(req), nil
	}
	return replay()
}

func (j *cloudTokenJar) paneSession() (uint64, string, bool) {
	j.mu.RLock()
	defer j.mu.RUnlock()
	if j.signOutPending || j.retired {
		return j.epoch, "", true
	}
	return j.epoch, j.access, j.restricted
}

func paneChanged(req *http.Request) *http.Response {
	return jsonResponse(req, http.StatusConflict, `{"error_code":"session_changed","error":"Reload your account before continuing."}`)
}

func stripPaneCookies(resp *http.Response) {
	stripSetCookies(resp, append(
		iserver.SessionCookieSpellings(cloudAuthCookieName),
		iserver.SessionCookieSpellings(cloudRefreshCookieName)...,
	)...)
}

func (t *cloudRoundTripper) sendPane(req *http.Request, epoch uint64, access string) (*http.Response, error) {
	if access != "" {
		req.Header.Set("Authorization", "Bearer "+access)
	} else {
		req.Header.Del("Authorization")
	}
	delivery := access != "" && paneReplacesRoot(req)
	if delivery {
		if !t.jar.startDelivery(epoch) {
			if req.Body != nil {
				req.Body.Close()
			}
			return paneChanged(req), nil
		}
		defer t.jar.finishDelivery(epoch)
	}
	resp, err := t.base.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	defer stripPaneCookies(resp)
	var rotated, refresh string
	var accessCleared, refreshCleared bool
	for _, c := range resp.Cookies() {
		switch {
		case iserver.SessionCookieMatches(c.Name, cloudAuthCookieName):
			rotated = c.Value
			accessCleared = accessCleared || c.MaxAge < 0
		case iserver.SessionCookieMatches(c.Name, cloudRefreshCookieName):
			refresh = c.Value
			refreshCleared = refreshCleared || c.MaxAge < 0
		}
	}
	if strings.HasSuffix(req.URL.Path, mfaclient.StepUpPath) && resp.StatusCode/100 == 2 {
		var result struct {
			ID       string `json:"act_id"`
			Lineage  string `json:"session_lineage"`
			Done     bool   `json:"done"`
			Replayed bool   `json:"replayed"`
			Access   string `json:"access_token"`
			Refresh  string `json:"refresh_token"`
			User     struct {
				ID string `json:"id"`
			} `json:"user"`
		}
		// Native panes have no browser cookie jar for a provider handoff.
		// Only adopt a complete delivery for the actor named by this pane.
		if !delivery || resp.StatusCode != http.StatusOK || rotated == "" || refresh == "" || accessCleared || refreshCleared ||
			!readPaneEnvelope(resp, &result) || result.Done || result.Replayed || result.Access != "" || result.Refresh != "" ||
			result.User.ID == "" || req.Header.Get("X-Iterion-Expected-Lineage") == "" ||
			result.User.ID != req.Header.Get("X-Iterion-Expected-Actor") ||
			result.Lineage == "" || result.Lineage == req.Header.Get("X-Iterion-Expected-Lineage") ||
			result.ID != req.Header.Get(mfaclient.ActHeader) ||
			(resp.Header.Get(mfaclient.ActHeader) != "" && result.ID != resp.Header.Get(mfaclient.ActHeader)) ||
			(resp.Header.Get("act_id") != "" && result.ID != resp.Header.Get("act_id")) {
			resp.Body.Close()
			return paneChanged(req), nil
		}
	}
	var proofUntil time.Time
	ended := accessCleared && refreshCleared
	if delivery && (resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusServiceUnavailable) {
		var answer struct {
			Code      string `json:"error_code"`
			Challenge struct {
				ExpiresAt time.Time `json:"expires_at"`
			} `json:"challenge"`
		}
		if readPaneEnvelope(resp, &answer) {
			switch {
			case answer.Code == "mfa_required" && strings.HasSuffix(req.URL.Path, "/api/me/password"):
				ended, proofUntil = true, answer.Challenge.ExpiresAt
			case answer.Code == "signout_cleanup_failed" && strings.HasSuffix(req.URL.Path, "/api/me/sessions/revoke-all"):
				ended = true
			}
		}
	}
	j := t.jar
	j.mu.Lock()
	rotation := resp.StatusCode/100 == 2 && (rotated != "" || refresh != "")
	// A committed password change can deliver just a challenge, and
	// revocation just a receipt. They belong to this root even after
	// a refused background renewal or a change of active team.
	currentDelivery := delivery && epoch >= j.rootSince && (!rotation || (rotated != "" && refresh != ""))
	if j.awaitingDelivery && !delivery && epoch == j.epoch {
		// An unrelated read cannot declare an identity change while
		// the pane is still awaiting the committed replacement.
		j.mu.Unlock()
		resp.Body.Close()
		return renewalUnavailable(req), nil
	}
	if j.retired || (rotation && j.signOutPending) || (!currentDelivery && (epoch != j.epoch || j.awaitingDelivery)) {
		j.mu.Unlock()
		resp.Body.Close()
		return paneChanged(req), nil
	}
	if currentDelivery && ended && !rotation {
		if err := j.clearLocked(false, proofUntil); err != nil {
			log.Print("desktop: failed to remove a cleared cloud session from the keychain")
		}
		return resp, nil
	}
	if !rotation {
		j.mu.Unlock()
		return resp, nil
	}
	if err := j.rotateLocked(rotated, refresh); err != nil {
		log.Print("desktop: failed to persist a cloud session rotation")
	}
	return resp, nil
}

func paneReplacesRoot(r *http.Request) bool {
	path := r.URL.Path
	switch r.Method {
	case http.MethodPost:
		return strings.HasSuffix(path, mfaclient.StepUpPath) || strings.HasSuffix(path, "/api/me/mfa/totp/finish") || strings.HasSuffix(path, "/api/me/password") || strings.HasSuffix(path, "/api/me/sessions/revoke-all")
	case http.MethodDelete:
		return strings.Contains(path, "/api/me/mfa/factors/")
	}
	return false
}

// A rejected proof must reach its form once. Only inspect the small
// error envelope on protected factor routes and restore the stream.
func proofRefused(req *http.Request, resp *http.Response) bool {
	if strings.HasSuffix(req.URL.Path, mfaclient.StepUpPath) || strings.HasSuffix(req.URL.Path, mfaclient.VerifyPath) {
		return true
	}
	if !strings.Contains(req.URL.Path, "/api/me/mfa/") {
		return false
	}
	var failure struct {
		Code string `json:"error_code"`
	}
	return !readPaneEnvelope(resp, &failure) || failure.Code == "mfa_invalid"
}

func readPaneEnvelope(resp *http.Response, target any) bool {
	body := resp.Body
	buf, err := io.ReadAll(io.LimitReader(body, 16<<10))
	resp.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(buf), body), body}
	// Preserve the exact compressed stream if a proxy returned gzip
	// despite identity. Bound both the input and the decoded envelope.
	if resp.Header.Get("Content-Encoding") == "gzip" {
		z, zerr := gzip.NewReader(bytes.NewReader(buf))
		if err != nil || zerr != nil {
			return false
		}
		buf, err = io.ReadAll(io.LimitReader(z, 16<<10))
		z.Close()
	}
	return err == nil && json.Unmarshal(buf, target) == nil
}

// isCloudLogout reports whether req is a pane's sign-out (POST
// /api/auth/logout, under whatever base path the cloud URL carries).
func isCloudLogout(req *http.Request) bool {
	return req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/api/auth/logout")
}

// logout forwards a pane's sign-out with the jar's refresh token: the tunnel
// strips the webview's cookies and the pane holds no token of its own, so
// without it the cloud would revoke nothing while the jar kept signing the
// pane's requests. The jar is cleared — memory and keychain — only once the
// cloud answered 2xx for the session it holds.
//
// The mark is written to the entry BEFORE the wire (the machine's SIGN-OUT
// REQUESTED): a crash between the POST leaving and the answer marking would
// otherwise adopt the session as signed-in — the entry says the sign-out is
// owed, and a restart presents it instead of renewing it. On the answer: a
// 2xx clears the jar (the mark goes with it); other-session lifts the mark —
// the answer says the named ask was not this jar's session, and a mark kept
// would end the KEPT session at the next presentation; anything else keeps
// the mark (the loop presents until the cloud confirms it).
//
// A 2xx carrying iserver.LogoutOutcomeHeader: other-session signed NOTHING
// out: the pane named a lineage (?lineage=) the jar's token does not belong
// to, and the cloud kept both that session and its cookies. So the jar keeps
// its token, lifts the mark the wire was preceded by, and hands the answer to
// the pane unchanged — the pane is what holds the fact that decides. A mark
// its studio replays names a session the desktop signed out of and replaced,
// and ending the jar's session over it would end the one the operator just
// opened; a sign-out the user asks for NOW is re-presented naming no lineage,
// and that presentation ends the jar's session here.
//
// Any other answer, or none, ended nothing on the cloud, and the desktop owns
// that session: the mark stands (written before the wire), so the token stops
// being presented and renewed and the background loop presents the sign-out
// until the cloud confirms it. Without that mark the pane's banner ("you may
// not be signed out yet") was the only trace, and the next pane load — a
// reload, a restart — was served the session the operator ended.
func (t *cloudRoundTripper) logout(req *http.Request) (*http.Response, error) {
	scope := logoutScope{lineage: req.URL.Query().Get("lineage"), act: req.Header.Get(mfaclient.ActHeader)}
	if err := t.jar.readIfUnread(); err != nil {
		log.Printf("desktop: sign-out of %s not sent: %v (held: the connection presents the session no more)", t.jar.connID, err)
		_, _, _, holdErr := t.jar.beginSignOut(scope, false)
		if holdErr != nil {
			t.logHoldFailure(holdErr)
		}
		if req.Body != nil {
			req.Body.Close()
		}
		return jsonResponse(req, http.StatusServiceUnavailable, signOutUnavailable), nil
	}
	epoch, refresh, wasPending, holdErr := t.jar.beginSignOut(scope, true)
	defer t.jar.paneLogoutSettled(epoch)
	if holdErr != nil {
		t.logHoldFailure(holdErr)
	}
	if refresh != "" {
		// The mark is written BEFORE the wire: once the POST leaves, the
		// answer alone decides the session's end, and a crash in between must
		// not adopt the session — the entry already says its sign-out is owed.
		req = req.Clone(req.Context())
		req.Header.Set("X-Iterion-Refresh", refresh)
	}
	resp, err := t.base.RoundTrip(req)
	if err != nil {
		// The pre-wire hold already stands. Never re-mark a new owner.
		return nil, err
	}
	if resp.StatusCode/100 == 2 {
		if resp.Header.Get(iserver.LogoutOutcomeHeader) == iserver.LogoutOtherSession {
			log.Printf("desktop: the sign-out a pane of %s sent revoked nothing — it named another session than this connection's; the session is kept", t.jar.connID)
			// The answer says the NAMED ask was not this jar's session. The
			// mark THIS ask wrote before the wire is lifted — memory and
			// entry — so no presentation ends the KEPT session (I3). A mark
			// that PREDATED the ask is the jar's own owed sign-out: this
			// answer says nothing about it, and it stands.
			if !wasPending {
				if uerr := t.jar.clearSignOutPending(epoch); uerr != nil {
					log.Printf("desktop: the kept session of %s is still marked sign-out-pending in its keychain entry (%v) — the next renewal rewrites the entry without the mark; a restart before that presents the kept session's sign-out", t.jar.connID, uerr)
					t.jar.kickRefresh()
				}
			}
			return resp, nil
		}
		if cerr := t.jar.clearAt(epoch); cerr != nil {
			log.Printf("desktop: signed %s out, but deleting its keychain entry failed: %v", t.jar.connID, cerr)
		}
		return resp, nil
	}
	return resp, nil
}

func (t *cloudRoundTripper) logHoldFailure(err error) {
	log.Printf("desktop: sign-out of %s is held in memory until its keychain entry can be written: %v", t.jar.connID, err)
}

// renewalUnavailable is the 503 the tunnel answers req with when the
// session's renewal could not be served.
func renewalUnavailable(req *http.Request) *http.Response {
	return jsonResponse(req, http.StatusServiceUnavailable, sessionRenewalUnavailable)
}

// jsonResponse is an answer the tunnel gives req itself, without the cloud.
func jsonResponse(req *http.Request, status int, body string) *http.Response {
	return &http.Response{
		Status:        strconv.Itoa(status) + " " + http.StatusText(status),
		StatusCode:    status,
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
		Header:        http.Header{"Content-Type": {"application/json"}, "Content-Length": {strconv.Itoa(len(body))}},
		Body:          io.NopCloser(bytes.NewReader([]byte(body))),
		ContentLength: int64(len(body)),
		Request:       req,
	}
}
