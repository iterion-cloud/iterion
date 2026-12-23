package commands

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// retiredCommand matches a message that sends the user to a retired sign-in
// command: the token as a command (after a space, a quote or a backquote),
// not a path such as an OAuth URL's /login.
var retiredCommand = regexp.MustCompile("(^|[\\s\"'`(])/(login|logout|auth)\\b")

// No message of claw's sends the user to /login, /logout or /auth. claw
// carries no interactive login: iterion signs in and refreshes through
// pkg/secrets, so no claw command signs claw in on its own, under Claude
// Code's OAuth client, and a message naming one points at nothing.
func TestNothingInClawSendsTheUserToLogin(t *testing.T) {
	root := filepath.Join("..", "..") // pkg/claw
	anchor := filepath.Join(root, "internal", "commands", "workspace_commands.go")
	sawAnchor := false
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		if filepath.ToSlash(path) == filepath.ToSlash(anchor) {
			sawAnchor = true
		}
		src, err := os.ReadFile(path) // #nosec G304 -- walking pkg/claw's own source
		if err != nil {
			return err
		}
		if m := retiredCommand.FindString(string(src)); m != "" {
			t.Errorf("%s mentions %q, which claw does not serve: iterion's sign-in lives in pkg/secrets", path, strings.TrimSpace(m))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !sawAnchor {
		t.Fatalf("the walk from %s never reached %s: it is not looking at pkg/claw", root, anchor)
	}
}
