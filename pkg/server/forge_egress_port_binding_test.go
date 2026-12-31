package server

import (
	"testing"

	"github.com/iterion-cloud/iterion/pkg/forge"
)

// A forge served on a custom port is narrowed by its host: the exact host
// rule refuses a host:port entry at the binding write, so the host is all a
// binding can name, and the narrowing compares hosts — never wider than host equality (a parent domain,
// a subdomain or another host leaves no origin), and the port stays the
// credential's own.
func TestNarrowToHostsMatchesACustomPortForgeByItsHost(t *testing.T) {
	conn := forge.Connection{ID: "c", TenantID: "t", Provider: forge.ProviderGitLab, Kind: forge.KindPAT, ForgeBaseURL: "https://gitlab.corp:8443"}
	cred := forgeCredentialForConnection(conn, "tok", false)
	for _, hosts := range [][]string{{"gitlab.corp"}, {"GitLab.Corp."}, {"other.example", "gitlab.corp"}} {
		narrowed := cred.narrowToHosts(hosts, "the bot binding's allowed_hosts")
		if err := narrowed.permits("https://gitlab.corp:8443/acme/widgets.git", false); err != nil {
			t.Fatalf("binding hosts %v leave the forge on gitlab.corp:8443 no origin: %v", hosts, err)
		}
		if err := narrowed.permits("https://gitlab.corp/acme/widgets.git", false); err == nil {
			t.Fatalf("binding hosts %v widened the credential to gitlab.corp's default port", hosts)
		}
	}
	for _, hosts := range [][]string{{"corp"}, {"api.gitlab.corp"}, {"other.example"}} {
		narrowed := cred.narrowToHosts(hosts, "the bot binding's allowed_hosts")
		if err := narrowed.permits("https://gitlab.corp:8443/acme/widgets.git", false); err == nil {
			t.Fatalf("binding hosts %v kept the forge on gitlab.corp:8443: the narrowing is wider than host equality", hosts)
		}
	}
}
