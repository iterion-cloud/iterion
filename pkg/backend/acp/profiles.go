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
// Its sessions use the override mode: the CLI's own base prompt gives way to
// the node's system prompt and the turn instruction.
func ClaudeProvider(provision Provision) TurnProvider {
	pair := Pair{Adapter: Implementation{Name: "@agentclientprotocol/claude-agent-acp", Version: "0.115.0"}, CLI: Implementation{Name: "claude", Version: "2.1.282"}}
	p := pinnedProvider(pair, modelroute.ACPClaudeModel, "/v1/messages", []string{"png", "jpeg", "gif", "webp"}, provision, func(s Sandbox, model string, cmd *Program, launch *TurnLaunch) {
		// The CLI requires a non-empty key. The only reachable endpoint
		// is the sandbox-local gateway and the key is an inert placeholder.
		cmd.Env = append(cmd.Env,
			"ANTHROPIC_BASE_URL="+s.Gateway, "ANTHROPIC_API_KEY=sk-ant-api03-fixture-not-a-secret",
			"CLAUDE_CODE_EXECUTABLE="+s.CLI, "CLAUDE_AGENT_ACP_PROTOCOL=v2")
		cmd.Env = append(cmd.Env, claudeIsolationEnv...)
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
	p.SystemPromptMode = "override"
	p.AnimationBound = claudeResampling
	p.ImagePixelLimit = claudePixelLimit
	return p
}

// CodexProvider binds the Codex pair and model exercised by the v2 suite.
// Codex 0.178.0 re-encodes any GIF attachment as PNG, even within its
// resampling bound, so GIF is refused as a format.
func CodexProvider(provision Provision) TurnProvider {
	pair := Pair{Adapter: Implementation{Name: "@agentclientprotocol/codex-acp", Version: "2.16.1"}, CLI: Implementation{Name: "codex", Version: "0.178.0"}}
	p := pinnedProvider(pair, modelroute.ACPCodexModel, "/v1/responses", []string{"png", "jpeg", "webp"}, provision, func(s Sandbox, model string, cmd *Program, _ *TurnLaunch) {
		cmd.Env = append(cmd.Env, "CODEX_HOME="+path.Join(s.Home, ".codex"), "CODEX_PATH="+s.CLI, "MODEL_PROVIDER=iterion", "CODEX_ACP_PROMPT_SUGGESTIONS=false")
		cmd.Config = codexSettings(model, s.Gateway, s.Work, false)
	})
	p.AnimationBound = codexResampling
	return p
}

func pinnedProvider(pair Pair, model, path string, images []string, provision Provision, configure func(Sandbox, string, *Program, *TurnLaunch)) TurnProvider {
	p := TurnProvider{Agent: pair.Adapter, Model: model, ImageFormats: images}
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
		// The launch check inspects the process cwd and Codex discovers its
		// sources from the session cwd: they must be one directory.
		if launch.Cwd != cmd.Dir {
			s.Release()
			return TurnLaunch{}, p.unsupported("session cwd equal to the process cwd")
		}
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

// claudeIsolationEnv keeps the Claude CLI to its session: no telemetry or
// update traffic, no path cited in a prompt read by the CLI
// (CLAUDE_CODE_DISABLE_ATTACHMENTS), no project auto-memory read from HOME
// (CLAUDE_CODE_DISABLE_AUTO_MEMORY), neither of which settingSources
// governs, and no session persisted (CLAUDE_CODE_SKIP_PROMPT_HISTORY): the
// CLI neither stores an attached image under its temporary directory nor
// adds that file's path, which names the directory, the uid, the cwd and
// the session, to the request.
var claudeIsolationEnv = []string{
	"DISABLE_TELEMETRY=1", "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1", "DISABLE_AUTOUPDATER=1",
	"CLAUDE_CODE_DISABLE_ATTACHMENTS=1", "CLAUDE_CODE_DISABLE_AUTO_MEMORY=1", "CLAUDE_CODE_SKIP_PROMPT_HISTORY=1",
}

// claudeResampling is where Claude Code 2.1.282 resamples an inline image,
// measured on the pinned pair: over 512,000 decoded bytes it re-encodes an
// image it can decode as JPEG (512,000 B forwarded unchanged, 512,001 B
// re-encoded, at constant pixels), and past 2000 px on the longest side it
// resizes it, keeping JPEG and WebP and writing PNG and GIF as PNG. Either
// flattens an animated image to a still: the profile refuses an animated
// attachment of any format past the bound. A still one is admitted: the
// CLI resamples it, or, when it cannot decode it, forwards it unchanged
// within 2000 px and replaces it with a note past them, a request the
// gateway refuses.
var claudeResampling = ImageBound{MaxBytes: 512_000, MaxSide: 2000}

// claudePixelLimit is the largest width x height Claude Code 2.1.282
// decodes, Bun.Image's default maxPixels (16383 x 16383, Sharp's): it
// resizes a 16383 x 16383 PNG and replaces a 16384 x 16384 one with a note.
var claudePixelLimit int64 = 16383 * 16383

// codexResampling is where Codex 0.178.0 resizes an inline image, measured
// on the pinned pair: past 2048 px on the longest side, or past 2,500
// patches of 32x32 px (1600x1600 and 1632x1568 forwarded unchanged,
// 1600x1601 and 1601x1599 resized), keeping JPEG and WebP and writing PNG
// as PNG. Resizing flattens an animated image to a still: the profile
// refuses an animated attachment of any format past the bound. A still one
// is admitted and resized. Codex replaces an image it cannot decode with a
// note, within the bound or past it, a request the gateway refuses.
var codexResampling = ImageBound{MaxSide: 2048, MaxPatches: 2500}

func claudeOptions(model string, turns int, budget float64) Entity {
	opts := map[string]any{"model": model, "tools": []string{}, "settingSources": []string{}, "strictMcpConfig": true, "promptSuggestions": false, "maxTurns": turns, "allowDangerouslySkipPermissions": false}
	if budget > 0 {
		opts["maxBudgetUsd"] = budget
	}
	options, _ := json.Marshal(map[string]any{"options": opts})
	return Entity{"claudeCode": options}
}

// codexSettings is the whole Codex configuration of a turn whose session
// cwd is cwd. Codex reads no project agent file (project_doc_max_bytes) and
// loads no bundled skill ([skills.bundled]); the cwd is an untrusted
// project, which keeps codex-acp from trusting it and Codex from loading a
// project configuration layer at or above it. Agent files in CODEX_HOME and
// skills under the homes, the cwd and the directories above it stay
// readable whatever the configuration, and a prompt that names a skill by
// $name injects it: acpbridge.CheckLaunch admits only the empty state the
// guest creates, before the CLI starts. That check leaves no skill root to
// list, so include_instructions = false is defence in depth, observed only
// on a launch planted past the check.
func codexSettings(model, serverURL, cwd string, control bool) string {
	return fmt.Sprintf(`model = %q
model_provider = "iterion"
approval_policy = "never"
sandbox_mode = "read-only"
web_search = "disabled"
check_for_update_on_startup = false
project_doc_max_bytes = 0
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
[skills]
include_instructions = false
[skills.bundled]
enabled = false
[projects.%q]
trust_level = "untrusted"
`, model, serverURL+"/v1", control, cwd)
}
