package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"

	"github.com/iterion-cloud/iterion/internal/mfaclient"
)

var (
	ErrMFARequired       = errors.New("mfa_required: sign in from an interactive terminal to complete verification")
	ErrRestricted        = errors.New("restricted session: use iterion remote mfa enroll to finish setting up your account")
	ErrStepUp            = errors.New("step_up_required: sign in again interactively with the required factor")
	ErrNotDurable        = errors.New("credential_not_durable: the outcome is unknown")
	ErrRemovalNotDurable = errors.New("durable: false — access removed on the primary only; contact the operator for replay")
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
	status, data, err := c.do(ctx, http.MethodPost, path, body, bearer)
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

type actResponse struct {
	ID        string `json:"act_id"`
	ErrorCode string `json:"error_code"`
	Durable   *bool  `json:"durable"`
}

func (c *RemoteClient) sendAct(req *http.Request, body []byte) (int, []byte, error) {
	if c.resumeAct != "" && req.Method == http.MethodPost {
		req.Header.Set(mfaclient.ActHeader, c.resumeAct)
	}
	id := mfaclient.Stamp(req)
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
		if id == "" || json.Unmarshal(data, &a) != nil {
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
		case status == http.StatusForbidden && (a.ErrorCode == "step_up_required" || a.ErrorCode == "mfa_required" && strings.Contains(req.URL.Path, "/admin/")):
			if strings.Contains(req.URL.Path, "/admin/") {
				return status, nil, errors.New("step_up_required: a personal access token cannot perform this action; use an interactive platform session or the operator's offline reset")
			}
			return status, nil, ErrStepUp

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
			return "", status, fmt.Errorf("verification refused (HTTP %d); sign in again", status)
		}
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

// EnrollTOTP uses a fresh interactive session even when a personal access
// token is configured. The confirmation prompt is the URI's only consumer.
func (c *RemoteClient) EnrollTOTP(ctx context.Context, email, password string, confirm func(uri string) (string, error)) ([]string, error) {
	bearer, _, err := c.authenticate(ctx, email, password, true)
	if err != nil {
		return nil, err
	}
	status, body, err := c.do(ctx, http.MethodPost, "/api/me/mfa/totp/begin", []byte("{}"), bearer)
	if err != nil {
		return nil, err
	}
	var begin struct {
		Warning string `json:"transport_warning"`
		ID      string `json:"id"`
		Ticket  string `json:"ticket"`
		URI     string `json:"uri"`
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
