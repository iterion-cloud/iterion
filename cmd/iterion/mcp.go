package main

import (
	"context"
	"encoding/json"
	"io"
	"os"

	"github.com/iterion-cloud/iterion/pkg/numeric"
	"github.com/iterion-cloud/iterion/pkg/operatormcp"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/spf13/cobra"
)

// mcpCmd runs the operator-facing iterion MCP server on stdio: the
// local_* tools drive this machine's store/engine, the remote_* tools
// drive the logged-in remote instance. Register it in any MCP client,
// e.g. `claude mcp add iterion -- iterion mcp`. See docs/mcp-server.md.
//
// Unlike the hidden __mcp-* servers (internal per-run transports), this
// command is the public surface an operator wires into their agent.
var mcpCmd = &cobra.Command{
	Use:   "mcp",
	Short: "Serve the iterion MCP server on stdio (local + remote tools)",
	Long: "Serve the operator-facing iterion MCP server over stdio.\n\n" +
		"Two tool families:\n" +
		"  local_*  — this machine's iterion: validate/launch/follow runs,\n" +
		"             the native kanban board, bot discovery. Launches run\n" +
		"             as detached subprocesses that survive the MCP session.\n" +
		"  remote_* — the logged-in remote instance (`iterion remote login`,\n" +
		"             or ITERION_REMOTE_URL + ITERION_REMOTE_TOKEN): typed\n" +
		"             core + the remote_api escape hatch.\n\n" +
		"Register in Claude Code:  claude mcp add iterion -- iterion mcp\n" +
		"Reference: docs/mcp-server.md",
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		only, err := operatormcp.ParseFamily(mcpOnly)
		if err != nil {
			return err
		}
		cwd, err := os.Getwd()
		if err != nil {
			return err
		}
		srv := &operatormcp.Server{
			StoreDir: store.ResolveStoreDir(cwd, mcpStoreDir),
			WorkDir:  cwd,
			ReadOnly: mcpReadOnly,
			Only:     only,
		}
		return runOperatorMCPServer(os.Stdin, os.Stdout, srv)
	},
}

var (
	mcpStoreDir string
	mcpReadOnly bool
	mcpOnly     string
)

func init() {
	mcpCmd.Flags().StringVar(&mcpStoreDir, "store-dir", "", "Run-store directory for the local_* tools (default: standard resolution from the working directory)")
	mcpCmd.Flags().BoolVar(&mcpReadOnly, "read-only", false, "Expose only read tools (remote_api stays available, GET-only)")
	mcpCmd.Flags().StringVar(&mcpOnly, "only", "", "Restrict the tool families: local or remote (default: both)")
	rootCmd.AddCommand(mcpCmd)
}

// The session loop owns the in-flight table. Reading and writing proceed
// independently so a slow reader cannot stall cancellation. The caller
// owns the streams and must release any blocked Read on transport failure.
// Clean EOF drains accepted calls.
func runOperatorMCPServer(in io.Reader, out io.Writer, srv *operatormcp.Server) error {
	return runOperatorLoop(in, out, func(ctx context.Context, req mcpRequest) mcpResponse {
		return dispatchOperatorMCP(ctx, req, srv)
	})
}

