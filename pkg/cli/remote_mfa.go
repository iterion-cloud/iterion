package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strings"

	"github.com/iterion-cloud/iterion/internal/mfaclient"
)

var (
	ErrMFARequired       = errors.New("mfa_required: sign in from an interactive terminal to complete verification")
	ErrRestricted        = errors.New("restricted session: use iterion remote mfa enroll to finish setting up your account")
	ErrPATRefused        = errors.New("mfa_pat_refused: a personal access token cannot answer a challenge")
	ErrStepUp            = errors.New("step_up_required: sign in again interactively with the required factor")
	ErrNotDurable        = errors.New("credential_not_durable: the outcome is unknown")
	ErrRemovalNotDurable = errors.New("durable: false — access removed on the primary only; contact the operator for replay")
	ErrDispatchReceipt   = errors.New("dispatch receipt only. Check the original operation before continuing")
	ErrActMismatch       = errors.New("idempotency_key_mismatch: this id belongs to a different operation")
)

// MFAFactor contains public choice data only.
type MFAFactor = mfaclient.Factor
type MFAResponder func([]MFAFactor) (choice int, code string, err error)

// SetMFAResponder installs the interactive prompt for this client's password
// sign-ins. With no responder commands refuse a challenge without minting.
func (c *RemoteClient) SetMFAResponder(respond MFAResponder) { c.respond = respond }

// SetMFALinkOpener opens a linked-identity confirmation in the system browser.
// As with SetMFAResponder, noninteractive clients leave it unset.
func (c *RemoteClient) SetMFALinkOpener(open func(string) error) { c.openLink = open }

// SetMFAWarnings directs delivery warnings to the interactive terminal.
func (c *RemoteClient) SetMFAWarnings(p *Printer) { c.mfaWarnings = p }

func (c *RemoteClient) warnDelivery(warning string) {
	// Print only local text. The response carries private material.
	if c.mfaWarnings != nil && warning != "" {
		c.mfaWarnings.Line("Warning. This delivery used classical TLS key exchange. Reissue the MFA material over a post-quantum hybrid connection.")
	}
}

// SetReauthentication enables an explicit, fresh sign-in when a retry can
// no longer present its original session. Never guess which password applies.
func (c *RemoteClient) SetReauthentication(prompt func() (string, error)) { c.reauthenticate = prompt }

type endedAct struct{ id string }

func (e *endedAct) Error() string {
	return "session ended during retry; sign in again to check the original operation (act_id=" + e.id + ")"
}

// Only a credential act that this client began under a fresh login can be
// resumed here. The authentication itself gets new ids. Its response is
// used solely to retry the exact original path and body, once.
func (c *RemoteClient) sessionAct(ctx context.Context, email, path string, body []byte, bearer string) (int, []byte, error) {
	status, data, _, err := c.sessionPost(ctx, path, body, bearer)
	var ended *endedAct
	if c.reauthenticate == nil || !errors.As(err, &ended) {
		return status, data, err
	}
	password, err := c.reauthenticate()
	if err != nil {
		return status, nil, fmt.Errorf("%w: %w", ended, err)
	}
	fresh, _, err := c.authenticate(ctx, email, password, path == "/api/me/mfa/totp/finish")
	if err != nil {
		return status, nil, fmt.Errorf("%w: %w", ended, err)
	}
	retry := &RemoteClient{cfg: RemoteConfig{BaseURL: c.cfg.BaseURL}, http: c.http, resumeAct: ended.id}
	return retry.do(ctx, http.MethodPost, path, body, fresh)
}

// These routes can return only the phase of a previous dispatch. Its
// receipt cannot stand in for the one-time launch or provider response.
var humanDispatch = regexp.MustCompile(`/api/(?:runs(?:/[^/]+/resume)?|v1/triggers/emit|v1/pipeline-board/tasks/[^/]+/launch|teams/[^/]+/(?:config-editor/shares/[^/]+/editorial|forge/(?:repos|connections/[^/]+/avatar)))$`)
var oauthExchange = regexp.MustCompile(`/api/(?:admin/llm|me|(?:orgs|teams)/[^/]+)/oauth/[^/]+/refresh$`)

