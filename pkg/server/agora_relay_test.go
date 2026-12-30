package server

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/iterion-cloud/iterion/pkg/agora"
	"github.com/iterion-cloud/iterion/pkg/agora/devicetoken"
	"github.com/iterion-cloud/iterion/pkg/audit"
	"github.com/iterion-cloud/iterion/pkg/identity"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
)

// agoraClient is a device that talks to a server.
type agoraClient struct {
	*agoraFixture
	agoraExchangeView
}

func (f *agoraFixture) client(v agoraExchangeView) agoraClient { return agoraClient{f, v} }

func (c agoraClient) ask(method, path, body string) *httptest.ResponseRecorder {
	return c.call(c.Token, method, "/api/agora/v0"+path, body)
}

// got decodes an answer, and refuses one that is not a 200.
func got[T any](t *testing.T, w *httptest.ResponseRecorder) T {
	t.Helper()
	return agoraDecode[T](t, w, http.StatusOK)
}

func agoraID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func agoraEntry(kind string, cites int, payload []byte) string {
	return fmt.Sprintf(`{"request":%q,"kind":%q,"cites":{"number":%d,"digest":%q},"payload":%q}`,
		agoraID(), kind, cites, strings.Repeat("0", 96), base64.StdEncoding.EncodeToString(payload))
}

func (c agoraClient) newLog(audience string) string {
	c.Helper()
	return got[agora.LogView](c.T, c.ask("POST", "/logs", fmt.Sprintf(`{"request":%q,"audience":%q}`, agoraID(), audience))).Log
}

func (c agoraClient) append(log, entry string) agora.Appended {
	c.Helper()
	return got[agora.Appended](c.T, c.ask("POST", "/logs/"+log+"/entries", entry))
}

func (c agoraClient) none(w *httptest.ResponseRecorder) {
	c.Helper()
	if w.Code != http.StatusNoContent || w.Body.Len() != 0 {
		c.Fatalf("answered %d %q, want 204 and nothing", w.Code, w.Body)
	}
}

func (c agoraClient) publish(last bool, packages ...string) agora.Stock {
	c.Helper()
	var n []string
	for _, p := range packages {
		n = append(n, fmt.Sprintf(`{"package":%q,"expires":%d,"last_resort":%v}`, base64.StdEncoding.EncodeToString([]byte(p)), time.Now().Add(time.Hour).Unix(), last))
	}
	return got[agora.Stock](c.T, c.ask("POST", "/key-packages", `{"packages":[`+strings.Join(n, ",")+`]}`))
}

func agoraTakes(device string) string {
	return fmt.Sprintf(`{"request":%q,"device":%q}`, agoraID(), device)
}

