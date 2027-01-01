package hosts

import (
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestBlockSignInClosesBothGitAccounts(t *testing.T) {
	for name, tc := range map[string]struct {
		status  map[string]int
		blocked string
		fails   bool
	}{
		"both accounts exist":      {nil, "gw-alice ws-alice", false},
		"no gateway account":       {map[string]int{"gw-alice": http.StatusNotFound}, "ws-alice", false},
		"no account at all":        {map[string]int{"ws-alice": http.StatusNotFound, "gw-alice": http.StatusNotFound}, "", false},
		"the person's is refused":  {map[string]int{"ws-alice": http.StatusUnprocessableEntity}, "", true},
		"the gateway's is refused": {map[string]int{"gw-alice": http.StatusInternalServerError}, "ws-alice", true},
	} {
		t.Run(name, func(t *testing.T) {
			blocked := map[string]bool{}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				user := strings.TrimPrefix(r.URL.Path, "/api/v1/admin/users/")
				var change struct {
					LoginName     string `json:"login_name"`
					ProhibitLogin bool   `json:"prohibit_login"`
				}
				if status := tc.status[user]; status != 0 {
					w.WriteHeader(status)
					return
				}
				if err := json.NewDecoder(r.Body).Decode(&change); err != nil || r.Method != http.MethodPatch || r.Header.Get("Authorization") != "token admin-token" || change.LoginName != user {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				blocked[user] = change.ProhibitLogin
				w.WriteHeader(http.StatusOK)
			}))
			t.Cleanup(server.Close)
			gitea, err := NewGiteaGitHost(GitHostConfig{APIBaseURL: server.URL + "/api/v1", Token: func() string { return "admin-token" }})
			if err != nil {
				t.Fatal(err)
			}
			if err := gitea.BlockSignIn(t.Context(), "alice"); (err != nil) != tc.fails {
				t.Errorf("BlockSignIn: %v", err)
			}
			want := map[string]bool{}
			for _, user := range strings.Fields(tc.blocked) {
				want[user] = true
			}
			if !maps.Equal(blocked, want) {
				t.Errorf("blocked %v, want %v", blocked, want)
			}
		})
	}
}
