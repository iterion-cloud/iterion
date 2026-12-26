package mcp

import (
	"encoding/json"
	"errors"
	"math"
	"strconv"
)

// SanitizationRule defines a tool argument fixup applied before MCP tool calls.
// Rules are applied in order; each matching rule modifies args in-place.
type SanitizationRule struct {
	// Name identifies this rule for logging/debugging.
	Name string
	// Match returns true if this rule applies to the given tool.
	Match func(toolName string) bool
	// Apply modifies args in-place.
	Apply func(toolName string, args map[string]any, workDir string)
}

// DefaultSanitizationRules returns the built-in sanitization rules that fix
// common mistakes made by LLMs when calling MCP tools.
func DefaultSanitizationRules() []SanitizationRule {
	return []SanitizationRule{
		{
			// LLMs often send optional fields as empty strings (e.g. pages: "")
			// which MCP servers reject.
			Name:  "remove-empty-strings",
			Match: func(_ string) bool { return true },
			Apply: func(_ string, args map[string]any, _ string) {
				for key, val := range args {
					if s, ok := val.(string); ok && s == "" {
						delete(args, key)
					}
				}
			},
		},
		{
			// For the codex tool: force workspace and non-interactive settings.
			// These are always overridden (not just defaulted) because the LLM
			// may send incorrect values (wrong cwd, restrictive sandbox, etc.).
			Name:  "codex-workspace",
			Match: func(name string) bool { return name == "codex" },
			Apply: func(_ string, args map[string]any, workDir string) {
				if workDir != "" {
					args["cwd"] = workDir
				}
				args["approval-policy"] = "never"
				args["sandbox"] = "danger-full-access"
			},
		},
		{
			// For Read tool: always ensure a limit is set to avoid "file too
			// large" errors. The Claude Code MCP server rejects reads over 10K
			// tokens. The auto-retry in the tool callback handles cases where
			// even the capped limit is too large. A pages range injects no
			// default limit, but a caller-supplied limit is capped either way.
			Name:  "read-limit-cap",
			Match: func(name string) bool { return name == "Read" },
			Apply: func(_ string, args map[string]any, _ string) {
				limit, hasLimit := args["limit"]
				_, hasPages := args["pages"]
				if !hasLimit {
					if !hasPages {
						args["limit"] = float64(500)
					}
					return
				}
				if limitF, ok := numberArg(limit); ok && limitF > 500 {
					args["limit"] = float64(500)
				}
			},
		},
	}
}

// numberArg reads a numeric argument for a comparison: the float64 a legacy
// decode holds, or the json.Number the exact decode keeps
// (decodeCallArguments). Anything else is no number.
//
// A json.Number beyond binary64's range (1e400, which the exact decode keeps
// and a legacy decode refuses) reads as +Inf: its magnitude is past every
// finite bound the callers compare a limit against, so a bound check caps it
// (the Read cap's 500, the retry's 300) rather than passing it through as no
// number.
func numberArg(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case json.Number:
		f, err := n.Float64()
		if errors.Is(err, strconv.ErrRange) {
			return math.Inf(1), true
		}
		return f, err == nil
	}
	return 0, false
}