// Every route of the relay, asked as a client asks it, over both stores and
// with the accounts of the server. The rules themselves are pkg/agora's tests.
func TestAgoraRelayAnswersAClientMemoryAndMongo(t *testing.T) {
	newAgoraBackends(t).each(t, func(t *testing.T, f *agoraFixture) {
		one, boss := f.client(f.grant()), f.client(f.grantTo(f.admin))
		hello := got[agora.Hello](t, one.ask("GET", "/relay", ""))
		if hello.Account != f.member.User.ID || hello.Device != one.Device || hello.Limits != (agora.HelloLimits{EntryBytes: 1 << 20, WaitSeconds: 30, RetentionDays: 45}) {
			t.Fatalf("the relay says %+v", hello)
		}
		create := fmt.Sprintf(`{"request":%q,"audience":"members"}`, agoraID())
		log := got[agora.LogView](t, one.ask("POST", "/logs", create))
		if again := got[agora.LogView](t, one.ask("POST", "/logs", create)); again != log || log.Audience != agora.AudienceMembers {
			t.Fatalf("one request made %+v, then %+v", log, again)
		}

		entry := agoraEntry("change", 0, []byte("ciphertext"))
		first := one.append(log.Log, entry)
		if again := one.append(log.Log, entry); first.Number != 1 || again.Number != 1 || again.Time == nil || *again.Time != *first.Time {
			t.Fatalf("one request was appended as %+v, then %+v", first, again)
		}
		stale := one.ask("POST", "/logs/"+log.Log+"/entries", agoraEntry("note", 0, []byte("late")))
		f.want(stale, http.StatusConflict, "stale_note")
		if refusal := agoraDecode[agora.Refusal](t, stale, http.StatusConflict); refusal.LastChange != 1 {
			t.Fatalf("a stale note is told %s", stale.Body)
		}

		// An administrator of the organisation sees that the log is there, and
		// what is in it only once on its list.
		entries, access := "/logs/"+log.Log+"/entries", "/logs/"+log.Log+"/access"
		if all := got[agora.Logs](t, boss.ask("GET", "/logs?all=true", "")); len(all.Logs) != 1 || all.Logs[0].Log != log.Log || all.Logs[0].Last != 1 {
			t.Fatalf("every log of the organisation: %+v", all)
		}
		f.want(one.ask("GET", "/logs?all=true", ""), http.StatusForbidden, "not_allowed")
		f.want(boss.ask("GET", entries, ""), http.StatusNotFound, "unknown_log")
		one.none(one.ask("PUT", access+"/"+boss.Account, `{"role":"member"}`))
		page := got[agora.Page](t, boss.ask("GET", entries+"?after=0", ""))
		if page.Last != 1 || len(page.Entries) != 1 || string(page.Entries[0].Payload) != "ciphertext" || page.Entries[0].Device != one.Device {
			t.Fatalf("a colleague reads %+v", page)
		}
		ready := got[agora.Ready](t, boss.ask("POST", "/wait", fmt.Sprintf(`{"after":{%q:0}}`, log.Log)))
		if ready.Logs[log.Log] != 1 || len(ready.Unavailable) != 0 {
			t.Fatalf("a wait that is behind answers %+v", ready)
		}
		list := got[agora.Access](t, one.ask("GET", access, ""))
		want := []agora.AccessPlace{{Account: one.Account, Role: agora.RoleAdministrator}, {Account: boss.Account, Role: agora.RoleMember}}
		if !slices.Equal(list.Accounts, want) {
			t.Fatalf("the list is %+v, want %+v", list, want)
		}
		f.want(one.ask("PUT", access+"/nobody", `{"role":"member"}`), http.StatusForbidden, "not_allowed")
		boss.none(boss.ask("DELETE", access+"/"+boss.Account, ""))
		f.want(boss.ask("GET", entries, ""), http.StatusNotFound, "unknown_log")

		one.publish(true, "last")
		if stock := one.publish(false, "ordinary"); stock != (agora.Stock{Available: 1, LastResort: true}) || got[agora.Stock](t, one.ask("GET", "/key-packages", "")) != stock {
			t.Fatalf("the stock is %+v", stock)
		}
		for _, want := range []agora.Taken{
			{Account: one.Account, Package: []byte("ordinary")}, {Account: one.Account, Package: []byte("last"), LastResort: true},
		} {
			if taken := got[agora.Taken](t, boss.ask("POST", "/key-packages/take", agoraTakes(one.Device))); fmt.Sprint(taken) != fmt.Sprint(want) {
				t.Fatalf("took %+v, want %+v", taken, want)
			}
		}
		f.want(boss.ask("POST", "/key-packages/take", agoraTakes(agoraID())), http.StatusNotFound, "unknown_device")

		one.none(one.ask("DELETE", "/logs/"+log.Log, ""))
		f.want(one.ask("POST", entries, agoraEntry("note", 1, []byte("too late"))), http.StatusConflict, "log_closed")
		if logs := got[agora.Logs](t, one.ask("GET", "/logs", "")); len(logs.Logs) != 1 || !logs.Logs[0].Closed {
			t.Fatalf("the closed log reads %+v", logs)
		}
	})
}

