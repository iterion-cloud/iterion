package cli

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

// ReplaySessionRemoval invokes the platform's normal end-sessions operation.
// The operator supplies a single account ID from the retained removal record.
// Neither a log file nor another route is accepted as input.
func (c *RemoteClient) ReplaySessionRemoval(ctx context.Context, email, password, target string) (string, error) {
	if target == "" || target == "." || target == ".." || strings.TrimSpace(target) != target || url.PathEscape(target) != target {
		return "", errors.New("expected an account ID")
	}
	bearer, _, err := c.authenticate(ctx, email, password, false)
	if err != nil {
		return "", err
	}
	status, data, err := c.sessionAct(ctx, email, "/api/admin/users/"+target+"/sessions/revoke-all", nil, bearer)
	if err != nil {
		return "", err
	}
	if status != http.StatusOK {
		return "", fmt.Errorf("session removal refused (HTTP %d)", status)
	}
	var receipt struct {
		Done bool   `json:"done"`
		ID   string `json:"act_id"`
	}
	if json.Unmarshal(data, &receipt) != nil || !receipt.Done || len(receipt.ID) != 32 {
		return "", ErrNotDurable
	}
	if _, err := hex.DecodeString(receipt.ID); err != nil {
		return "", ErrNotDurable
	}
	return receipt.ID, nil
}
