package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
	"unicode/utf8"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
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

func answerChallenge(f *policyFixture, answers policyAnswers, login *httptest.ResponseRecorder, cookie string) *httptest.ResponseRecorder {
	f.Helper()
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

func verifyCodeLogin(f *policyFixture, answers policyAnswers, cookie string) *httptest.ResponseRecorder {
	f.Helper()
	headers := []string{"Content-Type", "application/json"}
	if cookie != "" {
		headers = append(headers, "Cookie", deviceCookieName+"="+cookie)
	}
	login := f.do(f.a, "", "POST", "/api/auth/login",
		`{"email":"`+policyMemberEmail+`","password":"`+fixturePassword+`"}`, 403, headers...)
	return answerChallenge(f, answers, login, cookie)
}

func accessTokenOf(f *policyFixture, w *httptest.ResponseRecorder) string {
	f.Helper()
	var body struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || body.AccessToken == "" {
		f.Fatalf("session response without an access token: %s", w.Body.String())
	}
	return body.AccessToken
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

// toggledDeviceStore fails remembered-device lookups by digest, or policy
// snapshots, once the matching error is armed, and leaves every other
// factor-store method to the memory store it wraps.
type toggledDeviceStore struct {
	*mfa.MemoryStore
	err       atomic.Pointer[error]
	policyErr atomic.Pointer[error]
}

func (s *toggledDeviceStore) DeviceByDigest(ctx context.Context, userID, keyID string, digest []byte) (mfa.RememberedDevice, bool, error) {
	if err := s.err.Load(); err != nil {
		return mfa.RememberedDevice{}, false, *err
	}
	return s.MemoryStore.DeviceByDigest(ctx, userID, keyID, digest)
}

func (s *toggledDeviceStore) PolicySnapshot(ctx context.Context, keys []string, after int64) (mfa.Snapshot, error) {
	if err := s.policyErr.Load(); err != nil {
		return mfa.Snapshot{}, *err
	}
	return s.MemoryStore.PolicySnapshot(ctx, keys, after)
}

func toggledFactors(devices *toggledDeviceStore) func(*mfa.MemoryStore) mfa.Store {
	return func(m *mfa.MemoryStore) mfa.Store {
		devices.MemoryStore = m
		return devices
	}
}

// A remembered-device read that fails during a full sign-in leaves the
// browser's cookie alone: the sign-in succeeds, no rotated cookie is set,
// the stored device survives, and the server logs why.
func TestRememberDeviceStoreErrorSetsNoCookie(t *testing.T) {
	devices := &toggledDeviceStore{}
	policyScenarioOn(t, "remember-device-store-error", true, "", toggledFactors(devices), func(f *policyFixture) {
		logs := &lockedBuffer{}
		f.a.logger = iterlog.New(iterlog.LevelWarn, logs)
		f.put(policyPlatform, `{"remember_seconds":3600}`)
		answers := f.enroll(false)
		f.arm()
		// Let the authenticator step advance past the enrolment code.
		time.Sleep(31 * time.Second)
		first := deviceCookieSet(verifyCodeLogin(f, answers, ""))
		if first == nil || first.Value == "" {
			f.Fatal("first full sign-in remembered no device")
		}
		injected := errors.New("injected device read failure")
		devices.err.Store(&injected)
		time.Sleep(31 * time.Second)
		second := verifyCodeLogin(f, answers, first.Value)
		accessTokenOf(f, second)
		if c := deviceCookieSet(second); c != nil {
			f.Fatalf("failed device read rotated the cookie: %+v", c)
		}
		if got := logs.String(); !strings.Contains(got, "remember-device cookie not set") || !strings.Contains(got, injected.Error()) {
			f.Fatalf("device store failure not logged by the server: %q", got)
		}
		rows, err := devices.DevicesByUser(f.Context(), f.member.User.ID)
		if err != nil || len(rows) != 1 {
			f.Fatalf("failed device read changed the stored devices: %d rows, %v", len(rows), err)
		}
	})
}

// A remember duration that cannot be read sets no device cookie and is
// logged. The sign-in's own policy read precedes this one on the same
// store, so the branch is driven through the server's rememberDevice step
// after a control call shows the same request does set a cookie.
func TestRememberDurationErrorSetsNoCookie(t *testing.T) {
	devices := &toggledDeviceStore{}
	policyScenarioOn(t, "remember-duration-error", true, "", toggledFactors(devices), func(f *policyFixture) {
		logs := &lockedBuffer{}
		f.a.logger = iterlog.New(iterlog.LevelWarn, logs)
		f.put(policyPlatform, `{"remember_seconds":3600}`)
		remember := func() *httptest.ResponseRecorder {
			r := httptest.NewRequestWithContext(f.Context(), "POST", "/api/auth/mfa/verify", nil)
			r.Header.Set("User-Agent", "fixture-agent")
			w := httptest.NewRecorder()
			f.a.rememberDevice(w, r, f.member.User.ID)
			return w
		}
		if c := deviceCookieSet(remember()); c == nil || c.Value == "" {
			f.Fatal("control: rememberDevice set no cookie with a readable duration")
		}
		injected := errors.New("injected policy read failure")
		devices.policyErr.Store(&injected)
		if c := deviceCookieSet(remember()); c != nil {
			f.Fatalf("unreadable remember duration set a device cookie: %+v", c)
		}
		if got := logs.String(); !strings.Contains(got, "remember-device duration unavailable") || !strings.Contains(got, injected.Error()) {
			f.Fatalf("duration failure not logged by the server: %q", got)
		}
	})
}

// A client that disconnects once its session is minted does not turn a known
// browser into a new-device notice: recognition outlives the request's
// cancellation. The same disconnected request from an unknown browser still
// notifies.
func TestKnownBrowserNoticeIgnoresClientDisconnect(t *testing.T) {
	mailer := &recordingMailer{}
	policyScenario(t, "known-browser-disconnect", true, "", func(f *policyFixture) {
		f.put(policyPlatform, `{"remember_seconds":3600}`)
		ctx := f.Context()
		tok, _, err := f.a.authSvc.RememberDevice(ctx, f.member.User.ID, "", "192.0.2.1", "fixture-agent", time.Now().UTC())
		if err != nil || tok == "" {
			f.Fatalf("seed remembered device: %q, %v", tok, err)
		}
		res, err := f.a.authSvc.Login(ctx, policyMemberEmail, fixturePassword, "fixture-agent", "192.0.2.1")
		if err != nil {
			f.Fatalf("login: %v", err)
		}
		disconnected, cancel := context.WithCancel(ctx)
		cancel()
		write := func(cookie string) {
			r := httptest.NewRequestWithContext(disconnected, "POST", "/api/auth/login", nil)
			r.Header.Set("User-Agent", "fixture-agent")
			if cookie != "" {
				r.Header.Set("Cookie", deviceCookieName+"="+cookie)
			}
			f.a.writeSession(httptest.NewRecorder(), r, loginSession(res))
			synctest.Wait()
		}
		before := len(mailer.messages())
		write(tok)
		if n := len(mailer.messages()) - before; n != 0 {
			f.Fatalf("disconnected known browser got %d new-device notices", n)
		}
		write("")
		if n := len(mailer.messages()) - before; n != 1 {
			f.Fatalf("control: disconnected unknown browser got %d notices, want 1", n)
		}
	}, func(c *auth.Config) { c.Mailer = mailer })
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
		w := f.do(f.a, skippedBody.AccessToken, "GET", "/api/me/devices", "", 200)
		if !strings.Contains(w.Body.String(), device.ID) {
			f.Fatalf("skipped session could not read its own devices: %s", w.Body.String())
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
		answers := f.enroll(false)
		time.Sleep(31 * time.Second)
		w := f.do(f.a, "", "POST", "/api/auth/login",
			`{"email":"`+policyMemberEmail+`","password":"`+fixturePassword+`"}`, 403, "Content-Type", "application/json")
		if !strings.Contains(w.Body.String(), "mfa_required") {
			f.Fatalf("failed evaluator skipped the challenge: %s", w.Body.String())
		}
		verified := answerChallenge(f, answers, w, "")
		if accessTokenOf(f, verified) == "" {
			f.Fatal("verified risk-failed challenge produced no session")
		}
	}, func(c *auth.Config) {
		c.Risk = auth.RiskFunc(func(context.Context, auth.RiskInputs) (mfa.RiskSignals, error) {
			return 0, errors.New("risk evaluator unavailable")
		})
	})
}

// A risk signal under on_risk raises the held-factor challenge; the valid
// answer completes the strong sign-in and remembers the device.
func TestOnRiskSignalChallengeVerifies(t *testing.T) {
	policyScenario(t, "on-risk-signal-challenge", true, "", func(f *policyFixture) {
		f.put(policyPlatform, `{"mode":"on_risk","remember_seconds":3600}`)
		answers := f.enroll(false)
		time.Sleep(31 * time.Second)
		login := f.do(f.a, "", "POST", "/api/auth/login",
			`{"email":"`+policyMemberEmail+`","password":"`+fixturePassword+`"}`, 403, "Content-Type", "application/json")
		if !strings.Contains(login.Body.String(), "mfa_required") {
			f.Fatalf("risk signal did not raise the challenge: %s", login.Body.String())
		}
		verified := answerChallenge(f, answers, login, "")
		if accessTokenOf(f, verified) == "" {
			f.Fatal("verified risk challenge produced no session")
		}
		if c := deviceCookieSet(verified); c == nil || c.Value == "" {
			f.Fatal("strong sign-in completing a risk challenge did not remember the device")
		}
	}, func(c *auth.Config) { c.Risk = nil })
}

// Password change is a session replacement, not a sign-in: it neither
// remembers the browser nor sends the new-device notice.
func TestSessionReplacementIgnoresDeviceAndNotice(t *testing.T) {
	const noticeSubject = "New sign-in to your iterion account"
	mailer := &recordingMailer{}
	notices := func() int {
		n := 0
		for _, m := range mailer.messages() {
			if m.Subject == noticeSubject {
				n++
			}
		}
		return n
	}
	policyScenario(t, "session-replacement-device", true, "", func(f *policyFixture) {
		f.put(policyPlatform, `{"remember_seconds":100000}`)
		answers := f.enroll(false)
		time.Sleep(31 * time.Second)
		first := verifyCodeLogin(f, answers, "")
		firstCookie := deviceCookieSet(first)
		if firstCookie == nil || firstCookie.Value == "" {
			f.Fatal("first full sign-in issued no device cookie")
		}
		synctest.Wait()
		if n := notices(); n != 1 {
			f.Fatalf("first unknown sign-in sent %d notices, want 1", n)
		}
		// Past the notice window, sign in from the recognised browser.
		time.Sleep(mfa.DeviceNoticeWindow + time.Minute)
		second := verifyCodeLogin(f, answers, firstCookie.Value)
		token := accessTokenOf(f, second)
		synctest.Wait()
		before := notices()
		if before != 1 {
			f.Fatalf("known device sign-in sent a notice: %d", before)
		}
		changed := f.do(f.a, token, "POST", "/api/me/password",
			`{"current_password":"`+fixturePassword+`","new_password":"synthetic-next-password-1"}`,
			200, "Content-Type", "application/json")
		synctest.Wait()
		if c := deviceCookieSet(changed); c != nil {
			f.Fatalf("password change minted a remember-device cookie: %+v", c)
		}
		if n := notices(); n != before {
			f.Fatalf("password change sent a new-device notice: %d -> %d", before, n)
		}
	}, func(c *auth.Config) {
		c.Mailer = mailer
		c.PublicURL = "https://iterion.example"
	})
}

// The remember-device cookie follows the session cookie naming and domain
// rules, and clears under the same terms in both modes.
func TestDeviceCookieAttrsFollowSessionRules(t *testing.T) {
	for _, tc := range []struct {
		name       string
		secure     bool
		domain     string
		writeName  string
		wantDomain string
	}{
		{"host prefix", true, "", hostCookiePrefix + deviceCookieName, ""},
		{"explicit domain", true, "studio.example", deviceCookieName, "studio.example"},
		{"plaintext", false, "", deviceCookieName, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newAuthCookieServer(tc.secure, tc.domain)
			w := httptest.NewRecorder()
			s.setDeviceCookie(w, "tok", time.Now().Add(time.Hour))
			c := findCookie(t, w.Result().Cookies(), tc.writeName)
			if c.Domain != tc.wantDomain || c.Path != "/" || !c.HttpOnly || c.Secure != tc.secure || c.SameSite != http.SameSiteLaxMode {
				t.Fatalf("device cookie attributes: %+v", c)
			}
			r := httptest.NewRequest("GET", "/", nil)
			r.AddCookie(&http.Cookie{Name: tc.writeName, Value: "tok"})
			if got := s.deviceCookie(r); got != "tok" {
				t.Fatalf("deviceCookie read %q from %s", got, tc.writeName)
			}
			if tc.writeName != deviceCookieName {
				stale := httptest.NewRequest("GET", "/", nil)
				stale.AddCookie(&http.Cookie{Name: deviceCookieName, Value: "tok"})
				if got := s.deviceCookie(stale); got != "" {
					t.Fatalf("bare device cookie accepted under the host prefix: %q", got)
				}
			}
			cw := httptest.NewRecorder()
			s.clearAuthCookies(cw)
			del := findCookie(t, cw.Result().Cookies(), tc.writeName)
			if del.MaxAge >= 0 || del.Domain != tc.wantDomain || del.Path != "/" {
				t.Fatalf("device cookie deletion: %+v", del)
			}
		})
	}
}

// clientSummary truncates on a rune boundary and never emits invalid UTF-8.
func TestClientSummaryTruncatesOnRuneBoundary(t *testing.T) {
	in := "a" + strings.Repeat("€", 40)
	out := clientSummary(in)
	if len(out) > 120 || !utf8.ValidString(out) || !strings.HasPrefix(in, out) {
		t.Fatalf("clientSummary(%d bytes) -> %d bytes valid=%v", len(in), len(out), utf8.ValidString(out))
	}
	if short := clientSummary("plain-agent"); short != "plain-agent" {
		t.Fatalf("short user agent changed: %q", short)
	}
}