// What is not in the contract is refused in its codes, behind the door.
func TestAgoraRelayRefusesWhatItDoesNotKnow(t *testing.T) {
	f := newAgoraFixture(t, agoraMemory(false))
	c := f.client(f.grant())
	for _, r := range [][2]string{
		{"GET", "/api/agora"}, {"GET", "/api/agora/"}, {"GET", "/api/agora/v1/relay"}, {"POST", "/api/agora/versions"},
		{"HEAD", "/api/agora/v0/relay"}, {"PATCH", "/api/agora/v0/logs"}, {"DELETE", "/api/agora/v0/key-packages"}, {"GET", "/api/agora/v0/logs/a/b/c"},
	} {
		w := f.call(c.Token, r[0], r[1], "")
		f.want(w, http.StatusBadRequest, "malformed")
		f.want(f.call("", r[0], r[1], ""), http.StatusUnauthorized, agoraTokenRefused)
	}
	f.want(c.ask("POST", "/logs", `{"request":"`+agoraID()+`","audience":"members","audience":"members"}`), http.StatusBadRequest, "malformed")
	f.want(c.ask("GET", "/logs?all=false", ""), http.StatusBadRequest, "malformed")
}

type brokenBody struct{}

func (brokenBody) Read([]byte) (int, error) { return 0, errors.New("the client went away") }

// slowBody does something else before it gives its first byte.
type slowBody struct {
	io.Reader
	first func()
}

func (b *slowBody) Read(p []byte) (int, error) {
	if b.first != nil {
		b.first()
		b.first = nil
	}
	return b.Reader.Read(p)
}

// A device revoked while it sends its body has sent nothing.
func TestAgoraRelayJudgesADeviceAfterItsBody(t *testing.T) {
	f := newAgoraFixture(t, agoraMemory(false))
	c, other := f.client(f.grant()), f.client(f.grant())
	log := c.newLog("members")
	revoke := func(r *http.Request) {
		r.Body = io.NopCloser(&slowBody{r.Body, func() {
			c.none(f.call(f.member.AccessToken, "DELETE", "/api/me/agora/devices/"+c.Device, ""))
		}})
	}
	w := f.call(c.Token, "POST", "/api/agora/v0/logs/"+log+"/entries", agoraEntry("change", 0, []byte("late")), revoke)
	f.want(w, http.StatusUnauthorized, agoraTokenRefused)
	if page := got[agora.Page](t, other.ask("GET", "/logs/"+log+"/entries", "")); page.Last != 0 {
		t.Fatalf("the log ends at %d", page.Last)
	}
}

// A body is bounded before it is read, and refused in the contract's codes.
func TestAgoraRelayBoundsABody(t *testing.T) {
	f := newAgoraFixture(t, agoraMemory(false), func(c *Config) { c.AgoraLimits.EntryBytes = 200_000 })
	c := f.client(f.grant())
	log := c.newLog("members")
	entries := "/logs/" + log + "/entries"
	random := func(n int) []byte { b := make([]byte, n); _, _ = rand.Read(b); return b }
	if w := c.ask("POST", entries, agoraEntry("welcome", 0, random(200_000))); w.Code != http.StatusOK {
		t.Fatalf("the largest entry: %d %s", w.Code, w.Body)
	}
	huge := strings.Repeat("A", int(f.s.agoraPayloadBody())+1)
	// undeclared hides the length of a body, as a chunked one does.
	undeclared := func(r *http.Request) { r.ContentLength = -1 }
	for name, w := range map[string]*httptest.ResponseRecorder{
		"one byte more":           c.ask("POST", entries, agoraEntry("welcome", 0, random(200_001))),
		"a body no entry has":     c.ask("POST", entries, huge),
		"the same, undeclared":    f.call(c.Token, "POST", "/api/agora/v0"+entries, huge, undeclared),
		"packages of such a size": c.ask("POST", "/key-packages", huge),
	} {
		refusal := agoraDecode[agora.Refusal](t, w, http.StatusRequestEntityTooLarge)
		if refusal.Code != agora.CodeEntryTooLarge || refusal.Setting != agora.SettingEntryBytes {
			t.Errorf("%s: %s", name, w.Body)
		}
	}
	wait := fmt.Sprintf(`{"after":{%q:0}}`, log)
	padded := strings.Repeat(" ", agoraSmallBody-len(wait)) + wait
	got[agora.Ready](t, c.ask("POST", "/wait", padded))
	f.want(c.ask("POST", "/wait", " "+padded), http.StatusBadRequest, "malformed")
	f.want(f.call(c.Token, "POST", "/api/agora/v0/wait", "{}", func(r *http.Request) { r.Body = io.NopCloser(brokenBody{}) }), http.StatusBadRequest, "malformed")
	// Nobody makes the server read a body without a token.
	f.want(f.call("", "POST", "/api/agora/v0"+entries, huge), http.StatusUnauthorized, agoraTokenRefused)
}