type actResponse struct {
	Dispatch  string `json:"dispatch"`
	Accepted  bool   `json:"request_accepted"`
	ID        string `json:"act_id"`
	ErrorCode string `json:"error_code"`
	Durable   *bool  `json:"durable"`
}

func (c *RemoteClient) sendAct(req *http.Request, body []byte, download io.Writer) (int, []byte, error) {
	if c.resumeAct != "" && req.Method == http.MethodPost {
		req.Header.Set(mfaclient.ActHeader, c.resumeAct)
	}
	id := mfaclient.Stamp(req)
	if c.step != nil && c.step.verifying && id != "" {
		// Keep the reference even if no complete reply is delivered.
		c.step.id = id
	}
	// Idempotency-Key can enable implicit transport retries. Keep explicit
	// control of request bodies, including across redirect responses.
	if id != "" {
		req.GetBody = nil
	}
	for attempt := 0; ; attempt++ {
		if attempt > 0 {
			req = req.Clone(req.Context())
			if body != nil {
				req.Body = io.NopCloser(bytes.NewReader(body))
			}
		}
		resp, err := c.http.Do(req)
		if err != nil {
			if id != "" {
				return 0, nil, fmt.Errorf("act_id=%s: %w", id, err)
			}
			return 0, nil, err
		}
		// Only successful binary GETs bypass the JSON response limit.
		// A refused download still goes through the normal error handling.
		if download != nil && req.Method == http.MethodGet && resp.StatusCode/100 == 2 {
			if len(resp.Header.Values("Content-Range")) != 0 {
				resp.Body.Close()
				return resp.StatusCode, nil, errors.New("download: unexpected Content-Range on a full download")
			}
			if resp.StatusCode != http.StatusOK {
				resp.Body.Close()
				return resp.StatusCode, nil, fmt.Errorf("download: expected a complete response, got HTTP %d", resp.StatusCode)
			}
			n, err := io.Copy(download, resp.Body)
			resp.Body.Close()
			if err != nil {
				return resp.StatusCode, nil, fmt.Errorf("download interrupted after %d bytes: %w", n, err)
			}
			if n == 0 {
				return resp.StatusCode, nil, fmt.Errorf("download: empty response: %w", io.ErrUnexpectedEOF)
			}
			return resp.StatusCode, nil, nil
		}
		data, readErr := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
		resp.Body.Close()
		status := resp.StatusCode
		if readErr != nil {
			if id != "" {
				return status, nil, fmt.Errorf("act_id=%s: %w", id, readErr)
			}
			return status, nil, readErr
		}
		if status == http.StatusUnauthorized && attempt > 0 {
			return status, nil, &endedAct{id: id}
		}
		var a actResponse
		if json.Unmarshal(data, &a) != nil {
			return status, data, nil
		}
		if c.step != nil && id != "" {
			for _, key := range []string{mfaclient.ActHeader, "act_id"} {
				if echo := resp.Header.Get(key); echo != "" && echo != id {
					return status, nil, ErrActMismatch
				}
			}
		}
		if status == http.StatusForbidden && a.ErrorCode == "mfa_pat_refused" {
			return status, nil, fmt.Errorf("%w. This action requires an interactive session", ErrPATRefused)
		}
		if status == http.StatusForbidden && a.ErrorCode == "step_up_required" {
			if attempt > 0 {
				return status, nil, fmt.Errorf("%w (act_id=%s)", ErrNotDurable, id)
			}
			if c.step != nil && id != "" {
				c.step.id = id
				return status, data, nil
			}
			if c.cfg.Token == "" {
				return status, nil, ErrStepUp
			}
			return status, nil, fmt.Errorf("%w. A personal access token cannot answer a challenge", ErrStepUp)
		}
		if id == "" {
			return status, data, nil
		}
		if req.Method == http.MethodPost && ((humanDispatch.MatchString(req.URL.Path) && a.Dispatch != "") ||
			(oauthExchange.MatchString(req.URL.Path) && status == http.StatusAccepted && a.Accepted)) {
			if a.ID != id {
				return status, nil, ErrActMismatch
			}
			return status, nil, fmt.Errorf("%w (act_id=%s)", ErrDispatchReceipt, id)
		}
		if c.step != nil && c.step.verifying {
			// A refused or lost proof may have already consumed a code.
			// Never present it again or install a receipt as a session.
			if a.ErrorCode == "credential_not_durable" {
				return status, nil, fmt.Errorf("%w (act_id=%s)", ErrNotDurable, id)
			}
			return status, data, nil
		}
		switch {
		case status/100 == 2 && a.Durable != nil && !*a.Durable:
			return status, nil, fmt.Errorf("%w (act_id=%s)", ErrRemovalNotDurable, id)
		case status == http.StatusOK && req.Method == http.MethodPost &&
			strings.Contains(req.URL.Path, "/api/admin/users/") && strings.HasSuffix(req.URL.Path, "/sessions/revoke-all") && a.ID != id:
			// A replay confirms this specific operation only.
			return status, nil, fmt.Errorf("%w (act_id=%s)", ErrNotDurable, id)
		case status == http.StatusServiceUnavailable && (a.ErrorCode == "credential_not_durable" || a.ErrorCode == "password_hashing_busy"):
			if req.Method == http.MethodPost && (humanDispatch.MatchString(req.URL.Path) || oauthExchange.MatchString(req.URL.Path)) {
				return status, nil, fmt.Errorf("%w (act_id=%s)", ErrNotDurable, id)
			}
			// Only the server's explicit retry answers authorize the second send.
			// In particular a lost answer on an older instance is never a reason
			// to repeat an arbitrary mutation.
			if attempt == 0 {
				continue
			}
			if a.ErrorCode == "credential_not_durable" {
				return status, nil, fmt.Errorf("%w (act_id=%s)", ErrNotDurable, id)
			}
			return status, nil, fmt.Errorf("password_hashing_busy (act_id=%s)", id)
		case status == http.StatusUnprocessableEntity && a.ErrorCode == "idempotency_key_mismatch":
			return status, nil, ErrActMismatch
		case status == http.StatusForbidden && a.ErrorCode == "restricted_session":
			return status, nil, ErrRestricted
		case status == http.StatusForbidden && a.ErrorCode == "mfa_required" && strings.Contains(req.URL.Path, "/admin/"):
			return status, nil, fmt.Errorf("%w. Use an interactive platform session or the operator's offline reset", ErrStepUp)
		}
		return status, data, nil
	}
}

