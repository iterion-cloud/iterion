package acp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"path"

	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/backend/modelroute"
)

// Pair names the exact programs the runner must attest before starting either
// of them. The protocol self-report is checked separately by TurnProvider.
type Pair struct {
	Adapter Implementation
	CLI     Implementation
}

// Provision reserves one isolated execution of the pinned pair. The runner
// supplies the paths INSIDE its sandbox and a private loopback gateway that
// admits one request for limits, using the run's resolved provider identity.
// Return an error if the placement, identity or inference cannot be enforced.
type Provision func(ctx context.Context, pair Pair, limits Limits) (Sandbox, error)

// Sandbox belongs to a single turn. Start receives a complete environment,
// never the runner's. For Codex it must install Config in CODEX_HOME as
// config.toml before launch. Serve Program.Handler at Gateway in the
// sandbox's private network and drain handlers on Close. The directories
// must be fresh and disjoint. Release runs last even on setup failure.
// Its paths are the guest's and POSIX whatever the host: the guest is
// Linux, and a drive path would be relative there.
type Sandbox struct {
	Node, Adapter, CLI string
	Work, Home, Temp   string
	Gateway            string
	Start              func(context.Context, Program) (io.ReadWriteCloser, error)
	Infer              Infer
	MaxRequestBytes    int64
	MaxFrameBytes      int
	Release            func()
}

type Program struct {
	Command
	Config  string
	Handler http.Handler
}

// ClaudeProvider binds the Claude pair and model exercised by the v2 suite.
func ClaudeProvider(provision Provision) TurnProvider {
	pair := Pair{Adapter: Implementation{Name: "@agentclientprotocol/claude-agent-acp", Version: "0.115.0"}, CLI: Implementation{Name: "claude", Version: "2.1.282"}}
	return pinnedProvider(pair, modelroute.ACPClaudeModel, "/v1/messages", provision, func(s Sandbox, model string, cmd *Program, launch *TurnLaunch) {
		// The CLI requires a non-empty key. The only reachable endpoint
		// is the sandbox-local gateway and the key is an inert placeholder.
		cmd.Env = append(cmd.Env,
			"ANTHROPIC_BASE_URL="+s.Gateway, "ANTHROPIC_API_KEY=sk-ant-api03-fixture-not-a-secret",
			"CLAUDE_CODE_EXECUTABLE="+s.CLI, "CLAUDE_AGENT_ACP_PROTOCOL=v2",
			"DISABLE_TELEMETRY=1", "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1", "DISABLE_AUTOUPDATER=1")
		launch.Meta = claudeOptions(model, 1, 0)
		launch.Configure = func(ctx context.Context, c *Client, id string) error {
			if err := c.SetConfig(ctx, id, "mode", "default"); err != nil {
				return err
			}
			snap, _ := c.Snapshot(id)
			var options []Entity
			if json.Unmarshal(snap.ConfigOptions, &options) != nil {
				return ErrProtocol
			}
			for _, opt := range options {
				if jsonStringEquals(opt["configId"], "mode") && jsonStringEquals(opt["currentValue"], "default") {
					return nil
				}
			}
			return ErrUnsupported
		}
	})
}

// CodexProvider binds the Codex pair and model exercised by the v2 suite.
func CodexProvider(provision Provision) TurnProvider {
	pair := Pair{Adapter: Implementation{Name: "@agentclientprotocol/codex-acp", Version: "2.16.1"}, CLI: Implementation{Name: "codex", Version: "0.178.0"}}
	return pinnedProvider(pair, modelroute.ACPCodexModel, "/v1/responses", provision, func(s Sandbox, model string, cmd *Program, _ *TurnLaunch) {
		cmd.Env = append(cmd.Env, "CODEX_HOME="+path.Join(s.Home, ".codex"), "CODEX_PATH="+s.CLI, "MODEL_PROVIDER=iterion", "CODEX_ACP_PROMPT_SUGGESTIONS=false")
		cmd.Config = codexSettings(model, s.Gateway, false)
	})
}

