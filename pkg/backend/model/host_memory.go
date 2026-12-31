package model

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"unicode/utf8"

	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/knowledge"
	"github.com/iterion-cloud/iterion/pkg/memory"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// The memory of a sandboxed node stays with the launcher: the container has
// neither the store of its team nor a disk that outlives it. The runner offers
// the agent the same tools and the same prompt blocks as an unsandboxed node,
// and forwards each call to the launcher as it does for any launcher-placed
// tool.

// memoryContextCall is the call that returns the node's memoryContext, encoded,
// one page at a time: an answer is cut at delegate.MaxToolResultBytes. It is
// between the runner and its launcher: no model is offered it.
const memoryContextCall = "memory_context"

const memoryContextPage = 256 << 10

// memoryContextAt asks for the page that starts at From. An empty page ends the
// context.
type memoryContextAt struct {
	From int `json:"from"`
}

// MemoryRelay forwards one call of a node's memory to the launcher.
type MemoryRelay func(ctx context.Context, name string, input json.RawMessage) (string, error)

// WithMemoryRelay has the backend of a sandboxed runner serve the memory of its
// node through relay instead of a store of its own.
func WithMemoryRelay(relay MemoryRelay) ClawBackendOption {
	return func(b *ClawBackend) { b.memRelay = relay }
}

func installRelayedMemory(ctx context.Context, opts *GenerationOptions, relay MemoryRelay, ref knowledge.SpaceRef, spec *delegate.MemorySpec) error {
	tools := memoryTools(ctx, nil, ref, spec)
	for i := range tools {
		name := tools[i].Name
		tools[i].Execute = func(ctx context.Context, input json.RawMessage) (string, error) { return relay(ctx, name, input) }
	}
	return installMemory(ctx, opts, ref, spec, func(ctx context.Context) (front memoryContext, err error) {
		var encoded []byte
		for {
			at, err := json.Marshal(memoryContextAt{From: len(encoded)})
			if err != nil {
				return front, err
			}
			page, err := relay(ctx, memoryContextCall, at)
			if err != nil {
				return front, err
			}
			if page == "" {
				break
			}
			encoded = append(encoded, page...)
		}
		if err := json.Unmarshal(encoded, &front); err != nil {
			return front, fmt.Errorf("decode the launcher's answer: %w", err)
		}
		return front, nil
	}, tools)
}

// memorySpace resolves the space of a node's `memory:` block and the store that
// holds it.
func (b *ClawBackend) memorySpace(ctx context.Context, task delegate.Task) (knowledge.MemoryStore, knowledge.SpaceRef) {
	m := task.Memory
	// project_root re-roots the scope under the run's RepoRoot so dispatcher
	// worktrees + Nexie share the same tree; without a repository, the base is
	// the run's project (Task.ProjectBase).
	memBase := task.ProjectBase(m.ProjectRoot || m.Visibility != "")
	tenant, _ := store.TenantFromContext(ctx)
	var ref knowledge.SpaceRef
	if m.Visibility != "" {
		// Structured space: resolve the sharing axis against the run's
		// identity (tenant/owner from ctx, project from memBase).
		owner, _ := store.OwnerFromContext(ctx)
		ref = memory.ResolveSpaceRef(knowledge.Visibility(m.Visibility), m.Scope, m.BotID, "", memory.SpaceRefInputs{
			TenantID:  tenant,
			UserID:    owner,
			ProjectID: memory.ProjectKey(memBase),
			BotID:     m.BotID,
		})
	} else {
		// LegacyBotRef encodes the base into a project-visibility SpaceRef
		// pointing at the identical on-disk path the pre-knowledge layout used.
		ref = memory.LegacyBotRef(memBase, m.Scope)
		ref.TenantID = tenant
	}
	if b.memStore == nil {
		return memory.DefaultFSStore(), ref
	}
	return b.memStore, ref
}

// hostMemory serves the memory of a sandboxed node on the launcher. What it
// sends has the known secrets back to their placeholders: the runner holds no
// guard to do it before its model reads them.
type hostMemory struct {
	tools []delegate.ToolDef
	load  func(context.Context) (memoryContext, error)
	asked atomic.Bool

	mu      sync.Mutex
	encoded string // the context being read, page by page
}

// hostMemoryOf is nil for a node without memory, and for one whose workspace
// its tenant did not write: the space is the tenant's (see Execute).
func (b *ClawBackend) hostMemoryOf(ctx context.Context, task delegate.Task) *hostMemory {
	if task.Memory == nil || !task.WorkspaceTrust.Trusted() {
		return nil
	}
	space, ref := b.memorySpace(ctx, task)
	screen := func(s string) string {
		if task.UnmaterializeSecrets != nil {
			s = task.UnmaterializeSecrets(s)
		}
		return task.ScreenedModelText(s)
	}
	h := &hostMemory{load: func(ctx context.Context) (memoryContext, error) {
		front, err := readMemoryContext(ctx, space, ref, task.Memory.Autoload)
		return memoryContext{Index: task.ScreenedModelText(front.Index), Autoload: task.ScreenedModelText(front.Autoload)}, redactedThrough(screen, err)
	}}
	for _, t := range memoryTools(ctx, space, ref, task.Memory) {
		h.tools = append(h.tools, delegate.ToolDef{Name: t.Name, Description: t.Description, InputSchema: t.InputSchema,
			Execute: func(ctx context.Context, input json.RawMessage) (string, error) {
				out, err := t.Execute(ctx, input)
				return screen(out), redactedThrough(screen, err)
			}})
	}
	return h
}

// contextPage returns the page of the encoded context that starts at from. The
// first one reads the store, and the next ones are cut from what it read.
func (h *hostMemory) contextPage(ctx context.Context, from int) (string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if from == 0 {
		front, err := h.load(ctx)
		if err != nil {
			return "", err
		}
		encoded, err := json.Marshal(front)
		if err != nil {
			return "", err
		}
		h.encoded = string(encoded)
	}
	if from < 0 || from > len(h.encoded) {
		return "", fmt.Errorf("the memory's context has no page at %d", from)
	}
	end := min(from+memoryContextPage, len(h.encoded))
	for end < len(h.encoded) && !utf8.RuneStart(h.encoded[end]) {
		end--
	}
	return h.encoded[from:end], nil
}

// serve adds the memory to what the launcher answers its runner. The tools go
// through the gates of any forwarded call: advertised, placed, permitted.
func (h *hostMemory) serve(task *delegate.Task) func(*delegate.MultiplexerHandler) {
	if h == nil {
		return func(*delegate.MultiplexerHandler) {}
	}
	task.ToolDefs = append(slices.Clone(task.ToolDefs), h.tools...)
	return func(handler *delegate.MultiplexerHandler) {
		next := handler.OnToolCall
		handler.OnToolCall = func(ctx context.Context, name string, input json.RawMessage) (string, error) {
			if name != memoryContextCall {
				return next(ctx, name, input)
			}
			h.asked.Store(true)
			var at memoryContextAt
			if err := json.Unmarshal(input, &at); err != nil {
				return "", fmt.Errorf("%s: decode args: %w", memoryContextCall, err)
			}
			return h.contextPage(ctx, at.From)
		}
	}
}
