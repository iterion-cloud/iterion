package server

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/knowledge"
)

// A link to A must select A's document even if the browser is active in B
// and B has a document at the very same path. The selection is per request.
func TestMemoryDocumentExplicitTeam(t *testing.T) {
	srv, ts := memoryRungFixture(t)
	ctx := t.Context()
	for _, user := range []string{"u-viewer-a", "u-member-b"} {
		if err := srv.authStore().UpsertOrgMembership(ctx, identity.OrgMembership{
			UserID: user, OrgID: "org-1", Role: identity.OrgRoleMember,
		}); err != nil {
			t.Fatal(err)
		}
	}
	// Both users work in B. Only the first has viewer access to A.
	if err := srv.authStore().UpsertMembership(ctx, identity.Membership{
		UserID: "u-viewer-a", TeamID: "tenant-B", Role: identity.RoleMember,
	}); err != nil {
		t.Fatal(err)
	}
	for _, team := range []string{"tenant-A", "tenant-B"} {
		if _, err := srv.memoryStore().WriteDocument(ctx, memorySpaceRef(team, "notes"), knowledge.DocumentInput{
			Path: "index.md", Content: []byte("# " + team), UpdatedBy: "u-both",
		}); err != nil {
			t.Fatal(err)
		}
	}

	const path = "/api/memory/doc?visibility=org&name=notes&path=index.md"
	check := func(access, team string, status int, want string) {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.AddCookie(&http.Cookie{Name: srv.authCookieWriteName(authCookieName), Value: access})
		if team != "" {
			req.Header.Set(tenantScopeHeader, team)
		}
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != status {
			t.Fatalf("scope %q: HTTP %d, want %d", team, resp.StatusCode, status)
		}
		if status == http.StatusOK && string(body) != want {
			t.Fatalf("scope %q: wrong team document", team)
		}
		if status == http.StatusForbidden && strings.Contains(string(body), "# tenant-") {
			t.Fatal("refusal included document content")
		}
	}

	reader := liveBearer(t, srv, caller("u-viewer-a", "tenant-B"))
	check(reader, "", http.StatusOK, "# tenant-B")
	check(reader, "tenant-A", http.StatusOK, "# tenant-A")
	check(reader, "", http.StatusOK, "# tenant-B")

	// A configuration editor can read memory in their current team (ADR-078).
	editor := liveBearer(t, srv, roleGateCaller("u-configed-a", "tenant-A", identity.RoleConfigEditor))
	check(editor, "tenant-A", http.StatusOK, "# tenant-A")

	other := liveBearer(t, srv, caller("u-member-b", "tenant-B"))
	check(other, "", http.StatusOK, "# tenant-B")
	check(other, "tenant-A", http.StatusForbidden, "")
}
