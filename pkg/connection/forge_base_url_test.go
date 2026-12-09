package connection

import (
	"errors"
	"strings"
	"testing"
)

func TestParseForgeBaseURL(t *testing.T) {
	for _, tc := range []struct {
		raw, want, refusal string
	}{
		{"", "https://gitlab.com", ""},
		{"gitlab.example.com", "https://gitlab.example.com", ""},
		{"https://gitlab.example.com/", "https://gitlab.example.com", ""},
		{"https://git.example.com/gitlab/", "https://git.example.com/gitlab", ""},
		{"http://127.0.0.1:8080", "http://127.0.0.1:8080", ""},
		{"https://user:pw@gitlab.example.com", "", "must not carry credentials"},
		{"https://user@gitlab.example.com", "", "must not carry credentials"},
		{"https://@gitlab.example.com", "", "must not carry credentials"},
		{"https://api.github.com/user?", "", "must not carry a query"},
		{"https://gitlab.example.com/?private_token=x", "", "must not carry a query"},
		{"https://gitlab.example.com#", "", "must not carry a fragment"},
		{"https://gitlab.example.com/#x", "", "must not carry a fragment"},
		{"ftp://gitlab.example.com", "", "must be an http(s) URL"},
		{"https://", "", "has no host"},
		{"https:///gitlab", "", "has no host"},
	} {
		t.Run(tc.raw, func(t *testing.T) {
			got, err := ParseForgeBaseURL(ProviderGitLab, tc.raw)
			if tc.refusal == "" {
				if err != nil || got != tc.want {
					t.Fatalf("got (%q, %v), want %q", got, err, tc.want)
				}
				return
			}
			if err == nil {
				t.Fatalf("admitted as %q, want a refusal saying %q", got, tc.refusal)
			}
			if !errors.Is(err, ErrInvalidForgeBaseURL) || !strings.Contains(err.Error(), tc.refusal) || !strings.Contains(err.Error(), "forge_base_url") {
				t.Fatalf("refusal %q: want ErrInvalidForgeBaseURL naming forge_base_url and %q", err, tc.refusal)
			}
			if strings.Contains(err.Error(), "pw") || strings.Contains(err.Error(), "private_token") {
				t.Fatalf("the refusal echoes the value: %v", err)
			}
		})
	}
}
