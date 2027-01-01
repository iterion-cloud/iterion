package server

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
	gatewayadmin "github.com/iterion-cloud/iterion/pkg/llmgateway/admin"
	"github.com/iterion-cloud/iterion/pkg/llmgateway/catalog"
	"github.com/iterion-cloud/iterion/pkg/llmgateway/ledger"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/secrets"
)

type provisionDirectory struct{ gatewayadmin.Directory }

func (provisionDirectory) Team(context.Context, string) (string, gatewayadmin.Status, error) {
	return "org", gatewayadmin.Active, nil
}

func (provisionDirectory) Org(context.Context, string) (gatewayadmin.Status, error) {
	return gatewayadmin.Active, nil
}

func provisionStores(t *testing.T) (*Server, *gatewayadmin.Admin) {
	t.Helper()
	a := &gatewayadmin.Admin{Directory: provisionDirectory{}, Catalog: catalog.NewMemory(), Ledger: ledger.NewMemory()}
	for _, h := range []ledger.HolderID{ledger.Org("org"), ledger.Team("team")} {
		if err := a.Ledger.Configure(t.Context(), h, 0, ledger.Settings{}); err != nil {
			t.Fatal(err)
		}
	}
	sealer, err := secrets.NewAESGCMSealer(bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{cfg: Config{LLMGateway: gatewayadmin.LinkForTest(a, nil)}, logger: iterlog.Nop(), sealer: sealer, apiKeys: secrets.NewMemoryApiKeyStore()}
	return s, a
}

func TestGatewayProvisionStore(t *testing.T) {
	s, a := provisionStores(t)
	ctx := teamTenantCtx(t.Context(), "team")
	issue := func() (string, string, error) {
		return s.provisionGatewayBot(ctx, "team", "org", "actor", "request", "service", "bot", "owner/repo", "model")
	}
	key, id, err := issue()
	if err != nil || key == "" || uuid.Validate(id) != nil {
		t.Fatalf("issue: key=%q credential=%q err=%v", key, id, err)
	}
	row, err := s.apiKeys.Get(ctx, id)
	if err != nil || row.TenantID != "team" || row.ScopeTeamID != "team" || row.ScopeUserID != "" || row.IsDefault || row.CreatedBy != "actor" || row.Name != "service" ||
		row.Provider != secrets.ProviderOpenAICompatible || row.BaseURL != "https://llm.example.org" || !slices.Equal(row.Bots, []string{"bot"}) || !slices.Equal(row.Repos, []string{"owner/repo"}) {
		t.Fatalf("wrong team credential: %v", err)
	}
	if _, err := s.apiKeys.Get(teamTenantCtx(ctx, "other"), id); !errors.Is(err, secrets.ErrApiKeyNotFound) {
		t.Fatalf("cross-team read: %v", err)
	}
	plain, err := secrets.OpenApiKey(s.sealer, row)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(plain)
	sum, ok := catalog.SecretDigest(string(plain))
	k, err := a.Catalog.KeyByDigest(ctx, sum)
	if !ok || err != nil || k.ID != key || k.Bot != "bot" || k.Team != "team" || k.Org != "org" || k.Member != "" || k.By != "actor" || k.Last4 != row.Last4 || row.Fingerprint != secrets.APIKeyFingerprint(row.Provider, string(plain), row.BaseURL) {
		t.Fatalf("stored credential does not match issuance: %v", err)
	}
	h := ledger.Key(key)
	holders, err := a.Ledger.Holders(ctx, []ledger.HolderID{h})
	if err != nil || !slices.Equal(holders[h].Models, []string{"model"}) {
		t.Fatalf("wrong model budget: %v", err)
	}
	if again, cred, err := issue(); err != nil || again != key || cred != id {
		t.Fatalf("lost answer: %q %q %v", again, cred, err)
	}
	for _, fields := range [][5]string{
		{"other", "service", "bot", "owner/repo", "model"},
		{"actor", "renamed", "bot", "owner/repo", "model"},
		{"actor", "service", "other", "owner/repo", "model"},
		{"actor", "service", "bot", "owner/other", "model"},
		{"actor", "service", "bot", "owner/repo", "other"},
	} {
		if a, b, err := s.provisionGatewayBot(ctx, "team", "org", fields[0], "request", fields[1], fields[2], fields[3], fields[4]); !errors.Is(err, gatewayadmin.ErrExists) || a != "" || b != "" {
			t.Fatalf("accepted changed request %v: %q %q %v", fields, a, b, err)
		}
	}
	if _, _, err := a.RotateKey(ctx, key, k.Rev, 0); err != nil {
		t.Fatal(err)
	}
	if _, _, err := issue(); !errors.Is(err, gatewayadmin.ErrExists) {
		t.Fatalf("acknowledged stale credential: %v", err)
	}
}

// Hold the winning write between databases. The other replica must neither
// claim success without a row nor revoke a key its peer is about to store.
type provisionPendingWrite struct {
	catalog.Store
	started, resume chan struct{}
}

func (p provisionPendingWrite) PutKey(ctx context.Context, k catalog.Key) error {
	if err := p.Store.PutKey(ctx, k); err != nil {
		return err
	}
	close(p.started)
	<-p.resume
	return nil
}

func TestGatewayProvisionStoreConcurrent(t *testing.T) {
	s, a := provisionStores(t)
	ctx := t.Context()
	p := provisionPendingWrite{a.Catalog, make(chan struct{}), make(chan struct{})}
	a.Catalog = p
	peer := &Server{cfg: s.cfg, sealer: s.sealer, apiKeys: s.apiKeys, logger: iterlog.Nop()}
	issue := func(server *Server) error {
		_, _, err := server.provisionGatewayBot(ctx, "team", "org", "actor", "request", "service", "bot", "owner/repo", "model")
		return err
	}
	done := make(chan error, 1)
	go func() { done <- issue(s) }()
	select {
	case err := <-done:
		t.Fatalf("no pending write: %v", err)
	case <-p.started:
	}
	if err := issue(peer); !errors.Is(err, gatewayadmin.ErrExists) {
		t.Errorf("incomplete pair: %v", err)
	}
	k, err := a.Catalog.KeyByRequest(ctx, "team", "request")
	close(p.resume)
	if writeErr := <-done; writeErr != nil || err != nil || k.ID == "" {
		t.Fatalf("pending issuance: %v, %v", writeErr, err)
	}
	if err := issue(peer); err != nil {
		t.Fatalf("second replica: %v", err)
	}
	if count, err := peer.apiKeys.CountByTeam(teamTenantCtx(ctx, "team"), "team"); err != nil || count != 1 {
		t.Fatalf("stored %d credentials: %v", count, err)
	}
}

// Capture the pending row. Returning an error rolls back the memory transaction;
// publish the row separately to model a commit whose acknowledgement was lost.
type provisionLostAck struct {
	secrets.ApiKeyStore
	pending secrets.ApiKey
}

func (s *provisionLostAck) Create(_ context.Context, row secrets.ApiKey) error {
	s.pending = row
	return credentialtx.ErrNotDurable
}

func TestGatewayProvisionStoreLostAck(t *testing.T) {
	s, a := provisionStores(t)
	ctx := t.Context()
	ack := &provisionLostAck{ApiKeyStore: s.apiKeys}
	s.apiKeys = ack
	issue := func() (string, string, error) {
		return s.provisionGatewayBot(ctx, "team", "org", "actor", "request", "service", "bot", "owner/repo", "model")
	}
	key, id, err := issue()
	if !errors.Is(err, credentialtx.ErrNotDurable) || key == "" || id != "" {
		t.Fatalf("expected uncertain outcome without credential ID, got %q %q %v", key, id, err)
	}
	if err := ack.ApiKeyStore.Create(teamTenantCtx(ctx, "team"), ack.pending); err != nil {
		t.Fatal(err)
	}
	replayed, stored, err := issue()
	if err != nil || replayed != key || stored == "" {
		t.Fatalf("replay did not recover the committed pair: %q %q %v", replayed, stored, err)
	}
	row, err := s.apiKeys.Get(teamTenantCtx(ctx, "team"), stored)
	if err != nil || row.ID != stored {
		t.Fatalf("replayed credential missing: %v", err)
	}
	k, err := a.Catalog.KeyByRequest(ctx, "team", "request")
	if err != nil || k.ID != key || k.Revoked != nil {
		t.Fatalf("original issuance not active: %v", err)
	}
}

type provisionWriteFailure struct {
	secrets.ApiKeyStore
	err error
}

func (f provisionWriteFailure) Create(context.Context, secrets.ApiKey) error { return f.err }

func TestGatewayProvisionStoreFailure(t *testing.T) {
	for _, tc := range []struct {
		name    string
		failure error
		revoke  bool
	}{
		{"rejected", errors.New("test write refused"), true},
		{"uncertain", credentialtx.ErrNotDurable, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, a := provisionStores(t)
			ctx := t.Context()
			s.apiKeys = provisionWriteFailure{s.apiKeys, tc.failure}
			issue := func() (string, string, error) {
				return s.provisionGatewayBot(ctx, "team", "org", "actor", "request", "service", "bot", "owner/repo", "model")
			}
			key, id, err := issue()
			if err == nil || key == "" || id != "" || errors.Is(err, credentialtx.ErrNotDurable) == tc.revoke {
				t.Fatalf("outcome: %q %q %v", key, id, err)
			}
			k, err := a.Catalog.KeyByRequest(ctx, "team", "request")
			if err != nil || k.ID != key || (k.Revoked != nil) != tc.revoke {
				t.Fatalf("compensation: revoked=%t err=%v", k.Revoked != nil, err)
			}
			s.apiKeys = secrets.NewMemoryApiKeyStore()
			if _, id, err := issue(); !errors.Is(err, gatewayadmin.ErrExists) || id != "" {
				t.Fatalf("retried incomplete pair: %q %v", id, err)
			}
			current, err := a.Catalog.KeyByRequest(ctx, "team", "request")
			if err != nil || current.ID != key || current.Rev != k.Rev {
				t.Fatalf("retry changed issuance: %v", err)
			}
		})
	}
}
