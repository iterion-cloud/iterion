package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/iterion-cloud/iterion/internal/mfaclient"
)

// SetStepUpConfirmation enables interactive resumption after a verified
// challenge. Ordinary API requests and stored PATs never use this path.
func (c *RemoteClient) SetStepUpConfirmation(confirm func() error) { c.confirmStep = confirm }

type sessionStep struct {
	id        string
	verifying bool
}

// sessionPost owns a short-lived access credential from a fresh sign-in.
// Persist only the command's normal result, e.g. the PAT minted by login.
// Enrolment needs the successor bearer for its separate finish request.
func (c *RemoteClient) sessionPost(ctx context.Context, path string, body []byte, bearer string) (int, []byte, string, error) {
	step := &sessionStep{}
	private := &RemoteClient{cfg: RemoteConfig{BaseURL: c.cfg.BaseURL}, http: c.http, step: step}
	status, data, err := private.do(ctx, http.MethodPost, path, body, bearer)
	if err != nil || status != http.StatusForbidden || step.id == "" {
		return status, data, bearer, err
	}
	if c.respond == nil || c.confirmStep == nil || bearer == "" {
		return status, nil, "", ErrStepUp
	}
	next, err := c.verifyStep(ctx, bearer, step.id, data)
	if err != nil {
		return status, nil, "", err
	}
	if path == "/api/me/mfa/totp/finish" {
		return status, nil, "", errors.New("verification completed. Start enrollment again with a new setup key")
	}
	if err := c.confirmStep(); err != nil {
		return status, nil, "", fmt.Errorf("%w: %w", ErrStepUp, err)
	}
	// The initial 403 is an explicit refusal. It did not commit the write.
	// Ask once under the verified successor, with the original id and body.
	private.step = nil
	private.resumeAct = step.id
	status, data, err = private.do(ctx, http.MethodPost, path, body, next)
	return status, data, next, err
}

func (c *RemoteClient) verifyStep(ctx context.Context, bearer, id string, data []byte) (string, error) {
	step := &sessionStep{verifying: true}
	private := &RemoteClient{cfg: RemoteConfig{BaseURL: c.cfg.BaseURL}, http: c.http, step: step}
	owner, err := private.MeAs(ctx, bearer)
	if err != nil || owner.User.ID == "" || owner.SessionLineage == "" {
		return "", ErrStepUp
	}
	for continuation := false; ; continuation = true {
		prompt, err := mfaclient.StepUp(data, id)
		if err != nil {
			return "", fmt.Errorf("%w. No supported verification method. Try Studio", ErrStepUp)
		}
		choice, code, err := c.respond(slices.Clone(prompt.Factors))
		if err != nil {
			return "", fmt.Errorf("%w: %w", ErrStepUp, err)
		}
		answer, err := prompt.Answer(choice, code)
		if err != nil {
			return "", ErrStepUp
		}
		request, _ := json.Marshal(answer)
		status, reply, err := private.do(ctx, http.MethodPost, mfaclient.StepUpPath, request, bearer)
		if err != nil {
			if errors.Is(err, ErrNotDurable) {
				return "", err
			}
			return "", fmt.Errorf("%w. Verification outcome unknown. A code may have been used (act_id=%s)", ErrStepUp, step.id)
		}
		if !time.Now().Before(prompt.ExpiresAt) {
			return "", ErrStepUp
		}
		if status == http.StatusForbidden && !continuation && answer["method"] == "password" {
			data = reply
			continue
		}
		var session struct {
			ID      string `json:"act_id"`
			Access  string `json:"access_token"`
			Lineage string `json:"session_lineage"`
			User    struct {
				ID string `json:"id"`
			} `json:"user"`
			Restricted bool `json:"restricted"`
			Done       bool `json:"done"`
			Replayed   bool `json:"replayed"`
		}
		if status != http.StatusOK || json.Unmarshal(reply, &session) != nil ||
			step.id == "" || session.ID != step.id || session.Done || session.Replayed || session.Access == "" ||
			session.Lineage == "" || session.Lineage == owner.SessionLineage || session.User.ID != owner.User.ID {
			return "", ErrStepUp
		}
		fresh, err := private.MeAs(ctx, session.Access)
		if err != nil || fresh.User.ID != owner.User.ID || fresh.SessionLineage != session.Lineage ||
			fresh.Restricted != session.Restricted || fresh.ActiveTeam != owner.ActiveTeam {
			return "", ErrStepUp
		}
		return session.Access, nil
	}
}
