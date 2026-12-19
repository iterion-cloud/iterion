package acp

import (
	"context"
	"encoding/json"
	"strings"
)

// SetTitle uses the separately advertised session.title extension. On agents
// that generate a title with an auxiliary model this must finish before the
// first prompt. A successful response alone does not certify their accounting.
func (c *Client) SetTitle(ctx context.Context, id, title string) error {
	if strings.TrimSpace(title) == "" {
		return ErrProtocol
	}
	c.mu.Lock()
	var capabilities Entity
	s := c.sessions[id]
	enabled := c.initialized && s != nil && !s.resuming &&
		json.Unmarshal(c.info.Capabilities["session"], &capabilities) == nil &&
		capabilityObject(capabilities["title"])
	c.mu.Unlock()
	if !enabled {
		return ErrUnsupported
	}
	var reply struct {
		Title string `json:"title"`
	}
	if err := c.conn.Call(ctx, "session/set_title", map[string]string{"sessionId": id, "title": title}, &reply); err != nil {
		return err
	}
	if reply.Title != title {
		return ErrProtocol
	}
	return nil
}
