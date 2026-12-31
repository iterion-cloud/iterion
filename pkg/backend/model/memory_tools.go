package model

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"

	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/knowledge"
)

// Tool names surfaced to the LLM. Tracked as constants so prompts,
// skills, and validators can refer to them without drifting. They are
// stable across the FS/cloud MemoryStore backends.
const (
	MemoryReadToolName  = "memory_read"
	MemoryWriteToolName = "memory_write"
	MemoryListToolName  = "memory_list"
)

// installWorkspaceMemory wires the per-node memory index + autoload
// + tools + pre-compact hook into opts, routed through a
// knowledge.MemoryStore + resolved SpaceRef. The store abstracts the
// local-filesystem vs cloud backend; the tool names and prompt blocks
// are identical either way.
func installWorkspaceMemory(ctx context.Context, opts *GenerationOptions, store knowledge.MemoryStore, ref knowledge.SpaceRef, spec *delegate.MemorySpec) error {
	return installMemory(ctx, opts, ref, spec, func(ctx context.Context) (memoryContext, error) {
		return readMemoryContext(ctx, store, ref, spec.Autoload)
	}, memoryTools(ctx, store, ref, spec))
}

// memoryContext is what a node's memory puts in front of its agent, rendered.
type memoryContext struct {
	Index    string `json:"index,omitempty"`
	Autoload string `json:"autoload,omitempty"`
}

func readMemoryContext(ctx context.Context, store knowledge.MemoryStore, ref knowledge.SpaceRef, autoload []string) (memoryContext, error) {
	root, err := store.Root(ref)
	if err != nil {
		return memoryContext{}, err
	}
	index, err := store.BuildIndex(ctx, ref)
	if err != nil {
		return memoryContext{}, fmt.Errorf("auto-index: %w", err)
	}
	entries, err := store.Autoload(ctx, ref, autoload)
	if err != nil {
		return memoryContext{}, fmt.Errorf("autoload: %w", err)
	}
	return memoryContext{Index: renderIndexBlock(root, index), Autoload: renderAutoloadBlock(root, entries)}, nil
}

// memoryTools are the tools a node's memory gives its agent.
//
// A run holds no platform authority, so it is not handed a write tool on
// the instance-wide `global` space — every org reads that space back, and
// the super-admin gate used to exist on the REST surface ONLY (the engine
// installed memory_write on spec.Write alone, with no visibility test, and
// wrote unmetered). The refusal is the SHARED one, so the engine and both
// store adapters answer the same question: a granted context still gets
// the tool, so the capability is gated, not removed.
func memoryTools(ctx context.Context, store knowledge.MemoryStore, ref knowledge.SpaceRef, spec *delegate.MemorySpec) []GenerationTool {
	var tools []GenerationTool
	if spec.Read {
		tools = append(tools, memoryReadTool(store, ref), memoryListTool(store, ref))
	}
	if spec.Write && knowledge.AuthorizeSpaceWrite(ctx, ref) == nil {
		tools = append(tools, memoryWriteTool(store, ref, memoryAttribution(spec.BotID)))
	}
	return tools
}

func installMemory(ctx context.Context, opts *GenerationOptions, ref knowledge.SpaceRef, spec *delegate.MemorySpec, load func(context.Context) (memoryContext, error), tools []GenerationTool) error {
	front, err := load(ctx)
	if err != nil {
		return err
	}
	for _, block := range []string{front.Index, front.Autoload} {
		if block != "" {
			opts.SystemBlocks = append(opts.SystemBlocks, api.ContentBlock{Type: "text", Text: block})
		}
	}
	if spec.Write {
		if refused := knowledge.AuthorizeSpaceWrite(ctx, ref); refused != nil {
			// Explicit, never silent: the model is told the tool is withheld and
			// why, so a withheld capability shows in the transcript instead of
			// looking like a prompt it ignored. The author is warned at compile
			// time too (C319).
			opts.SystemBlocks = append(opts.SystemBlocks, api.ContentBlock{Type: "text", Text: fmt.Sprintf(
				"<workspace_memory_write_refused space=%q visibility=%q>\n%s\nThis space is instance-wide: an operator writes it through the REST surface (super-admin) or `iterion memory import`. Do not retry; record findings in a tenant-scoped space instead.\n</workspace_memory_write_refused>",
				ref.Name, ref.Visibility, refused.Error())})
		}
	}

	// Extend the prompt cache to cover the memory blocks too: without
	// this, the system prompt's existing breakpoint stops at block 0
	// and the (often-stable, often-large) memory blocks re-bill on
	// every tool turn.
	if n := len(opts.SystemBlocks); n > 0 {
		opts.SystemBlocks[n-1].CacheControl = api.EphemeralCacheControl()
	}

	opts.Tools = append(opts.Tools, tools...)
	if spec.PreCompactInject {
		opts.OnBeforeCompact = memoryPreCompactInjector(ctx, load)
	}
	return nil
}

// renderIndexBlock formats the auto-generated index as a single
// XML-tagged block. Empty index → empty string (no block emitted).
func renderIndexBlock(scopeRoot string, entries []knowledge.IndexEntry) string {
	if len(entries) == 0 {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "<workspace_memory_index scope_root=%q>\n", scopeRoot)
	for _, e := range entries {
		b.WriteString("  <file")
		fmt.Fprintf(&b, " path=%q", e.Path)
		if e.Title != "" {
			fmt.Fprintf(&b, " title=%q", e.Title)
		}
		if len(e.Tags) > 0 {
			fmt.Fprintf(&b, " tags=%q", strings.Join(e.Tags, ","))
		}
		if e.Description != "" {
			fmt.Fprintf(&b, ">%s</file>\n", e.Description)
			continue
		}
		b.WriteString("/>\n")
	}
	b.WriteString("</workspace_memory_index>")
	return b.String()
}