// A rate is one device's, or one target's, and its refusal says which ceiling
// was reached and for how long.
func TestAgoraRelayRates(t *testing.T) {
	refused := func(t *testing.T, w *httptest.ResponseRecorder, setting string) {
		t.Helper()
		// Read the wire fields independently of the relay's own JSON tags.
		var refusal map[string]string
		err := json.Unmarshal(w.Body.Bytes(), &refusal)
		if w.Code != http.StatusTooManyRequests || err != nil || refusal["error_code"] != "rate_exceeded" || refusal["setting"] != setting || refusal["error"] == "" {
			t.Fatalf("HTTP %d, want 429 rate_exceeded with an explanation and setting %q", w.Code, setting)
		}
		after, err := strconv.Atoi(w.Header().Get("Retry-After"))
		if err != nil || after < 1 || after > 60 {
			t.Fatal("Retry-After must be an integer from 1 through 60 seconds")
		}
	}
	t.Run("requests", func(t *testing.T) {
		f := newAgoraFixture(t, agoraMemory(false), func(c *Config) { c.AgoraLimits.RequestsPerMinute = 4 })
		one, two := f.client(f.grant()), f.client(f.grant())
		for range 3 { // the grant made one
			got[agora.Hello](t, one.ask("GET", "/relay", ""))
		}
		refused(t, one.ask("GET", "/relay", ""), "requests_per_minute")
		got[agora.Hello](t, two.ask("GET", "/relay", ""))
	})
	t.Run("volume", func(t *testing.T) {
		f := newAgoraFixture(t, agoraMemory(false), func(c *Config) { c.AgoraLimits.OrganisationBytes = 700 })
		c := f.client(f.grant())
		w := c.ask("POST", "/logs/"+c.newLog("members")+"/entries", agoraEntry("note", 0, []byte("x")))
		refusal := agoraDecode[agora.Refusal](t, w, http.StatusInsufficientStorage)
		if refusal.Code != agora.CodeVolumeExceeded || refusal.Setting != agora.SettingOrganisationBytes {
			t.Fatalf("answered %s", w.Body)
		}
	})
	t.Run("takes", func(t *testing.T) {
		f := newAgoraFixture(t, agoraMemory(false), func(c *Config) { c.AgoraLimits.TakesPerMinute = 3 })
		one, two, three, other := f.client(f.grant()), f.client(f.grant()), f.client(f.grant()), f.client(f.grant())
		one.publish(true, "one")
		other.publish(true, "other")
		take := func(c, of agoraClient) *httptest.ResponseRecorder {
			return c.ask("POST", "/key-packages/take", agoraTakes(of.Device))
		}
		for range 2 {
			got[agora.Taken](t, take(two, one))
		}
		got[agora.Taken](t, take(three, one))
		refused(t, take(three, one), "takes_per_minute") // of one, by anyone
		got[agora.Taken](t, take(two, other))
		refused(t, take(two, other), "takes_per_minute") // by two, of anyone
	})
}