func (c *RemoteClient) authenticate(ctx context.Context, email, password string, allowRestricted bool) (string, int, error) {
	anon := &RemoteClient{cfg: RemoteConfig{BaseURL: c.cfg.BaseURL}, http: c.http}
	loginBody, _ := json.Marshal(map[string]string{"email": email, "password": password})
	status, body, err := anon.do(ctx, http.MethodPost, "/api/auth/login", loginBody, "")
	if err != nil {
		return "", status, err
	}
	challenge, err := mfaclient.Required(status, body)
	if err != nil {
		return "", status, err
	}
	for challenge != nil {
		if c.respond == nil {
			return "", status, ErrMFARequired
		}
		choice, code, err := c.respond(slices.Clone(challenge.Factors))
		if err != nil {
			return "", status, err
		}
		answer, err := challenge.Answer(choice, code)
		if err != nil {
			return "", status, err
		}
		endpoint := mfaclient.VerifyPath
		if answer["method"] == "link" {
			if c.openLink == nil {
				return "", status, ErrMFARequired
			}
			verifyURL := strings.TrimRight(c.cfg.BaseURL, "/") + mfaclient.VerifyPath
			ticket, linkErr := challenge.LinkTicket(ctx, c.http, verifyURL, choice, c.openLink)
			if linkErr != nil {
				return "", status, linkErr
			}
			endpoint = "/api/auth/desktop/exchange"
			answer = map[string]string{"ticket": ticket}
		}
		request, _ := json.Marshal(answer)
		status, body, err = anon.do(ctx, http.MethodPost, endpoint, request, "")
		if err != nil {
			return "", status, err
		}
		challenge, err = mfaclient.Required(status, body)
		if err != nil {
			return "", status, err
		}
		if challenge == nil && status/100 != 2 {
			if refusal, ok := policyNotMet(status, body); ok {
				return "", status, fmt.Errorf("login refused: %s", refusal)
			}
			if refusal, ok := retryLater(status, body); ok {
				return "", status, fmt.Errorf("verification refused: %s", refusal)
			}
			if refusal, ok := codedConflict(status, body); ok {
				return "", status, fmt.Errorf("verification refused: %s", refusal)
			}
			return "", status, fmt.Errorf("verification refused (HTTP %d); sign in again", status)
		}
	}
	if refusal, ok := policyNotMet(status, body); ok {
		return "", status, fmt.Errorf("login refused: %s", refusal)
	}
	if status/100 != 2 {
		return "", status, fmt.Errorf("login failed (HTTP %d): %s", status, describeErrorBody(body))
	}
	var result struct {
		AccessToken string `json:"access_token"`
		Restricted  bool   `json:"restricted"`
	}
	if json.Unmarshal(body, &result) != nil || result.AccessToken == "" {
		return "", status, errors.New("login succeeded but no access token was returned (cloud-mode instance required)")
	}
	if result.Restricted && !allowRestricted {
		return "", status, ErrRestricted
	}
	return result.AccessToken, status, nil
}

