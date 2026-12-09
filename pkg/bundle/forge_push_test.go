package bundle

import "testing"

// forge.push takes the four allowance words; anything but none pushes to
// the repository and so needs token_scopes.repository at write. Absent
// reads none.
func TestLoadManifest_ForgePush(t *testing.T) {
	for _, mode := range []string{ForgePushBranches, ForgePushPRHead, ForgePushStateRef} {
		body := "name: p\nschema_version: 1\nforge:\n  push: " + mode + "\n  token_scopes:\n    repository: write\n"
		m, err := LoadManifest(writeManifestForTest(t, body))
		if err != nil {
			t.Fatalf("forge.push %s with repository write: %v", mode, err)
		}
		if got := m.Forge.PushMode(); got != mode {
			t.Fatalf("PushMode() = %q, want %q", got, mode)
		}
	}
	if m, err := LoadManifest(writeManifestForTest(t, "name: p\nschema_version: 1\nforge:\n  push: none\n")); err != nil || m.Forge.PushMode() != ForgePushNone {
		t.Fatalf("forge.push none without any scope: %v", err)
	}
	if m, err := LoadManifest(writeManifestForTest(t, "name: p\nschema_version: 1\n")); err != nil || m.Forge.PushMode() != ForgePushNone {
		t.Fatalf("a manifest with no forge block reads push %q (%v), want none", m.Forge.PushMode(), err)
	}

	_, err := LoadManifest(writeManifestForTest(t, "name: p\nschema_version: 1\nforge:\n  push: everything\n  token_scopes:\n    repository: write\n"))
	errContains(t, err, `forge.push: unknown value "everything"`)

	for name, scopes := range map[string]string{
		"no scope":        "",
		"repository read": "\n  token_scopes:\n    repository: read\n",
		"another scope":   "\n  token_scopes:\n    pull_requests: write\n",
	} {
		_, err := LoadManifest(writeManifestForTest(t, "name: p\nschema_version: 1\nforge:\n  push: branches"+scopes+"\n"))
		if err == nil {
			t.Fatalf("%s: forge.push branches was accepted without token_scopes.repository write", name)
		}
		errContains(t, err, "needs token_scopes.repository: write")
	}
}
