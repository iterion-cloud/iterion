package server

import (
	"bytes"
	"crypto/tls"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/internal/mfatest"
)

const inventoryPath = "/api/admin/mfa/inventory"

func TestFactorDeliveryAndInventory(t *testing.T) {
	a, b, admin, demote := platformReplicas(t)
	ctx := t.Context()
	now := time.Now()
	for _, s := range []*Server{a, b} {
		if err := s.authSvc.ArmRecords(ctx, now, map[string]bool{admin.UserID: true}); err != nil {
			t.Fatal(err)
		}
	}
	login, err := a.authSvc.Login(ctx, fixtureEmail, fixturePassword, "ua", "ip")
	if err != nil {
		t.Fatal(err)
	}
	access := login.AccessToken
	inventory := func(wantStatus, wantLen int) {
		t.Helper()
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, inventoryPath, nil)
		if access != "" {
			req.Header.Set("Authorization", "Bearer "+access)
		}
		w := httptest.NewRecorder()
		b.authMiddleware(b.mux).ServeHTTP(w, req)
		if w.Code != wantStatus {
			t.Errorf("inventory status %d, want %d", w.Code, wantStatus)
			return
		}
		if wantStatus != http.StatusOK {
			return
		}
		var data map[string][]map[string]any
		if json.Unmarshal(w.Body.Bytes(), &data) != nil || len(data) != 1 || data["factors"] == nil || len(data["factors"]) != wantLen || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatal("wrong inventory shape or counts")
		}
		for i, row := range data["factors"] {
			if len(row) != 4 || row["count"] != float64(1) || row["class"] != string(mfa.Symmetric) || row["method"] != []string{"recovery", "totp"}[i] || row["algorithm"] != []string{mfa.HMACSHA384, mfa.SHA512}[i] {
				t.Fatal("expected only sorted method, algorithm, class and count")
			}
		}
	}
	// Exercise the negotiated group on each leg using two actual TLS listeners.
	listener := func(group tls.CurveID) *httptest.Server {
		server := httptest.NewUnstartedServer(a.authMiddleware(a.mux))
		server.TLS = &tls.Config{MinVersion: tls.VersionTLS13, CurvePreferences: []tls.CurveID{group}}
		server.StartTLS()
		t.Cleanup(server.Close)
		server.Client().Transport.(*http.Transport).TLSClientConfig.CurvePreferences = []tls.CurveID{group}
		return server
	}
	hybrid := listener(tls.SecP384r1MLKEM1024)
	classical := listener(tls.CurveP384)
	post := func(server *httptest.Server, path string, body, answer any) {
		t.Helper()
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal("encode fixture")
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+path, bytes.NewReader(raw))
		if err != nil {
			t.Fatal("build fixture request")
		}
		req.Header.Set("Authorization", "Bearer "+access)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Forwarded-TLS-Group", "SecP384r1MLKEM1024")
		resp, err := server.Client().Do(req)
		if err != nil {
			t.Fatal("local TLS delivery failed")
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s status %d", path, resp.StatusCode)
		}
		if resp.TLS == nil || resp.TLS.CurveID != server.TLS.CurvePreferences[0] || resp.Header.Get("Cache-Control") != "no-store" {
			t.Fatal("wrong negotiated group or cache policy")
		}
		if json.NewDecoder(resp.Body).Decode(answer) != nil {
			t.Fatal("invalid factor response")
		}
	}
	var seed struct {
		mfa.Enrollment
		Warning string `json:"transport_warning"`
	}
	post(classical, "/api/me/mfa/totp/begin", struct{}{}, &seed)
	if seed.Warning == "" {
		t.Error("missing classical seed warning")
	}
	inventory(http.StatusOK, 0)
	var first, second struct {
		factorResponse
		Warning string `json:"transport_warning"`
	}
	post(hybrid, "/api/me/mfa/totp/finish", enrollFactorRequest{ID: seed.ID, Ticket: seed.Ticket, Code: mfatest.Code(t, seed.URI, time.Now())}, &first)
	if first.Warning != "" || len(first.Codes) == 0 || first.AccessToken == "" {
		t.Fatal("expected a replacement session and codes over hybrid TLS")
	}
	access = first.AccessToken
	owner, err := b.signer.Verify(access)
	if err != nil {
		t.Fatal("invalid replacement session")
	}
	verify := func(transport mfa.Transport) {
		t.Helper()
		rows, err := b.authSvc.ListFactors(ctx, owner)
		if err != nil || len(rows) != 2 {
			t.Fatal("incomplete factor list")
		}
		for _, row := range rows {
			if row.Method == mfa.KindTOTP && row.Transport != mfa.TransportClassical {
				t.Error("seed transport did not reflect the original handshake")
			}
			if row.Method == mfa.KindRecovery && row.Transport != transport {
				t.Error("batch transport did not reflect the issue handshake")
			}
		}
	}
	// A second replica can refuse the old root while the first answer
	// is still in transit. That refusal says nothing about the replacement
	// or its one-time delivery (see TestStudioPaneRefusedOldRoot).
	stale := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/auth/refresh", nil)
	stale.Header.Set("X-Iterion-Refresh", login.RefreshToken)
	refused := httptest.NewRecorder()
	b.handleRefresh(refused, stale)
	if refused.Code != http.StatusUnauthorized {
		t.Fatalf("previous root renewed after replacement, status %d", refused.Code)
	}
	if _, err := b.authSvc.CheckStanding(ctx, owner); err != nil {
		t.Fatal("replacement lost after old renewal refusal")
	}
	verify(mfa.TransportPQ)
	inventory(http.StatusOK, 2)
	post(classical, "/api/me/mfa/recovery", struct{}{}, &second)
	if second.Warning == "" || len(second.Codes) == 0 {
		t.Error("missing classical batch warning or codes")
	}
	verify(mfa.TransportClassical)
	inventory(http.StatusOK, 2)
	demote()
	inventory(http.StatusForbidden, 0)
	access = ""
	inventory(http.StatusUnauthorized, 0)
}

