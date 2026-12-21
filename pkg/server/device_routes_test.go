package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func deviceCookieSet(w *httptest.ResponseRecorder) *http.Cookie {
	for _, c := range w.Result().Cookies() {
		if c.Name == deviceCookieName {
			return c
		}
	}
	return nil
}

// A full sign-in that proves a held factor remembers its device when the
// policy sets a duration; a challenge-less on_risk sign-in never does.
func TestRememberDeviceCookieIssuance(t *testing.T) {
	policyWitness(t, "device-cookie", func(f *policyFixture) {
		f.put(policyPlatform, `{"remember_seconds":3600}`)
		answers := f.enroll(false)
		f.arm()
		// Let the authenticator step advance past the enrolment code.
		time.Sleep(31 * time.Second)
		login := f.do(f.a, "", "POST", "/api/auth/login",
			`{"email":"`+policyMemberEmail+`","password":"`+fixturePassword+`"}`, 403, "Content-Type", "application/json")
		var challenge struct {
			Challenge struct {
				Ticket  string `json:"ticket"`
				Factors []struct {
					ID string `json:"id"`
				} `json:"factors"`
			} `json:"challenge"`
		}
		if err := json.Unmarshal(login.Body.Bytes(), &challenge); err != nil || challenge.Challenge.Ticket == "" || len(challenge.Challenge.Factors) == 0 {
			f.Fatalf("challenge: %s", login.Body.String())
		}
		verify := f.do(f.a, "", "POST", "/api/auth/mfa/verify",
			`{"ticket":"`+challenge.Challenge.Ticket+`","method":"totp","factor_id":"`+challenge.Challenge.Factors[0].ID+`","code":"`+answers.totp()+`"}`,
			200, "Content-Type", "application/json")
		cookie := deviceCookieSet(verify)
		if cookie == nil || cookie.Value == "" || !cookie.HttpOnly || cookie.SameSite != http.SameSiteLaxMode || cookie.Path != "/" {
			f.Fatalf("remember-device cookie missing or weak: %+v", cookie)
		}
		if strings.Contains(verify.Body.String(), cookie.Value) {
			f.Fatal("response body repeated the device token")
		}
		// The same account under on_risk with no signal skips the challenge:
		// no strong proof was verified, so no device is remembered.
		f.put(policyPlatform, `{"remember_seconds":3600,"mode":"on_risk"}`)
		skipped := f.do(f.a, "", "POST", "/api/auth/login",
			`{"email":"`+policyMemberEmail+`","password":"`+fixturePassword+`"}`, 200, "Content-Type", "application/json")
		if c := deviceCookieSet(skipped); c != nil {
			f.Fatalf("on_risk skip remembered a device: %+v", c)
		}
	})
}

// Remembered devices are listed and revoked for their own account only:
// another account's delete is a no-op, and the public list never carries
// the cookie token.
func TestRememberedDevicesRoutes(t *testing.T) {
	policyWitness(t, "device-routes", func(f *policyFixture) {
		f.enroll(false)
		now := time.Now().UTC()
		if _, err := f.a.authSvc.IssueRememberedDevice(f.Context(), f.member.User.ID, "secret-device-token", "10.0.0.7", "fixture-agent", now, time.Hour); err != nil {
			f.Fatalf("issue device: %v", err)
		}
		w := f.do(f.a, f.member.AccessToken, "GET", "/api/me/devices", "", 200)
		if strings.Contains(w.Body.String(), "secret-device-token") {
			f.Fatal("device list disclosed the cookie token")
		}
		var listed struct {
			Devices []struct {
				ID string `json:"id"`
			} `json:"devices"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &listed); err != nil || len(listed.Devices) != 1 || listed.Devices[0].ID == "" {
			f.Fatalf("listed devices: %s", w.Body.String())
		}
		id := listed.Devices[0].ID
		// Another account cannot revoke this account's device.
		f.do(f.a, f.admin.AccessToken, "DELETE", "/api/me/devices/"+id, "", 204)
		w = f.do(f.a, f.member.AccessToken, "GET", "/api/me/devices", "", 200)
		if err := json.Unmarshal(w.Body.Bytes(), &listed); err != nil || len(listed.Devices) != 1 {
			f.Fatalf("device revoked by another account: %s", w.Body.String())
		}
		f.do(f.a, f.member.AccessToken, "DELETE", "/api/me/devices/"+id, "", 204)
		w = f.do(f.a, f.member.AccessToken, "GET", "/api/me/devices", "", 200)
		if err := json.Unmarshal(w.Body.Bytes(), &listed); err != nil || len(listed.Devices) != 0 {
			f.Fatalf("device not revoked: %s", w.Body.String())
		}
	})
}