func runOperatorLoop(in io.Reader, out io.Writer, dispatch func(context.Context, mcpRequest) mcpResponse) error {
	session, stop := context.WithCancel(context.Background())
	defer stop()
	frames := make(chan mcpFrame)
	var readErr error
	go func() {
		defer close(frames)
		readErr = scanMCP(in, 4*1024*1024, func(frame mcpFrame) error {
			select {
			case frames <- frame:
				return nil
			case <-session.Done():
				return session.Err()
			}
		})
	}()

	type completion struct {
		key   string
		reply mcpResponse
	}
	// A nil cancel marks a cancelled call until its worker returns.
	active := make(map[string]context.CancelFunc)
	replies := make(chan completion)
	// Keep one encoder and serialize replies in completion order.
	writes := make(chan mcpResponse)
	written := make(chan error, 1)
	go func() {
		enc := json.NewEncoder(out)
		for resp := range writes {
			if err := enc.Encode(resp); err != nil {
				written <- err
				return
			}
		}
		written <- nil
	}()

	var pending []mcpResponse
	input := frames
	for input != nil || len(active) > 0 || len(pending) > 0 {
		var send chan mcpResponse
		var next, resp mcpResponse
		if len(pending) > 0 {
			send, next = writes, pending[0]
		}
		select {
		case err := <-written:
			return err
		case send <- next:
			pending[0] = mcpResponse{}
			pending = pending[1:]
			continue
		case frame, open := <-input:
			if !open {
				if readErr != nil {
					stop()
					clear(active)
				}
				input = nil
				continue
			}
			req := frame.req
			switch {
			case frame.parseErr != nil:
				resp = mcpResponse{JSONRPC: "2.0", Error: frame.parseErr}
			case req.ID == nil:
				key := cancelledCall(req)
				if cancel := active[key]; cancel != nil {
					cancel()
					active[key] = nil
				}
				continue
			default:
				key := mcpIDKey(*req.ID)
				if _, busy := active[key]; key == "" || busy {
					resp = mcpResponse{JSONRPC: "2.0", ID: req.ID, Error: &mcpError{Code: -32600, Message: "invalid or in-use request ID"}}
				} else if req.Method != "tools/call" {
					// In particular, initialize is never cancellable.
					resp = dispatch(session, req)
				} else {
					ctx, cancel := context.WithCancel(session)
					active[key] = cancel
					go func() {
						var reply mcpResponse
						if ctx.Err() == nil {
							reply = dispatch(ctx, req)
						}
						select {
						case replies <- completion{key, reply}:
						case <-session.Done():
						}
					}()
					continue
				}
			}
		case done := <-replies:
			cancel := active[done.key]
			delete(active, done.key)
			if cancel == nil {
				continue
			}
			cancel()
			resp = done.reply
		}
		pending = append(pending, resp)
	}
	close(writes)
	if err := <-written; err != nil {
		return err
	}
	return readErr
}

// Match decoded strings (including escapes) separately from integers.
// Going through float64 would alias adjacent IDs above 2^53.
func mcpIDKey(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	if raw[0] == '"' {
		var s string
		if json.Unmarshal(raw, &s) == nil {
			return "s" + s
		}
		return ""
	}
	// 7, 7.0 and 70e-1 identify the same call. Keep the original raw
	// ID for the response, even for integers outside the int64 range.
	ctx := context.Background()
	n, err := numeric.Read(ctx, json.Number(raw))
	if err != nil {
		return ""
	}
	if _, _, fractional := n.Int64(); fractional {
		return ""
	}
	key, err := n.Key(ctx)
	if err != nil {
		return ""
	}
	return "n" + key
}

func cancelledCall(req mcpRequest) string {
	if req.JSONRPC != "2.0" || req.Method != "notifications/cancelled" {
		return ""
	}
	var params map[string]json.RawMessage
	if json.Unmarshal(req.Params, &params) != nil {
		return ""
	}
	if reason, ok := params["reason"]; ok && reason[0] != '"' {
		return ""
	}
	return mcpIDKey(params["requestId"])
}

func dispatchOperatorMCP(ctx context.Context, req mcpRequest, srv *operatormcp.Server) mcpResponse {
	resp := mcpResponse{JSONRPC: "2.0", ID: req.ID}

	switch req.Method {
	case "initialize":
		resp.Result = mcpInitializeResult("iterion")
	case "tools/list":
		tools := srv.Tools()
		entries := make([]map[string]any, 0, len(tools))
		for _, t := range tools {
			entries = append(entries, map[string]any{
				"name":        t.Name,
				"description": t.Description,
				"inputSchema": t.InputSchema,
				"annotations": map[string]any{"readOnlyHint": t.ReadOnly},
			})
		}
		resp.Result = map[string]any{"tools": entries}
	case "tools/call":
		var params struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &params); err != nil {
			resp.Error = mcpInvalidParamsError(err)
			return resp
		}
		result, err := srv.Call(ctx, params.Name, params.Arguments)
		if err != nil {
			resp.Error = &mcpError{Code: -32601, Message: err.Error()}
			return resp
		}
		resp.Result = result
	default:
		resp.Error = mcpMethodNotFoundError(req.Method)
	}
	return resp
}
