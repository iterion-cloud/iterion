package mcp

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/iterion-cloud/iterion/pkg/store"
)

const (
	// DefaultCacheTTL is the default time-to-live for cached tool discovery.
	DefaultCacheTTL = 1 * time.Hour
	// EnvCacheTTL controls the cache TTL. Set to "0" to disable caching.
	EnvCacheTTL = "ITERION_MCP_CACHE_TTL"
)

// ToolCache provides persistent caching of MCP tool discovery results.
// Cache files are stored as JSON in a subdirectory, keyed by server name
// and a hash of the server configuration.
type ToolCache struct {
	dir string
	ttl time.Duration
}

// Store the schema as text. Marshalling a RawMessage into the cache would
// compact whitespace and escape HTML, changing the next discovery.
type cachedTool struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Schema      string `json:"schema,omitempty"`
}

type cachedTools struct {
	Tools    []cachedTool `json:"raw_tools"`
	CachedAt time.Time    `json:"cached_at"`
}

// NewToolCache creates a cache that stores tool schemas under dir/mcp-cache/.
func NewToolCache(dir string, ttl time.Duration) *ToolCache {
	return &ToolCache{dir: dir, ttl: ttl}
}

// WithToolCache sets the tool discovery cache on the manager.
func WithToolCache(cache *ToolCache) ManagerOption {
	return func(m *Manager) { m.cache = cache }
}

// Get returns cached tool info for the given server if available and fresh.
// The config hash is encoded in the filename, so a config change automatically
// maps to a different (nonexistent) cache file.
func (c *ToolCache) Get(serverName string, cfg *ServerConfig) ([]ToolInfo, bool) {
	path := c.cacheFile(serverName, cfg)
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, false
	}
	var cached cachedTools
	if err := json.Unmarshal(data, &cached); err != nil {
		return nil, false
	}
	// Older discoveries may already have rounded a bound or invented null.
	if cached.Tools == nil || time.Since(cached.CachedAt) > c.ttl {
		return nil, false
	}
	tools := make([]ToolInfo, len(cached.Tools))
	for i, t := range cached.Tools {
		tools[i] = ToolInfo{Name: t.Name, Description: t.Description}
		if t.Schema != "" {
			if !json.Valid([]byte(t.Schema)) {
				return nil, false
			}
			tools[i].InputSchema = json.RawMessage(t.Schema)
		}
	}
	return tools, true
}

// Set persists tool info for the given server.
func (c *ToolCache) Set(serverName string, cfg *ServerConfig, tools []ToolInfo) error {
	path := c.cacheFile(serverName, cfg)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	cached := cachedTools{
		Tools:    make([]cachedTool, len(tools)),
		CachedAt: time.Now(),
	}
	for i, t := range tools {
		if len(t.InputSchema) > 0 && !json.Valid(t.InputSchema) {
			return fmt.Errorf("mcp: invalid input schema at tool index %d", i)
		}
		cached.Tools[i] = cachedTool{Name: t.Name, Description: t.Description, Schema: string(t.InputSchema)}
	}
	data, err := json.Marshal(cached)
	if err != nil {
		return err
	}
	// Atomic write (temp file + rename) so a concurrent reader/process never
	// observes a half-written cache file.
	return store.WriteFileAtomic(path, data, 0o644)
}

func (c *ToolCache) cacheFile(serverName string, cfg *ServerConfig) string {
	hash := configHash(cfg)
	// Sanitize serverName: it can come from less-trusted MCP config and is used
	// as a filename component, so a name containing "/" or ".." would write the
	// cache outside c.dir/mcp-cache. The configHash already guarantees
	// uniqueness; the name is only a human-readable prefix.
	return filepath.Join(c.dir, "mcp-cache", fmt.Sprintf("%s-%s.json", sanitizeCacheName(serverName), hash))
}

// sanitizeCacheName maps a server name to a safe filename prefix: only
// alphanumerics, dot, underscore and dash survive; everything else (path
// separators included) becomes '_'. The "%s-%s.json" format means the result
// is never exactly "." or "..".
func sanitizeCacheName(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'A' && r <= 'Z', r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '.', r == '_', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 {
		return "server"
	}
	return b.String()
}

// configHash produces a deterministic short hash of a ServerConfig.
func configHash(cfg *ServerConfig) string {
	h := sha256.New()
	data, _ := json.Marshal(cfg)
	h.Write(data)
	return fmt.Sprintf("%x", h.Sum(nil))[:16]
}

// ResolveCacheTTL reads the cache TTL from environment. Returns 0 to disable.
func ResolveCacheTTL() time.Duration {
	val := strings.TrimSpace(os.Getenv(EnvCacheTTL))
	if val == "0" || strings.EqualFold(val, "false") {
		return 0
	}
	if val != "" {
		if d, err := time.ParseDuration(val); err == nil {
			return d
		}
	}
	return DefaultCacheTTL
}
