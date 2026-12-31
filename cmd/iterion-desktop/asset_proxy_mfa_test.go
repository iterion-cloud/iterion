//go:build desktop

package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestAssetProxyMFAPendingCannotRotateSession(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: cloudAuthCookieName, Value: "ignored"})
		http.SetCookie(w, &http.Cookie{Name: cloudRefreshCookieName, Value: "ignored"})
		w.WriteHeader(http.StatusForbidden)
	}))
	defer server.Close()
	jar := newCloudTokenJar("conn", server.URL, newFakeStore())
	if err := jar.applyRotation("active", "initial"); err != nil {
		t.Fatal("seed")
	}
	app := &App{serverURL: server.URL + "/", cloudJar: jar}
	proxy := &assetProxyHandler{app: app}
	result := httptest.NewRecorder()
	proxy.ServeHTTP(result, httptest.NewRequest(http.MethodPost, "/api/auth/login", nil))
	if result.Code != 403 || len(result.Result().Cookies()) != 0 || jar.AccessToken() != "active" || jar.storedRefresh() != "initial" {
		t.Fatal("pending sign-in mutated active session or exposed cookies")
	}
}
