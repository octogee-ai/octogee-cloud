package main

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestVerifyGitea(t *testing.T) {
	for name, tc := range map[string]struct {
		token, login string
		issues       int
		message      string
	}{
		"accepted":         {token: "platform-token", login: "octogee-admin", issues: 200},
		"no token":         {login: "octogee-admin", issues: 200, message: "GIT_API_TOKEN"},
		"rejected token":   {token: "revoked-token", login: "octogee-admin", issues: 200, message: "HTTP 401"},
		"another account":  {token: "platform-token", login: "alice", issues: 200, message: "octogee-admin"},
		"no issue access":  {token: "platform-token", login: "octogee-admin", issues: 403, message: "HTTP 403"},
		"no Gitea account": {token: "platform-token", issues: 200, message: "octogee-admin"},
	} {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "token platform-token" {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				switch r.URL.RequestURI() {
				case "/api/v1/user":
					_, _ = w.Write([]byte(`{"login":"` + tc.login + `"}`))
				case "/api/v1/repos/issues/search?limit=1":
					w.WriteHeader(tc.issues)
				default:
					t.Errorf("unexpected request %s", r.URL)
				}
			}))
			defer server.Close()
			var errors bytes.Buffer
			env := map[string]string{"GIT_API_URL": server.URL + "/api/v1", "GIT_API_TOKEN": tc.token}
			code := verifyGitea(context.Background(), func(key string) string { return env[key] }, &errors)
			if accepted := tc.message == ""; accepted != (code == 0) || !strings.Contains(errors.String(), tc.message) {
				t.Errorf("exit %d: %s", code, &errors)
			}
			if tc.token != "" && strings.Contains(errors.String(), tc.token) {
				t.Error("printed the token")
			}
		})
	}
}
