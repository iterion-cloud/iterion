package operatormcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/iterion-cloud/iterion/pkg/cli"
	gatewayadmin "github.com/iterion-cloud/iterion/pkg/llmgateway/admin"
)

// GatewayProvisionRequest names the scope and retry identity of a sealed bot key.
type GatewayProvisionRequest struct {
	RequestID string `json:"request_id"`
	Name      string `json:"name"`
	Bot       string `json:"bot"`
	Repo      string `json:"repo"`
	Model     string `json:"model"`
}

// GatewayProvisionResult is the only output shared by the CLI and MCP.
type GatewayProvisionResult struct {
	KeyID        string `json:"key_id"`
	CredentialID string `json:"credential_id"`
}

var (
	gatewayKeyID        = regexp.MustCompile(`^k[0-9a-f]{32}$`)
	gatewayCredentialID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	errGatewayResponse  = errors.New("unexpected gateway response; verify the key state before retrying")
	errGatewayClient    = errors.New("cannot load remote configuration; check iterion remote login")
)

// gatewayRequest never forwards response bodies or transport errors to the operator.
func gatewayRequest(ctx context.Context, c *cli.RemoteClient, team, method, suffix string, body []byte, out any) error {
	if strings.TrimSpace(team) == "" || team == "." || team == ".." || strings.ContainsAny(team, `/\`) {
		return errors.New("a team ID is required")
	}
	status, data, err := c.API(ctx, method, "/api/teams/"+url.PathEscape(team)+"/gateway/keys"+suffix, body)
	if err != nil {
		return errors.New("gateway request failed; check remote connectivity and client compatibility")
	}
	if status != 200 {
		var refusal struct {
			Code string `json:"error_code"`
		}
		if json.Unmarshal(data, &refusal) == nil {
			switch refusal.Code {
			case "gateway_bot_unavailable", "gateway_model_unavailable", "gateway_invalid", "gateway_key_exists", "gateway_provision_required", "gateway_not_open", "gateway_admin_required", "step_up_required":
				return fmt.Errorf("gateway request failed (HTTP %d): %s", status, refusal.Code)
			}
		}
		return fmt.Errorf("gateway request failed (HTTP %d)", status)
	}
	if json.Unmarshal(data, out) != nil {
		return errGatewayResponse
	}
	return nil
}

// ProvisionGateway validates even the values of the two allowed fields: neither
// a secret substituted for an ID nor an unexpected field may reach the printer.
func ProvisionGateway(ctx context.Context, c *cli.RemoteClient, team string, req GatewayProvisionRequest) (GatewayProvisionResult, error) {
	var zero GatewayProvisionResult
	for _, v := range []string{req.RequestID, req.Name, req.Bot, req.Repo, req.Model} {
		if strings.TrimSpace(v) == "" {
			return zero, errors.New("gateway provisioning requires request_id, name, bot, repo and model")
		}
	}
	body, err := json.Marshal(req)
	if err != nil {
		return zero, errors.New("cannot encode gateway provisioning request")
	}
	var fields map[string]string
	if err := gatewayRequest(ctx, c, team, "POST", "/provision", body, &fields); err != nil {
		return zero, err
	}
	if len(fields) != 2 || !gatewayKeyID.MatchString(fields["key_id"]) || !gatewayCredentialID.MatchString(fields["credential_id"]) {
		return zero, errGatewayResponse
	}
	return GatewayProvisionResult{KeyID: fields["key_id"], CredentialID: fields["credential_id"]}, nil
}

func handleRemoteGatewayProvision(ctx context.Context, s *Server, raw json.RawMessage) (string, bool, error) {
	var args struct {
		TeamID string `json:"team_id"`
		GatewayProvisionRequest
	}
	if err := s.unmarshalArgs("remote_gateway_provision", raw, &args); err != nil {
		return "", false, err
	}
	c, err := cli.NewRemoteClient()
	if err != nil {
		return "", false, errGatewayClient
	}
	result, err := ProvisionGateway(ctx, c, args.TeamID, args.GatewayProvisionRequest)
	if err != nil {
		return "", false, err
	}
	text, err := marshalText(result)
	return text, false, err
}

// Only bounded metadata travels back to the agent, not arbitrary strings
// (including key names) or secret fragments from the Studio view.
type gatewayKeyMetadata struct {
	ID        string     `json:"id"`
	Rev       int64      `json:"rev"`
	State     string     `json:"state"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
}

func handleRemoteGatewayKeysList(ctx context.Context, s *Server, raw json.RawMessage) (string, bool, error) {
	var args struct {
		TeamID string `json:"team_id"`
		After  string `json:"after"`
	}
	if err := s.unmarshalArgs("remote_gateway_keys_list", raw, &args); err != nil {
		return "", false, err
	}
	if args.After != "" && !gatewayKeyID.MatchString(args.After) {
		return "", false, errors.New("after must be a gateway key ID")
	}
	c, err := cli.NewRemoteClient()
	if err != nil {
		return "", false, errGatewayClient
	}
	var page struct {
		Keys []gatewayKeyMetadata `json:"keys"`
		Next string               `json:"next,omitempty"`
	}
	if err := gatewayRequest(ctx, c, args.TeamID, "GET", "?after="+url.QueryEscape(args.After), nil, &page); err != nil {
		return "", false, err
	}
	if page.Keys == nil || page.Next != "" && !gatewayKeyID.MatchString(page.Next) {
		return "", false, errGatewayResponse
	}
	for _, k := range page.Keys {
		if k.Rev <= 0 || !gatewayKeyID.MatchString(k.ID) {
			return "", false, errGatewayResponse
		}
		switch k.State {
		case gatewayadmin.KeyActive, gatewayadmin.KeyRevoked, gatewayadmin.KeyDisabled, gatewayadmin.KeyExpired:
		default:
			return "", false, errGatewayResponse
		}
	}
	text, err := marshalText(page)
	return text, false, err
}

func handleRemoteGatewayRevoke(ctx context.Context, s *Server, raw json.RawMessage) (string, bool, error) {
	var args struct {
		TeamID string `json:"team_id"`
		KeyID  string `json:"key_id"`
	}
	if err := s.unmarshalArgs("remote_gateway_revoke", raw, &args); err != nil {
		return "", false, err
	}
	if !gatewayKeyID.MatchString(args.KeyID) {
		return "", false, errors.New("a gateway key ID is required")
	}
	c, err := cli.NewRemoteClient()
	if err != nil {
		return "", false, errGatewayClient
	}
	var key gatewayKeyMetadata
	if err := gatewayRequest(ctx, c, args.TeamID, "DELETE", "/"+args.KeyID, nil, &key); err != nil {
		return "", false, err
	}
	if key.Rev <= 0 || key.ID != args.KeyID || key.State != gatewayadmin.KeyRevoked {
		return "", false, errGatewayResponse
	}
	text, err := marshalText(key)
	return text, false, err
}
