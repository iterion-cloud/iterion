package secrets

import (
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
)

// Exercise the actual exchange functions down to the RoundTripper, including
// the request's transport replay contract. No endpoint leaves this process.
func TestOAuthOneSend(t *testing.T) {
	sealer, err := NewAESGCMSealer(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	for _, op := range []string{"code", string(OAuthKindClaudeCode), string(OAuthKindCodex)} {
		for _, status := range []int{0, 503, 302, 307, 308} {
			t.Run(op+"/"+strconv.Itoa(status), func(t *testing.T) {
				calls := 0
				hc := &http.Client{Transport: profileTransport(func(req *http.Request) (*http.Response, error) {
					calls++
					if calls > 1 {
						return nil, errors.New("second send")
					}
					if req.GetBody != nil || req.Body == nil || req.Method != http.MethodPost {
						t.Error("one-time request is replayable")
					}
					_ = req.Body.Close()
					if status == 0 {
						return nil, io.ErrUnexpectedEOF
					}
					return &http.Response{StatusCode: status, Header: http.Header{"Location": {"https://example.invalid/retry"}}, Body: io.NopCloser(strings.NewReader("")), Request: req}, nil
				})}
				var err error
				if op == "code" {
					_, err = ExchangeAnthropicCode(t.Context(), hc, "client", "code", "verifier", "", "state")
				} else {
					rec := OAuthRecord{ID: "test", Kind: OAuthKind(op), UserID: "owner"}
					payload := []byte(`{"claudeAiOauth":{"refreshToken":"fixture"}}`)
					if rec.Kind == OAuthKindCodex {
						payload = []byte(`{"tokens":{"refresh_token":"fixture"}}`)
					}
					rec.SealedPayload, err = SealOAuthPayload(sealer, rec.UserID, rec.Kind, payload)
					if err != nil {
						t.Fatal(err)
					}
					err = RefreshRecordOnce(t.Context(), sealer, &recordingUses{}, hc, "client", "client", &rec)
				}
				if err == nil || calls != 1 {
					t.Fatalf("exchange error=%t sends=%d", err != nil, calls)
				}
				if OAuthRefreshNotSent(err) {
					t.Fatal("attempted exchange classified as unsent")
				}
				if hc.CheckRedirect != nil {
					t.Fatal("mutated the shared client")
				}
			})
		}
	}
}
