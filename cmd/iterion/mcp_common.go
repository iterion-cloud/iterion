package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/iterion-cloud/iterion/pkg/cli"
)

// Shared JSON-RPC 2.0 message types for the internal MCP stdio servers
// (__mcp-ask-user, __mcp-board, __mcp-control). All three speak the same
// line-delimited JSON-RPC wire format, so they share these structs.

type mcpRequest struct {
	JSONRPC string           `json:"jsonrpc"`
	ID      *json.RawMessage `json:"id,omitempty"`
	Method  string           `json:"method"`
	Params  json.RawMessage  `json:"params,omitempty"`
}

type mcpResponse struct {
	JSONRPC string           `json:"jsonrpc"`
	ID      *json.RawMessage `json:"id"`
	Result  any              `json:"result,omitempty"`
	Error   *mcpError        `json:"error,omitempty"`
}

type mcpError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// mcpInitializeResult builds the "initialize" response result shared by
// every internal MCP stdio server; only the advertised server name varies.
func mcpInitializeResult(serverName string) any {
	return map[string]any{
		"protocolVersion": "2024-11-05",
		"capabilities":    map[string]any{"tools": map[string]any{}},
		"serverInfo": map[string]any{
			"name":    serverName,
			"version": cli.Version(),
		},
	}
}

// mcpMethodNotFoundError builds the -32601 error for an unhandled method.
func mcpMethodNotFoundError(method string) *mcpError {
	return &mcpError{Code: -32601, Message: fmt.Sprintf("method not found: %s", method)}
}

// mcpInvalidParamsError builds the -32602 error for a params-unmarshal failure.
func mcpInvalidParamsError(err error) *mcpError {
	return &mcpError{Code: -32602, Message: fmt.Sprintf("invalid params: %s", err)}
}

// The operator and the internal servers share framing, including the
// unrecoverable oversized-line diagnostic. Only the operator multiplexes.
type mcpFrame struct {
	req      mcpRequest
	parseErr *mcpError
}

// JSON-RPC field names are case-sensitive. Decoding straight into a
// struct would let an extension like PARAMS replace the cancellation target.
func decodeMCPRequest(line []byte, req *mcpRequest) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(line, &fields); err != nil {
		return err
	}
	if raw, ok := fields["jsonrpc"]; ok {
		if err := json.Unmarshal(raw, &req.JSONRPC); err != nil {
			return err
		}
	}
	if raw, ok := fields["method"]; ok {
		if err := json.Unmarshal(raw, &req.Method); err != nil {
			return err
		}
	}
	if id, ok := fields["id"]; ok {
		if string(id) == "null" {
			// An explicit null is neither an MCP ID nor a notification.
			req.Method = ""
		} else {
			req.ID = &id
		}
	}
	req.Params = fields["params"]
	return nil
}

func scanMCP(in io.Reader, bufMax int, accept func(mcpFrame) error) error {
	scanner := bufio.NewScanner(in)
	scanner.Buffer(make([]byte, 0, 64*1024), bufMax)
	for scanner.Scan() {
		if len(scanner.Bytes()) == 0 {
			continue
		}
		var frame mcpFrame
		if err := decodeMCPRequest(scanner.Bytes(), &frame.req); err != nil {
			frame.parseErr = &mcpError{Code: -32700, Message: fmt.Sprintf("parse error: %s", err)}
		}
		if err := accept(frame); err != nil {
			return err
		}
	}
	err := scanner.Err()
	if errors.Is(err, bufio.ErrTooLong) {
		_ = accept(mcpFrame{parseErr: &mcpError{
			Code:    -32700,
			Message: fmt.Sprintf("request line exceeds the %d-byte limit; the server cannot recover and will exit", bufMax),
		}})
	}
	return err
}

// runMCPLoop keeps internal per-run servers serial.
func runMCPLoop(in io.Reader, out io.Writer, bufMax int, dispatch func(req mcpRequest) mcpResponse) error {
	enc := json.NewEncoder(out)
	return scanMCP(in, bufMax, func(frame mcpFrame) error {
		if frame.parseErr != nil {
			return enc.Encode(mcpResponse{JSONRPC: "2.0", Error: frame.parseErr})
		}
		if frame.req.ID == nil {
			return nil
		}
		return enc.Encode(dispatch(frame.req))
	})
}
