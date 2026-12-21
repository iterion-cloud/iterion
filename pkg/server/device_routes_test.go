package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/mail"
)

func deviceCookieSet(w *httptest.ResponseRecorder) *http.Cookie {
	for _, c := range w.Result().Cookies() {
		if c.Name == deviceCookieName {
			return c
		}
	}
	return nil
}

func refreshCookieSet(w *httptest.ResponseRecorder) *http.Cookie {
	for _, c := range w.Result().Cookies() {
		if strings.HasSuffix(c.Name, refreshCookieName) && c.Value != "" {
			return c
		}
	}
	return nil
}

func verifyCodeLogin(f *policyFixture, answers policyAnswers, cookie string) *httptest.ResponseRecorder {
	f.Helper()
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
	headers := []string{"Content-Type", "application/json", "User-Agent", "fixture-agent"}
	if cookie != "" {
		headers = append(headers, "Cookie", deviceCookieName+"="+cookie)
	}
	return f.do(f.a, "", "POST", "/api/auth/mfa/verify",
		`{"ticket":"`+challenge.Challenge.Ticket+`","method":"totp","factor_id":"`+challenge.Challenge.Factors[0].ID+`","code":"`+answers.totp()+`"}`,
		200, headers...)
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
		verify := verifyCodeLogin(f, answers, "")
		cookie := deviceCookieSet(verify)
		if cookie == nil || cookie.Value == "" || !cookie.HttpOnly || cookie.SameSite != http.SameSiteLaxMode || cookie.Path != "/" {
			f.Fatalf("remember-device cookie missing or weak: %+v", cookie)
		}
		if strings.Contains(verify.Body.String(), cookie.Value) {
			f.Fatal("response body repeated the device token")
		}
		// A refresh continues the same session: it never mints or refreshes
		// a remember-device cookie, even when the carried assurance is strong.
		refresh := refreshCookieSet(verify)
		if refresh == nil {
			f.Fatal("full sign-in response has no refresh cookie")
		}
		renewed := f.do(f.a, "", "POST", "/api/auth/refresh", "", 200, "X-Iterion-Refresh", refresh.Value)
		if c := deviceCookieSet(renewed); c != nil {
			f.Fatalf("refresh minted a remember-device cookie: %+v", c)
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
		f.put(policyPlatform, `{"remember_seconds":3600}`)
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
				ID      string `json:"id"`
				Network string `json:"network"`
			} `json:"devices"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &listed); err != nil || len(listed.Devices) != 1 || listed.Devices[0].ID == "" {
			f.Fatalf("listed devices: %s", w.Body.String())
		}
		if listed.Devices[0].Network != "10.0.0.0/24" || strings.Contains(w.Body.String(), "10.0.0.7") {
			f.Fatalf("device list disclosed the full client address: %s", w.Body.String())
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

// A sign-in from an unrecognised browser sends the throttled new-device
// mail independently of whether the device may be remembered: once per
// window, not for a known device, not on refresh, still on a restricted
// session, and also when remember_seconds is disabled.
func TestNewDeviceNotice(t *testing.T) {
	mailer := &recordingMailer{}
	const noticeSubject = "New sign-in to your iterion account"
	notices := func() []mail.Message {
		var out []mail.Message
		for _, m := range mailer.messages() {
			if m.Subject == noticeSubject {
				out = append(out, m)
			}
		}
		return out
	}
	policyScenario(t, "new-device-notice", true, "", func(f *policyFixture) {
		f.put(policyPlatform, `{"remember_seconds":3600}`)
		answers := f.enroll(false)
		time.Sleep(31 * time.Second)
		unknown := verifyCodeLogin(f, answers, "")
		synctest.Wait()
		if sent := notices(); len(sent) != 1 {
			f.Fatalf("unknown device sign-in sent %d notices, want 1: %+v", len(sent), mailer.messages())
		}
		if got := notices()[0]; !strings.Contains(got.TextBody, "fixture-agent") {
			f.Fatalf("notice content: %+v", got)
		}
		// A refresh of that same sign-in sends nothing and mints no cookie
		// beyond the session cookies.
		refresh := refreshCookieSet(unknown)
		if refresh == nil {
			f.Fatal("no refresh cookie on full sign-in")
		}
		renewed := f.do(f.a, "", "POST", "/api/auth/refresh", "", 200, "X-Iterion-Refresh", refresh.Value)
		synctest.Wait()
		if c := deviceCookieSet(renewed); c != nil || len(notices()) != 1 {
			f.Fatalf("refresh remembered a device or sent a notice: cookie=%v notices=%d", c, len(notices()))
		}
		// A refresh for an account whose notice window is still open sends
		// nothing either (the member notice above was already spent).
		adminRefresh := f.do(f.a, "", "POST", "/api/auth/refresh", "", 200, "X-Iterion-Refresh", f.admin.RefreshToken)
		synctest.Wait()
		if c := deviceCookieSet(adminRefresh); c != nil {
			f.Fatalf("admin refresh remembered a device: %+v", c)
		}
		for _, m := range notices() {
			if m.To == f.admin.User.Email {
				f.Fatalf("refresh sent a new-device notice to %s", m.To)
			}
		}
		// A known device sends nothing.
		first := deviceCookieSet(unknown)
		if first == nil {
			f.Fatal("no device cookie on first unknown sign-in")
		}
		time.Sleep(31 * time.Second)
		known := verifyCodeLogin(f, answers, first.Value)
		synctest.Wait()
		if c := deviceCookieSet(known); c == nil || c.Value != first.Value {
			f.Fatalf("known device cookie not reused: %+v", c)
		}
		if n := len(notices()); n != 1 {
			f.Fatalf("known device sent a notice: %d", n)
		}
		// A second unknown browser inside the window is throttled.
		time.Sleep(31 * time.Second)
		throttled := verifyCodeLogin(f, answers, "")
		synctest.Wait()
		if n := len(notices()); n != 1 {
			f.Fatalf("throttled unknown device sent a notice: %d", n)
		}
		if c := deviceCookieSet(throttled); c == nil {
			f.Fatal("remembered device cookie missing inside the notice window")
		}
		// Past the window with remember_seconds disabled: no device cookie,
		// yet the new-device notice still goes out.
		f.put(policyPlatform, `{"remember_seconds":0}`)
		time.Sleep(mfa.DeviceNoticeWindow + time.Hour)
		unremembered := verifyCodeLogin(f, answers, "")
		synctest.Wait()
		if c := deviceCookieSet(unremembered); c != nil {
			f.Fatalf("disabled remember_seconds issued a device cookie: %+v", c)
		}
		if n := len(notices()); n != 2 {
			f.Fatalf("unremembered new device sent %d notices total, want 2", n)
		}
		// A restricted sign-in from an unknown device also sends the notice
		// and never remembers the device.
		time.Sleep(mfa.DeviceNoticeWindow + time.Hour)
		req := httptest.NewRequestWithContext(f.Context(), "POST", "/api/auth/login", nil)
		w := httptest.NewRecorder()
		f.a.writeSession(w, req, mintedSession{user: f.member.User, restricted: true, refresh: "synthetic-refresh"})
		synctest.Wait()
		if c := deviceCookieSet(w); c != nil {
			f.Fatalf("restricted sign-in set a device cookie: %+v", c)
		}
		if n := len(notices()); n != 3 {
			f.Fatalf("restricted unknown device sent %d notices total, want 3", n)
		}
	}, func(c *auth.Config) { c.Mailer = mailer })
}

// Remembered device routes are account-security actions: a session that
// skipped the held factor under on_risk is refused with step_up_required
// once step-ups are armed, while a strong session lists and revokes.
func TestDeviceRoutesStepUp(t *testing.T) {
	policyWitness(t, "device-step-up", func(f *policyFixture) {
		f.put(policyPlatform, `{"remember_seconds":3600,"mode":"on_risk"}`)
		answers := f.enroll(false)
		time.Sleep(31 * time.Second)
		f.arm()
		for _, s := range []*Server{f.a, f.b} {
			s.authSvc.SetStepUpObserver(func() (time.Time, time.Time, bool) { return f.claim, f.armed, f.known })
		}
		skipped := f.do(f.a, "", "POST", "/api/auth/login",
			`{"email":"`+policyMemberEmail+`","password":"`+fixturePassword+`"}`, 200, "Content-Type", "application/json")
		var skippedBody struct {
			AccessToken string `json:"access_token"`
		}
		if err := json.Unmarshal(skipped.Body.Bytes(), &skippedBody); err != nil || skippedBody.AccessToken == "" {
			f.Fatalf("skipped login response: %s", skipped.Body.String())
		}
		if c := deviceCookieSet(skipped); c != nil {
			f.Fatalf("skipped login remembered a device: %+v", c)
		}
		now := time.Now().UTC()
		device, err := f.a.authSvc.IssueRememberedDevice(f.Context(), f.member.User.ID, "device-token", "10.0.0.7", "ua", now, time.Hour)
		if err != nil {
			f.Fatal(err)
		}
		w := f.do(f.a, skippedBody.AccessToken, "GET", "/api/me/devices", "", 403)
		if !strings.Contains(w.Body.String(), "step_up_required") {
			f.Fatalf("skipped session listed devices: %s", w.Body.String())
		}
		w = f.do(f.a, skippedBody.AccessToken, "DELETE", "/api/me/devices/"+device.ID, "", 403)
		if !strings.Contains(w.Body.String(), "step_up_required") {
			f.Fatalf("skipped session revoked a device: %s", w.Body.String())
		}
		w = f.do(f.a, skippedBody.AccessToken, "DELETE", "/api/me/devices", "", 403)
		if !strings.Contains(w.Body.String(), "step_up_required") {
			f.Fatalf("skipped session revoked all devices: %s", w.Body.String())
		}
		// A strong sign-in after the step-up regime is armed lists and revokes.
		f.put(policyPlatform, `{"remember_seconds":3600}`)
		time.Sleep(31 * time.Second)
		strong := verifyCodeLogin(f, answers, "")
		var strongBody struct {
			AccessToken string `json:"access_token"`
		}
		if err := json.Unmarshal(strong.Body.Bytes(), &strongBody); err != nil || strongBody.AccessToken == "" {
			f.Fatalf("strong login response: %s", strong.Body.String())
		}
		w = f.do(f.a, strongBody.AccessToken, "GET", "/api/me/devices", "", 200)
		if !strings.Contains(w.Body.String(), device.ID) || !strings.Contains(w.Body.String(), "10.0.0.0/24") {
			f.Fatalf("strong session list: %s", w.Body.String())
		}
		f.do(f.a, strongBody.AccessToken, "DELETE", "/api/me/devices/"+device.ID, "", 204)
		w = f.do(f.a, strongBody.AccessToken, "GET", "/api/me/devices", "", 200)
		if strings.Contains(w.Body.String(), device.ID) {
			f.Fatalf("device survived revoke: %s", w.Body.String())
		}
	})
}

// A failed risk evaluation fails closed: even with every risk rule removed,
// an on_risk sign-in keeps the held-factor challenge instead of skipping.
func TestRiskEvaluatorFailureFailsClosed(t *testing.T) {
	policyScenario(t, "risk-evaluator-error", true, "", func(f *policyFixture) {
		f.put(policyPlatform, `{"mode":"on_risk","risk_rules":[]}`)
		_ = f.enroll(false)
		time.Sleep(31 * time.Second)
		w := f.do(f.a, "", "POST", "/api/auth/login",
			`{"email":"`+policyMemberEmail+`","password":"`+fixturePassword+`"}`, 403, "Content-Type", "application/json")
		if !strings.Contains(w.Body.String(), "mfa_required") {
			f.Fatalf("failed evaluator skipped the challenge: %s", w.Body.String())
		}
	}, func(c *auth.Config) {
		c.Risk = auth.RiskFunc(func(context.Context, auth.RiskInputs) (mfa.RiskSignals, error) {
			return 0, errors.New("risk evaluator unavailable")
		})
	})
}
