package connection

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/secrets"
)

// ForgeAdminToken is the opener of a connection's token for use: a pat
// connection holding a token the pasted-token policy refuses is not served,
// any other kind of connection is unaffected.
func TestForgeAdminToken_RefusesAStoredRefusedPAT(t *testing.T) {
	sealer, err := secrets.NewAESGCMSealer([]byte(strings.Repeat("k", 32)))
	if err != nil {
		t.Fatal(err)
	}
	seal := func(id string, cred ForgeCredential) []byte {
		b, err := SealForgeCredential(sealer, id, cred)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	const gho = "gho_16C7e42F292c6912E7710c838347Ae178B4a"
	for _, tc := range []struct {
		name    string
		conn    ForgeConnection
		refused bool
	}{
		{"pat gho", ForgeConnection{ID: "c1", Provider: ProviderGitHub, Kind: KindPAT, SealedPayload: seal("c1", ForgeCredential{PATToken: gho})}, true},
		{"pat ghp under forgejo", ForgeConnection{ID: "c2", Provider: ProviderForgejo, Kind: KindPAT, SealedPayload: seal("c2", ForgeCredential{PATToken: "ghp_x"})}, true},
		{"pat ghp under github", ForgeConnection{ID: "c3", Provider: ProviderGitHub, Kind: KindPAT, SealedPayload: seal("c3", ForgeCredential{PATToken: "ghp_x"})}, false},
		{"oauth gho", ForgeConnection{ID: "c4", Provider: ProviderGitHub, Kind: KindOAuthApp, SealedPayload: seal("c4", ForgeCredential{AccessToken: gho})}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			uses := &recordingUses{}
			tok, err := ForgeAdminToken(context.Background(), uses, sealer, tc.conn)
			if !tc.refused {
				if err != nil || tok == "" {
					t.Fatalf("got (%q, %v), want the token", tok, err)
				}
				if got := uses.recorded(); len(got) != 1 || got[0].ID != tc.conn.ID || got[0].Kind != secrets.CredentialForgeConn {
					t.Fatalf("a served token records its connection's use once, got %+v", got)
				}
				return
			}
			if got := uses.recorded(); len(got) != 0 {
				t.Fatalf("a refused token was recorded as used: %+v", got)
			}
			if !errors.Is(err, ErrStoredPATRefused) || tok != "" {
				t.Fatalf("got (%q, %v), want ErrStoredPATRefused", tok, err)
			}
			if !strings.Contains(err.Error(), "forge connection "+tc.conn.ID) || strings.Contains(err.Error(), "16C7e42F") {
				t.Fatalf("the refusal does not name the connection, or echoes the token: %v", err)
			}
		})
	}
}
