package internalroutes

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/hosts"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/publicroutes"
)

func exerciseWorkspaceSessions(t *testing.T, db *platformstate.Store) {
	t.Setenv("PROJECT_HOME_ENABLED", "true")
	type obj = map[string]any
	id := strings.Repeat("q", 26)
	var mu sync.Mutex
	channel := obj{"id": id, "team_id": "team", "name": "alice-task", "display_name": "Task", "type": "P", "delete_at": 0}
	mm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		p := strings.TrimPrefix(r.URL.Path, "/api/v4/")
		if r.Header.Get("Authorization") != "Bearer fixture" {
			w.WriteHeader(403)
			return
		}
		switch {
		case p == "channels" && r.Method == "POST":
			var input obj
			if err := json.NewDecoder(r.Body).Decode(&input); err != nil || input["name"] != channel["name"] || input["type"] != "P" {
				w.WriteHeader(400)
				return
			}
			w.WriteHeader(201)
		case p == "channels/"+id && r.Method == "DELETE":
			channel["delete_at"] = 10
		case p == "channels/"+id+"/restore":
			channel["delete_at"] = 0
		case p == "channels/"+id+"/patch":
			channel["display_name"] = "Renamed"
		case p == "channels/"+id || p == "teams/team/patch" || strings.HasPrefix(p, "channels/"+id+"/members"):
		default:
			w.WriteHeader(404)
			return
		}
		json.NewEncoder(w).Encode(channel)
	}))
	defer mm.Close()
	h := publicroutes.WorkspaceSessions{DB: db, Chat: hosts.NewMattermostChatHost(hosts.ChatHostConfig{BaseURL: mm.URL, AdminToken: "fixture"}), MMInternalURL: mm.URL, MMAdminToken: "fixture", VerifyToken: func(context.Context, string) (middleware.AuthUser, error) { return middleware.AuthUser{UID: "u1"}, nil }}.Handler()
	call := func(method, path, body string, code int, want string) {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer fixture")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != code || !strings.Contains(rec.Body.String(), want) {
			t.Fatalf("%s %s: %d %s", method, path, rec.Code, rec.Body)
		}
	}
	call("GET", "/api/project-home", "", 200, `"workspaceSlug":"alice"`)
	call("PATCH", "/display-name", `{"displayName":"Alice"}`, 200, "Alice")
	call("POST", "/api/channels", `{"name":"proj","displayName":"Invalid"}`, 400, "reserved")
	for range 2 {
		call("POST", "/api/channels", `{"name":"task","displayName":"Task","purpose":"purpose"}`, 200, id)
	}
	call("PATCH", "/api/channels/task", `{"purpose":"new"}`, 400, "purpose")
	call("PATCH", "/api/channels/task", `{"displayName":"Renamed"}`, 200, "success")
	call("POST", "/api/channels/task/archive", "", 200, "success")
	call("GET", "/api/channels/archived", "", 200, "Renamed")
	call("POST", "/api/channels/task/restore", "", 200, id)
	call("GET", "/api/channels/archived", "", 200, `"channels":[]`)
}
