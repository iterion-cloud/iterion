package connection

import (
	"errors"
	"strings"
	"testing"
)

func TestRunValueForgeTokenRefusal(t *testing.T) {
	token := "glpat-" + strings.Repeat("x9Y8", 5)
	err := RunValueForgeTokenRefusal(`launch var "note"`, "Authorization: Bearer "+token)
	if !errors.Is(err, ErrRunValueForgeToken) {
		t.Fatalf("err = %v, want ErrRunValueForgeToken", err)
	}
	for _, want := range []string{`launch var "note"`, "GitLab-issued token (glpat-…)", "embedded in the value"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal %q does not name %q", err, want)
		}
	}
	if strings.Contains(err.Error(), token) {
		t.Fatalf("refusal echoes the token: %q", err)
	}
	if err := RunValueForgeTokenRefusal(`launch var "note"`, "a plain note about ghp_ prefixes"); err != nil {
		t.Fatalf("a value with no token = %v, want nil", err)
	}
}