func pinnedProvider(pair Pair, model, path string, provision Provision, configure func(Sandbox, string, *Program, *TurnLaunch)) TurnProvider {
	p := TurnProvider{Agent: pair.Adapter, Model: model}
	if provision == nil {
		return p
	}
	p.Open = func(ctx context.Context, limits Limits) (TurnLaunch, error) {
		if limits.Model != model {
			return TurnLaunch{}, p.unsupported("pinned model")
		}
		s, err := provision(ctx, pair, limits)
		if err != nil {
			if s.Release != nil {
				s.Release()
			}
			return TurnLaunch{}, err
		}
		if s.Release == nil {
			return TurnLaunch{}, errors.New("acp: missing sandbox release")
		}
		if !s.valid() {
			s.Release()
			return TurnLaunch{}, p.unsupported("isolated process and one-request loopback gateway")
		}
		gate := &turnGateway{path: path, limits: limits, maxBytes: s.MaxRequestBytes,
			infer: func(call context.Context, w http.ResponseWriter, input ModelInput) (ModelReply, error) {
				reply, err := s.Infer(call, w, input)
				if err == nil && reply.Model == model && reply.valid() {
					delegate.ReportModelReceipt(ctx, reply.bill())
				}
				return reply, err
			}}
		launch := TurnLaunch{Cwd: s.Work, MaxFrameBytes: s.MaxFrameBytes, Report: gate.report, gateway: gate, Release: s.Release}
		cmd := Program{Handler: gate, Command: Command{Path: s.Node, Args: []string{s.Adapter}, Dir: s.Work, Env: []string{"PATH=/usr/bin:/bin", "HOME=" + s.Home, "TMPDIR=" + s.Temp, "NO_PROXY=127.0.0.1,localhost"}}}
		configure(s, model, &cmd, &launch)
		launch.Stream, err = s.Start(ctx, cmd)
		if err != nil {
			if launch.Stream != nil {
				_ = launch.Stream.Close()
			}
			s.Release()
			return TurnLaunch{}, err
		}
		return launch, nil
	}
	return p
}

func (s Sandbox) valid() bool {
	if s.MaxFrameBytes < 0 || s.MaxFrameBytes == math.MaxInt || s.MaxRequestBytes < 0 || s.Start == nil || s.Infer == nil || s.Home == s.Work || s.Home == s.Temp || s.Work == s.Temp {
		return false
	}
	// The guest's layout is Linux whatever the host: POSIX paths.
	for _, p := range []string{s.Node, s.Adapter, s.CLI, s.Home, s.Work, s.Temp} {
		if !path.IsAbs(p) || path.Clean(p) != p || p == "/" {
			return false
		}
	}
	u, err := url.Parse(s.Gateway)
	return err == nil && u.Port() != "" && net.ParseIP(u.Hostname()).IsLoopback() && s.Gateway == "http://"+u.Host
}

func claudeOptions(model string, turns int, budget float64) Entity {
	opts := map[string]any{"model": model, "tools": []string{}, "settingSources": []string{}, "strictMcpConfig": true, "promptSuggestions": false, "maxTurns": turns, "allowDangerouslySkipPermissions": false}
	if budget > 0 {
		opts["maxBudgetUsd"] = budget
	}
	options, _ := json.Marshal(map[string]any{"options": opts})
	return Entity{"claudeCode": options}
}

func codexSettings(model, serverURL string, control bool) string {
	return fmt.Sprintf(`model = %q
model_provider = "iterion"
approval_policy = "never"
sandbox_mode = "read-only"
web_search = "disabled"
check_for_update_on_startup = false
[analytics]
enabled = false
[feedback]
enabled = false
[model_providers.iterion]
name = "iterion"
base_url = %q
wire_api = "responses"
requires_openai_auth = false
request_max_retries = 0
stream_max_retries = 0
[tools.experimental_request_user_input]
enabled = %t
[features]
shell_tool = false
shell_snapshot = false
apps = false
plugins = false
hooks = false
goals = false
multi_agent = false
image_generation = false
view_image = false
skill_search = false
tool_suggest = false
sleep_tool = false
browser_use = false
computer_use = false
`, model, serverURL+"/v1", control)
}