// credentialLimitCode is the error_code of an enrolment refused because the
// account holds its cap of second factors and SSO links: signing in again
// does not lift it, removing one does.
const credentialLimitCode = "credential_limit_reached"

// credentialLimit describes a 409 credential_limit_reached answer: the
// server's message and the HTTP status.
func credentialLimit(status int, body []byte) (string, bool) {
	var b errorBody
	if status != http.StatusConflict || json.Unmarshal(body, &b) != nil || b.ErrorCode != credentialLimitCode {
		return "", false
	}
	return fmt.Sprintf("%s (HTTP %d)", describeErrorBody(body), status), true
}

// credentialChangeBusyCode is the error_code of a credential change refused
// because another change of the same account is in progress.
const credentialChangeBusyCode = "credential_change_busy"

// retryLater describes an answer that signing in again does not change: a
// rate limit (429), or another credential change of the account in
// progress (409 credential_change_busy). It names the cause, what to do,
// the server's message and the HTTP status.
func retryLater(status int, body []byte) (string, bool) {
	var b errorBody
	switch {
	case status == http.StatusTooManyRequests:
		return fmt.Sprintf("too many attempts, retry later: %s (HTTP %d)", describeErrorBody(body), status), true
	case status == http.StatusConflict && json.Unmarshal(body, &b) == nil && b.ErrorCode == credentialChangeBusyCode:
		return fmt.Sprintf("another change of this account's credentials is in progress, retry once it ends: %s (HTTP %d)", describeErrorBody(body), status), true
	}
	return "", false
}

// codedConflict describes any other coded 409 refusal, such as
// mfa_last_code_cannot_continue or mfa_ambiguous_code: signing in again
// does not change it, so it carries the server's message and the HTTP
// status instead of "sign in again".
func codedConflict(status int, body []byte) (string, bool) {
	var b errorBody
	if status != http.StatusConflict || json.Unmarshal(body, &b) != nil || b.ErrorCode == "" {
		return "", false
	}
	return fmt.Sprintf("%s (HTTP %d)", describeErrorBody(body), status), true
}

// policyNotMetCode is the error_code of a sign-in the MFA policy asks a
// further proof of when no method the account holds can be offered after
// it: the same sign-in refuses again until the account or the policy
// changes.
const policyNotMetCode = "mfa_policy_not_met"

