package mfaclient

import (
	"encoding/json"
	"errors"
	"testing"
	"time"
)

func TestChallengeStepUp(t *testing.T) {
	for _, tc := range []string{"valid", "other act", "anonymous", "expired", "missing ticket", "ineligible", "link only"} {
		t.Run(tc, func(t *testing.T) {
			c := Challenge{
				Ticket: "fixture", ExpiresAt: time.Now().Add(time.Hour),
				Methods: []string{"link", "recovery"},
				Factors: []Factor{{Kind: "link", ID: "first"}, {Kind: "recovery", ID: "second"}},
			}
			id, code := "original", "step_up_required"
			switch tc {
			case "other act":
				id = "other"
			case "anonymous":
				code = "mfa_required"
			case "expired":
				c.ExpiresAt = time.Now().Add(-time.Minute)
			case "missing ticket":
				c.Ticket = ""
			case "ineligible":
				c.Methods = []string{"link"}
			case "link only":
				c.Factors = c.Factors[:1]
			}
			body, err := json.Marshal(map[string]any{"act_id": id, "error_code": code, "challenge": c})
			if err != nil {
				t.Fatal("cannot make challenge")
			}
			prompt, err := StepUp(body, "original")
			if tc != "valid" {
				if prompt != nil || !errors.Is(err, ErrChallenge) {
					t.Fatal("unexpected step-up prompt")
				}
				return
			}
			if err != nil || len(prompt.Factors) != 1 || prompt.Factors[0].ID != "second" {
				t.Fatal("missing eligible local method")
			}
			if _, err := prompt.Answer(1, "example"); !errors.Is(err, ErrChallenge) {
				t.Fatal("accepted unavailable choice")
			}
			prompt.ExpiresAt = time.Now().Add(-time.Minute)
			if _, err := prompt.Answer(0, "example"); !errors.Is(err, ErrChallenge) {
				t.Fatal("accepted expired answer")
			}
		})
	}
}
