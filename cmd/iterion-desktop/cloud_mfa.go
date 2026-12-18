package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/iterion-cloud/iterion/internal/mfaclient"
)

// CloudSignIn is the complete Wails response. No ticket, refresh cookie or
// access credential crosses this boundary. In particular a pending challenge
// has neither a project nor a user.
type CloudSignIn struct {
	Project   *Project          `json:"project,omitempty"`
	User      *cloudUserSummary `json:"user,omitempty"`
	Challenge *CloudMFAPrompt   `json:"challenge,omitempty"`
}

type CloudMFAPrompt struct {
	ID      string             `json:"id"`
	Factors []mfaclient.Factor `json:"factors"`
}

type pendingCloudSignIn struct {
	baseURL     string
	connection  string
	challenge   *mfaclient.Challenge
	verifying   bool
	stopBrowser context.CancelFunc
}

// An explicit transient refusal of a challenge answer can be retried
// once. Rebuild the original body under the same id. Never infer that
// verification succeeded from an act receipt without a session.
func sendCloudProof(hc *http.Client, req *http.Request, canRetry bool) (*http.Response, []byte, error) {
	for {
		resp, err := hc.Do(req)
		if err != nil {
			return nil, nil, err
		}
		data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		if err != nil {
			return nil, nil, err
		}
		var refusal struct {
			ErrorCode string `json:"error_code"`
		}
		if !canRetry || resp.StatusCode != http.StatusServiceUnavailable || req.GetBody == nil || json.Unmarshal(data, &refusal) != nil ||
			(refusal.ErrorCode != "credential_not_durable" && refusal.ErrorCode != "password_hashing_busy") {
			return resp, data, nil
		}
		canRetry = false
		req = req.Clone(req.Context())
		req.Body, err = req.GetBody()
		if err != nil {
			return nil, nil, err
		}
	}
}

// Pending sign-ins are in memory alone and separate from every live jar. Each
// handle is scoped to the cloud and connection that began the exchange.
type cloudChallenges struct {
	mu      sync.Mutex
	pending map[string]*pendingCloudSignIn
}

func (s *cloudChallenges) offer(baseURL, connection string, c *mfaclient.Challenge) *CloudSignIn {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pending == nil {
		s.pending = make(map[string]*pendingCloudSignIn)
	}
	for key, p := range s.pending {
		if !time.Now().Before(p.challenge.ExpiresAt) || p.baseURL == baseURL && p.connection == connection {
			s.removeLocked(key)
		}
	}
	id := rand.Text()
	s.pending[id] = &pendingCloudSignIn{baseURL: baseURL, connection: connection, challenge: c}
	return &CloudSignIn{Challenge: &CloudMFAPrompt{ID: id, Factors: slices.Clone(c.Factors)}}
}

func (s *cloudChallenges) claim(id string) (*pendingCloudSignIn, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.pending[id]
	if p == nil || p.verifying || !time.Now().Before(p.challenge.ExpiresAt) {
		return nil, mfaclient.ErrChallenge
	}
	p.verifying = true
	return p, nil
}

// Change the local handle as well as the ticket. An outstanding cancel
// or a second answer for the first challenge cannot finish its successor.
func (s *cloudChallenges) advance(id string, next *mfaclient.Challenge) (*CloudSignIn, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	previous := s.pending[id]
	if previous == nil || !previous.verifying || next == nil || next.Ticket == previous.challenge.Ticket || next.ExpiresAt.After(previous.challenge.ExpiresAt) {
		return nil, mfaclient.ErrChallenge
	}
	s.removeLocked(id)
	id = rand.Text()
	s.pending[id] = &pendingCloudSignIn{baseURL: previous.baseURL, connection: previous.connection, challenge: next}
	return &CloudSignIn{Challenge: &CloudMFAPrompt{ID: id, Factors: slices.Clone(next.Factors)}}, nil
}

func (s *cloudChallenges) removeLocked(id string) {
	if p := s.pending[id]; p != nil && p.stopBrowser != nil {
		p.stopBrowser()
	}
	delete(s.pending, id)
}

func (s *cloudChallenges) remove(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.pending[id]
	s.removeLocked(id)
	return ok
}

func (s *cloudChallenges) forget(connection string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for key, p := range s.pending {
		if p.connection == connection {
			s.removeLocked(key)
		}
	}
}

func (s *cloudChallenges) verify(ctx context.Context, hc *http.Client, id string, choice int, code string, open func(string) error) (cloudAuthResult, error) {
	// Cancel closes the browser listener. An exchange that already returned a
	// session still follows VerifyCloudMFA's normal cleanup for late results.
	wait, stop := context.WithCancel(ctx)
	defer stop()
	s.mu.Lock()
	p := s.pending[id]
	if p == nil || !p.verifying || p.stopBrowser != nil {
		s.mu.Unlock()
		return cloudAuthResult{}, mfaclient.ErrChallenge
	}
	p.stopBrowser = stop
	s.mu.Unlock()

	body, err := p.challenge.Answer(choice, code)
	if err != nil {
		return cloudAuthResult{}, err
	}
	var res cloudAuthResult
	if body["method"] == "link" {
		endpoint, endpointErr := cloudEndpoint(p.baseURL, mfaclient.VerifyPath)
		if endpointErr != nil {
			return cloudAuthResult{}, mfaclient.ErrChallenge
		}
		ticket, linkErr := p.challenge.LinkTicket(wait, hc, endpoint, choice, open)
		if linkErr != nil {
			return cloudAuthResult{}, linkErr
		}
		if wait.Err() != nil {
			return cloudAuthResult{}, mfaclient.ErrChallenge
		}
		res, err = cloudDesktopExchange(ctx, hc, p.baseURL, ticket)
	} else {
		res, err = cloudAuthCall(ctx, hc, http.MethodPost, p.baseURL, mfaclient.VerifyPath, body, nil)
	}
	if err != nil {
		return cloudAuthResult{}, errors.New("verification failed; sign in again")
	}
	return res, nil
}