// renderAutoloadBlock formats the full-content autoload set as a
// single XML-tagged block. Empty set → empty string.
func renderAutoloadBlock(scopeRoot string, entries []knowledge.AutoloadEntry) string {
	if len(entries) == 0 {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "<workspace_memory scope_root=%q>\n", scopeRoot)
	for _, e := range entries {
		fmt.Fprintf(&b, "<file path=%q>\n%s\n</file>\n", e.Path, string(e.Content))
	}
	b.WriteString("</workspace_memory>")
	return b.String()
}

func memoryReadTool(store knowledge.MemoryStore, ref knowledge.SpaceRef) GenerationTool {
	return GenerationTool{
		Name:        MemoryReadToolName,
		Description: "Read a Markdown file from this node's workspace memory scope. Paths are relative to the scope root.",
		InputSchema: json.RawMessage(`{
            "type": "object",
            "properties": {"path": {"type": "string"}},
            "required": ["path"]
        }`),
		Execute: func(ctx context.Context, input json.RawMessage) (string, error) {
			var args struct {
				Path string `json:"path"`
			}
			if err := json.Unmarshal(input, &args); err != nil {
				return "", fmt.Errorf("memory_read: decode args: %w", err)
			}
			doc, err := store.ReadDocument(ctx, ref, args.Path)
			if err != nil {
				return "", fmt.Errorf("memory_read %q: %w", args.Path, err)
			}
			return string(doc.Content), nil
		},
	}
}

// memoryAttribution renders the UpdatedBy stamp for agent-written
// documents. The bot id is the stable identity that owns the scope, so
// "bot:<id>" lets the studio memory panel + `iterion memory` attribute a
// write to the bot rather than leaving it blank (the REST path stamps the
// operator id; the tool path had no attribution before this). Empty bot
// id → empty stamp (unchanged behaviour).
func memoryAttribution(botID string) string {
	if botID == "" {
		return ""
	}
	return "bot:" + botID
}

func memoryWriteTool(store knowledge.MemoryStore, ref knowledge.SpaceRef, updatedBy string) GenerationTool {
	return GenerationTool{
		Name:        MemoryWriteToolName,
		Description: "Write Markdown content to a file in this node's workspace memory scope. Overwrites on each call. Paths are relative to the scope root.",
		InputSchema: json.RawMessage(`{
            "type": "object",
            "properties": {
                "path": {"type": "string"},
                "content": {"type": "string"}
            },
            "required": ["path", "content"]
        }`),
		Execute: func(ctx context.Context, input json.RawMessage) (string, error) {
			var args struct {
				Path    string `json:"path"`
				Content string `json:"content"`
			}
			if err := json.Unmarshal(input, &args); err != nil {
				return "", fmt.Errorf("memory_write: decode args: %w", err)
			}
			meta, err := store.WriteDocument(ctx, ref, knowledge.DocumentInput{Path: args.Path, Content: []byte(args.Content), UpdatedBy: updatedBy})
			if err != nil {
				return "", fmt.Errorf("memory_write %q: %w", args.Path, err)
			}
			loc := meta.Path
			if root, rerr := store.Root(ref); rerr == nil && root != "" {
				loc = strings.TrimRight(root, "/") + "/" + meta.Path
			}
			return fmt.Sprintf("checkpoint written: %s (%d bytes)", loc, meta.Size), nil
		},
	}
}

func memoryListTool(store knowledge.MemoryStore, ref knowledge.SpaceRef) GenerationTool {
	return GenerationTool{
		Name:        MemoryListToolName,
		Description: "List files in a subdirectory of this node's workspace memory scope. Pass an empty path for the scope root.",
		InputSchema: json.RawMessage(`{
            "type": "object",
            "properties": {"path": {"type": "string"}},
            "required": []
        }`),
		Execute: func(ctx context.Context, input json.RawMessage) (string, error) {
			var args struct {
				Path string `json:"path"`
			}
			if len(input) > 0 {
				if err := json.Unmarshal(input, &args); err != nil {
					return "", fmt.Errorf("memory_list: decode args: %w", err)
				}
			}
			docs, err := store.ListDocuments(ctx, ref, args.Path)
			if err != nil {
				return "", fmt.Errorf("memory_list %q: %w", args.Path, err)
			}
			if len(docs) == 0 {
				return "(empty)", nil
			}
			paths := make([]string, len(docs))
			for i, d := range docs {
				paths[i] = d.Path
			}
			return strings.Join(paths, "\n"), nil
		},
	}
}

// memoryPreCompactInjector re-reads the auto-index + autoload set
// and inserts them as a synthetic user turn near the start so claw's
// summariser folds them into the surviving summary. The first message stays
// first: only claw recognises whether it is a previous continuation summary.
// Returns nil (no-op) when
// the scope is empty.
func memoryPreCompactInjector(ctx context.Context, load func(context.Context) (memoryContext, error)) func(messages []api.Message) []api.Message {
	return func(messages []api.Message) []api.Message {
		front, err := load(ctx)
		if err != nil {
			return nil
		}
		text := front.Index
		if front.Autoload != "" {
			if text != "" {
				text += "\n"
			}
			text += front.Autoload
		}
		if text == "" {
			return nil
		}
		injected := api.Message{
			Role:       "user",
			IsInjected: true,
			Content:    []api.ContentBlock{{Type: "text", Text: text}},
		}
		out := make([]api.Message, 0, len(messages)+1)
		// Preserve the compactor's leading-message slot without duplicating its
		// continuation recogniser. An ordinary first turn stays in order too.
		prefix := min(1, len(messages))
		out = append(out, messages[:prefix]...)
		out = append(out, injected)
		out = append(out, messages[prefix:]...)
		return out
	}
}