// policyNotMet describes a 403 mfa_policy_not_met sign-in refusal: what it
// means, what to do, the server's message and the HTTP status.
func policyNotMet(status int, body []byte) (string, bool) {
	var b errorBody
	if status != http.StatusForbidden || json.Unmarshal(body, &b) != nil || b.ErrorCode != policyNotMetCode {
		return "", false
	}
	return fmt.Sprintf("the MFA policy asks this sign-in for a further proof that none of the account's methods can give after it; sign in another way, such as the web sign-in with an SSO identity connected to the account, or ask an administrator: %s (HTTP %d)", describeErrorBody(body), status), true
}

// EnrollTOTP uses a fresh interactive session even when a personal access
// token is configured. The confirmation prompt is the URI's only consumer.
func (c *RemoteClient) EnrollTOTP(ctx context.Context, email, password string, confirm func(uri string) (string, error)) ([]string, error) {
	bearer, _, err := c.authenticate(ctx, email, password, true)
	if err != nil {
		return nil, err
	}
	status, body, bearer, err := c.sessionPost(ctx, "/api/me/mfa/totp/begin", []byte("{}"), bearer)
	if err != nil {
		return nil, err
	}
	var begin struct {
		Warning string `json:"transport_warning"`
		ID      string `json:"id"`
		Ticket  string `json:"ticket"`
		URI     string `json:"uri"`
	}
	if refusal, ok := credentialLimit(status, body); ok {
		return nil, fmt.Errorf("could not start enrollment: %s", refusal)
	}
	if refusal, ok := retryLater(status, body); ok {
		return nil, fmt.Errorf("could not start enrollment: %s", refusal)
	}
	if refusal, ok := codedConflict(status, body); ok {
		return nil, fmt.Errorf("could not start enrollment: %s", refusal)
	}
	if status/100 != 2 || json.Unmarshal(body, &begin) != nil || begin.ID == "" || begin.Ticket == "" || !strings.HasPrefix(begin.URI, "otpauth://totp/") {
		return nil, fmt.Errorf("could not start enrollment (HTTP %d)", status)
	}
	c.warnDelivery(begin.Warning)
	code, err := confirm(begin.URI)
	if err != nil {
		return nil, err
	}
	if code == "" {
		return nil, errors.New("enrollment cancelled")
	}
	data, _ := json.Marshal(map[string]string{"id": begin.ID, "ticket": begin.Ticket, "code": code})
	return c.issueCodes(ctx, email, "/api/me/mfa/totp/finish", data, bearer, false)
}

func (c *RemoteClient) RegenerateRecoveryCodes(ctx context.Context, email, password string) ([]string, error) {
	bearer, _, err := c.authenticate(ctx, email, password, false)
	if err != nil {
		return nil, err
	}
	return c.issueCodes(ctx, email, "/api/me/mfa/recovery", []byte("{}"), bearer, true)
}

func (c *RemoteClient) issueCodes(ctx context.Context, email, path string, data []byte, bearer string, requireCodes bool) ([]string, error) {
	status, body, err := c.sessionAct(ctx, email, path, data, bearer)
	if err != nil {
		return nil, err
	}
	if refusal, ok := credentialLimit(status, body); ok {
		return nil, fmt.Errorf("MFA change refused: %s", refusal)
	}
	if refusal, ok := retryLater(status, body); ok {
		return nil, fmt.Errorf("MFA change refused: %s", refusal)
	}
	if refusal, ok := codedConflict(status, body); ok {
		return nil, fmt.Errorf("MFA change refused: %s", refusal)
	}
	if status/100 != 2 {
		return nil, fmt.Errorf("MFA change refused (HTTP %d); sign in again", status)
	}
	var result struct {
		Done     bool     `json:"done"`
		Replayed *bool    `json:"replayed"`
		Codes    []string `json:"codes"`
		Warning  string   `json:"transport_warning"`
	}
	if json.Unmarshal(body, &result) != nil {
		return nil, errors.New("could not read MFA confirmation")
	}
	if (result.Done && (result.Replayed == nil || *result.Replayed) || requireCodes) && len(result.Codes) == 0 {
		return nil, errors.New("operation committed without new codes in this response; use iterion remote mfa recovery to generate another set")
	}
	if len(result.Codes) > 0 {
		c.warnDelivery(result.Warning)
	}
	return result.Codes, nil
}
