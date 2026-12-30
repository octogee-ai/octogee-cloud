package adminapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/hosts"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

func testUserSignIn(t *testing.T, db *platformstate.Store) {
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	mux := http.NewServeMux()
	updates := make(chan string, 6)
	mux.HandleFunc("GET /api/v4/users/username/managed", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `{"id":"fixture-user"}`) })
	mux.HandleFunc("PUT /api/v4/users/fixture-user/password", func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]string
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Error(err)
		}
		updates <- payload["new_password"]
		fmt.Fprint(w, `{}`)
	})
	mux.HandleFunc("PATCH /api/v1/admin/users/ws-managed", func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil || payload["must_change_password"] != true || payload["login_name"] != "ws-managed" || payload["source_id"] != float64(0) {
			t.Error("unexpected sign-in settings")
		}
		updates <- asString(payload["password"])
		if len(updates) > 2 {
			http.Error(w, "do not expose upstream bodies", 502)
			return
		}
		fmt.Fprint(w, `{}`)
	})
	local := httptest.NewServer(mux)
	defer local.Close()
	chat := hosts.NewMattermostChatHost(hosts.ChatHostConfig{BaseURL: local.URL, AdminToken: "fixture"})
	git, err := hosts.NewGiteaGitHost(hosts.GitHostConfig{APIBaseURL: local.URL + "/api/v1", Token: func() string { return "fixture" }})
	check(err)
	var betweenReads map[string]any
	auditor := &MutationAuditor{Store: db, Now: func() time.Time {
		if patch := betweenReads; patch != nil {
			betweenReads = nil
			check(db.Users.Patch(ctx, "managed-user", patch, nil))
		}
		return time.Now()
	}}
	srv := NewServer(ServerDeps{Store: db, Auditor: auditor, SignIn: SignInHosts{Chat: chat, Git: git}, Identity: IdentityProviderFunc{Fn: func(_ context.Context, token string) (VerifiedIdentity, error) {
		return VerifiedIdentity{OwnerID: token, Operator: token == "operator", OperatorOnly: true}, nil
	}}})
	defer srv.Shutdown(ctx)
	issue := func(token, query string, status int) map[string]any {
		t.Helper()
		req := httptest.NewRequest("POST", "/api/admin/users/managed-user/one-time-passwords"+query, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		out := httptest.NewRecorder()
		srv.Handler().ServeHTTP(out, req)
		if out.Code != status || status != 403 && out.Header().Get("Cache-Control") != "no-store" || strings.Contains(out.Body.String(), "do not expose") {
			t.Fatalf("unexpected sign-in response code %d, want %d", out.Code, status)
		}
		var answer map[string]any
		check(json.Unmarshal(out.Body.Bytes(), &answer))
		return answer
	}
	issue("member", "", 403)
	issue("operator", "", 404)
	check(db.Users.Admit(ctx, "managed-user", platformstate.AdmitUserInput{Slug: "managed", CreatedAt: 1, ProvisioningStartedAt: 2}))
	issue("operator", "", 409)
	check(db.Users.Patch(ctx, "managed-user", map[string]any{"provisioning": map[string]any{"status": "complete"}}, nil))
	issue("operator", "?dryRun=true", 200)
	if len(updates) != 0 {
		t.Fatal("preview changed credentials")
	}
	for _, change := range []struct{ patch, restore map[string]any }{
		{map[string]any{"provisioning": map[string]any{"status": "provisioning"}}, map[string]any{"provisioning": map[string]any{"status": "complete"}}},
		{map[string]any{"accountLifecycle": map[string]any{"status": "suspended"}}, map[string]any{"accountLifecycle": map[string]any{"status": "active"}}},
	} {
		betweenReads = change.patch
		issue("operator", "", 409)
		if betweenReads != nil || len(updates) != 0 {
			t.Fatalf("credentials changed after the user became ineligible: %v", change.patch)
		}
		check(db.Users.Patch(ctx, "managed-user", change.restore, nil))
	}
	betweenReads = map[string]any{"displayName": "Managed User"}
	result := issue("operator", "", 200)
	if betweenReads != nil {
		t.Fatal("the user was not updated during the request")
	}
	failed := issue("operator", "", 502)
	if len(updates) != 4 {
		t.Fatal("unexpected number of host writes")
	}
	for _, reply := range []map[string]any{result, failed} {
		audit, err := db.Journal.GetAudit(ctx, asString(reply["operationId"]))
		check(err)
		if audit == nil {
			t.Fatal("missing sign-in audit")
		}
		encoded, _ := json.Marshal(audit)
		mm, g := <-updates, <-updates
		if mm == g || len(mm) != 24 || len(g) != 24 || strings.Contains(string(encoded), mm) || strings.Contains(string(encoded), g) || strings.Contains(string(encoded), "do not expose") {
			t.Fatal("sign-in generation or audit redaction failed")
		}
		if reply["error"] == nil {
			ch, _ := reply["chat"].(map[string]any)
			gitUser, _ := reply["git"].(map[string]any)
			if ch["username"] != "managed" || gitUser["username"] != "ws-managed" || ch["password"] != mm || gitUser["password"] != g {
				t.Fatal("response did not match both managed host updates")
			}
		}
	}
}
