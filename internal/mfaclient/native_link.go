package mfaclient

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"time"
)

// LinkTicket completes an independent sign-in with a linked identity.
// The caller exchanges the one-time desktop ticket with the same cloud.
// The original challenge stays in the anonymous POST body.
func (c *Challenge) LinkTicket(ctx context.Context, hc *http.Client, endpoint string, choice int, open func(string) error) (string, error) {
	answer, err := c.Answer(choice, "")
	if err != nil || answer["method"] != "link" || open == nil {
		return "", ErrChallenge
	}
	ctx, cancel := context.WithDeadline(ctx, c.ExpiresAt)
	defer cancel()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", errors.New("could not start a local SSO callback")
	}
	defer listener.Close()
	path := "/desktop-callback/" + rand.Text()
	redirect := "http://" + listener.Addr().String() + path
	ticket := make(chan string, 1)
	server := &http.Server{ReadHeaderTimeout: 10 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != path || r.Host != listener.Addr().String() {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Referrer-Policy", "no-referrer")
		val := r.URL.Query().Get("ticket")
		if r.URL.Query().Get("sso_error") != "" {
			val = ""
		}
		if val == "" {
			w.WriteHeader(http.StatusBadRequest)
		}
		_, _ = io.WriteString(w, "Return to Iterion to finish signing in.")
		select {
		case ticket <- val:
		default:
		}
	})}
	go func() { _ = server.Serve(listener) }()
	defer func() {
		finish, release := context.WithTimeout(context.Background(), 2*time.Second)
		defer release()
		_ = server.Shutdown(finish)
	}()
	payload, _ := json.Marshal(answer)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint+"?desktop=1&next="+url.QueryEscape(redirect), bytes.NewReader(payload))
	if err != nil {
		return "", ErrChallenge
	}
	Stamp(req)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.GetBody = nil
	direct := *hc
	direct.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := direct.Do(req)
	if err != nil {
		return "", errors.New("could not start SSO confirmation")
	}
	var body struct {
		URL string `json:"authorize_url"`
	}
	err = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&body)
	resp.Body.Close()
	link, urlErr := url.Parse(body.URL)
	if resp.StatusCode != http.StatusOK || err != nil || urlErr != nil || link.Scheme != "https" || link.Hostname() == "" || link.User != nil {
		return "", ErrChallenge
	}
	if err = open(body.URL); err != nil {
		return "", errors.New("could not open SSO confirmation in the browser")
	}
	select {
	case v := <-ticket:
		if v == "" {
			return "", ErrChallenge
		}
		return v, nil
	case <-ctx.Done():
		return "", ErrChallenge
	}
}