// A server that starts to drain answers the waits at once, long before it is
// done draining, and takes no other.
func TestAgoraWaitsEndWhenTheDrainBegins(t *testing.T) {
	f := newAgoraFixture(t, agoraMemory(false))
	granted := f.grant()
	cfg := f.cfg
	cfg.ShutdownDelay = time.Minute
	leaving := New(cfg, iterlog.New(iterlog.LevelError, io.Discard))
	c := (&agoraFixture{T: t, s: leaving}).client(granted)
	wait := fmt.Sprintf(`{"after":{%q:0}}`, c.newLog("members"))
	answers := make(chan *httptest.ResponseRecorder)
	for range 5 {
		go func() { answers <- c.ask("POST", "/wait", wait) }()
	}
	select {
	case w := <-answers:
		t.Fatalf("a wait with nothing to say answered %d %s", w.Code, w.Body)
	case <-time.After(300 * time.Millisecond):
	}
	ctx, cancel := context.WithCancel(t.Context())
	stopped := make(chan struct{})
	go func() { defer close(stopped); _ = leaving.Shutdown(ctx) }()
	for range 5 {
		select {
		case w := <-answers:
			if ready := got[agora.Ready](t, w); len(ready.Logs)+len(ready.Unavailable) != 0 {
				t.Errorf("a wait cut by the drain answers %+v", ready)
			}
		case <-time.After(20 * time.Second):
			t.Fatal("a wait outlives the start of the drain")
		}
	}
	f.want(c.ask("POST", "/wait", wait), http.StatusServiceUnavailable, "draining")
	got[agora.Hello](t, c.ask("GET", "/relay", ""))
	select {
	case <-stopped:
		t.Fatal("the drain was over already: this test proves nothing")
	default:
	}
	cancel()
	<-stopped
}

// A device that loses its access during a wait is not told what came.
func TestAgoraWaitOfADeviceThatEnds(t *testing.T) {
	f := newAgoraFixture(t, agoraMemory(false))
	for name, end := range map[string]func(agoraClient){
		"revoked": func(c agoraClient) {
			if w := f.call(f.member.AccessToken, "DELETE", agoraDevicesPath+"/"+c.Device, ""); w.Code != http.StatusNoContent {
				t.Errorf("revoke: %d %s", w.Code, w.Body)
			}
		},
		"organisation closed": func(agoraClient) { f.openOrg(false) },
	} {
		t.Run(name, func(t *testing.T) {
			f.openOrg(true)
			c, other := f.client(f.grant()), f.client(f.grant())
			log := c.newLog("members")
			answer := make(chan *httptest.ResponseRecorder)
			go func() { answer <- c.ask("POST", "/wait", fmt.Sprintf(`{"after":{%q:0}}`, log)) }()
			time.Sleep(100 * time.Millisecond)
			d, _ := f.row(other.Device)
			end(c)
			// The other device's entry is what the wait would tell.
			caller := agora.Caller{Org: d.OrgID, Account: d.UserID, Device: d.ID}
			m, _, err := f.s.agoraPeople().Member(t.Context(), d.OrgID, d.UserID)
			agoraCheck(t, err)
			caller.Membership = m.ID
			_, err = f.s.agoraRelay.Append(t.Context(), caller, log, func() (agora.Append, error) {
				return agora.ParseAppend([]byte(agoraEntry("change", 0, []byte("x"))))
			})
			agoraCheck(t, err)
			if w := <-answer; w.Code != http.StatusUnauthorized && w.Code != http.StatusForbidden {
				t.Fatalf("the wait answers %d %s", w.Code, w.Body)
			}
		})
	}
}

