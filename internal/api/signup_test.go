package api_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/MiniMax-AI/OpenAgentCore/internal/api"
	"github.com/MiniMax-AI/OpenAgentCore/internal/store"
)

// With FirstAccountOnly, the first visitor can create the account and nobody after them.
func TestSignupClosesAfterTheFirstAccount(t *testing.T) {
	auth, err := store.NewBuiltinAuthProvider(openConsoleTestDB(t), []byte("test-token-secret-32-bytes-long!"), nil)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer((&api.ControlPlane{BuiltinAuth: auth, Auth: auth, FirstAccountOnly: true}).Handler())
	defer srv.Close()
	boot := func() map[string]any {
		_, body, _ := doReq(t, http.DefaultClient, "GET", srv.URL+"/v1/console/bootstrap", "", "", nil, nil)
		return body
	}
	signup := func(email string) (*http.Response, string) {
		r, _, raw := doReq(t, http.DefaultClient, "POST", srv.URL+"/v1/console/signup", "", "", nil, map[string]any{"email": email, "password": "password123"})
		return r, raw
	}

	if boot()["allow_signup"] != true {
		t.Fatal("a new install must let its first visitor sign up")
	}
	if r, raw := signup("first@example.com"); r.StatusCode != 200 {
		t.Fatalf("first sign-up: %d %s", r.StatusCode, raw)
	}
	if boot()["allow_signup"] != false {
		t.Error("the Console is still told sign-up is open")
	}
	if r, raw := signup("second@example.com"); r.StatusCode != 403 || !strings.Contains(raw, "OAC_ALLOW_SIGNUP") {
		t.Errorf("second sign-up: %d %s", r.StatusCode, raw)
	}
	if r, _, raw := doReq(t, http.DefaultClient, "POST", srv.URL+"/v1/console/auth/login", "", "", nil, map[string]any{"email": "first@example.com", "password": "password123"}); r.StatusCode != 200 {
		t.Errorf("the first account can no longer log in: %d %s", r.StatusCode, raw)
	}
}
