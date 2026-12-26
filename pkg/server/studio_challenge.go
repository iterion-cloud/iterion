package server

import (
	"bytes"
	"encoding/json"
	"io/fs"
	"mime"
	"net/http"
	"strconv"
	"strings"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
)

func studioNavigation(r *http.Request) bool {
	mode, dest := r.Header.Get("Sec-Fetch-Mode"), r.Header.Get("Sec-Fetch-Dest")
	if r.Method != http.MethodGet || (mode != "" && mode != "navigate") || (dest != "" && dest != "document") {
		return false
	}
	for _, accept := range r.Header.Values("Accept") {
		for item := range strings.SplitSeq(accept, ",") {
			kind, params, err := mime.ParseMediaType(item)
			if err != nil || kind != "text/html" {
				continue
			}
			if raw, ok := params["q"]; ok {
				q, err := strconv.ParseFloat(raw, 64)
				if err != nil || !(q > 0 && q <= 1) {
					continue
				}
			}
			return true
		}
	}
	return false
}

// A top-level OIDC callback cannot return a fetch result to the SPA.
// Carry the already issued challenge only in this non-cacheable document.
// json.Marshal escapes HTML delimiters even inside a script data block.
func serveStudioChallenge(w http.ResponseWriter, assets fs.FS, prompt mfa.Prompt, next string) {
	serveChallengePage(w, assets, prompt, next, nil)
}

func serveChallengePage(w http.ResponseWriter, assets fs.FS, prompt mfa.Prompt, next string, step *auth.StepUpPrompt) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	shell, err := fs.ReadFile(assets, "static/index.html")
	payload, encodeErr := json.Marshal(struct {
		Challenge mfa.Prompt         `json:"challenge"`
		Next      string             `json:"next"`
		Step      *auth.StepUpPrompt `json:"step_up,omitempty"`
	}{prompt, next, step})
	before, after, ok := bytes.Cut(shell, []byte("<head>"))
	if err != nil || encodeErr != nil || !ok {
		httpError(w, http.StatusServiceUnavailable, "Studio is unavailable. Restart sign-in.")
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	var page bytes.Buffer
	page.Write(before)
	page.WriteString(`<head><script id="iterion-sign-in" type="application/json">`)
	page.Write(payload)
	page.WriteString("</script>")
	page.Write(after)
	_, _ = w.Write(page.Bytes())
}