// What the relay keeps of an account ends with its access, over both stores,
// and nothing of it comes back with the account.
func TestAgoraRelayForgetsAnAccountMemoryAndMongo(t *testing.T) {
	backends := newAgoraBackends(t)
	admin := func(method, path, body string) func(*agoraFixture) {
		return func(f *agoraFixture) {
			path := strings.NewReplacer("{id}", f.member.User.ID, "{org}", f.org).Replace(path)
			if w := f.call(f.admin.AccessToken, method, path, body); w.Code >= 300 {
				f.Fatalf("the event answers %d: %s", w.Code, w.Body)
			}
		}
	}
	for _, event := range []struct {
		name string
		run  func(*agoraFixture)
		// left is how many places the account keeps on a list, returns whether
		// it can come back to the organisation, and forgotten whether what it
		// added to the directory is no longer counted under its name.
		left               int
		returns, forgotten bool
	}{
		{"one device revoked", func(f *agoraFixture) {
			rows, err := f.devices.ListByUser(f.Context(), f.member.User.ID)
			agoraCheck(f.T, err)
			for _, d := range rows {
				if w := f.call(f.member.AccessToken, "DELETE", agoraDevicesPath+"/"+d.ID, ""); w.Code != http.StatusNoContent {
					f.Fatalf("revoke: %d %s", w.Code, w.Body)
				}
			}
		}, 1, false, false},
		{"sign out everywhere", func(f *agoraFixture) {
			if w := f.call(f.member.AccessToken, "POST", "/api/me/sessions/revoke-all", ""); w.Code >= 300 {
				f.Fatalf("the event answers %d: %s", w.Code, w.Body)
			}
		}, 1, false, false},
		{"account erased", admin("POST", "/api/admin/users/{id}/erase", ""), 0, false, true},
		{"removed from the organisation", admin("DELETE", "/api/orgs/{org}/members/{id}", ""), 0, true, false},
	} {
		t.Run(event.name, func(t *testing.T) {
			backends.each(t, func(t *testing.T, f *agoraFixture) {
				one, boss := f.client(f.grant()), f.client(f.grantTo(f.admin))
				one.publish(false, "ordinary")
				one.publish(true, "last")
				log := boss.newLog("members")
				boss.none(boss.ask("PUT", "/logs/"+log+"/access/"+one.Account, `{"role":"member"}`))
				got[agora.Page](t, one.ask("GET", "/logs/"+log+"/entries", ""))
				directory := got[agora.Hello](t, one.ask("GET", "/relay", "")).Directory
				got[agora.Appended](t, one.ask("POST", "/logs/"+directory+"/entries", agoraEntry("statement", 0, []byte("line"))))
				m, member, err := f.s.agoraPeople().Member(t.Context(), f.org, one.Account)
				agoraCheck(t, err)
				if !member {
					t.Fatal("the account is not a member")
				}

				event.run(f)
				n, last, err := f.relay.PackageStock(t.Context(), one.Device, m.ID, 0)
				agoraCheck(t, err)
				if n != 0 || last {
					t.Errorf("%d packages are left, and one of last resort: %v", n, last)
				}
				places, err := f.relay.Places(t.Context(), log)
				agoraCheck(t, err)
				if len(places) != 1+event.left {
					t.Errorf("the list holds %+v", places)
				}
				// One byte fits under a ceiling of one when nothing is counted.
				if forgotten, err := f.relay.Reserve(t.Context(), f.org, one.Account, 1, 1); err != nil || forgotten != event.forgotten {
					t.Errorf("the count of the account in the directory is gone: %v, %v", forgotten, err)
				}
				if !event.returns {
					return
				}
				seedOrgRow(t, f.s, one.Account, f.org, identity.OrgRoleMember)
				back, _, err := f.s.agoraPeople().Member(t.Context(), f.org, one.Account)
				agoraCheck(t, err)
				if back.ID == m.ID {
					t.Error("the account came back under its former membership")
				}
			})
		})
	}
}

// agoraHolds looks for a marker in every spelling a store or a log gives it.
func agoraHolds(text, marker []byte) bool {
	spellings := [][]byte{marker, []byte(hex.EncodeToString(marker))}
	for shift := range 3 {
		// Base64 of the marker behind 0, 1 and 2 bytes, without the characters
		// that also depend on what surrounds it.
		s := base64.StdEncoding.EncodeToString(append(make([]byte, shift), marker...))
		spellings = append(spellings, []byte(s[4:len(s)-4]))
	}
	return slices.ContainsFunc(spellings, func(s []byte) bool { return bytes.Contains(text, s) })
}