func TestFactorTransportRequiresDirectEvidence(t *testing.T) {
	s := &Server{cfg: Config{TrustedProxyCIDRs: []string{"192.0.2.0/24"}}}
	req := httptest.NewRequest(http.MethodPost, "/api/me/mfa/totp/begin", nil)
	req.Header.Set("X-Forwarded-TLS-Group", "SecP384r1MLKEM1024")
	req.RemoteAddr = "198.51.100.1:1234"
	check := func(want mfa.Transport) {
		t.Helper()
		if got := s.factorTransport(req); got != want {
			t.Fatalf("transport %s, want %s", got, want)
		}
	}
	check(mfa.TransportUnknown)
	req.TLS = &tls.ConnectionState{Version: tls.VersionTLS13, CurveID: tls.X25519MLKEM768}
	check(mfa.TransportUnknown)
	req.TLS.HandshakeComplete = true
	check(mfa.TransportPQ)
	req.TLS.CurveID = 0
	check(mfa.TransportUnknown)
	req.TLS.CurveID = tls.CurveP384
	check(mfa.TransportClassical)
	req.RemoteAddr = "192.0.2.9:4321"
	check(mfa.TransportUnknown)
	req.TLS.CurveID = tls.SecP384r1MLKEM1024
	check(mfa.TransportUnknown)
}

func TestFactorInventoryOpenAPI(t *testing.T) {
	doc, err := BuildOpenAPISpec()
	if err != nil {
		t.Fatal(err)
	}
	paths := doc["paths"].(map[string]any)
	for _, path := range []string{"/api/me/password", "/api/auth/password/change", "/api/auth/password/reset/confirm"} {
		post := paths[path].(map[string]any)["post"].(map[string]any)
		refusal := post["responses"].(map[string]any)["403"].(map[string]any)
		if refusal["content"] == nil {
			t.Errorf("missing challenge schema on %s", path)
		}
	}
	reset := paths["/api/admin/users/{id}/reset-password"].(map[string]any)["post"].(map[string]any)
	success, _ := reset["responses"].(map[string]any)["200"].(map[string]any)
	if success == nil || reset["parameters"] == nil {
		t.Fatal("missing administrator reset contract")
	}
	result := success["content"].(map[string]any)["application/json"].(map[string]any)["schema"].(map[string]any)
	if arms, _ := result["oneOf"].([]any); len(arms) != 2 || arms[1].(map[string]any)["$ref"] != "#/components/schemas/ActReceipt" {
		t.Fatal("reset delivery and receipt must be distinct")
	}
	item, ok := paths[inventoryPath].(map[string]any)
	if !ok {
		t.Fatal("missing administrative MFA inventory")
	}
	get := item["get"].(map[string]any)
	responses := get["responses"].(map[string]any)
	if responses["401"] == nil || responses["403"] == nil {
		t.Fatal("missing inventory refusals")
	}
	response := responses["200"].(map[string]any)
	schema := response["content"].(map[string]any)["application/json"].(map[string]any)["schema"].(map[string]any)
	if schema["$ref"] != "#/components/schemas/factorInventoryResponse" {
		t.Fatal("missing inventory response type")
	}
	schemas := doc["components"].(map[string]any)["schemas"].(map[string]any)
	fields := schemas["factorInventoryRow"].(map[string]any)["properties"].(map[string]any)
	if len(fields) != 4 || fields["method"] == nil || fields["algorithm"] == nil || fields["class"] == nil || fields["count"] == nil {
		t.Fatal("inventory schema should expose only aggregate counts")
	}
	for _, name := range []string{"beginFactorResponse", "factorResponse"} {
		if schemas[name].(map[string]any)["properties"].(map[string]any)["transport_warning"] == nil {
			t.Errorf("%s missing transport warning", name)
		}
	}
}