// The relay keeps what it is given, and nothing readable of what a client
// encrypts. Neither ever reaches the log or the audit.
func TestAgoraRelayHoldsNoTextMemoryAndMongo(t *testing.T) {
	backends := newAgoraBackends(t)
	backends.each(t, func(t *testing.T, f *agoraFixture) {
		dump := func() []byte {
			var out bytes.Buffer
			for _, name := range agora.Collections() {
				cur, err := f.db.Collection(name).Find(t.Context(), bson.M{})
				agoraCheck(t, err)
				for cur.Next(t.Context()) {
					out.Write(cur.Current)
				}
				agoraCheck(t, cur.Err())
			}
			return out.Bytes()
		}
		if f.db == nil {
			path := filepath.Join(t.TempDir(), "agora")
			file, err := agora.OpenFile(path)
			agoraCheck(t, err)
			t.Cleanup(func() { _ = file.Close() })
			b := agoraMemory(f.records)
			b.relay = file
			f = newAgoraFixture(t, b)
			dump = func() []byte {
				data, err := os.ReadFile(path)
				agoraCheck(t, err)
				return data
			}
		}
		one, boss := f.client(f.grant()), f.client(f.grantTo(f.admin))
		entries := "/logs/" + one.newLog("organisation") + "/entries"
		secret, open := make([]byte, 40), make([]byte, 40)
		_, _ = rand.Read(secret)
		_, _ = rand.Read(open)

		key := make([]byte, 32)
		_, _ = rand.Read(key)
		block, err := aes.NewCipher(key)
		agoraCheck(t, err)
		sealer, err := cipher.NewGCMWithRandomNonce(block)
		agoraCheck(t, err)
		if w := one.ask("POST", entries, agoraEntry("note", 0, sealer.Seal(nil, nil, secret, nil))); w.Code != http.StatusOK {
			t.Fatalf("append: %d %s", w.Code, w.Body)
		}
		plain := agoraEntry("note", 0, open)
		for _, w := range []*httptest.ResponseRecorder{
			one.ask("POST", entries, plain), one.ask("POST", entries, strings.Replace(plain, `"note"`, `"join"`, 1)),
			one.ask("POST", entries, strings.TrimSuffix(plain, "}")), boss.ask("GET", entries, ""),
		} {
			_ = w
		}
		page := got[agora.Page](t, boss.ask("GET", entries, ""))
		text, err := sealer.Open(nil, nil, page.Entries[0].Payload, nil)
		if err != nil || !bytes.Equal(text, secret) || !bytes.Equal(page.Entries[1].Payload, open) {
			t.Fatalf("a colleague reads %q, %v", text, err)
		}

		if kept := dump(); agoraHolds(kept, secret) || !agoraHolds(kept, open) {
			t.Errorf("the store holds the encrypted text: %v, and the other one, which proves the search: %v", agoraHolds(kept, secret), agoraHolds(kept, open))
		}
		rows, err := f.audit.ListByTenant(t.Context(), f.org, audit.Page{Limit: 500})
		agoraCheck(t, err)
		trail, err := json.Marshal(rows)
		agoraCheck(t, err)
		if f.log.String() == "" || len(rows) == 0 {
			t.Fatal("nothing was logged, or audited")
		}
		for place, text := range map[string]string{"the log": f.log.String(), "the audit": string(trail)} {
			if agoraHolds([]byte(text), secret) || agoraHolds([]byte(text), open) {
				t.Errorf("%s holds the content of an entry", place)
			}
		}
	})
}

// Two servers over one store give one sequence of numbers, and each wakes the
// waits of the other's writes.
func TestAgoraTwoServersOnOneStoreMemoryAndMongo(t *testing.T) {
	newAgoraBackends(t).each(t, func(t *testing.T, f *agoraFixture) {
		c := f.client(f.grant())
		log := c.newLog("members")
		second := New(f.cfg, iterlog.New(iterlog.LevelError, io.Discard))
		t.Cleanup(func() {
			done, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_ = second.Shutdown(done)
		})
		other := &agoraFixture{T: t, s: second}
		servers := []agoraClient{c, other.client(c.agoraExchangeView)}

		woken := make(chan *httptest.ResponseRecorder)
		go func() { woken <- servers[1].ask("POST", "/wait", fmt.Sprintf(`{"after":{%q:0}}`, log)) }()
		time.Sleep(100 * time.Millisecond)

		const each = 20
		numbers := make([]uint64, 2*each)
		var wg sync.WaitGroup
		for i := range numbers {
			wg.Go(func() {
				w := servers[i%2].ask("POST", "/logs/"+log+"/entries", agoraEntry("checkpoint", 0, []byte(strconv.Itoa(i))))
				var a agora.Appended
				if err := json.Unmarshal(w.Body.Bytes(), &a); err != nil || w.Code != http.StatusOK {
					t.Errorf("an append among others: %d %s", w.Code, w.Body)
				}
				numbers[i] = a.Number
			})
		}
		wg.Wait()
		if ready := got[agora.Ready](t, <-woken); ready.Logs[log] == 0 {
			t.Errorf("a wait on the second server answers %+v", ready)
		}
		page := got[agora.Page](t, servers[1].ask("GET", "/logs/"+log+"/entries", ""))
		if len(page.Entries) != len(numbers) || page.Last != uint64(len(numbers)) {
			t.Fatalf("the log has %d entries and ends at %d, want %d", len(page.Entries), page.Last, len(numbers))
		}
		for i, n := range numbers {
			if n == 0 || string(page.Entries[n-1].Payload) != strconv.Itoa(i) {
				t.Fatalf("the entry %d was told the number %d", i, n)
			}
		}
	})
}

// The pass empties what is past the retention, whether or not Agora is still
// on, and leaves the rest.
func TestAgoraRetentionPassMemoryAndMongo(t *testing.T) {
	newAgoraBackends(t).each(t, func(t *testing.T, f *agoraFixture) {
		c := f.client(f.grant())
		log := c.newLog("members")
		old := time.Now().Add(-46 * 24 * time.Hour).Unix()
		agoraCheck(t, f.relay.Insert(t.Context(), agora.Entry{Org: f.org, Log: log, Number: 1, Request: "r", Content: "c", Body: &agora.Body{
			Device: c.Device, Request: agoraID(), Kind: agora.KindChange, Time: old, Ages: old, Size: 3, Payload: []byte("old"),
		}}))
		c.append(log, agoraEntry("note", 0, []byte("new")))

		cfg := f.cfg
		cfg.AgoraEnabled = false
		off := New(cfg, iterlog.New(iterlog.LevelError, io.Discard))
		if off.agoraOn() || !off.agoraRetentionStarts() {
			t.Fatalf("a server without Agora: on %v, retention %v", off.agoraOn(), off.agoraRetentionStarts())
		}
		off.emptyOldAgoraEntries(t.Context())
		page := got[agora.Page](t, c.ask("GET", "/logs/"+log+"/entries", ""))
		if len(page.Entries) != 2 || !page.Entries[0].Emptied || page.Entries[0].Payload != nil || string(page.Entries[1].Payload) != "new" {
			t.Fatalf("after a pass: %+v", page)
		}
	})
}

// A role of the organisation is what the relay calls an administrator. A
// platform administrator is none.
func TestAgoraAdministratorsAreTheOrganisations(t *testing.T) {
	f := newAgoraFixture(t, agoraMemory(false))
	for role, want := range map[identity.OrgRole]bool{identity.OrgRoleMember: false, identity.OrgRoleAdmin: true, identity.OrgRoleOwner: true} {
		seedOrgRow(t, f.s, f.admin.User.ID, f.org, role)
		m, member, err := f.s.agoraPeople().Member(t.Context(), f.org, f.admin.User.ID)
		if err != nil || !member || m.Administrator != want {
			t.Errorf("%s: %+v, %v, %v", role, m, member, err)
		}
	}
	d, _ := f.row(f.grant().Device)
	for name, ask := range map[string][3]string{
		"another organisation": {"elsewhere", d.ID, ""}, "no device": {f.org, agoraID(), ""}, "the device": {f.org, d.ID, d.UserID},
	} {
		owner, ok, err := f.s.agoraPeople().DeviceOwner(t.Context(), ask[0], ask[1])
		if err != nil || ok != (ask[2] != "") || ok && owner != ask[2] {
			t.Errorf("%s: %q, %v, %v", name, owner, ok, err)
		}
	}
	_, err := f.devices.Revoke(t.Context(), d.ID, d.UserID, time.Now())
	agoraCheck(t, err)
	if _, ok, err := f.s.agoraPeople().DeviceOwner(t.Context(), f.org, d.ID); ok || err != nil {
		t.Errorf("a revoked device still has an owner: %v", err)
	}
	down := errors.New("the store is down")
	f.devices.fail.Store(&down)
	if w := f.call("iag_"+strings.Repeat("a", 43), "GET", agoraVersions, ""); w.Code < 500 {
		t.Errorf("a store that fails answers %d", w.Code)
	}
	f.devices.fail.Store(nil)
	var _ devicetoken.Store = f.devices
}
